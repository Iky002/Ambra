package server

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type captureSubProvider struct {
	mu      sync.Mutex
	queries []plugins.SubtitleSearchQuery
}

func (p *captureSubProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "test.sub.capture",
		Name:     "CaptureSub",
		Version:  "1.0.0",
		Enabled:  true,
		Priority: 10,
		Kinds:    []plugins.Kind{plugins.KindSubtitle},
	}
}

func (p *captureSubProvider) Configure(_ map[string]any) error { return nil }

func (p *captureSubProvider) SearchSubtitles(_ context.Context, q plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	p.mu.Lock()
	p.queries = append(p.queries, q)
	p.mu.Unlock()
	return []plugins.RemoteSubtitleInfo{
		{ID: "sub-" + q.ItemID + "-" + q.Language, Name: "match.srt", Language: q.Language, Format: "srt"},
	}, nil
}

func (p *captureSubProvider) DownloadSubtitle(_ context.Context, id string) (*plugins.SubtitleDownloadResult, error) {
	return &plugins.SubtitleDownloadResult{
		Language: "zh-CN",
		Format:   "srt",
		Content:  []byte("1\n00:00:01,000 --> 00:00:02,000\nHello " + id + "\n"),
	}, nil
}

func (p *captureSubProvider) snapshot() []plugins.SubtitleSearchQuery {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]plugins.SubtitleSearchQuery, len(p.queries))
	copy(out, p.queries)
	return out
}

func TestAutoDownloadSubtitlesPaginationBeyond100Items(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "autosub_page.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(filepath.Join(tmp, "data"))
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	// Create 105 movies: the first 102 already have zh-CN subtitles, and the last 3 do not.
	var missingIDs = map[string]bool{}
	for i := 0; i < 105; i++ {
		id := guid.New()
		name := fmt.Sprintf("Movie %03d", i)
		rec := &sqlite.ItemRecord{
			ID:        id,
			LibraryID: lib.ID,
			ParentID:  lib.ID,
			Type:      "Movie",
			MediaType: "Video",
			Name:      name,
			SortName:  fmt.Sprintf("movie %03d", i),
			Path:      filepath.Join(tmp, fmt.Sprintf("m%03d.mkv", i)),
		}
		if err := libRepo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
		ms := sqlite.MediaSourceRecord{
			ID:     guid.New(),
			ItemID: id,
			Path:   rec.Path,
		}
		if i < 102 {
			ms.Streams = []sqlite.MediaStreamRecord{
				{MediaSourceID: ms.ID, ItemID: id, StreamIndex: 0, StreamType: "Subtitle", Codec: "srt", Language: "zh-CN", IsExternal: true, Path: rec.Path + ".zh.srt"},
			}
		} else {
			missingIDs[id] = true
		}
		if err := libRepo.UpsertMediaSourceAndStreams(ctx, id, ms); err != nil {
			t.Fatal(err)
		}
	}

	if err := userRepo.SetServerConfig(ctx, "encoding_subtitle_options", `{"DownloadMovieSubtitles":true,"DownloadEpisodeSubtitles":false,"DownloadLanguages":["zh-CN"]}`); err != nil {
		t.Fatal(err)
	}

	prov := &captureSubProvider{}
	reg := plugins.NewRegistry()
	reg.Register(prov)

	if err := runAutoDownloadSubtitles(ctx, store, libRepo, userRepo, reg, cfg, nil); err != nil {
		t.Fatalf("runAutoDownloadSubtitles: %v", err)
	}

	got := prov.snapshot()
	if len(got) != 3 {
		t.Fatalf("expected 3 searches for movies past index 100, got %d", len(got))
	}
	for _, q := range got {
		if !missingIDs[q.ItemID] {
			t.Fatalf("unexpected search for item %q", q.ItemID)
		}
	}
}

