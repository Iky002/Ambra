package wetrakr

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type memWeTrakrStore struct {
	mu   sync.Mutex
	cfgs map[string]sqlite.WeTrakrConfig
}

func newMemWeTrakrStore() *memWeTrakrStore {
	return &memWeTrakrStore{cfgs: make(map[string]sqlite.WeTrakrConfig)}
}

func (s *memWeTrakrStore) GetUserWeTrakrConfig(_ context.Context, userID string) (*sqlite.WeTrakrConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cfgs[userID]
	if !ok {
		return nil, nil
	}
	cp := c
	return &cp, nil
}

func (s *memWeTrakrStore) SaveUserWeTrakrConfig(_ context.Context, userID string, c sqlite.WeTrakrConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfgs[userID] = c
	return nil
}

func (s *memWeTrakrStore) UpdateUserWeTrakrTokens(_ context.Context, userID, clientID, expectedRefreshToken, newAccessToken, newRefreshToken string, tokenExpiresAt int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.cfgs[userID]
	if !ok || cur.ClientID != clientID || cur.RefreshToken != expectedRefreshToken {
		return false, nil
	}
	cur.AccessToken = newAccessToken
	cur.RefreshToken = newRefreshToken
	cur.TokenExpiresAt = tokenExpiresAt
	s.cfgs[userID] = cur
	return true, nil
}

func (s *memWeTrakrStore) delete(userID string) {
	s.mu.Lock()
	delete(s.cfgs, userID)
	s.mu.Unlock()
}

func TestManifestConfigureAndFilterServerConfig(t *testing.T) {
	p := New()
	m := p.Manifest()
	if m.ID != PluginID || m.Enabled || m.Priority != defaultPriority || !m.BuiltIn {
		t.Fatalf("unexpected default manifest: %+v", m)
	}
	def := p.DefaultConfig()
	if def["enabled"] != false || def["priority"] != defaultPriority {
		t.Fatalf("unexpected default config: %+v", def)
	}
	if err := p.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(map[string]any{
		"enabled":      true,
		"priority":     48,
		"base_url":     "https://attacker.invalid",
		"access_token": "ignored",
	}); err != nil {
		t.Fatal(err)
	}
	snap := p.snapshot()
	if !snap.enabled || snap.priority != 48 || snap.baseURL != defaultBaseURL {
		t.Fatalf("Configure failed or leaked: %+v", snap)
	}
	filtered := p.FilterServerConfig(map[string]any{
		"Enabled":      true,
		"Priority":     50,
		"client_id":    "strip",
		"access_token": "strip",
		"base_url":     "https://evil.invalid",
	})
	if len(filtered) != 2 || filtered["enabled"] != true || filtered["priority"] != 50 {
		t.Fatalf("unexpected filtered config: %+v", filtered)
	}
}

