package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestQueryItemsMinDateLastSaved(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "sync_query.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)
	h := New(repo, nil, cfg)
	h.SetUserRepo(userRepo)

	admin := &sqlite.UserRecord{
		ID: guid.New(), Name: "admin", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, admin)

	lib, _ := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	oldItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "OldMovie", SortName: "oldmovie",
		DateModified: 1700000000, // 2023-11-14T22:13:20Z
	}
	newItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "NewMovie", SortName: "newmovie",
		DateModified: 1767225600, // 2026-01-01T00:00:00Z
	}
	_ = repo.UpsertItem(ctx, oldItem)
	_ = repo.UpsertItem(ctx, newItem)
	// Ensure exact date_modified values in SQLite
	_, _ = store.Writer.ExecContext(ctx, `UPDATE items SET date_modified = ? WHERE id = ?`, 1700000000, oldItem.ID)
	_, _ = store.Writer.ExecContext(ctx, `UPDATE items SET date_modified = ? WHERE id = ?`, 1767225600, newItem.ID)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(c context.Context) string { return admin.ID },
	})

	// 1. RFC3339 MinDateLastSaved
	req := httptest.NewRequest(http.MethodGet, "/Users/"+admin.ID+"/Items?Recursive=true&IncludeItemTypes=Movie&MinDateLastSaved=2025-01-01T00:00:00Z", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var qr dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(rec.Body.Bytes(), &qr)
	if qr.TotalRecordCount != 1 || len(qr.Items) != 1 || qr.Items[0].Id != newItem.ID {
		t.Fatalf("expected only NewMovie via MinDateLastSaved RFC3339, got %+v", qr)
	}

	// 2. Unix seconds MinDateLastSavedForUser + both params takes max
	req2 := httptest.NewRequest(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Movie&MinDateLastSaved=2020-01-01&MinDateLastSavedForUser=1767225600", nil)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec2.Code)
	}
	var qr2 dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(rec2.Body.Bytes(), &qr2)
	if qr2.TotalRecordCount != 1 || len(qr2.Items) != 1 || qr2.Items[0].Id != newItem.ID {
		t.Fatalf("expected only NewMovie via MinDateLastSavedForUser unix ts, got %+v", qr2)
	}

	// 3. Invalid timestamp ignored
	if parseQueryTimestamp("not-a-timestamp") != nil {
		t.Fatal("expected nil for invalid timestamp")
	}
}

