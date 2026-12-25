package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/pkg/guid"
)

func TestCollectionGroupingNarrowingFiltersAndLibraryOptions(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "grouping.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	repo := NewLibraryRepo(store)
	ctx := context.Background()

	// RealtimeMonitorEnabled defaults to true and honors explicit false.
	var nilLib *LibraryRecord
	if !nilLib.RealtimeMonitorEnabled() {
		t.Fatal("expected nil LibraryRecord.RealtimeMonitorEnabled() == true")
	}
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{"/media/movies"})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}
	if !lib.RealtimeMonitorEnabled() {
		t.Fatal("expected RealtimeMonitorEnabled default true")
	}
	lib, err = repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{"EnableRealtimeMonitor": false})
	if err != nil || lib.RealtimeMonitorEnabled() {
		t.Fatalf("expected RealtimeMonitorEnabled false after update, got %v err=%v", lib.RealtimeMonitorEnabled(), err)
	}

	// Seed a BoxSet with 2 member movies.
	m1 := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", IsFolder: false, Name: "Trilogy Part 1", SortName: "trilogy part 1"}
	m2 := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", IsFolder: false, Name: "Trilogy Part 2", SortName: "trilogy part 2"}
	for _, m := range []*ItemRecord{m1, m2} {
		if err := repo.UpsertItem(ctx, m); err != nil {
			t.Fatalf("UpsertItem: %v", err)
		}
	}
	box, err := repo.CreateCollection(ctx, "Trilogy Collection", "", []string{m1.ID, m2.ID})
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}

	// Normal GroupItemsIntoCollections=true collapses member movies into BoxSet.
	grouped, total, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:                  "srv1",
		LibraryID:                 lib.ID,
		Recursive:                 true,
		IncludeItemTypes:          []string{"Movie"},
		GroupItemsIntoCollections: true,
	})
	if err != nil || total != 1 || len(grouped) != 1 || grouped[0].Id != box.ID {
		t.Fatalf("expected 1 BoxSet when grouped, got total=%d items=%+v err=%v", total, grouped, err)
	}

	// IsFolder=false disables collection grouping so leaf movies are returned directly.
	isFolderFalse := false
	leafItems, leafTotal, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:                  "srv1",
		LibraryID:                 lib.ID,
		Recursive:                 true,
		IncludeItemTypes:          []string{"Movie"},
		IsFolder:                  &isFolderFalse,
		GroupItemsIntoCollections: true,
	})
	if err != nil || leafTotal != 2 || len(leafItems) != 2 {
		t.Fatalf("expected 2 movies with IsFolder=false + GroupItemsIntoCollections=true, got total=%d items=%+v err=%v", leafTotal, leafItems, err)
	}

	// ExcludeItemTypes=["boxset"] (case-insensitive) also disables collection grouping.
	exclItems, exclTotal, err := repo.QueryItems(ctx, ItemFilter{
		ServerID:                  "srv1",
		LibraryID:                 lib.ID,
		Recursive:                 true,
		IncludeItemTypes:          []string{"Movie"},
		ExcludeItemTypes:          []string{"boxset"},
		GroupItemsIntoCollections: true,
	})
	if err != nil || exclTotal != 2 || len(exclItems) != 2 {
		t.Fatalf("expected 2 movies with ExcludeItemTypes=[boxset] + GroupItemsIntoCollections=true, got total=%d items=%+v err=%v", exclTotal, exclItems, err)
	}
}