func TestAutoDownloadSubtitlesEpisodeSeriesHydrationAndSkipFlags(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "autosub_ep.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(filepath.Join(tmp, "data"))
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)

	lib, err := libRepo.CreateLibrary(ctx, "Shows", "tvshows", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	seriesYear := 2008
	seriesID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:             seriesID,
		LibraryID:      lib.ID,
		ParentID:       lib.ID,
		Type:           "Series",
		MediaType:      "Video",
		IsFolder:       true,
		Name:           "Breaking Bad",
		OriginalTitle:  "Breaking Bad Original",
		SortName:       "breaking bad",
		ProductionYear: &seriesYear,
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{"tmdb": "1396", "imdb": "tt0903747"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	s1, e1, e2, e3 := 1, 1, 2, 3
	// Episode 1: no subtitles, Japanese audio -> should be searched for zh-CN with parent series hydrated.
	ep1ID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:                ep1ID,
		LibraryID:         lib.ID,
		ParentID:          seriesID,
		SeriesID:          seriesID,
		Type:              "Episode",
		MediaType:         "Video",
		Name:              "Pilot",
		SortName:          "01",
		ParentIndexNumber: &s1,
		IndexNumber:       &e1,
		Path:              filepath.Join(tmp, "S01E01.mkv"),
	}); err != nil {
		t.Fatal(err)
	}
	ms1 := sqlite.MediaSourceRecord{
		ID:     guid.New(),
		ItemID: ep1ID,
		Path:   filepath.Join(tmp, "S01E01.mkv"),
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: "", ItemID: ep1ID, StreamIndex: 0, StreamType: "Audio", Codec: "aac", Language: "jpn"},
		},
	}
	ms1.Streams[0].MediaSourceID = ms1.ID
	if err := libRepo.UpsertMediaSourceAndStreams(ctx, ep1ID, ms1); err != nil {
		t.Fatal(err)
	}

	// Episode 2: has an embedded English subtitle -> skipped when SkipIfEmbeddedSubtitlesPresent=true.
	ep2ID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:                ep2ID,
		LibraryID:         lib.ID,
		ParentID:          seriesID,
		SeriesID:          seriesID,
		Type:              "Episode",
		MediaType:         "Video",
		Name:              "Cat's in the Bag",
		SortName:          "02",
		ParentIndexNumber: &s1,
		IndexNumber:       &e2,
		Path:              filepath.Join(tmp, "S01E02.mkv"),
	}); err != nil {
		t.Fatal(err)
	}
	ms2 := sqlite.MediaSourceRecord{
		ID:     guid.New(),
		ItemID: ep2ID,
		Path:   filepath.Join(tmp, "S01E02.mkv"),
		Streams: []sqlite.MediaStreamRecord{
			{ItemID: ep2ID, StreamIndex: 0, StreamType: "Audio", Codec: "aac", Language: "eng"},
			{ItemID: ep2ID, StreamIndex: 1, StreamType: "Subtitle", Codec: "subrip", Language: "eng", IsExternal: false},
		},
	}
	for i := range ms2.Streams {
		ms2.Streams[i].MediaSourceID = ms2.ID
	}
	if err := libRepo.UpsertMediaSourceAndStreams(ctx, ep2ID, ms2); err != nil {
		t.Fatal(err)
	}

	// Episode 3: no subtitles, Chinese audio -> skipped when SkipIfAudioTrackMatches=true for zh-CN.
	ep3ID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:                ep3ID,
		LibraryID:         lib.ID,
		ParentID:          seriesID,
		SeriesID:          seriesID,
		Type:              "Episode",
		MediaType:         "Video",
		Name:              "And the Bag's in the River",
		SortName:          "03",
		ParentIndexNumber: &s1,
		IndexNumber:       &e3,
		Path:              filepath.Join(tmp, "S01E03.mkv"),
	}); err != nil {
		t.Fatal(err)
	}
	ms3 := sqlite.MediaSourceRecord{
		ID:     guid.New(),
		ItemID: ep3ID,
		Path:   filepath.Join(tmp, "S01E03.mkv"),
		Streams: []sqlite.MediaStreamRecord{
			{ItemID: ep3ID, StreamIndex: 0, StreamType: "Audio", Codec: "aac", Language: "chi"},
		},
	}
	ms3.Streams[0].MediaSourceID = ms3.ID
	if err := libRepo.UpsertMediaSourceAndStreams(ctx, ep3ID, ms3); err != nil {
		t.Fatal(err)
	}

	if err := userRepo.SetServerConfig(ctx, "encoding_subtitle_options", `{
		"DownloadMovieSubtitles": false,
		"DownloadEpisodeSubtitles": true,
		"DownloadLanguages": ["zh-CN"],
		"SkipIfEmbeddedSubtitlesPresent": true,
		"SkipIfAudioTrackMatches": true
	}`); err != nil {
		t.Fatal(err)
	}

	prov := &captureSubProvider{}
	reg := plugins.NewRegistry()
	reg.Register(prov)

	if err := runAutoDownloadSubtitles(ctx, store, libRepo, userRepo, reg, cfg, nil); err != nil {
		t.Fatalf("runAutoDownloadSubtitles: %v", err)
	}

	got := prov.snapshot()
	if len(got) != 1 {
		t.Fatalf("expected exactly 1 search (ep1 only; ep2 skipped by embedded sub, ep3 skipped by matching audio), got %d: %+v", len(got), got)
	}
	q := got[0]
	if q.ItemID != ep1ID {
		t.Fatalf("expected search for ep1 %q, got %q", ep1ID, q.ItemID)
	}
	if q.Title != "Breaking Bad" || q.OriginalTitle != "Breaking Bad Original" {
		t.Fatalf("expected parent series Title/OriginalTitle hydrated, got %q / %q", q.Title, q.OriginalTitle)
	}
	if q.ProviderIDs["parent_tmdb"] != "1396" || q.ProviderIDs["parent_imdb"] != "tt0903747" {
		t.Fatalf("expected parent_tmdb=1396 and parent_imdb=tt0903747, got %+v", q.ProviderIDs)
	}
	if q.SeasonNumber != 1 || q.EpisodeNumber != 1 {
		t.Fatalf("expected S1E1, got S%dE%d", q.SeasonNumber, q.EpisodeNumber)
	}
}