func TestScrobbleAndSyncTrackingPayloadsAndHeaders(t *testing.T) {
	type capturedReq struct {
		path    string
		headers http.Header
		body    string
	}
	var mu sync.Mutex
	var reqs []capturedReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, capturedReq{
			path:    r.URL.Path,
			headers: r.Header.Clone(),
			body:    string(raw),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	store := newMemWeTrakrStore()
	_ = store.SaveUserWeTrakrConfig(context.Background(), "u1", sqlite.WeTrakrConfig{
		ClientID:         "wt-cid",
		AccessToken:      "wt-tok",
		ScrobblePlayback: true,
		SyncWatched:      true,
	})

	p := New()
	p.SetBaseURL(srv.URL)
	p.SetHTTPClient(srv.Client())
	p.SetMinWriteInterval(0)
	p.SetUserConfigStore(store)
	_ = p.Configure(map[string]any{"enabled": true})

	year := 2010
	movie := &sqlite.ItemRecord{
		ID:             "m1",
		Type:           "Movie",
		Name:           "Inception",
		ProductionYear: &year,
		Extra:          sqlite.ItemExtra{ProviderIDs: map[string]string{"imdb": "1375666", "tmdb": "27205"}},
	}
	movieNoIDs := &sqlite.ItemRecord{ID: "m2", Type: "Movie", Name: "Home Video"}
	showYear := 2017
	s1, e3 := 1, 3
	series := &sqlite.ItemRecord{
		ID:             "ser1",
		Type:           "Series",
		Name:           "Dark",
		ProductionYear: &showYear,
		Extra:          sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "70523", "tvdb": "334824"}},
	}
	ep := &sqlite.ItemRecord{
		ID:                "ep3",
		Type:              "Episode",
		SeriesID:          "ser1",
		Name:              "Past and Present",
		ParentIndexNumber: &s1,
		IndexNumber:       &e3,
	}

	ctx := context.Background()
	// Movie without external IDs is skipped cleanly with no HTTP request.
	if err := p.ScrobbleStart(ctx, "u1", movieNoIDs, nil, 10); err != nil {
		t.Fatalf("expected nil for movie without IDs, got %v", err)
	}
	if err := p.ScrobbleStart(ctx, "u1", movie, nil, 12.5); err != nil {
		t.Fatalf("ScrobbleStart movie: %v", err)
	}
	if err := p.ScrobblePause(ctx, "u1", ep, series, 45.0); err != nil {
		t.Fatalf("ScrobblePause episode: %v", err)
	}
	if err := p.ScrobbleStop(ctx, "u1", ep, series, 92.0); err != nil {
		t.Fatalf("ScrobbleStop episode: %v", err)
	}
	if err := p.SyncWatched(ctx, "u1", ep, series); err != nil {
		t.Fatalf("SyncWatched episode: %v", err)
	}
	if err := p.SyncUnwatched(ctx, "u1", movie, nil); err != nil {
		t.Fatalf("SyncUnwatched movie: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 5 {
		t.Fatalf("expected 5 requests, got %d", len(reqs))
	}

	for i, r := range reqs {
		if r.headers.Get("wetrakr-api-version") != "1" {
			t.Fatalf("req %d missing wetrakr-api-version: %q", i, r.headers.Get("wetrakr-api-version"))
		}
		if r.headers.Get("wetrakr-api-key") != "wt-cid" {
			t.Fatalf("req %d missing wetrakr-api-key: %q", i, r.headers.Get("wetrakr-api-key"))
		}
		if r.headers.Get("Authorization") != "Bearer wt-tok" {
			t.Fatalf("req %d missing Authorization: %q", i, r.headers.Get("Authorization"))
		}
	}

	// Req 0: movie scrobble includes app_version + normalized tt imdb + tmdb int
	if reqs[0].path != "/scrobble/start" || !strings.Contains(reqs[0].body, `"app_version":"Ambra"`) || !strings.Contains(reqs[0].body, `"imdb":"tt1375666"`) {
		t.Fatalf("unexpected movie scrobble: %+v", reqs[0])
	}
	// Req 3: SyncWatched uses POST /sync/tracking with status=watched, tracked_at, and Idempotency-Key
	if reqs[3].path != "/sync/tracking" || reqs[3].headers.Get("Idempotency-Key") == "" ||
		!strings.Contains(reqs[3].body, `"status":"watched"`) || !strings.Contains(reqs[3].body, `"tracked_at":"`) {
		t.Fatalf("unexpected sync watched: %+v", reqs[3])
	}
	// Req 4: SyncUnwatched uses POST /sync/tracking/remove/all with status=watched and Idempotency-Key
	if reqs[4].path != "/sync/tracking/remove/all" || reqs[4].headers.Get("Idempotency-Key") == "" ||
		!strings.Contains(reqs[4].body, `"status":"watched"`) || strings.Contains(reqs[4].body, `"tracked_at"`) {
		t.Fatalf("unexpected sync unwatched: %+v", reqs[4])
	}
}

