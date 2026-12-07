package cast

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	corecast "github.com/ambra-media/ambra/internal/core/cast"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const testRendererXML = `<?xml version="1.0" encoding="utf-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
    <friendlyName>Test TV</friendlyName>
    <UDN>uuid:test-tv-1</UDN>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
        <controlURL>/avt</controlURL>
      </service>
      <service>
        <serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType>
        <controlURL>/rc</controlURL>
      </service>
    </serviceList>
  </device>
</root>`

func TestCastHandlersEndToEndAndPolicyEnforcement(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "cast.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)

	libAllowed, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{"/movies"})
	if err != nil {
		t.Fatal(err)
	}
	libPrivate, err := libRepo.CreateLibrary(ctx, "Restricted", "movies", []string{"/restricted"})
	if err != nil {
		t.Fatal(err)
	}

	movieAllowed := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: libAllowed.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Allowed Movie",
		Container: "mkv",
		Path:      "/movies/allowed.mkv",
	}
	audioAllowed := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: libAllowed.ID,
		Type:      "Audio",
		MediaType: "Audio",
		Name:      "Allowed Track",
		Container: "flac",
		Path:      "/movies/song.flac",
	}
	movieRestricted := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: libPrivate.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Secret Movie",
		Container: "mp4",
		Path:      "/restricted/secret.mp4",
	}
	for _, it := range []*sqlite.ItemRecord{movieAllowed, audioAllowed, movieRestricted} {
		if err := libRepo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	adminUser := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	alice := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "alice",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	alice.Policy.EnableAllFolders = false
	alice.Policy.EnabledFolders = []string{libAllowed.ID}
	if err := userRepo.CreateUser(ctx, adminUser); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}

	var (
		mu      sync.Mutex
		actions []string
		lastURI string
	)
	dlnaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/desc.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(testRendererXML))
		case "/avt", "/rc":
			act := strings.Trim(r.Header.Get("SOAPAction"), `"`)
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			actions = append(actions, act)
			if strings.HasSuffix(act, "#SetAVTransportURI") {
				lastURI = string(body)
			}
			mu.Unlock()
			switch {
			case strings.HasSuffix(act, "#GetTransportInfo"):
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>PAUSED_PLAYBACK</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
			case strings.HasSuffix(act, "#GetPositionInfo"):
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><TrackDuration>00:10:00</TrackDuration><RelTime>00:01:30</RelTime><TrackURI>http://example.local/Videos/1/stream?static=true&amp;api_key=super-secret-token#frag</TrackURI></u:GetPositionInfoResponse></s:Body></s:Envelope>`))
			default:
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><ok/></s:Body></s:Envelope>`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer dlnaSrv.Close()

	mgr := corecast.NewManagerWithOptions(corecast.Options{AllowLoopback: true})
	mgr.SetHTTPClient(dlnaSrv.Client())
	mgr.SetSSDPAddr("127.0.0.1:1")

	h := New(mgr, libRepo, userRepo)
	mux := http.NewServeMux()
	requireAdminMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ac, ok := middleware.AuthFromContext(r.Context())
			if !ok || ac == nil || !ac.IsAdmin() {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h.RegisterRoutes(mux, AuthFuncs{
		RequireAdmin: requireAdminMW,
	})

	withUser := func(req *http.Request, u *sqlite.UserRecord, token string) *http.Request {
		ac := &middleware.AuthContext{User: u, Token: token}
		return req.WithContext(middleware.WithAuthContext(req.Context(), ac))
	}

	// Additional users: bob (normal user) and noPlayUser (EnableMediaPlayback=false), plus non-playable Book item
	bob := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "bob",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	noPlayUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "noplay",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	noPlayUser.Policy.EnableMediaPlayback = false
	if err := userRepo.CreateUser(ctx, bob); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, noPlayUser); err != nil {
		t.Fatal(err)
	}
	bookItem := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: libAllowed.ID,
		Type:      "Book",
		MediaType: "Book",
		Name:      "Some Book",
		Path:      "/movies/book.epub",
	}
	if err := libRepo.UpsertItem(ctx, bookItem); err != nil {
		t.Fatal(err)
	}

	// 1. List devices initially empty
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodGet, "/Cast/Devices", nil), adminUser, "tok1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /Cast/Devices status=%d", rec.Code)
	}

	// 2. Discover (graceful even with unreachable SSDP)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Discover", nil), adminUser, "tok1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /Cast/Discover status=%d", rec.Code)
	}

	// 3. Admin-only manual device add & delete: non-admin gets 403
	addBody, _ := json.Marshal(map[string]any{"description_url": dlnaSrv.URL + "/desc.xml"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Devices/Manual", bytes.NewReader(addBody)), alice, "alice-tok"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin POST /Cast/Devices/Manual, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodDelete, "/Cast/Devices/test-tv-1", nil), alice, "alice-tok"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin DELETE /Cast/Devices/{Id}, got %d", rec.Code)
	}

	// Manual device add validation (admin): SSRF rejected (400), empty rejected (400), valid succeeds (201)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Devices/Manual", strings.NewReader(`{"description_url":"http://169.254.169.254/latest"}`)), adminUser, "tok1"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SSRF url, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Devices/Manual", strings.NewReader(`{"description_url":""}`)), adminUser, "tok1"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty url, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Devices/Manual", strings.NewReader(`{bad`)), adminUser, "tok1"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad json, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Devices/Manual", bytes.NewReader(addBody)), adminUser, "tok1"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /Cast/Devices/Manual status=%d body=%s", rec.Code, rec.Body.String())
	}
	var addResp struct {
		Device corecast.Device `json:"device"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &addResp)
	devID := addResp.Device.ID
	if devID != "test-tv-1" {
		t.Fatalf("expected device id test-tv-1, got %q", devID)
	}

	// 4. POST /Cast/Play denied for alice on restricted library item (403)
	playDenied, _ := json.Marshal(map[string]any{"device_id": devID, "item_id": movieRestricted.ID})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", bytes.NewReader(playDenied)), alice, "alice-tok"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted item, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 4b. POST /Cast/Play denied for EnableMediaPlayback=false user (403)
	playNoPolicy, _ := json.Marshal(map[string]any{"device_id": devID, "item_id": movieAllowed.ID})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", bytes.NewReader(playNoPolicy)), noPlayUser, "noplay-tok"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for EnableMediaPlayback=false user, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 4c. POST /Cast/Play rejected for non-playable item type Book (400)
	playBook, _ := json.Marshal(map[string]any{"device_id": devID, "item_id": bookItem.ID})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", bytes.NewReader(playBook)), alice, "alice-tok"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-playable Book item, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. POST /Cast/Play allowed for alice on allowed movie with start_position_ticks -> alice becomes active owner
	playOK, _ := json.Marshal(map[string]any{
		"device_id":            devID,
		"item_id":              movieAllowed.ID,
		"start_position_ticks": int64(60 * 1e7),
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", bytes.NewReader(playOK)), alice, "alice-tok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed movie play, got %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	uriPayload := lastURI
	mu.Unlock()
	if !strings.Contains(uriPayload, "/Videos/"+movieAllowed.ID+"/stream") || !strings.Contains(uriPayload, "api_key=alice-tok") {
		t.Fatalf("unexpected stream URL in SetAVTransportURI: %s", uriPayload)
	}

	// 5b. Cross-user ownership enforcement: bob gets 403 on Control & Status while alice is active owner
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{"device_id":"`+devID+`","command":"pause"}`)), bob, "bob-tok"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user POST /Cast/Control, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodGet, "/Cast/Devices/"+devID+"/Status", nil), bob, "bob-tok"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user GET /Cast/Devices/{Id}/Status, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Alice (active owner) can check status and CurrentURI MUST have api_key stripped!
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodGet, "/Cast/Devices/"+devID+"/Status", nil), alice, "alice-tok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for owner GET Status, got %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "api_key") || strings.Contains(rec.Body.String(), "super-secret-token") {
		t.Fatalf("CurrentURI leaked api_key in status JSON: %s", rec.Body.String())
	}
	var aliceStatus corecast.PlaybackStatus
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceStatus)
	if aliceStatus.CurrentURI != "http://example.local/Videos/1/stream" {
		t.Fatalf("expected sanitized CurrentURI without query/fragment, got %q", aliceStatus.CurrentURI)
	}

	// Alice stops playback -> clears active owner -> bob can now query status
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{"device_id":"`+devID+`","command":"stop"}`)), alice, "alice-tok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for owner stop, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodGet, "/Cast/Devices/"+devID+"/Status", nil), bob, "bob-tok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for bob GET Status after owner stopped, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Audio play as admin
	playAudio, _ := json.Marshal(map[string]any{"device_id": devID, "item_id": audioAllowed.ID})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", bytes.NewReader(playAudio)), adminUser, "admin-tok"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for audio play, got %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	audioPayload := lastURI
	mu.Unlock()
	if !strings.Contains(audioPayload, "/Audio/"+audioAllowed.ID+"/stream") {
		t.Fatalf("expected /Audio/ stream URL, got %s", audioPayload)
	}

	// Missing item / device / invalid JSON on Play
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", strings.NewReader(`{"device_id":"missing","item_id":"x"}`)), adminUser, "t"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing device, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", strings.NewReader(`{"device_id":"`+devID+`","item_id":"missing"}`)), adminUser, "t"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing item, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Play", strings.NewReader(`{}`)), adminUser, "t"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty play body, got %d", rec.Code)
	}

	// 6. POST /Cast/Control for all commands (admin always allowed)
	for _, cmd := range []string{
		`{"device_id":"` + devID + `","command":"play"}`,
		`{"device_id":"` + devID + `","command":"pause"}`,
		`{"device_id":"` + devID + `","command":"stop"}`,
		`{"device_id":"` + devID + `","command":"seek","position_seconds":42}`,
		`{"device_id":"` + devID + `","command":"volume","volume":65}`,
	} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(cmd)), adminUser, "t"))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /Cast/Control %s status=%d body=%s", cmd, rec.Code, rec.Body.String())
		}
	}
	// Invalid command & missing device
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{"device_id":"`+devID+`","command":"eject"}`)), adminUser, "t"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported command, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{"device_id":"missing","command":"play"}`)), adminUser, "t"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing device, got %d", rec.Code)
	}

	// 7. GET /Cast/Devices/{Id}/Status
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodGet, "/Cast/Devices/"+devID+"/Status", nil), adminUser, "t"))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET Status status=%d body=%s", rec.Code, rec.Body.String())
	}
	var status corecast.PlaybackStatus
	_ = json.Unmarshal(rec.Body.Bytes(), &status)
	if status.State != "PAUSED_PLAYBACK" || status.PositionSeconds != 90 || status.DurationSeconds != 600 {
		t.Fatalf("unexpected status response: %+v", status)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodGet, "/Cast/Devices/missing/Status", nil), adminUser, "t"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing device status, got %d", rec.Code)
	}

	// 8. DELETE /Cast/Devices/{Id}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodDelete, "/Cast/Devices/"+devID, nil), adminUser, "t"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE Device status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodDelete, "/Cast/Devices/"+devID, nil), adminUser, "t"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting already-deleted device, got %d", rec.Code)
	}
}

