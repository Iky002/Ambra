package compatmedia

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func setupMissingTestHandler(t *testing.T) (*Handler, http.Handler, *sqlite.Store, *sqlite.LibraryRepo, *sqlite.UserRepo) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "compat_missing.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(t.TempDir())
	h := New(repo, nil, nil, nil, st, cfg)
	h.SetUserRepo(userRepo)
	router := h.BuildRouter(AuthFuncs{})
	return h, router, st, repo, userRepo
}

func seedMissingLibrary(t *testing.T, st *sqlite.Store, id, name, ctype string) string {
	t.Helper()
	normID := guid.Normalize(id)
	_, err := st.Writer.ExecContext(context.Background(),
		`INSERT OR IGNORE INTO libraries (id, name, collection_type, paths_json, options_json, created_at) VALUES (?, ?, ?, '["/media"]', '{}', ?)`,
		normID, name, ctype, time.Now().Unix(),
	)
	if err != nil {
		t.Fatalf("seed library: %v", err)
	}
	return normID
}

func seedMissingEpisode(t *testing.T, st *sqlite.Store, libID, seriesID, seriesName, seasonID string, seasonNum, epNum int) {
	t.Helper()
	id := guid.New()
	extra, _ := json.Marshal(sqlite.ItemExtra{SeriesName: seriesName})
	_, err := st.Writer.ExecContext(context.Background(), `
		INSERT INTO items (
			id, library_id, parent_id, series_id, season_id, type, media_type,
			name, sort_name, parent_index_number, index_number, etag, extra_json,
			date_created, date_modified
		) VALUES (?, ?, ?, ?, ?, 'Episode', 'Video', ?, ?, ?, ?, 'etag', ?, ?, ?)`,
		id, libID, seasonID, seriesID, seasonID,
		"Ep", "Ep", seasonNum, epNum, string(extra), time.Now().Unix(), time.Now().Unix(),
	)
	if err != nil {
		t.Fatalf("seed episode s%de%d: %v", seasonNum, epNum, err)
	}
}

func TestShowsMissingGapsPaginationCapAndPolicies(t *testing.T) {
	_, router, st, _, userRepo := setupMissingTestHandler(t)
	ctx := context.Background()

	lib1 := seedMissingLibrary(t, st, "lib-tv-1", "TV Shows", "tvshows")
	lib2 := seedMissingLibrary(t, st, "lib-tv-2", "Restricted TV", "tvshows")

	seriesA := guid.Normalize("series-a")
	seasonA1 := guid.Normalize("season-a-1")
	seriesB := guid.Normalize("series-b")
	seasonB1 := guid.Normalize("season-b-1")

	// Series A Season 1 has E01, E03, E05 -> missing E02 and E04
	seedMissingEpisode(t, st, lib1, seriesA, "Alpha Show", seasonA1, 1, 1)
	seedMissingEpisode(t, st, lib1, seriesA, "Alpha Show", seasonA1, 1, 3)
	seedMissingEpisode(t, st, lib1, seriesA, "Alpha Show", seasonA1, 1, 5)

	// Series B Season 1 in lib2 has E01 and E9999 -> capped at 200 gaps
	seedMissingEpisode(t, st, lib2, seriesB, "Beta Show", seasonB1, 1, 1)
	seedMissingEpisode(t, st, lib2, seriesB, "Beta Show", seasonB1, 1, 9999)

	// Admin user sees both series (2 + 200 = 202 missing episodes)
	admin := &sqlite.UserRecord{ID: guid.Normalize("admin-1"), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true)}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/Shows/Missing?Limit=500", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var res dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if res.TotalRecordCount != 202 || len(res.Items) != 202 {
		t.Fatalf("expected 202 missing episodes (2 + 200 cap), got total=%d len=%d", res.TotalRecordCount, len(res.Items))
	}
	if res.Items[0].LocationType != "Virtual" || res.Items[0].Type != "Episode" || res.Items[0].Name != "Episode 2" || *res.Items[0].IndexNumber != 2 {
		t.Fatalf("unexpected first missing episode: %+v", res.Items[0])
	}
	if res.Items[1].Name != "Episode 4" || *res.Items[1].IndexNumber != 4 {
		t.Fatalf("unexpected second missing episode: %+v", res.Items[1])
	}

	// Filter by SeriesId + pagination
	req = httptest.NewRequest(http.MethodGet, "/Shows/Missing?SeriesId="+seriesA+"&StartIndex=1&Limit=1", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res.TotalRecordCount != 2 || len(res.Items) != 1 || res.Items[0].Name != "Episode 4" {
		t.Fatalf("unexpected paged SeriesId result: %+v", res)
	}

	// Non-admin restricted to lib1 only sees Series A (2 gaps)
	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableAllFolders = false
	pol.EnabledFolders = []string{lib1}
	regular := &sqlite.UserRecord{ID: guid.Normalize("user-1"), Name: "alice", IsAdmin: false, Policy: pol}
	if err := userRepo.CreateUser(ctx, regular); err != nil {
		t.Fatalf("create user: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/Shows/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: regular}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res.TotalRecordCount != 2 || len(res.Items) != 2 {
		t.Fatalf("expected restricted user to see only 2 gaps, got total=%d len=%d", res.TotalRecordCount, len(res.Items))
	}

	// Non-admin requesting another user's UserId -> 403
	req = httptest.NewRequest(http.MethodGet, "/Shows/Missing?UserId="+admin.ID, nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: regular}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user UserId, got %d", rr.Code)
	}
}

