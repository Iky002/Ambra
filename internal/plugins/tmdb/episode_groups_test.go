package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestEpisodeGroupTypeName(t *testing.T) {
	cases := []struct {
		in   int
		want string
	}{
		{1, "Original air date"},
		{2, "Absolute"},
		{3, "DVD"},
		{4, "Digital"},
		{5, "Story arc"},
		{6, "Production"},
		{7, "TV"},
		{0, "Other"},
		{99, "Other"},
	}
	for _, tc := range cases {
		if got := EpisodeGroupTypeName(tc.in); got != tc.want {
			t.Errorf("EpisodeGroupTypeName(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func newTestTMDBProvider(t *testing.T, handler http.HandlerFunc) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p := New("test-api-key", "zh-CN")
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"api_key":        "test-api-key",
		"base_url":       srv.URL,
		"image_base_url": "https://img.example/t/p/original",
		"language":       "zh-CN",
	}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	return p, srv
}

func TestFetchEpisodeGroups(t *testing.T) {
	var gotPath, gotLang string
	p, _ := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotLang = r.URL.Query().Get("language")
		if r.URL.Path == "/tv/500/episode_groups" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 37854,
			"results": []map[string]any{
				{
					"id":            "5acf93e60e0a26346d0000ce",
					"name":          "Story Arcs",
					"description":   "Grouped by story arcs",
					"type":          5,
					"episode_count": 1000,
					"group_count":   32,
					"network":       map[string]any{"id": 1, "name": "Fuji TV"},
				},
				{
					"id":            "group_no_net",
					"name":          "DVD Order",
					"type":          3,
					"episode_count": 200,
					"group_count":   10,
					"network":       nil,
				},
			},
		})
	})

	ctx := context.Background()
	groups, err := p.FetchEpisodeGroups(ctx, "37854", "")
	if err != nil {
		t.Fatalf("FetchEpisodeGroups: %v", err)
	}
	if gotPath != "/tv/37854/episode_groups" || gotLang != "zh-CN" {
		t.Fatalf("unexpected request path=%q lang=%q", gotPath, gotLang)
	}
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2", len(groups))
	}
	if groups[0].ID != "5acf93e60e0a26346d0000ce" || groups[0].TypeName != "Story arc" || groups[0].Network != "Fuji TV" || groups[0].EpisodeCount != 1000 || groups[0].GroupCount != 32 {
		t.Fatalf("unexpected groups[0]: %+v", groups[0])
	}
	if groups[1].ID != "group_no_net" || groups[1].TypeName != "DVD" || groups[1].Network != "" {
		t.Fatalf("unexpected groups[1]: %+v", groups[1])
	}

	// Upstream error
	if _, err := p.FetchEpisodeGroups(ctx, "500", "en-US"); err == nil {
		t.Fatal("expected error for 500 status")
	}

	// Empty ID or disabled returns nil, nil
	if res, err := p.FetchEpisodeGroups(ctx, "   ", "zh-CN"); err != nil || res != nil {
		t.Fatalf("expected nil, nil for empty id; got %v, %v", res, err)
	}
	_ = p.Configure(map[string]any{"enabled": false})
	if res, err := p.FetchEpisodeGroups(ctx, "37854", "zh-CN"); err != nil || res != nil {
		t.Fatalf("expected nil, nil when disabled; got %v, %v", res, err)
	}
}

