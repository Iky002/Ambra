package simkl

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

type memSimklStore struct {
	mu   sync.Mutex
	cfgs map[string]sqlite.SimklConfig
}

func newMemSimklStore() *memSimklStore {
	return &memSimklStore{cfgs: make(map[string]sqlite.SimklConfig)}
}

func (s *memSimklStore) GetUserSimklConfig(_ context.Context, userID string) (*sqlite.SimklConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cfgs[userID]
	if !ok {
		return nil, nil
	}
	cp := c
	return &cp, nil
}

func (s *memSimklStore) SaveUserSimklConfig(_ context.Context, userID string, c sqlite.SimklConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfgs[userID] = c
	return nil
}

func (s *memSimklStore) UpdateUserSimklTokens(_ context.Context, userID, clientID, expectedRefreshToken, newAccessToken, newRefreshToken string, tokenExpiresAt int64) (bool, error) {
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

func (s *memSimklStore) delete(userID string) {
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
		"priority":     55,
		"base_url":     "https://attacker.invalid",
		"access_token": "should-ignore",
	}); err != nil {
		t.Fatal(err)
	}
	snap := p.snapshot()
	if !snap.enabled || snap.priority != 55 || snap.baseURL != defaultBaseURL {
		t.Fatalf("Configure leaked or failed: %+v", snap)
	}
	filtered := p.FilterServerConfig(map[string]any{
		"Enabled":       true,
		"Priority":      60,
		"client_id":     "strip-me",
		"client_secret": "strip-me",
		"access_token":  "strip-me",
		"base_url":      "https://evil.invalid",
	})
	if len(filtered) != 2 || filtered["enabled"] != true || filtered["priority"] != 60 {
		t.Fatalf("unexpected filtered config: %+v", filtered)
	}
}

