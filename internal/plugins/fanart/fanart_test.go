package fanart

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestFanartDefaultDisabledAndManifest(t *testing.T) {
	p := New()
	mf := p.Manifest()
	if mf.ID != "ambra.builtin.fanart" || mf.Enabled || !mf.BuiltIn || mf.Priority != 40 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if len(mf.Kinds) != 1 || mf.Kinds[0] != plugins.KindImage {
		t.Fatalf("unexpected kinds: %+v", mf.Kinds)
	}

	cfg := p.DefaultConfig()
	if cfg["enabled"] != false || cfg["priority"] != 40 || cfg["base_url"] != defaultBaseURL || cfg["user_agent"] != defaultUserAgent {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
	if _, has := cfg["api_key"]; has {
		t.Fatalf("expected api_key omitted when empty")
	}

	// Disabled returns nil, nil.
	imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"tmdb": "603"},
	})
	if err != nil || imgs != nil {
		t.Fatalf("expected nil, nil when disabled; got %v, %v", imgs, err)
	}

	// Enabled without api_key also returns nil, nil.
	if err := p.Configure(map[string]any{"enabled": true}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}
	imgs, err = p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"tmdb": "603"},
	})
	if err != nil || imgs != nil {
		t.Fatalf("expected nil, nil without api_key; got %v, %v", imgs, err)
	}

	p.SetHTTPClient(nil) // no-op
}