func TestFetchEpisodeGroupDetail_CacheAndEviction(t *testing.T) {
	var hits atomic.Int32
	p, srv := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/tv/episode_group/bad_group" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "g1",
			"name":        "Arcs",
			"description": "Desc",
			"type":        5,
			"groups": []map[string]any{
				{
					"id":     "s1",
					"name":   "East Blue",
					"order":  1,
					"locked": true,
					"episodes": []map[string]any{
						{
							"id":             101,
							"name":           "I'm Luffy!",
							"overview":       "First ep",
							"air_date":       "1999-10-20",
							"vote_average":   8.2,
							"still_path":     "/still1.jpg",
							"order":          0,
							"season_number":  1,
							"episode_number": 1,
						},
					},
				},
			},
		})
	})

	ctx := context.Background()
	d1, err := p.FetchEpisodeGroupDetail(ctx, "g1", "zh-CN")
	if err != nil || d1 == nil {
		t.Fatalf("FetchEpisodeGroupDetail: %v", err)
	}
	if d1.TypeName != "Story arc" || len(d1.Groups) != 1 || d1.Groups[0].Name != "East Blue" {
		t.Fatalf("unexpected detail: %+v", d1)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 hit, got %d", hits.Load())
	}

	// Second call hits cache
	d2, err := p.FetchEpisodeGroupDetail(ctx, "g1", "zh-CN")
	if err != nil || d2 == nil || hits.Load() != 1 {
		t.Fatalf("expected cache hit (hits=%d, err=%v)", hits.Load(), err)
	}

	// Configure clears cache
	if err := p.Configure(map[string]any{"base_url": srv.URL, "api_key": "test-api-key"}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if _, err := p.FetchEpisodeGroupDetail(ctx, "g1", "zh-CN"); err != nil {
		t.Fatalf("FetchEpisodeGroupDetail after Configure: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected cache cleared on Configure (hits=%d)", hits.Load())
	}

	// Expired entry is evicted on read
	now := time.Now()
	p.putCachedEpisodeGroupDetail("expired|zh-CN", d1, now.Add(-10*time.Minute))
	if _, ok := p.getCachedEpisodeGroupDetail("expired|zh-CN", now); ok {
		t.Fatal("expected expired entry to miss")
	}

	// Max 64 entries eviction
	p.clearEpisodeGroupCache()
	for i := 0; i < episodeGroupCacheMaxEntries+5; i++ {
		p.putCachedEpisodeGroupDetail(fmt.Sprintf("k%d|zh-CN", i), d1, now.Add(time.Duration(i)*time.Second))
	}
	p.egCacheMu.Lock()
	cacheLen := len(p.egCache)
	p.egCacheMu.Unlock()
	if cacheLen != episodeGroupCacheMaxEntries {
		t.Fatalf("cache len = %d, want %d", cacheLen, episodeGroupCacheMaxEntries)
	}

	// Error & empty ID
	if _, err := p.FetchEpisodeGroupDetail(ctx, "bad_group", "zh-CN"); err == nil {
		t.Fatal("expected error for 404")
	}
	if res, err := p.FetchEpisodeGroupDetail(ctx, "", "zh-CN"); err != nil || res != nil {
		t.Fatalf("expected nil, nil for empty groupID")
	}

	// Concurrent safety check under -race
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = p.FetchEpisodeGroupDetail(ctx, "g1", "zh-CN")
		}()
	}
	wg.Wait()
}