func TestPersistAutoDownloadedSubtitle_PopulatesRealMediaSourceAndSkipsEmptyPath(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "autosub_ms.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(filepath.Join(tmp, "data"))
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Movie with real path & container, but NO pre-existing item_media_sources row.
	movieID := guid.New()
	moviePath := filepath.Join(tmp, "NoSourceMovie.mkv")
	movieRec := &sqlite.ItemRecord{
		ID:        movieID,
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "NoSourceMovie",
		SortName:  "nosourcemovie",
		Path:      moviePath,
		Container: "mkv",
	}
	if err := libRepo.UpsertItem(ctx, movieRec); err != nil {
		t.Fatal(err)
	}

	// 2. Movie with EMPTY path and NO pre-existing item_media_sources row -> must be skipped!
	emptyPathID := guid.New()
	emptyPathRec := &sqlite.ItemRecord{
		ID:        emptyPathID,
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "PhantomMovie",
		SortName:  "phantommovie",
		Path:      "",
		Container: "",
	}
	if err := libRepo.UpsertItem(ctx, emptyPathRec); err != nil {
		t.Fatal(err)
	}

	if err := userRepo.SetServerConfig(ctx, "encoding_subtitle_options", `{"DownloadMovieSubtitles":true,"DownloadEpisodeSubtitles":false,"DownloadLanguages":["zh-CN"]}`); err != nil {
		t.Fatal(err)
	}
	prov := &captureSubProvider{}
	reg := plugins.NewRegistry()
	reg.Register(prov)

	if err := runAutoDownloadSubtitles(ctx, store, libRepo, userRepo, reg, cfg, nil); err != nil {
		t.Fatalf("runAutoDownloadSubtitles: %v", err)
	}

	// Verify real-path movie created a valid item_media_sources row with rec.Path and rec.Container
	sources, err := libRepo.GetMediaSourcesByItemID(ctx, movieID)
	if err != nil {
		t.Fatalf("GetMediaSourcesByItemID(movie): %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("expected 1 media source for movie with real path, got %d", len(sources))
	}
	if sources[0].Path != moviePath || sources[0].Container != "mkv" {
		t.Fatalf("expected populated path=%q container=%q, got path=%q container=%q", moviePath, "mkv", sources[0].Path, sources[0].Container)
	}
	if len(sources[0].Streams) != 1 || sources[0].Streams[0].StreamType != "Subtitle" {
		t.Fatalf("expected 1 subtitle stream attached to media source, got %+v", sources[0].Streams)
	}

	// Verify empty-path movie was skipped (neither searched nor inserted phantom media source)
	gotQueries := prov.snapshot()
	if len(gotQueries) != 1 || gotQueries[0].ItemID != movieID {
		t.Fatalf("expected only real-path movie searched, got %+v", gotQueries)
	}

	// Direct call to persistAutoDownloadedSubtitle with empty rec.Path must also skip without inserting phantom rows
	if resolvedID, err := persistAutoDownloadedSubtitle(ctx, store, cfg, emptyPathRec, "", "zh-CN", "srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n")); err != nil || resolvedID != "" {
		t.Fatalf("direct persistAutoDownloadedSubtitle on empty path returned id=%q err=%v", resolvedID, err)
	}
	var msCount, streamCount int
	if err := store.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_sources WHERE item_id = ?`, emptyPathID).Scan(&msCount); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_streams WHERE item_id = ?`, emptyPathID).Scan(&streamCount); err != nil {
		t.Fatal(err)
	}
	if msCount != 0 || streamCount != 0 {
		t.Fatalf("expected 0 phantom media sources/streams for empty-path item, got ms=%d streams=%d", msCount, streamCount)
	}

	// Verify persistAutoDownloadedSubtitle returns an existing non-itemID media source ID so subsequent languages reuse it without FK errors
	altMovieID := guid.New()
	altMSID := "ms-external-" + guid.New()
	altRec := &sqlite.ItemRecord{
		ID: altMovieID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Alt MS Movie", Path: moviePath, Container: "mkv",
	}
	if err := libRepo.UpsertItem(ctx, altRec); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Writer.ExecContext(ctx,
		`INSERT INTO item_media_sources (id, item_id, name, path, protocol, container) VALUES (?, ?, 'Alt', ?, 'File', 'mkv')`,
		altMSID, altMovieID, moviePath,
	); err != nil {
		t.Fatal(err)
	}
	resolvedID, err := persistAutoDownloadedSubtitle(ctx, store, cfg, altRec, "", "en", "srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"))
	if err != nil {
		t.Fatalf("persistAutoDownloadedSubtitle(existing alt ms): %v", err)
	}
	if resolvedID != altMSID {
		t.Fatalf("expected resolvedMSID=%q, got %q", altMSID, resolvedID)
	}
	if resolvedID2, err := persistAutoDownloadedSubtitle(ctx, store, cfg, altRec, resolvedID, "zh-CN", "srt", []byte("1\n00:00:01,000 --> 00:00:02,000\n你好\n")); err != nil || resolvedID2 != altMSID {
		t.Fatalf("second language persist failed: id=%q err=%v", resolvedID2, err)
	}
}