func TestScrobbleAndSyncPayloadsHeadersAndQueryParams(t *testing.T) {
	type capturedReq struct {
		path    string
		query   url.Values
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
			query:   r.URL.Query(),
			headers: r.Header.Clone(),
			body:    string(raw),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	store := newMemSimklStore()
	_ = store.SaveUserSimklConfig(context.Background(), "u1", sqlite.SimklConfig{
		ClientID:         "simkl-cid",
		AccessToken:      "simkl-tok",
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

	// Verify headers and query params across all calls.
	for i, r := range reqs {
		if r.headers.Get("simkl-api-key") != "simkl-cid" {
			t.Fatalf("req %d missing simkl-api-key: %q", i, r.headers.Get("simkl-api-key"))
		}
		if r.headers.Get("Authorization") != "Bearer simkl-tok" {
			t.Fatalf("req %d missing Authorization: %q", i, r.headers.Get("Authorization"))
		}
		if r.query.Get("client_id") != "simkl-cid" || r.query.Get("app-name") != "ambra" {
			t.Fatalf("req %d missing required query params: %v", i, r.query)
		}
	}

	// Req 0: movie scrobble start
	if reqs[0].path != "/scrobble/start" || !strings.Contains(reqs[0].body, `"imdb":"tt1375666"`) || !strings.Contains(reqs[0].body, `"tmdb":27205`) {
		t.Fatalf("unexpected movie scrobble: %+v", reqs[0])
	}
	// Req 1: episode scrobble pause
	if reqs[1].path != "/scrobble/pause" || !strings.Contains(reqs[1].body, `"season":1,"number":3`) || !strings.Contains(reqs[1].body, `"tvdb":334824`) {
		t.Fatalf("unexpected episode scrobble: %+v", reqs[1])
	}
	// Req 3: SyncWatched includes skip_auto_watching=yes
	if reqs[3].path != "/sync/history" || reqs[3].query.Get("skip_auto_watching") != "yes" || !strings.Contains(reqs[3].body, `"seasons":[{"number":1,"episodes":[{"number":3}]}]`) {
		t.Fatalf("unexpected sync watched: %+v", reqs[3])
	}
	// Req 4: SyncUnwatched calls /sync/history/remove without skip_auto_watching
	if reqs[4].path != "/sync/history/remove" || reqs[4].query.Get("skip_auto_watching") != "" {
		t.Fatalf("unexpected sync unwatched: %+v", reqs[4])
	}
}

func TestDeviceAuthAndTokenRefresh(t *testing.T) {
	var pollStep atomic.Int32
	var refreshCount atomic.Int32
	var scrobbleAttempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device":
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.Form.Get("client_id") != "cid-dev" || !strings.Contains(r.Form.Get("scope"), "media:write") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "dev-code-123",
				"user_code":                 "ABCD-1234",
				"verification_uri":          "https://simkl.com/pin",
				"verification_uri_complete": "https://simkl.com/pin?code=ABCD-1234",
				"expires_in":                900,
				"interval":                  5,
			})
		case "/oauth2/token":
			_ = r.ParseForm()
			gt := r.Form.Get("grant_type")
			if gt == "urn:ietf:params:oauth:grant-type:device_code" {
				step := pollStep.Add(1)
				switch step {
				case 1:
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				case 2:
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"slow_down"}`))
				case 3:
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"expired_token"}`))
				case 4:
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"access_denied"}`))
				case 5:
					// Missing media:write scope -> rejected
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token": "read-only-tok",
						"scope":        "media:read",
					})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token":  "fresh-access",
						"refresh_token": "fresh-refresh",
						"expires_in":    604800,
						"scope":         "media:read media:write",
					})
				}
				return
			}
			if gt == "refresh_token" {
				refreshCount.Add(1)
				if r.Form.Get("refresh_token") != "old-refresh" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "rotated-access",
					"refresh_token": "rotated-refresh",
					"expires_in":    604800,
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		case "/scrobble/start":
			attempt := scrobbleAttempts.Add(1)
			if r.Header.Get("Authorization") == "Bearer expired-access" && attempt == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"token_expired"}`))
				return
			}
			if r.Header.Get("Authorization") != "Bearer rotated-access" {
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
	info, err := p.StartDeviceAuth(ctx, "cid-dev")
	if err != nil || info.DeviceCode != "dev-code-123" || info.UserCode != "ABCD-1234" || info.VerificationURLComplete != "https://simkl.com/pin?code=ABCD-1234" {
		t.Fatalf("StartDeviceAuth unexpected: %+v err=%v", info, err)
	}

	for _, want := range []string{"pending", "slow_down", "expired", "denied"} {
		res, err := p.PollDeviceToken(ctx, "cid-dev", "sec", info.DeviceCode)
		if err != nil || res.Status != want {
			t.Fatalf("PollDeviceToken want %s, got %+v err=%v", want, res, err)
		}
	}
	// Step 5: missing media:write scope returns error
	if _, err := p.PollDeviceToken(ctx, "cid-dev", "sec", info.DeviceCode); err == nil {
		t.Fatal("expected scope validation error when media:write missing")
	}
	// Step 6: authorized
	res, err := p.PollDeviceToken(ctx, "cid-dev", "sec", info.DeviceCode)
	if err != nil || res.Status != "authorized" || res.AccessToken != "fresh-access" || res.RefreshToken != "fresh-refresh" {
		t.Fatalf("PollDeviceToken authorized unexpected: %+v err=%v", res, err)
	}

	// Reactive 401 refresh + persistence
	store := newMemSimklStore()
	_ = store.SaveUserSimklConfig(ctx, "u1", sqlite.SimklConfig{
		ClientID:         "cid-dev",
		ClientSecret:     "sec",
		AccessToken:      "expired-access",
		RefreshToken:     "old-refresh",
		ScrobblePlayback: true,
		SyncWatched:      true,
	})
	p.SetUserConfigStore(store)

	movie := &sqlite.ItemRecord{ID: "m1", Type: "Movie", Name: "Matrix"}
	if err := p.ScrobbleStart(ctx, "u1", movie, nil, 10); err != nil {
		t.Fatalf("expected 401 retry with refreshed token to succeed, got %v", err)
	}
	if refreshCount.Load() != 1 || scrobbleAttempts.Load() != 2 {
		t.Fatalf("expected 1 refresh and 2 scrobble attempts, got refresh=%d attempts=%d", refreshCount.Load(), scrobbleAttempts.Load())
	}
	saved, _ := store.GetUserSimklConfig(ctx, "u1")
	if saved.AccessToken != "rotated-access" || saved.RefreshToken != "rotated-refresh" || saved.TokenExpiresAt == 0 {
		t.Fatalf("refreshed credentials not persisted: %+v", saved)
	}

	// Proactive refresh when within 1h of expiry.
	_ = store.SaveUserSimklConfig(ctx, "u2", sqlite.SimklConfig{
		ClientID:         "cid-dev",
		AccessToken:      "expiring-soon",
		RefreshToken:     "old-refresh",
		TokenExpiresAt:   time.Now().Unix() + 600,
		ScrobblePlayback: true,
	})
	if err := p.ScrobbleStart(ctx, "u2", movie, nil, 20); err != nil {
		t.Fatalf("proactive refresh scrobble failed: %v", err)
	}
	if refreshCount.Load() != 2 {
		t.Fatalf("expected proactive refresh count=2, got %d", refreshCount.Load())
	}

	// If user disconnects before refresh, RefreshAccessToken returns error cleanly without writing back.
	store.delete("u2")
	if _, err := p.RefreshAccessToken(ctx, "u2", "expiring-soon"); err == nil {
		t.Fatal("expected error refreshing disconnected user")
	}
}