func TestFetchSeasonAndEpisode_WithEpisodeGroupAndFallback(t *testing.T) {
	var stdSeasonCalls, stdEpCalls atomic.Int32
	p, _ := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tv/episode_group/grp_ok":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "grp_ok",
				"name": "Story Arcs",
				"type": 5,
				"groups": []map[string]any{
					{
						"id":    "g_arc1",
						"name":  "East Blue",
						"order": 1,
						"episodes": []map[string]any{
							{
								"id":             1,
								"name":           "Arc1 Ep1",
								"overview":       "Overview 1",
								"air_date":       "",
								"vote_average":   7.5,
								"still_path":     "/ep1.jpg",
								"order":          0,
								"season_number":  1,
								"episode_number": 1,
							},
							{
								"id":             2,
								"name":           "Arc1 Ep2",
								"overview":       "Overview 2",
								"air_date":       "1999-10-27",
								"vote_average":   8.5,
								"still_path":     "/ep2.jpg",
								"order":          1,
								"season_number":  1,
								"episode_number": 2,
							},
						},
					},
					{
						// Non-zero order gap (1, 3): Season 2 must NOT match Groups[1]
						"id":    "g_arc3",
						"name":  "Skypiea",
						"order": 3,
					},
					{
						// Empty group name -> season falls back to standard
						"id":    "g_empty_name",
						"name":  "",
						"order": 4,
					},
				},
			})
		case "/tv/episode_group/grp_allzero":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "grp_allzero",
				"name": "All Zero Orders",
				"type": 5,
				"groups": []map[string]any{
					{
						"id":    "g_z1",
						"name":  "Zero Arc 1",
						"order": 0,
					},
					{
						"id":    "g_z2",
						"name":  "Alabasta",
						"order": 0,
						"episodes": []map[string]any{
							{
								"id":           10,
								"name":         "ZeroOrder Ep1",
								"overview":     "Z1",
								"air_date":     "2001-03-01",
								"vote_average": 9.0,
								"still_path":   "/z1.jpg",
								"order":        0,
							},
							{
								"id":           11,
								"name":         "ZeroOrder Ep2",
								"overview":     "Z2",
								"air_date":     "2001-03-08",
								"vote_average": 9.1,
								"order":        0,
							},
						},
					},
				},
			})
		case "/tv/episode_group/grp_err":
			w.WriteHeader(http.StatusInternalServerError)
		case "/tv/37854/season/2":
			stdSeasonCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":     "Standard Season 2",
				"air_date": "2001-01-01",
			})
		case "/tv/37854/season/4":
			stdSeasonCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "Standard Season 4",
				"overview":    "Std overview",
				"air_date":    "2002-01-01",
				"poster_path": "/s4.jpg",
			})
		case "/tv/37854/season/1":
			stdSeasonCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":     "Standard Season 1",
				"air_date": "1999-10-20",
			})
		case "/tv/37854/season/1/episode/99":
			stdEpCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":         "Standard Ep 99",
				"overview":     "Std ep",
				"air_date":     "2001-01-01",
				"vote_average": 7.0,
				"still_path":   "/std99.jpg",
			})
		case "/tv/37854/season/1/episode/1":
			stdEpCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":     "Standard Ep 1",
				"air_date": "1999-10-20",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := context.Background()

	// 1. Season match by g.Order == SeasonNumber; picks first non-empty AirDate
	s1, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:     "Season",
		SeasonNumber: 1,
		ProviderIDs:  map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_ok"},
	})
	if err != nil || s1 == nil {
		t.Fatalf("fetchSeason S1: %v", err)
	}
	if s1.Name != "East Blue" || s1.PremiereDate != "1999-10-27" || s1.Year != 1999 {
		t.Fatalf("unexpected S1 metadata: %+v", s1)
	}

	// 2a. Non-zero order gap (1, 3): SeasonNumber=2 must NOT match Groups[1], falls back to Standard Season 2
	s2Gap, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:     "Season",
		SeasonNumber: 2,
		ProviderIDs:  map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_ok"},
	})
	if err != nil || s2Gap == nil || s2Gap.Name != "Standard Season 2" {
		t.Fatalf("expected fallback to Standard Season 2 on order gap, got %+v, err=%v", s2Gap, err)
	}

	// 2b. Season match by 1-based slice index fallback when ALL groups have Order==0
	s2, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:     "Season",
		SeasonNumber: 2,
		ProviderIDs:  map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_allzero"},
	})
	if err != nil || s2 == nil || s2.Name != "Alabasta" || s2.Year != 2001 {
		t.Fatalf("unexpected S2 metadata: %+v, err=%v", s2, err)
	}

	// 3. Episode match by ep.Order+1 == EpisodeNumber
	e2, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		ProviderIDs:   map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_ok"},
	})
	if err != nil || e2 == nil {
		t.Fatalf("fetchEpisode S1E2: %v", err)
	}
	if e2.Name != "Arc1 Ep2" || e2.Overview != "Overview 2" || e2.PremiereDate != "1999-10-27" || e2.CommunityRating != 8.5 || e2.PosterURL != "https://img.example/t/p/original/ep2.jpg" {
		t.Fatalf("unexpected S1E2 metadata: %+v", e2)
	}

	// 4. Episode match when all orders are 0 (fallback to index)
	e2z, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  2,
		EpisodeNumber: 2,
		ProviderIDs:   map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_allzero"},
	})
	if err != nil || e2z == nil || e2z.Name != "ZeroOrder Ep2" || e2z.PosterURL != "" {
		t.Fatalf("unexpected S2E2 metadata: %+v, err=%v", e2z, err)
	}

	// 5. Season fallback when group name is empty
	s4, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:     "Season",
		SeasonNumber: 4,
		ProviderIDs:  map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_ok"},
	})
	if err != nil || s4 == nil || s4.Name != "Standard Season 4" {
		t.Fatalf("expected fallback to Standard Season 4, got %+v, err=%v", s4, err)
	}

	// 6. Season fallback when episode group API errors
	s1fb, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:     "Season",
		SeasonNumber: 1,
		ProviderIDs:  map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_err"},
	})
	if err != nil || s1fb == nil || s1fb.Name != "Standard Season 1" {
		t.Fatalf("expected fallback to Standard Season 1, got %+v, err=%v", s1fb, err)
	}

	// 7. Episode fallback when episode not found in group
	ep99, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  1,
		EpisodeNumber: 99,
		ProviderIDs:   map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_ok"},
	})
	if err != nil || ep99 == nil || ep99.Name != "Standard Ep 99" {
		t.Fatalf("expected fallback to Standard Ep 99, got %+v, err=%v", ep99, err)
	}

	// 8. Episode fallback when episode group API errors
	ep1fb, err := p.FetchMetadata(ctx, plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ProviderIDs:   map[string]string{"Tmdb": "37854", "TmdbEpisodeGroup": "grp_err"},
	})
	if err != nil || ep1fb == nil || ep1fb.Name != "Standard Ep 1" {
		t.Fatalf("expected fallback to Standard Ep 1, got %+v, err=%v", ep1fb, err)
	}

	if stdSeasonCalls.Load() != 3 || stdEpCalls.Load() != 2 {
		t.Fatalf("expected 3 std season calls and 2 std ep calls, got %d and %d", stdSeasonCalls.Load(), stdEpCalls.Load())
	}
}

