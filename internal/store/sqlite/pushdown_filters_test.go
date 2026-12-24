package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/guid"
)

func TestQueryAndCountItems_YearDateCreatedAndMixedMediaPushdown(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "pushdown.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := NewLibraryRepo(st)
	lib, err := repo.CreateLibrary(ctx, "Mixed", "mixed", []string{"/media"})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Unix()
	y1995, y2010, y2022, y2025 := 1995, 2010, 2022, 2025

	items := []*ItemRecord{
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Classic 1995", SortName: "classic 1995", ProductionYear: &y1995},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Drama 2010", SortName: "drama 2010", ProductionYear: &y2010},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Episode", MediaType: "Video", Name: "Ep 2022", SortName: "ep 2022", ProductionYear: &y2022},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Book", MediaType: "Book", Name: "Book 2025", SortName: "book 2025", ProductionYear: &y2025},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Photo", MediaType: "Photo", Name: "Photo NoYear", SortName: "photo noyear"},
	}
	for _, rec := range items {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	// Backdate first two items by 30 days so MinDateCreated distinguishes recent vs old.
	oldTS := now - 30*86400
	if _, err := st.Writer.ExecContext(ctx, `UPDATE items SET date_created = ? WHERE id IN (?, ?)`, oldTS, items[0].ID, items[1].ID); err != nil {
		t.Fatal(err)
	}

	// Warm unfiltered count cache first to ensure new filters never collide with countCache.
	allCount, err := repo.CountItems(ctx, ItemFilter{LibraryID: lib.ID})
	if err != nil || allCount != 5 {
		t.Fatalf("CountItems unfiltered = %d err=%v, want 5", allCount, err)
	}

	// 1. MinYear + MaxYear excludes NULL years and out-of-range years.
	yearFilter := ItemFilter{LibraryID: lib.ID, MinYear: 2010, MaxYear: 2022}
	yrCount, err := repo.CountItems(ctx, yearFilter)
	if err != nil || yrCount != 2 {
		t.Fatalf("CountItems(2010..2022) = %d err=%v, want 2", yrCount, err)
	}
	yrItems, yrTotal, err := repo.QueryItems(ctx, yearFilter)
	if err != nil || yrTotal != 2 || len(yrItems) != 2 {
		t.Fatalf("QueryItems(2010..2022) len=%d total=%d err=%v, want 2", len(yrItems), yrTotal, err)
	}

	// 2. MinDateCreated filters by date_created >= cutoff.
	cutoff := now - 7*86400
	recentFilter := ItemFilter{LibraryID: lib.ID, MinDateCreated: &cutoff}
	recCount, err := repo.CountItems(ctx, recentFilter)
	if err != nil || recCount != 3 {
		t.Fatalf("CountItems(MinDateCreated) = %d err=%v, want 3", recCount, err)
	}

	// 3. MediaOrItemTypes matches either media_type or type case-insensitively.
	mixedFilter := ItemFilter{LibraryID: lib.ID, MediaOrItemTypes: []string{"Movie", "Book"}}
	mixCount, err := repo.CountItems(ctx, mixedFilter)
	if err != nil || mixCount != 3 {
		t.Fatalf("CountItems(MediaOrItemTypes=[Movie,Book]) = %d err=%v, want 3", mixCount, err)
	}
	mixVideoBook := ItemFilter{LibraryID: lib.ID, MediaOrItemTypes: []string{"Video", "Photo"}}
	vbCount, err := repo.CountItems(ctx, mixVideoBook)
	if err != nil || vbCount != 4 {
		t.Fatalf("CountItems(MediaOrItemTypes=[Video,Photo]) = %d err=%v, want 4", vbCount, err)
	}
}
