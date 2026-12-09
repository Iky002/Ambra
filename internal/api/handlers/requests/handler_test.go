package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/rankings"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins/arr"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type stubNotifier struct {
	mu          sync.Mutex
	userNotifs  []string
	adminNotifs []string
}

func (n *stubNotifier) NotifyUser(_ context.Context, userID, title, body, _ string) error {
	n.mu.Lock()
	n.userNotifs = append(n.userNotifs, userID+":"+title+":"+body)
	n.mu.Unlock()
	return nil
}

func (n *stubNotifier) NotifyAdmins(_ context.Context, title, body, _ string) error {
	n.mu.Lock()
	n.adminNotifs = append(n.adminNotifs, title+":"+body)
	n.mu.Unlock()
	return nil
}

type testEnv struct {
	store       *sqlite.Store
	repo        *sqlite.LibraryRepo
	users       *sqlite.UserRepo
	arrPlugin   *arr.Plugin
	rankingsSvc *rankings.Service
	notifier    *stubNotifier
	handler     *Handler
	mux         *http.ServeMux
	adminUser   *sqlite.UserRecord
	regularUser *sqlite.UserRecord
	otherUser   *sqlite.UserRecord
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "requests_handler.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	repo := sqlite.NewLibraryRepo(st)
	users := sqlite.NewUserRepo(st)
	arrPlugin := arr.New()
	rankingsSvc := rankings.New(st, nil, rankings.Options{})
	notif := &stubNotifier{}

	adminUser := &sqlite.UserRecord{
		ID:      guid.Normalize("admin-1"),
		Name:    "admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
	}
	regularUser := &sqlite.UserRecord{
		ID:      guid.Normalize("user-1"),
		Name:    "alice",
		IsAdmin: false,
		Policy:  sqlite.DefaultUserPolicy(false),
	}
	otherUser := &sqlite.UserRecord{
		ID:      guid.Normalize("user-2"),
		Name:    "bob",
		IsAdmin: false,
		Policy:  sqlite.DefaultUserPolicy(false),
	}
	for _, u := range []*sqlite.UserRecord{adminUser, regularUser, otherUser} {
		if err := users.CreateUser(context.Background(), u); err != nil {
			t.Fatalf("create test user %s: %v", u.Name, err)
		}
	}

	h := New(st, repo, users, arrPlugin, rankingsSvc, notif)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	return &testEnv{
		store:       st,
		repo:        repo,
		users:       users,
		arrPlugin:   arrPlugin,
		rankingsSvc: rankingsSvc,
		notifier:    notif,
		handler:     h,
		mux:         mux,
		adminUser:   adminUser,
		regularUser: regularUser,
		otherUser:   otherUser,
	}
}

func (e *testEnv) doReq(t *testing.T, method, path string, body any, user *sqlite.UserRecord) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if user != nil {
		ac := &middleware.AuthContext{User: user}
		req = req.WithContext(middleware.WithAuthContext(req.Context(), ac))
	}
	rr := httptest.NewRecorder()
	e.mux.ServeHTTP(rr, req)
	return rr
}

func (e *testEnv) seedLibraryItem(t *testing.T, id, itemType, name, origTitle string, year int, providerIDs map[string]string) {
	t.Helper()
	ctx := context.Background()
	libID := guid.Normalize("lib-1")
	_, _ = e.store.Writer.ExecContext(ctx,
		`INSERT OR IGNORE INTO libraries (id, name, collection_type, paths_json, options_json, created_at) VALUES (?, 'Movies', 'movies', '["/media"]', '{}', ?)`,
		libID, time.Now().Unix(),
	)
	extraBytes, _ := json.Marshal(sqlite.ItemExtra{ProviderIDs: providerIDs})
	_, err := e.store.Writer.ExecContext(ctx, `
		INSERT INTO items (id, library_id, type, name, original_title, sort_name, production_year, etag, extra_json, date_created, date_modified)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'etag-1', ?, ?, ?)`,
		guid.Normalize(id), libID, itemType, name, origTitle, name, year, string(extraBytes), time.Now().Unix(), time.Now().Unix(),
	)
	if err != nil {
		t.Fatalf("seed item %s: %v", id, err)
	}
}

