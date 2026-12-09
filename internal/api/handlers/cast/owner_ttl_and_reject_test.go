package cast

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	corecast "github.com/ambra-media/ambra/internal/core/cast"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestCastPurgeUserOwnershipTTLStaleProbeAndUpfrontReject(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "cast_hardening.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Local Movie", Container: "mp4", Path: filepath.Join(tmp, "local.mp4"),
	}
	tvChannel := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "TvChannel", MediaType: "Video",
		Name: "Live News", Path: "http://192.168.1.50/live.ts",
	}
	strmFlagItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Strm Flag", IsStrm: true, Path: filepath.Join(tmp, "movie.mp4"),
	}
	strmExtItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Strm Ext", Path: filepath.Join(tmp, "remote.strm"),
	}
	httpItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Remote HTTP", Path: "https://cdn.example.com/movie.mp4",
	}
	msRemoteItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Remote MediaSource", Path: "",
	}
	for _, it := range []*sqlite.ItemRecord{movie, tvChannel, strmFlagItem, strmExtItem, httpItem, msRemoteItem} {
		if err := libRepo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	_ = libRepo.ReplaceMediaSourcesAndStreams(ctx, msRemoteItem.ID, []sqlite.MediaSourceRecord{{
		ID: guid.New(), ItemID: msRemoteItem.ID, Name: "Remote", Path: "http://example.com/stream.mkv",
	}})

	alice := &sqlite.UserRecord{ID: guid.New(), Name: "alice", Policy: sqlite.DefaultUserPolicy(false), Config: sqlite.DefaultUserConfig()}
	bob := &sqlite.UserRecord{ID: guid.New(), Name: "bob", Policy: sqlite.DefaultUserPolicy(false), Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, alice)
	_ = userRepo.CreateUser(ctx, bob)

	var (
		mu             sync.Mutex
		transportState = "PLAYING"
		failStatus     = false
		playCalls      = 0
	)
	dlnaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/desc.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(testRendererXML))
		case "/avt", "/rc":
			act := strings.Trim(r.Header.Get("SOAPAction"), `"`)
			mu.Lock()
			st := transportState
			fail := failStatus
			if strings.HasSuffix(act, "#SetAVTransportURI") || strings.HasSuffix(act, "#Play") {
				playCalls++
			}
			mu.Unlock()
			if strings.HasSuffix(act, "#GetTransportInfo") {
				if fail {
					http.Error(w, "unreachable", http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>` + st + `</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
				return
			}
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><ok/></s:Body></s:Envelope>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer dlnaSrv.Close()

	mgr := corecast.NewManagerWithOptions(corecast.Options{AllowLoopback: true})
	mgr.SetHTTPClient(dlnaSrv.Client())
	dev, err := mgr.AddManualDevice(ctx, dlnaSrv.URL+"/desc.xml")
	if err != nil {
		t.Fatal(err)
	}

	curNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	h := New(mgr, libRepo, userRepo)
	h.nowFn = func() time.Time { return curNow }

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doPlay := func(u *sqlite.UserRecord, itemID string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"device_id": dev.ID, "item_id": itemID})
		req := httptest.NewRequest(http.MethodPost, "/Cast/Play", bytes.NewReader(body))
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u, Token: "tok"}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Upfront 400 Bad Request rejection for TvChannel, IsStrm, .strm path, http(s) URL, and remote MediaSource (zero SOAP calls!)
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"TvChannel", tvChannel.ID},
		{"IsStrm flag", strmFlagItem.ID},
		{".strm extension", strmExtItem.ID},
		{"https URL path", httpItem.ID},
		{"remote MediaSource", msRemoteItem.ID},
	} {
		rec := doPlay(alice, tc.id)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 Bad Request, got %d body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	if playCalls != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 SOAP Play/SetAVTransportURI calls for rejected items, got %d", playCalls)
	}
	mu.Unlock()

	// 2. Alice plays local movie -> becomes active owner; while PLAYING and within 4h TTL, Bob gets 403
	if rec := doPlay(alice, movie.ID); rec.Code != http.StatusOK {
		t.Fatalf("alice play failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doPlay(bob, movie.ID); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bob while alice PLAYING within TTL, got %d", rec.Code)
	}

	// 3. Stale ownership probe: when renderer is STOPPED, NO_MEDIA_PRESENT, UNKNOWN, or unreachable, Bob can take over!
	for _, state := range []string{"STOPPED", "NO_MEDIA_PRESENT", "UNKNOWN"} {
		h.setActiveOwner(dev.ID, alice.ID)
		mu.Lock()
		transportState = state
		failStatus = false
		mu.Unlock()
		if rec := doPlay(bob, movie.ID); rec.Code != http.StatusOK {
			t.Fatalf("expected bob play 200 when renderer state=%s, got %d body=%s", state, rec.Code, rec.Body.String())
		}
	}

	// Unreachable renderer (GetStatus error) also clears stale ownership
	h.setActiveOwner(dev.ID, alice.ID)
	mu.Lock()
	failStatus = true
	mu.Unlock()
	if rec := doPlay(bob, movie.ID); rec.Code != http.StatusOK {
		t.Fatalf("expected bob play 200 when renderer status unreachable, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. 4-hour TTL expiration clears stale ownership even if renderer reports PLAYING
	mu.Lock()
	transportState = "PLAYING"
	failStatus = false
	mu.Unlock()
	h.setActiveOwner(dev.ID, alice.ID)
	curNow = curNow.Add(activeOwnerTTL + time.Minute)
	if rec := doPlay(bob, movie.ID); rec.Code != http.StatusOK {
		t.Fatalf("expected bob play 200 after 4h ownership TTL expiry, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. PurgeUser clears activeOwners entries for purged user only
	h.setActiveOwner(dev.ID, alice.ID)
	h.setActiveOwner("other-dev", bob.ID)
	h.PurgeUser(alice.ID)
	h.ownerMu.RLock()
	_, aliceStillOwned := h.activeOwners[dev.ID]
	otherOwner := h.activeOwners["other-dev"]
	h.ownerMu.RUnlock()
	if aliceStillOwned {
		t.Fatal("expected PurgeUser(alice) to clear dev.ID ownership")
	}
	if otherOwner != bob.ID {
		t.Fatalf("expected PurgeUser(alice) to preserve bob's device ownership, got %q", otherOwner)
	}
	if rec := doPlay(bob, movie.ID); rec.Code != http.StatusOK {
		t.Fatalf("expected bob play 200 after PurgeUser(alice), got %d", rec.Code)
	}
}
