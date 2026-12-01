package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/pkg/guid"
)

func TestPolicyRBACFailClosedAndGetItemByIDScopedHydration(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	libRepo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	libA, err := libRepo.CreateLibrary(ctx, "AllowedTV", "tvshows", nil)
	if err != nil {
		t.Fatal(err)
	}
	libB, err := libRepo.CreateLibrary(ctx, "SecretTV", "tvshows", nil)
	if err != nil {
		t.Fatal(err)
	}

	series := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libA.ID,
		ParentID:  libA.ID,
		Type:      "Series",
		IsFolder:  true,
		Name:      "Split Lib Show",
		SortName:  "split lib show",
	}
	seasonA := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libA.ID,
		ParentID:  series.ID,
		SeriesID:  series.ID,
		Type:      "Season",
		IsFolder:  true,
		Name:      "Season 1",
		SortName:  "season 01",
	}
	seasonB := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libB.ID,
		ParentID:  series.ID,
		SeriesID:  series.ID,
		Type:      "Season",
		IsFolder:  true,
		Name:      "Season 2 Secret",
		SortName:  "season 02",
	}
	epA := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libA.ID,
		ParentID:  seasonA.ID,
		SeriesID:  series.ID,
		SeasonID:  seasonA.ID,
		Type:      "Episode",
		MediaType: "Video",
		Name:      "Ep Allowed",
		SortName:  "ep allowed",
	}
	epB := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libB.ID,
		ParentID:  seasonB.ID,
		SeriesID:  series.ID,
		SeasonID:  seasonB.ID,
		Type:      "Episode",
		MediaType: "Video",
		Name:      "Ep Secret",
		SortName:  "ep secret",
	}
	for _, rec := range []*ItemRecord{series, seasonA, seasonB, epA, epB} {
		if err := libRepo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Default "{}" policy_json keeps EnableAllFolders=true (unrestricted allowedLibs == nil).
	defaultUser := &UserRecord{ID: guid.New(), Name: "default_empty_pol", Policy: DefaultUserPolicy(false)}
	if err := userRepo.CreateUser(ctx, defaultUser); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Writer.ExecContext(ctx, `UPDATE users SET policy_json = '{}' WHERE id = ?`, defaultUser.ID); err != nil {
		t.Fatal(err)
	}
	_, defAllowed, defRestricted := libRepo.loadRestrictedUserPolicy(ctx, defaultUser.ID)
	if defAllowed != nil || defRestricted {
		t.Fatalf("expected '{}' user policy to default to unrestricted folders, got allowed=%v restricted=%v", defAllowed, defRestricted)
	}

	// 2. Explicit {"EnableAllFolders": false} with omitted/null EnabledFolders fails closed (allowedLibs = []string{}).
	failClosedUser := &UserRecord{ID: guid.New(), Name: "fail_closed_pol", Policy: DefaultUserPolicy(false)}
	if err := userRepo.CreateUser(ctx, failClosedUser); err != nil {
		t.Fatal(err)
	}
	for _, rawJSON := range []string{`{"EnableAllFolders":false}`, `{"EnableAllFolders":false,"EnabledFolders":null}`} {
		if _, err := st.Writer.ExecContext(ctx, `UPDATE users SET policy_json = ? WHERE id = ?`, rawJSON, failClosedUser.ID); err != nil {
			t.Fatal(err)
		}
		_, fcAllowed, fcRestricted := libRepo.loadRestrictedUserPolicy(ctx, failClosedUser.ID)
		if fcAllowed == nil || len(fcAllowed) != 0 || !fcRestricted {
			t.Fatalf("expected %s to fail closed with empty non-nil allowedLibs, got allowed=%v restricted=%v", rawJSON, fcAllowed, fcRestricted)
		}
	}

	// 3. IsItemBlockedByPolicy fails closed when EnableAllFolders=false and EnabledFolders==nil.
	blocked, err := libRepo.IsItemBlockedByPolicy(ctx, epA, dto.UserPolicy{
		EnableAllFolders:   false,
		EnabledFolders:     nil,
		EnableLiveTvAccess: true,
	})
	if err != nil || !blocked {
		t.Fatalf("expected IsItemBlockedByPolicy to fail closed when EnableAllFolders=false and EnabledFolders=nil, got blocked=%v err=%v", blocked, err)
	}

	// 4. GetItemByID passes allowedLibs to hydrateDTOsWithPolicy so Series ChildCount / RecursiveItemCount exclude disallowed libraries!
	scopedPol := DefaultUserPolicy(false)
	scopedPol.EnableAllFolders = false
	scopedPol.EnabledFolders = []string{libA.ID}
	scopedUser := &UserRecord{ID: guid.New(), Name: "scoped_viewer", Policy: scopedPol}
	if err := userRepo.CreateUser(ctx, scopedUser); err != nil {
		t.Fatal(err)
	}

	adminSeriesDTO, err := libRepo.GetItemByID(ctx, "srv1", "", series.ID)
	if err != nil {
		t.Fatal(err)
	}
	if adminSeriesDTO.RecursiveItemCount == nil || *adminSeriesDTO.RecursiveItemCount != 2 {
		t.Fatalf("expected unrestricted Series RecursiveItemCount=2, got %v", adminSeriesDTO.RecursiveItemCount)
	}
	if adminSeriesDTO.ChildCount == nil || *adminSeriesDTO.ChildCount != 2 {
		t.Fatalf("expected unrestricted Series ChildCount=2, got %v", adminSeriesDTO.ChildCount)
	}

	scopedSeriesDTO, err := libRepo.GetItemByID(ctx, "srv1", scopedUser.ID, series.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scopedSeriesDTO.RecursiveItemCount == nil || *scopedSeriesDTO.RecursiveItemCount != 1 {
		t.Fatalf("expected scoped GetItemByID RecursiveItemCount=1 (excluding secret libB), got %v", scopedSeriesDTO.RecursiveItemCount)
	}
	if scopedSeriesDTO.ChildCount == nil || *scopedSeriesDTO.ChildCount != 1 {
		t.Fatalf("expected scoped GetItemByID ChildCount=1 (excluding secret libB), got %v", *scopedSeriesDTO.ChildCount)
	}
}

func TestIncludeItemTypesLargeSetBindLimitSafety(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", nil)
	if err != nil {
		t.Fatal(err)
	}
	mov := &ItemRecord{
		ID:             guid.New(),
		LibraryID:      lib.ID,
		ParentID:       lib.ID,
		Type:           "Movie",
		MediaType:      "Video",
		Name:           "Inception",
		SortName:       "inception",
		OfficialRating: "PG-13",
		ProductionYear: intPtr(2010),
	}
	if err := repo.UpsertItemsBatch(ctx, []BatchItemInput{{
		Item:           mov,
		FTSTitleRaw:    "Inception",
		FTSTitleTokens: "inception",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, mov.ID, "genre", []string{"Sci-Fi"}); err != nil {
		t.Fatal(err)
	}

	// Build 40,000 IncludeItemTypes (> SQLite's 32766 SQLITE_MAX_VARIABLE_NUMBER).
	hugeTypes := make([]string, 40000)
	hugeTypes[0] = "Movie"
	for i := 1; i < len(hugeTypes); i++ {
		hugeTypes[i] = fmt.Sprintf("SyntheticType_%d", i)
	}

	hints, totalHints, err := repo.SearchHints(ctx, SearchHintFilter{
		SearchTerm:       "Inception",
		IncludeItemTypes: hugeTypes,
		Limit:            10,
	})
	if err != nil {
		t.Fatalf("SearchHints with 40k IncludeItemTypes failed: %v", err)
	}
	if totalHints != 1 || len(hints) != 1 || hints[0].Id != mov.ID {
		t.Fatalf("unexpected SearchHints result: total=%d hints=%+v", totalHints, hints)
	}

	qf, err := repo.GetQueryFilters(ctx, QueryFiltersFilter{
		ParentID:         lib.ID,
		IncludeItemTypes: hugeTypes,
	})
	if err != nil {
		t.Fatalf("GetQueryFilters with 40k IncludeItemTypes failed: %v", err)
	}
	if len(qf.Genres) != 1 || qf.Genres[0].Name != "Sci-Fi" {
		t.Fatalf("unexpected GetQueryFilters genres: %+v", qf.Genres)
	}

	vals, totalVals, err := repo.ListFilterValuesWithUserPolicy(
		ctx,
		"srv1",
		"OfficialRating",
		lib.ID,
		hugeTypes,
		0,
		50,
		nil,
		DefaultUserPolicy(true),
	)
	if err != nil {
		t.Fatalf("ListFilterValuesWithUserPolicy with 40k IncludeItemTypes failed: %v", err)
	}
	if totalVals != 1 || len(vals) != 1 || vals[0].Name != "PG-13" {
		t.Fatalf("unexpected ListFilterValuesWithUserPolicy result: total=%d vals=%+v", totalVals, vals)
	}
}

func TestPrivatePlaylistIsolationInLatestAndSimilar(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", nil)
	if err != nil {
		t.Fatal(err)
	}
	mov := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", Name: "Matrix", SortName: "matrix"}
	if err := repo.UpsertItem(ctx, mov); err != nil {
		t.Fatal(err)
	}

	alice := &UserRecord{ID: guid.New(), Name: "alice_priv", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	bob := &UserRecord{ID: guid.New(), Name: "bob_priv", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, bob); err != nil {
		t.Fatal(err)
	}

	alicePriv, err := repo.CreatePlaylist(ctx, "Alice Private", "Video", alice.ID, []string{mov.ID})
	if err != nil {
		t.Fatal(err)
	}
	bobSeed, err := repo.CreatePlaylist(ctx, "Bob Seed", "Video", bob.ID, []string{mov.ID})
	if err != nil {
		t.Fatal(err)
	}
	pubPl, err := repo.CreatePlaylist(ctx, "Public Mix", "Video", alice.ID, []string{mov.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Writer.ExecContext(ctx,
		`INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES(?, '{"IsPublic":true}', 1)`,
		"item_visibility_"+guid.Normalize(pubPl.ID),
	); err != nil {
		t.Fatal(err)
	}

	// 1. Bob must NEVER see Alice's private playlist in GetLatestItemsWithUserPolicy.
	latestBob, err := repo.GetLatestItemsWithUserPolicy(ctx, "srv1", bob.ID, "", []string{"Playlist"}, 20, nil, nil, bob.Policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range latestBob {
		if guid.Normalize(it.Id) == guid.Normalize(alicePriv.ID) {
			t.Fatalf("Alice's private playlist leaked to Bob via GetLatestItemsWithUserPolicy")
		}
	}

	// 2. Empty userID + non-admin policy must ONLY see public playlists in GetLatestItemsWithUserPolicy.
	latestAnon, err := repo.GetLatestItemsWithUserPolicy(ctx, "srv1", "", "", []string{"Playlist"}, 20, nil, nil, DefaultUserPolicy(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range latestAnon {
		if guid.Normalize(it.Id) == guid.Normalize(alicePriv.ID) || guid.Normalize(it.Id) == guid.Normalize(bobSeed.ID) {
			t.Fatalf("private playlist %q leaked to unauthenticated non-admin GetLatestItemsWithUserPolicy", it.Name)
		}
	}

	// 3. Bob must NEVER see Alice's private playlist in GetSimilarItemsWithUserPolicy.
	similarBob, _, err := repo.GetSimilarItemsWithUserPolicy(ctx, "srv1", bob.ID, bobSeed.ID, 20, nil, nil, bob.Policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range similarBob {
		if guid.Normalize(it.Id) == guid.Normalize(alicePriv.ID) {
			t.Fatalf("Alice's private playlist leaked to Bob via GetSimilarItemsWithUserPolicy")
		}
	}

	// 4. Empty userID + non-admin policy seeded from public playlist must NEVER see private playlists in GetSimilarItemsWithUserPolicy.
	similarAnon, _, err := repo.GetSimilarItemsWithUserPolicy(ctx, "srv1", "", pubPl.ID, 20, nil, nil, DefaultUserPolicy(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range similarAnon {
		if guid.Normalize(it.Id) == guid.Normalize(alicePriv.ID) || guid.Normalize(it.Id) == guid.Normalize(bobSeed.ID) {
			t.Fatalf("private playlist %q leaked to unauthenticated non-admin GetSimilarItemsWithUserPolicy", it.Name)
		}
	}
}

func TestLocalExtrasParentPolicyInheritanceAndVirtualLibraryPolicy(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", nil)
	if err != nil {
		t.Fatal(err)
	}
	gMovie := &ItemRecord{
		ID:             guid.New(),
		LibraryID:      lib.ID,
		ParentID:       lib.ID,
		Type:           "Movie",
		Name:           "Kids Movie",
		SortName:       "kids movie",
		OfficialRating: "G",
	}
	rMovie := &ItemRecord{
		ID:             guid.New(),
		LibraryID:      lib.ID,
		ParentID:       lib.ID,
		Type:           "Movie",
		Name:           "Adult Movie",
		SortName:       "adult movie",
		OfficialRating: "R",
	}
	gTrailer := &ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  gMovie.ID,
		Type:      "Video",
		Name:      "Kids Trailer",
		SortName:  "kids trailer",
		Extra:     ItemExtra{ExtraType: "Trailer"},
	}
	rTrailer := &ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  rMovie.ID,
		Type:      "Video",
		Name:      "Adult Trailer",
		SortName:  "adult trailer",
		Extra:     ItemExtra{ExtraType: "Trailer"},
	}
	for _, rec := range []*ItemRecord{gMovie, rMovie, gTrailer, rTrailer} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.ReplaceItemTaxonomies(ctx, gMovie.ID, "tag", []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, rMovie.ID, "tag", []string{"gore"}); err != nil {
		t.Fatal(err)
	}

	maxPG := ParseParentalRatingValue("PG")
	kidsPol := dto.UserPolicy{
		EnableAllFolders:   false,
		EnabledFolders:     []string{lib.ID},
		EnableLiveTvAccess: true,
		MaxParentalRating:  &maxPG,
		BlockUnratedItems:  []string{"All"},
		AllowedTags:        []string{"kids"},
		BlockedTags:        []string{"gore"},
	}

	// Trailer of R-rated movie must be blocked via parent inheritance.
	if blocked, err := repo.IsItemBlockedByPolicy(ctx, rTrailer, kidsPol); err != nil || !blocked {
		t.Fatalf("expected R-rated movie trailer to be blocked, got blocked=%v err=%v", blocked, err)
	}
	// Trailer of G-rated movie inherits "G" rating so it is NOT blocked by BlockUnratedItems=["All"] / MaxParentalRating=PG.
	kidsRatingPol := kidsPol
	kidsRatingPol.AllowedTags = nil
	if blocked, err := repo.IsItemBlockedByPolicy(ctx, gTrailer, kidsRatingPol); err != nil || blocked {
		t.Fatalf("expected G-rated trailer to inherit rating and be allowed under BlockUnratedItems=[All], got blocked=%v err=%v", blocked, err)
	}
	// Under strict AllowedTags allowlist, an untagged extra stays blocked until explicitly tagged.
	if blocked, err := repo.IsItemBlockedByPolicy(ctx, gTrailer, kidsPol); err != nil || !blocked {
		t.Fatalf("expected untagged extra to be blocked under strict AllowedTags, got blocked=%v err=%v", blocked, err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, gTrailer.ID, "tag", []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	if blocked, err := repo.IsItemBlockedByPolicy(ctx, gTrailer, kidsPol); err != nil || blocked {
		t.Fatalf("expected G-rated kids-tagged trailer to be allowed, got blocked=%v err=%v", blocked, err)
	}

	// Virtual libraries "collections" and "playlists" must be accessible to folder-restricted users.
	if !repo.CanUserAccessLibrary(ctx, kidsPol, "collections") || !repo.CanUserAccessLibrary(ctx, kidsPol, "playlists") {
		t.Fatalf("expected virtual libraries collections/playlists to be accessible in CanUserAccessLibrary")
	}

	// Playlist container must NOT be falsely blocked by BlockUnratedItems=["All"] or AllowedTags=["kids"].
	pl, err := repo.CreatePlaylist(ctx, "Kids Mix", "Video", "", []string{gMovie.ID})
	if err != nil {
		t.Fatal(err)
	}
	if blocked, err := repo.IsItemBlockedByPolicy(ctx, pl, kidsPol); err != nil || blocked {
		t.Fatalf("expected Playlist container not to be falsely blocked by BlockUnratedItems=[All]/AllowedTags, got blocked=%v err=%v", blocked, err)
	}

	// loadRestrictedUserPolicy must fail closed on missing user or corrupted policy_json.
	_, missLibs, missRestricted := repo.loadRestrictedUserPolicy(ctx, guid.New())
	if !missRestricted || missLibs == nil || len(missLibs) != 0 {
		t.Fatalf("expected missing user to fail closed, got libs=%v restricted=%v", missLibs, missRestricted)
	}
	badUser := &UserRecord{ID: guid.New(), Name: "bad_json_user", Policy: DefaultUserPolicy(false)}
	if err := userRepo.CreateUser(ctx, badUser); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Writer.ExecContext(ctx, `UPDATE users SET policy_json = '{not-json' WHERE id = ?`, badUser.ID); err != nil {
		t.Fatal(err)
	}
	_, badLibs, badRestricted := repo.loadRestrictedUserPolicy(ctx, badUser.ID)
	if !badRestricted || badLibs == nil || len(badLibs) != 0 {
		t.Fatalf("expected corrupted policy_json to fail closed, got libs=%v restricted=%v", badLibs, badRestricted)
	}

	// QueryItems with empty UserID and IsPlayed=true / IsFavorite=true / IsResumable=true must return 0 items.
	tr := true
	for _, tc := range []struct {
		name string
		f    ItemFilter
	}{
		{"IsPlayed", ItemFilter{IsPlayed: &tr}},
		{"IsFavorite", ItemFilter{IsFavorite: &tr}},
		{"IsResumable", ItemFilter{IsResumable: &tr}},
		{"IsLiked", ItemFilter{IsLiked: &tr}},
	} {
		items, total, err := repo.QueryItems(ctx, tc.f)
		if err != nil || total != 0 || len(items) != 0 {
			t.Fatalf("expected empty result for %s with empty UserID, got total=%d len=%d err=%v", tc.name, total, len(items), err)
		}
	}
}

func TestGetItemCountsForUserTrailerParentPolicyAndEmptyUserPlaylistVisibility(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)

	libAllowed, err := repo.CreateLibrary(ctx, "AllowedMovies", "movies", nil)
	if err != nil {
		t.Fatal(err)
	}
	libSecret, err := repo.CreateLibrary(ctx, "SecretMovies", "movies", nil)
	if err != nil {
		t.Fatal(err)
	}

	gMovie := &ItemRecord{
		ID:             guid.New(),
		LibraryID:      libAllowed.ID,
		ParentID:       libAllowed.ID,
		Type:           "Movie",
		MediaType:      "Video",
		Name:           "Family Adventure",
		SortName:       "family adventure",
		OfficialRating: "G",
	}
	rMovie := &ItemRecord{
		ID:             guid.New(),
		LibraryID:      libAllowed.ID,
		ParentID:       libAllowed.ID,
		Type:           "Movie",
		MediaType:      "Video",
		Name:           "Restricted Action",
		SortName:       "restricted action",
		OfficialRating: "R",
	}
	taggedMovie := &ItemRecord{
		ID:             guid.New(),
		LibraryID:      libAllowed.ID,
		ParentID:       libAllowed.ID,
		Type:           "Movie",
		MediaType:      "Video",
		Name:           "Tagged Horror",
		SortName:       "tagged horror",
		OfficialRating: "G",
	}
	secretMovie := &ItemRecord{
		ID:             guid.New(),
		LibraryID:      libSecret.ID,
		ParentID:       libSecret.ID,
		Type:           "Movie",
		MediaType:      "Video",
		Name:           "Secret Movie",
		SortName:       "secret movie",
		OfficialRating: "G",
	}

	// Unrated local trailers attached to each movie.
	gTrailer := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libAllowed.ID,
		ParentID:  gMovie.ID,
		Type:      "Video",
		MediaType: "Video",
		Extra:     ItemExtra{ExtraType: "Trailer"},
		Name:      "Family Trailer",
		SortName:  "family trailer",
	}
	rTrailer := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libAllowed.ID,
		ParentID:  rMovie.ID,
		Type:      "Video",
		MediaType: "Video",
		Extra:     ItemExtra{ExtraType: "Trailer"},
		Name:      "Restricted Trailer",
		SortName:  "restricted trailer",
	}
	taggedTrailer := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libAllowed.ID,
		ParentID:  taggedMovie.ID,
		Type:      "Video",
		MediaType: "Video",
		Extra:     ItemExtra{ExtraType: "Trailer"},
		Name:      "Tagged Trailer",
		SortName:  "tagged trailer",
	}
	secretTrailer := &ItemRecord{
		ID:        guid.New(),
		LibraryID: libAllowed.ID, // even if library_id matches, parent is in libSecret
		ParentID:  secretMovie.ID,
		Type:      "Video",
		MediaType: "Video",
		Extra:     ItemExtra{ExtraType: "Trailer"},
		Name:      "Secret Trailer",
		SortName:  "secret trailer",
	}

	for _, rec := range []*ItemRecord{gMovie, rMovie, taggedMovie, secretMovie, gTrailer, rTrailer, taggedTrailer, secretTrailer} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.ReplaceItemTaxonomies(ctx, taggedMovie.ID, "tag", []string{"horror"}); err != nil {
		t.Fatal(err)
	}

	// Create one private playlist owned by ownerID and one public playlist owned by ownerID.
	ownerID := guid.New()
	privPl, err := repo.CreatePlaylist(ctx, "Owner Private Mix", "Video", ownerID, []string{gMovie.ID})
	if err != nil {
		t.Fatal(err)
	}
	pubPl, err := repo.CreatePlaylist(ctx, "Public Mix", "Video", ownerID, []string{gMovie.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Writer.ExecContext(ctx,
		`INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES(?, '{"IsPublic":true}', 1)`,
		"item_visibility_"+guid.Normalize(pubPl.ID),
	); err != nil {
		t.Fatal(err)
	}

	// 1. Restricted user policy: maxParentalRating=G(1), BlockedTags=["horror"], allowedLibraryIDs=[libAllowed.ID].
	// Only gMovie's trailer should be counted in TrailerCount (rTrailer, taggedTrailer, secretTrailer excluded).
	maxG := 1
	restrictedPol := dto.UserPolicy{
		IsAdministrator:    false,
		EnableAllFolders:   false,
		EnabledFolders:     []string{libAllowed.ID},
		EnableLiveTvAccess: true,
		MaxParentalRating:  &maxG,
		BlockedTags:        []string{"horror"},
	}
	counts, err := repo.GetItemCountsForUser(ctx, ownerID, false, []string{libAllowed.ID}, restrictedPol)
	if err != nil {
		t.Fatalf("GetItemCountsForUser restricted: %v", err)
	}
	if counts.MovieCount != 1 {
		t.Fatalf("expected MovieCount=1, got %d", counts.MovieCount)
	}
	if counts.TrailerCount != 1 {
		t.Fatalf("expected TrailerCount=1 (only permitted movie's trailer), got %d", counts.TrailerCount)
	}

	// 2. Non-admin with empty userID must hide private playlists in GetItemCountsForUser (only public playlist counted).
	anonPol := dto.UserPolicy{
		IsAdministrator:    false,
		EnableAllFolders:   true,
		EnableLiveTvAccess: true,
	}
	anonCounts, err := repo.GetItemCountsForUser(ctx, "", false, nil, anonPol)
	if err != nil {
		t.Fatalf("GetItemCountsForUser empty userID: %v", err)
	}
	ownerCounts, err := repo.GetItemCountsForUser(ctx, ownerID, false, nil, anonPol)
	if err != nil {
		t.Fatalf("GetItemCountsForUser owner: %v", err)
	}
	if ownerCounts.ItemCount != anonCounts.ItemCount+1 {
		t.Fatalf("expected owner to see 1 more item (private playlist) than empty-userID non-admin: owner=%d anon=%d",
			ownerCounts.ItemCount, anonCounts.ItemCount)
	}

	// 3. GetContainerItemsWithUserPolicy with empty userID and !IsAdministrator must hide private playlists
	// inside a container while still returning public playlists.
	box, err := repo.CreateCollection(ctx, "Mixed Container", "", []string{privPl.ID, pubPl.ID})
	if err != nil {
		t.Fatal(err)
	}
	anonItems, anonTotal, err := repo.GetContainerItemsWithUserPolicy(ctx, "srv1", "", box.ID, 0, 50, nil, nil, anonPol)
	if err != nil {
		t.Fatalf("GetContainerItemsWithUserPolicy empty userID: %v", err)
	}
	if anonTotal != 1 || len(anonItems) != 1 || guid.Normalize(anonItems[0].Id) != guid.Normalize(pubPl.ID) {
		t.Fatalf("expected only public playlist %s for empty-userID non-admin, got total=%d items=%+v", pubPl.ID, anonTotal, anonItems)
	}
	ownerItems, ownerTotal, err := repo.GetContainerItemsWithUserPolicy(ctx, "srv1", ownerID, box.ID, 0, 50, nil, nil, anonPol)
	if err != nil {
		t.Fatalf("GetContainerItemsWithUserPolicy owner: %v", err)
	}
	if ownerTotal != 2 || len(ownerItems) != 2 {
		t.Fatalf("expected owner to see both playlists (2), got total=%d len=%d", ownerTotal, len(ownerItems))
	}
}

func TestSearchHintsPrivatePlaylistFailClosed(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	alice := &UserRecord{ID: guid.New(), Name: "alice_hints", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}

	privPl, err := repo.CreatePlaylist(ctx, "Nebula Private Mix", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	pubPl, err := repo.CreatePlaylist(ctx, "Nebula Public Mix", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(pubPl.ID), `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}

	// Index both playlists in FTS so SearchHints can match them.
	for _, pl := range []*ItemRecord{privPl, pubPl} {
		if err := repo.UpsertItemsBatch(ctx, []BatchItemInput{{
			Item:           pl,
			FTSTitleRaw:    pl.Name,
			FTSTitleTokens: "nebula mix",
		}}); err != nil {
			t.Fatal(err)
		}
	}

	// Non-admin with empty PlaylistViewerUserID must fail closed: hide private playlist, return public playlist.
	anonHints, anonTotal, err := repo.SearchHints(ctx, SearchHintFilter{
		SearchTerm:            "Nebula",
		PlaylistViewerIsAdmin: false,
		PlaylistViewerUserID:  "",
		Limit:                 20,
	})
	if err != nil {
		t.Fatalf("SearchHints empty viewer: %v", err)
	}
	if anonTotal != 1 || len(anonHints) != 1 || guid.Normalize(anonHints[0].Id) != guid.Normalize(pubPl.ID) {
		t.Fatalf("expected only public playlist %s for empty-UID non-admin, got total=%d hints=%+v", pubPl.ID, anonTotal, anonHints)
	}

	// Owner sees both playlists.
	ownerHints, ownerTotal, err := repo.SearchHints(ctx, SearchHintFilter{
		SearchTerm:            "Nebula",
		PlaylistViewerIsAdmin: false,
		PlaylistViewerUserID:  alice.ID,
		Limit:                 20,
	})
	if err != nil {
		t.Fatalf("SearchHints owner: %v", err)
	}
	if ownerTotal != 2 || len(ownerHints) != 2 {
		t.Fatalf("expected owner to see 2 playlists, got total=%d hints=%+v", ownerTotal, ownerHints)
	}

	// Admin sees both playlists.
	adminHints, adminTotal, err := repo.SearchHints(ctx, SearchHintFilter{
		SearchTerm:            "Nebula",
		PlaylistViewerIsAdmin: true,
		PlaylistViewerUserID:  "",
		Limit:                 20,
	})
	if err != nil {
		t.Fatalf("SearchHints admin: %v", err)
	}
	if adminTotal != 2 || len(adminHints) != 2 {
		t.Fatalf("expected admin to see 2 playlists, got total=%d hints=%+v", adminTotal, adminHints)
	}
}

func TestPrivatePlaylistMetadataNoLeakInFiltersAndTaxonomies(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	alice := &UserRecord{ID: guid.New(), Name: "alice_meta", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	bob := &UserRecord{ID: guid.New(), Name: "bob_meta", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, bob); err != nil {
		t.Fatal(err)
	}

	privPl, err := repo.CreatePlaylist(ctx, "Alice Secret Playlist", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	privPl.OfficialRating = "SECRET-RATING"
	privPl.ProductionYear = intPtr(2099)
	if err := repo.UpsertItem(ctx, privPl); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, privPl.ID, "tag", []string{"secret-pl-tag"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, privPl.ID, "genre", []string{"SecretPlGenre"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, privPl.ID, "studio", []string{"SecretPlStudio"}); err != nil {
		t.Fatal(err)
	}

	pubPl, err := repo.CreatePlaylist(ctx, "Alice Public Playlist", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	pubPl.OfficialRating = "PG"
	pubPl.ProductionYear = intPtr(2024)
	if err := repo.UpsertItem(ctx, pubPl); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(pubPl.ID), `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, pubPl.ID, "tag", []string{"public-pl-tag"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, pubPl.ID, "genre", []string{"PublicPlGenre"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, pubPl.ID, "studio", []string{"PublicPlStudio"}); err != nil {
		t.Fatal(err)
	}

	bobPol := DefaultUserPolicy(false)

	// 1. GetQueryFilters for Bob must NOT leak Alice's private playlist metadata, while returning public playlist metadata.
	bobQF, err := repo.GetQueryFilters(ctx, QueryFiltersFilter{
		PlaylistViewerUserID:  bob.ID,
		PlaylistViewerIsAdmin: false,
	})
	if err != nil {
		t.Fatalf("GetQueryFilters bob: %v", err)
	}
	for _, g := range bobQF.Genres {
		if g.Name == "SecretPlGenre" {
			t.Fatalf("GetQueryFilters leaked private playlist genre to Bob: %+v", bobQF.Genres)
		}
	}
	for _, s := range bobQF.Studios {
		if s.Name == "SecretPlStudio" {
			t.Fatalf("GetQueryFilters leaked private playlist studio to Bob: %+v", bobQF.Studios)
		}
	}
	for _, tag := range bobQF.Tags {
		if tag == "secret-pl-tag" {
			t.Fatalf("GetQueryFilters leaked private playlist tag to Bob: %+v", bobQF.Tags)
		}
	}
	for _, r := range bobQF.OfficialRatings {
		if r == "SECRET-RATING" {
			t.Fatalf("GetQueryFilters leaked private playlist rating to Bob: %+v", bobQF.OfficialRatings)
		}
	}
	for _, y := range bobQF.Years {
		if y == 2099 {
			t.Fatalf("GetQueryFilters leaked private playlist year to Bob: %+v", bobQF.Years)
		}
	}
	if len(bobQF.Tags) != 1 || bobQF.Tags[0] != "public-pl-tag" {
		t.Fatalf("expected Bob to see only public-pl-tag in GetQueryFilters, got %+v", bobQF.Tags)
	}

	// Alice (owner) sees both private and public playlist tags in GetQueryFilters.
	aliceQF, err := repo.GetQueryFilters(ctx, QueryFiltersFilter{
		PlaylistViewerUserID:  alice.ID,
		PlaylistViewerIsAdmin: false,
	})
	if err != nil {
		t.Fatalf("GetQueryFilters alice: %v", err)
	}
	if len(aliceQF.Tags) != 2 {
		t.Fatalf("expected Alice to see 2 playlist tags in GetQueryFilters, got %+v", aliceQF.Tags)
	}

	// 2. ListFilterValuesForUser for Bob must NOT leak private playlist tags or ratings.
	bobTags, bobTagTotal, err := repo.ListFilterValuesForUser(ctx, "srv1", "Tag", "", nil, 0, 50, nil, bobPol, bob.ID, false)
	if err != nil {
		t.Fatalf("ListFilterValuesForUser(Tag) bob: %v", err)
	}
	if bobTagTotal != 1 || len(bobTags) != 1 || bobTags[0].Name != "public-pl-tag" {
		t.Fatalf("ListFilterValuesForUser(Tag) leaked to Bob: total=%d items=%+v", bobTagTotal, bobTags)
	}
	bobRatings, bobRatingTotal, err := repo.ListFilterValuesForUser(ctx, "srv1", "OfficialRating", "", nil, 0, 50, nil, bobPol, bob.ID, false)
	if err != nil {
		t.Fatalf("ListFilterValuesForUser(OfficialRating) bob: %v", err)
	}
	if bobRatingTotal != 1 || len(bobRatings) != 1 || bobRatings[0].Name != "PG" {
		t.Fatalf("ListFilterValuesForUser(OfficialRating) leaked to Bob: total=%d items=%+v", bobRatingTotal, bobRatings)
	}

	// 3. ListTaxonomiesForUser for Bob must NOT leak private playlist genres, studios, tags, or years.
	for _, tc := range []struct {
		kind string
		want string
	}{
		{"genre", "PublicPlGenre"},
		{"studio", "PublicPlStudio"},
		{"tag", "public-pl-tag"},
		{"year", "2024"},
	} {
		items, total, err := repo.ListTaxonomiesForUser(ctx, "srv1", tc.kind, "", 0, 50, nil, bobPol, bob.ID, false)
		if err != nil {
			t.Fatalf("ListTaxonomiesForUser(%s) bob: %v", tc.kind, err)
		}
		if total != 1 || len(items) != 1 || items[0].Name != tc.want {
			t.Fatalf("ListTaxonomiesForUser(%s) leaked to Bob: total=%d items=%+v (want only %s)", tc.kind, total, items, tc.want)
		}
	}

	// Alice (owner) sees both private and public playlist genres in ListTaxonomiesForUser.
	aliceGenres, aliceGenreTotal, err := repo.ListTaxonomiesForUser(ctx, "srv1", "genre", "", 0, 50, nil, bobPol, alice.ID, false)
	if err != nil {
		t.Fatalf("ListTaxonomiesForUser(genre) alice: %v", err)
	}
	if aliceGenreTotal != 2 || len(aliceGenres) != 2 {
		t.Fatalf("expected Alice to see 2 genres in ListTaxonomiesForUser, got total=%d items=%+v", aliceGenreTotal, aliceGenres)
	}
}

func TestGetResumeItemsWithUserPolicyIsolatesPrivatePlaylists(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	alice := &UserRecord{ID: guid.New(), Name: "alice_res_pl", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	bob := &UserRecord{ID: guid.New(), Name: "bob_res_pl", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	admin := &UserRecord{ID: guid.New(), Name: "admin_res_pl", IsAdmin: true, Policy: DefaultUserPolicy(true), Config: DefaultUserConfig()}
	for _, u := range []*UserRecord{alice, bob, admin} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	privPl, err := repo.CreatePlaylist(ctx, "Alice Private Resume Playlist", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	privPl.RuntimeTicks = int64Ptr(100_000_000)
	if err := repo.UpsertItem(ctx, privPl); err != nil {
		t.Fatal(err)
	}

	pubPl, err := repo.CreatePlaylist(ctx, "Alice Public Resume Playlist", "Video", alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	pubPl.RuntimeTicks = int64Ptr(100_000_000)
	if err := repo.UpsertItem(ctx, pubPl); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(pubPl.ID), `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}

	// Bob recorded resume position ticks on both Alice's private playlist and Alice's public playlist.
	if _, err := userRepo.UpsertPlaybackProgress(ctx, bob.ID, privPl.ID, 25_000_000, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := userRepo.UpsertPlaybackProgress(ctx, bob.ID, pubPl.ID, 30_000_000, false, nil, nil); err != nil {
		t.Fatal(err)
	}

	bobItems, bobTotal, err := repo.GetResumeItemsWithUserPolicy(ctx, "srv1", bob.ID, "", []string{"Playlist"}, 0, 20, nil, nil, DefaultUserPolicy(false))
	if err != nil {
		t.Fatalf("GetResumeItemsWithUserPolicy bob: %v", err)
	}
	for _, it := range bobItems {
		if guid.Normalize(it.Id) == guid.Normalize(privPl.ID) {
			t.Fatalf("GetResumeItemsWithUserPolicy leaked Alice's private playlist to Bob: %+v", bobItems)
		}
	}
	if bobTotal != 1 || len(bobItems) != 1 || guid.Normalize(bobItems[0].Id) != guid.Normalize(pubPl.ID) {
		t.Fatalf("expected Bob to see only public playlist in resume items, got total=%d items=%+v", bobTotal, bobItems)
	}

	// Alice (owner) sees her own private playlist when she has resume progress on it.
	if _, err := userRepo.UpsertPlaybackProgress(ctx, alice.ID, privPl.ID, 40_000_000, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	aliceItems, aliceTotal, err := repo.GetResumeItemsWithUserPolicy(ctx, "srv1", alice.ID, "", []string{"Playlist"}, 0, 20, nil, nil, DefaultUserPolicy(false))
	if err != nil {
		t.Fatalf("GetResumeItemsWithUserPolicy alice: %v", err)
	}
	if aliceTotal != 1 || len(aliceItems) != 1 || guid.Normalize(aliceItems[0].Id) != guid.Normalize(privPl.ID) {
		t.Fatalf("expected Alice to see her own private playlist in resume items, got total=%d items=%+v", aliceTotal, aliceItems)
	}

	// Admin sees private playlists when admin has resume progress.
	if _, err := userRepo.UpsertPlaybackProgress(ctx, admin.ID, privPl.ID, 50_000_000, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	adminItems, adminTotal, err := repo.GetResumeItemsWithUserPolicy(ctx, "srv1", admin.ID, "", []string{"Playlist"}, 0, 20, nil, nil, DefaultUserPolicy(false))
	if err != nil {
		t.Fatalf("GetResumeItemsWithUserPolicy admin: %v", err)
	}
	if adminTotal != 1 || len(adminItems) != 1 || guid.Normalize(adminItems[0].Id) != guid.Normalize(privPl.ID) {
		t.Fatalf("expected DB admin to see private playlist in resume items, got total=%d items=%+v", adminTotal, adminItems)
	}
}

func TestPlaylistVisibilityAndVirtualPlaylistsExemptionAcrossQueries(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	libA, err := repo.CreateLibrary(ctx, "LibA", "movies", nil)
	if err != nil {
		t.Fatal(err)
	}
	libB, err := repo.CreateLibrary(ctx, "LibB", "movies", nil)
	if err != nil {
		t.Fatal(err)
	}

	alicePol := DefaultUserPolicy(false)
	alicePol.EnableAllFolders = false
	alicePol.EnabledFolders = []string{libA.ID}
	alice := &UserRecord{ID: guid.New(), Name: "alice_pl", Policy: alicePol}

	bobPol := DefaultUserPolicy(false)
	bobPol.EnableAllFolders = false
	bobPol.EnabledFolders = []string{libA.ID}
	bob := &UserRecord{ID: guid.New(), Name: "bob_pl", Policy: bobPol}

	zeroPol := DefaultUserPolicy(false)
	zeroPol.EnableAllFolders = false
	zeroPol.EnabledFolders = []string{}
	zeroUser := &UserRecord{ID: guid.New(), Name: "zero_pl", Policy: zeroPol}

	admin := &UserRecord{ID: guid.New(), Name: "admin_pl", IsAdmin: true, Policy: DefaultUserPolicy(true)}
	for _, u := range []*UserRecord{alice, bob, zeroUser, admin} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	movA := &ItemRecord{ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID, Type: "Movie", Name: "Movie A", OfficialRating: "G"}
	movB := &ItemRecord{ID: guid.New(), LibraryID: libB.ID, ParentID: libB.ID, Type: "Movie", Name: "Movie B", OfficialRating: "G"}
	for _, m := range []*ItemRecord{movA, movB} {
		if err := repo.UpsertItem(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	alicePriv, err := repo.CreatePlaylist(ctx, "Alice Private", "Video", alice.ID, []string{movA.ID})
	if err != nil {
		t.Fatal(err)
	}
	alicePub, err := repo.CreatePlaylist(ctx, "Alice Public", "Video", alice.ID, []string{movA.ID})
	if err != nil {
		t.Fatal(err)
	}
	zeroPriv, err := repo.CreatePlaylist(ctx, "Zero Own Playlist", "Video", zeroUser.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	zeroPriv.RuntimeTicks = int64Ptr(100_000_000)
	_ = repo.UpsertItem(ctx, zeroPriv)
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(alicePub.ID), `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}
	_ = repo.ReplaceItemTaxonomies(ctx, alicePriv.ID, "genre", []string{"SecretPrivGenre"})
	_ = repo.ReplaceItemTaxonomies(ctx, alicePriv.ID, "tag", []string{"secret-priv-tag"})
	_ = repo.ReplaceItemTaxonomies(ctx, alicePub.ID, "genre", []string{"SharedPubGenre"})
	_ = repo.ReplaceItemTaxonomies(ctx, alicePub.ID, "tag", []string{"shared-pub-tag"})

	// 1. QueryItems with non-admin UserID (and empty PlaylistViewerUserID) auto-enforces horizontal playlist RBAC,
	// while permitting virtual 'playlists' library when AllowedLibraryIDs is non-empty!
	bobPlaylists, bobTotal, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:          "srv",
		UserID:            bob.ID,
		AllowedLibraryIDs: []string{libA.ID},
		IncludeItemTypes:  []string{"Playlist"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bobTotal != 1 || len(bobPlaylists) != 1 || guid.Normalize(bobPlaylists[0].Id) != guid.Normalize(alicePub.ID) {
		t.Fatalf("expected Bob to see only AlicePublic via QueryItems(UserID=bob), got total=%d items=%+v", bobTotal, bobPlaylists)
	}

	alicePlaylists, aliceTotal, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:          "srv",
		UserID:            alice.ID,
		AllowedLibraryIDs: []string{libA.ID},
		IncludeItemTypes:  []string{"Playlist"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if aliceTotal != 2 || len(alicePlaylists) != 2 {
		t.Fatalf("expected Alice to see both her private & public playlists, got total=%d items=%+v", aliceTotal, alicePlaylists)
	}

	// Internal raw QueryItems (UserID == "") remains unfiltered, and DB admin sees all playlists.
	rawPl, rawTot, err := repo.QueryItems(ctx, ItemFilter{ServerID: "srv", IncludeItemTypes: []string{"Playlist"}})
	if err != nil || rawTot != 3 || len(rawPl) != 3 {
		t.Fatalf("expected raw internal QueryItems(UserID='') to return 3 playlists, got tot=%d err=%v", rawTot, err)
	}
	admPl, admTot, err := repo.QueryItems(ctx, ItemFilter{ServerID: "srv", UserID: admin.ID, IncludeItemTypes: []string{"Playlist"}})
	if err != nil || admTot != 3 || len(admPl) != 3 {
		t.Fatalf("expected admin QueryItems(UserID=admin) to return 3 playlists, got tot=%d err=%v", admTot, err)
	}

	// 2. *WithUserPolicy (IsAdministrator=false) excludes private playlists, while folder-scoped calls include public playlists.
	taxNonAdmin, _, err := repo.ListTaxonomiesWithUserPolicy(ctx, "srv", "genre", "", 0, 50, []string{libA.ID}, bobPol)
	if err != nil {
		t.Fatal(err)
	}
	if len(taxNonAdmin) != 1 || taxNonAdmin[0].Name != "SharedPubGenre" {
		t.Fatalf("expected ListTaxonomiesWithUserPolicy to include SharedPubGenre and exclude SecretPrivGenre, got %+v", taxNonAdmin)
	}

	fvNonAdmin, _, err := repo.ListFilterValuesWithUserPolicy(ctx, "srv", "Tag", "", nil, 0, 50, []string{libA.ID}, bobPol)
	if err != nil {
		t.Fatal(err)
	}
	if len(fvNonAdmin) != 1 || fvNonAdmin[0].Name != "shared-pub-tag" {
		t.Fatalf("expected ListFilterValuesWithUserPolicy to include shared-pub-tag and exclude secret-priv-tag, got %+v", fvNonAdmin)
	}

	qfBob, err := repo.GetQueryFilters(ctx, QueryFiltersFilter{
		AllowedLibraryIDs:    []string{libA.ID},
		PlaylistViewerUserID: bob.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(qfBob.Tags) != 1 || qfBob.Tags[0] != "shared-pub-tag" {
		t.Fatalf("expected GetQueryFilters with AllowedLibraryIDs to include public playlist tag only, got %+v", qfBob.Tags)
	}

	cntNonAdmin, err := repo.GetItemCountsWithPolicy(ctx, []string{libA.ID}, bobPol)
	if err != nil {
		t.Fatal(err)
	}
	// movA (1) + alicePub (1) = 2 items (movB, alicePriv, zeroPriv excluded!)
	if cntNonAdmin.ItemCount != 2 {
		t.Fatalf("expected GetItemCountsWithPolicy non-admin ItemCount=2 (movA + alicePub), got %+v", cntNonAdmin)
	}
	cntAll, err := repo.GetItemCounts(ctx)
	if err != nil || cntAll.ItemCount != 5 {
		t.Fatalf("expected unfiltered GetItemCounts() ItemCount=5, got %+v err=%v", cntAll, err)
	}

	// 3. Zero-library user (AllowedLibraryIDs = []string{}) sees own & public playlists in QueryItems and Resume without leaking movies!
	_, _ = userRepo.UpsertPlaybackProgress(ctx, zeroUser.ID, zeroPriv.ID, 20_000_000, false, nil, nil)
	_, _ = userRepo.UpsertPlaybackProgress(ctx, zeroUser.ID, movA.ID, 20_000_000, false, nil, nil)
	zeroItems, zeroTot, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:          "srv",
		UserID:            zeroUser.ID,
		AllowedLibraryIDs: []string{},
		Recursive:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if zeroTot != 2 || len(zeroItems) != 2 {
		t.Fatalf("expected zero-folder user to see only alicePub + zeroPriv (2 playlists, 0 movies), got tot=%d items=%+v", zeroTot, zeroItems)
	}
	zeroResume, zeroResTot, err := repo.GetResumeItemsWithUserPolicy(ctx, "srv", zeroUser.ID, "", nil, 0, 20, nil, []string{}, zeroPol)
	if err != nil || zeroResTot != 1 || len(zeroResume) != 1 || guid.Normalize(zeroResume[0].Id) != guid.Normalize(zeroPriv.ID) {
		t.Fatalf("expected zero-folder user resume to include only zeroPriv (not movA), got tot=%d items=%+v err=%v", zeroResTot, zeroResume, err)
	}
}

func TestCascadeLibraryRBACSqlBoundsExtrasCollectionNarrowingAndCleanup(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	repo := NewLibraryRepo(st)
	userRepo := NewUserRepo(st)

	libA, _ := repo.CreateLibrary(ctx, "AllowedMovies", "movies", nil)
	libB, _ := repo.CreateLibrary(ctx, "SecretMovies", "movies", nil)

	scopedPol := DefaultUserPolicy(false)
	scopedPol.EnableAllFolders = false
	scopedPol.EnabledFolders = []string{libA.ID}
	scopedPol.BlockUnratedItems = []string{"all"}
	scopedPol.BlockedTags = []string{"blocked-extra"}
	scopedUser := &UserRecord{ID: guid.New(), Name: "scoped_u", Policy: scopedPol}
	_ = userRepo.CreateUser(ctx, scopedUser)

	movAllowed := &ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID,
		Type: "Movie", MediaType: "Video", Name: "Inception", SortName: "inception",
		OfficialRating: "PG-13", ProductionYear: intPtr(2010),
	}
	movSecret := &ItemRecord{
		ID: guid.New(), LibraryID: libB.ID, ParentID: libB.ID,
		Type: "Movie", MediaType: "Video", Name: "Secret Entry", SortName: "secret entry",
		OfficialRating: "PG",
	}
	movUnratedParent := &ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID,
		Type: "Movie", MediaType: "Video", Name: "Unrated Parent", SortName: "unrated parent",
	}
	for _, it := range []*ItemRecord{movAllowed, movSecret, movUnratedParent} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
		_ = repo.ReplaceItemAncestors(ctx, it.ID, []AncestorLink{{AncestorID: it.ID, Depth: 0}, {AncestorID: it.LibraryID, Depth: 1}})
		_ = repo.UpsertSearchFTS(ctx, it.ID, it.Name, "", "", "", "")
	}
	_ = repo.UpsertMediaSourceAndStreams(ctx, movAllowed.ID, MediaSourceRecord{
		ID: guid.New(), ItemID: movAllowed.ID, Name: "4K", Path: "/a/inc.mkv", Container: "mkv",
		Streams: []MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hevc", Width: 3840, Height: 2160, VideoRange: "HDR10"},
		},
	})
	_ = repo.ReplaceItemPeople(ctx, movAllowed.ID, []PersonInput{{Name: "Leonardo DiCaprio", Type: "Actor"}})

	// Extras on movAllowed (rated PG-13):
	// 1. unratedChildTrailer -> inherits PG-13 from movAllowed -> ALLOWED!
	// 2. blockedTagSpecial -> has "blocked-extra" tag -> BLOCKED!
	// 3. secretLibSpecial -> in libB -> BLOCKED!
	// And on movUnratedParent: unratedOrphanTrailer -> parent unrated -> BLOCKED!
	unratedChildTrailer := &ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: movAllowed.ID,
		Type: "Video", MediaType: "Video", Name: "Main Trailer",
		Extra: ItemExtra{ExtraType: "trailer"},
	}
	blockedTagSpecial := &ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: movAllowed.ID,
		Type: "Video", MediaType: "Video", Name: "Blocked Featurette", OfficialRating: "G",
		Extra: ItemExtra{ExtraType: "featurette"},
	}
	secretLibSpecial := &ItemRecord{
		ID: guid.New(), LibraryID: libB.ID, ParentID: movAllowed.ID,
		Type: "Video", MediaType: "Video", Name: "Secret Featurette", OfficialRating: "G",
		Extra: ItemExtra{ExtraType: "behindthescenes"},
	}
	unratedParentTrailer := &ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: movUnratedParent.ID,
		Type: "Video", MediaType: "Video", Name: "Unrated Parent Trailer",
		Extra: ItemExtra{ExtraType: "trailer"},
	}
	for _, ex := range []*ItemRecord{unratedChildTrailer, blockedTagSpecial, secretLibSpecial, unratedParentTrailer} {
		if err := repo.UpsertItem(ctx, ex); err != nil {
			t.Fatal(err)
		}
	}
	_ = repo.ReplaceItemTaxonomies(ctx, blockedTagSpecial.ID, "tag", []string{"blocked-extra"})

	// [M-12] Policy-filtered LocalTrailerCount / SpecialFeatureCount & GetItemCountsForUser unrated child trailer inheritance!
	adminDTO, err := repo.GetItemByID(ctx, "srv", "", movAllowed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if adminDTO.LocalTrailerCount != 1 || adminDTO.SpecialFeatureCount != 2 {
		t.Fatalf("expected unrestricted LocalTrailerCount=1 SpecialFeatureCount=2, got %d / %d", adminDTO.LocalTrailerCount, adminDTO.SpecialFeatureCount)
	}
	scopedDTO, err := repo.GetItemByID(ctx, "srv", scopedUser.ID, movAllowed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scopedDTO.LocalTrailerCount != 1 || scopedDTO.SpecialFeatureCount != 0 {
		t.Fatalf("expected scoped LocalTrailerCount=1 SpecialFeatureCount=0, got %d / %d", scopedDTO.LocalTrailerCount, scopedDTO.SpecialFeatureCount)
	}
	scopedCounts, err := repo.GetItemCountsForUser(ctx, scopedUser.ID, false, []string{libA.ID}, scopedPol)
	if err != nil {
		t.Fatal(err)
	}
	if scopedCounts.TrailerCount != 1 {
		t.Fatalf("expected TrailerCount=1 (unratedChildTrailer under PG-13 parent allowed, unratedParentTrailer blocked), got %d", scopedCounts.TrailerCount)
	}

	// [H-06] Cascade MarkPlayedWithPolicy / MarkUnplayedWithPolicy on BoxSet enforces CanUserAccessLibrary!
	box, err := repo.CreateCollection(ctx, "Mixed Saga", "", []string{movAllowed.ID, movSecret.ID})
	if err != nil {
		t.Fatal(err)
	}
	box.OfficialRating = "G"
	_ = repo.UpsertItem(ctx, box)

	if _, err := repo.MarkPlayedWithPolicy(ctx, scopedUser.ID, box.ID, scopedPol); err != nil {
		t.Fatalf("MarkPlayedWithPolicy box: %v", err)
	}
	udAllowed, _ := repo.GetUserItemData(ctx, scopedUser.ID, movAllowed.ID)
	udSecret, _ := repo.GetUserItemData(ctx, scopedUser.ID, movSecret.ID)
	if !udAllowed.Played || udSecret.Played {
		t.Fatalf("expected movAllowed played=true and movSecret (libB) played=false, got allowed=%v secret=%v", udAllowed.Played, udSecret.Played)
	}
	// Mark movSecret played as admin, then verify MarkUnplayedWithPolicy as scopedUser does NOT touch movSecret!
	_, _ = repo.MarkPlayed(ctx, scopedUser.ID, movSecret.ID)
	if _, err := repo.MarkUnplayedWithPolicy(ctx, scopedUser.ID, box.ID, scopedPol); err != nil {
		t.Fatalf("MarkUnplayedWithPolicy box: %v", err)
	}
	udAllowed, _ = repo.GetUserItemData(ctx, scopedUser.ID, movAllowed.ID)
	udSecret, _ = repo.GetUserItemData(ctx, scopedUser.ID, movSecret.ID)
	if udAllowed.Played || !udSecret.Played {
		t.Fatalf("expected movAllowed unplayed and movSecret untouched (still played), got allowed=%v secret=%v", udAllowed.Played, udSecret.Played)
	}

	// [M-13] GroupItemsIntoCollections=true collapses on poster-wall queries, but bypasses collapsing on narrowing filters!
	_, _ = repo.MarkFavorite(ctx, scopedUser.ID, movAllowed.ID)
	groupedWall, _, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:                  "srv",
		UserID:                    scopedUser.ID,
		ParentID:                  libA.ID,
		Recursive:                 true,
		IncludeItemTypes:          []string{"Movie"},
		GroupItemsIntoCollections: true,
		AllowedLibraryIDs:         []string{libA.ID},
		BlockUnratedItems:         scopedPol.BlockUnratedItems,
	})
	if err != nil || len(groupedWall) != 1 || guid.Normalize(groupedWall[0].Id) != guid.Normalize(box.ID) {
		t.Fatalf("expected poster-wall GroupItemsIntoCollections to collapse movAllowed into box, got %+v err=%v", groupedWall, err)
	}

	tVal := true
	for _, nf := range []struct {
		name   string
		filter ItemFilter
	}{
		{"IsFavorite", ItemFilter{UserID: scopedUser.ID, IsFavorite: &tVal}},
		{"SearchTerm", ItemFilter{SearchTerm: "Inception"}},
		{"Years", ItemFilter{Years: []int{2010}}},
		{"Persons", ItemFilter{Persons: []string{"Leonardo DiCaprio"}}},
		{"VideoCodecs", ItemFilter{VideoCodecs: []string{"hevc"}}},
		{"VideoRanges", ItemFilter{VideoRanges: []string{"HDR"}}},
		{"Is4K", ItemFilter{Is4K: &tVal}},
		{"IDs", ItemFilter{IDs: []string{movAllowed.ID}}},
	} {
		f := nf.filter
		f.ServerID = "srv"
		f.ParentID = libA.ID
		f.Recursive = true
		f.IncludeItemTypes = []string{"Movie"}
		f.GroupItemsIntoCollections = true
		got, _, qErr := repo.QueryItems(ctx, f)
		if qErr != nil || len(got) != 1 || guid.Normalize(got[0].Id) != guid.Normalize(movAllowed.ID) {
			t.Fatalf("narrowing filter %s with GroupItemsIntoCollections=true expected movAllowed directly, got %+v err=%v", nf.name, got, qErr)
		}
	}

	// [M-10] appendVideoRangesSQL caps at 32 clauses and deduplicates aliases; buildOrderBy deduplicates and caps at 16 terms!
	var manyRanges []string
	manyRanges = append(manyRanges, "DOVI", "DOLBYVISION", "HDR10+", "HDR10PLUS")
	for i := 0; i < 60; i++ {
		manyRanges = append(manyRanges, fmt.Sprintf("CUSTOM_RANGE_%d", i))
	}
	vrSQL, vrArgs := appendVideoRangesSQL("i", manyRanges)
	if len(vrArgs) != 30 { // 2 built-in non-arg clauses (DOVI, HDR10+) + 30 custom = 32 total clauses!
		t.Fatalf("expected appendVideoRangesSQL capped at 32 total clauses (30 custom args), got %d args in %q", len(vrArgs), vrSQL)
	}
	dupOrder := buildOrderBy([]string{"SortName", "Name", "SortName", "PremiereDate", "ProductionYear"}, "ASC", false, false)
	if strings.Count(dupOrder, "i.sort_key") != 1 || strings.Count(dupOrder, "i.premiere_date") != 1 {
		t.Fatalf("expected buildOrderBy to deduplicate identical order terms, got %q", dupOrder)
	}
	var hugeSort []string
	for i := 0; i < 50; i++ {
		hugeSort = append(hugeSort, "SortName", "DateCreated", "PremiereDate", "CommunityRating", "CriticRating", "OfficialRating", "PlayCount", "Runtime", "IndexNumber", "DatePlayed", "Random")
	}
	cappedOrder := buildOrderBy(hugeSort, "DESC", false, true)
	topLevelTerms := 1
	parenDepth := 0
	for _, ch := range strings.TrimPrefix(cappedOrder, "ORDER BY ") {
		switch ch {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case ',':
			if parenDepth == 0 {
				topLevelTerms++
			}
		}
	}
	if topLevelTerms > 16 || strings.Count(cappedOrder, "RANDOM()") != 1 {
		t.Fatalf("expected buildOrderBy deduplicated and capped at <=16 terms, got %d in %q", topLevelTerms, cappedOrder)
	}

	// [L-04] deleteItemIDsTx cleans up server_config item_visibility_<id>, and purgeUserScopedStateTx escapes LIKE wildcards!
	delMov := &ItemRecord{ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID, Type: "Movie", Name: "TempVis"}
	_ = repo.UpsertItem(ctx, delMov)
	visKey := "item_visibility_" + guid.Normalize(delMov.ID)
	_ = userRepo.SetServerConfig(ctx, visKey, `{"IsPublic":true}`)
	if err := repo.DeleteItem(ctx, delMov.ID); err != nil {
		t.Fatalf("DeleteItem: %v", err)
	}
	if rawVis, _ := userRepo.GetServerConfig(ctx, visKey); rawVis != "" {
		t.Fatalf("expected %s purged on DeleteItem, still got %q", visKey, rawVis)
	}

	adminKeep := &UserRecord{ID: "adminkeep", Name: "adminkeep", IsAdmin: true, Policy: DefaultUserPolicy(true)}
	wildUser := &UserRecord{ID: "user_1", Name: "wild_user", Policy: DefaultUserPolicy(false)}
	neighborUser := &UserRecord{ID: "userX1", Name: "neighbor_user", Policy: DefaultUserPolicy(false)}
	for _, u := range []*UserRecord{adminKeep, wildUser, neighborUser} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	_ = userRepo.SetServerConfig(ctx, "user_rating:user_1:itemA", "1")
	_ = userRepo.SetServerConfig(ctx, "user_rating:userX1:itemA", "1")
	_ = userRepo.SetServerConfig(ctx, "user_hide_resume:userX1:itemA", "1")
	if err := userRepo.DeleteUserSafe(ctx, wildUser.ID); err != nil {
		t.Fatalf("DeleteUserSafe wildUser: %v", err)
	}
	if got, _ := userRepo.GetServerConfig(ctx, "user_rating:user_1:itemA"); got != "" {
		t.Fatalf("expected deleted user_1 rating key purged, got %q", got)
	}
	if got, _ := userRepo.GetServerConfig(ctx, "user_rating:userX1:itemA"); got != "1" {
		t.Fatalf("LIKE wildcard '_' in user_1 wiped neighbor userX1 rating key! got=%q", got)
	}
	if got, _ := userRepo.GetServerConfig(ctx, "user_hide_resume:userX1:itemA"); got != "1" {
		t.Fatalf("LIKE wildcard '_' in user_1 wiped neighbor userX1 hide_resume key! got=%q", got)
	}
}