func TestResumeItemsMediaTypesFilter(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "resume_mt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)
	h := New(repo, nil, cfg)
	h.SetUserRepo(userRepo)

	admin := &sqlite.UserRecord{
		ID: guid.New(), Name: "admin", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, admin)

	lib, _ := repo.CreateLibrary(ctx, "Mixed", "movies", []string{tmp})
	rt := int64(3600 * 10_000_000)
	vid := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "ResumableVid", SortName: "resumablevid",
		RuntimeTicks: &rt,
	}
	aud := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Audio", MediaType: "Audio", Name: "ResumableAud", SortName: "resumableaud",
		RuntimeTicks: &rt,
	}
	_ = repo.UpsertItem(ctx, vid)
	_ = repo.UpsertItem(ctx, aud)
	_, err = store.Writer.ExecContext(ctx,
		`INSERT INTO user_item_data (user_id, item_id, played, play_count, playback_position_ticks, last_played_date)
		 VALUES (?, ?, 0, 0, ?, 1700000001), (?, ?, 0, 0, ?, 1700000002)`,
		admin.ID, vid.ID, 600*10_000_000, admin.ID, aud.ID, 300*10_000_000,
	)
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(c context.Context) string { return admin.ID },
	})

	// 1. MediaTypes=Video
	recV := httptest.NewRecorder()
	mux.ServeHTTP(recV, httptest.NewRequest(http.MethodGet, "/Users/"+admin.ID+"/Items/Resume?MediaTypes=Video", nil))
	if recV.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", recV.Code)
	}
	var qrV dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recV.Body.Bytes(), &qrV)
	if qrV.TotalRecordCount != 1 || len(qrV.Items) != 1 || qrV.Items[0].Id != vid.ID {
		t.Fatalf("expected only Video resume item, got %+v", qrV)
	}

	// 2. MediaTypes=Audio
	recA := httptest.NewRecorder()
	mux.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/Users/"+admin.ID+"/Items/Resume?MediaTypes=Audio", nil))
	var qrA dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recA.Body.Bytes(), &qrA)
	if qrA.TotalRecordCount != 1 || len(qrA.Items) != 1 || qrA.Items[0].Id != aud.ID {
		t.Fatalf("expected only Audio resume item, got %+v", qrA)
	}

	// 3. MediaTypes=Video,Audio with StartIndex=1&Limit=1 and out-of-range StartIndex
	recPage := httptest.NewRecorder()
	mux.ServeHTTP(recPage, httptest.NewRequest(http.MethodGet, "/Users/"+admin.ID+"/Items/Resume?MediaTypes=Video,Audio&StartIndex=1&Limit=1", nil))
	var qrPage dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recPage.Body.Bytes(), &qrPage)
	if qrPage.TotalRecordCount != 2 || len(qrPage.Items) != 1 {
		t.Fatalf("expected TotalRecordCount=2 and 1 paginated item, got total=%d len=%d", qrPage.TotalRecordCount, len(qrPage.Items))
	}

	recEmpty := httptest.NewRecorder()
	mux.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/Users/"+admin.ID+"/Items/Resume?MediaTypes=Video&StartIndex=5&Limit=10", nil))
	var qrEmpty dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recEmpty.Body.Bytes(), &qrEmpty)
	if qrEmpty.TotalRecordCount != 1 || len(qrEmpty.Items) != 0 {
		t.Fatalf("expected empty slice with TotalRecordCount=1, got %+v", qrEmpty)
	}

	// 4. itemEffectiveMediaType fallback coverage
	for _, tc := range []struct {
		typ, want string
	}{
		{"Episode", "Video"},
		{"AudioBook", "Audio"},
		{"Photo", "Photo"},
		{"Book", "Book"},
		{"Folder", ""},
	} {
		if got := itemEffectiveMediaType(dto.BaseItemDto{Type: tc.typ}); got != tc.want {
			t.Fatalf("itemEffectiveMediaType(%q) = %q, want %q", tc.typ, got, tc.want)
		}
	}
}

