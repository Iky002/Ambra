package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/pkg/guid"
)

func TestListLibraryItemPathsAndFindItemsInDirectory_AllLeafTypes(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := Open(filepath.Join(tmpDir, "leaf_paths.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := NewLibraryRepo(st)
	rootDir := filepath.Join(tmpDir, "media")
	lib, err := repo.CreateLibrary(ctx, "Mixed", "mixed", []string{rootDir})
	if err != nil {
		t.Fatalf("create library: %v", err)
	}

	leafTypes := []struct {
		typ  string
		file string
	}{
		{"Movie", filepath.Join(rootDir, "dir", "film.mkv")},
		{"Episode", filepath.Join(rootDir, "dir", "ep01.mkv")},
		{"Audio", filepath.Join(rootDir, "dir", "track.flac")},
		{"Video", filepath.Join(rootDir, "dir", "homevid.mp4")},
		{"MusicVideo", filepath.Join(rootDir, "dir", "concert.mkv")},
		{"Photo", filepath.Join(rootDir, "dir", "img01.jpg")},
		{"Book", filepath.Join(rootDir, "dir", "novel.epub")},
		{"AudioBook", filepath.Join(rootDir, "dir", "chapter1.m4b")},
	}

	leafIDs := make(map[string]string, len(leafTypes))
	for _, tc := range leafTypes {
		rec := &ItemRecord{
			ID:        guid.New(),
			LibraryID: lib.ID,
			ParentID:  lib.ID,
			Type:      tc.typ,
			Name:      tc.typ + " Item",
			Path:      tc.file,
		}
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatalf("upsert %s: %v", tc.typ, err)
		}
		leafIDs[tc.typ] = rec.ID
	}

	// Non-leaf folder should NOT be returned by ListLibraryItemPaths or FindItemsInDirectory.
	folderRec := &ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Series",
		IsFolder:  true,
		Name:      "Some Show",
		Path:      filepath.Join(rootDir, "dir", "showfolder"),
	}
	if err := repo.UpsertItem(ctx, folderRec); err != nil {
		t.Fatalf("upsert series: %v", err)
	}

	// Nested subdir item and sibling prefix-colliding dir item should NOT be matched by FindItemsInDirectory(dir).
	nestedPhoto := &ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Photo",
		Name:      "Nested Photo",
		Path:      filepath.Join(rootDir, "dir", "sub", "nested.jpg"),
	}
	siblingBook := &ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Book",
		Name:      "Sibling Book",
		Path:      filepath.Join(rootDir, "dir_extra", "sibling.pdf"),
	}
	// Multi-version secondary media source residing in rootDir/dir while primary path is elsewhere.
	multiSourceMovie := &ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		Name:      "Multi Version",
		Path:      filepath.Join(rootDir, "other", "mv_1080p.mkv"),
	}
	for _, rec := range []*ItemRecord{nestedPhoto, siblingBook, multiSourceMovie} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatalf("upsert %s: %v", rec.Name, err)
		}
	}
	secPath := filepath.Join(rootDir, "dir", "mv_4k.mkv")
	if err := repo.UpsertMediaSourceAndStreams(ctx, multiSourceMovie.ID, MediaSourceRecord{
		ID:       guid.New(),
		ItemID:   multiSourceMovie.ID,
		Name:     "4K",
		Path:     secPath,
		Protocol: "File",
	}); err != nil {
		t.Fatalf("upsert secondary media source: %v", err)
	}

	// 1. Verify ListLibraryItemPaths returns ALL 8 leaf types + nested/sibling + secondary media source, excluding Series folder.
	allPaths, err := repo.ListLibraryItemPaths(ctx, lib.ID)
	if err != nil {
		t.Fatalf("ListLibraryItemPaths: %v", err)
	}
	for _, tc := range leafTypes {
		if got := allPaths[tc.file]; got != leafIDs[tc.typ] {
			t.Fatalf("ListLibraryItemPaths missing %s (%s): got %q, want %q", tc.typ, tc.file, got, leafIDs[tc.typ])
		}
	}
	if allPaths[secPath] != multiSourceMovie.ID {
		t.Fatalf("ListLibraryItemPaths missing secondary media source %s", secPath)
	}
	if _, hasFolder := allPaths[folderRec.Path]; hasFolder {
		t.Fatalf("ListLibraryItemPaths must not include Series folder path %s", folderRec.Path)
	}

	// 2. Verify FindItemsInDirectory returns ONLY direct children of rootDir/dir (8 leaf items + multiSourceMovie via secondary source).
	dirItems, err := repo.FindItemsInDirectory(ctx, lib.ID, filepath.Join(rootDir, "dir"))
	if err != nil {
		t.Fatalf("FindItemsInDirectory: %v", err)
	}
	found := make(map[string]bool, len(dirItems))
	for _, rec := range dirItems {
		found[rec.ID] = true
	}
	if len(found) != len(leafTypes)+1 {
		t.Fatalf("expected %d direct items in dir, got %d", len(leafTypes)+1, len(found))
	}
	for _, tc := range leafTypes {
		if !found[leafIDs[tc.typ]] {
			t.Fatalf("FindItemsInDirectory missing %s", tc.typ)
		}
	}
	if !found[multiSourceMovie.ID] {
		t.Fatalf("FindItemsInDirectory missing multi-version item matched by secondary media source path")
	}
	if found[nestedPhoto.ID] || found[siblingBook.ID] || found[folderRec.ID] {
		t.Fatalf("FindItemsInDirectory leaked nested/sibling/folder item: %+v", found)
	}
}

