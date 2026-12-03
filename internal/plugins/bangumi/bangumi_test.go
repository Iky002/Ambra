package bangumi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestBangumiDefaultDisabledAndManifest(t *testing.T) {
	p := New()
	mf := p.Manifest()
	if mf.ID != "ambra.builtin.bangumi" || mf.Enabled || !mf.BuiltIn || mf.Priority != 38 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if len(mf.Kinds) != 2 || mf.Kinds[0] != plugins.KindMetadata || mf.Kinds[1] != plugins.KindImage {
		t.Fatalf("unexpected kinds: %+v", mf.Kinds)
	}

	cfg := p.DefaultConfig()
	if cfg["enabled"] != false || cfg["priority"] != 38 || cfg["base_url"] != defaultBaseURL || cfg["user_agent"] != defaultUserAgent {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
	if _, has := cfg["access_token"]; has {
		t.Fatalf("expected access_token omitted when empty")
	}

	meta, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series", Title: "葬送的芙莉莲"})
	if err != nil || meta != nil {
		t.Fatalf("expected nil, nil when disabled; got %v, %v", meta, err)
	}
	imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Series", Title: "葬送的芙莉莲"})
	if err != nil || imgs != nil {
		t.Fatalf("expected nil, nil when disabled; got %v, %v", imgs, err)
	}

	p.SetHTTPClient(nil) // no-op
}

func TestBangumiConfigureValidationAndSecretClearing(t *testing.T) {
	p := New()
	if err := p.Configure(nil); err != nil {
		t.Fatalf("nil configure: %v", err)
	}
	if err := p.Configure(map[string]any{"base_url": "javascript:alert(1)"}); err == nil {
		t.Fatalf("expected invalid scheme error")
	}
	if err := p.Configure(map[string]any{"base_url": "http://127.0.0.1:9000"}); err == nil {
		t.Fatalf("expected loopback rejected without customClient")
	}

	if err := p.Configure(map[string]any{
		"enabled":      true,
		"priority":     float64(20),
		"base_url":     "https://bgm-mirror.invalid/v0/",
		"access_token": "bgm-secret-token",
		"user_agent":   "AmbraCustom/1.0",
	}); err != nil {
		t.Fatalf("unexpected error on DNS-unresolvable host: %v", err)
	}
	cfg := p.DefaultConfig()
	if cfg["base_url"] != "https://bgm-mirror.invalid/v0" || cfg["access_token"] != "bgm-secret-token" || cfg["priority"] != 20 {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	// Scheme downgrade clears access_token if not resupplied.
	if err := p.Configure(map[string]any{
		"base_url": "http://bgm-mirror.invalid/v0",
		"priority": int64(21),
	}); err != nil {
		t.Fatalf("downgrade failed: %v", err)
	}
	if _, has := p.DefaultConfig()["access_token"]; has {
		t.Fatalf("expected access_token cleared on https->http downgrade")
	}

	// Host change clears access_token unless resupplied.
	if err := p.Configure(map[string]any{
		"base_url": "https://bgm-mirror.invalid/v0",
		"token":    "tok-2",
	}); err != nil {
		t.Fatalf("resupply failed: %v", err)
	}
	if err := p.Configure(map[string]any{"base_url": "https://other-bgm.invalid/v0"}); err != nil {
		t.Fatalf("host change failed: %v", err)
	}
	if _, has := p.DefaultConfig()["access_token"]; has {
		t.Fatalf("expected access_token cleared on host change")
	}

	// Empty base_url resets to defaultBaseURL.
	if err := p.Configure(map[string]any{"base_url": ""}); err != nil {
		t.Fatalf("reset base_url failed: %v", err)
	}
	if p.DefaultConfig()["base_url"] != defaultBaseURL {
		t.Fatalf("expected reset to %s", defaultBaseURL)
	}
}

func TestBangumiSearchSubjectEpisodeAndImages(t *testing.T) {
	var seenAuth, seenUA string
	var seenSearchType []int
	var seenEpTypes []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenUA = r.Header.Get("User-Agent")

		switch r.URL.Path {
		case "/search/subjects":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var req bgmSearchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seenSearchType = req.Filter.Type
			_, _ = w.Write([]byte(`{
				"data": [
					{"id": 100, "name": "Other Anime", "name_cn": "其他番剧", "date": "2020-01-01", "score": 7.0},
					{"id": 400602, "name": "葬送のフリーレン", "name_cn": "葬送的芙莉莲", "date": "2023-09-29", "score": 8.8}
				]
			}`))
		case "/subjects/400602":
			_, _ = w.Write([]byte(`{
				"id": 400602,
				"name": "葬送のフリーレン",
				"name_cn": "葬送的芙莉莲",
				"summary": "打倒魔王之后的奇幻旅途。",
				"date": "2023-09-29",
				"rating": {"score": 8.8},
				"tags": [
					{"name": "奇幻", "count": 500},
					{"name": "治愈", "count": 450},
					{"name": "MADHOUSE", "count": 400},
					{"name": "漫改", "count": 350},
					{"name": "冒险", "count": 300},
					{"name": "公路片", "count": 250},
					{"name": "2023年10月", "count": 200},
					{"name": "神作", "count": 150},
					{"name": "第九个标签应被截断", "count": 10}
				],
				"images": {
					"large": "https://lain.bgm.tv/pic/cover/l/400602.jpg",
					"common": "https://lain.bgm.tv/pic/cover/c/400602.jpg",
					"medium": "https://lain.bgm.tv/pic/cover/m/400602.jpg"
				}
			}`))
		case "/episodes":
			seenEpTypes = append(seenEpTypes, r.URL.Query().Get("type"))
			if r.URL.Query().Get("type") == "1" {
				_, _ = w.Write([]byte(`{
					"data": [
						{"id": 9001, "type": 1, "name": "Special 1", "name_cn": "特别篇1", "sort": 1, "ep": 1, "airdate": "2023-10-01", "desc": "特别篇简介"}
					]
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"data": [
					{"id": 8001, "type": 0, "name": "冒険の終わり", "name_cn": "冒险的终点", "sort": 1, "ep": 1, "airdate": "2023-09-29", "desc": "第一集简介"},
					{"id": 8002, "type": 0, "name": "別に魔法じゃなくたって…", "name_cn": "", "sort": 2, "ep": 2, "airdate": "2023-09-29", "desc": "第二集简介"}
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
		"enabled":      true,
		"base_url":     srv.URL,
		"access_token": "bgm-token-123",
		"user_agent":   "AmbraTest/1.0",
	}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	// Series search + subject fetch.
	meta, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType: "Series",
		Title:    "葬送的芙莉莲",
		Year:     2023,
	})
	if err != nil || meta == nil {
		t.Fatalf("FetchMetadata failed: %v, %v", meta, err)
	}
	if meta.Name != "葬送的芙莉莲" || meta.OriginalTitle != "葬送のフリーレン" || meta.Year != 2023 || meta.CommunityRating != 8.8 {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if len(meta.Tags) != 8 || meta.Tags[0] != "奇幻" {
		t.Fatalf("expected top 8 tags sorted by count, got %+v", meta.Tags)
	}
	if meta.ProviderIDs["Bangumi"] != "400602" || meta.PosterURL != "https://lain.bgm.tv/pic/cover/l/400602.jpg" {
		t.Fatalf("unexpected ids/poster: %+v", meta)
	}
	if seenAuth != "Bearer bgm-token-123" || seenUA != "AmbraTest/1.0" || len(seenSearchType) != 1 || seenSearchType[0] != 2 {
		t.Fatalf("unexpected request details: auth=%q ua=%q type=%v", seenAuth, seenUA, seenSearchType)
	}

	// Normal episode fetch (type=0).
	epMeta, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		ProviderIDs:   map[string]string{"bgm": "400602"},
	})
	if err != nil || epMeta == nil {
		t.Fatalf("episode fetch failed: %v, %v", epMeta, err)
	}
	if epMeta.Name != "別に魔法じゃなくたって…" || epMeta.Overview != "第二集简介" || epMeta.ProviderIDs["Bangumi"] != "400602" {
		t.Fatalf("unexpected episode meta: %+v", epMeta)
	}

	// Special episode fetch (SeasonNumber == 0 -> type=1).
	spMeta, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  0,
		EpisodeNumber: 1,
		ProviderIDs:   map[string]string{"Bangumi": "400602"},
	})
	if err != nil || spMeta == nil || spMeta.Name != "特别篇1" {
		t.Fatalf("special episode fetch failed: %+v, %v", spMeta, err)
	}
	if len(seenEpTypes) != 2 || seenEpTypes[0] != "0" || seenEpTypes[1] != "1" {
		t.Fatalf("unexpected episode types queried: %v", seenEpTypes)
	}

	// Missing episode number returns nil, nil.
	missingEp, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{
		ItemType:      "Episode",
		SeasonNumber:  1,
		EpisodeNumber: 99,
		ProviderIDs:   map[string]string{"bgm": "400602"},
	})
	if err != nil || missingEp != nil {
		t.Fatalf("expected nil, nil for unmatched episode; got %v, %v", missingEp, err)
	}

	// FetchImages.
	imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{
		ItemType:    "Series",
		ProviderIDs: map[string]string{"bangumi": "400602"},
	})
	if err != nil || len(imgs) != 1 || imgs[0].Type != "Primary" || imgs[0].URL != "https://lain.bgm.tv/pic/cover/l/400602.jpg" {
		t.Fatalf("unexpected FetchImages: %+v, %v", imgs, err)
	}
}

func TestBangumiErrorsRedactionAndHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subjects/404":
			http.NotFound(w, r)
		case "/subjects/500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/subjects/badjson":
			_, _ = w.Write([]byte(`{bad`))
		case "/subjects/noimg":
			_, _ = w.Write([]byte(`{"id": 1, "name": "NoImg"}`))
		case "/episodes":
			w.WriteHeader(http.StatusBadGateway)
		case "/search/subjects":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{"enabled": true, "base_url": srv.URL, "access_token": "tok/secret+1"}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	if res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series", ProviderIDs: map[string]string{"bangumi": "404"}}); err != nil || res != nil {
		t.Fatalf("expected nil, nil on 404; got %v, %v", res, err)
	}
	if _, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series", ProviderIDs: map[string]string{"bangumi": "500"}}); err == nil {
		t.Fatalf("expected 500 error")
	}
	if _, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series", ProviderIDs: map[string]string{"bangumi": "badjson"}}); err == nil {
		t.Fatalf("expected decode error")
	}
	if _, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Episode", SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"bangumi": "1"}}); err == nil {
		t.Fatalf("expected episodes 502 error")
	}
	if _, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series", Title: "searchfail"}); err == nil {
		t.Fatalf("expected search 503 error")
	}
	if imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Series", ProviderIDs: map[string]string{"bangumi": "noimg"}}); err != nil || imgs != nil {
		t.Fatalf("expected nil, nil when subject has no images; got %v, %v", imgs, err)
	}
	if res, err := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series"}); err != nil || res != nil {
		t.Fatalf("expected nil, nil on empty query")
	}

	// Secret redaction.
	uErr := &url.Error{Op: "Get", URL: "https://api.bgm.tv/v0?t=" + url.QueryEscape("tok/secret+1"), Err: context.Canceled}
	red := redactSecretError(uErr, "tok/secret+1")
	if strings.Contains(red.Error(), "tok/secret+1") || strings.Contains(red.Error(), url.QueryEscape("tok/secret+1")) {
		t.Fatalf("secret leaked: %v", red)
	}
	if !errors.Is(red, context.Canceled) {
		t.Fatalf("expected context.Canceled unwrap")
	}
	if !errors.Is(redactSecretError(&url.Error{Op: "Get", URL: "https://x?s=abc", Err: context.DeadlineExceeded}, "abc"), context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded unwrap")
	}
	if strings.Contains(redactSecretError(fmt.Errorf("err abc"), "abc").Error(), "abc") {
		t.Fatalf("expected plain secret redacted")
	}

	// Bounded read & origin checks.
	if _, err := readBounded(bytes.NewReader(make([]byte, 12)), 4); err == nil {
		t.Fatalf("expected readBounded error")
	}
	if !isSameOriginNoDowngrade("https://api.bgm.tv/v0", "https://api.bgm.tv/v0/subjects/1") {
		t.Fatalf("expected same origin https pass")
	}
	if isSameOriginNoDowngrade("https://api.bgm.tv/v0", "http://api.bgm.tv/v0/subjects/1") {
		t.Fatalf("expected downgrade fail")
	}
	if isSameOriginNoDowngrade("https://api.bgm.tv/v0", "https://evil.test/v0") {
		t.Fatalf("expected cross-origin fail")
	}

	// Candidate scoring edge cases.
	items := []bgmSearchItem{
		{ID: 0, Name: "Invalid"},
		{ID: 10, Name: "Frieren", NameCN: "芙莉莲", Date: "2022-01-01", Score: 8.0},
		{ID: 20, Name: "Something Else", NameCN: "其他", Date: "2023-01-01", Score: 6.0},
	}
	if got := pickBestSubject(items, "other", "Frieren", 2023); got != "10" {
		t.Fatalf("expected 10, got %s", got)
	}
	if got := pickBestSubject(nil, "a", "b", 2023); got != "" {
		t.Fatalf("expected empty for nil items")
	}

	// Additional edge cases for coverage.
	if err := p.Configure(map[string]any{"priority": 19}); err != nil {
		t.Fatalf("int priority configure failed: %v", err)
	}
	if _, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Series", ProviderIDs: map[string]string{"bangumi": "500"}}); err == nil {
		t.Fatalf("expected FetchImages error on 500")
	}
	if imgs, err := p.FetchImages(context.Background(), plugins.MediaQuery{ItemType: "Series"}); err != nil || imgs != nil {
		t.Fatalf("expected nil, nil on empty FetchImages query")
	}
	if parseDateYear("20") != 0 || parseDateYear("abcd-01-01") != 0 {
		t.Fatalf("expected 0 for invalid date year")
	}
	if lookupProviderID(map[string]string{"tmdb": "1"}, "bangumi") != "" {
		t.Fatalf("expected empty lookupProviderID")
	}
	if redactSecretError(nil, "s") != nil {
		t.Fatalf("expected nil error")
	}
	if redactSecretError(errors.New("plain"), "", "other").Error() != "plain" {
		t.Fatalf("expected unchanged error")
	}
	if isSameOriginNoDowngrade("://bad", "https://a.com") || isSameOriginNoDowngrade("ftp://a.com", "https://a.com") || isSameOriginNoDowngrade("https://a.com", "ftp://a.com") {
		t.Fatalf("expected invalid origin checks to fail")
	}
	if urlHostLower("://bad") != "" {
		t.Fatalf("expected empty urlHostLower")
	}
	noNameCN := subjectToMetadata(&bgmSubject{
		Name: "FallbackJP",
		Tags: []bgmTag{{Name: ""}, {Name: "dup", Count: 5}, {Name: "dup", Count: 1}},
	}, "999")
	if noNameCN.Name != "FallbackJP" || noNameCN.ProviderIDs["Bangumi"] != "999" || len(noNameCN.Tags) != 1 {
		t.Fatalf("unexpected subjectToMetadata fallback: %+v", noNameCN)
	}
	var emptySub bgmSubject
	if emptySub.posterThumbURL() != "" {
		t.Fatalf("expected empty posterThumbURL")
	}

	// Search 404, search bad JSON, episodes 404, episodes bad JSON.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/subjects":
			var req bgmSearchRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Keyword == "404" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{bad`))
		case "/episodes":
			if r.URL.Query().Get("subject_id") == "404" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{bad`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()
	p2 := New()
	p2.SetHTTPClient(srv2.Client())
	_ = p2.Configure(map[string]any{"enabled": true, "base_url": srv2.URL})
	if res, err := p2.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series", Title: "404"}); err != nil || res != nil {
		t.Fatalf("expected nil, nil on search 404; got %v, %v", res, err)
	}
	if _, err := p2.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Series", Title: "badjson"}); err == nil {
		t.Fatalf("expected decode error on bad search JSON")
	}
	if res, err := p2.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Episode", SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"bangumi": "404"}}); err != nil || res != nil {
		t.Fatalf("expected nil, nil on episodes 404; got %v, %v", res, err)
	}
	if _, err := p2.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Episode", SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"bangumi": "bad"}}); err == nil {
		t.Fatalf("expected decode error on bad episodes JSON")
	}
}
