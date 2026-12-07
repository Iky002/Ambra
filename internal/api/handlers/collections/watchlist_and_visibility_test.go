package collections

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func setupWatchlistAndVisibilityTest(t *testing.T) (*Handler, *http.ServeMux, *sqlite.Store, *sqlite.LibraryRepo, *sqlite.UserRepo, *auth.Service) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	store, err := sqlite.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)

	h := New(repo, cfg)
	h.SetUserRepo(userRepo)
	h.SetStore(store)

	authMW := middleware.NewAuth(authSvc, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
	})
	return h, mux, store, repo, userRepo, authSvc
}

func doAuthJSON(t *testing.T, mux *http.ServeMux, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestPlaylistVisibility_CreateAndToggle(t *testing.T) {
	h, mux, _, _, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	_, _ = authSvc.CreateUser(ctx, "alice", "alice123", false)
	_, _ = authSvc.CreateUser(ctx, "bob", "bob12345", false)

	adminTok, _ := authSvc.AuthenticateByName(ctx, "admin", "admin123", "", auth.ClientInfo{DeviceID: "d1"})
	aliceTok, _ := authSvc.AuthenticateByName(ctx, "alice", "alice123", "", auth.ClientInfo{DeviceID: "d2"})
	bobTok, _ := authSvc.AuthenticateByName(ctx, "bob", "bob12345", "", auth.ClientInfo{DeviceID: "d3"})

	// 1. Alice creates a public playlist with IsPublic=true in JSON body.
	pubTrue := true
	createRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/Playlists", map[string]any{
		"Name":     "Alice Public Mix",
		"IsPublic": &pubTrue,
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("create public playlist: %d %s", createRec.Code, createRec.Body.String())
	}
	var created creationResult
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	if !h.isPlaylistPublic(ctx, created.Id) {
		t.Fatalf("expected playlist %s to be public", created.Id)
	}

	// Bob can view Alice's public playlist items.
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodGet, "/Playlists/"+created.Id+"/Items", nil); rec.Code != http.StatusOK {
		t.Fatalf("expected Bob to view public playlist, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Bob cannot toggle Alice's playlist visibility (403).
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodPost, "/Playlists/"+created.Id+"/Visibility", map[string]any{"IsPublic": false}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob toggling Alice's playlist, got %d", rec.Code)
	}

	// 3. Invalid / missing IsPublic returns 400.
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/Playlists/"+created.Id+"/Visibility", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing IsPublic, got %d", rec.Code)
	}

	// 4. Alice toggles her playlist to private (IsPublic=false).
	togglePriv := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/Playlists/"+created.Id+"/Visibility", map[string]any{"IsPublic": false})
	if togglePriv.Code != http.StatusOK {
		t.Fatalf("expected 200 toggling private, got %d %s", togglePriv.Code, togglePriv.Body.String())
	}
	if h.isPlaylistPublic(ctx, created.Id) {
		t.Fatalf("expected playlist %s to be private after toggle", created.Id)
	}
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodGet, "/Playlists/"+created.Id+"/Items", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob on private playlist, got %d", rec.Code)
	}

	// 5. Admin can toggle Alice's playlist back to public.
	togglePub := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/Playlists/"+created.Id+"/Visibility", map[string]any{"IsPublic": true})
	if togglePub.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin toggling public, got %d %s", togglePub.Code, togglePub.Body.String())
	}
	if !h.isPlaylistPublic(ctx, created.Id) {
		t.Fatalf("expected playlist %s to be public after admin toggle", created.Id)
	}

	// 6. Query param IsPublic=true also works on POST /Playlists.
	qRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/Playlists?Name=QueryPub&IsPublic=true", nil)
	if qRec.Code != http.StatusOK {
		t.Fatalf("create playlist via query param: %d %s", qRec.Code, qRec.Body.String())
	}
	var qCreated creationResult
	_ = json.Unmarshal(qRec.Body.Bytes(), &qCreated)
	if !h.isPlaylistPublic(ctx, qCreated.Id) {
		t.Fatalf("expected query-param public playlist to be persisted as public")
	}

	// 7. Non-existent playlist -> 404.
	if rec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/Playlists/"+guid.New()+"/Visibility", map[string]any{"IsPublic": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown playlist, got %d", rec.Code)
	}
}