func TestMatchEpisodeGroupSeason_OrderGapAndSpecials(t *testing.T) {
	if got := matchEpisodeGroupSeason(nil, 1); got != nil {
		t.Fatalf("expected nil for nil detail, got %+v", got)
	}
	if got := matchEpisodeGroupSeason(&EpisodeGroupDetail{}, 1); got != nil {
		t.Fatalf("expected nil for empty groups, got %+v", got)
	}

	// Specials (Order: 0) + Season 1 (Order: 1): Season 2 must return nil, NOT Season 1!
	withSpecials := &EpisodeGroupDetail{
		Groups: []EpisodeGroupSeason{
			{ID: "sp", Name: "Specials", Order: 0},
			{ID: "s1", Name: "Season 1", Order: 1},
		},
	}
	if got := matchEpisodeGroupSeason(withSpecials, 0); got == nil || got.ID != "sp" {
		t.Fatalf("season 0 = %+v, want sp", got)
	}
	if got := matchEpisodeGroupSeason(withSpecials, 1); got == nil || got.ID != "s1" {
		t.Fatalf("season 1 = %+v, want s1", got)
	}
	if got := matchEpisodeGroupSeason(withSpecials, 2); got != nil {
		t.Fatalf("season 2 with Specials+S1 must return nil, got %+v", got)
	}

	// Gap (Order: 1, 3): Season 2 must return nil
	withGap := &EpisodeGroupDetail{
		Groups: []EpisodeGroupSeason{
			{ID: "s1", Name: "Arc 1", Order: 1},
			{ID: "s3", Name: "Arc 3", Order: 3},
		},
	}
	if got := matchEpisodeGroupSeason(withGap, 2); got != nil {
		t.Fatalf("season 2 with gap 1,3 must return nil, got %+v", got)
	}

	// All zero orders: 1-based positional fallback works
	allZero := &EpisodeGroupDetail{
		Groups: []EpisodeGroupSeason{
			{ID: "z1", Name: "Z1", Order: 0},
			{ID: "z2", Name: "Z2", Order: 0},
		},
	}
	if got := matchEpisodeGroupSeason(allZero, 1); got == nil || got.ID != "z1" {
		t.Fatalf("allZero season 1 = %+v, want z1", got)
	}
	if got := matchEpisodeGroupSeason(allZero, 2); got == nil || got.ID != "z2" {
		t.Fatalf("allZero season 2 = %+v, want z2", got)
	}
	if got := matchEpisodeGroupSeason(allZero, 3); got != nil {
		t.Fatalf("allZero season 3 = %+v, want nil", got)
	}
}