func TestNextUpStartIndexAndParentId(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "nextup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)
	h := New(repo, nil, cfg)
	h.SetUserRepo(userRepo)

	admin := &sqlite.UserRecord{
		ID: guid.New(), Name: "admin", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, admin)

	libA, _ := repo.CreateLibrary(ctx, "TV A", "tvshows", []string{filepath.Join(tmp, "tva")})
	libB, _ := repo.CreateLibrary(ctx, "TV B", "tvshows", []string{filepath.Join(tmp, "tvb")})

	restrictedPol := sqlite.DefaultUserPolicy(false)
	restrictedPol.EnableAllFolders = false
	restrictedPol.EnabledFolders = []string{libA.ID}
	restrictedUser := &sqlite.UserRecord{
		ID: guid.New(), Name: "userA", IsAdmin: false,
		Policy: restrictedPol, Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, restrictedUser)

	seedShow := func(libID, name string) (seriesID, seasonID, ep2ID string) {
		seriesID = guid.New()
		seasonID = guid.New()
		ep1ID := guid.New()
		ep2ID = guid.New()
		s1 := 1
		e1, e2 := 1, 2
		_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: seriesID, LibraryID: libID, ParentID: libID, Type: "Series", Name: name, SortName: name,
		})
		_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: seasonID, LibraryID: libID, ParentID: seriesID, SeriesID: seriesID, Type: "Season", Name: "Season 1", SortName: "01", IndexNumber: &s1,
		})
		_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: ep1ID, LibraryID: libID, ParentID: seasonID, SeriesID: seriesID, SeasonID: seasonID,
			Type: "Episode", MediaType: "Video", Name: name + " E1", SortName: "01", ParentIndexNumber: &s1, IndexNumber: &e1,
		})
		_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: ep2ID, LibraryID: libID, ParentID: seasonID, SeriesID: seriesID, SeasonID: seasonID,
			Type: "Episode", MediaType: "Video", Name: name + " E2", SortName: "02", ParentIndexNumber: &s1, IndexNumber: &e2,
		})
		_, _ = repo.MarkPlayed(ctx, admin.ID, ep1ID)
		_, _ = repo.MarkPlayed(ctx, restrictedUser.ID, ep1ID)
		return seriesID, seasonID, ep2ID
	}

	s1ID, s1SeasonID, s1Ep2 := seedShow(libA.ID, "AlphaShow")
	_, _, _ = seedShow(libA.ID, "BetaShow")
	s3ID, _, _ := seedShow(libB.ID, "GammaShow")

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(c context.Context) string {
			if ac, ok := middleware.AuthFromContext(c); ok && ac != nil {
				return ac.UserID()
			}
			return admin.ID
		},
	})

	// 1. StartIndex=1&Limit=1 skips first NextUp episode while keeping full TotalRecordCount=3
	recPage := httptest.NewRecorder()
	mux.ServeHTTP(recPage, httptest.NewRequest(http.MethodGet, "/Shows/NextUp?UserId="+admin.ID+"&StartIndex=1&Limit=1", nil))
	var qrPage dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recPage.Body.Bytes(), &qrPage)
	if qrPage.TotalRecordCount != 3 || len(qrPage.Items) != 1 {
		t.Fatalf("expected NextUp StartIndex=1&Limit=1 -> total=3 len=1, got total=%d len=%d", qrPage.TotalRecordCount, len(qrPage.Items))
	}

	// Out-of-range StartIndex -> empty slice
	recOOR := httptest.NewRecorder()
	mux.ServeHTTP(recOOR, httptest.NewRequest(http.MethodGet, "/Shows/NextUp?UserId="+admin.ID+"&StartIndex=10&Limit=5", nil))
	var qrOOR dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recOOR.Body.Bytes(), &qrOOR)
	if len(qrOOR.Items) != 0 {
		t.Fatalf("expected empty NextUp for StartIndex=10, got %d", len(qrOOR.Items))
	}

	// 2. ParentId=<libA> -> 2 episodes (AlphaShow & BetaShow)
	recLib := httptest.NewRecorder()
	mux.ServeHTTP(recLib, httptest.NewRequest(http.MethodGet, "/Shows/NextUp?UserId="+admin.ID+"&ParentId="+libA.ID, nil))
	var qrLib dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recLib.Body.Bytes(), &qrLib)
	if qrLib.TotalRecordCount != 2 || len(qrLib.Items) != 2 {
		t.Fatalf("expected 2 NextUp episodes for libA, got total=%d len=%d", qrLib.TotalRecordCount, len(qrLib.Items))
	}

	// 3. ParentId=<series1> and ParentId=<season1> -> only s1Ep2
	for _, pid := range []string{s1ID, s1SeasonID} {
		recP := httptest.NewRecorder()
		mux.ServeHTTP(recP, httptest.NewRequest(http.MethodGet, "/Shows/NextUp?UserId="+admin.ID+"&ParentId="+pid, nil))
		var qrP dto.QueryResult[dto.BaseItemDto]
		_ = json.Unmarshal(recP.Body.Bytes(), &qrP)
		if qrP.TotalRecordCount != 1 || len(qrP.Items) != 1 || qrP.Items[0].Id != s1Ep2 {
			t.Fatalf("ParentId=%s expected only %s, got %+v", pid, s1Ep2, qrP)
		}
	}

	// 4. Unknown ParentId -> empty result
	recUnk := httptest.NewRecorder()
	mux.ServeHTTP(recUnk, httptest.NewRequest(http.MethodGet, "/Shows/NextUp?UserId="+admin.ID+"&ParentId=nonexistent", nil))
	var qrUnk dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recUnk.Body.Bytes(), &qrUnk)
	if qrUnk.TotalRecordCount != 0 || len(qrUnk.Items) != 0 {
		t.Fatalf("expected empty result for unknown ParentId, got %+v", qrUnk)
	}

	// 5. Restricted user cannot bypass ACL via ParentId=<libB> or ParentId=<s3ID>
	for _, forbiddenPID := range []string{libB.ID, s3ID} {
		req := httptest.NewRequest(http.MethodGet, "/Shows/NextUp?UserId="+restrictedUser.ID+"&ParentId="+forbiddenPID, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: restrictedUser}))
		recForb := httptest.NewRecorder()
		mux.ServeHTTP(recForb, req)
		var qrForb dto.QueryResult[dto.BaseItemDto]
		_ = json.Unmarshal(recForb.Body.Bytes(), &qrForb)
		if qrForb.TotalRecordCount != 0 || len(qrForb.Items) != 0 {
			t.Fatalf("restricted user should see 0 items for forbidden ParentId=%s, got %+v", forbiddenPID, qrForb)
		}
	}
}