func TestWatchlist_CRUD_Ordering_RBAC_And_ParentalPolicy(t *testing.T) {
	_, mux, store, repo, userRepo, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	kid, _ := authSvc.CreateUser(ctx, "kid", "kid12345", false)
	_, _ = authSvc.CreateUser(ctx, "other", "other123", false)

	libAllowed, _ := repo.CreateLibrary(ctx, "Family Movies", "movies", []string{"/media/family"})
	libRestricted, _ := repo.CreateLibrary(ctx, "Adults Only", "movies", []string{"/media/adults"})

	maxRating := 7 // PG
	kidPol := kid.Policy
	kidPol.EnableAllFolders = false
	kidPol.EnabledFolders = []string{libAllowed.ID}
	kidPol.MaxParentalRating = &maxRating
	kidPol.BlockedTags = []string{"horror"}
	_ = userRepo.UpdateUserPolicy(ctx, kid.ID, kidPol)

	adminTok, _ := authSvc.AuthenticateByName(ctx, "admin", "admin123", "", auth.ClientInfo{DeviceID: "d1"})
	kidTok, _ := authSvc.AuthenticateByName(ctx, "kid", "kid12345", "", auth.ClientInfo{DeviceID: "d2"})
	otherTok, _ := authSvc.AuthenticateByName(ctx, "other", "other123", "", auth.ClientInfo{DeviceID: "d3"})

	movie1 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Movie", MediaType: "Video", Name: "Toy Story", OfficialRating: "G",
		Path: "/media/family/toystory.mkv",
	}
	movie2 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Movie", MediaType: "Video", Name: "Finding Nemo", OfficialRating: "PG",
		Path: "/media/family/nemo.mkv",
	}
	movieBlockedRating := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Movie", MediaType: "Video", Name: "Restricted R", OfficialRating: "R",
		Path: "/media/family/r.mkv",
	}
	movieOtherLib := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libRestricted.ID, ParentID: libRestricted.ID,
		Type: "Movie", MediaType: "Video", Name: "Secret Lib Movie", OfficialRating: "G",
		Path: "/media/adults/secret.mkv",
	}
	for _, it := range []*sqlite.ItemRecord{movie1, movie2, movieBlockedRating, movieOtherLib} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Empty watchlist initially.
	recEmpty := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodGet, "/api/watchlist", nil)
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("get empty watchlist: %d %s", recEmpty.Code, recEmpty.Body.String())
	}
	var emptyRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recEmpty.Body.Bytes(), &emptyRes)
	if emptyRes.TotalRecordCount != 0 || len(emptyRes.Items) != 0 {
		t.Fatalf("expected empty watchlist, got %+v", emptyRes)
	}

	// 2. Adding nonexistent item -> 404.
	if rec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/watchlist/"+guid.New(), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown item, got %d", rec.Code)
	}

	// 3. Adding item from disallowed library or blocked by parental rating -> 403.
	if rec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/watchlist/"+movieOtherLib.ID, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed library item, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/watchlist/"+movieBlockedRating.ID, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for parental-blocked item, got %d", rec.Code)
	}

	// 4. Add movie2 then movie1 (verify ordering preserved & idempotent re-add).
	add2 := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/watchlist/"+movie2.ID, nil)
	if add2.Code != http.StatusOK {
		t.Fatalf("add movie2: %d %s", add2.Code, add2.Body.String())
	}
	var mRes watchlistMutationResult
	_ = json.Unmarshal(add2.Body.Bytes(), &mRes)
	if !mRes.InWatchlist || mRes.Count != 1 {
		t.Fatalf("unexpected add2 response: %+v", mRes)
	}

	// Idempotent re-add of movie2 keeps Count == 1.
	add2Dup := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/watchlist/"+movie2.ID, nil)
	_ = json.Unmarshal(add2Dup.Body.Bytes(), &mRes)
	if !mRes.InWatchlist || mRes.Count != 1 {
		t.Fatalf("expected idempotent count=1, got %+v", mRes)
	}

	add1 := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/watchlist/"+movie1.ID, nil)
	_ = json.Unmarshal(add1.Body.Bytes(), &mRes)
	if !mRes.InWatchlist || mRes.Count != 2 {
		t.Fatalf("expected count=2, got %+v", mRes)
	}

	// 5. GET /api/watchlist returns hydrated items in exact order with sanitized paths for non-admin.
	getRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodGet, "/api/watchlist", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get watchlist: %d %s", getRec.Code, getRec.Body.String())
	}
	var listRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(getRec.Body.Bytes(), &listRes)
	if listRes.TotalRecordCount != 2 || len(listRes.Items) != 2 {
		t.Fatalf("expected 2 items, got %+v", listRes)
	}
	if listRes.Items[0].Id != movie2.ID || listRes.Items[1].Id != movie1.ID {
		t.Fatalf("watchlist order mismatch: got [%s, %s]", listRes.Items[0].Id, listRes.Items[1].Id)
	}
	if listRes.Items[0].Path != "" {
		t.Fatalf("expected sanitized path for non-admin, got %q", listRes.Items[0].Path)
	}

	// Pagination: StartIndex=1&Limit=1
	pageRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodGet, "/api/watchlist?StartIndex=1&Limit=1", nil)
	var pageRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(pageRec.Body.Bytes(), &pageRes)
	if pageRes.TotalRecordCount != 2 || len(pageRes.Items) != 1 || pageRes.Items[0].Id != movie1.ID {
		t.Fatalf("pagination mismatch: %+v", pageRes)
	}

	// 6. If a previously added item becomes restricted (e.g. seeded directly in DB), GET filters it out.
	rawBlocked, _ := json.Marshal([]string{movie2.ID, movieBlockedRating.ID, movieOtherLib.ID, movie1.ID})
	_, _ = store.Writer.ExecContext(ctx, `UPDATE server_config SET value_json = ? WHERE key = ?`, string(rawBlocked), watchlistConfigKey(kid.ID))
	filteredRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodGet, "/api/watchlist", nil)
	var filteredRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(filteredRec.Body.Bytes(), &filteredRes)
	if filteredRes.TotalRecordCount != 2 || len(filteredRes.Items) != 2 {
		t.Fatalf("expected restricted items filtered on GET, got %+v", filteredRes)
	}

	// 7. Cross-user UserId access is forbidden for non-admin, allowed for admin.
	if rec := doAuthJSON(t, mux, otherTok.AccessToken, http.MethodGet, "/api/watchlist?UserId="+kid.ID, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for other user reading kid's watchlist, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodGet, "/api/watchlist?UserId="+kid.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin reading kid's watchlist, got %d", rec.Code)
	}

	// 8. DELETE removes item (and is idempotent if already removed).
	delRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodDelete, "/api/watchlist/"+movie2.ID, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete watchlist item: %d %s", delRec.Code, delRec.Body.String())
	}
	_ = json.Unmarshal(delRec.Body.Bytes(), &mRes)
	if mRes.InWatchlist || mRes.Count != 3 { // movieBlockedRating, movieOtherLib, movie1 remain in raw list
		t.Fatalf("unexpected delete result: %+v", mRes)
	}
	delAgain := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodDelete, "/api/watchlist/"+movie2.ID, nil)
	_ = json.Unmarshal(delAgain.Body.Bytes(), &mRes)
	if mRes.InWatchlist || mRes.Count != 3 {
		t.Fatalf("unexpected idempotent delete result: %+v", mRes)
	}
}

