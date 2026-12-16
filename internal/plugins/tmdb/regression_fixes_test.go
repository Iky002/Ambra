package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFetchImagesByTMDBID_SeasonAndEpisodeUseTVEndpoint(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"posters": []map[string]any{
				{"file_path": "/poster.jpg", "width": 500, "height": 750, "iso_639_1": "en", "vote_average": 8.0, "vote_count": 10},
			},
		})
	}))
	defer srv.Close()

	p := New("test-key", "en-US")
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{"base_url": srv.URL, "api_key": "test-key"}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}

	cases := []struct {
		itemType string
		wantPath string
	}{
		{itemType: "series", wantPath: "/tv/1399/images"},
		{itemType: "tv", wantPath: "/tv/1399/images"},
		{itemType: "season", wantPath: "/tv/1399/images"},
		{itemType: "Season", wantPath: "/tv/1399/images"},
		{itemType: "episode", wantPath: "/tv/1399/images"},
		{itemType: "Episode", wantPath: "/tv/1399/images"},
		{itemType: "movie", wantPath: "/movie/1399/images"},
	}

	for _, tc := range cases {
		mu.Lock()
		paths = nil
		mu.Unlock()

		imgs, err := p.FetchImagesByTMDBID(context.Background(), tc.itemType, "1399")
		if err != nil {
			t.Fatalf("FetchImagesByTMDBID(%q) failed: %v", tc.itemType, err)
		}
		if len(imgs) != 1 {
			t.Fatalf("FetchImagesByTMDBID(%q) expected 1 image, got %d", tc.itemType, len(imgs))
		}
		mu.Lock()
		gotPaths := append([]string(nil), paths...)
		mu.Unlock()
		if len(gotPaths) != 1 || gotPaths[0] != tc.wantPath {
			t.Fatalf("FetchImagesByTMDBID(%q): want path %q, got %v", tc.itemType, tc.wantPath, gotPaths)
		}
	}
}

func TestSanitizeAPIKeyError_PreservesContextSentinelsAndRedactsSecret(t *testing.T) {
	secret := "super+secret/key=123"
	escaped := url.QueryEscape(secret)

	canceledErr := &url.Error{
		Op:  "Get",
		URL: "https://api.themoviedb.org/3/movie/1?api_key=" + escaped + "&raw=" + secret,
		Err: context.Canceled,
	}
	gotCanceled := sanitizeAPIKeyError(canceledErr, secret)
	if !errors.Is(gotCanceled, context.Canceled) {
		t.Fatalf("expected errors.Is(err, context.Canceled) to be true, got %v", gotCanceled)
	}
	if strings.Contains(gotCanceled.Error(), secret) || strings.Contains(gotCanceled.Error(), escaped) {
		t.Fatalf("expected secret redacted from error string, got %q", gotCanceled.Error())
	}
	if unwrapped := errors.Unwrap(gotCanceled); unwrapped == nil || strings.Contains(unwrapped.Error(), secret) {
		t.Fatalf("unexpected unwrapped error: %v", unwrapped)
	}

	deadlineErr := &url.Error{
		Op:  "Get",
		URL: "https://api.themoviedb.org/3/tv/1?api_key=" + secret,
		Err: context.DeadlineExceeded,
	}
	gotDeadline := sanitizeAPIKeyError(deadlineErr, secret)
	if !errors.Is(gotDeadline, context.DeadlineExceeded) {
		t.Fatalf("expected errors.Is(err, context.DeadlineExceeded) to be true, got %v", gotDeadline)
	}
	if strings.Contains(gotDeadline.Error(), secret) {
		t.Fatalf("expected secret redacted from deadline error, got %q", gotDeadline.Error())
	}

	sentinel := errors.New("custom sentinel")
	wrappedNoSecret := fmt.Errorf("request failed: %w", sentinel)
	gotNoSecret := sanitizeAPIKeyError(wrappedNoSecret, secret)
	if !errors.Is(gotNoSecret, sentinel) {
		t.Fatalf("expected original error chain preserved when secret not present, got %v", gotNoSecret)
	}

	// End-to-end check via getJSON / FetchImagesByTMDBID with canceled context.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p := New("tmdb-secret-xyz", "en-US")
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{"base_url": srv.URL, "api_key": "tmdb-secret-xyz"}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.FetchImagesByTMDBID(ctx, "movie", "550")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from FetchImagesByTMDBID, got %v", err)
	}
	if strings.Contains(err.Error(), "tmdb-secret-xyz") {
		t.Fatalf("expected api key redacted in FetchImagesByTMDBID error, got %q", err.Error())
	}
}

func TestEpisodeGroupState_PerProviderAndGC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(EpisodeGroupDetail{
			ID:   "eg-gc-1",
			Name: "Arc Order",
			Type: 5,
		})
	}))
	defer srv.Close()

	collected := make(chan struct{}, 1)
	func() {
		p := New("k1", "en-US")
		p.SetHTTPClient(srv.Client())
		if err := p.Configure(map[string]any{"base_url": srv.URL, "api_key": "k1"}); err != nil {
			t.Fatalf("Configure failed: %v", err)
		}
		if detail, err := p.FetchEpisodeGroupDetail(context.Background(), "eg-gc-1", "en-US"); err != nil || detail == nil {
			t.Fatalf("FetchEpisodeGroupDetail failed: %v", err)
		}
		p.clearEpisodeGroupCache()
		runtime.SetFinalizer(p, func(_ *Provider) {
			select {
			case collected <- struct{}{}:
			default:
			}
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		select {
		case <-collected:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("expected discarded Provider to be garbage collected without global map retention")
}
