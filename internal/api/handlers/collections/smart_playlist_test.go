package collections

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSmartPlaylists_CRUD_Validation_AndCap(t *testing.T) {
	_, mux, _, _, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "alice", "alice123", false)
	_, _ = authSvc.CreateUser(ctx, "bob", "bob12345", false)
	aliceTok, _ := authSvc.AuthenticateByName(ctx, "alice", "alice123", "", auth.ClientInfo{DeviceID: "d1"})
	bobTok, _ := authSvc.AuthenticateByName(ctx, "bob", "bob12345", "", auth.ClientInfo{DeviceID: "d2"})

	// Unauthenticated -> 401
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/smart-playlists", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", rec.Code)
	}

	// Empty list initially
	listRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodGet, "/api/smart-playlists", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET smart-playlists: %d %s", listRec.Code, listRec.Body.String())
	}
	var listRes dto.QueryResult[SmartPlaylist]
	_ = json.Unmarshal(listRec.Body.Bytes(), &listRes)
	if listRes.TotalRecordCount != 0 || len(listRes.Items) != 0 {
		t.Fatalf("expected empty list, got %+v", listRes)
	}

	// Validation errors
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "   ",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty name, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Bad Years",
		"Rule": SmartPlaylistRule{YearFrom: 2025, YearTo: 2020},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for YearFrom > YearTo, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Bad SortBy",
		"Rule": SmartPlaylistRule{SortBy: "InvalidField"},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid SortBy, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Bad SortOrder",
		"Rule": SmartPlaylistRule{SortOrder: "Sideways"},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid SortOrder, got %d", rec.Code)
	}

	// Create smart playlist (check defaults & clamping)
	createRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Top Unplayed Sci-Fi",
		"Rule": SmartPlaylistRule{
			MediaTypes:   []string{"Video", "Video", " "},
			Genres:       []string{"Sci-Fi"},
			MinRating:    12.5, // clamps to 10
			UnplayedOnly: true,
			Limit:        999, // clamps to 500
		},
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("POST create smart playlist: %d %s", createRec.Code, createRec.Body.String())
	}
	var created SmartPlaylist
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	if created.ID == "" || created.Name != "Top Unplayed Sci-Fi" {
		t.Fatalf("unexpected created smart playlist: %+v", created)
	}
	if created.Rule.Limit != 500 || created.Rule.MinRating != 10 || created.Rule.SortBy != "DateCreated" || created.Rule.SortOrder != "Descending" {
		t.Fatalf("unexpected normalized rule: %+v", created.Rule)
	}
	if len(created.Rule.MediaTypes) != 1 || created.Rule.MediaTypes[0] != "Video" {
		t.Fatalf("expected deduplicated MediaTypes, got %+v", created.Rule.MediaTypes)
	}

	// Update by ID
	updRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Id":   created.ID,
		"Name": "Updated Sci-Fi",
		"Rule": SmartPlaylistRule{
			Genres:    []string{"Sci-Fi"},
			SortBy:    "CommunityRating",
			SortOrder: "Ascending",
			Limit:     0, // defaults to 50
		},
	})
	if updRec.Code != http.StatusOK {
		t.Fatalf("POST update smart playlist: %d %s", updRec.Code, updRec.Body.String())
	}
	var updated SmartPlaylist
	_ = json.Unmarshal(updRec.Body.Bytes(), &updated)
	if updated.ID != created.ID || updated.Name != "Updated Sci-Fi" || updated.Rule.Limit != 50 || updated.Rule.SortBy != "CommunityRating" || updated.Rule.SortOrder != "Ascending" {
		t.Fatalf("unexpected updated smart playlist: %+v", updated)
	}

	// Isolation: Bob does not see Alice's smart playlists and cannot access Alice's UserId
	bobList := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodGet, "/api/smart-playlists", nil)
	var bobRes dto.QueryResult[SmartPlaylist]
	_ = json.Unmarshal(bobList.Body.Bytes(), &bobRes)
	if bobRes.TotalRecordCount != 0 {
		t.Fatalf("expected Bob to see 0 smart playlists, got %d", bobRes.TotalRecordCount)
	}
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodGet, "/api/smart-playlists?UserId="+created.UserID, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob querying Alice's smart playlists, got %d", rec.Code)
	}

	// Delete unknown -> 404
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodDelete, "/api/smart-playlists/nonexistent", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting nonexistent smart playlist, got %d", rec.Code)
	}

	// Delete existing -> 204
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodDelete, "/api/smart-playlists/"+created.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting smart playlist, got %d", rec.Code)
	}

	// Items on deleted -> 404
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodGet, "/api/smart-playlists/"+created.ID+"/items", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 fetching items for deleted smart playlist, got %d", rec.Code)
	}
}