func TestCastHandlerHelpersAndErrorPaths(t *testing.T) {
	// New(nil, nil, nil) initializes default manager
	hNil := New(nil, nil, nil)
	hNil.mgr.SetAllowLoopbackForTest(true)
	mux := http.NewServeMux()
	hNil.RegisterRoutes(mux, AuthFuncs{})

	// Play when repo is nil -> 500 (after adding a device manually is skipped if device missing, so add via mgr)
	noVolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/desc.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(`<root><device><friendlyName>NoVol</friendlyName><UDN>uuid:novol</UDN><serviceList><service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>/avt</controlURL></service></serviceList></device></root>`))
		case "/avt":
			http.Error(w, "soap fail", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer noVolSrv.Close()

	hNil.mgr.SetHTTPClient(noVolSrv.Client())
	if _, err := hNil.mgr.AddManualDevice(context.Background(), noVolSrv.URL+"/desc.xml"); err != nil {
		t.Fatal(err)
	}

	// Play with nil repo -> 500
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Cast/Play", strings.NewReader(`{"device_id":"novol","item_id":"123"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for nil repo, got %d", rec.Code)
	}

	// Play invalid JSON -> 400
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Cast/Play", strings.NewReader(`{bad`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad json, got %d", rec.Code)
	}

	// Control invalid JSON -> 400, empty fields -> 400, volume without RenderingControl -> 400, SOAP 500 -> 502
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{bad`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad json, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty control body, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{"device_id":"novol","command":"volume","volume":50}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing RenderingControl, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Cast/Control", strings.NewReader(`{"device_id":"novol","command":"play"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when SOAP fails, got %d", rec.Code)
	}

	// Status when SOAP fails -> 502
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Cast/Devices/novol/Status", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for failed status SOAP, got %d", rec.Code)
	}

	// Manual device unreachable -> 502
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Cast/Devices/Manual", strings.NewReader(`{"description_url":"`+noVolSrv.URL+`/404"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for 404 description url, got %d", rec.Code)
	}

	// Helper unit checks: inferContentType, buildStreamURL (HTTPS + custom builder), extractToken, canUserAccessItem(nil), sanitizeCurrentURI
	for container, want := range map[string]string{
		"mp4": "video/mp4", "mkv": "video/x-matroska", "webm": "video/webm", "ts": "video/mp2t",
		"mp3": "audio/mpeg", "flac": "audio/flac", "m4a": "audio/mp4", "ogg": "audio/ogg", "wav": "audio/wav",
	} {
		if got := inferContentType(&sqlite.ItemRecord{Container: container}); got != want {
			t.Fatalf("inferContentType(%q) = %q, want %q", container, got, want)
		}
	}
	if got := inferContentType(&sqlite.ItemRecord{MediaType: "Audio"}); got != "audio/mpeg" {
		t.Fatalf("expected audio/mpeg fallback, got %q", got)
	}
	if got := inferContentType(&sqlite.ItemRecord{}); got != "video/mp4" {
		t.Fatalf("expected video/mp4 fallback, got %q", got)
	}
	if got := sanitizeCurrentURI(""); got != "" {
		t.Fatalf("expected empty sanitizeCurrentURI, got %q", got)
	}
	if got := sanitizeCurrentURI("://bad?api_key=secret"); got != "://bad" {
		t.Fatalf("expected fallback stripped query, got %q", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/Cast/Play?api_key=qtok", nil)
	req.Host = ""
	req.Header.Set("X-Forwarded-Proto", "https")
	if tok := hNil.extractToken(req); tok != "qtok" {
		t.Fatalf("expected extracted query token qtok, got %q", tok)
	}
	if u := hNil.buildStreamURL(req, &sqlite.ItemRecord{ID: "i1"}, "qtok"); !strings.HasPrefix(u, "https://localhost:8096/Videos/i1/stream?") {
		t.Fatalf("unexpected default https stream url: %s", u)
	}
	hNil.BuildStreamURL = func(_ *http.Request, item *sqlite.ItemRecord, _ string) string {
		return "http://custom/" + item.ID
	}
	if u := hNil.buildStreamURL(req, &sqlite.ItemRecord{ID: "i1"}, ""); u != "http://custom/i1" {
		t.Fatalf("expected custom stream url, got %s", u)
	}
	if hNil.canUserAccessItem(req, nil) {
		t.Fatal("expected false for nil item")
	}
	if !hNil.canUserAccessItem(req, &sqlite.ItemRecord{ID: "i1"}) {
		t.Fatal("expected true when users repo is nil in passthrough test")
	}
}