func TestFetchEpisodeGroupDetail_Validation(t *testing.T) {
	var hits atomic.Int32
	p, _ := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	ctx := context.Background()
	invalidIDs := []string{
		"..",
		".",
		"../secret",
		"a/b",
		"bad id",
		"id?query=1",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", // 65 chars
	}
	for _, id := range invalidIDs {
		res, err := p.FetchEpisodeGroupDetail(ctx, id, "zh-CN")
		if err == nil || res != nil {
			t.Errorf("FetchEpisodeGroupDetail(%q) = (%v, %v), want (nil, error)", id, res, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for invalid groupIDs, got %d", hits.Load())
	}
}

func TestFetchEpisodeGroupDetail_Singleflight(t *testing.T) {
	var hits atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	p, _ := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":   "sf_grp",
			"name": "Coalesced",
			"type": 5,
			"groups": []map[string]any{
				{"id": "s1", "name": "Arc 1", "order": 1, "episodes": []map[string]any{{"id": 1, "name": "Ep 1", "order": 0}}},
			},
		})
	})

	ctx := context.Background()
	const workers = 10
	results := make([]*EpisodeGroupDetail, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup

	// Start leader
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], errs[0] = p.FetchEpisodeGroupDetail(ctx, "sf_grp", "zh-CN")
	}()
	<-started

	// Launch waiters + one waiter with canceled context
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelDone := make(chan error, 1)
	go func() {
		_, err := p.FetchEpisodeGroupDetail(cancelCtx, "sf_grp", "zh-CN")
		cancelDone <- err
	}()
	// Give canceled waiter a moment to enter select, then cancel
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-cancelDone; err != context.Canceled {
		t.Fatalf("expected context.Canceled for canceled waiter, got %v", err)
	}

	for i := 1; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = p.FetchEpisodeGroupDetail(ctx, "sf_grp", "zh-CN")
		}(i)
	}
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if hits.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce %d calls into 1 HTTP hit, got %d", workers, hits.Load())
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || results[i] == nil || results[i].Name != "Coalesced" {
			t.Fatalf("worker %d got (%+v, %v)", i, results[i], errs[i])
		}
	}
	// Verify returned copies are distinct clones
	results[0].Groups[0].Name = "MUTATED"
	if results[1].Groups[0].Name != "Arc 1" {
		t.Fatalf("singleflight waiters shared mutable slice: %q", results[1].Groups[0].Name)
	}
}