func TestFanartConfigureValidationAndSecretClearing(t *testing.T) {
	p := New()
	if err := p.Configure(nil); err != nil {
		t.Fatalf("nil configure: %v", err)
	}
	if err := p.Configure(map[string]any{"base_url": "file:///etc/passwd"}); err == nil {
		t.Fatalf("expected invalid scheme error")
	}
	if err := p.Configure(map[string]any{"base_url": "http://127.0.0.1:8080"}); err == nil {
		t.Fatalf("expected loopback rejected without customClient")
	}

	if err := p.Configure(map[string]any{
		"enabled":    true,
		"priority":   float64(30),
		"base_url":   "https://fanart-mirror.invalid/v3/",
		"api_key":    "fanart-api-key",
		"client_key": "fanart-client-key",
		"user_agent": "AmbraFanart/1.0",
	}); err != nil {
		t.Fatalf("unexpected error on DNS-unresolvable host: %v", err)
	}
	cfg := p.DefaultConfig()
	if cfg["base_url"] != "https://fanart-mirror.invalid/v3" || cfg["api_key"] != "fanart-api-key" || cfg["client_key"] != "fanart-client-key" || cfg["priority"] != 30 {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	// Scheme downgrade clears both secrets if not resupplied.
	if err := p.Configure(map[string]any{
		"base_url": "http://fanart-mirror.invalid/v3",
		"priority": int64(31),
	}); err != nil {
		t.Fatalf("downgrade failed: %v", err)
	}
	cfg = p.DefaultConfig()
	if _, has := cfg["api_key"]; has {
		t.Fatalf("expected api_key cleared on downgrade")
	}
	if _, has := cfg["client_key"]; has {
		t.Fatalf("expected client_key cleared on downgrade")
	}

	// Host change clears both secrets if not resupplied.
	if err := p.Configure(map[string]any{
		"base_url":   "https://fanart-mirror.invalid/v3",
		"api_key":    "k1",
		"client_key": "c1",
	}); err != nil {
		t.Fatalf("resupply failed: %v", err)
	}
	if err := p.Configure(map[string]any{"base_url": "https://other-fanart.invalid/v3"}); err != nil {
		t.Fatalf("host change failed: %v", err)
	}
	cfg = p.DefaultConfig()
	if _, has := cfg["api_key"]; has {
		t.Fatalf("expected api_key cleared on host change")
	}
	if _, has := cfg["client_key"]; has {
		t.Fatalf("expected client_key cleared on host change")
	}

	// Empty base_url resets to defaultBaseURL.
	if err := p.Configure(map[string]any{"base_url": ""}); err != nil {
		t.Fatalf("reset failed: %v", err)
	}
	if p.DefaultConfig()["base_url"] != defaultBaseURL {
		t.Fatalf("expected reset to %s", defaultBaseURL)
	}
}

func TestFanartFetchMovieAndTVImages(t *testing.T) {
	var seenAPIKey, seenClientKey, seenUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAPIKey = r.Header.Get("api-key")
		seenClientKey = r.Header.Get("client-key")
		seenUA = r.Header.Get("User-Agent")

		switch r.URL.Path {
		case "/movies/603", "/movies/tt0133093":
			_, _ = w.Write([]byte(`{
				"hdmovielogo": [
					{"id": "1", "url": "http://assets.fanart.tv/fanart/movies/603/hdmovielogo/low.png", "lang": "en", "likes": "2"},
					{"id": "2", "url": "http://assets.fanart.tv/fanart/movies/603/hdmovielogo/high.png", "lang": "zh", "likes": "15"}
				],
				"movielogo": [
					{"id": "3", "url": "http://assets.fanart.tv/fanart/movies/603/hdmovielogo/high.png", "lang": "zh", "likes": "1"}
				],
				"moviebackground": [
					{"id": "4", "url": "https://assets.fanart.tv/fanart/movies/603/moviebackground/bg.jpg", "lang": "", "likes": "10"}
				],
				"movieposter": [
					{"id": "5", "url": "http://assets.fanart.tv/fanart/movies/603/movieposter/p1.jpg", "lang": "en", "likes": "5"}
				],
				"moviethumb": [
					{"id": "6", "url": "http://assets.fanart.tv/fanart/movies/603/moviethumb/t1.jpg", "lang": "en", "likes": "3"}
				],
				"moviebanner": [
					{"id": "7", "url": "http://assets.fanart.tv/fanart/movies/603/moviebanner/b1.jpg", "lang": "en", "likes": "4"}
				],
				"hdmovieclearart": [
					{"id": "8", "url": "http://assets.fanart.tv/fanart/movies/603/hdmovieclearart/a1.png", "lang": "en", "likes": "7"}
				],
				"moviedisc": [
					{"id": "9", "url": "http://assets.fanart.tv/fanart/movies/603/moviedisc/d1.png", "lang": "en", "likes": "6"}
				]
			}`))
		case "/tv/81189":
			_, _ = w.Write([]byte(`{
				"hdtvlogo": [
					{"id": "11", "url": "http://assets.fanart.tv/fanart/tv/81189/hdtvlogo/logo1.png", "lang": "en", "likes": "3"},
					{"id": "12", "url": "http://assets.fanart.tv/fanart/tv/81189/hdtvlogo/logo2.png", "lang": "en", "likes": "20"}
				],
				"showbackground": [
					{"id": "13", "url": "http://assets.fanart.tv/fanart/tv/81189/showbackground/bg1.jpg", "lang": "", "likes": "9"}
				],
				"tvposter": [
					{"id": "14", "url": "http://assets.fanart.tv/fanart/tv/81189/tvposter/p1.jpg", "lang": "en", "likes": "8"}
				],
				"tvthumb": [
					{"id": "15", "url": "http://assets.fanart.tv/fanart/tv/81189/tvthumb/t1.jpg", "lang": "en", "likes": "2"}
				],
				"tvbanner": [
					{"id": "16", "url": "http://assets.fanart.tv/fanart/tv/81189/tvbanner/b1.jpg", "lang": "en", "likes": "4"}
				],
				"hdclearart": [
					{"id": "17", "url": "http://assets.fanart.tv/fanart/tv/81189/hdclearart/a1.png", "lang": "en", "likes": "5"}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"enabled":    true,
		"base_url":   srv.URL,
		"api_key":    "my-api-key",
		"client_key": "my-client-key",
		"user_agent": "AmbraTest/1.0",
	}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	// Movie via TMDB ID.
	hits, err := p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"Tmdb": "603"},
	})
	if err != nil {
		t.Fatalf("FetchImages movie error: %v", err)
	}
	if len(hits) != 8 {
		t.Fatalf("expected 8 deduplicated movie hits, got %d: %+v", len(hits), hits)
	}
	if hits[0].Type != "Logo" || hits[0].Rating != 15 || hits[0].URL != "https://assets.fanart.tv/fanart/movies/603/hdmovielogo/high.png" {
		t.Fatalf("expected highest-likes Logo first with https normalized URL, got %+v", hits[0])
	}
	if hits[1].Type != "Logo" || hits[1].Rating != 2 {
		t.Fatalf("expected second Logo sorted by likes descending, got %+v", hits[1])
	}
	if seenAPIKey != "my-api-key" || seenClientKey != "my-client-key" || seenUA != "AmbraTest/1.0" {
		t.Fatalf("unexpected headers: api=%q client=%q ua=%q", seenAPIKey, seenClientKey, seenUA)
	}

	// Movie via IMDb ID.
	imdbHits, err := p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"imdb": "tt0133093"},
	})
	if err != nil || len(imdbHits) != 8 {
		t.Fatalf("expected 8 imdb movie hits, got %d, %v", len(imdbHits), err)
	}

	// TV via TVDB ID.
	tvHits, err := p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Series",
		ProviderIDs: map[string]string{"TVDB": "81189"},
	})
	if err != nil || len(tvHits) != 7 {
		t.Fatalf("expected 7 tv hits, got %d, %v", len(tvHits), err)
	}
	if tvHits[0].Type != "Logo" || tvHits[0].Rating != 20 || !strings.HasPrefix(tvHits[0].URL, "https://assets.fanart.tv/") {
		t.Fatalf("unexpected first tv hit: %+v", tvHits[0])
	}

	// Missing provider IDs or unsupported item type -> nil, nil.
	if h, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Movie"}); err != nil || h != nil {
		t.Fatalf("expected nil, nil when movie has no IDs")
	}
	if h, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Season"}); err != nil || h != nil {
		t.Fatalf("expected nil, nil when tv has no tvdb ID")
	}
	if h, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Audio"}); err != nil || h != nil {
		t.Fatalf("expected nil, nil for unsupported item type")
	}
}

func TestFanartErrorsRedactionAndHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/movies/404", "/tv/404":
			http.NotFound(w, r)
		case "/movies/500", "/tv/500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/movies/badjson", "/tv/badjson":
			_, _ = w.Write([]byte(`{bad`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"enabled":    true,
		"base_url":   srv.URL,
		"api_key":    "secret/api+key",
		"client_key": "secret/client+key",
	}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	if h, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Movie", ProviderIDs: map[string]string{"tmdb": "404"}}); err != nil || h != nil {
		t.Fatalf("expected nil, nil on movie 404")
	}
	if _, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Movie", ProviderIDs: map[string]string{"tmdb": "500"}}); err == nil {
		t.Fatalf("expected movie 500 error")
	}
	if _, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Movie", ProviderIDs: map[string]string{"tmdb": "badjson"}}); err == nil {
		t.Fatalf("expected movie decode error")
	}
	if h, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Episode", ProviderIDs: map[string]string{"tvdb": "404"}}); err != nil || h != nil {
		t.Fatalf("expected nil, nil on tv 404")
	}
	if _, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Series", ProviderIDs: map[string]string{"tvdb": "500"}}); err == nil {
		t.Fatalf("expected tv 500 error")
	}
	if _, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Series", ProviderIDs: map[string]string{"tvdb": "badjson"}}); err == nil {
		t.Fatalf("expected tv decode error")
	}

	// Secret redaction.
	uErr := &url.Error{Op: "Get", URL: "https://webservice.fanart.tv/v3/movies/1?k=" + url.QueryEscape("secret/api+key"), Err: context.Canceled}
	red := redactSecretError(uErr, "secret/api+key", "secret/client+key")
	if strings.Contains(red.Error(), "secret/api+key") || strings.Contains(red.Error(), url.QueryEscape("secret/api+key")) {
		t.Fatalf("secret leaked: %v", red)
	}
	if !errors.Is(red, context.Canceled) {
		t.Fatalf("expected context.Canceled unwrap")
	}
	if !errors.Is(redactSecretError(&url.Error{Op: "Get", URL: "https://x?k=s1", Err: context.DeadlineExceeded}, "s1"), context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded unwrap")
	}
	if strings.Contains(redactSecretError(fmt.Errorf("failed s1"), "s1").Error(), "s1") {
		t.Fatalf("expected plain secret redacted")
	}

	// Bounded read & origin checks.
	if _, err := readBounded(bytes.NewReader(make([]byte, 12)), 4); err == nil {
		t.Fatalf("expected readBounded error")
	}
	if !isSameOriginNoDowngrade("https://webservice.fanart.tv/v3", "https://webservice.fanart.tv/v3/movies/1") {
		t.Fatalf("expected same origin pass")
	}
	if isSameOriginNoDowngrade("https://webservice.fanart.tv/v3", "http://webservice.fanart.tv/v3/movies/1") {
		t.Fatalf("expected downgrade fail")
	}
	if isSameOriginNoDowngrade("https://webservice.fanart.tv/v3", "https://evil.test/v3/movies/1") {
		t.Fatalf("expected cross-origin fail")
	}
	if normalizeAssetURL("") != "" {
		t.Fatalf("expected empty normalizeAssetURL")
	}
}
