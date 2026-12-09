package dlna

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/strm"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestDLNAStrmAllowedLoopbackHostsParity(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var allowedHits atomic.Int32
	var redirectToBlocked atomic.Bool
	var blockedSrvURL string

	allowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedHits.Add(1)
		if redirectToBlocked.Load() {
			http.Redirect(w, r, blockedSrvURL+"/secret.mp4", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("DLNA_LOOPBACK_MEDIA"))
	}))
	defer allowedSrv.Close()

	var blockedHits atomic.Int32
	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blockedHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("SECRET_LOOPBACK"))
	}))
	defer blockedSrv.Close()
	blockedSrvURL = blockedSrv.URL

	strmAllowedPath := filepath.Join(libDir, "allowed.strm")
	if err := os.WriteFile(strmAllowedPath, []byte(allowedSrv.URL+"/movie.mp4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	strmBlockedPath := filepath.Join(libDir, "blocked.strm")
	if err := os.WriteFile(strmBlockedPath, []byte(blockedSrv.URL+"/secret.mp4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "dlna_loopback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}
	allowedItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Allowed Strm", Container: "strm", Path: strmAllowedPath, IsStrm: true,
	}
	blockedItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Blocked Strm", Container: "strm", Path: strmBlockedPath, IsStrm: true,
	}
	for _, it := range []*sqlite.ItemRecord{allowedItem, blockedItem} {
		if err := libRepo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default(tmp)
	cfg.EnableDLNA = true
	if runtime.GOOS != "windows" {
		fakeFF := filepath.Join(tmp, "fake-ffmpeg.sh")
		script := "#!/bin/sh\nprintf 'DLNA_TRANSCODED_LOOPBACK'\nexit 0\n"
		if err := os.WriteFile(fakeFF, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.FFmpegPath = fakeFF
	}

	h := New(cfg, libRepo, store)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	callStream := func(itemID string, transcode bool) *httptest.ResponseRecorder {
		exp := time.Now().UTC().Add(time.Hour).Unix()
		sig := h.signStreamTokenForMode(itemID, exp, transcode)
		u := "/Dlna/server-uuid/stream/" + itemID + "?exp=" + strconv.FormatInt(exp, 10) + "&sig=" + sig
		if transcode {
			u += "&transcode=1"
		}
		req := httptest.NewRequest(http.MethodGet, u, nil)
		req.RemoteAddr = "192.168.1.50:55555"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Without plugin registry -> loopback STRM is blocked with 403 Forbidden
	if rec := callStream(allowedItem.ID, false); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 blocking loopback STRM without allowlist, got %d body=%s", rec.Code, rec.Body.String())
	}
	if allowedHits.Load() != 0 {
		t.Fatalf("expected 0 hits when blocked, got %d", allowedHits.Load())
	}

	// 2. Attach STRM plugin allowlisting allowedSrv.URL host:port
	parsedAllowed, _ := url.Parse(allowedSrv.URL)
	strmPlugin := strm.New(false)
	if err := strmPlugin.Configure(map[string]any{
		"allowed_loopback_hosts": []string{parsedAllowed.Host},
	}); err != nil {
		t.Fatal(err)
	}
	reg := plugins.NewRegistry()
	reg.Register(strmPlugin)
	h.SetPluginRegistry(reg)

	// Direct proxy succeeds (200 OK with upstream body)
	recOK := callStream(allowedItem.ID, false)
	if recOK.Code != http.StatusOK || recOK.Body.String() != "DLNA_LOOPBACK_MEDIA" {
		t.Fatalf("expected 200 DLNA_LOOPBACK_MEDIA for allowlisted loopback STRM, got %d %q", recOK.Code, recOK.Body.String())
	}

	// Transcode stream via loopback proxy also succeeds for allowlisted host
	if runtime.GOOS != "windows" {
		recTC := callStream(allowedItem.ID, true)
		if recTC.Code != http.StatusOK || recTC.Body.String() != "DLNA_TRANSCODED_LOOPBACK" {
			t.Fatalf("expected 200 DLNA_TRANSCODED_LOOPBACK for allowlisted loopback transcode, got %d %q", recTC.Code, recTC.Body.String())
		}
	}

	// Non-allowlisted loopback port still blocked (403)
	if rec := callStream(blockedItem.ID, false); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-allowlisted loopback port, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Redirect from allowlisted loopback host to non-allowlisted loopback host MUST be blocked (502)
	redirectToBlocked.Store(true)
	if rec := callStream(allowedItem.ID, false); rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 blocking redirect to non-allowlisted loopback port, got %d body=%s", rec.Code, rec.Body.String())
	}
	if blockedHits.Load() != 0 {
		t.Fatalf("expected 0 hits on non-allowlisted loopback server, got %d", blockedHits.Load())
	}
}
