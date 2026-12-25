package requests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/rankings"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type urlRecordingNotifier struct {
	mu        sync.Mutex
	adminURLs []string
	userURLs  []string
}

func (n *urlRecordingNotifier) NotifyUser(_ context.Context, _, _, _, url string) error {
	n.mu.Lock()
	n.userURLs = append(n.userURLs, url)
	n.mu.Unlock()
	return nil
}

func (n *urlRecordingNotifier) NotifyAdmins(_ context.Context, _, _, url string) error {
	n.mu.Lock()
	n.adminURLs = append(n.adminURLs, url)
	n.mu.Unlock()
	return nil
}

func TestDiscoverPosterURLAndAdminNotificationURL(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	recNotif := &urlRecordingNotifier{}
	env.handler.notifier = recNotif

	// Seed a TMDB trending snapshot with poster_url.
	snap := rankings.ChartSnapshot{
		Chart:     rankings.ChartTMDBTrending,
		Source:    "test",
		UpdatedAt: time.Now().UTC(),
		Count:     1,
		Entries: []rankings.ChartEntry{
			{
				Rank:      1,
				Title:     "Dune: Part Two",
				Year:      2024,
				Rating:    8.5,
				MediaType: "movie",
				TMDBID:    "693134",
				PosterURL: "https://image.tmdb.org/t/p/w500/dune2.jpg",
			},
		},
	}
	rawSnap, _ := json.Marshal(snap)
	if err := env.users.SetServerConfig(ctx, rankings.ConfigKeyTMDBTrending, string(rawSnap)); err != nil {
		t.Fatalf("seed trending snapshot: %v", err)
	}
	if err := env.rankingsSvc.LoadCache(ctx); err != nil {
		t.Fatalf("LoadCache: %v", err)
	}

	discRec := env.doReq(t, http.MethodGet, "/Discover?source=tmdb", nil, env.regularUser)
	if discRec.Code != http.StatusOK {
		t.Fatalf("GET /Discover status=%d body=%s", discRec.Code, discRec.Body.String())
	}
	var discResp struct {
		Entries []DiscoverEntry `json:"entries"`
	}
	if err := json.Unmarshal(discRec.Body.Bytes(), &discResp); err != nil {
		t.Fatalf("decode discover: %v", err)
	}
	if len(discResp.Entries) != 1 || discResp.Entries[0].PosterURL != "https://image.tmdb.org/t/p/w500/dune2.jpg" {
		t.Fatalf("expected DiscoverEntry.PosterURL populated, got %+v", discResp.Entries)
	}

	// Regular user creates a pending request -> admin notification URL must be "/admin/requests".
	createRec := env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie",
		"title":      "Dune: Part Two",
		"year":       2024,
		"tmdb_id":    "693134",
	}, env.regularUser)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /Requests status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	recNotif.mu.Lock()
	adminURLs := append([]string(nil), recNotif.adminURLs...)
	recNotif.mu.Unlock()
	if len(adminURLs) != 1 || adminURLs[0] != "/admin/requests" {
		t.Fatalf("expected admin notification URL /admin/requests, got %+v", adminURLs)
	}
}