func TestFetchEpisodeGroupDetail_NegativeCache(t *testing.T) {
	var hits404, hits500 atomic.Int32
	p, _ := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tv/episode_group/missing_grp":
			hits404.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/tv/episode_group/err_grp":
			hits500.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	ctx := context.Background()
	// 404 is negative-cached for 60s
	for i := 0; i < 4; i++ {
		if _, err := p.FetchEpisodeGroupDetail(ctx, "missing_grp", "zh-CN"); err == nil {
			t.Fatalf("call %d: expected 404 error", i)
		}
	}
	if hits404.Load() != 1 {
		t.Fatalf("expected 404 to be negative-cached (1 HTTP hit), got %d", hits404.Load())
	}

	// Clearing cache removes negative cache entry
	p.clearEpisodeGroupCache()
	if _, err := p.FetchEpisodeGroupDetail(ctx, "missing_grp", "zh-CN"); err == nil {
		t.Fatal("expected 404 after cache clear")
	}
	if hits404.Load() != 2 {
		t.Fatalf("expected 2nd HTTP hit after cache clear, got %d", hits404.Load())
	}

	// 500 is NOT negative-cached
	for i := 0; i < 2; i++ {
		if _, err := p.FetchEpisodeGroupDetail(ctx, "err_grp", "zh-CN"); err == nil {
			t.Fatalf("call %d: expected 500 error", i)
		}
	}
	if hits500.Load() != 2 {
		t.Fatalf("expected 500 not to be negative-cached (2 HTTP hits), got %d", hits500.Load())
	}
}

func TestFetchEpisodeGroupDetail_EpochPreventsStaleCacheWrite(t *testing.T) {
	var hits atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	p, _ := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			close(started)
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":   "epoch_grp",
			"name": fmt.Sprintf("Version %d", n),
			"type": 5,
		})
	})

	ctx := context.Background()
	var d1 *EpisodeGroupDetail
	var err1 error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		d1, err1 = p.FetchEpisodeGroupDetail(ctx, "epoch_grp", "zh-CN")
	}()
	<-started

	// Invalidate cache while first request is in flight
	p.clearEpisodeGroupCache()
	close(release)
	wg.Wait()

	if err1 != nil || d1 == nil || d1.Name != "Version 1" {
		t.Fatalf("first fetch got (%+v, %v), want Version 1", d1, err1)
	}

	// Because epoch advanced during fetch 1, cache must NOT contain stale Version 1
	d2, err2 := p.FetchEpisodeGroupDetail(ctx, "epoch_grp", "zh-CN")
	if err2 != nil || d2 == nil || d2.Name != "Version 2" {
		t.Fatalf("second fetch got (%+v, %v), want fresh Version 2", d2, err2)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 HTTP hits, got %d", hits.Load())
	}
}

func TestFetchEpisodeGroupDetail_DeepClone(t *testing.T) {
	p, _ := newTestTMDBProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":   "clone_grp",
			"name": "Original Name",
			"type": 5,
			"groups": []map[string]any{
				{
					"id":    "s1",
					"name":  "Original Arc",
					"order": 1,
					"episodes": []map[string]any{
						{"id": 1, "name": "Original Ep", "order": 0},
					},
				},
			},
		})
	})

	ctx := context.Background()
	d1, err := p.FetchEpisodeGroupDetail(ctx, "clone_grp", "zh-CN")
	if err != nil || d1 == nil {
		t.Fatalf("first fetch: %v", err)
	}
	d1.Name = "Mutated Name"
	d1.Groups[0].Name = "Mutated Arc"
	d1.Groups[0].Episodes[0].Name = "Mutated Ep"

	d2, err := p.FetchEpisodeGroupDetail(ctx, "clone_grp", "zh-CN")
	if err != nil || d2 == nil {
		t.Fatalf("second fetch: %v", err)
	}
	if d2.Name != "Original Name" || d2.Groups[0].Name != "Original Arc" || d2.Groups[0].Episodes[0].Name != "Original Ep" {
		t.Fatalf("cache was mutated by caller: %+v", d2)
	}
	if cloneEpisodeGroupDetail(nil) != nil {
		t.Fatal("cloneEpisodeGroupDetail(nil) must return nil")
	}
}