func TestCollectionMissingGapsAndAccessControl(t *testing.T) {
	_, router, st, repo, userRepo := setupMissingTestHandler(t)
	ctx := context.Background()

	lib1 := seedMissingLibrary(t, st, "lib-mov-1", "Movies", "movies")
	boxID := guid.Normalize("box-trilogy")
	m1 := guid.Normalize("mov-1")
	m4 := guid.Normalize("mov-4")

	now := time.Now().Unix()
	// Insert BoxSet and child movies with IndexNumber 1 and 4 -> missing Part 2 and Part 3
	_, err := st.Writer.ExecContext(ctx, `
		INSERT INTO items (id, library_id, type, is_folder, name, sort_name, etag, extra_json, date_created, date_modified)
		VALUES (?, ?, 'BoxSet', 1, 'Sci-Fi Saga', 'Sci-Fi Saga', 'etag', '{}', ?, ?)`,
		boxID, lib1, now, now,
	)
	if err != nil {
		t.Fatalf("seed BoxSet: %v", err)
	}
	for _, m := range []struct {
		id  string
		idx int
	}{{m1, 1}, {m4, 4}} {
		_, err := st.Writer.ExecContext(ctx, `
			INSERT INTO items (id, library_id, type, media_type, name, sort_name, index_number, etag, extra_json, date_created, date_modified)
			VALUES (?, ?, 'Movie', 'Video', 'Part', 'Part', ?, 'etag', '{}', ?, ?)`,
			m.id, lib1, m.idx, now, now,
		)
		if err != nil {
			t.Fatalf("seed movie %s: %v", m.id, err)
		}
	}
	if _, err := repo.AddItemsToContainer(ctx, boxID, []string{m1, m4}, false); err != nil {
		t.Fatalf("AddItemsToContainer: %v", err)
	}

	admin := &sqlite.UserRecord{ID: guid.Normalize("admin-c"), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true)}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}

	// Unknown collection -> 404
	req := httptest.NewRequest(http.MethodGet, "/Collections/unknown/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown collection, got %d", rr.Code)
	}

	// Non-BoxSet item -> 404
	req = httptest.NewRequest(http.MethodGet, "/Collections/"+m1+"/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-BoxSet item, got %d", rr.Code)
	}

	// Valid BoxSet -> returns missing Part 2 & Part 3
	req = httptest.NewRequest(http.MethodGet, "/Collections/"+boxID+"/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var res dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if res.TotalRecordCount != 2 || len(res.Items) != 2 {
		t.Fatalf("expected 2 missing collection parts, got total=%d len=%d", res.TotalRecordCount, len(res.Items))
	}
	if res.Items[0].LocationType != "Virtual" || *res.Items[0].IndexNumber != 2 || res.Items[1].LocationType != "Virtual" || *res.Items[1].IndexNumber != 3 {
		t.Fatalf("unexpected missing collection items: %+v", res.Items)
	}

	// Pagination StartIndex=1&Limit=1
	req = httptest.NewRequest(http.MethodGet, "/Collections/"+boxID+"/Missing?StartIndex=1&Limit=1", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res.TotalRecordCount != 2 || len(res.Items) != 1 || *res.Items[0].IndexNumber != 3 {
		t.Fatalf("unexpected paged collection missing result: %+v", res)
	}

	// User without access to lib1 -> 403
	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableAllFolders = false
	pol.EnabledFolders = []string{guid.Normalize("other-lib")}
	restricted := &sqlite.UserRecord{ID: guid.Normalize("user-c"), Name: "bob", IsAdmin: false, Policy: pol}
	if err := userRepo.CreateUser(ctx, restricted); err != nil {
		t.Fatalf("create user: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/Collections/"+boxID+"/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: restricted}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted library user, got %d", rr.Code)
	}

	// Cross-user UserId -> 403
	req = httptest.NewRequest(http.MethodGet, "/Collections/"+boxID+"/Missing?UserId="+admin.ID, nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: restricted}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user UserId, got %d", rr.Code)
	}
}