func TestDispatchDoesNotClobberConcurrentStatusTransition(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var targetID string
	var targetStatus string
	radarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// While dispatch to Radarr is in flight, concurrently transition the request in DB.
		if targetID != "" && targetStatus != "" {
			if cur, err := env.store.GetMediaRequest(context.Background(), targetID); err == nil && cur != nil {
				cur.Status = targetStatus
				cur.DispatchError = "concurrently changed"
				_ = env.store.UpdateMediaRequest(context.Background(), cur)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer radarrSrv.Close()

	env.arrPlugin.SetHTTPClient(radarrSrv.Client())
	if err := env.arrPlugin.Configure(map[string]any{
		"enabled":              true,
		"radarr_url":           radarrSrv.URL,
		"radarr_api_key":       "secret",
		"radarr_root_folder":   "/movies",
		"radarr_quality_id":    1,
		"auto_approve":         false,
	}); err != nil {
		t.Fatalf("configure arr: %v", err)
	}

	// 1. Approve flow: concurrent decline during Radarr dispatch must NOT be clobbered to processing.
	pending := &sqlite.MediaRequest{
		ID:        guid.New(),
		UserID:    env.regularUser.ID,
		Username:  env.regularUser.Name,
		MediaType: "movie",
		Title:     "Race Movie",
		Year:      2025,
		TMDBID:    "555111",
		Status:    sqlite.RequestStatusPending,
		CreatedAt: time.Now().Unix(),
		UpdatedAt: time.Now().Unix(),
	}
	if err := env.store.CreateMediaRequest(ctx, pending); err != nil {
		t.Fatal(err)
	}
	targetID = pending.ID
	targetStatus = sqlite.RequestStatusDeclined

	approveRec := env.doReq(t, http.MethodPost, "/Requests/"+pending.ID+"/Approve", nil, env.adminUser)
	if approveRec.Code != http.StatusOK {
		t.Fatalf("POST Approve status=%d body=%s", approveRec.Code, approveRec.Body.String())
	}
	afterApprove, err := env.store.GetMediaRequest(ctx, pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterApprove.Status != sqlite.RequestStatusDeclined {
		t.Fatalf("expected concurrent declined status preserved, got %q", afterApprove.Status)
	}

	// 2. Auto-approve create flow: concurrent available transition during dispatch must NOT be clobbered.
	radarrCreateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs, _, _ := env.store.ListMediaRequests(context.Background(), sqlite.MediaRequestFilter{Status: sqlite.RequestStatusApproved})
		for i := range reqs {
			reqs[i].Status = sqlite.RequestStatusAvailable
			_ = env.store.UpdateMediaRequest(context.Background(), &reqs[i])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":2}`))
	}))
	defer radarrCreateSrv.Close()

	env.arrPlugin.SetHTTPClient(radarrCreateSrv.Client())
	if err := env.arrPlugin.Configure(map[string]any{
		"enabled":            true,
		"radarr_url":         radarrCreateSrv.URL,
		"radarr_api_key":     "secret",
		"radarr_root_folder": "/movies",
		"radarr_quality_id":  1,
		"auto_approve":       true,
	}); err != nil {
		t.Fatalf("reconfigure arr: %v", err)
	}

	createRec := env.doReq(t, http.MethodPost, "/Requests", map[string]any{
		"media_type": "movie",
		"title":      "Auto Race Movie",
		"year":       2025,
		"tmdb_id":    "777888",
	}, env.adminUser)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST Create auto-approve status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Request sqlite.MediaRequest `json:"request"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createResp)
	stored, err := env.store.GetMediaRequest(ctx, createResp.Request.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != sqlite.RequestStatusAvailable {
		t.Fatalf("expected concurrent available status preserved on auto-approve, got %q", stored.Status)
	}
}

func TestBuildLibraryIndexForPolicySQLPushdown(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	allowedLib, _ := env.repo.CreateLibrary(ctx, "Family", "movies", []string{t.TempDir()})
	deniedLib, _ := env.repo.CreateLibrary(ctx, "Vault", "movies", []string{t.TempDir()})
	liveLib, _ := env.repo.CreateLibrary(ctx, "LiveTV", "livetv", []string{t.TempDir()})

	y2023 := 2023
	okMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: allowedLib.ID, ParentID: allowedLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Family Film", ProductionYear: &y2023,
		OfficialRating: "PG", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "1001"}},
	}
	rMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: allowedLib.ID, ParentID: allowedLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Restricted Film", ProductionYear: &y2023,
		OfficialRating: "R", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "1002"}},
	}
	blockedTagMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: allowedLib.ID, ParentID: allowedLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Tagged Film", ProductionYear: &y2023,
		OfficialRating: "G", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "1003"}},
	}
	deniedLibMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: deniedLib.ID, ParentID: deniedLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Vault Film", ProductionYear: &y2023,
		OfficialRating: "G", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "1004"}},
	}
	liveMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: liveLib.ID, ParentID: liveLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Live Film", ProductionYear: &y2023,
		OfficialRating: "G", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "1005"}},
	}
	for _, m := range []*sqlite.ItemRecord{okMovie, rMovie, blockedTagMovie, deniedLibMovie, liveMovie} {
		if err := env.repo.UpsertItem(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	_ = env.repo.ReplaceItemTaxonomies(ctx, blockedTagMovie.ID, "tag", []string{"horror"})

	maxPG := 5
	pol := &dto.UserPolicy{
		IsAdministrator:    false,
		EnableAllFolders:   false,
		EnabledFolders:     []string{allowedLib.ID, liveLib.ID},
		EnableLiveTvAccess: false,
		MaxParentalRating:  &maxPG,
		BlockedTags:        []string{"horror"},
	}

	idx, err := env.handler.buildLibraryIndexForPolicy(ctx, pol)
	if err != nil {
		t.Fatalf("buildLibraryIndexForPolicy: %v", err)
	}
	if got := idx.match("movie", "1001", "", "", "", "", "", 0); got != okMovie.ID {
		t.Fatalf("expected okMovie matched, got %q", got)
	}
	for _, blockedTMDB := range []string{"1002", "1003", "1004", "1005"} {
		if got := idx.match("movie", blockedTMDB, "", "", "", "", "", 0); got != "" {
			t.Fatalf("expected tmdb=%s filtered out by SQL policy, got item %q", blockedTMDB, got)
		}
	}

	// Zero allowed libraries short-circuits cleanly.
	noLibIdx, err := env.handler.buildLibraryIndexForPolicy(ctx, &dto.UserPolicy{
		IsAdministrator:  false,
		EnableAllFolders: false,
		EnabledFolders:   []string{},
	})
	if err != nil || len(noLibIdx.itemsByID) != 0 {
		t.Fatalf("expected empty index when no allowed libraries, got len=%d err=%v", len(noLibIdx.itemsByID), err)
	}

	// Exercise delete & URL validation edge branches.
	if isValidPosterURL("http://bad\r\n.example.com") || isValidPosterURL("//protocol-relative.example.com") || !isValidPosterURL("/local/poster.jpg") {
		t.Fatal("unexpected isValidPosterURL result")
	}
	if rec := env.doReq(t, http.MethodDelete, "/Requests/"+guid.New(), nil, env.adminUser); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting missing request, got %d", rec.Code)
	}
	if rec := env.doReq(t, http.MethodDelete, "/Requests/"+guid.New(), nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 deleting without auth, got %d", rec.Code)
	}
	// Non-admin can delete own pending request, cannot delete other/non-pending request, admin can delete any.
	ownPending := &sqlite.MediaRequest{
		ID: guid.New(), UserID: env.regularUser.ID, Username: env.regularUser.Name,
		MediaType: "movie", Title: "Deletable", Status: sqlite.RequestStatusPending,
		CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix(),
	}
	otherApproved := &sqlite.MediaRequest{
		ID: guid.New(), UserID: env.regularUser.ID, Username: env.regularUser.Name,
		MediaType: "movie", Title: "ApprovedNonDeletable", Status: sqlite.RequestStatusApproved,
		CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix(),
	}
	_ = env.store.CreateMediaRequest(ctx, ownPending)
	_ = env.store.CreateMediaRequest(ctx, otherApproved)
	if rec := env.doReq(t, http.MethodDelete, "/Requests/"+otherApproved.ID, nil, env.regularUser); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 deleting non-pending request as regular user, got %d", rec.Code)
	}
	if rec := env.doReq(t, http.MethodDelete, "/Requests/"+ownPending.ID, nil, env.regularUser); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting own pending request, got %d", rec.Code)
	}
	if rec := env.doReq(t, http.MethodDelete, "/Requests/"+otherApproved.ID, nil, env.adminUser); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting approved request as admin, got %d", rec.Code)
	}
}

func TestRequestHandlerEdgeGuards(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Nil notifier and nil store helpers are safe no-ops.
	nilH := New(nil, nil, nil, nil, nil, nil)
	nilH.notifyUserSafe(ctx, "u1", "t", "b", "/requests")
	nilH.notifyAdminsSafe(ctx, "t", "b", "/admin/requests")
	if idx, err := nilH.buildLibraryIndexForPolicy(ctx, nil); err != nil || idx == nil {
		t.Fatalf("nil store buildLibraryIndexForPolicy: idx=%v err=%v", idx, err)
	}
	if idx, err := nilH.buildRequestsIndex(ctx, ""); err != nil || idx == nil {
		t.Fatalf("nil store buildRequestsIndex: idx=%v err=%v", idx, err)
	}

	// Policy fallback when users repo is nil.
	pol := &dto.UserPolicy{EnableAllFolders: false, EnabledFolders: []string{"lib1"}}
	gotPol := nilH.resolveCallerPolicy(ctx, callerInfo{userID: "u1", isAdmin: false, policy: pol})
	if gotPol == nil || len(gotPol.EnabledFolders) != 1 {
		t.Fatalf("expected caller policy fallback, got %+v", gotPol)
	}

	// SyncAvailable fails closed when requester no longer exists in users table.
	lib, _ := env.repo.CreateLibrary(ctx, "Movies", "movies", []string{t.TempDir()})
	mov := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Ghost Request Movie",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "999001"}},
	}
	_ = env.repo.UpsertItem(ctx, mov)
	deletedUserReq := &sqlite.MediaRequest{
		ID: guid.New(), UserID: guid.New(), Username: "deleted",
		MediaType: "movie", Title: "Ghost Request Movie", TMDBID: "999001",
		Status: sqlite.RequestStatusPending, CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix(),
	}
	_ = env.store.CreateMediaRequest(ctx, deletedUserReq)
	updated, err := env.handler.SyncAvailable(ctx)
	if err != nil || updated != 0 {
		t.Fatalf("expected 0 updates for deleted requester, got updated=%d err=%v", updated, err)
	}
}