func TestWatchlistAndVisibility_EdgeCasesAndErrors(t *testing.T) {
	h, mux, store, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	alice, _ := authSvc.CreateUser(ctx, "alice", "alice123", false)
	bob, _ := authSvc.CreateUser(ctx, "bob", "bob12345", false)

	aliceTok, _ := authSvc.AuthenticateByName(ctx, "alice", "alice123", "", auth.ClientInfo{DeviceID: "d1"})
	bobTok, _ := authSvc.AuthenticateByName(ctx, "bob", "bob12345", "", auth.ClientInfo{DeviceID: "d2"})

	// 1. Private vs public playlist in watchlist.
	privPL, err := repo.CreatePlaylist(ctx, "Alice Private", "Audio", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodPost, "/api/watchlist/"+privPL.ID, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob adding Alice's private playlist, got %d", rec.Code)
	}
	// Make it public -> Bob can add it!
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/Playlists/"+privPL.ID+"/Visibility", map[string]any{"IsPublic": true}); rec.Code != http.StatusOK {
		t.Fatalf("toggle public: %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodPost, "/api/watchlist/"+privPL.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for Bob adding Alice's public playlist, got %d", rec.Code)
	}

	// 2. Corrupt JSON and duplicate/blank IDs in server_config are handled gracefully.
	_, _ = store.Writer.ExecContext(ctx, `INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES(?, '{corrupt', 1)`, watchlistConfigKey(bob.ID))
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodGet, "/api/watchlist", nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on corrupt watchlist json, got %d", rec.Code)
	}
	rawDups, _ := json.Marshal([]string{"", privPL.ID, privPL.ID, guid.New()})
	_, _ = store.Writer.ExecContext(ctx, `INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES(?, ?, 1)`, watchlistConfigKey(bob.ID), string(rawDups))
	// StartIndex beyond total returns empty slice.
	recPage := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodGet, "/api/watchlist?StartIndex=10&Limit=5", nil)
	if recPage.Code != http.StatusOK {
		t.Fatalf("expected 200 on StartIndex >= total, got %d", recPage.Code)
	}
	var pageRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recPage.Body.Bytes(), &pageRes)
	if pageRes.TotalRecordCount != 1 || len(pageRes.Items) != 0 {
		t.Fatalf("expected total=1 items=0, got %+v", pageRes)
	}

	// 3. Unauthenticated handler (no RequireAuth middleware, no UserId) -> 401.
	noAuthMux := http.NewServeMux()
	hNoAuth := New(repo, h.cfg)
	hNoAuth.SetStore(store)
	hNoAuth.RegisterRoutes(noAuthMux, AuthFuncs{})
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/watchlist"},
		{http.MethodPost, "/api/watchlist/" + privPL.ID},
		{http.MethodDelete, "/api/watchlist/" + privPL.ID},
	} {
		rec := doAuthJSON(t, noAuthMux, "", tc.method, tc.path, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for %s %s without user, got %d", tc.method, tc.path, rec.Code)
		}
	}

	// 4. Missing store (h.store == nil) returns 500 on visibility toggle and watchlist endpoints.
	hNoStore := New(repo, h.cfg)
	noStoreMux := http.NewServeMux()
	hNoStore.RegisterRoutes(noStoreMux, AuthFuncs{
		UserIDFromCtx: func(context.Context) string { return alice.ID },
	})
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodPost, "/Playlists/"+privPL.ID+"/Visibility", map[string]any{"IsPublic": false}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on visibility toggle without store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodGet, "/api/watchlist", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on GET watchlist without store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodPost, "/api/watchlist/"+privPL.ID, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on POST watchlist without store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodDelete, "/api/watchlist/"+privPL.ID, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on DELETE watchlist without store, got %d", rec.Code)
	}
	if err := hNoStore.saveWatchlistIDs(ctx, alice.ID, nil); err == nil {
		t.Fatal("expected error from saveWatchlistIDs without store")
	}
	if ok, err := h.isItemAccessibleForUser(httptest.NewRequest(http.MethodGet, "/", nil), alice.ID, nil); err != nil || ok {
		t.Fatalf("expected false,nil for nil item record, got %v %v", ok, err)
	}

	// 5. Closed DB triggers SQL error branches cleanly (500).
	_ = store.Close()
	if rec := doAuthJSON(t, noAuthMux, "", http.MethodGet, "/api/watchlist?UserId="+alice.ID, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on closed DB GET watchlist, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noAuthMux, "", http.MethodPost, "/api/watchlist/"+privPL.ID+"?UserId="+alice.ID, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on closed DB POST watchlist, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noAuthMux, "", http.MethodDelete, "/api/watchlist/"+privPL.ID+"?UserId="+alice.ID, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on closed DB DELETE watchlist, got %d", rec.Code)
	}
}