type selectiveSubProvider struct {
	mu          sync.Mutex
	queries     []plugins.SubtitleSearchQuery
	matchIDs    map[string]bool
	downloadLng string
}

func (p *selectiveSubProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "test.sub.selective",
		Name:     "SelectiveSub",
		Version:  "1.0.0",
		Enabled:  true,
		Priority: 10,
		Kinds:    []plugins.Kind{plugins.KindSubtitle},
	}
}

func (p *selectiveSubProvider) Configure(_ map[string]any) error { return nil }

func (p *selectiveSubProvider) SearchSubtitles(_ context.Context, q plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	p.mu.Lock()
	p.queries = append(p.queries, q)
	matched := p.matchIDs[q.ItemID]
	p.mu.Unlock()
	if !matched {
		return nil, nil
	}
	return []plugins.RemoteSubtitleInfo{
		{ID: "sub-" + q.ItemID + "-" + q.Language, Name: "match.srt", Language: q.Language, Format: "srt"},
	}, nil
}

func (p *selectiveSubProvider) DownloadSubtitle(_ context.Context, id string) (*plugins.SubtitleDownloadResult, error) {
	return &plugins.SubtitleDownloadResult{
		Language: p.downloadLng,
		Format:   "srt",
		Content:  []byte("1\n00:00:01,000 --> 00:00:02,000\nLine " + id + "\n"),
	}, nil
}

