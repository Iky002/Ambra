package cast

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	corecast "github.com/ambra-media/ambra/internal/core/cast"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestCastLoopbackStreamURLResolutionAndOwnerRecordedBeforeSeek(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "cast_lan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "movie.mp4")
	if err := os.WriteFile(mediaFile, []byte("MP4DATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	item := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Cast Movie", Path: mediaFile,
	}
	if err := libRepo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}

	alice := &sqlite.UserRecord{ID: guid.New(), Name: "alice", Policy: sqlite.DefaultUserPolicy(false)}
	bob := &sqlite.UserRecord{ID: guid.New(), Name: "bob", Policy: sqlite.DefaultUserPolicy(false)}
	for _, u := range []*sqlite.UserRecord{alice, bob} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	// Mock DLNA renderer where SetAVTransportURI and Play succeed, but Seek returns HTTP 500.
	var capturedURI string
	var dlnaSrv *httptest.Server
	dlnaSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/desc.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0"><device>
  <friendlyName>Living Room TV</friendlyName>
  <serviceList><service>
    <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
    <controlURL>/avtransport</controlURL>
  </service></serviceList>
</device></root>`)
		case "/avtransport":
			raw, _ := io.ReadAll(r.Body)
			action := r.Header.Get("SOAPACTION")
			if strings.Contains(action, "#SetAVTransportURI") {
				capturedURI = string(raw)
			}
			if strings.Contains(action, "#Seek") {
				http.Error(w, "seek unsupported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body></s:Body></s:Envelope>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dlnaSrv.Close()

	mgr := corecast.NewManagerWithOptions(corecast.Options{AllowLoopback: true})
	dev, err := mgr.AddManualDevice(ctx, dlnaSrv.URL+"/desc.xml")
	if err != nil {
		t.Fatalf("AddManualDevice: %v", err)
	}

	h := New(mgr, libRepo, userRepo)
	h.resolveLANHostFn = func(rendererHost string) string {
		return "192.168.1.44"
	}

	// 1. Loopback r.Host (localhost, 127.0.0.1, ::1) is replaced with resolved LAN IPv4 preserving port.
	for _, tc := range []struct {
		host string
		want string
	}{
		{"localhost:8096", "http://192.168.1.44:8096/Cast/Stream/"},
		{"127.0.0.1:9000", "http://192.168.1.44:9000/Cast/Stream/"},
		{"[::1]:8096", "http://192.168.1.44:8096/Cast/Stream/"},
		{"192.168.1.10:8096", "http://192.168.1.10:8096/Cast/Stream/"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/Cast/Play", nil)
		req.Host = tc.host
		got := h.buildStreamURLForDevice(req, dev.ID, item, "")
		if !strings.HasPrefix(got, tc.want) {
			t.Fatalf("host %q: got %q, want prefix %q", tc.host, got, tc.want)
		}
	}

	// 2. handlePlay records activeOwner right after Play succeeds even if Seek fails with 502.
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	playPayload, _ := json.Marshal(map[string]any{
		"device_id":            dev.ID,
		"item_id":              item.ID,
		"start_position_ticks": int64(30 * 1e7),
	})
	reqPlay := httptest.NewRequest(http.MethodPost, "/Cast/Play", bytes.NewReader(playPayload))
	reqPlay.Host = "localhost:8096"
	reqPlay = reqPlay.WithContext(middleware.WithAuthContext(reqPlay.Context(), &middleware.AuthContext{User: alice}))
	recPlay := httptest.NewRecorder()
	mux.ServeHTTP(recPlay, reqPlay)
	if recPlay.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 from failing Seek, got %d: %s", recPlay.Code, recPlay.Body.String())
	}
	if !strings.Contains(capturedURI, "http://192.168.1.44:8096/Cast/Stream/") {
		t.Fatalf("expected LAN-resolved stream URL delivered to renderer, got SOAP body:\n%s", capturedURI)
	}

	// Bob must be blocked (403) because Alice already owns the playing device!
	ctrlPayload, _ := json.Marshal(map[string]any{"device_id": dev.ID, "command": "stop"})
	reqBob := httptest.NewRequest(http.MethodPost, "/Cast/Control", bytes.NewReader(ctrlPayload))
	reqBob = reqBob.WithContext(middleware.WithAuthContext(reqBob.Context(), &middleware.AuthContext{User: bob}))
	recBob := httptest.NewRecorder()
	mux.ServeHTTP(recBob, reqBob)
	if recBob.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob after Alice Play succeeded (despite Seek error), got %d", recBob.Code)
	}
}