func TestSubscribeEventsIntegration(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "simkl_events.db"))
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
	if err := userRepo.SaveUserSimklConfig(ctx, uid, sqlite.SimklConfig{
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
		ID: movieID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Dune", RuntimeTicks: &rt,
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
		t.Fatal("timed out waiting for Simkl /scrobble/start")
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
		if path != "/sync/history" {
			t.Fatalf("expected /sync/history, got %q", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Simkl /sync/history")
	}
}

func TestSimklEdgeCasesAndReviewRegressions(t *testing.T) {
	ctx := context.Background()

	// Payload guards: unindexed episodes and empty movies return nil.
	if buildScrobblePayload(nil, nil, 10) != nil {
		t.Fatal("expected nil for nil item")
	}
	if buildScrobblePayload(&sqlite.ItemRecord{Type: "Audio", Name: "Song"}, nil, 10) != nil {
		t.Fatal("expected nil for Audio item")
	}
	if buildScrobblePayload(&sqlite.ItemRecord{Type: "Movie", Name: "  "}, nil, 10) != nil {
		t.Fatal("expected nil for movie with no title and no IDs")
	}
	if buildScrobblePayload(&sqlite.ItemRecord{Type: "Episode", Name: "Ep"}, nil, 10) != nil {
		t.Fatal("expected nil for episode without season/episode numbers")
	}
	s1, e0 := 1, 0
	if buildScrobblePayload(&sqlite.ItemRecord{Type: "Episode", ParentIndexNumber: &s1, IndexNumber: &e0}, nil, 10) != nil {
		t.Fatal("expected nil for episode with number <= 0")
	}
	e1 := 1
	if buildScrobblePayload(&sqlite.ItemRecord{Type: "Episode", ParentIndexNumber: &s1, IndexNumber: &e1}, nil, 10) != nil {
		t.Fatal("expected nil for episode with empty show metadata")
	}
	if buildBatchSyncHistoryPayload(nil) != nil {
		t.Fatal("expected nil for empty batch")
	}
	// Show grouping fallback keys (tmdb, tvdb, imdb, title).
	if k := showGroupingKey(nil, nil, simklShow{IDs: &simklIDs{Tmdb: 1}}); k != "tmdb:1" {
		t.Fatalf("unexpected tmdb key: %q", k)
	}
	if k := showGroupingKey(nil, nil, simklShow{IDs: &simklIDs{Tvdb: 2}}); k != "tvdb:2" {
		t.Fatalf("unexpected tvdb key: %q", k)
	}
	if k := showGroupingKey(nil, nil, simklShow{IDs: &simklIDs{Imdb: "tt1"}}); k != "imdb:tt1" {
		t.Fatalf("unexpected imdb key: %q", k)
	}
	if k := showGroupingKey(nil, nil, simklShow{Title: "Lost", Year: 2004}); k != "title:lost:2004" {
		t.Fatalf("unexpected title key: %q", k)
	}

	var refreshHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device":
			// Non-HTTPS URLs must be stripped.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "d1",
				"user_code":                 "U1",
				"verification_uri":          "http://insecure.invalid/pin",
				"verification_uri_complete": "javascript:alert(1)",
			})
		case "/oauth2/token":
			refreshHits.Add(1)
			// Omit expires_in to verify TokenExpiresAt is reset to 0.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "still-rejected-tok",
				"refresh_token": "ref-2",
			})
		case "/scrobble/start":
			// Always 401 -> after proactive refresh, must NOT double-refresh!
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"revoked"}`))
		}
	}))
	defer srv.Close()

	p := New()
	p.SetBaseURL(srv.URL)
	p.SetHTTPClient(srv.Client())
	p.SetMinWriteInterval(0)
	_ = p.Configure(map[string]any{"enabled": true})

	// Empty client ID / device code validation.
	if _, err := p.StartDeviceAuth(ctx, " "); err == nil {
		t.Fatal("expected error for blank client_id")
	}
	if _, err := p.PollDeviceToken(ctx, "", "", ""); err == nil {
		t.Fatal("expected error for blank device token params")
	}

	info, err := p.StartDeviceAuth(ctx, "cid")
	if err != nil {
		t.Fatalf("StartDeviceAuth: %v", err)
	}
	if info.VerificationURL != "" || info.VerificationURLComplete != "" {
		t.Fatalf("non-HTTPS verification URLs must be stripped, got %+v", info)
	}

	store := newMemSimklStore()
	_ = store.SaveUserSimklConfig(ctx, "u1", sqlite.SimklConfig{
		ClientID:         "cid",
		AccessToken:      "old-tok",
		RefreshToken:     "ref-1",
		TokenExpiresAt:   time.Now().Unix() + 10, // triggers proactive refresh
		ScrobblePlayback: true,
	})
	p.SetUserConfigStore(store)

	movie := &sqlite.ItemRecord{ID: "m1", Type: "Movie", Name: "Tenet"}
	if err := p.ScrobbleStart(ctx, "u1", movie, nil, 10); err == nil {
		t.Fatal("expected 401 error")
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("expected exactly 1 refresh (no double-refresh on 401), got %d", refreshHits.Load())
	}
	saved, _ := store.GetUserSimklConfig(ctx, "u1")
	if saved.TokenExpiresAt != 0 || saved.RefreshToken != "ref-2" {
		t.Fatalf("omitted expires_in must reset TokenExpiresAt to 0: %+v", saved)
	}

	// Already-refreshed short-circuit inside RefreshAccessToken.
	if reused, err := p.RefreshAccessToken(ctx, "u1", "stale-tok"); err != nil || reused.accessToken != "still-rejected-tok" {
		t.Fatalf("expected reuse of already-refreshed token, got %+v %v", reused, err)
	}
}

func TestSimklErrorAndLifecycleBranches(t *testing.T) {
	ctx := context.Background()
	p := New()
	p.SetBaseURL("  ")
	p.SetHTTPClient(nil)
	p.SetMinWriteInterval(0)

	// Disabled plugin & unconfigured user skip cleanly.
	movie := &sqlite.ItemRecord{ID: "m1", Type: "Movie", Name: "Dune"}
	if err := p.ScrobbleStart(ctx, "u1", movie, nil, 10); err != nil {
		t.Fatalf("disabled scrobble should return nil: %v", err)
	}
	if err := p.SyncWatched(ctx, "u1", movie, nil); err != nil {
		t.Fatalf("disabled sync should return nil: %v", err)
	}

	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device":
			switch mode.Load() {
			case 1:
				w.WriteHeader(http.StatusInternalServerError)
			case 2:
				_, _ = w.Write([]byte(`not-json`))
			default:
				_, _ = w.Write([]byte(`{"device_code":""}`))
			}
		case "/oauth2/token":
			switch mode.Load() {
			case 1:
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
			case 3:
				_, _ = w.Write([]byte(`not-json`))
			case 4:
				_, _ = w.Write([]byte(`{"access_token":""}`))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "new-tok", "expires_in": 3600})
			}
		case "/scrobble/start", "/scrobble/pause", "/scrobble/stop":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	p.SetBaseURL(srv.URL)
	p.SetHTTPClient(srv.Client())
	store := newMemSimklStore()
	_ = store.SaveUserSimklConfig(ctx, "u1", sqlite.SimklConfig{
		ClientID: "cid", AccessToken: "tok", RefreshToken: "ref", ScrobblePlayback: true, SyncWatched: true,
	})
	p.SetUserConfigStore(store)
	_ = p.Configure(map[string]any{"enabled": true})

	// Nil payload returns nil without calling server.
	if err := p.ScrobbleStart(ctx, "u1", nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.SyncWatched(ctx, "u1", nil, nil); err != nil {
		t.Fatal(err)
	}
	// Canceled context returns error before HTTP call.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.ScrobbleStart(cCtx, "u1", movie, nil, 10); err == nil {
		t.Fatal("expected canceled error")
	}
	if err := p.SyncWatched(cCtx, "u1", movie, nil); err == nil {
		t.Fatal("expected canceled error")
	}

	// Device auth error branches.
	for _, m := range []int32{1, 2, 3} {
		mode.Store(m)
		if _, err := p.StartDeviceAuth(ctx, "cid"); err == nil {
			t.Fatalf("expected StartDeviceAuth error for mode %d", m)
		}
	}
	// PollDeviceToken 429 -> slow_down, 500 -> error.
	mode.Store(1)
	if res, err := p.PollDeviceToken(ctx, "cid", "", "dev"); err != nil || res.Status != "slow_down" {
		t.Fatalf("expected slow_down on 429, got %+v %v", res, err)
	}
	mode.Store(2)
	if _, err := p.PollDeviceToken(ctx, "cid", "", "dev"); err == nil {
		t.Fatal("expected error on 500 PollDeviceToken")
	}

	// RefreshAccessToken error branches (500, bad json, empty access_token, missing store).
	for _, m := range []int32{2, 3, 4} {
		mode.Store(m)
		if _, err := p.RefreshAccessToken(ctx, "u1", "tok"); err == nil {
			t.Fatalf("expected RefreshAccessToken error for mode %d", m)
		}
	}
	if _, err := New().RefreshAccessToken(ctx, "u1", "tok"); err == nil {
		t.Fatal("expected error with nil store")
	}
	// SubscribeEvents pause + stop actions.
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "simkl_ps.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	libRepo := sqlite.NewLibraryRepo(db)
	lib, _ := libRepo.CreateLibrary(ctx, "M", "movies", []string{"/m"})
	rt := int64(1000)
	mid := guid.New()
	_ = libRepo.UpsertItem(ctx, &sqlite.ItemRecord{ID: mid, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "X", RuntimeTicks: &rt})
	bus := eventbus.New()
	stop := p.SubscribeEvents(bus, libRepo)
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackProgress, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: mid, PositionTicks: 200, RuntimeTicks: rt, IsPaused: true}})
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackStop, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: mid, PositionTicks: 900, RuntimeTicks: rt, Played: true}})
	time.Sleep(80 * time.Millisecond)
	stop()
}