func (p *selectiveSubProvider) reset() []plugins.SubtitleSearchQuery {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := append([]plugins.SubtitleSearchQuery(nil), p.queries...)
	p.queries = nil
	return out
}

func TestAutoDownloadSubtitlesAttemptCooldownPreventsStarvation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "autosub_cooldown.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(filepath.Join(tmp, "data"))
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	// Seed 105 movies without subtitles. First 100 won't match; last 5 will match.
	matchIDs := make(map[string]bool)
	var firstID string
	for i := 0; i < 105; i++ {
		id := guid.New()
		if i == 0 {
			firstID = id
		}
		rec := &sqlite.ItemRecord{
			ID:        id,
			LibraryID: lib.ID,
			ParentID:  lib.ID,
			Type:      "Movie",
			MediaType: "Video",
			Name:      fmt.Sprintf("Movie %03d", i),
			SortName:  fmt.Sprintf("movie %03d", i),
			Path:      filepath.Join(tmp, fmt.Sprintf("m%03d.mkv", i)),
		}
		if err := libRepo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if i >= 100 {
			matchIDs[id] = true
		}
	}

	if err := userRepo.SetServerConfig(ctx, "encoding_subtitle_options", `{"DownloadMovieSubtitles":true,"DownloadEpisodeSubtitles":false,"DownloadLanguages":["fr-FR"]}`); err != nil {
		t.Fatal(err)
	}

	// Pre-seed a stale (>24h) entry to verify pruning.
	if err := userRepo.SetServerConfig(ctx, autoSubtitleAttemptedKey, fmt.Sprintf(`{"stale-id":1000,"%s":1000}`, firstID)); err != nil {
		t.Fatal(err)
	}

	prov := &selectiveSubProvider{matchIDs: matchIDs, downloadLng: "und"}
	reg := plugins.NewRegistry()
	reg.Register(prov)

	// Run 1 hits the 100-item budget on the first 100 unmatched items (including pruned firstID).
	if err := runAutoDownloadSubtitles(ctx, store, libRepo, userRepo, reg, cfg, nil); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	run1 := prov.reset()
	if len(run1) != maxAutoSubtitleItemsPerRun {
		t.Fatalf("run 1 expected %d searches, got %d", maxAutoSubtitleItemsPerRun, len(run1))
	}

	// Run 2 skips the 100 cooled-down items and reaches the remaining 5 items!
	if err := runAutoDownloadSubtitles(ctx, store, libRepo, userRepo, reg, cfg, nil); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	run2 := prov.reset()
	if len(run2) != 5 {
		t.Fatalf("run 2 expected 5 remaining items searched, got %d", len(run2))
	}
	for _, q := range run2 {
		if !matchIDs[q.ItemID] {
			t.Fatalf("run 2 searched unexpected item %q", q.ItemID)
		}
		// Verify provider returning "und" fell back to requested language "fr-fr".
		sources, err := libRepo.GetMediaSourcesByItemID(ctx, q.ItemID)
		if err != nil || len(sources) == 0 || len(sources[0].Streams) != 1 {
			t.Fatalf("expected 1 persisted subtitle stream for %q, got sources=%+v err=%v", q.ItemID, sources, err)
		}
		if gotLang := normalizeAutoLangGroup(sources[0].Streams[0].Language); gotLang != "fr" {
			t.Fatalf("expected und fallback to requested fr-FR (normalized fr), got %q", sources[0].Streams[0].Language)
		}
	}
}

