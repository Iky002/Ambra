package scanner

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestRescanAndRefreshPreserveCachedDownloadedSubtitles(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "subcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(filepath.Join(tmp, "data"))
	repo := sqlite.NewLibraryRepo(store)
	sc := New(repo, plugins.NewRegistry(), nil, cfg)

	mediaDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	moviePath := filepath.Join(mediaDir, "Arrival (2016).mkv")
	if err := os.WriteFile(moviePath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ScanLibrary(ctx, lib.ID); err != nil {
		t.Fatal(err)
	}
	rec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, moviePath)
	if err != nil || rec == nil {
		t.Fatalf("FindItemByMediaSourcePath: rec=%v err=%v", rec, err)
	}

	// Simulate an auto-downloaded subtitle persisted under <SubtitleCacheDir>/downloaded/<itemID>/.
	dlDir := filepath.Join(cfg.SubtitleCacheDir(), "downloaded", rec.ID)
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cachedSubPath := filepath.Join(dlDir, rec.ID+".zh-cn.srt")
	if err := os.WriteFile(cachedSubPath, []byte("1\n00:00:01,000 --> 00:00:02,000\n你好\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Also attach a subtitle stream directly under SubtitleCacheDir (outside downloaded/).
	extraCacheSub := filepath.Join(cfg.SubtitleCacheDir(), "manual.en.srt")
	if err := os.WriteFile(extraCacheSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sources, err := repo.GetMediaSourcesByItemID(ctx, rec.ID)
	if err != nil || len(sources) == 0 {
		t.Fatalf("GetMediaSourcesByItemID: %v", err)
	}
	src := sources[0]
	src.Streams = append(src.Streams, sqlite.MediaStreamRecord{
		MediaSourceID: src.ID,
		ItemID:        rec.ID,
		StreamIndex:   10,
		StreamType:    "Subtitle",
		Codec:         "srt",
		Language:      "eng",
		IsExternal:    true,
		Path:          extraCacheSub,
	})
	if err := repo.UpsertMediaSourceAndStreams(ctx, rec.ID, src); err != nil {
		t.Fatal(err)
	}

	// Trigger rescanItemExternalSubtitles (called by RefreshItem and companion watcher).
	if _, err := sc.rescanItemExternalSubtitles(ctx, lib, rec); err != nil {
		t.Fatalf("rescanItemExternalSubtitles: %v", err)
	}

	after, err := repo.GetMediaSourcesByItemID(ctx, rec.ID)
	if err != nil || len(after) == 0 {
		t.Fatalf("GetMediaSourcesByItemID after rescan: %v", err)
	}
	foundDownloaded := false
	foundExtraCache := false
	for _, st := range after[0].Streams {
		if !st.IsExternal {
			continue
		}
		if filepath.Clean(st.Path) == filepath.Clean(cachedSubPath) {
			foundDownloaded = true
		}
		if filepath.Clean(st.Path) == filepath.Clean(extraCacheSub) {
			foundExtraCache = true
		}
	}
	if !foundDownloaded {
		t.Fatalf("expected downloaded cached subtitle %q preserved/discovered, got streams=%+v", cachedSubPath, after[0].Streams)
	}
	if !foundExtraCache {
		t.Fatalf("expected existing SubtitleCacheDir stream %q preserved, got streams=%+v", extraCacheSub, after[0].Streams)
	}

	// buildMediaSourceInRoot should also discover <SubtitleCacheDir>/downloaded/<itemID>/ subtitles.
	rebuilt := sc.buildMediaSourceInRoot(mediaDir, rec, moviePath, 5, 100, false, "mkv", nil)
	foundInRebuilt := false
	for _, st := range rebuilt.Streams {
		if st.IsExternal && filepath.Clean(st.Path) == filepath.Clean(cachedSubPath) {
			foundInRebuilt = true
		}
	}
	if !foundInRebuilt {
		t.Fatalf("expected buildMediaSourceInRoot to include downloaded cached subtitle, got %+v", rebuilt.Streams)
	}
}

func TestBuildMediaSourceSkipsSyntheticVideoAndSubtitlesForBookAndPhoto(t *testing.T) {
	tmp := t.TempDir()
	bookPath := filepath.Join(tmp, "Guide.epub")
	photoPath := filepath.Join(tmp, "IMG_001.jpg")
	if err := os.WriteFile(bookPath, []byte("epub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(photoPath, []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Companion .srt files next to book/photo must be ignored.
	if err := os.WriteFile(filepath.Join(tmp, "Guide.en.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "IMG_001.en.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nx\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sc := New(nil, plugins.NewRegistry(), nil, config.Default(tmp))

	bookMS := sc.buildMediaSourceInRoot(tmp, &sqlite.ItemRecord{
		ID:        guid.New(),
		Type:      "Book",
		MediaType: "Book",
		Name:      "Guide",
	}, bookPath, 4, 1, false, "epub", nil)
	if len(bookMS.Streams) != 0 {
		t.Fatalf("expected 0 streams for Book media source, got %+v", bookMS.Streams)
	}

	photoMS := sc.buildMediaSourceInRoot(tmp, &sqlite.ItemRecord{
		ID:        guid.New(),
		Type:      "Photo",
		MediaType: "Photo",
		Name:      "IMG_001",
	}, photoPath, 3, 1, false, "jpg", nil)
	if len(photoMS.Streams) != 0 {
		t.Fatalf("expected 0 streams for Photo media source, got %+v", photoMS.Streams)
	}
}

type ambiguousOnlineProvider struct {
	results    map[string]*plugins.MetadataResult
	candidates map[string][]plugins.MetadataResult
}

func (p *ambiguousOnlineProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "test.online.candidates",
		Name:     "TestOnline",
		Version:  "1.0.0",
		Enabled:  true,
		Priority: 10,
		Kinds:    []plugins.Kind{plugins.KindMetadata},
	}
}

func (p *ambiguousOnlineProvider) Configure(_ map[string]any) error { return nil }

func (p *ambiguousOnlineProvider) FetchMetadata(_ context.Context, q plugins.MediaQuery) (*plugins.MetadataResult, error) {
	return p.results[q.Title], nil
}

func (p *ambiguousOnlineProvider) SearchCandidates(_ context.Context, _, query string, _ int, _ string) ([]plugins.MetadataResult, error) {
	return p.candidates[query], nil
}

func TestLowConfidenceMatchCallbackInvokedForAmbiguousMatches(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "lowconf.db"))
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
			"Inception": {
				Name:        "Inception",
				Year:        2010,
				ProviderIDs: map[string]string{"tmdb": "27205"},
			},
		},
		candidates: map[string][]plugins.MetadataResult{
			"Dune": {
				{Name: "Dune", Year: 2021, ProviderIDs: map[string]string{"tmdb": "438631"}},
				{Name: "Dune", Year: 1984, ProviderIDs: map[string]string{"tmdb": "841"}},
			},
			"Inception": {
				{Name: "Inception", Year: 2010, ProviderIDs: map[string]string{"tmdb": "27205"}},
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
	dunePath := filepath.Join(libDir, "Dune.mkv")
	incPath := filepath.Join(libDir, "Inception (2010).mkv")
	if err := os.WriteFile(dunePath, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(incPath, []byte("v2"), 0o644); err != nil {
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
	defer mu.Unlock()
	if len(recorded) != 1 {
		t.Fatalf("expected exactly 1 low-confidence/ambiguous match callback (for Dune), got %d: %+v", len(recorded), recorded)
	}
	if recorded[0].ItemType != "Movie" || len(recorded[0].Candidates) != 2 {
		t.Fatalf("unexpected LowConfidenceMatch payload: %+v", recorded[0])
	}
}

func TestLowConfidenceCandidateSortingAndOfflineGuard(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "sort_offline.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Provider returns candidates intentionally unsorted (low confidence first, exact match second).
	prov := &ambiguousOnlineProvider{
		candidates: map[string][]plugins.MetadataResult{
			"Arrival": {
				{Name: "Completely Different", Year: 1990, ProviderIDs: map[string]string{"tmdb": "1"}},
				{Name: "Arrival", Year: 2016, ProviderIDs: map[string]string{"tmdb": "329865"}},
			},
			"Solaris": {
				{Name: "Unrelated Film", Year: 1950, ProviderIDs: map[string]string{"tmdb": "2"}},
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

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unsorted [0.35, 0.95] with high-confidence onlineMeta -> NOT ambiguous -> must NOT enqueue.
	sc.notifyLowConfidenceIfNeeded(ctx, lib, enrichTask{
		ItemID:   "m-arrival",
		ItemType: "Movie",
		Query:    plugins.MediaQuery{ItemType: "Movie", Title: "Arrival", Year: 2016},
	}, &sqlite.ItemRecord{ID: "m-arrival", Type: "Movie", Name: "Arrival"}, &plugins.MetadataResult{
		Name: "Arrival", Year: 2016, ProviderIDs: map[string]string{"tmdb": "329865"},
	})
	mu.Lock()
	if len(recorded) != 0 {
		t.Fatalf("expected unsorted [low, high] NOT to trigger false ambiguity, got %+v", recorded)
	}
	mu.Unlock()

	// 2. Unsorted [0.35, 0.95, 0.95] -> sorted descending so top-2 are compared and ambiguity IS detected.
	sc.notifyLowConfidenceIfNeeded(ctx, lib, enrichTask{
		ItemID:   "m-solaris",
		ItemType: "Movie",
		Query:    plugins.MediaQuery{ItemType: "Movie", Title: "Solaris"},
	}, &sqlite.ItemRecord{ID: "m-solaris", Type: "Movie", Name: "Solaris"}, &plugins.MetadataResult{
		Name: "Solaris", Year: 2002, ProviderIDs: map[string]string{"tmdb": "2103"},
	})
	mu.Lock()
	if len(recorded) != 1 {
		t.Fatalf("expected ambiguous match for Solaris after sorting, got %d: %+v", len(recorded), recorded)
	}
	cands := recorded[0].Candidates
	if len(cands) != 3 || cands[0].Confidence < cands[1].Confidence || cands[1].Confidence < cands[2].Confidence {
		t.Fatalf("expected candidates sorted descending by Confidence, got %+v", cands)
	}
	recorded = nil
	mu.Unlock()

	// 3. Offline / unconfigured (onlineMeta == nil and 0 candidates) -> returns early without enqueuing.
	sc.notifyLowConfidenceIfNeeded(ctx, lib, enrichTask{
		ItemID:   "m-offline",
		ItemType: "Movie",
		Query:    plugins.MediaQuery{ItemType: "Movie", Title: "NoMatchesOffline"},
	}, &sqlite.ItemRecord{ID: "m-offline", Type: "Movie", Name: "NoMatchesOffline"}, nil)
	mu.Lock()
	if len(recorded) != 0 {
		t.Fatalf("expected offline/zero-candidate item NOT to be enqueued, got %+v", recorded)
	}
	mu.Unlock()
}