func TestSmartPlaylists_RuleEvaluation_RBAC_AndParentalPolicy(t *testing.T) {
	h, mux, store, repo, userRepo, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	kid, _ := authSvc.CreateUser(ctx, "kid", "kid12345", false)

	// Create two libraries: familyLib (allowed for kid) and adultLib (not allowed for kid)
	familyLib, err := repo.CreateLibrary(ctx, "Family", "movies", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	adultLib, err := repo.CreateLibrary(ctx, "Adult", "movies", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	photoLib, err := repo.CreateLibrary(ctx, "Photos", "photos", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Configure kid policy: only familyLib + photoLib, max parental rating PG (5), block tag "horror"
	maxPR := 5
	kid.Policy.EnableAllFolders = false
	kid.Policy.EnabledFolders = []string{familyLib.ID, photoLib.ID}
	kid.Policy.MaxParentalRating = &maxPR
	kid.Policy.BlockedTags = []string{"horror"}
	if err := userRepo.UpdateUserPolicy(ctx, kid.ID, kid.Policy); err != nil {
		t.Fatal(err)
	}

	adminTok, _ := authSvc.AuthenticateByName(ctx, "admin", "admin123", "", auth.ClientInfo{DeviceID: "d1"})
	kidTok, _ := authSvc.AuthenticateByName(ctx, "kid", "kid12345", "", auth.ClientInfo{DeviceID: "d2"})

	now := time.Now().Unix()
	oldDate := now - 40*86400
	y2023, y2015, y2024 := 2023, 2015, 2024
	r85, r60, r92 := 8.5, 6.0, 9.2

	movieGood := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: familyLib.ID, ParentID: familyLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Alpha Adventure", SortName: "alpha adventure",
		ProductionYear: &y2023, CommunityRating: &r85, OfficialRating: "PG",
		Path: "/secret/family/alpha.mkv", DateCreated: now,
	}
	movieOld := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: familyLib.ID, ParentID: familyLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Classic Drama", SortName: "classic drama",
		ProductionYear: &y2015, CommunityRating: &r60, OfficialRating: "G",
		Path: "/secret/family/classic.mkv", DateCreated: oldDate,
	}
	movieBlockedRating := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: familyLib.ID, ParentID: familyLib.ID,
		Type: "Movie", MediaType: "Video", Name: "R Rated Film", SortName: "r rated film",
		ProductionYear: &y2024, CommunityRating: &r92, OfficialRating: "R",
		Path: "/secret/family/rfilm.mkv", DateCreated: now,
	}
	movieBlockedTag := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: familyLib.ID, ParentID: familyLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Spooky PG", SortName: "spooky pg",
		ProductionYear: &y2023, CommunityRating: &r85, OfficialRating: "PG",
		Path: "/secret/family/spooky.mkv", DateCreated: now,
	}
	movieOtherLib := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: adultLib.ID, ParentID: adultLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Other Lib Movie", SortName: "other lib movie",
		ProductionYear: &y2023, CommunityRating: &r92, OfficialRating: "G",
		Path: "/secret/adult/other.mkv", DateCreated: now,
	}
	photoItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: photoLib.ID, ParentID: photoLib.ID,
		Type: "Photo", MediaType: "Photo", Name: "Beach Sunset", SortName: "beach sunset",
		ProductionYear: &y2024, Path: "/secret/photos/beach.jpg", DateCreated: now,
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{
				"exif_orientation": "6",
				"exif_lat":         "37.774900",
				"exif_lon":         "-122.419400",
			},
		},
	}

	for _, it := range []*sqlite.ItemRecord{movieGood, movieOld, movieBlockedRating, movieBlockedTag, movieOtherLib, photoItem} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	// Set old date_created explicitly in SQLite since UpsertItem may default date_created
	_, _ = store.Writer.ExecContext(ctx, `UPDATE items SET date_created = ? WHERE id = ?`, oldDate, movieOld.ID)

	_ = repo.ReplaceItemTaxonomies(ctx, movieGood.ID, "genre", []string{"Adventure"})
	_ = repo.ReplaceItemTaxonomies(ctx, movieBlockedRating.ID, "genre", []string{"Adventure"})
	_ = repo.ReplaceItemTaxonomies(ctx, movieBlockedTag.ID, "genre", []string{"Adventure"})
	_ = repo.ReplaceItemTaxonomies(ctx, movieBlockedTag.ID, "tag", []string{"horror"})
	_ = repo.ReplaceItemTaxonomies(ctx, movieOtherLib.ID, "genre", []string{"Adventure"})

	// Mark movieGood as favorite for kid, movieOld as played for kid
	_, _ = repo.MarkFavorite(ctx, kid.ID, movieGood.ID)
	_, _ = repo.MarkPlayed(ctx, kid.ID, movieOld.ID)

	// 1. Kid creates smart playlist matching Adventure + MinRating 7.5 + YearFrom 2020 + AddedWithinDays 7 + UnplayedOnly + FavoritesOnly
	createRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Kid Favorites",
		"Rule": SmartPlaylistRule{
			MediaTypes:      []string{"Movie"},
			Genres:          []string{"Adventure"},
			MinRating:       7.5,
			YearFrom:        2020,
			YearTo:          2025,
			UnplayedOnly:    true,
			FavoritesOnly:   true,
			AddedWithinDays: 7,
			SortBy:          "CommunityRating",
			SortOrder:       "Descending",
			Limit:           20,
		},
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("create kid smart playlist: %d %s", createRec.Code, createRec.Body.String())
	}
	var kidPL SmartPlaylist
	_ = json.Unmarshal(createRec.Body.Bytes(), &kidPL)

	itemsRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodGet, "/api/smart-playlists/"+kidPL.ID+"/items", nil)
	if itemsRec.Code != http.StatusOK {
		t.Fatalf("GET kid smart playlist items: %d %s", itemsRec.Code, itemsRec.Body.String())
	}
	var itemsRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(itemsRec.Body.Bytes(), &itemsRes)
	if itemsRes.TotalRecordCount != 1 || len(itemsRes.Items) != 1 || itemsRes.Items[0].Id != movieGood.ID {
		t.Fatalf("expected only movieGood for kid, got total=%d items=%+v", itemsRes.TotalRecordCount, itemsRes.Items)
	}
	// Non-admin must NOT see filesystem Path
	if itemsRes.Items[0].Path != "" {
		t.Errorf("expected non-admin Path sanitized, got %q", itemsRes.Items[0].Path)
	}

	// 2. Kid creates smart playlist for Photos + Movie (mixed MediaTypes) -> hydrates EXIF on Photo and blocks adult/R/horror
	photoPLRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Mixed Photos & Videos",
		"Rule": SmartPlaylistRule{
			MediaTypes: []string{"Photo", "Video"},
			SortBy:     "SortName",
			SortOrder:  "Ascending",
			Limit:      50,
		},
	})
	var photoPL SmartPlaylist
	_ = json.Unmarshal(photoPLRec.Body.Bytes(), &photoPL)

	mixedRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodGet, "/api/smart-playlists/"+photoPL.ID+"/items", nil)
	if mixedRec.Code != http.StatusOK {
		t.Fatalf("GET mixed smart playlist items: %d %s", mixedRec.Code, mixedRec.Body.String())
	}
	var mixedRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(mixedRec.Body.Bytes(), &mixedRes)
	foundPhoto := false
	for _, it := range mixedRes.Items {
		if it.Id == movieBlockedRating.ID || it.Id == movieBlockedTag.ID || it.Id == movieOtherLib.ID {
			t.Errorf("kid smart playlist leaked restricted item %s (%s)", it.Id, it.Name)
		}
		if it.Id == photoItem.ID {
			foundPhoto = true
			if it.Orientation != 6 || it.Latitude == nil || it.Longitude == nil {
				t.Errorf("expected photo EXIF hydrated in smart playlist, got orient=%d lat=%v lon=%v", it.Orientation, it.Latitude, it.Longitude)
			}
		}
	}
	if !foundPhoto {
		t.Fatal("expected photoItem in mixed smart playlist")
	}

	// 3. Admin creates Random smart playlist -> sees items across all libraries including adultLib
	adminPLRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Admin Random",
		"Rule": SmartPlaylistRule{
			SortBy: "Random",
			Limit:  10,
		},
	})
	var adminPL SmartPlaylist
	_ = json.Unmarshal(adminPLRec.Body.Bytes(), &adminPL)
	adminItemsRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodGet, "/api/smart-playlists/"+adminPL.ID+"/items", nil)
	if adminItemsRec.Code != http.StatusOK {
		t.Fatalf("GET admin smart playlist items: %d %s", adminItemsRec.Code, adminItemsRec.Body.String())
	}
	var adminRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(adminItemsRec.Body.Bytes(), &adminRes)
	if adminRes.TotalRecordCount < 6 {
		t.Fatalf("expected admin to see all 6 items, got %d", adminRes.TotalRecordCount)
	}

	// 4. Test 200 per-user cap enforcement
	fullList := make([]SmartPlaylist, maxSmartPlaylistsPerUser)
	for i := range fullList {
		fullList[i] = SmartPlaylist{ID: guid.New(), Name: "SP", UserID: kid.ID}
	}
	if err := h.saveSmartPlaylists(ctx, kid.ID, fullList); err != nil {
		t.Fatal(err)
	}
	capRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Over Cap",
	})
	if capRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when exceeding 200 smart playlists cap, got %d", capRec.Code)
	}
}