func TestPlaylistVisibilityHydrationAndWatchlistCapAndLimitClamp(t *testing.T) {
	h, mux, store, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()
	alice, err := authSvc.CreateUser(ctx, "alice_cap", "pw123", false)
	if err != nil {
		t.Fatal(err)
	}
	aliceTok, err := authSvc.AuthenticateByName(ctx, "alice_cap", "pw123", "", auth.ClientInfo{DeviceID: "d-cap"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Create a public playlist and a private (unset) playlist, verify GET /Playlists hydrates IsPublic.
	pubPL, err := repo.CreatePlaylist(ctx, "Hydrated Public", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	privPL, err := repo.CreatePlaylist(ctx, "Hydrated Private", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.setPlaylistVisibility(ctx, pubPL.ID, true); err != nil {
		t.Fatal(err)
	}

	listRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodGet, "/Playlists", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /Playlists: %d %s", listRec.Code, listRec.Body.String())
	}
	var listRes dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(listRec.Body.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]dto.BaseItemDto, len(listRes.Items))
	for _, it := range listRes.Items {
		byID[guid.Normalize(it.Id)] = it
	}
	if p := byID[guid.Normalize(pubPL.ID)]; p.IsPublic == nil || !*p.IsPublic {
		t.Fatalf("expected GET /Playlists to hydrate IsPublic=true for public playlist, got %v", p.IsPublic)
	}
	if p := byID[guid.Normalize(privPL.ID)]; p.IsPublic == nil || *p.IsPublic {
		t.Fatalf("expected GET /Playlists to hydrate IsPublic=false for unset playlist, got %v", p.IsPublic)
	}

	// 2. Add both playlists to watchlist, verify GET /api/watchlist hydrates IsPublic and clamps Limit.
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/watchlist/"+pubPL.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("add pubPL to watchlist: %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/watchlist/"+privPL.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("add privPL to watchlist: %d", rec.Code)
	}
	wlRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodGet, "/api/watchlist?Limit=999999", nil)
	if wlRec.Code != http.StatusOK {
		t.Fatalf("GET /api/watchlist: %d", wlRec.Code)
	}
	var wlRes dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(wlRec.Body.Bytes(), &wlRes); err != nil {
		t.Fatal(err)
	}
	if wlRes.TotalRecordCount != 2 || len(wlRes.Items) != 2 {
		t.Fatalf("expected 2 watchlist items, got total=%d len=%d", wlRes.TotalRecordCount, len(wlRes.Items))
	}
	if wlRes.Items[0].IsPublic == nil || !*wlRes.Items[0].IsPublic {
		t.Fatalf("expected watchlist item 0 IsPublic=true, got %v", wlRes.Items[0].IsPublic)
	}
	if wlRes.Items[1].IsPublic == nil || *wlRes.Items[1].IsPublic {
		t.Fatalf("expected watchlist item 1 IsPublic=false, got %v", wlRes.Items[1].IsPublic)
	}
	wlLimRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodGet, "/api/watchlist?Limit=1", nil)
	var wlLimRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(wlLimRec.Body.Bytes(), &wlLimRes)
	if wlLimRes.TotalRecordCount != 2 || len(wlLimRes.Items) != 1 {
		t.Fatalf("expected Limit=1 to return 1 of 2 items, got %+v", wlLimRes)
	}

	// 3. Per-user watchlist cap (maxWatchlistPerUser = 5000): adding a new item at cap returns 400; existing item stays 200.
	fullIDs := make([]string, maxWatchlistPerUser)
	fullIDs[0] = guid.Normalize(pubPL.ID)
	for i := 1; i < maxWatchlistPerUser; i++ {
		fullIDs[i] = guid.New()
	}
	rawFull, _ := json.Marshal(fullIDs)
	if _, err := store.Writer.ExecContext(ctx,
		`INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES(?, ?, 1)`,
		watchlistConfigKey(alice.ID), string(rawFull),
	); err != nil {
		t.Fatal(err)
	}
	// Adding already-present item is idempotent (200)
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/watchlist/"+pubPL.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 idempotent add for existing item at cap, got %d: %s", rec.Code, rec.Body.String())
	}
	// Adding a brand-new item exceeds cap -> 400
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/watchlist/"+privPL.ID, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when watchlist reaches maxWatchlistPerUser=%d, got %d: %s", maxWatchlistPerUser, rec.Code, rec.Body.String())
	}
}


