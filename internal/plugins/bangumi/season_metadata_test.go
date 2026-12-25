package bangumi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestBangumiFetchMetadataSkipsSeasonAndInvalidEpisode(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":999,"name":"Test Anime","name_cn":"测试番剧"}`))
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

	for _, tc := range []struct {
		name string
		q    plugins.MediaQuery
	}{
		{
			name: "Season",
			q: plugins.MediaQuery{
				ItemType:     "Season",
				Title:        "测试番剧",
				SeasonNumber: 1,
				ProviderIDs:  map[string]string{"bangumi": "999"},
			},
		},
		{
			name: "Season lowercase",
			q: plugins.MediaQuery{
				ItemType:     "season",
				Title:        "测试番剧",
				SeasonNumber: 2,
				ProviderIDs:  map[string]string{"bangumi": "999"},
			},
		},
		{
			name: "Episode with zero episode number",
			q: plugins.MediaQuery{
				ItemType:      "Episode",
				Title:         "测试番剧",
				SeasonNumber:  1,
				EpisodeNumber: 0,
				ProviderIDs:   map[string]string{"bangumi": "999"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := p.FetchMetadata(context.Background(), tc.q)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res != nil {
				t.Fatalf("expected nil metadata, got %+v", res)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for Season/invalid Episode, got %d", hits.Load())
	}
}