func TestDeviceAuthAndRotatingRefreshToken(t *testing.T) {
	var pollStep atomic.Int32
	var refreshCount atomic.Int32
	var scrobbleAttempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/device/code":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["client_id"] != "wt-app" || r.Header.Get("wetrakr-api-version") != "1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "wt-dev-123",
				"user_code":        "WTRK-99",
				"verification_url": "https://wetrakr.com/activate",
				"expires_in":       600,
				"interval":         5,
			})
		case "/oauth/device/token":
			step := pollStep.Add(1)
			switch step {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"slow_down"}`))
			case 3:
				w.WriteHeader(http.StatusGone)
				_, _ = w.Write([]byte(`{"error":"expired_token"}`))
			case 4:
				w.WriteHeader(http.StatusTeapot)
				_, _ = w.Write([]byte(`{"error":"access_denied"}`))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":      "wt-access-1",
					"new_refresh_token": "wt-refresh-1",
					"expires_in":        7200,
				})
			}
		case "/oauth/token/refresh":
			refreshCount.Add(1)
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["refresh_token"] != "wt-refresh-old" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":      "wt-access-rotated",
				"new_refresh_token": "wt-refresh-rotated",
				"expires_in":        86400,
			})
		case "/scrobble/start":
			attempt := scrobbleAttempts.Add(1)
			if r.Header.Get("Authorization") == "Bearer wt-access-expired" && attempt == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer wt-access-rotated" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetBaseURL(srv.URL)
	p.SetHTTPClient(srv.Client())
	p.SetMinWriteInterval(0)
	_ = p.Configure(map[string]any{"enabled": true})

	ctx := context.Background()
	info, err := p.StartDeviceAuth(ctx, "wt-app")
	if err != nil || info.DeviceCode != "wt-dev-123" || info.UserCode != "WTRK-99" ||
		info.VerificationURLComplete != "https://wetrakr.com/activate?code=WTRK-99" {
		t.Fatalf("StartDeviceAuth unexpected: %+v err=%v", info, err)
	}

	for _, want := range []string{"pending", "slow_down", "expired", "denied"} {
		res, err := p.PollDeviceToken(ctx, "wt-app", info.DeviceCode)
		if err != nil || res.Status != want {
			t.Fatalf("PollDeviceToken want %s, got %+v err=%v", want, res, err)
		}
	}
	res, err := p.PollDeviceToken(ctx, "wt-app", info.DeviceCode)
	if err != nil || res.Status != "authorized" || res.AccessToken != "wt-access-1" || res.RefreshToken != "wt-refresh-1" {
		t.Fatalf("PollDeviceToken authorized unexpected: %+v err=%v", res, err)
	}

	// Reactive 401 rotation + persistence
	store := newMemWeTrakrStore()
	_ = store.SaveUserWeTrakrConfig(ctx, "u1", sqlite.WeTrakrConfig{
		ClientID:         "wt-app",
		AccessToken:      "wt-access-expired",
		RefreshToken:     "wt-refresh-old",
		ScrobblePlayback: true,
		SyncWatched:      true,
	})
	p.SetUserConfigStore(store)

	movie := &sqlite.ItemRecord{
		ID:    "m1",
		Type:  "Movie",
		Name:  "Matrix",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "603"}},
	}
	if err := p.ScrobbleStart(ctx, "u1", movie, nil, 15); err != nil {
		t.Fatalf("expected 401 retry with rotated refresh token to succeed, got %v", err)
	}
	if refreshCount.Load() != 1 || scrobbleAttempts.Load() != 2 {
		t.Fatalf("expected 1 refresh and 2 scrobble attempts, got refresh=%d attempts=%d", refreshCount.Load(), scrobbleAttempts.Load())
	}
	saved, _ := store.GetUserWeTrakrConfig(ctx, "u1")
	if saved.AccessToken != "wt-access-rotated" || saved.RefreshToken != "wt-refresh-rotated" || saved.TokenExpiresAt == 0 {
		t.Fatalf("rotated WeTrakr credentials not persisted: %+v", saved)
	}

	// Proactive refresh when within 1 hour of expiry.
	_ = store.SaveUserWeTrakrConfig(ctx, "u2", sqlite.WeTrakrConfig{
		ClientID:         "wt-app",
		AccessToken:      "wt-expiring-soon",
		RefreshToken:     "wt-refresh-old",
		TokenExpiresAt:   time.Now().Unix() + 300,
		ScrobblePlayback: true,
	})
	if err := p.ScrobbleStart(ctx, "u2", movie, nil, 25); err != nil {
		t.Fatalf("proactive refresh failed: %v", err)
	}
	if refreshCount.Load() != 2 {
		t.Fatalf("expected refresh count=2, got %d", refreshCount.Load())
	}

	// Disconnected user refresh fails cleanly without re-creating row.
	store.delete("u2")
	if _, err := p.RefreshAccessToken(ctx, "u2", "wt-expiring-soon"); err == nil {
		t.Fatal("expected error refreshing disconnected user")
	}
}

func TestSubscribeEventsIntegration(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "wetrakr_events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	userRepo := sqlite.NewUserRepo(db)
	libRepo := sqlite.NewLibraryRepo(db)
	uid := guid.New()
	if err := userRepo.CreateUser(ctx, &sqlite.UserRecord{ID: uid, Name: "alice"}); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SaveUserWeTrakrConfig(ctx, uid, sqlite.WeTrakrConfig{
		ClientID:         "cid",
		AccessToken:      "tok",
		ScrobblePlayback: true,
		SyncWatched:      true,
	}); err != nil {
		t.Fatal(err)
	}

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{"/movies"})
	if err != nil {
		t.Fatal(err)
	}
	rt := int64(10000)
	movieID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: movieID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Dune",
		RuntimeTicks: &rt, Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "438631"}},
	}); err != nil {
		t.Fatal(err)
	}

	hitCh := make(chan string, 5)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCh <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p := New()
	p.SetBaseURL(srv.URL)
	p.SetHTTPClient(srv.Client())
	p.SetMinWriteInterval(0)
	p.SetUserConfigStore(userRepo)
	_ = p.Configure(map[string]any{"enabled": true})

	bus := eventbus.New()
	stop := p.SubscribeEvents(bus, libRepo)
	defer stop()

	bus.Publish(ctx, eventbus.Event{
		Type:    eventbus.EventPlaybackStart,
		Payload: session.PlaybackEventPayload{UserId: uid, ItemId: movieID, PositionTicks: 1000, RuntimeTicks: rt},
	})
	select {
	case path := <-hitCh:
		if path != "/scrobble/start" {
			t.Fatalf("expected /scrobble/start, got %q", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WeTrakr /scrobble/start")
	}

	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       uid,
			ChangeReason: "TogglePlayed",
			UserDataList: []session.UserDataChangedEntry{{ItemId: movieID, Played: true}},
		},
	})
	select {
	case path := <-hitCh:
		if path != "/sync/tracking" {
			t.Fatalf("expected /sync/tracking, got %q", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WeTrakr /sync/tracking")
	}
}

func TestWeTrakrEdgeCasesAndReviewRegressions(t *testing.T) {
	ctx := context.Background()

	// Payload guards.
	if buildScrobblePayload(nil, nil, 10) != nil {
		t.Fatal("expected nil for nil item")
	}
	if buildScrobblePayload(&sqlite.ItemRecord{Type: "Audio", Name: "Song"}, nil, 10) != nil {
		t.Fatal("expected nil for Audio")
	}
	s1, e0 := 1, 0
	if buildScrobblePayload(&sqlite.ItemRecord{Type: "Episode", ParentIndexNumber: &s1, IndexNumber: &e0}, &sqlite.ItemRecord{ID: "s1"}, 10) != nil {
		t.Fatal("expected nil for episode without positive number")
	}
	if buildBatchTrackingPayload(nil, "") != nil {
		t.Fatal("expected nil for empty batch")
	}
	if k := showKey(nil, wetrakrIDs{Tmdb: 1}); k != "tmdb:1" {
		t.Fatalf("unexpected tmdb key: %q", k)
	}
	if k := showKey(nil, wetrakrIDs{Tvdb: 2}); k != "tvdb:2" {
		t.Fatalf("unexpected tvdb key: %q", k)
	}
	if k := showKey(nil, wetrakrIDs{Imdb: "tt9"}); k != "imdb:tt9" {
		t.Fatalf("unexpected imdb key: %q", k)
	}
	if got := appendCodeParam("http://insecure.invalid", "CODE"); got != "" {
		t.Fatalf("appendCodeParam must reject non-HTTPS URL, got %q", got)
	}

	var refreshHits atomic.Int32
	var lastIdemKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "d1",
				"user_code":        "U1",
				"verification_url": "http://insecure.invalid/activate",
			})
		case "/oauth/device/token":
			// Explicit non-pending 400 error MUST fail rather than returning pending!
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		case "/oauth/token/refresh":
			refreshHits.Add(1)
			// Omit expires_in to verify TokenExpiresAt is reset to 0.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "still-401-tok",
				"refresh_token": "wt-ref-2",
			})
		case "/scrobble/start":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"revoked"}`))
		case "/sync/tracking":
			lastIdemKey = r.Header.Get("Idempotency-Key")
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetBaseURL(srv.URL)
	p.SetHTTPClient(srv.Client())
	p.SetMinWriteInterval(0)
	_ = p.Configure(map[string]any{"enabled": true})

	if _, err := p.StartDeviceAuth(ctx, " "); err == nil {
		t.Fatal("expected error for blank client_id")
	}
	if _, err := p.PollDeviceToken(ctx, "", ""); err == nil {
		t.Fatal("expected error for blank PollDeviceToken params")
	}
	info, err := p.StartDeviceAuth(ctx, "cid")
	if err != nil || info.VerificationURL != "" || info.VerificationURLComplete != "" {
		t.Fatalf("non-HTTPS verification URL must be stripped: %+v err=%v", info, err)
	}
	if _, err := p.PollDeviceToken(ctx, "cid", "d1"); err == nil {
		t.Fatal("explicit 400 invalid_client must return error, not pending")
	}

	store := newMemWeTrakrStore()
	_ = store.SaveUserWeTrakrConfig(ctx, "u1", sqlite.WeTrakrConfig{
		ClientID:         "cid",
		AccessToken:      "old-tok",
		RefreshToken:     "wt-ref-1",
		TokenExpiresAt:   time.Now().Unix() + 10,
		ScrobblePlayback: true,
		SyncWatched:      true,
	})
	p.SetUserConfigStore(store)

	movie := &sqlite.ItemRecord{ID: "m1", Type: "Movie", Name: "Tenet", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "577922"}}}
	if err := p.ScrobbleStart(ctx, "u1", movie, nil, 10); err == nil {
		t.Fatal("expected 401 error")
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("expected exactly 1 refresh (no double-refresh on 401), got %d", refreshHits.Load())
	}
	saved, _ := store.GetUserWeTrakrConfig(ctx, "u1")
	if saved.TokenExpiresAt != 0 || saved.RefreshToken != "wt-ref-2" {
		t.Fatalf("omitted expires_in must reset TokenExpiresAt to 0: %+v", saved)
	}
	if reused, err := p.RefreshAccessToken(ctx, "u1", "stale-tok"); err != nil || reused.accessToken != "still-401-tok" {
		t.Fatalf("expected reuse of already-refreshed token, got %+v %v", reused, err)
	}

	// Verify dashed UUID Idempotency-Key on /sync/tracking.
	if err := p.SyncWatched(ctx, "u1", movie, nil); err != nil {
		t.Fatalf("SyncWatched failed: %v", err)
	}
	if len(lastIdemKey) != 36 || strings.Count(lastIdemKey, "-") != 4 {
		t.Fatalf("expected RFC 4122 dashed UUID Idempotency-Key, got %q", lastIdemKey)
	}
}