func TestShowsMissingParentalPolicyAndParentFilter(t *testing.T) {
	_, router, st, _, userRepo := setupMissingTestHandler(t)
	ctx := context.Background()

	lib1 := seedMissingLibrary(t, st, "lib-pol-1", "TV", "tvshows")
	seriesPG := guid.Normalize("series-pg")
	seasonPG := guid.Normalize("season-pg-1")
	now := time.Now().Unix()

	insertEp := func(seriesID, seasonID string, sNum, eNum int, rating string) {
		extra, _ := json.Marshal(sqlite.ItemExtra{SeriesName: "PG Show"})
		_, err := st.Writer.ExecContext(ctx, `
			INSERT INTO items (
				id, library_id, parent_id, series_id, season_id, type, media_type,
				name, sort_name, parent_index_number, index_number, official_rating, parental_rating_value,
				etag, extra_json, date_created, date_modified
			) VALUES (?, ?, ?, ?, ?, 'Episode', 'Video', 'Ep', 'Ep', ?, ?, ?, ?, 'etag', ?, ?, ?)`,
			guid.New(), lib1, seasonID, seriesID, seasonID,
			sNum, eNum, rating, sqlite.ParseParentalRatingValue(rating), string(extra), now, now,
		)
		if err != nil {
			t.Fatalf("insert episode: %v", err)
		}
	}

	// E01 (PG), E03 (PG), E05 (R-rated) -> for PG user, max accessible is E03 so only E02 is missing!
	insertEp(seriesPG, seasonPG, 1, 1, "PG")
	insertEp(seriesPG, seasonPG, 1, 3, "PG")
	insertEp(seriesPG, seasonPG, 1, 5, "R")

	maxPG := sqlite.ParseParentalRatingValue("PG")
	kidPol := sqlite.DefaultUserPolicy(false)
	kidPol.MaxParentalRating = &maxPG
	kid := &sqlite.UserRecord{ID: guid.Normalize("kid-tv"), Name: "kid", IsAdmin: false, Policy: kidPol}
	if err := userRepo.CreateUser(ctx, kid); err != nil {
		t.Fatalf("create kid: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/Shows/Missing?ParentId="+lib1, nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: kid}))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var res dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.TotalRecordCount != 1 || len(res.Items) != 1 || *res.Items[0].IndexNumber != 2 {
		t.Fatalf("expected only Episode 2 missing for PG user, got %+v", res)
	}

	// User with empty allowed libraries gets empty 200 response.
	emptyPol := sqlite.DefaultUserPolicy(false)
	emptyPol.EnableAllFolders = false
	emptyPol.EnabledFolders = []string{}
	noLibUser := &sqlite.UserRecord{ID: guid.Normalize("nolib-tv"), Name: "nolib", IsAdmin: false, Policy: emptyPol}
	if err := userRepo.CreateUser(ctx, noLibUser); err != nil {
		t.Fatalf("create nolib user: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/Shows/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: noLibUser}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for empty allowed libs, got %d", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res.TotalRecordCount != 0 || len(res.Items) != 0 {
		t.Fatalf("expected 0 missing for empty allowed libs, got %+v", res)
	}
}

func TestCollectionMissingDoesNotLeakPolicyHiddenItemsAsMissing(t *testing.T) {
	_, router, st, repo, userRepo := setupMissingTestHandler(t)
	ctx := context.Background()

	lib1 := seedMissingLibrary(t, st, "lib-col-pol", "Movies", "movies")
	boxID := guid.Normalize("box-pol-saga")
	m1 := guid.Normalize("mov-pol-1")
	m2 := guid.Normalize("mov-pol-2")
	m4 := guid.Normalize("mov-pol-4")
	now := time.Now().Unix()

	_, err := st.Writer.ExecContext(ctx, `
		INSERT INTO items (id, library_id, type, is_folder, name, sort_name, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified)
		VALUES (?, ?, 'BoxSet', 1, 'Mixed Saga', 'Mixed Saga', 'PG', ?, 'etag', '{}', ?, ?)`,
		boxID, lib1, sqlite.ParseParentalRatingValue("PG"), now, now,
	)
	if err != nil {
		t.Fatalf("seed box: %v", err)
	}

	// Part 1 (PG), Part 2 (R - hidden from kid), Part 4 (PG). Part 3 genuinely does not exist.
	for _, m := range []struct {
		id     string
		idx    int
		rating string
	}{
		{m1, 1, "PG"},
		{m2, 2, "R"},
		{m4, 4, "PG"},
	} {
		_, err := st.Writer.ExecContext(ctx, `
			INSERT INTO items (id, library_id, type, media_type, name, sort_name, index_number, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified)
			VALUES (?, ?, 'Movie', 'Video', 'Part', 'Part', ?, ?, ?, 'etag', '{}', ?, ?)`,
			m.id, lib1, m.idx, m.rating, sqlite.ParseParentalRatingValue(m.rating), now, now,
		)
		if err != nil {
			t.Fatalf("seed movie %s: %v", m.id, err)
		}
	}
	if _, err := repo.AddItemsToContainer(ctx, boxID, []string{m1, m2, m4}, false); err != nil {
		t.Fatalf("AddItemsToContainer: %v", err)
	}

	maxPG := sqlite.ParseParentalRatingValue("PG")
	kidPol := sqlite.DefaultUserPolicy(false)
	kidPol.MaxParentalRating = &maxPG
	kid := &sqlite.UserRecord{ID: guid.Normalize("kid-col"), Name: "kid-col", IsAdmin: false, Policy: kidPol}
	if err := userRepo.CreateUser(ctx, kid); err != nil {
		t.Fatalf("create kid: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/Collections/"+boxID+"/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: kid}))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var res dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Part 2 exists in DB (R-rated) so it must NOT be reported as missing; ONLY Part 3 is genuinely missing!
	if res.TotalRecordCount != 1 || len(res.Items) != 1 || *res.Items[0].IndexNumber != 3 {
		t.Fatalf("expected ONLY Part 3 missing (policy-hidden Part 2 must not be reported), got %+v", res)
	}
}

func TestShowsMissingDoesNotReportPolicyHiddenEpisodeAsMissing(t *testing.T) {
	_, router, st, _, userRepo := setupMissingTestHandler(t)
	ctx := context.Background()

	lib1 := seedMissingLibrary(t, st, "lib-tv-hidden", "TV Shows", "tvshows")
	seriesID := guid.Normalize("series-tvpg")
	seasonID := guid.Normalize("season-tvpg-1")
	now := time.Now().Unix()

	if _, err := st.Writer.ExecContext(ctx, `
		INSERT INTO items (id, library_id, type, is_folder, name, sort_name, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified)
		VALUES (?, ?, 'Series', 1, 'Family Drama', 'Family Drama', 'TV-PG', ?, 'etag', '{}', ?, ?)`,
		seriesID, lib1, sqlite.ParseParentalRatingValue("TV-PG"), now, now,
	); err != nil {
		t.Fatalf("seed series: %v", err)
	}

	insertEp := func(epNum int, rating string) {
		t.Helper()
		extra, _ := json.Marshal(sqlite.ItemExtra{SeriesName: "Family Drama"})
		if _, err := st.Writer.ExecContext(ctx, `
			INSERT INTO items (
				id, library_id, parent_id, series_id, season_id, type, media_type,
				name, sort_name, parent_index_number, index_number, official_rating, parental_rating_value,
				etag, extra_json, date_created, date_modified
			) VALUES (?, ?, ?, ?, ?, 'Episode', 'Video', 'Ep', 'Ep', 1, ?, ?, ?, 'etag', ?, ?, ?)`,
			guid.New(), lib1, seasonID, seriesID, seasonID,
			epNum, rating, sqlite.ParseParentalRatingValue(rating), string(extra), now, now,
		); err != nil {
			t.Fatalf("seed episode %d: %v", epNum, err)
		}
	}

	// S01E01 (TV-PG), S01E02 (TV-MA - blocked for kid), S01E03 (TV-PG).
	// S01E02 exists in DB so it must NOT be reported as missing!
	insertEp(1, "TV-PG")
	insertEp(2, "TV-MA")
	insertEp(3, "TV-PG")

	maxPG := sqlite.ParseParentalRatingValue("TV-PG")
	kidPol := sqlite.DefaultUserPolicy(false)
	kidPol.MaxParentalRating = &maxPG
	kid := &sqlite.UserRecord{ID: guid.Normalize("kid-show-hidden"), Name: "kid-show", IsAdmin: false, Policy: kidPol}
	if err := userRepo.CreateUser(ctx, kid); err != nil {
		t.Fatalf("create kid: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/Shows/Missing?SeriesId="+seriesID, nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: kid}))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var res dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.TotalRecordCount != 0 || len(res.Items) != 0 {
		t.Fatalf("expected 0 missing episodes when S01E02 is policy-blocked, got %+v", res)
	}

	// Adding S01E05 (TV-PG) creates a genuine gap at S01E04, while S01E02 remains suppressed.
	insertEp(5, "TV-PG")
	req = httptest.NewRequest(http.MethodGet, "/Shows/Missing?SeriesId="+seriesID, nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: kid}))
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.TotalRecordCount != 1 || len(res.Items) != 1 || *res.Items[0].IndexNumber != 4 {
		t.Fatalf("expected ONLY Episode 4 missing (policy-blocked S01E02 suppressed), got %+v", res)
	}
}