func TestBatchHydrationAndPolicySQLHelpers(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := Open(filepath.Join(tmpDir, "batch_helpers.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)
	libA, err := repo.CreateLibrary(ctx, "LibA", "movies", []string{filepath.Join(tmpDir, "a")})
	if err != nil {
		t.Fatal(err)
	}
	libB, err := repo.CreateLibrary(ctx, "LibB", "movies", []string{filepath.Join(tmpDir, "b")})
	if err != nil {
		t.Fatal(err)
	}

	p1 := &ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID, Type: "Photo", Name: "P1",
		Extra: ItemExtra{ProviderIDs: map[string]string{"exif_orientation": "6", "exif_lat": "37.77", "exif_lon": "-122.42"}},
	}
	p2 := &ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID, Type: "Photo", Name: "P2",
		Extra: ItemExtra{ProviderIDs: map[string]string{"exif_orientation": "3"}},
	}
	if err := repo.UpsertItem(ctx, p1); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertItem(ctx, p2); err != nil {
		t.Fatal(err)
	}

	extras, err := repo.GetItemExtraJSONBatch(ctx, []string{p1.ID, p2.ID, p1.ID, "nonexistent"})
	if err != nil {
		t.Fatalf("GetItemExtraJSONBatch: %v", err)
	}
	if len(extras) != 2 || extras[p1.ID] == "" || extras[p2.ID] == "" {
		t.Fatalf("unexpected GetItemExtraJSONBatch result: %+v", extras)
	}

	plPub := guid.New()
	plPriv := guid.New()
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+plPub, `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+plPriv, `{"IsPublic":false}`); err != nil {
		t.Fatal(err)
	}
	vis, err := repo.GetPlaylistVisibilityBatch(ctx, []string{plPub, plPriv, guid.New()})
	if err != nil {
		t.Fatalf("GetPlaylistVisibilityBatch: %v", err)
	}
	if !vis[plPub] || vis[plPriv] {
		t.Fatalf("unexpected GetPlaylistVisibilityBatch result: %+v", vis)
	}

	// Taxonomy, Person, and Container match policy helpers
	mPG := &ItemRecord{ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID, Type: "Movie", Name: "PG Movie", OfficialRating: "PG"}
	mR := &ItemRecord{ID: guid.New(), LibraryID: libB.ID, ParentID: libB.ID, Type: "Movie", Name: "R Movie", OfficialRating: "R"}
	if err := repo.UpsertItem(ctx, mPG); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertItem(ctx, mR); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, mPG.ID, "genre", []string{"Family"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, mR.ID, "genre", []string{"Horror"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemPeople(ctx, mPG.ID, []PersonInput{{Name: "Actor PG", Role: "Hero", Type: "Actor"}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemPeople(ctx, mR.ID, []PersonInput{{Name: "Actor R", Role: "Villain", Type: "Actor"}}); err != nil {
		t.Fatal(err)
	}

	var famTaxID, horTaxID, pgPersonID, rPersonID string
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE name = 'Family'`).Scan(&famTaxID)
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE name = 'Horror'`).Scan(&horTaxID)
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM people WHERE name = 'Actor PG'`).Scan(&pgPersonID)
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM people WHERE name = 'Actor R'`).Scan(&rPersonID)

	maxPG := ParseParentalRatingValue("PG")
	kidPol := dto.UserPolicy{EnableAllFolders: false, EnableLiveTvAccess: true, MaxParentalRating: &maxPG}
	allowedA := []string{libA.ID}

	if ok, err := repo.HasAccessibleTaxonomyItem(ctx, famTaxID, allowedA, kidPol, "kid", false, false); err != nil || !ok {
		t.Fatalf("expected Family genre accessible, got (%v, %v)", ok, err)
	}
	if ok, err := repo.HasAccessibleTaxonomyItem(ctx, horTaxID, allowedA, kidPol, "kid", false, false); err != nil || ok {
		t.Fatalf("expected Horror genre inaccessible, got (%v, %v)", ok, err)
	}
	if ok, err := repo.HasAccessiblePersonItem(ctx, pgPersonID, allowedA, kidPol, "kid", false, false); err != nil || !ok {
		t.Fatalf("expected Actor PG accessible, got (%v, %v)", ok, err)
	}
	if ok, err := repo.HasAccessiblePersonItem(ctx, rPersonID, allowedA, kidPol, "kid", false, false); err != nil || ok {
		t.Fatalf("expected Actor R inaccessible, got (%v, %v)", ok, err)
	}

	pl := &ItemRecord{ID: guid.New(), LibraryID: "playlists", ParentID: "kid", Type: "Playlist", Name: "Mix"}
	if err := repo.UpsertItem(ctx, pl); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddItemsToContainer(ctx, pl.ID, []string{mPG.ID, mR.ID}, false); err != nil {
		t.Fatal(err)
	}
	matched, err := repo.MatchAccessibleContainerItems(ctx, pl.ID, []string{mPG.ID, mR.ID}, allowedA, kidPol, "kid", false, false)
	if err != nil {
		t.Fatalf("MatchAccessibleContainerItems: %v", err)
	}
	if !matched[mPG.ID] || matched[mR.ID] {
		t.Fatalf("expected only mPG matched, got %+v", matched)
	}
}

func TestExtrasParentalPolicySQLParity(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := Open(filepath.Join(tmpDir, "extras_policy_parity.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := NewLibraryRepo(st)
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{filepath.Join(tmpDir, "movies")})
	if err != nil {
		t.Fatal(err)
	}

	mPG := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "PG Movie", OfficialRating: "PG"}
	mR := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "R Movie", OfficialRating: "R"}
	mBlockedTag := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Gore Movie", OfficialRating: "PG"}
	mUntagged := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Untagged Movie", OfficialRating: "PG"}

	// Extras themselves have PG rating (not R) and no blocked tags, so blocking MUST inherit from parent_id!
	extraOfPG := &ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: mPG.ID, Type: "Video", MediaType: "Video",
		Name: "PG Trailer", OfficialRating: "PG", Extra: ItemExtra{ExtraType: "Trailer"},
	}
	extraOfR := &ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: mR.ID, Type: "Video", MediaType: "Video",
		Name: "R Trailer", OfficialRating: "PG", Extra: ItemExtra{ExtraType: "Trailer"},
	}
	extraOfBlockedTag := &ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: mBlockedTag.ID, Type: "Video", MediaType: "Video",
		Name: "Gore BTS", OfficialRating: "PG", Extra: ItemExtra{ExtraType: "BehindTheScenes"},
	}
	extraOfUntagged := &ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: mUntagged.ID, Type: "Video", MediaType: "Video",
		Name: "Untagged Movie Extra", OfficialRating: "PG", Extra: ItemExtra{ExtraType: "Trailer"},
	}

	for _, rec := range []*ItemRecord{mPG, mR, mBlockedTag, mUntagged, extraOfPG, extraOfR, extraOfBlockedTag, extraOfUntagged} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	if err := repo.ReplaceItemTaxonomies(ctx, mPG.ID, "tag", []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, extraOfPG.ID, "tag", []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, mBlockedTag.ID, "tag", []string{"kids", "gore"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, extraOfBlockedTag.ID, "tag", []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, extraOfUntagged.ID, "tag", []string{"kids"}); err != nil {
		t.Fatal(err)
	}

	// Attach a person and genre ONLY to extras (both PG extra and R extra) to verify hasAccessibleLinkedItem excludes extras.
	if err := repo.ReplaceItemTaxonomies(ctx, extraOfPG.ID, "genre", []string{"ExtraOnlyGenrePG"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, extraOfR.ID, "genre", []string{"ExtraOnlyGenreR"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemPeople(ctx, extraOfPG.ID, []PersonInput{{Name: "ExtraOnlyActorPG", Role: "Host", Type: "Actor"}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemPeople(ctx, extraOfR.ID, []PersonInput{{Name: "ExtraOnlyActorR", Role: "Host", Type: "Actor"}}); err != nil {
		t.Fatal(err)
	}

	var pgExtraTaxID, rExtraTaxID, pgExtraPersonID, rExtraPersonID string
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE name = 'ExtraOnlyGenrePG'`).Scan(&pgExtraTaxID)
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE name = 'ExtraOnlyGenreR'`).Scan(&rExtraTaxID)
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM people WHERE name = 'ExtraOnlyActorPG'`).Scan(&pgExtraPersonID)
	_ = st.Reader.QueryRowContext(ctx, `SELECT id FROM people WHERE name = 'ExtraOnlyActorR'`).Scan(&rExtraPersonID)

	maxPG := ParseParentalRatingValue("PG")
	polRatingAndBlocked := dto.UserPolicy{
		EnableAllFolders:   true,
		EnableLiveTvAccess: true,
		MaxParentalRating:  &maxPG,
		BlockedTags:        []string{"gore"},
	}
	polAllowedTags := dto.UserPolicy{
		EnableAllFolders:   true,
		EnableLiveTvAccess: true,
		AllowedTags:        []string{"kids"},
	}

	// Helper to evaluate BuildLibraryAndPolicyWhere against a specific item ID in SQL.
	sqlAllows := func(itemID string, pol dto.UserPolicy) bool {
		t.Helper()
		conds, args, noLibs := repo.BuildLibraryAndPolicyWhere(ctx, "i", []string{lib.ID}, pol)
		if noLibs {
			return false
		}
		q := `SELECT EXISTS (SELECT 1 FROM items i WHERE i.id = ?`
		allArgs := append([]any{itemID}, args...)
		for _, c := range conds {
			q += " AND " + c
		}
		q += `)`
		var ok int
		if err := st.Reader.QueryRowContext(ctx, q, allArgs...).Scan(&ok); err != nil {
			t.Fatalf("sqlAllows query failed: %v", err)
		}
		return ok != 0
	}

	// 1. Parity between BuildLibraryAndPolicyWhere (SQL) and IsItemBlockedByPolicy (Go)
	for _, tc := range []struct {
		name    string
		rec     *ItemRecord
		pol     dto.UserPolicy
		wantOK  bool
	}{
		{"PG extra allowed under rating+blocked", extraOfPG, polRatingAndBlocked, true},
		{"R-movie extra blocked under MaxParentalRating", extraOfR, polRatingAndBlocked, false},
		{"Blocked-tag movie extra blocked under BlockedTags", extraOfBlockedTag, polRatingAndBlocked, false},
		{"Tagged extra of tagged PG movie allowed under AllowedTags", extraOfPG, polAllowedTags, true},
		{"Tagged extra of untagged movie blocked under AllowedTags", extraOfUntagged, polAllowedTags, false},
	} {
		gotSQL := sqlAllows(tc.rec.ID, tc.pol)
		goBlocked, err := repo.IsItemBlockedByPolicy(ctx, tc.rec, tc.pol)
		if err != nil {
			t.Fatalf("%s: IsItemBlockedByPolicy: %v", tc.name, err)
		}
		gotGo := !goBlocked
		if gotSQL != tc.wantOK || gotGo != tc.wantOK {
			t.Fatalf("%s: want allowed=%v, got sql=%v go=%v", tc.name, tc.wantOK, gotSQL, gotGo)
		}
	}

	// 2. GetContainerItemsWithUserPolicy hides extras whose parent movie is R-rated, blocked-tag, or missing AllowedTags.
	pl := &ItemRecord{ID: guid.New(), LibraryID: "playlists", ParentID: "kid", Type: "Playlist", Name: "Extras Mix"}
	if err := repo.UpsertItem(ctx, pl); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddItemsToContainer(ctx, pl.ID, []string{extraOfPG.ID, extraOfR.ID, extraOfBlockedTag.ID, extraOfUntagged.ID}, false); err != nil {
		t.Fatal(err)
	}

	items1, _, err := repo.GetContainerItemsWithUserPolicy(ctx, "srv", "kid", pl.ID, 0, 50, nil, []string{lib.ID}, polRatingAndBlocked)
	if err != nil {
		t.Fatalf("GetContainerItemsWithUserPolicy rating+blocked: %v", err)
	}
	gotIDs1 := map[string]bool{}
	for _, it := range items1 {
		gotIDs1[it.Id] = true
	}
	if !gotIDs1[extraOfPG.ID] || gotIDs1[extraOfR.ID] || gotIDs1[extraOfBlockedTag.ID] {
		t.Fatalf("expected extraOfR and extraOfBlockedTag blocked in container, got %+v", gotIDs1)
	}

	items2, _, err := repo.GetContainerItemsWithUserPolicy(ctx, "srv", "kid", pl.ID, 0, 50, nil, []string{lib.ID}, polAllowedTags)
	if err != nil {
		t.Fatalf("GetContainerItemsWithUserPolicy allowedTags: %v", err)
	}
	gotIDs2 := map[string]bool{}
	for _, it := range items2 {
		gotIDs2[it.Id] = true
	}
	if !gotIDs2[extraOfPG.ID] || gotIDs2[extraOfUntagged.ID] {
		t.Fatalf("expected extraOfUntagged blocked under AllowedTags in container, got %+v", gotIDs2)
	}

	// 3. HasAccessiblePersonItem and HasAccessibleTaxonomyItem exclude extras (matching ListPeople & ListTaxonomies).
	if ok, err := repo.HasAccessibleTaxonomyItem(ctx, pgExtraTaxID, []string{lib.ID}, polRatingAndBlocked, "kid", false, false); err != nil || ok {
		t.Fatalf("expected extra-only PG taxonomy excluded, got (%v, %v)", ok, err)
	}
	if ok, err := repo.HasAccessibleTaxonomyItem(ctx, rExtraTaxID, []string{lib.ID}, polRatingAndBlocked, "kid", false, false); err != nil || ok {
		t.Fatalf("expected extra-only R taxonomy excluded, got (%v, %v)", ok, err)
	}
	if ok, err := repo.HasAccessiblePersonItem(ctx, pgExtraPersonID, []string{lib.ID}, polRatingAndBlocked, "kid", false, false); err != nil || ok {
		t.Fatalf("expected extra-only PG person excluded, got (%v, %v)", ok, err)
	}
	if ok, err := repo.HasAccessiblePersonItem(ctx, rExtraPersonID, []string{lib.ID}, polRatingAndBlocked, "kid", false, false); err != nil || ok {
		t.Fatalf("expected extra-only R person excluded, got (%v, %v)", ok, err)
	}
}
