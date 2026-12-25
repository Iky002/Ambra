package collections

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSmartPlaylistFolderTypedMedia(t *testing.T) {
	_, mux, _, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, err := authSvc.CreateUser(ctx, "admin_sp", "admin123", true)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authSvc.AuthenticateByName(ctx, "admin_sp", "admin123", "", auth.ClientInfo{DeviceID: "d-sp"})
	if err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "Mixed", "mixed", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	movie := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", IsFolder: false, Name: "Inception", SortName: "inception"}
	series := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", MediaType: "Video", IsFolder: true, Name: "Severance", SortName: "severance"}
	season := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Season", IsFolder: true, Name: "Season 1", SortName: "season 1"}
	artist := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "MusicArtist", IsFolder: true, Name: "Daft Punk", SortName: "daft punk"}
	album := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: artist.ID, Type: "MusicAlbum", IsFolder: true, Name: "Discovery", SortName: "discovery"}
	for _, it := range []*sqlite.ItemRecord{movie, series, season, artist, album} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.Name, err)
		}
	}

	checkRule := func(name string, mediaTypes []string, wantIDs map[string]bool) {
		t.Helper()
		rec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/smart-playlists", map[string]any{
			"Name": name,
			"Rule": SmartPlaylistRule{
				MediaTypes: mediaTypes,
				Limit:      50,
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("create smart playlist %s: status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var pl SmartPlaylist
		if err := json.Unmarshal(rec.Body.Bytes(), &pl); err != nil {
			t.Fatalf("decode playlist: %v", err)
		}
		if pl.ItemCount != len(wantIDs) {
			t.Fatalf("%s: expected ItemCount=%d, got %d", name, len(wantIDs), pl.ItemCount)
		}

		itemsRec := doAuthJSON(t, mux, tok.AccessToken, http.MethodGet, "/api/smart-playlists/"+pl.ID+"/items", nil)
		if itemsRec.Code != http.StatusOK {
			t.Fatalf("%s items: status=%d body=%s", name, itemsRec.Code, itemsRec.Body.String())
		}
		var qr dto.QueryResult[dto.BaseItemDto]
		if err := json.Unmarshal(itemsRec.Body.Bytes(), &qr); err != nil {
			t.Fatalf("decode items: %v", err)
		}
		if qr.TotalRecordCount != len(wantIDs) || len(qr.Items) != len(wantIDs) {
			t.Fatalf("%s: expected %d items, got total=%d len=%d items=%+v", name, len(wantIDs), qr.TotalRecordCount, len(qr.Items), qr.Items)
		}
		for _, it := range qr.Items {
			if !wantIDs[it.Id] {
				t.Fatalf("%s: unexpected item %s (%s)", name, it.Name, it.Type)
			}
		}
	}

	checkRule("All Leaf Default", nil, map[string]bool{movie.ID: true})
	checkRule("Series Only", []string{"Series"}, map[string]bool{series.ID: true})
	checkRule("Season Only", []string{"Season"}, map[string]bool{season.ID: true})
	checkRule("Album & Artist", []string{"MusicAlbum", "MusicArtist"}, map[string]bool{album.ID: true, artist.ID: true})
	checkRule("Movies + Series", []string{"Movie", "Series"}, map[string]bool{movie.ID: true, series.ID: true})
}

func TestPublicPhotoShareServesCustomMetadataPrimaryImageAndFallbacks(t *testing.T) {
	h, mux, _, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, err := authSvc.CreateUser(ctx, "admin_ps", "admin123", true)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authSvc.AuthenticateByName(ctx, "admin_ps", "admin123", "", auth.ClientInfo{DeviceID: "d-ps"})
	if err != nil {
		t.Fatal(err)
	}

	photoDir := t.TempDir()
	origBytes := makeSharedTestJPEG(t, 4, 4)
	customBytes := makeSharedTestJPEG(t, 8, 8)
	origPath := filepath.Join(photoDir, "orig.jpg")
	if err := os.WriteFile(origPath, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "Photos", "photos", []string{photoDir})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Photo with custom Primary image stored under DataDir/metadata/images/<id>/.
	photoCustom := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "CustomPrimary", Path: origPath,
	}
	if err := repo.UpsertItem(ctx, photoCustom); err != nil {
		t.Fatal(err)
	}
	customDir := filepath.Join(h.cfg.Snapshot().DataDir, "metadata", "images", photoCustom.ID)
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customPath := filepath.Join(customDir, "primary_0.jpg")
	if err := os.WriteFile(customPath, customBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertImage(ctx, &sqlite.ImageRecord{
		ItemID: photoCustom.ID, ImageType: "Primary", ImageIndex: 0, Path: customPath, Tag: "customtag",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Photo whose custom Primary image points outside allowed roots -> safely falls back to rec.Path inside lib.Paths.
	outsideFile := filepath.Join(t.TempDir(), "outside.jpg")
	if err := os.WriteFile(outsideFile, customBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	photoFallback := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "FallbackPrimary", Path: origPath,
	}
	if err := repo.UpsertItem(ctx, photoFallback); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertImage(ctx, &sqlite.ImageRecord{
		ItemID: photoFallback.ID, ImageType: "Primary", ImageIndex: 0, Path: outsideFile, Tag: "outtag",
	}); err != nil {
		t.Fatal(err)
	}

	shRec := doAuthJSON(t, mux, tok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"Name":    "Custom Images",
		"ItemIds": []string{photoCustom.ID, photoFallback.ID},
	})
	if shRec.Code != http.StatusOK {
		t.Fatalf("create share status=%d body=%s", shRec.Code, shRec.Body.String())
	}
	var sh PhotoShareView
	_ = json.Unmarshal(shRec.Body.Bytes(), &sh)

	// Custom Primary image under DataDir/metadata/images/<id> returns 200 with customBytes.
	imgRec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+sh.Token+"/image/"+photoCustom.ID, nil)
	if imgRec.Code != http.StatusOK || !bytes.Equal(imgRec.Body.Bytes(), customBytes) {
		t.Fatalf("expected 200 serving custom Primary image, got status=%d len=%d", imgRec.Code, imgRec.Body.Len())
	}

	// Out-of-root Primary image safely falls back to original photo file in lib.Paths.
	fbRec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+sh.Token+"/image/"+photoFallback.ID, nil)
	if fbRec.Code != http.StatusOK || !bytes.Equal(fbRec.Body.Bytes(), origBytes) {
		t.Fatalf("expected 200 falling back to rec.Path, got status=%d len=%d", fbRec.Code, fbRec.Body.Len())
	}
}

