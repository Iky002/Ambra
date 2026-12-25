package douban

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestDoubanFetchMetadataSkipsSeasonAndEpisode(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"123","title":"Test Series"}`))
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"enabled":  true,
		"base_url": srv.URL,
	}); err != nil {
		t.Fatalf("Configure: %v", err)
	}

	for _, itemType := range []string{"Season", "season", "Episode", "episode"} {
		res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
			ItemType:      itemType,
			Title:         "Test Series",
			SeasonNumber:  1,
			EpisodeNumber: 2,
			ProviderIDs:   map[string]string{"douban": "123"},
		})
		if err != nil {
			t.Fatalf("FetchMetadata(%s) unexpected error: %v", itemType, err)
		}
		if res != nil {
			t.Fatalf("FetchMetadata(%s) expected nil result, got %+v", itemType, res)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for Season/Episode, got %d", hits.Load())
	}

	if !isTVQuery(plugins.MediaQuery{ItemType: "Series"}) {
		t.Fatal("expected isTVQuery(Series) to be true")
	}
	for _, nonSeries := range []string{"Movie", "Season", "Episode", ""} {
		if isTVQuery(plugins.MediaQuery{ItemType: nonSeries}) {
			t.Fatalf("expected isTVQuery(%q) to be false", nonSeries)
		}
	}
}
