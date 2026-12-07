package bangumi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestFetchEpisode_PaginatesBeyond100Episodes(t *testing.T) {
	var requestedOffsets []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/episodes" {
			http.NotFound(w, r)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit != episodePageLimit {
			t.Errorf("expected limit=%d, got %d", episodePageLimit, limit)
		}
		requestedOffsets = append(requestedOffsets, offset)

		total := 260
		items := make([]bgmEpisode, 0, episodePageLimit)
		for i := 0; i < episodePageLimit && offset+i < total; i++ {
			epNum := offset + i + 1
			items = append(items, bgmEpisode{
				ID:      10000 + epNum,
				Type:    0,
				Name:    "Episode " + strconv.Itoa(epNum),
				NameCN:  "第" + strconv.Itoa(epNum) + "话",
				Sort:    float64(epNum),
				Ep:      float64(epNum),
				Airdate: "2024-06-15",
				Desc:    "Summary for ep " + strconv.Itoa(epNum),
			})
		}
		_ = json.NewEncoder(w).Encode(bgmEpisodesResponse{
			Data:   items,
			Total:  total,
			Limit:  episodePageLimit,
			Offset: offset,
		})
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{"enabled": true, "base_url": srv.URL}); err != nil {
		t.Fatalf("Configure: %v", err)
	}

	res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  1,
		EpisodeNumber: 250,
		ProviderIDs:   map[string]string{"Bangumi": "975"},
	})
	if err != nil {
		t.Fatalf("FetchMetadata: %v", err)
	}
	if res == nil {
		t.Fatal("expected non-nil metadata for episode 250")
	}
	if res.Name != "第250话" || res.OriginalTitle != "Episode 250" || res.Year != 2024 {
		t.Fatalf("unexpected metadata: %+v", res)
	}
	if len(requestedOffsets) != 3 || requestedOffsets[0] != 0 || requestedOffsets[1] != 100 || requestedOffsets[2] != 200 {
		t.Fatalf("unexpected offsets fetched: %v", requestedOffsets)
	}
}

func TestFetchEpisode_StopsAtTotalBoundaryAndRespectsPageCap(t *testing.T) {
	t.Run("stops when offset+len >= total", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			items := make([]bgmEpisode, episodePageLimit)
			for i := range items {
				epNum := offset + i + 1
				items[i] = bgmEpisode{ID: epNum, Sort: float64(epNum), Ep: float64(epNum)}
			}
			// Exact multiple of 100: Total == 200 should stop after 2 pages.
			_ = json.NewEncoder(w).Encode(bgmEpisodesResponse{
				Data:   items,
				Total:  200,
				Limit:  episodePageLimit,
				Offset: offset,
			})
		}))
		defer srv.Close()

		p := New()
		p.SetHTTPClient(srv.Client())
		_ = p.Configure(map[string]any{"enabled": true, "base_url": srv.URL})

		res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
			ItemType:      "Episode",
			SeasonNumber:  1,
			EpisodeNumber: 999,
			ProviderIDs:   map[string]string{"Bangumi": "100"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res != nil {
			t.Fatalf("expected nil result for missing episode, got %+v", res)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected exactly 2 page requests (total=200), got %d", got)
		}
	})

	t.Run("caps pagination at maxEpisodePages", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			items := make([]bgmEpisode, episodePageLimit)
			for i := range items {
				epNum := offset + i + 1
				items[i] = bgmEpisode{ID: epNum, Sort: float64(epNum), Ep: float64(epNum)}
			}
			// Server claims 5000 total episodes; client must cap at maxEpisodePages (20).
			_ = json.NewEncoder(w).Encode(bgmEpisodesResponse{
				Data:   items,
				Total:  5000,
				Limit:  episodePageLimit,
				Offset: offset,
			})
		}))
		defer srv.Close()

		p := New()
		p.SetHTTPClient(srv.Client())
		_ = p.Configure(map[string]any{"enabled": true, "base_url": srv.URL})

		res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
			ItemType:      "Episode",
			SeasonNumber:  1,
			EpisodeNumber: 3500,
			ProviderIDs:   map[string]string{"Bangumi": "100"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res != nil {
			t.Fatalf("expected nil result beyond cap, got %+v", res)
		}
		if got := calls.Load(); got != maxEpisodePages {
			t.Fatalf("expected exactly %d page requests, got %d", maxEpisodePages, got)
		}
	})

	t.Run("advances offset by actual page size when server clamps limit", func(t *testing.T) {
		var requestedOffsets []int
		const serverMaxPage = 30
		const total = 85
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			requestedOffsets = append(requestedOffsets, offset)
			items := make([]bgmEpisode, 0, serverMaxPage)
			for i := 0; i < serverMaxPage && offset+i < total; i++ {
				epNum := offset + i + 1
				items = append(items, bgmEpisode{
					ID:     epNum,
					Sort:   float64(epNum),
					Ep:     float64(epNum),
					NameCN: "第" + strconv.Itoa(epNum) + "话",
				})
			}
			_ = json.NewEncoder(w).Encode(bgmEpisodesResponse{
				Data:   items,
				Total:  total,
				Limit:  serverMaxPage,
				Offset: offset,
			})
		}))
		defer srv.Close()

		p := New()
		p.SetHTTPClient(srv.Client())
		_ = p.Configure(map[string]any{"enabled": true, "base_url": srv.URL})

		res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
			ItemType:      "Episode",
			SeasonNumber:  1,
			EpisodeNumber: 75,
			ProviderIDs:   map[string]string{"Bangumi": "200"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res == nil || res.Name != "第75话" {
			t.Fatalf("expected 第75话, got %+v", res)
		}
		if len(requestedOffsets) != 3 || requestedOffsets[0] != 0 || requestedOffsets[1] != 30 || requestedOffsets[2] != 60 {
			t.Fatalf("expected offsets [0 30 60], got %v", requestedOffsets)
		}
	})

	t.Run("stops on short page when total <= 0 and on empty data", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(bgmEpisodesResponse{
				Data:  []bgmEpisode{{ID: 1, Sort: 1, Ep: 1}},
				Total: 0,
			})
		}))
		defer srv.Close()

		p := New()
		p.SetHTTPClient(srv.Client())
		_ = p.Configure(map[string]any{"enabled": true, "base_url": srv.URL})

		res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
			ItemType:      "Episode",
			SeasonNumber:  1,
			EpisodeNumber: 5,
			ProviderIDs:   map[string]string{"Bangumi": "201"},
		})
		if err != nil || res != nil {
			t.Fatalf("expected (nil, nil), got (%+v, %v)", res, err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected 1 call when total<=0 and short page, got %d", got)
		}
	})
}