func TestWatchlistBatchFetchPreservesOrderPaginationAndPolicy(t *testing.T) {
	h, mux, _, repo, userRepo, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	user, err := authSvc.CreateUser(ctx, "wl_user", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := authSvc.AuthenticateByName(ctx, "wl_user", "pass1234", "", auth.ClientInfo{DeviceID: "d-wl"})
	if err != nil {
		t.Fatal(err)
	}

	allowedLib, err := repo.CreateLibrary(ctx, "Allowed", "movies", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	blockedLib, err := repo.CreateLibrary(ctx, "Restricted", "movies", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	maxPG := 5
	user.Policy.EnableAllFolders = false
	user.Policy.EnabledFolders = []string{allowedLib.ID}
	user.Policy.MaxParentalRating = &maxPG
	if err := userRepo.UpdateUserPolicy(ctx, user.ID, user.Policy); err != nil {
		t.Fatal(err)
	}

	// Seed 5 accessible movies + 1 restricted-library movie + 1 R-rated movie in allowed library.
	orderedIDs := make([]string, 0, 8)
	var accessibleIDs []string
	for i := 0; i < 5; i++ {
		m := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: allowedLib.ID, ParentID: allowedLib.ID,
			Type: "Movie", MediaType: "Video", Name: fmt.Sprintf("Movie %d", i),
			SortName: fmt.Sprintf("movie %d", i), OfficialRating: "G", Path: fmt.Sprintf("/secret/m%d.mkv", i),
		}
		if err := repo.UpsertItem(ctx, m); err != nil {
			t.Fatal(err)
		}
		orderedIDs = append(orderedIDs, m.ID)
		accessibleIDs = append(accessibleIDs, m.ID)
	}
	blockedLibMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: blockedLib.ID, ParentID: blockedLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Secret Library Movie", OfficialRating: "G",
	}
	rRatedMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: allowedLib.ID, ParentID: allowedLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Adult Movie", OfficialRating: "R",
	}
	for _, m := range []*sqlite.ItemRecord{blockedLibMovie, rRatedMovie} {
		if err := repo.UpsertItem(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// Interleave inaccessible + deleted IDs in persisted watchlist order.
	persisted := []string{
		orderedIDs[4],
		blockedLibMovie.ID,
		orderedIDs[1],
		guid.New(), // deleted item
		rRatedMovie.ID,
		orderedIDs[3],
		orderedIDs[0],
		orderedIDs[2],
	}
	if err := h.saveWatchlistIDs(ctx, user.ID, persisted); err != nil {
		t.Fatal(err)
	}

	// Page 1: StartIndex=1, Limit=2 -> should return [orderedIDs[1], orderedIDs[3]] with TotalRecordCount=5.
	req := httptest.NewRequest(http.MethodGet, "/api/watchlist?StartIndex=1&Limit=2", nil)
	req.Header.Set("X-Emby-Token", tok.AccessToken)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/watchlist status=%d body=%s", rec.Code, rec.Body.String())
	}
	var qr dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rec.Body.Bytes(), &qr); err != nil {
		t.Fatal(err)
	}
	if qr.TotalRecordCount != len(accessibleIDs) || len(qr.Items) != 2 {
		t.Fatalf("expected total=5 len=2, got total=%d len=%d", qr.TotalRecordCount, len(qr.Items))
	}
	if qr.Items[0].Id != orderedIDs[1] || qr.Items[1].Id != orderedIDs[3] {
		t.Fatalf("watchlist order not preserved: got [%s, %s] want [%s, %s]", qr.Items[0].Id, qr.Items[1].Id, orderedIDs[1], orderedIDs[3])
	}
	if qr.Items[0].Path != "" {
		t.Fatalf("expected non-admin item path sanitized, got %q", qr.Items[0].Path)
	}

	// Verify smartPlaylistRequiresLeafOnly helper for leaf vs folder lists.
	if !smartPlaylistRequiresLeafOnly([]string{"Movie", "Episode", "Audio"}) {
		t.Fatal("expected leaf-only MediaTypes to return true")
	}

	// Empty watchlist returns empty 200 without querying items.
	if err := h.saveWatchlistIDs(ctx, user.ID, []string{}); err != nil {
		t.Fatal(err)
	}
	emptyReq := httptest.NewRequest(http.MethodGet, "/api/watchlist", nil)
	emptyReq.Header.Set("X-Emby-Token", tok.AccessToken)
	emptyRec := httptest.NewRecorder()
	mux.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("GET empty /api/watchlist status=%d", emptyRec.Code)
	}

	// QueryItems error returns 500 when items table is missing.
	if err := h.saveWatchlistIDs(ctx, user.ID, []string{orderedIDs[0]}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Writer.ExecContext(ctx, `DROP TABLE items`); err != nil {
		t.Fatal(err)
	}
	errReq := httptest.NewRequest(http.MethodGet, "/api/watchlist", nil)
	errReq.Header.Set("X-Emby-Token", tok.AccessToken)
	errRec := httptest.NewRecorder()
	mux.ServeHTTP(errRec, errReq)
	if errRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when watchlist QueryItems fails, got %d", errRec.Code)
	}
}