func TestCreateListDeleteAndValidation(t *testing.T) {
	env := newTestEnv(t)

	// Unauthenticated request -> 401
	if rr := env.doReq(t, http.MethodGet, "/Requests", nil, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}

	// Validation errors
	if rr := env.doReq(t, http.MethodPost, "/Requests", map[string]any{"media_type": "movie", "title": ""}, env.regularUser); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty title, got %d", rr.Code)
	}
	if rr := env.doReq(t, http.MethodPost, "/Requests", map[string]any{"media_type": "book", "title": "Dune"}, env.regularUser); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid media_type, got %d", rr.Code)
	}

	// Seed an existing movie in library -> 409 already in library
	env.seedLibraryItem(t, "movie-in-lib", "Movie", "Inception", "Inception", 2010, map[string]string{"Tmdb": "27205"})
	rr := env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie",
		"title":      "Inception",
		"year":       2010,
		"tmdb_id":    "27205",
	}, env.regularUser)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 already in library, got %d: %s", rr.Code, rr.Body.String())
	}
	var conflictResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &conflictResp)
	if conflictResp["error"] != "already in library" || conflictResp["item_id"] != guid.Normalize("movie-in-lib") {
		t.Fatalf("unexpected conflict body: %+v", conflictResp)
	}

	// Regular user creates a pending request -> 201 + notifies admins
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie",
		"title":      "Dune: Part Two",
		"year":       2024,
		"tmdb_id":    "693134",
		"note":       "HDR please",
	}, env.regularUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	var created struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	if created.Request.Status != sqlite.RequestStatusPending || created.Request.Title != "Dune: Part Two" {
		t.Fatalf("unexpected created request: %+v", created.Request)
	}
	if len(env.notifier.adminNotifs) != 1 {
		t.Fatalf("expected 1 admin notification, got %d", len(env.notifier.adminNotifs))
	}

	// Duplicate active request -> 409
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie",
		"title":      "Dune: Part Two",
		"year":       2024,
		"tmdb_id":    "693134",
	}, env.otherUser)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 duplicate request, got %d", rr.Code)
	}

	// Other user creates a TV request
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "tv",
		"title":      "Severance",
		"year":       2022,
		"tvdb_id":    "371980",
	}, env.otherUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 for tv request, got %d", rr.Code)
	}
	var tvCreated struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &tvCreated)

	// Non-admin only sees own requests
	rr = env.doReq(t, http.MethodGet, "/Requests", nil, env.regularUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", rr.Code)
	}
	var listResp struct {
		Requests []sqlite.MediaRequest      `json:"requests"`
		Total    int                        `json:"total"`
		Summary  sqlite.MediaRequestSummary `json:"summary"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &listResp)
	if listResp.Total != 1 || len(listResp.Requests) != 1 || listResp.Summary.Pending != 1 {
		t.Fatalf("non-admin should see only 1 request: %+v", listResp)
	}

	// Admin sees all requests, or only own with mine=true
	rr = env.doReq(t, http.MethodGet, "/Requests", nil, env.adminUser)
	_ = json.Unmarshal(rr.Body.Bytes(), &listResp)
	if listResp.Total != 2 || listResp.Summary.Total != 2 {
		t.Fatalf("admin should see 2 requests: %+v", listResp)
	}
	rr = env.doReq(t, http.MethodGet, "/Requests?mine=true", nil, env.adminUser)
	_ = json.Unmarshal(rr.Body.Bytes(), &listResp)
	if listResp.Total != 0 {
		t.Fatalf("admin mine=true should see 0 requests: %+v", listResp)
	}

	// Other user cannot delete regularUser's request -> 403
	rr = env.doReq(t, http.MethodDelete, "/Requests/"+created.Request.ID, nil, env.otherUser)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 deleting another user's request, got %d", rr.Code)
	}

	// Regular user deletes own pending request -> 204
	rr = env.doReq(t, http.MethodDelete, "/Requests/"+created.Request.ID, nil, env.regularUser)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting own pending request, got %d", rr.Code)
	}

	// Deleting nonexistent -> 404
	rr = env.doReq(t, http.MethodDelete, "/Requests/nonexistent", nil, env.adminUser)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting missing request, got %d", rr.Code)
	}

	// Admin deletes remaining request -> 204
	rr = env.doReq(t, http.MethodDelete, "/Requests/"+tvCreated.Request.ID, nil, env.adminUser)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for admin delete, got %d", rr.Code)
	}
}

func TestApproveDeclineAvailableAndArrDispatch(t *testing.T) {
	env := newTestEnv(t)

	radarrOK := true
	sonarrOK := false
	arrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v3/system/status":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "5.1.0"})
		case r.URL.Path == "/api/v3/movie":
			if !radarrOK {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("radarr failure"))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1}`))
		case r.URL.Path == "/api/v3/series":
			if !sonarrOK {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte("sonarr down"))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":2}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer arrSrv.Close()

	env.arrPlugin.SetHTTPClient(arrSrv.Client())
	_ = env.arrPlugin.Configure(map[string]any{
		"Enabled":      true,
		"AutoApprove":  false,
		"RadarrUrl":    arrSrv.URL,
		"RadarrApiKey": "rk",
		"SonarrUrl":    arrSrv.URL,
		"SonarrApiKey": "sk",
	})

	// Test /Requests/Arr/Test
	rr := env.doReq(t, http.MethodPost, "/Requests/Arr/Test", map[string]any{"target": "radarr"}, env.adminUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for arr test, got %d: %s", rr.Code, rr.Body.String())
	}
	var testResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &testResp)
	if testResp["ok"] != true || testResp["version"] != "5.1.0" {
		t.Fatalf("unexpected arr test response: %+v", testResp)
	}
	// Invalid target -> 400
	if rr := env.doReq(t, http.MethodPost, "/Requests/Arr/Test", map[string]any{"target": "invalid"}, env.adminUser); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid target, got %d", rr.Code)
	}
	// Unconfigured qbittorrent -> 502
	if rr := env.doReq(t, http.MethodPost, "/Requests/Arr/Test", map[string]any{"target": "qbittorrent"}, env.adminUser); rr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for unconfigured qbittorrent, got %d", rr.Code)
	}

	// Create pending movie request & approve -> dispatches to Radarr -> processing
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie",
		"title":      "Oppenheimer",
		"year":       2023,
		"tmdb_id":    "872585",
	}, env.regularUser)
	var mReq struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &mReq)

	rr = env.doReq(t, http.MethodPost, "/Requests/"+mReq.Request.ID+"/Approve", nil, env.adminUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 approve, got %d: %s", rr.Code, rr.Body.String())
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &mReq)
	if mReq.Request.Status != sqlite.RequestStatusProcessing || mReq.Request.DispatchTarget != "radarr" {
		t.Fatalf("expected processing/radarr, got %+v", mReq.Request)
	}

	// Non-admin cannot delete processing request -> 403
	if rr := env.doReq(t, http.MethodDelete, "/Requests/"+mReq.Request.ID, nil, env.regularUser); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 deleting non-pending request, got %d", rr.Code)
	}

	// Create pending TV request & approve -> Sonarr fails -> failed + dispatch_error
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "tv",
		"title":      "Shogun",
		"year":       2024,
		"tvdb_id":    "392256",
	}, env.regularUser)
	var tvReq struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &tvReq)

	rr = env.doReq(t, http.MethodPost, "/Requests/"+tvReq.Request.ID+"/Approve", nil, env.adminUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 approve with dispatch error, got %d", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &tvReq)
	if tvReq.Request.Status != sqlite.RequestStatusFailed || tvReq.Request.DispatchError == "" {
		t.Fatalf("expected failed status with error, got %+v", tvReq.Request)
	}

	// Decline a request
	rr = env.doReq(t, http.MethodPost, "/Requests/"+tvReq.Request.ID+"/Decline", map[string]any{"reason": "not available"}, env.adminUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 decline, got %d", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &tvReq)
	if tvReq.Request.Status != sqlite.RequestStatusDeclined || tvReq.Request.DispatchError != "not available" {
		t.Fatalf("expected declined with reason, got %+v", tvReq.Request)
	}

	// Mark available manually
	rr = env.doReq(t, http.MethodPost, "/Requests/"+mReq.Request.ID+"/Available", map[string]any{"item_id": "item-opp"}, env.adminUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 mark available, got %d", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &mReq)
	if mReq.Request.Status != sqlite.RequestStatusAvailable || mReq.Request.AvailableItemID != guid.Normalize("item-opp") {
		t.Fatalf("expected available with item_id, got %+v", mReq.Request)
	}

	// Admin creating request auto-approves & dispatches
	sonarrOK = true
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "tv",
		"title":      "Andor",
		"year":       2022,
		"tvdb_id":    "393199",
	}, env.adminUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 for admin auto-approve, got %d", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &tvReq)
	if tvReq.Request.Status != sqlite.RequestStatusProcessing || tvReq.Request.DispatchTarget != "sonarr" {
		t.Fatalf("expected auto-approved processing/sonarr, got %+v", tvReq.Request)
	}
}

func TestSyncAvailableAndDiscover(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Seed rankings snapshots in server_config and load cache
	writeSnap := func(key string, snap rankings.ChartSnapshot) {
		raw, _ := json.Marshal(snap)
		_, err := env.store.Writer.ExecContext(ctx,
			`INSERT OR REPLACE INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)`,
			key, string(raw), time.Now().Unix(),
		)
		if err != nil {
			t.Fatalf("seed snapshot %s: %v", key, err)
		}
	}
	writeSnap(rankings.ConfigKeyTMDBTrending, rankings.ChartSnapshot{
		Chart: rankings.ChartTMDBTrending,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "Dune: Part Two", Year: 2024, MediaType: "movie", TMDBID: "693134", Overview: "Arrakis"},
			{Rank: 2, Title: "Fallout", Year: 2024, MediaType: "tv", TMDBID: "106379", Overview: "Vault"},
		},
	})
	writeSnap(rankings.ConfigKeyDoubanTrendingMovie, rankings.ChartSnapshot{
		Chart: rankings.ChartDoubanTrendingMovie,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "The Matrix", Year: 1999, DoubanID: "1291843", Overview: "Red pill"},
		},
	})
	writeSnap(rankings.ConfigKeyDoubanTrendingTV, rankings.ChartSnapshot{
		Chart: rankings.ChartDoubanTrendingTV,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "Three-Body", Year: 2023, DoubanID: "26647087", Overview: "Sci-fi"},
		},
	})
	if err := env.rankingsSvc.LoadCache(ctx); err != nil {
		t.Fatalf("LoadCache: %v", err)
	}

	// Seed a movie already in library
	env.seedLibraryItem(t, "matrix-id", "Movie", "The Matrix", "The Matrix", 1999, map[string]string{"Douban": "1291843"})

	// Create a pending request for Fallout (not yet in library)
	rr := env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "tv",
		"title":      "Fallout",
		"year":       2024,
		"tmdb_id":    "106379",
	}, env.regularUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create Fallout request: %d", rr.Code)
	}
	var falloutReq struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &falloutReq)

	// GET /Discover?source=all
	rr = env.doReq(t, http.MethodGet, "/Discover?source=all", nil, env.regularUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /Discover failed: %d %s", rr.Code, rr.Body.String())
	}
	var discResp struct {
		Entries []DiscoverEntry `json:"entries"`
		Source  string          `json:"source"`
		Total   int             `json:"total"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &discResp)
	if discResp.Total != 4 || discResp.Source != "all" {
		t.Fatalf("expected 4 discover entries, got %+v", discResp)
	}
	var sawMatrix, sawFallout bool
	for _, e := range discResp.Entries {
		if e.Title == "The Matrix" {
			sawMatrix = true
			if !e.InLibrary || e.LibraryItemID != guid.Normalize("matrix-id") {
				t.Fatalf("expected The Matrix annotated as in_library: %+v", e)
			}
		}
		if e.Title == "Fallout" {
			sawFallout = true
			if e.InLibrary || e.RequestStatus != sqlite.RequestStatusPending || e.RequestID != falloutReq.Request.ID {
				t.Fatalf("expected Fallout annotated as pending request: %+v", e)
			}
		}
	}
	if !sawMatrix || !sawFallout {
		t.Fatalf("missing expected entries in discover response: %+v", discResp.Entries)
	}

	// Filter by source, media_type, q
	rr = env.doReq(t, http.MethodGet, "/Discover?source=tmdb&media_type=movie&q=arrakis", nil, env.regularUser)
	_ = json.Unmarshal(rr.Body.Bytes(), &discResp)
	if discResp.Total != 1 || discResp.Entries[0].Title != "Dune: Part Two" {
		t.Fatalf("unexpected filtered discover: %+v", discResp)
	}
	if rr := env.doReq(t, http.MethodGet, "/Discover?source=bad", nil, env.regularUser); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad source, got %d", rr.Code)
	}
	if rr := env.doReq(t, http.MethodGet, "/Discover?media_type=bad", nil, env.regularUser); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad media_type, got %d", rr.Code)
	}

	// Now add Fallout to library and call POST /Requests/SyncAvailable
	env.seedLibraryItem(t, "fallout-series-id", "Series", "Fallout", "Fallout", 2024, map[string]string{"Tmdb": "106379"})
	rr = env.doReq(t, http.MethodPost, "/Requests/SyncAvailable", nil, env.adminUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("SyncAvailable failed: %d %s", rr.Code, rr.Body.String())
	}
	var syncResp struct {
		Updated int `json:"updated"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &syncResp)
	if syncResp.Updated != 1 {
		t.Fatalf("expected 1 updated request, got %d", syncResp.Updated)
	}

	updatedReq, err := env.store.GetMediaRequest(ctx, falloutReq.Request.ID)
	if err != nil {
		t.Fatalf("GetMediaRequest after sync: %v", err)
	}
	if updatedReq.Status != sqlite.RequestStatusAvailable || updatedReq.AvailableItemID != guid.Normalize("fallout-series-id") {
		t.Fatalf("expected Fallout request marked available, got %+v", updatedReq)
	}

	// Keep unused dto import check clean if needed
	_ = dto.BaseItemDto{}
}

