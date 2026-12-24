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
