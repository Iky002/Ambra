package scanner

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type egRecordingProvider struct {
	queries []plugins.MediaQuery
}

func (p *egRecordingProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "test.tmdb.eg",
		Name:     "TestTMDBEG",
		Version:  "1.0.0",
		Enabled:  true,
		Priority: 10,
		Kinds:    []plugins.Kind{plugins.KindMetadata},
	}
}
func (p *egRecordingProvider) Configure(map[string]any) error { return nil }
func (p *egRecordingProvider) FetchMetadata(_ context.Context, q plugins.MediaQuery) (*plugins.MetadataResult, error) {
	p.queries = append(p.queries, q)
	if q.ItemType == "Season" {
		return &plugins.MetadataResult{Name: "East Blue Arc"}, nil
	}
	if q.ItemType == "Episode" {
		return &plugins.MetadataResult{Name: "Arc Episode 1"}, nil
	}
	return nil, nil
}

func TestEpisodeGroupPropagation_RefreshAndSeasonEnrich(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := config.Load(filepath.Join(tmp, "data"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	lib, err := repo.CreateLibrary(ctx, "Shows", "tvshows", []string{filepath.Join(tmp, "media")})
	if err != nil {
		t.Fatal(err)
	}

	prov := &egRecordingProvider{}
	reg := plugins.NewRegistry()
	reg.Register(prov)
	sc := New(repo, reg, eventbus.New(), cfg)

	s1Idx := 1
	e1Idx := 1
	series := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Series", Name: "One Piece",
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{
				"Tmdb":             "37854",
				"TmdbEpisodeGroup": "grp_story_arcs",
			},
		},
	}
	season := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID,
		Type: "Season", Name: "Season 1", IndexNumber: &s1Idx,
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{"tmdbepisodegroup": "stale_child_group"},
		},
	}
	ep := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID,
		Type: "Episode", MediaType: "Video", Name: "S01E01",
		ParentIndexNumber: &s1Idx, IndexNumber: &e1Idx,
	}
	for _, rec := range []*sqlite.ItemRecord{series, season, ep} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	// 1. maybeBuildSeasonEnrichTask inherits TmdbEpisodeGroup from series.Extra.ProviderIDs
	seen := map[string]struct{}{}
	task := sc.maybeBuildSeasonEnrichTask(lib.ID, series, season, 1, seen)
	if task == nil {
		t.Fatal("expected non-nil season enrich task")
	}
	if task.Query.ProviderIDs["TmdbEpisodeGroup"] != "grp_story_arcs" {
		t.Fatalf("season enrich task TmdbEpisodeGroup = %q, want grp_story_arcs", task.Query.ProviderIDs["TmdbEpisodeGroup"])
	}

	// 2. RefreshItemWithOptions propagates parent TmdbEpisodeGroup to Season and Episode (overwriting stale child value)
	if err := sc.RefreshItemWithOptions(ctx, season.ID, RefreshOptions{ReplaceMetadata: true}); err != nil {
		t.Fatalf("RefreshItemWithOptions(season): %v", err)
	}
	if err := sc.RefreshItemWithOptions(ctx, ep.ID, RefreshOptions{ReplaceMetadata: true}); err != nil {
		t.Fatalf("RefreshItemWithOptions(episode): %v", err)
	}
	if len(prov.queries) != 2 {
		t.Fatalf("expected 2 provider queries, got %d", len(prov.queries))
	}
	for _, q := range prov.queries {
		if q.ProviderIDs["TmdbEpisodeGroup"] != "grp_story_arcs" {
			t.Fatalf("query for %s had TmdbEpisodeGroup=%q, want grp_story_arcs", q.ItemType, q.ProviderIDs["TmdbEpisodeGroup"])
		}
		if _, hasLower := q.ProviderIDs["tmdbepisodegroup"]; hasLower {
			t.Fatalf("stale lowercase tmdbepisodegroup key should have been removed")
		}
	}

	// 3. Clearing parent TmdbEpisodeGroup removes child-level TmdbEpisodeGroup on refresh
	delete(series.Extra.ProviderIDs, "TmdbEpisodeGroup")
	if err := repo.UpsertItem(ctx, series); err != nil {
		t.Fatal(err)
	}
	q := plugins.MediaQuery{
		ItemType:    "Season",
		ProviderIDs: map[string]string{"TmdbEpisodeGroup": "stale_group"},
	}
	sc.applyParentSeriesQueryContext(ctx, series.ID, &q)
	if got := getProviderID(q.ProviderIDs, "tmdbepisodegroup"); got != "" {
		t.Fatalf("expected cleared TmdbEpisodeGroup, got %q", got)
	}
}
