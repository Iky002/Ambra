package collections

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPhotoShareCookiesAreScopedPerToken(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "share_multi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(filepath.Join(tmp, "data"))

	photoDir := filepath.Join(tmp, "photos")
	if err := os.MkdirAll(photoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p1Path := filepath.Join(photoDir, "p1.jpg")
	p2Path := filepath.Join(photoDir, "p2.jpg")
	_ = os.WriteFile(p1Path, []byte("jpg1"), 0o644)
	_ = os.WriteFile(p2Path, []byte("jpg2"), 0o644)

	lib, err := repo.CreateLibrary(ctx, "Photos", "photos", []string{photoDir})
	if err != nil {
		t.Fatal(err)
	}
	p1 := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Photo", MediaType: "Photo", Name: "P1", Path: p1Path}
	p2 := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Photo", MediaType: "Photo", Name: "P2", Path: p2Path}
	_ = repo.UpsertItem(ctx, p1)
	_ = repo.UpsertItem(ctx, p2)

	admin := &sqlite.UserRecord{
		ID: guid.New(), Name: "admin", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, admin)

	h := New(repo, cfg)
	h.SetStore(st)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	createShare := func(name, itemID, pw string) PhotoShareView {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"Name":     name,
			"ItemIds":  []string{itemID},
			"Password": pw,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/photo-shares", strings.NewReader(string(body)))
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("create share %s status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var v PhotoShareView
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	sh1 := createShare("Share1", p1.ID, "secret1")
	sh2 := createShare("Share2", p2.ID, "secret2")

	// Open Share1 and Share2 with their respective passwords.
	authShare := func(token, pw string) *http.Cookie {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/share/"+token, nil)
		req.Header.Set("X-Share-Password", pw)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("auth share %s status=%d body=%s", token, rec.Code, rec.Body.String())
		}
		want := shareAuthCookieName(token)
		for _, c := range rec.Result().Cookies() {
			if c.Name == want {
				return c
			}
		}
		t.Fatalf("expected cookie %q for share %s", want, token)
		return nil
	}

	c1 := authShare(sh1.Token, "secret1")
	c2 := authShare(sh2.Token, "secret2")
	if c1.Name == c2.Name {
		t.Fatalf("expected distinct cookie names per share token, both got %q", c1.Name)
	}

	// Browser carrying BOTH cookies can access both Share1 and Share2 without invalidating either.
	for _, tc := range []struct {
		token string
		want  int
	}{
		{sh1.Token, http.StatusOK},
		{sh2.Token, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/share/"+tc.token, nil)
		req.AddCookie(c1)
		req.AddCookie(c2)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("GET /api/share/%s with both cookies: got %d want %d", tc.token, rec.Code, tc.want)
		}
	}

	// Legacy unscoped cookie name still works as read fallback.
	legacyReq := httptest.NewRequest(http.MethodGet, "/api/share/"+sh1.Token, nil)
	legacyReq.AddCookie(&http.Cookie{Name: photoShareCookieName, Value: c1.Value})
	legacyRec := httptest.NewRecorder()
	mux.ServeHTTP(legacyRec, legacyReq)
	if legacyRec.Code != http.StatusOK {
		t.Fatalf("expected legacy cookie fallback 200, got %d", legacyRec.Code)
	}
}

func TestSmartPlaylistPopulatesItemCountAndWatchlistPagination(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "smart_wl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(tmp)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	y2020, y2022, y2024 := 2020, 2022, 2024
	r8, r9, r7 := 8.5, 9.1, 7.0
	var ids []string
	for _, m := range []struct {
		name   string
		year   *int
		rating *float64
	}{
		{"Movie A", &y2020, &r8},
		{"Movie B", &y2022, &r9},
		{"Movie C", &y2024, &r7},
	} {
		id := guid.New()
		ids = append(ids, id)
		if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: id, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video",
			Name: m.name, SortName: strings.ToLower(m.name), ProductionYear: m.year, CommunityRating: m.rating,
		}); err != nil {
			t.Fatal(err)
		}
	}

	user := &sqlite.UserRecord{
		ID: guid.New(), Name: "alice", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, user)

	h := New(repo, cfg)
	h.SetStore(st)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	withUser := func(req *http.Request) *http.Request {
		return req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: user}))
	}

	// 1. SmartPlaylist upsert and list return accurate ItemCount (both SQL-only and post-filtered YearFrom rules).
	createBody := `{"Name":"Top Rated","Rule":{"MediaTypes":["Movie"],"MinRating":8.0}}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/api/smart-playlists", strings.NewReader(createBody))))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/smart-playlists status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created SmartPlaylist
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ItemCount != 2 {
		t.Fatalf("expected created SmartPlaylist ItemCount=2, got %d", created.ItemCount)
	}

	createBody2 := `{"Name":"Recent","Rule":{"MediaTypes":["Movie"],"YearFrom":2022}}`
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, withUser(httptest.NewRequest(http.MethodPost, "/api/smart-playlists", strings.NewReader(createBody2))))
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /api/smart-playlists 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, withUser(httptest.NewRequest(http.MethodGet, "/api/smart-playlists", nil)))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/smart-playlists status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var listResp dto.QueryResult[SmartPlaylist]
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 2 || listResp.Items[0].ItemCount != 2 || listResp.Items[1].ItemCount != 2 {
		t.Fatalf("expected ItemCount=2 on both listed smart playlists, got %+v", listResp.Items)
	}

	// 2. Watchlist pagination returns accurate TotalRecordCount and exact slice.
	for _, id := range ids {
		wRec := httptest.NewRecorder()
		mux.ServeHTTP(wRec, withUser(httptest.NewRequest(http.MethodPost, "/api/watchlist/"+id, nil)))
		if wRec.Code != http.StatusOK {
			t.Fatalf("POST /api/watchlist/%s status=%d body=%s", id, wRec.Code, wRec.Body.String())
		}
	}
	getWL := httptest.NewRecorder()
	mux.ServeHTTP(getWL, withUser(httptest.NewRequest(http.MethodGet, "/api/watchlist?StartIndex=1&Limit=1", nil)))
	if getWL.Code != http.StatusOK {
		t.Fatalf("GET /api/watchlist status=%d body=%s", getWL.Code, getWL.Body.String())
	}
	var wlResp dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(getWL.Body.Bytes(), &wlResp); err != nil {
		t.Fatal(err)
	}
	if wlResp.TotalRecordCount != 3 || len(wlResp.Items) != 1 || wlResp.Items[0].Id != ids[1] {
		t.Fatalf("unexpected paginated watchlist: total=%d items=%+v", wlResp.TotalRecordCount, wlResp.Items)
	}
}

func TestSmartPlaylistSQLPushdownPast2000Rows(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "smart_2000.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(tmp)

	lib, err := repo.CreateLibrary(ctx, "Huge", "mixed", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	// Bulk-insert 2,050 noise movies from year 1990 added 60 days ago with sort_name "aaa_..."
	// so they would completely fill the old 2,000-row Go post-fetch cap when sorted ascending!
	now := time.Now().UTC().Unix()
	oldTS := now - 60*86400
	tx, err := st.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO items (
			id, internal_id, library_id, parent_id, type, media_type, is_folder, is_strm,
			name, sort_name, sort_key, production_year, etag, extra_type, extra_json, date_created, date_modified
		) VALUES (?, ?, ?, ?, 'Movie', 'Video', 0, 0, ?, ?, ?, 1990, 'e', '', '{}', ?, ?)
	`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	for i := 0; i < 2050; i++ {
		id := guid.New()
		name := "AAA Noise"
		sortName := "aaa_noise"
		if _, err := stmt.ExecContext(ctx, id, i+1, lib.ID, lib.ID, name, sortName, sortName, oldTS, oldTS); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Insert 5 recent target items with sort_name "zzz_..." (after all 2,050 noise rows!)
	// mixing Book + Movie + Episode to exercise multi-MediaTypes ("Movie", "Book") + YearFrom + YearTo + AddedWithinDays.
	y2023, y2024, y2026 := 2023, 2024, 2026
	targets := []*sqlite.ItemRecord{
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "ZZZ Movie 2023", SortName: "zzz_1", ProductionYear: &y2023},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "ZZZ Movie 2024", SortName: "zzz_2", ProductionYear: &y2024},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Book", MediaType: "Book", Name: "ZZZ Book 2024", SortName: "zzz_3", ProductionYear: &y2024},
		// Excluded by YearTo=2024:
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "ZZZ Future 2026", SortName: "zzz_4", ProductionYear: &y2026},
		// Excluded by MediaTypes=["Movie","Book"]:
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Episode", MediaType: "Video", Name: "ZZZ Ep 2024", SortName: "zzz_5", ProductionYear: &y2024},
	}
	for _, rec := range targets {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	user := &sqlite.UserRecord{
		ID: guid.New(), Name: "admin", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	h := New(repo, cfg)
	h.SetStore(st)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	withUser := func(req *http.Request) *http.Request {
		return req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: user}))
	}

	createBody := `{
		"Name": "Recent Movies & Books",
		"Rule": {
			"MediaTypes": ["Movie", "Book"],
			"YearFrom": 2023,
			"YearTo": 2024,
			"AddedWithinDays": 7,
			"SortBy": "SortName",
			"SortOrder": "Ascending",
			"Limit": 50
		}
	}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/api/smart-playlists", strings.NewReader(createBody))))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/smart-playlists status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created SmartPlaylist
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ItemCount != 3 {
		t.Fatalf("expected ItemCount=3 past 2050 noise rows, got %d", created.ItemCount)
	}

	itemsRec := httptest.NewRecorder()
	mux.ServeHTTP(itemsRec, withUser(httptest.NewRequest(http.MethodGet, "/api/smart-playlists/"+created.ID+"/items", nil)))
	if itemsRec.Code != http.StatusOK {
		t.Fatalf("GET smart playlist items status=%d body=%s", itemsRec.Code, itemsRec.Body.String())
	}
	var itemsResp dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(itemsRec.Body.Bytes(), &itemsResp); err != nil {
		t.Fatal(err)
	}
	if itemsResp.TotalRecordCount != 3 || len(itemsResp.Items) != 3 {
		t.Fatalf("expected 3 matching items past 2050 noise rows, got total=%d len=%d", itemsResp.TotalRecordCount, len(itemsResp.Items))
	}
}