func TestPersistAutoDownloadedSubtitleDeduplicatesStreams(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "autosub_dedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(filepath.Join(tmp, "data"))
	libRepo := sqlite.NewLibraryRepo(store)
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	movieID := guid.New()
	rec := &sqlite.ItemRecord{
		ID:        movieID,
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Dedup Movie",
		Path:      filepath.Join(tmp, "dedup.mkv"),
		Container: "mkv",
	}
	if err := libRepo.UpsertItem(ctx, rec); err != nil {
		t.Fatal(err)
	}

	msID1, err := persistAutoDownloadedSubtitle(ctx, store, cfg, rec, "", "es-mx", "srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nv1\n"))
	if err != nil {
		t.Fatalf("first persist: %v", err)
	}
	msID2, err := persistAutoDownloadedSubtitle(ctx, store, cfg, rec, msID1, "es-mx", "srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nv2\n"))
	if err != nil {
		t.Fatalf("second persist: %v", err)
	}
	if msID1 != msID2 {
		t.Fatalf("expected same mediaSourceID, got %q vs %q", msID1, msID2)
	}

	var count int
	if err := store.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_streams WHERE item_id = ?`, movieID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected deduplicated stream count=1, got %d", count)
	}
}

func TestNormalizeAutoLangGroupSubtagsAndISO6392(t *testing.T) {
	cases := map[string]string{
		"":      "",
		"pt-BR": "pt",
		"fr-fr": "fr",
		"es_MX": "es",
		"zh-TW": "zh",
		"fra":   "fr",
		"fre":   "fr",
		"deu":   "de",
		"ger":   "de",
		"spa":   "es",
		"por":   "pt",
		"ita":   "it",
		"rus":   "ru",
		"ara":   "ar",
		"hin":   "hi",
		"tha":   "th",
		"vie":   "vi",
		"ind":   "id",
		"nld":   "nl",
		"dut":   "nl",
		"pol":   "pl",
		"tur":   "tr",
		"swe":   "sv",
		"nor":   "no",
		"nob":   "no",
		"nno":   "no",
		"dan":   "da",
		"fin":   "fi",
		"ces":   "cs",
		"cze":   "cs",
		"hun":   "hu",
		"ron":   "ro",
		"rum":   "ro",
		"ukr":   "uk",
		"ell":   "el",
		"gre":   "el",
		"heb":   "he",
		"msa":   "ms",
		"may":   "ms",
	}
	for in, want := range cases {
		if got := normalizeAutoLangGroup(in); got != want {
			t.Errorf("normalizeAutoLangGroup(%q) = %q, want %q", in, got, want)
		}
	}
	if hasSubtitleForLang([]sqlite.MediaStreamRecord{{Language: ""}}, "") {
		t.Fatal("expected empty target lang to never match")
	}
	if !hasSubtitleForLang([]sqlite.MediaStreamRecord{{Language: "fre"}}, "fr-FR") {
		t.Fatal("expected ISO-639-2/B 'fre' subtitle to satisfy 'fr-FR'")
	}
	if !hasAudioForLang([]sqlite.MediaStreamRecord{{Language: "ger"}}, "de-DE") {
		t.Fatal("expected ISO-639-2/B 'ger' audio to match 'de-DE'")
	}
}