type failingNotifier struct{}

func (failingNotifier) NotifyUser(_ context.Context, _, _, _, _ string) error {
	return context.DeadlineExceeded
}
func (failingNotifier) NotifyAdmins(_ context.Context, _, _, _ string) error {
	return context.DeadlineExceeded
}

func TestRequestsEdgeCasesAndCoverage(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// AuthFuncs.UserIDFromCtx fallback & APIKey caller
	uRec := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "ctxuser",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
	}
	if err := env.users.CreateUser(ctx, uRec); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	muxWithCtx := http.NewServeMux()
	hWithCtx := New(env.store, env.repo, env.users, nil, env.rankingsSvc, failingNotifier{})
	hWithCtx.RegisterRoutes(muxWithCtx, AuthFuncs{
		UserIDFromCtx: func(ctx context.Context) string {
			if v, ok := ctx.Value("uid").(string); ok {
				return v
			}
			return ""
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/Requests?limit=999&offset=-5", nil)
	req = req.WithContext(context.WithValue(req.Context(), "uid", uRec.ID))
	rr := httptest.NewRecorder()
	muxWithCtx.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 via UserIDFromCtx, got %d", rr.Code)
	}

	// APIKey caller + nil arrPlugin on /Requests/Arr/Test -> 502
	apiReq := httptest.NewRequest(http.MethodPost, "/Requests/Arr/Test", bytes.NewBufferString(`{"target":"radarr"}`))
	apiReq = apiReq.WithContext(middleware.WithAuthContext(apiReq.Context(), &middleware.AuthContext{IsAPIKey: true}))
	rr = httptest.NewRecorder()
	muxWithCtx.ServeHTTP(rr, apiReq)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when arrPlugin is nil, got %d", rr.Code)
	}
	// Bad JSON on /Requests/Arr/Test -> 400
	badJSONReq := httptest.NewRequest(http.MethodPost, "/Requests/Arr/Test", bytes.NewBufferString(`{bad`))
	badJSONReq = badJSONReq.WithContext(middleware.WithAuthContext(badJSONReq.Context(), &middleware.AuthContext{IsAPIKey: true}))
	rr = httptest.NewRecorder()
	muxWithCtx.ServeHTTP(rr, badJSONReq)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad JSON on Arr/Test, got %d", rr.Code)
	}

	// Unauthorized & NotFound on Approve/Decline/Available/Delete/Create/Discover
	for _, ep := range []struct{ method, path string }{
		{http.MethodPost, "/Requests"},
		{http.MethodDelete, "/Requests/id1"},
		{http.MethodPost, "/Requests/id1/Approve"},
		{http.MethodPost, "/Requests/id1/Decline"},
		{http.MethodPost, "/Requests/id1/Available"},
		{http.MethodGet, "/Discover"},
	} {
		if rr := env.doReq(t, ep.method, ep.path, nil, nil); rr.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for %s %s, got %d", ep.method, ep.path, rr.Code)
		}
	}
	for _, path := range []string{"/Requests/missing/Approve", "/Requests/missing/Decline", "/Requests/missing/Available"} {
		if rr := env.doReq(t, http.MethodPost, path, nil, env.adminUser); rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s, got %d", path, rr.Code)
		}
	}

	// Bad JSON on POST /Requests -> 400
	badCreate := httptest.NewRequest(http.MethodPost, "/Requests", bytes.NewBufferString(`{bad`))
	badCreate = badCreate.WithContext(middleware.WithAuthContext(badCreate.Context(), &middleware.AuthContext{User: env.regularUser}))
	rr = httptest.NewRecorder()
	env.mux.ServeHTTP(rr, badCreate)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON create, got %d", rr.Code)
	}

	// Non-admin auto-approve when arrPlugin enabled + AutoApprove=true (and Radarr unconfigured -> stays approved)
	_ = env.arrPlugin.Configure(map[string]any{"Enabled": true, "AutoApprove": true})
	rr = env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie",
		"title":      "Auto Movie",
		"year":       2024,
		"imdb_id":    "tt9999999",
	}, env.regularUser)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 auto-approved movie, got %d", rr.Code)
	}
	var autoResp struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &autoResp)
	if autoResp.Request.Status != sqlite.RequestStatusApproved || autoResp.Request.ReviewedBy != "auto" {
		t.Fatalf("expected approved/auto, got %+v", autoResp.Request)
	}

	// FailingNotifier exercise (logs warning, does not fail request)
	reqFailNotif := httptest.NewRequest(http.MethodPost, "/Requests", bytes.NewBufferString(`{"media_type":"tv","title":"Notify Test","year":2025}`))
	reqFailNotif = reqFailNotif.WithContext(middleware.WithAuthContext(reqFailNotif.Context(), &middleware.AuthContext{User: env.regularUser}))
	rr = httptest.NewRecorder()
	muxWithCtx.ServeHTTP(rr, reqFailNotif)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 even when notifier errors, got %d", rr.Code)
	}

	// Library matching by TVDB, IMDb, title+year, and title-without-year
	env.seedLibraryItem(t, "tv-1", "Series", "Arcane", "Arcane", 2021, map[string]string{"Tvdb": "371028", "Imdb": "tt11126994"})
	env.seedLibraryItem(t, "mv-imdb", "Movie", "Auto Movie", "Auto Movie", 2024, map[string]string{"Imdb": "tt9999999"})
	idx, err := env.handler.buildLibraryIndex(ctx)
	if err != nil {
		t.Fatalf("buildLibraryIndex: %v", err)
	}
	if idx.match("tv", "", "371028", "", "", "", "", 0) != guid.Normalize("tv-1") {
		t.Fatal("expected match by tvdb")
	}
	if idx.match("tv", "", "", "TT11126994", "", "", "", 0) != guid.Normalize("tv-1") {
		t.Fatal("expected match by imdb")
	}
	if idx.match("tv", "", "", "", "", "Arcane", "", 2021) != guid.Normalize("tv-1") {
		t.Fatal("expected match by title+year")
	}
	if idx.match("tv", "", "", "", "", "Arcane", "", 0) != guid.Normalize("tv-1") {
		t.Fatal("expected match by title without year")
	}

	// SyncAvailable matches Auto Movie by IMDb ID
	updated, err := env.handler.SyncAvailable(ctx)
	if err != nil || updated != 1 {
		t.Fatalf("expected 1 synced request, got updated=%d err=%v", updated, err)
	}
	// Calling SyncAvailable again with no new matches returns 0
	if updated2, err := env.handler.SyncAvailable(ctx); err != nil || updated2 != 0 {
		t.Fatalf("expected 0 on second sync, got updated=%d err=%v", updated2, err)
	}

	// Discover douban_movie, douban_tv, and deduplication
	writeSnap := func(key string, snap rankings.ChartSnapshot) {
		raw, _ := json.Marshal(snap)
		_, _ = env.store.Writer.ExecContext(ctx,
			`INSERT OR REPLACE INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)`,
			key, string(raw), time.Now().Unix(),
		)
	}
	writeSnap(rankings.ConfigKeyDoubanTrendingMovie, rankings.ChartSnapshot{
		Chart: rankings.ChartDoubanTrendingMovie,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "Auto Movie", Year: 2024, IMDbID: "tt9999999"},
			{Rank: 2, Title: "Auto Movie", Year: 2024, IMDbID: "tt9999999"}, // duplicate
		},
	})
	writeSnap(rankings.ConfigKeyDoubanTrendingTV, rankings.ChartSnapshot{
		Chart: rankings.ChartDoubanTrendingTV,
		Entries: []rankings.ChartEntry{
			{Rank: 1, Title: "Notify Test", Year: 2025},
		},
	})
	_ = env.rankingsSvc.LoadCache(ctx)

	rr = env.doReq(t, http.MethodGet, "/Discover?source=douban_movie", nil, env.regularUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("douban_movie discover failed: %d", rr.Code)
	}
	var discResp struct {
		Entries []DiscoverEntry `json:"entries"`
		Total   int             `json:"total"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &discResp)
	if discResp.Total != 1 || !discResp.Entries[0].InLibrary || discResp.Entries[0].RequestStatus != sqlite.RequestStatusAvailable {
		t.Fatalf("unexpected douban_movie discover: %+v", discResp)
	}

	rr = env.doReq(t, http.MethodGet, "/Discover?source=douban_tv", nil, env.regularUser)
	if rr.Code != http.StatusOK {
		t.Fatalf("douban_tv discover failed: %d", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &discResp)
	if discResp.Total != 1 || discResp.Entries[0].RequestStatus != sqlite.RequestStatusPending {
		t.Fatalf("unexpected douban_tv discover: %+v", discResp)
	}

	// Nil store SyncAvailable
	nilH := New(nil, nil, nil, nil, nil, nil)
	if n, err := nilH.SyncAvailable(ctx); err != nil || n != 0 {
		t.Fatalf("expected 0/nil for nil store SyncAvailable, got %d %v", n, err)
	}

	// Radarr dispatch error path + failingNotifier NotifyUser path
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("radarr err"))
	}))
	defer failSrv.Close()
	failArr := arr.New()
	failArr.SetHTTPClient(failSrv.Client())
	_ = failArr.Configure(map[string]any{"Enabled": true, "RadarrUrl": failSrv.URL, "RadarrApiKey": "k"})
	hFail := New(env.store, env.repo, env.users, failArr, env.rankingsSvc, failingNotifier{})
	muxFail := http.NewServeMux()
	hFail.RegisterRoutes(muxFail, AuthFuncs{})

	// Create movie as admin with failing radarr + failing notifier
	r1 := httptest.NewRequest(http.MethodPost, "/Requests", bytes.NewBufferString(`{"media_type":"movie","title":"Fail Radarr","year":2025,"tmdb_id":"55555"}`))
	r1 = r1.WithContext(middleware.WithAuthContext(r1.Context(), &middleware.AuthContext{User: env.adminUser}))
	rr = httptest.NewRecorder()
	muxFail.ServeHTTP(rr, r1)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 for admin request with failed radarr dispatch, got %d", rr.Code)
	}
	var failCreated struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &failCreated)
	if failCreated.Request.Status != sqlite.RequestStatusFailed {
		t.Fatalf("expected failed status, got %s", failCreated.Request.Status)
	}
	// Approve with failing notifier -> exercises notifyUserSafe error path
	r2 := httptest.NewRequest(http.MethodPost, "/Requests/"+failCreated.Request.ID+"/Approve", nil)
	r2 = r2.WithContext(middleware.WithAuthContext(r2.Context(), &middleware.AuthContext{User: env.adminUser}))
	rr = httptest.NewRecorder()
	muxFail.ServeHTTP(rr, r2)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 approve, got %d", rr.Code)
	}

	// Helpers
	if normalizeMediaType("unknown", "") != "movie" {
		t.Fatal("expected default movie")
	}
	if nonEmpty("", " ") != "" {
		t.Fatal("expected empty nonEmpty")
	}

	// Closed store DB error paths (500)
	closedDB := filepath.Join(t.TempDir(), "closed.db")
	closedStore, err := sqlite.Open(closedDB)
	if err != nil {
		t.Fatalf("open closed store: %v", err)
	}
	_ = closedStore.EnsureMediaRequestsSchema(ctx)
	_ = closedStore.Close()
	closedH := New(closedStore, nil, nil, nil, env.rankingsSvc, nil)
	closedMux := http.NewServeMux()
	closedH.RegisterRoutes(closedMux, AuthFuncs{})
	for _, ep := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/Requests?limit=0", ""},
		{http.MethodPost, "/Requests", `{"media_type":"movie","title":"X"}`},
		{http.MethodDelete, "/Requests/id1", ""},
		{http.MethodPost, "/Requests/id1/Approve", ""},
		{http.MethodPost, "/Requests/id1/Decline", ""},
		{http.MethodPost, "/Requests/id1/Available", ""},
		{http.MethodPost, "/Requests/SyncAvailable", ""},
		{http.MethodGet, "/Discover", ""},
	} {
		reqC := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(ep.body))
		reqC = reqC.WithContext(middleware.WithAuthContext(reqC.Context(), &middleware.AuthContext{User: env.adminUser}))
		rrC := httptest.NewRecorder()
		closedMux.ServeHTTP(rrC, reqC)
		if rrC.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on closed store for %s %s, got %d", ep.method, ep.path, rrC.Code)
		}
	}
}