func TestSmartPlaylists_EdgeCasesAndStoreErrors(t *testing.T) {
	h, mux, store, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	u, _ := authSvc.CreateUser(ctx, "carol", "carol123", true)
	tok, _ := authSvc.AuthenticateByName(ctx, "carol", "carol123", "", auth.ClientInfo{DeviceID: "d1"})

	lib, _ := repo.CreateLibrary(ctx, "Lib", "movies", []string{t.TempDir()})
	y2022 := 2022
	m1 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Movie One", SortName: "movie one",
		ProductionYear: &y2022,
	}
	ep1 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep One", SortName: "ep one",
		ProductionYear: &y2022,
	}
	_ = repo.UpsertItem(ctx, m1)
	_ = repo.UpsertItem(ctx, ep1)

	// Mixed MediaTypes ("Video" + "Movie") triggers postFilterMedia and itemMatchesMediaTypes
	cRec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Mixed Rule",
		"Rule": SmartPlaylistRule{
			MediaTypes:      []string{"Video", "Movie"},
			MinRating:       -2,
			YearFrom:        -5,
			YearTo:          -1,
			AddedWithinDays: -3,
			SortBy:          "PremiereDate",
			SortOrder:       "asc",
			Limit:           10,
		},
	})
	if cRec.Code != http.StatusOK {
		t.Fatalf("create mixed rule: %d %s", cRec.Code, cRec.Body.String())
	}
	var pl SmartPlaylist
	_ = json.Unmarshal(cRec.Body.Bytes(), &pl)

	// Evaluate with StartIndex beyond total
	iRec := doAuthJSON(t, mux, tok.AccessToken, http.MethodGet, "/api/smart-playlists/"+pl.ID+"/items?StartIndex=100&Limit=5", nil)
	if iRec.Code != http.StatusOK {
		t.Fatalf("GET items StartIndex=100: %d", iRec.Code)
	}
	var res dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(iRec.Body.Bytes(), &res)
	if len(res.Items) != 0 || res.TotalRecordCount != 2 {
		t.Fatalf("expected 0 page items with total=2, got len=%d total=%d", len(res.Items), res.TotalRecordCount)
	}

	// Direct itemMatchesMediaTypes empty & non-match checks
	if !itemMatchesMediaTypes(dto.BaseItemDto{Type: "Movie"}, nil) {
		t.Error("empty vals should match")
	}
	if itemMatchesMediaTypes(dto.BaseItemDto{Type: "Photo", MediaType: "Photo"}, []string{"Movie"}) {
		t.Error("Photo should not match Movie")
	}

	// Corrupt JSON in server_config falls back to empty slice
	_, _ = store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`,
		smartPlaylistsConfigKey(u.ID), "{not-valid-json", time.Now().Unix(),
	)
	if list, err := h.loadSmartPlaylists(ctx, u.ID); err != nil || len(list) != 0 {
		t.Fatalf("expected empty list on corrupt json, got %v err=%v", list, err)
	}

	// Invalid JSON body on POST -> 400
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nil/empty JSON body, got %d", rec.Code)
	}

	// Unconfigured store -> 500 on GET/POST/DELETE/items via HTTP
	hNoStore := New(repo, nil)
	noStoreMux := http.NewServeMux()
	hNoStore.RegisterRoutes(noStoreMux, AuthFuncs{
		UserIDFromCtx: func(context.Context) string { return u.ID },
	})
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodGet, "/api/smart-playlists", nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on GET smart-playlists with nil store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodPost, "/api/smart-playlists", map[string]any{"Name": "X"}); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on POST smart-playlists with nil store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodDelete, "/api/smart-playlists/abc", nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on DELETE smart-playlists with nil store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodGet, "/api/smart-playlists/abc/items", nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on GET smart-playlists items with nil store, got %d", rec.Code)
	}
	if err := hNoStore.saveSmartPlaylists(ctx, u.ID, nil); err == nil {
		t.Error("expected error when store is nil")
	}

	// Unauthenticated POST/DELETE/items -> 401
	if rec := doAuthJSON(t, mux, "", http.MethodPost, "/api/smart-playlists", map[string]any{"Name": "X"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 unauth POST, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodDelete, "/api/smart-playlists/abc", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 unauth DELETE, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/smart-playlists/abc/items", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 unauth GET items, got %d", rec.Code)
	}

	// hydratePhotoEXIF fallback to repo when ProviderIds absent on DTO
	photoRec := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "EXIF Fallback",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"exif_orientation": "8"}},
	}
	_ = repo.UpsertItem(ctx, photoRec)
	dtoPhoto := dto.BaseItemDto{Id: photoRec.ID, Type: "Photo"}
	h.hydratePhotoEXIF(ctx, &dtoPhoto)
	if dtoPhoto.Orientation != 8 {
		t.Errorf("expected Orientation=8 via repo fallback, got %d", dtoPhoto.Orientation)
	}
}

func TestSmartPlaylists_PaginationAndStorageBounds(t *testing.T) {
	_, mux, _, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "pager", "pager123", true)
	tok, _ := authSvc.AuthenticateByName(ctx, "pager", "pager123", "", auth.ClientInfo{DeviceID: "d1"})

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		m := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
			Type: "Movie", MediaType: "Video",
			Name:     fmt.Sprintf("Movie %02d", i),
			SortName: fmt.Sprintf("movie %02d", i),
		}
		if err := repo.UpsertItem(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Pagination clamping when !needsPostFilter (rule.Limit = 3, 5 items exist in DB)
	cRec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Top 3 Movies",
		"Rule": SmartPlaylistRule{
			MediaTypes: []string{"Movie"},
			SortBy:     "SortName",
			SortOrder:  "Ascending",
			Limit:      3,
		},
	})
	if cRec.Code != http.StatusOK {
		t.Fatalf("create smart playlist: %d %s", cRec.Code, cRec.Body.String())
	}
	var pl SmartPlaylist
	_ = json.Unmarshal(cRec.Body.Bytes(), &pl)

	// StartIndex=0, Limit=2 -> 2 items, TotalRecordCount=3
	p1 := doAuthJSON(t, mux, tok.AccessToken, http.MethodGet, "/api/smart-playlists/"+pl.ID+"/items?StartIndex=0&Limit=2", nil)
	var r1 dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(p1.Body.Bytes(), &r1)
	if len(r1.Items) != 2 || r1.TotalRecordCount != 3 {
		t.Fatalf("page 1: expected 2 items and total=3, got len=%d total=%d", len(r1.Items), r1.TotalRecordCount)
	}

	// StartIndex=2, Limit=5 -> clamped to rule.Limit-startIndex = 1 item, TotalRecordCount=3
	p2 := doAuthJSON(t, mux, tok.AccessToken, http.MethodGet, "/api/smart-playlists/"+pl.ID+"/items?StartIndex=2&Limit=5", nil)
	var r2 dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(p2.Body.Bytes(), &r2)
	if len(r2.Items) != 1 || r2.TotalRecordCount != 3 {
		t.Fatalf("page 2: expected 1 item (clamped to rule.Limit-startIndex) and total=3, got len=%d total=%d", len(r2.Items), r2.TotalRecordCount)
	}

	// StartIndex=3 (== rule.Limit) -> empty Items, TotalRecordCount=3
	p3 := doAuthJSON(t, mux, tok.AccessToken, http.MethodGet, "/api/smart-playlists/"+pl.ID+"/items?StartIndex=3&Limit=5", nil)
	var r3 dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(p3.Body.Bytes(), &r3)
	if len(r3.Items) != 0 || r3.TotalRecordCount != 3 {
		t.Fatalf("page 3: expected 0 items and total=3, got len=%d total=%d", len(r3.Items), r3.TotalRecordCount)
	}

	// 2. Storage bounds: Name > 200 runes -> 400; exactly 200 runes -> 200
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": strings.Repeat("a", maxSmartPlaylistNameRunes+1),
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for Name > %d runes, got %d", maxSmartPlaylistNameRunes, rec.Code)
	}
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": strings.Repeat("a", maxSmartPlaylistNameRunes),
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for Name == %d runes, got %d", maxSmartPlaylistNameRunes, rec.Code)
	}

	// MediaTypes > 50 items -> 400
	tooManyTypes := make([]string, maxSmartPlaylistListItems+1)
	for i := range tooManyTypes {
		tooManyTypes[i] = fmt.Sprintf("Type%d", i)
	}
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Too Many Types",
		"Rule": SmartPlaylistRule{MediaTypes: tooManyTypes},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for > %d MediaTypes, got %d", maxSmartPlaylistListItems, rec.Code)
	}

	// Genres > 50 items -> 400
	tooManyGenres := make([]string, maxSmartPlaylistListItems+1)
	for i := range tooManyGenres {
		tooManyGenres[i] = fmt.Sprintf("Genre%d", i)
	}
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Too Many Genres",
		"Rule": SmartPlaylistRule{Genres: tooManyGenres},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for > %d Genres, got %d", maxSmartPlaylistListItems, rec.Code)
	}

	// MediaTypes or Genres entry > 100 chars -> 400
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Long MediaType",
		"Rule": SmartPlaylistRule{MediaTypes: []string{strings.Repeat("x", maxSmartPlaylistListItemRunes+1)}},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for MediaTypes entry > %d chars, got %d", maxSmartPlaylistListItemRunes, rec.Code)
	}
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name": "Long Genre",
		"Rule": SmartPlaylistRule{Genres: []string{strings.Repeat("g", maxSmartPlaylistListItemRunes+1)}},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for Genres entry > %d chars, got %d", maxSmartPlaylistListItemRunes, rec.Code)
	}

	// Body > 32 KiB -> 400
	oversizedBody := `{"Name":"Big","Rule":{"SortBy":"DateCreated"},"Extra":"` + strings.Repeat("z", maxSmartPlaylistBodyBytes+128) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/smart-playlists", strings.NewReader(oversizedBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", tok.AccessToken)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for JSON body > 32 KiB, got %d", rec.Code)
	}

	// Description: > 500 runes -> 400; exactly 500 runes (with surrounding spaces trimmed) -> 200 and persisted across list/update.
	if rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name":        "Long Desc",
		"Description": strings.Repeat("好", maxSmartPlaylistDescriptionRunes+1),
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for Description > %d runes, got %d", maxSmartPlaylistDescriptionRunes, rec.Code)
	}
	exactDesc := strings.Repeat("好", maxSmartPlaylistDescriptionRunes)
	recCreate := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Name":        "Described List",
		"Description": "  " + exactDesc + "  ",
	})
	if recCreate.Code != http.StatusOK {
		t.Fatalf("expected 200 for Description == %d runes, got %d: %s", maxSmartPlaylistDescriptionRunes, recCreate.Code, recCreate.Body.String())
	}
	var described SmartPlaylist
	if err := json.Unmarshal(recCreate.Body.Bytes(), &described); err != nil {
		t.Fatalf("decode described playlist: %v", err)
	}
	if described.Description != exactDesc {
		t.Fatalf("expected trimmed 500-rune Description persisted, got len=%d", len([]rune(described.Description)))
	}
	// Update description
	recUpd := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
		"Id":          described.ID,
		"Name":        "Described List",
		"Description": "  Updated note  ",
	})
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 updating Description, got %d", recUpd.Code)
	}
	recList := doAuthJSON(t, mux, tok.AccessToken, http.MethodGet, "/api/smart-playlists", nil)
	var listAfter dto.QueryResult[SmartPlaylist]
	_ = json.Unmarshal(recList.Body.Bytes(), &listAfter)
	foundDesc := ""
	for _, it := range listAfter.Items {
		if it.ID == described.ID {
			foundDesc = it.Description
		}
	}
	if foundDesc != "Updated note" {
		t.Fatalf("expected persisted updated Description %q, got %q", "Updated note", foundDesc)
	}
}