func TestQueryTaxonomiesForUserBeyondFiveThousandRowsAndHidePlayedLatest(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "taxonomies.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	repo := NewLibraryRepo(store)
	ctx := context.Background()

	lib, err := repo.CreateLibrary(ctx, "Cinema", "movies", []string{"/media/cinema"})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}
	y2024 := 2024
	y1999 := 1999
	m1 := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Movie One", SortName: "movie one", ProductionYear: &y2024, DateCreated: 200}
	m2 := &ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Movie Two", SortName: "movie two", ProductionYear: &y1999, DateCreated: 100}
	for _, m := range []*ItemRecord{m1, m2} {
		if err := repo.UpsertItem(ctx, m); err != nil {
			t.Fatalf("UpsertItem: %v", err)
		}
	}

	// Bulk-insert 5,050 people so target person sits past row 5,000 alphabetically.
	tx, err := store.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmtP, err := tx.PrepareContext(ctx, `INSERT INTO people (id, name, sort_name) VALUES (?, ?, ?)`)
	if err != nil {
		t.Fatalf("Prepare people: %v", err)
	}
	stmtIP, err := tx.PrepareContext(ctx, `INSERT INTO item_people (item_id, person_id, role, person_type, sort_order) VALUES (?, ?, '', 'Actor', ?)`)
	if err != nil {
		t.Fatalf("Prepare item_people: %v", err)
	}
	for i := 0; i < 5050; i++ {
		pid := fmt.Sprintf("person%05d", i)
		name := fmt.Sprintf("Actor %05d", i)
		if i == 5049 {
			name = "Zzz Needle Actor"
		}
		if _, err := stmtP.ExecContext(ctx, pid, name, fmt.Sprintf("actor %05d", i)); err != nil {
			t.Fatalf("insert person %d: %v", i, err)
		}
		if _, err := stmtIP.ExecContext(ctx, m1.ID, pid, i); err != nil {
			t.Fatalf("insert item_people %d: %v", i, err)
		}
	}
	_ = stmtP.Close()
	_ = stmtIP.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	adminPol := dto.UserPolicy{IsAdministrator: true, EnableAllFolders: true, EnableLiveTvAccess: true}

	// SearchTerm finds Zzz Needle Actor past rank 5,000 with exact TotalRecordCount=1.
	found, total, err := repo.QueryTaxonomiesForUser(ctx, TaxonomyQuery{
		ServerID:      "srv1",
		Kind:          "Person",
		SearchTerm:    "Needle",
		Limit:         10,
		Policy:        adminPol,
		ViewerIsAdmin: true,
	})
	if err != nil || total != 1 || len(found) != 1 || found[0].Name != "Zzz Needle Actor" {
		t.Fatalf("expected Zzz Needle Actor with total=1, got total=%d items=%+v err=%v", total, found, err)
	}

	// NameStartsWith + Descending sort across full set without truncation.
	descPage, descTotal, err := repo.QueryTaxonomiesForUser(ctx, TaxonomyQuery{
		ServerID:      "srv1",
		Kind:          "Person",
		SortBy:        []string{"SortName"},
		SortOrder:     "Descending",
		Limit:         2,
		Policy:        adminPol,
		ViewerIsAdmin: true,
	})
	if err != nil || descTotal != 5050 || len(descPage) != 2 || descPage[0].Name != "Zzz Needle Actor" {
		t.Fatalf("expected Descending total=5050 starting with Zzz Needle Actor, got total=%d items=%+v err=%v", descTotal, descPage, err)
	}

	// Years SearchTerm, NameStartsWith, Ascending, Random.
	years, yTotal, err := repo.QueryTaxonomiesForUser(ctx, TaxonomyQuery{
		ServerID:       "srv1",
		Kind:           "Years",
		SearchTerm:     "99",
		NameStartsWith: "19",
		SortOrder:      "Ascending",
		Limit:          10,
		Policy:         adminPol,
		ViewerIsAdmin:  true,
	})
	if err != nil || yTotal != 1 || len(years) != 1 || years[0].Name != "1999" {
		t.Fatalf("expected filtered year 1999, got total=%d items=%+v err=%v", yTotal, years, err)
	}
	randYears, ryTotal, err := repo.QueryTaxonomiesForUser(ctx, TaxonomyQuery{
		ServerID:      "srv1",
		Kind:          "Years",
		SortBy:        []string{"Random"},
		Limit:         10,
		Policy:        adminPol,
		ViewerIsAdmin: true,
	})
	if err != nil || ryTotal != 2 || len(randYears) != 2 {
		t.Fatalf("expected 2 random years, got total=%d items=%+v err=%v", ryTotal, randYears, err)
	}

	// Genres SearchTerm + NameStartsWith + Descending.
	if err := repo.ReplaceItemTaxonomies(ctx, m1.ID, "genre", []string{"Sci-Fi", "Action"}); err != nil {
		t.Fatalf("ReplaceItemTaxonomies genre: %v", err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, m1.ID, "studio", []string{"Studio Alpha"}); err != nil {
		t.Fatalf("ReplaceItemTaxonomies studio: %v", err)
	}
	genres, gTotal, err := repo.QueryTaxonomiesForUser(ctx, TaxonomyQuery{
		ServerID:       "srv1",
		Kind:           "Genres",
		SearchTerm:     "fi",
		NameStartsWith: "sci",
		SortOrder:      "Descending",
		Limit:          10,
		Policy:         adminPol,
		ViewerIsAdmin:  true,
	})
	if err != nil || gTotal != 1 || len(genres) != 1 || genres[0].Name != "Sci-Fi" {
		t.Fatalf("expected Sci-Fi genre, got total=%d items=%+v err=%v", gTotal, genres, err)
	}

	// GetLatestItemsWithOptions hidePlayed=true vs false.
	uRepo := NewUserRepo(store)
	user := &UserRecord{ID: guid.New(), Name: "alice", Policy: DefaultUserPolicy(false), Config: DefaultUserConfig()}
	if err := uRepo.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := repo.MarkPlayedWithPolicy(ctx, user.ID, m1.ID, adminPol); err != nil {
		t.Fatalf("MarkPlayed: %v", err)
	}
	latestAll, err := repo.GetLatestItemsWithOptions(ctx, "srv1", user.ID, "", nil, 10, nil, nil, adminPol, false)
	if err != nil || len(latestAll) != 2 {
		t.Fatalf("expected 2 latest items when hidePlayed=false, got %d err=%v", len(latestAll), err)
	}
	latestUnplayed, err := repo.GetLatestItemsWithOptions(ctx, "srv1", user.ID, "", nil, 10, nil, nil, adminPol, true)
	if err != nil || len(latestUnplayed) != 1 || latestUnplayed[0].Id != m2.ID {
		t.Fatalf("expected only unplayed m2 when hidePlayed=true, got %+v err=%v", latestUnplayed, err)
	}
}
