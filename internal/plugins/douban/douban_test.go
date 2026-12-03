package douban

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

func TestDoubanDefaultDisabledAndManifest(t *testing.T) {
	p := New()
	mf := p.Manifest()
	if mf.ID != "ambra.builtin.douban" || mf.Enabled || !mf.BuiltIn || mf.Priority != 35 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if len(mf.Kinds) != 2 || mf.Kinds[0] != plugins.KindMetadata || mf.Kinds[1] != plugins.KindImage {
		t.Fatalf("unexpected kinds: %+v", mf.Kinds)
	}

	cfg := p.DefaultConfig()
	if cfg["enabled"] != false || cfg["priority"] != 35 || cfg["base_url"] != defaultBaseURL || cfg["user_agent"] != defaultUserAgent {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
	if _, has := cfg["api_key"]; has {
		t.Fatalf("expected api_key omitted when empty")
	}

	// Disabled plugin must return nil, nil.
	meta, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", Title: "流浪地球"})
	if err != nil || meta != nil {
		t.Fatalf("expected nil, nil when disabled; got %v, %v", meta, err)
	}
	imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Movie", Title: "流浪地球"})
	if err != nil || imgs != nil {
		t.Fatalf("expected nil, nil when disabled; got %v, %v", imgs, err)
	}

	p.SetHTTPClient(nil) // no-op
}

func TestDoubanConfigureValidationAndSecretClearing(t *testing.T) {
	p := New()
	if err := p.Configure(nil); err != nil {
		t.Fatalf("nil configure: %v", err)
	}
	if err := p.Configure(map[string]any{"base_url": "ftp://example.com"}); err == nil {
		t.Fatalf("expected invalid scheme error")
	}
	if err := p.Configure(map[string]any{"base_url": "https://"}); err == nil {
		t.Fatalf("expected empty host error")
	}
	if err := p.Configure(map[string]any{"base_url": "http://127.0.0.1:8080"}); err == nil {
		t.Fatalf("expected loopback base_url to be rejected without customClient")
	}

	// Offline/unresolvable DNS host should be tolerated.
	if err := p.Configure(map[string]any{
		"enabled":    true,
		"priority":   float64(22),
		"base_url":   "https://douban-proxy.invalid/api/v2/",
		"api_key":    "secret-key-1",
		"cookie":     "dbcl2=secret-cookie",
		"user_agent": "CustomUA/2.0",
	}); err != nil {
		t.Fatalf("unexpected error on DNS-unresolvable host: %v", err)
	}
	cfg := p.DefaultConfig()
	if cfg["base_url"] != "https://douban-proxy.invalid/api/v2" || cfg["api_key"] != "secret-key-1" || cfg["cookie"] != "dbcl2=secret-cookie" || cfg["priority"] != 22 {
		t.Fatalf("unexpected config after set: %+v", cfg)
	}

	// Scheme downgrade (https -> http) on same host clears secrets if not resupplied.
	if err := p.Configure(map[string]any{
		"base_url": "http://douban-proxy.invalid/api/v2",
		"priority": int64(25),
	}); err != nil {
		t.Fatalf("downgrade configure failed: %v", err)
	}
	cfg = p.DefaultConfig()
	if _, has := cfg["api_key"]; has {
		t.Fatalf("expected api_key cleared on https->http downgrade")
	}
	if _, has := cfg["cookie"]; has {
		t.Fatalf("expected cookie cleared on https->http downgrade")
	}

	// Host change clears secrets unless explicitly resupplied.
	if err := p.Configure(map[string]any{
		"base_url": "https://douban-proxy.invalid/api/v2",
		"api_key":  "key-a",
		"cookie":   "cookie-a",
	}); err != nil {
		t.Fatalf("resupply failed: %v", err)
	}
	if err := p.Configure(map[string]any{
		"base_url": "https://other-proxy.invalid/api/v2",
	}); err != nil {
		t.Fatalf("host change failed: %v", err)
	}
	cfg = p.DefaultConfig()
	if _, has := cfg["api_key"]; has {
		t.Fatalf("expected api_key cleared on host change")
	}
	if _, has := cfg["cookie"]; has {
		t.Fatalf("expected cookie cleared on host change")
	}

	// Empty base_url resets to defaultBaseURL.
	if err := p.Configure(map[string]any{"base_url": ""}); err != nil {
		t.Fatalf("reset base_url failed: %v", err)
	}
	if p.DefaultConfig()["base_url"] != defaultBaseURL {
		t.Fatalf("expected base_url reset to %s, got %v", defaultBaseURL, p.DefaultConfig()["base_url"])
	}
}

func TestDoubanFetchMetadataAndImagesFrodo(t *testing.T) {
	var seenAPIKey, seenCookie, seenUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAPIKey = r.Header.Get("X-Api-Key")
		seenCookie = r.Header.Get("Cookie")
		seenUA = r.Header.Get("User-Agent")

		switch r.URL.Path {
		case "/search/weixin":
			_, _ = w.Write([]byte(`{
				"items": [
					{"target_id": "111", "target": {"id": "111", "title": "流浪地球", "year": "2019"}},
					{"target_id": "222", "target": {"id": "222", "title": "流浪地球2", "year": "2023"}}
				]
			}`))
		case "/movie/222":
			_, _ = w.Write([]byte(`{
				"id": "222",
				"title": "流浪地球2",
				"original_title": "The Wandering Earth II",
				"intro": "太阳即将毁灭，人类在地球表面建造出巨大的推进器。",
				"year": "2023",
				"pubdate": ["2023-01-22(中国大陆)"],
				"rating": {"value": 8.3},
				"genres": ["科幻", "冒险", "灾难"],
				"countries": ["中国大陆"],
				"directors": [{"name": "郭帆", "avatar": {"normal": "https://img.doubanio.com/d1.jpg"}}],
				"actors": [{"name": "吴京", "avatar": {"normal": "https://img.doubanio.com/a1.jpg"}}, {"name": "刘德华", "avatars": {"large": "https://img.doubanio.com/a2.jpg"}}],
				"pic": {"large": "https://img.doubanio.com/poster_l.jpg", "normal": "https://img.doubanio.com/poster_n.jpg"},
				"tags": [{"name": "国产科幻"}, {"name": "硬核"}],
				"imdb": "tt13539646",
				"photos": [{"image": {"large": {"url": "https://img.doubanio.com/bg_detail.jpg"}}}]
			}`))
		case "/movie/222/photos":
			_, _ = w.Write([]byte(`{
				"photos": [
					{"image": {"large": {"url": "https://img.doubanio.com/bg_detail.jpg", "width": 1920, "height": 1080}}},
					{"image": {"large": {"url": "https://img.doubanio.com/bg_extra.jpg", "width": 1920, "height": 1080}, "normal": {"url": "https://img.doubanio.com/bg_extra_n.jpg"}}},
					{"cover": "https://img.doubanio.com/bg_cover.jpg", "thumb": "https://img.doubanio.com/bg_cover_t.jpg"}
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
		"api_key":    "test-api-key",
		"cookie":     "bid=xyz",
		"user_agent": "AmbraTest/1.0",
	}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	meta, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType: "Movie",
		Title:    "流浪地球2",
		Year:     2023,
	})
	if err != nil {
		t.Fatalf("FetchMetadata error: %v", err)
	}
	if meta == nil || meta.Name != "流浪地球2" || meta.OriginalTitle != "The Wandering Earth II" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if meta.Year != 2023 || meta.PremiereDate != "2023-01-22" || meta.CommunityRating != 8.3 {
		t.Fatalf("unexpected date/rating: %+v", meta)
	}
	if meta.ProviderIDs["Douban"] != "222" || meta.ProviderIDs["Imdb"] != "tt13539646" {
		t.Fatalf("unexpected provider IDs: %+v", meta.ProviderIDs)
	}
	if len(meta.People) != 3 || meta.People[0].Type != "Director" || meta.People[1].Type != "Actor" {
		t.Fatalf("unexpected people: %+v", meta.People)
	}
	if meta.PosterURL != "https://img.doubanio.com/poster_l.jpg" || meta.BackdropURL != "https://img.doubanio.com/bg_detail.jpg" {
		t.Fatalf("unexpected artwork urls: poster=%s backdrop=%s", meta.PosterURL, meta.BackdropURL)
	}
	if seenAPIKey != "test-api-key" || seenCookie != "bid=xyz" || seenUA != "AmbraTest/1.0" {
		t.Fatalf("unexpected headers: key=%q cookie=%q ua=%q", seenAPIKey, seenCookie, seenUA)
	}

	imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Movie",
		ProviderIDs: map[string]string{"DOUBAN": "222"},
	})
	if err != nil {
		t.Fatalf("FetchImages error: %v", err)
	}
	if len(imgs) != 4 {
		t.Fatalf("expected 4 deduplicated image hits, got %d: %+v", len(imgs), imgs)
	}
	if imgs[0].Type != "Primary" || imgs[1].Type != "Backdrop" || imgs[2].Width != 1920 {
		t.Fatalf("unexpected image hits: %+v", imgs)
	}
}

func TestDoubanMirrorSearchAndTVFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/weixin":
			http.NotFound(w, r)
		case "/search/movie":
			_, _ = w.Write([]byte(`{
				"subjects": [
					{"id": "35196946", "title": "三体", "year": "2023"}
				]
			}`))
		case "/tv/35196946":
			http.NotFound(w, r)
		case "/movie/35196946":
			_, _ = w.Write([]byte(`{
				"id": "35196946",
				"title": "三体",
				"summary": "纳米科学家汪淼进入神秘游戏。",
				"pubdate": "2023-01-15(中国大陆)",
				"rating": {"average": 8.7},
				"genres": ["科幻", "悬疑"],
				"cover_url": "https://img.doubanio.com/santi.jpg",
				"backdrop_url": "https://img.doubanio.com/santi_bg.jpg",
				"tags": ["硬科幻", "国产剧"]
			}`))
		case "/tv/35196946/photos":
			http.NotFound(w, r)
		case "/movie/35196946/photos":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{"enabled": true, "base_url": srv.URL}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	meta, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType: "Series",
		Title:    "三体",
		Year:     2023,
	})
	if err != nil || meta == nil {
		t.Fatalf("expected metadata via mirror+TV fallback, got %v, %v", meta, err)
	}
	if meta.Year != 2023 || meta.CommunityRating != 8.7 || meta.Overview == "" || meta.PosterURL != "https://img.doubanio.com/santi.jpg" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Series",
		ProviderIDs: map[string]string{"douban": "35196946"},
	})
	if err != nil || len(imgs) != 2 {
		t.Fatalf("expected 2 detail image hits even when photos 404, got %d, %v", len(imgs), err)
	}
}

func TestDoubanErrorsRedactionAndHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/movie/500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/movie/badjson":
			_, _ = w.Write([]byte(`{invalid`))
		case "/movie/404":
			http.NotFound(w, r)
		case "/search/weixin":
			w.WriteHeader(http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"enabled":  true,
		"base_url": srv.URL,
		"api_key":  "super/secret+key",
		"cookie":   "session=mycookie",
	}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	if _, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", ProviderIDs: map[string]string{"douban": "500"}}); err == nil {
		t.Fatalf("expected 500 error")
	}
	if _, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", ProviderIDs: map[string]string{"douban": "badjson"}}); err == nil {
		t.Fatalf("expected decode error")
	}
	if res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", ProviderIDs: map[string]string{"douban": "404"}}); err != nil || res != nil {
		t.Fatalf("expected nil, nil on 404; got %v, %v", res, err)
	}
	if _, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", Title: "fail"}); err == nil {
		t.Fatalf("expected 502 search error")
	}
	if res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie"}); err != nil || res != nil {
		t.Fatalf("expected nil, nil on empty query; got %v, %v", res, err)
	}

	// Secret redaction on *url.Error (including URL-escaped secret and context.Canceled).
	uErr := &url.Error{
		Op:  "Get",
		URL: "https://frodo.douban.com/api/v2/movie/1?apikey=" + url.QueryEscape("super/secret+key"),
		Err: context.Canceled,
	}
	redacted := redactSecretError(uErr, "super/secret+key", "session=mycookie")
	if strings.Contains(redacted.Error(), "super/secret+key") || strings.Contains(redacted.Error(), url.QueryEscape("super/secret+key")) {
		t.Fatalf("secret leaked in error: %v", redacted)
	}
	if !errors.Is(redacted, context.Canceled) {
		t.Fatalf("expected context.Canceled unwrap")
	}

	uErrDeadline := &url.Error{Op: "Get", URL: "https://example.com?k=secret123", Err: context.DeadlineExceeded}
	redDeadline := redactSecretError(uErrDeadline, "secret123")
	if !errors.Is(redDeadline, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded unwrap")
	}

	plainRedacted := redactSecretError(fmt.Errorf("failed with token=secret123"), "secret123")
	if strings.Contains(plainRedacted.Error(), "secret123") {
		t.Fatalf("plain secret leaked: %v", plainRedacted)
	}

	// Bounded read check.
	if _, err := readBounded(bytes.NewReader(make([]byte, 10)), 8); err == nil {
		t.Fatalf("expected readBounded error on oversized body")
	}

	// Same-origin non-downgrade checks.
	if !isSameOriginNoDowngrade("https://frodo.douban.com/api/v2", "https://frodo.douban.com/api/v2/movie/1") {
		t.Fatalf("expected same origin https to pass")
	}
	if isSameOriginNoDowngrade("https://frodo.douban.com/api/v2", "http://frodo.douban.com/api/v2/movie/1") {
		t.Fatalf("expected https->http downgrade to fail")
	}
	if isSameOriginNoDowngrade("https://frodo.douban.com/api/v2", "https://evil.example/movie/1") {
		t.Fatalf("expected cross-origin to fail")
	}
	if isSameOriginNoDowngrade("ftp://frodo.douban.com", "https://frodo.douban.com") {
		t.Fatalf("expected non-http scheme to fail")
	}

	// Candidate scoring edge cases.
	cands := []searchCandidate{
		{ID: "1", Title: "Other Movie", Year: 2020},
		{ID: "2", Title: "The Wandering Earth", Year: 2022},
		{ID: "3", Title: "Wandering", Year: 2023},
	}
	if got := pickBestCandidate(cands, "Unmatched", "The Wandering Earth", 2023); got != "2" {
		t.Fatalf("expected candidate 2, got %s", got)
	}
	if got := pickBestCandidate(nil, "a", "b", 2023); got != "" {
		t.Fatalf("expected empty for nil candidates")
	}

	// Additional edge cases: empty/duplicate strings, int priority, 404 search fallback, decode errors, empty photo/person/detail fields.
	if err := p.Configure(map[string]any{"priority": 18}); err != nil {
		t.Fatalf("int priority configure failed: %v", err)
	}
	if _, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Movie", ProviderIDs: map[string]string{"douban": "500"}}); err == nil {
		t.Fatalf("expected FetchImages error on 500")
	}
	if imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Movie"}); err != nil || imgs != nil {
		t.Fatalf("expected nil, nil on empty FetchImages query")
	}
	if got := dedupeStrings([]string{"a", " ", "a", "b"}); len(got) != 2 {
		t.Fatalf("unexpected dedupeStrings: %v", got)
	}
	if got := dedupeStrings(nil); got != nil {
		t.Fatalf("expected nil dedupeStrings")
	}
	if got := extractPremiereDate([]string{"unknown"}); got != "" {
		t.Fatalf("expected empty premiere date, got %q", got)
	}
	if got := lookupProviderID(map[string]string{"imdb": "tt1"}, "douban"); got != "" {
		t.Fatalf("expected empty lookupProviderID")
	}
	if redactSecretError(nil, "s") != nil {
		t.Fatalf("expected nil error")
	}
	if redactSecretError(errors.New("plain"), "", "other").Error() != "plain" {
		t.Fatalf("expected unchanged error")
	}
	if isSameOriginNoDowngrade("://bad", "https://a.com") || isSameOriginNoDowngrade("https://a.com", "ftp://a.com") {
		t.Fatalf("expected invalid origin checks to fail")
	}
	if urlHostLower("://bad") != "" {
		t.Fatalf("expected empty urlHostLower on invalid url")
	}

	// Detail with empty fields, empty director/actor names, and >maxActors.
	emptyDetail := &doubanSubjectDetail{
		Directors: []doubanPerson{{Name: ""}},
		Actors:    make([]doubanPerson, maxActors+2),
		Photos:    []doubanPhoto{{Image: struct {
			Large struct {
				URL    string `json:"url"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
			} `json:"large"`
			Normal struct {
				URL    string `json:"url"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
			} `json:"normal"`
		}{Normal: struct {
			URL    string `json:"url"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		}{URL: "https://img.doubanio.com/n.jpg", Width: 640, Height: 360}}}},
	}
	for i := range emptyDetail.Actors {
		emptyDetail.Actors[i] = doubanPerson{Name: fmt.Sprintf("Actor%d", i)}
	}
	emptyDetail.Actors[0].Name = ""
	metaRes := detailToMetadata(emptyDetail, "fallback-id")
	if metaRes.ProviderIDs["Douban"] != "fallback-id" || len(metaRes.People) != maxActors-1 {
		t.Fatalf("unexpected detailToMetadata edge result: %+v", metaRes)
	}
	if emptyDetail.posterURL() != "" || emptyDetail.posterThumbURL() != "" {
		t.Fatalf("expected empty poster urls")
	}
	if emptyDetail.Photos[0].thumbURL() != "https://img.doubanio.com/n.jpg" {
		t.Fatalf("unexpected photo thumbURL")
	}
	var blankPhoto doubanPhoto
	if u, _, _ := blankPhoto.bestURL(); u != "" || blankPhoto.thumbURL() != "" {
		t.Fatalf("expected empty blankPhoto urls")
	}
	var blankPerson doubanPerson
	if blankPerson.imageURL() != "" {
		t.Fatalf("expected empty blankPerson imageURL")
	}

	// Search 404 fallback returning 404 and bad JSON.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/weixin":
			http.NotFound(w, r)
		case "/search/movie":
			if r.URL.Query().Get("q") == "badjson" {
				_, _ = w.Write([]byte(`{bad`))
				return
			}
			http.NotFound(w, r)
		case "/movie/1/photos":
			_, _ = w.Write([]byte(`{bad`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()
	p2 := New()
	p2.SetHTTPClient(srv2.Client())
	_ = p2.Configure(map[string]any{"enabled": true, "base_url": srv2.URL})
	if res, err := p2.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", Title: "missing"}); err != nil || res != nil {
		t.Fatalf("expected nil, nil when both search endpoints 404; got %v, %v", res, err)
	}
	if _, err := p2.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", Title: "badjson"}); err == nil {
		t.Fatalf("expected decode error on bad search JSON")
	}
	if _, err := p2.fetchSubjectPhotos(context.Background(), p2.snapshot(), "1", false); err == nil {
		t.Fatalf("expected decode error on bad photos JSON")
	}
}
