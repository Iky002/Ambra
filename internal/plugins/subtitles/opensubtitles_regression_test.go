package subtitles

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestOpenSubtitlesSearchSubtitles_EpisodeUsesParentIMDbID(t *testing.T) {
	var (
		mu        sync.Mutex
		lastQuery url.Values
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastQuery = r.URL.Query()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer srv.Close()

	p := NewOpenSubtitles()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"Enabled": true,
		"BaseURL": srv.URL + "/api/v1",
		"ApiKey":  "test-api-key",
	}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}

	// 1. Episode with only imdb ID (no Title) must set parent_imdb_id, not imdb_id, and still perform the request.
	if _, err := p.SearchSubtitles(context.Background(), plugins.SubtitleSearchQuery{
		ItemType:      "Episode",
		SeasonNumber:  2,
		EpisodeNumber: 5,
		ProviderIDs:   map[string]string{"imdb": "tt0903747"},
	}); err != nil {
		t.Fatalf("episode search failed: %v", err)
	}
	mu.Lock()
	q := lastQuery
	lastQuery = nil
	mu.Unlock()
	if q == nil {
		t.Fatal("expected HTTP request for episode with parent_imdb_id")
	}
	if got := q.Get("parent_imdb_id"); got != "903747" {
		t.Fatalf("expected parent_imdb_id=903747, got %q (full query: %v)", got, q)
	}
	if got := q.Get("imdb_id"); got != "" {
		t.Fatalf("expected imdb_id to be empty for episode, got %q", got)
	}

	// 2. Episode with both parent_imdb and imdb prefers parent_imdb.
	if _, err := p.SearchSubtitles(context.Background(), plugins.SubtitleSearchQuery{
		ItemType:      "Episode",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		ProviderIDs:   map[string]string{"parent_imdb": "tt0903747", "imdb": "tt0959621"},
	}); err != nil {
		t.Fatalf("episode search with parent_imdb failed: %v", err)
	}
	mu.Lock()
	q = lastQuery
	lastQuery = nil
	mu.Unlock()
	if got := q.Get("parent_imdb_id"); got != "903747" {
		t.Fatalf("expected parent_imdb_id=903747, got %q", got)
	}
	if got := q.Get("imdb_id"); got != "" {
		t.Fatalf("expected imdb_id empty, got %q", got)
	}

	// 3. Movie with imdb ID still sets imdb_id and not parent_imdb_id.
	if _, err := p.SearchSubtitles(context.Background(), plugins.SubtitleSearchQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"imdb": "tt0133093"},
	}); err != nil {
		t.Fatalf("movie search failed: %v", err)
	}
	mu.Lock()
	q = lastQuery
	mu.Unlock()
	if got := q.Get("imdb_id"); got != "133093" {
		t.Fatalf("expected imdb_id=133093 for movie, got %q", got)
	}
	if got := q.Get("parent_imdb_id"); got != "" {
		t.Fatalf("expected parent_imdb_id empty for movie, got %q", got)
	}
}
