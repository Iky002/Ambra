package scanner

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestFetchLibraryMetadataFiltered_DoesNotMutateCallerProviderIDs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "provider_ids_isolation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	prov := &ambiguousOnlineProvider{
		results: map[string]*plugins.MetadataResult{
			"Dune": {
				Name:        "Dune",
				Year:        2021,
				ProviderIDs: map[string]string{"tmdb": "438631", "imdb": "tt1160419"},
			},
		},
	}
	reg := plugins.NewRegistry()
	reg.Register(prov)
	cfg := config.Default(filepath.Join(tmp, "data"))
	repo := sqlite.NewLibraryRepo(store)
	sc := New(repo, reg, nil, cfg)
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pre-existing non-TMDB map (e.g. Douban) must not be mutated in-place.
	doubanIDs := map[string]string{"Douban": "123456"}
	meta := sc.fetchLibraryMetadataFiltered(ctx, lib, plugins.MediaQuery{
		ItemType:    "Movie",
		Title:       "Dune",
		ProviderIDs: doubanIDs,
	}, false)
	if meta == nil || meta.ProviderIDs["tmdb"] != "438631" {
		t.Fatalf("expected online metadata with tmdb=438631, got %+v", meta)
	}
	if len(doubanIDs) != 1 || doubanIDs["Douban"] != "123456" || doubanIDs["tmdb"] != "" {
		t.Fatalf("caller ProviderIDs map was mutated in-place: %+v", doubanIDs)
	}

	// 2. Non-nil empty map must also remain empty after fetchLibraryMetadataFiltered.
	emptyIDs := map[string]string{}
	meta2 := sc.fetchLibraryMetadataFiltered(ctx, lib, plugins.MediaQuery{
		ItemType:    "Movie",
		Title:       "Dune",
		ProviderIDs: emptyIDs,
	}, false)
	if meta2 == nil || meta2.ProviderIDs["tmdb"] != "438631" {
		t.Fatalf("expected online metadata with tmdb=438631, got %+v", meta2)
	}
	if len(emptyIDs) != 0 {
		t.Fatalf("caller non-nil empty ProviderIDs map was mutated in-place: %+v", emptyIDs)
	}
}

func TestLowConfidenceMatchTriggeredWithPreExistingNonTMDBProviderID(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "lowconf_douban.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	prov := &ambiguousOnlineProvider{
		results: map[string]*plugins.MetadataResult{
			"Dune": {
				Name:        "Dune",
				Year:        2021,
				ProviderIDs: map[string]string{"tmdb": "438631"},
			},
			"Solaris": {
				Name:        "Solaris",
				Year:        1972,
				ProviderIDs: map[string]string{"tmdb": "593"},
			},
		},
		candidates: map[string][]plugins.MetadataResult{
			"Dune": {
				{Name: "Dune", Year: 2021, ProviderIDs: map[string]string{"tmdb": "438631"}},
				{Name: "Dune", Year: 1984, ProviderIDs: map[string]string{"tmdb": "841"}},
			},
			"Solaris": {
				{Name: "Solaris", Year: 1972, ProviderIDs: map[string]string{"tmdb": "593"}},
				{Name: "Solaris", Year: 2002, ProviderIDs: map[string]string{"tmdb": "2103"}},
			},
		},
	}

	reg := plugins.NewRegistry()
	reg.Register(prov)
	cfg := config.Default(filepath.Join(tmp, "data"))
	repo := sqlite.NewLibraryRepo(store)
	sc := New(repo, reg, nil, cfg)

	var mu sync.Mutex
	var recorded []LowConfidenceMatch
	sc.SetOnLowConfidenceMatch(func(_ context.Context, match LowConfidenceMatch) {
		mu.Lock()
		recorded = append(recorded, match)
		mu.Unlock()
	})

	libDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing non-TMDB provider ID in filename (Douban) causes rec.Extra.ProviderIDs to be non-empty.
	dunePath := filepath.Join(libDir, "Dune [douban-3001114].mkv")
	if err := os.WriteFile(dunePath, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ScanLibrary(ctx, lib.ID); err != nil {
		t.Fatal(err)
	}
	sc.WaitIdle(ctx)

	mu.Lock()
	if len(recorded) != 1 {
		mu.Unlock()
		t.Fatalf("expected onLowConfidenceMatch invoked for Dune with pre-existing Douban ID, got %d: %+v", len(recorded), recorded)
	}
	if recorded[0].ItemType != "Movie" || len(recorded[0].Candidates) != 2 {
		mu.Unlock()
		t.Fatalf("unexpected LowConfidenceMatch payload: %+v", recorded[0])
	}
	recorded = nil
	mu.Unlock()

	// Also verify enrichItemWithProgress with a non-nil empty Query.ProviderIDs still triggers onLowConfidenceMatch.
	rec := &sqlite.ItemRecord{
		ID:        "movieemptymap",
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Solaris",
		Extra:     sqlite.ItemExtra{ProviderIDs: map[string]string{}},
	}
	if err := repo.UpsertItem(ctx, rec); err != nil {
		t.Fatal(err)
	}
	taskQueryMap := map[string]string{}
	sc.enrichItemWithProgress(ctx, enrichTask{
		ItemID:         rec.ID,
		LibraryID:      lib.ID,
		ItemType:       "Movie",
		NeedOnlineMeta: true,
		Query: plugins.MediaQuery{
			ItemType:    "Movie",
			Title:       "Solaris",
			ProviderIDs: taskQueryMap,
		},
	}, false)
	if len(taskQueryMap) != 0 {
		t.Fatalf("enrichItemWithProgress mutated caller task.Query.ProviderIDs: %+v", taskQueryMap)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 1 || recorded[0].ItemID != rec.ID {
		t.Fatalf("expected onLowConfidenceMatch for non-nil empty ProviderIDs map, got %+v", recorded)
	}
}