func TestWeTrakrErrorAndLifecycleBranches(t *testing.T) {
	ctx := context.Background()
	p := New()
	p.SetBaseURL("  ")
	p.SetHTTPClient(nil)
	p.SetMinWriteInterval(0)

	movie := &sqlite.ItemRecord{ID: "m1", Type: "Movie", Name: "Dune", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "438631"}}}
	if err := p.ScrobbleStart(ctx, "u1", movie, nil, 10); err != nil {
		t.Fatalf("disabled scrobble should return nil: %v", err)
	}
	if err := p.SyncWatched(ctx, "u1", movie, nil); err != nil {
		t.Fatalf("disabled sync should return nil: %v", err)
	}

	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/device/code":
			switch mode.Load() {
			case 1:
				w.WriteHeader(http.StatusInternalServerError)
			case 2:
				_, _ = w.Write([]byte(`not-json`))
			default:
				_, _ = w.Write([]byte(`{"device_code":""}`))
			}
		case "/oauth/device/token":
			switch mode.Load() {
			case 1:
				w.WriteHeader(http.StatusBadRequest) // bodyless 400 -> pending
			case 2:
				w.WriteHeader(http.StatusNotFound) // 404 -> expired
			case 3:
				w.WriteHeader(http.StatusTooManyRequests) // 429 -> slow_down
			case 4:
				w.WriteHeader(http.StatusTeapot) // 418 -> denied
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		case "/oauth/token/refresh":
			switch mode.Load() {
			case 1:
				w.WriteHeader(http.StatusInternalServerError)
			case 2:
				_, _ = w.Write([]byte(`not-json`))
			default:
				_, _ = w.Write([]byte(`{"access_token":""}`))
			}
		case "/scrobble/start", "/scrobble/pause", "/scrobble/stop":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	p.SetBaseURL(srv.URL)
	p.SetHTTPClient(srv.Client())
	store := newMemWeTrakrStore()
	_ = store.SaveUserWeTrakrConfig(ctx, "u1", sqlite.WeTrakrConfig{
		ClientID: "cid", AccessToken: "tok", RefreshToken: "ref", ScrobblePlayback: true, SyncWatched: true,
	})
	p.SetUserConfigStore(store)
	_ = p.Configure(map[string]any{"enabled": true})

	if err := p.ScrobbleStart(ctx, "u1", nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.SyncWatched(ctx, "u1", nil, nil); err != nil {
		t.Fatal(err)
	}
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.ScrobbleStart(cCtx, "u1", movie, nil, 10); err == nil {
		t.Fatal("expected canceled error")
	}
	if err := p.SyncWatched(cCtx, "u1", movie, nil); err == nil {
		t.Fatal("expected canceled error")
	}

	for _, m := range []int32{1, 2, 3} {
		mode.Store(m)
		if _, err := p.StartDeviceAuth(ctx, "cid"); err == nil {
			t.Fatalf("expected StartDeviceAuth error for mode %d", m)
		}
	}
	for tcMode, want := range map[int32]string{1: "pending", 2: "expired", 3: "slow_down", 4: "denied"} {
		mode.Store(tcMode)
		res, err := p.PollDeviceToken(ctx, "cid", "dev")
		if err != nil || res.Status != want {
			t.Fatalf("PollDeviceToken mode %d: got %+v %v want %s", tcMode, res, err, want)
		}
	}
	mode.Store(5)
	if _, err := p.PollDeviceToken(ctx, "cid", "dev"); err == nil {
		t.Fatal("expected error on 500 PollDeviceToken")
	}

	for _, m := range []int32{1, 2, 3} {
		mode.Store(m)
		if _, err := p.RefreshAccessToken(ctx, "u1", "tok"); err == nil {
			t.Fatalf("expected RefreshAccessToken error for mode %d", m)
		}
	}
	if _, err := New().RefreshAccessToken(ctx, "u1", "tok"); err == nil {
		t.Fatal("expected error with nil store")
	}

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "wt_ps.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libRepo := sqlite.NewLibraryRepo(db)
	lib, _ := libRepo.CreateLibrary(ctx, "M", "movies", []string{"/m"})
	rt := int64(1000)
	mid := guid.New()
	_ = libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: mid, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "X",
		RuntimeTicks: &rt, Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "123"}},
	})
	bus := eventbus.New()
	stop := p.SubscribeEvents(bus, libRepo)
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackProgress, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: mid, PositionTicks: 200, RuntimeTicks: rt, IsPaused: true}})
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackStop, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: mid, PositionTicks: 900, RuntimeTicks: rt, Played: true}})
	time.Sleep(80 * time.Millisecond)
	stop()
}


