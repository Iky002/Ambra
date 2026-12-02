package subtitles

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestOpenSubtitlesProviderLifecycleSearchAuthAndDownload(t *testing.T) {
	ctx := context.Background()
	p := NewOpenSubtitles()
	p.SetHTTPClient(nil) // no-op safety check

	mf := p.Manifest()
	if mf.ID != "ambra.builtin.opensubtitles" || mf.Enabled || !mf.BuiltIn || mf.Priority != 25 {
		t.Fatalf("unexpected initial manifest: %+v", mf)
	}
	if err := p.Configure(nil); err != nil {
		t.Fatal(err)
	}
	// Disabled -> nil, nil
	if hits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "The Matrix"}); err != nil || hits != nil {
		t.Fatalf("expected nil hits when disabled, got %+v %v", hits, err)
	}
	if _, err := p.DownloadSubtitle(ctx, "123"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when disabled, got %v", err)
	}

	var loginCalls atomic.Int32
	var downloadCalls atomic.Int32
	var lastSearchQuery string

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/subtitles":
			if r.Header.Get("Api-Key") != "os-test-key" {
				http.Error(w, "bad api key", http.StatusForbidden)
				return
			}
			lastSearchQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id": "sub-1",
						"attributes": map[string]any{
							"language":           "zh-cn",
							"download_count":     120,
							"new_download_count": 150,
							"ratings":            9.1,
							"release":            "The.Matrix.1999.1080p",
							"comments":           "BluRay sync",
							"moviehash_match":    true,
							"uploader":           map[string]any{"name": "SubMaker"},
							"files": []map[string]any{
								{"file_id": 7788, "file_name": "The.Matrix.1999.chs.ass"},
							},
						},
					},
				},
			})

		case "/api/v1/login":
			n := loginCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "expired-jwt"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "fresh-jwt"})

		case "/api/v1/download":
			var body struct {
				FileID int64 `json:"file_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.FileID == 4040 {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			dc := downloadCalls.Add(1)
			if dc == 1 && r.Header.Get("Authorization") == "Bearer expired-jwt" {
				http.Error(w, "token expired", http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer fresh-jwt" {
				http.Error(w, "missing fresh jwt", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"link":      srvURL + "/files/matrix.chs.ass.gz",
				"file_name": "The.Matrix.1999.chs.ass.gz",
			})

		case "/files/matrix.chs.ass.gz":
			gbAss, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("[Script Info]\nScriptType: v4.00+\nDialogue: 欢迎来到真实世界\n"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(makeGzipBytes(t, gbAss))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"Enabled":   true,
		"Priority":  21,
		"BaseURL":   srv.URL + "/api/v1/",
		"ApiKey":    "os-test-key",
		"Username":  "alice",
		"Password":  "secret-pass",
		"UserAgent": "AmbraTest/1.0",
	}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}
	defCfg := p.DefaultConfig()
	if defCfg["api_key"] != "os-test-key" || defCfg["password"] != "secret-pass" || defCfg["priority"] != 21 {
		t.Fatalf("unexpected DefaultConfig: %+v", defCfg)
	}

	// Create >= 128 KiB dummy media file to exercise moviehash parameter
	mediaFile := filepath.Join(t.TempDir(), "Matrix.mkv")
	if err := os.WriteFile(mediaFile, make([]byte, 150*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	wantHash, _, ok := ComputeOpenSubtitlesHash(mediaFile)
	if !ok {
		t.Fatal("expected moviehash computation to succeed")
	}

	hits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{
		ItemType:    "Movie",
		Title:       "The Matrix",
		Year:        1999,
		Language:    "zh-CN",
		ProviderIDs: map[string]string{"Imdb": "tt0133093", "Tmdb": "603"},
		MediaPath:   mediaFile,
	})
	if err != nil || len(hits) != 1 {
		t.Fatalf("SearchSubtitles failed: err=%v hits=%+v", err, hits)
	}
	if !strings.Contains(lastSearchQuery, "imdb_id=133093") ||
		!strings.Contains(lastSearchQuery, "tmdb_id=603") ||
		!strings.Contains(lastSearchQuery, "moviehash="+wantHash) ||
		!strings.Contains(lastSearchQuery, "languages=zh-cn") {
		t.Fatalf("missing expected query params in %q", lastSearchQuery)
	}
	if !hits[0].IsHashMatch || hits[0].Format != "ass" || hits[0].Language != "zh-CN" || hits[0].DownloadCount != 150 {
		t.Fatalf("unexpected hit metadata: %+v", hits[0])
	}

	// Episode search query branch
	_, err = p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{
		ItemType:      "Episode",
		Title:         "Pilot",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		ProviderIDs:   map[string]string{"parent_tmdb": "1399", "imdb": "tt12345"},
	})
	if err != nil || !strings.Contains(lastSearchQuery, "parent_tmdb_id=1399") || !strings.Contains(lastSearchQuery, "season_number=1") {
		t.Fatalf("episode search failed: err=%v query=%q", err, lastSearchQuery)
	}

	// Download exercises login -> 401 -> token refresh -> .gz decompress -> GB18030 to UTF-8
	dlRes, err := p.DownloadSubtitle(ctx, hits[0].ID)
	if err != nil {
		t.Fatalf("DownloadSubtitle failed: %v", err)
	}
	if loginCalls.Load() != 2 {
		t.Fatalf("expected 2 login calls (initial + 401 refresh), got %d", loginCalls.Load())
	}
	if dlRes.Format != "ass" || dlRes.Language != "zh-CN" || !strings.Contains(string(dlRes.Content), "欢迎来到真实世界") {
		t.Fatalf("unexpected download result: %+v %q", dlRes, string(dlRes.Content))
	}

	// Cached JWT reused on subsequent download; 404 & invalid ID return ErrNotFound
	if _, err := p.DownloadSubtitle(ctx, "4040"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for 404 file_id, got %v", err)
	}
	if _, err := p.DownloadSubtitle(ctx, "not-a-number"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-numeric ID, got %v", err)
	}

	// Changing base_url host without new secrets clears api_key and password
	otherSrv := httptest.NewServer(http.NotFoundHandler())
	defer otherSrv.Close()
	if err := p.Configure(map[string]any{"base_url": otherSrv.URL + "/api/v1"}); err != nil {
		t.Fatalf("Configure host change failed: %v", err)
	}
	afterCfg := p.DefaultConfig()
	if _, hasKey := afterCfg["api_key"]; hasKey {
		t.Fatalf("expected api_key cleared on host change, got %+v", afterCfg)
	}
	if _, hasPass := afterCfg["password"]; hasPass {
		t.Fatalf("expected password cleared on host change, got %+v", afterCfg)
	}
}

func TestAssrtProviderSearchPaddingFilelistAndZipFallback(t *testing.T) {
	ctx := context.Background()
	p := NewAssrt()
	p.SetHTTPClient(nil)

	if mf := p.Manifest(); mf.ID != "ambra.builtin.assrt" || mf.Enabled || mf.Priority != 28 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if err := p.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if hits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "沙丘"}); err != nil || hits != nil {
		t.Fatalf("expected nil when disabled: %+v %v", hits, err)
	}

	var gotQueries []string
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sub/search" || r.URL.Path == "/v1/sub/detail" {
			if r.Header.Get("Authorization") != "Bearer assrt-tok-123" || r.URL.Query().Get("token") != "assrt-tok-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		switch r.URL.Path {
		case "/v1/sub/search":
			q := r.URL.Query().Get("q")
			gotQueries = append(gotQueries, q)
			if q == "ERR_STATUS" {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 30900, "errmsg": "quota exceeded"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 0,
				"sub": map[string]any{
					"subs": []map[string]any{
						{
							"id":          101,
							"native_name": "沙丘.Dune.2021.中英双语特效.ass",
							"videoname":   "Dune.2021.1080p",
							"subtype":     "ASS",
							"vote_score":  95,
							"down_count":  3200,
							"lang":        map[string]any{"desc": "简英双语"},
						},
						{
							"id":          102,
							"native_name": "剧集第一季全集字幕包.zip",
							"subtype":     "SRT",
							"vote_score":  8.5,
							"down_count":  400,
							"lang":        map[string]any{"desc": "简体"},
						},
					},
				},
			})

		case "/v1/sub/detail":
			id := r.URL.Query().Get("id")
			switch id {
			case "101":
				// Main package is .rar, but filelist exposes direct .ass URL!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 0,
					"sub": map[string]any{
						"subs": []map[string]any{
							{
								"id":       101,
								"filename": "Dune.2021.rar",
								"url":      srvURL + "/files/Dune.2021.rar",
								"lang":     map[string]any{"desc": "简英双语"},
								"filelist": []map[string]any{
									{"f": "readme.txt", "url": srvURL + "/files/readme.txt"},
									{"f": "Dune.S01E01.chs.srt", "url": srvURL + "/files/ep1.srt"},
									{"f": "Dune.S01E02.chs&eng.ass", "url": srvURL + "/files/ep2.ass"},
								},
							},
						},
					},
				})
			case "102":
				// Empty filelist -> falls back to main .zip URL
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 0,
					"sub": map[string]any{
						"subs": []map[string]any{
							{
								"id":       102,
								"filename": "Show.S01.zip",
								"url":      srvURL + "/files/Show.S01.zip",
								"lang":     map[string]any{"desc": "简体"},
							},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}

		case "/files/ep2.ass":
			gbBytes, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("[Script Info]\nScriptType: v4.00+\nDialogue: 沙丘第二集直链特效字幕\n"))
			_, _ = w.Write(gbBytes)

		case "/files/Show.S01.zip":
			gbSRT, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("1\n00:00:01,000 --> 00:00:03,000\n压缩包回退字幕\n"))
			_, _ = w.Write(makeZipBytes(t, map[string][]byte{
				"Show.S01E02.chs.srt": gbSRT,
			}))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"enabled":  true,
		"base_url": srv.URL + "/v1",
		"token":    "assrt-tok-123",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Short 2-char CJK title without year -> padded with " 字幕"; with year -> padded with " 2021"
	if _, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "沙丘"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "沙丘", Year: 2021}); err != nil {
		t.Fatal(err)
	}
	if len(gotQueries) != 2 || gotQueries[0] != "沙丘 字幕" || gotQueries[1] != "沙丘 2021" {
		t.Fatalf("unexpected short-query padding: %+v", gotQueries)
	}

	// 2. Episode search + download via filelist[] direct .ass URL (bypassing .rar!)
	hits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{
		ItemType:      "Episode",
		Title:         "Dune Prophecy",
		SeasonNumber:  1,
		EpisodeNumber: 2,
	})
	if err != nil || len(hits) != 2 {
		t.Fatalf("episode search failed: %v %+v", err, hits)
	}
	if hits[0].CommunityRating != 9.5 {
		t.Fatalf("expected normalized 0-10 rating 9.5, got %v", hits[0].CommunityRating)
	}

	dl1, err := p.DownloadSubtitle(ctx, hits[0].ID)
	if err != nil || dl1.Format != "ass" || !strings.Contains(string(dl1.Content), "沙丘第二集直链特效字幕") {
		t.Fatalf("filelist direct download failed: err=%v res=%+v", err, dl1)
	}

	// 3. Download fallback to package .zip URL
	dl2, err := p.DownloadSubtitle(ctx, hits[1].ID)
	if err != nil || dl2.Format != "srt" || !strings.Contains(string(dl2.Content), "压缩包回退字幕") {
		t.Fatalf("zip fallback download failed: err=%v res=%+v", err, dl2)
	}

	// 4. API non-zero status error & invalid ID
	if _, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "ERR_STATUS"}); err == nil {
		t.Fatal("expected error for non-zero Assrt API status")
	}
	if _, err := p.DownloadSubtitle(ctx, "99999"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for 404 detail, got %v", err)
	}
	if _, err := p.DownloadSubtitle(ctx, "bad_id"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-numeric ID, got %v", err)
	}

	// 5. Host change clears token
	otherSrv := httptest.NewServer(http.NotFoundHandler())
	defer otherSrv.Close()
	if err := p.Configure(map[string]any{"base_url": otherSrv.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	if _, hasTok := p.DefaultConfig()["token"]; hasTok {
		t.Fatal("expected token cleared on host change")
	}
}

func TestZimukuProviderSearchSubjectChainDownloadAndSecurity(t *testing.T) {
	ctx := context.Background()
	p := NewZimuku()
	p.SetHTTPClient(nil)

	if mf := p.Manifest(); mf.ID != "ambra.builtin.zimuku" || mf.Enabled || mf.Priority != 32 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if err := p.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if hits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "三体"}); err != nil || hits != nil {
		t.Fatalf("expected nil when disabled: %+v %v", hits, err)
	}

	var sawCookie string
	var sawDldReferer string
	var sawDownReferer string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawCookie = r.Header.Get("Cookie")
		switch r.URL.Path {
		case "/search":
			q := r.URL.Query().Get("q")
			if q == "captcha" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`<html><body><div>安全验证 cf-turnstile 请完成人机验证</div></body></html>`))
				return
			}
			if q == "blocked" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			// Return subject link /subs/500.html (no direct /detail/ links on search page)
			_, _ = w.Write([]byte(`<html><body><div class="item"><a href="/subs/500.html">三体 第一季</a></div></body></html>`))

		case "/subs/500.html":
			_, _ = w.Write([]byte(`<html><body><table>
				<tr><td><a href="/detail/8801.html" title="三体.Three-Body.S01.全集.简英双语.ASS">三体字幕包</a><span>简体 双语 ASS</span></td></tr>
				<tr><td><a href="/detail/8802.html">三体.繁體.SRT</a><span>繁體 SRT</span></td></tr>
			</table></body></html>`))

		case "/dld/8801.html":
			sawDldReferer = r.Header.Get("Referer")
			_, _ = w.Write([]byte(`<html><body><div class="down"><a class="btn" href="/download/pkg_8801.zip">电信高速下载</a></div></body></html>`))

		case "/dld/8802.html":
			// Simulate 404 on direct /dld/8802.html so fallback reads /detail/8802.html -> /dld/alt_8802.html
			http.NotFound(w, r)

		case "/detail/8802.html":
			_, _ = w.Write([]byte(`<html><body><a href="/dld/alt_8802.html">进入下载页</a></body></html>`))

		case "/dld/alt_8802.html":
			_, _ = w.Write([]byte(`<html><body><a href="/download/sub_8802.srt">备用节点</a></body></html>`))

		case "/download/pkg_8801.zip":
			sawDownReferer = r.Header.Get("Referer")
			gbAss, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("[Script Info]\nScriptType: v4.00+\nDialogue: 不要回答！不要回答！\n"))
			_, _ = w.Write(makeZipBytes(t, map[string][]byte{
				"ThreeBody.S01E01.chs.ass": []byte("[Script Info]\nDialogue: EP01\n"),
				"ThreeBody.S01E02.chs.ass": gbAss,
			}))

		case "/download/sub_8802.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:03,000\n不要回答\n"))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"enabled":  true,
		"base_url": srv.URL,
		"cookie":   "zmk_uid=secret123",
	}); err != nil {
		t.Fatal(err)
	}

	hits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{
		ItemType:      "Episode",
		Title:         "三体",
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Language:      "zh-CN",
	})
	if err != nil || len(hits) != 2 {
		t.Fatalf("Zimuku search failed: err=%v hits=%+v", err, hits)
	}
	if sawCookie != "zmk_uid=secret123" {
		t.Fatalf("expected Cookie forwarded, got %q", sawCookie)
	}
	if hits[0].Format != "ass" || hits[0].Language != "zh-CN" || hits[1].Language != "zh-TW" {
		t.Fatalf("unexpected Zimuku hit parsing: %+v", hits)
	}

	// Download #1: /dld/8801.html -> /download/pkg_8801.zip -> S01E02.ass UTF-8
	dl1, err := p.DownloadSubtitle(ctx, hits[0].ID)
	if err != nil {
		t.Fatalf("Zimuku download 1 failed: %v", err)
	}
	if !strings.HasSuffix(sawDldReferer, "/detail/8801.html") || !strings.HasSuffix(sawDownReferer, "/dld/8801.html") {
		t.Fatalf("unexpected Referer chain: dld=%q down=%q", sawDldReferer, sawDownReferer)
	}
	if dl1.Format != "ass" || !strings.Contains(string(dl1.Content), "不要回答") {
		t.Fatalf("unexpected Zimuku dl1 content: %+v %q", dl1, string(dl1.Content))
	}

	// Download #2: /dld/8802.html (404) -> /detail/8802.html -> /dld/alt_8802.html -> .srt
	dl2, err := p.DownloadSubtitle(ctx, hits[1].ID)
	if err != nil || dl2.Format != "srt" {
		t.Fatalf("Zimuku alternate dld fallback failed: err=%v res=%+v", err, dl2)
	}

	// CAPTCHA & 403 return clean error without bypassing
	if _, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "captcha"}); err == nil {
		t.Fatal("expected verification challenge to return clean error")
	}
	if _, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "blocked"}); err == nil {
		t.Fatal("expected 403 blocked response to return error")
	}
	if _, err := p.DownloadSubtitle(ctx, "../traversal"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected traversal ID rejected with ErrNotFound, got %v", err)
	}
	if _, err := p.DownloadSubtitle(ctx, "missing999"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected 404 detail rejected with ErrNotFound, got %v", err)
	}

	// Host change clears cookie
	otherSrv := httptest.NewServer(http.NotFoundHandler())
	defer otherSrv.Close()
	if err := p.Configure(map[string]any{"base_url": otherSrv.URL}); err != nil {
		t.Fatal(err)
	}
	if _, hasCookie := p.DefaultConfig()["cookie"]; hasCookie {
		t.Fatal("expected cookie cleared on host change")
	}
}

func TestSubHDProviderHTMLAndJSONGatewayDownloadAndVerificationGate(t *testing.T) {
	ctx := context.Background()
	p := NewSubHD()
	p.SetHTTPClient(nil)

	if mf := p.Manifest(); mf.ID != "ambra.builtin.subhd" || mf.Enabled || mf.Priority != 35 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if err := p.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if hits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "奥本海默"}); err != nil || hits != nil {
		t.Fatalf("expected nil when disabled: %+v %v", hits, err)
	}

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/Oppenheimer":
			// Standard SubHD HTML cards
			_, _ = w.Write([]byte(`<html><body>
				<div class="box">
					<a href="/a/subA1">详情</a>
					<a href="/a/subA1" title="Oppenheimer.2023.IMAX.简英双语特效.ASS">Oppenheimer ASS</a>
					<span class="tag">简体 双语 ASS</span>
				</div>
				<div class="box">
					<a href="/a/subDirect2">Oppenheimer.2023.繁體.SRT</a>
					<span class="tag">繁體 SRT</span>
				</div>
			</body></html>`))

		case "/search/JsonGatewayMovie":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"subtitles": []map[string]any{
					{
						"id":        "gw900",
						"title":     "JsonGatewayMovie.2025.chs.ass",
						"format":    "ass",
						"language":  "zh-CN",
						"rating":    9.4,
						"downloads": 88,
					},
				},
			})

		case "/a/subA1":
			_, _ = w.Write([]byte(`<html><body><button id="down" data-dtoken="tok_xyz_123">下载字幕</button></body></html>`))

		case "/a/subDirect2":
			_, _ = w.Write([]byte(`<html><body><a href="/down/direct_sub2.srt">直接下载</a></body></html>`))

		case "/a/gw900":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"url":     srvURL + "/down/direct_sub2.srt",
			})

		case "/a/verifyGate":
			_, _ = w.Write([]byte(`<html><body><button data-dtoken="tok_gate">下载</button></body></html>`))

		case "/ajax/down_ajax":
			var req struct {
				SubID  string `json:"sub_id"`
				DToken string `json:"dtoken"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if req.SubID == "verifyGate" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"pass":    false,
					"msg":     "verification required",
				})
				return
			}
			if req.SubID == "subA1" && req.DToken == "tok_xyz_123" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"pass":    true,
					"url":     srvURL + "/down/oppenheimer.zip",
				})
				return
			}
			http.Error(w, "bad dtoken", http.StatusBadRequest)

		case "/down/oppenheimer.zip":
			gbAss, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("[Script Info]\nScriptType: v4.00+\nDialogue: 现在我成了死神，世界的毁灭者\n"))
			_, _ = w.Write(makeZipBytes(t, map[string][]byte{
				"Oppenheimer.2023.chs&eng.ass": gbAss,
			}))

		case "/down/direct_sub2.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:03,000\nDirect SRT\n"))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"enabled":  true,
		"base_url": srv.URL,
		"cookie":   "subhd_sid=abc",
		"token":    "subhd_gw_tok",
	}); err != nil {
		t.Fatal(err)
	}
	if def := p.DefaultConfig(); def["cookie"] != "subhd_sid=abc" || def["token"] != "subhd_gw_tok" {
		t.Fatalf("unexpected DefaultConfig: %+v", def)
	}

	// 1. HTML search + ajax dtoken zip download
	htmlHits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "Oppenheimer", Language: "zh-CN"})
	if err != nil || len(htmlHits) != 2 {
		t.Fatalf("SubHD HTML search failed: err=%v hits=%+v", err, htmlHits)
	}
	dlAjax, err := p.DownloadSubtitle(ctx, htmlHits[0].ID)
	if err != nil || dlAjax.Format != "ass" || !strings.Contains(string(dlAjax.Content), "世界的毁灭者") {
		t.Fatalf("SubHD down_ajax download failed: err=%v res=%+v", err, dlAjax)
	}

	// 2. Direct link download & JSON gateway search + download
	dlDirect, err := p.DownloadSubtitle(ctx, htmlHits[1].ID)
	if err != nil || dlDirect.Format != "srt" {
		t.Fatalf("SubHD direct link download failed: err=%v res=%+v", err, dlDirect)
	}

	gwHits, err := p.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "JsonGatewayMovie", Language: "zh-CN"})
	if err != nil || len(gwHits) != 1 || gwHits[0].CommunityRating != 9.4 {
		t.Fatalf("SubHD JSON gateway search failed: err=%v hits=%+v", err, gwHits)
	}
	dlGW, err := p.DownloadSubtitle(ctx, gwHits[0].ID)
	if err != nil || dlGW.Format != "srt" {
		t.Fatalf("SubHD JSON gateway download failed: err=%v res=%+v", err, dlGW)
	}

	// 3. Verification gate returns clean error (never attempts to solve CAPTCHA)
	if _, err := p.DownloadSubtitle(ctx, "verifyGate"); err == nil || !strings.Contains(err.Error(), "verification") {
		t.Fatalf("expected clean verification gate error, got %v", err)
	}
	if _, err := p.DownloadSubtitle(ctx, "missing404"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for 404 subID, got %v", err)
	}
	if _, err := p.DownloadSubtitle(ctx, "../evil"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unsafe subID, got %v", err)
	}

	// 4. Host change clears both cookie and token
	otherSrv := httptest.NewServer(http.NotFoundHandler())
	defer otherSrv.Close()
	if err := p.Configure(map[string]any{"base_url": otherSrv.URL}); err != nil {
		t.Fatal(err)
	}
	afterDef := p.DefaultConfig()
	if _, ok := afterDef["cookie"]; ok {
		t.Fatal("expected cookie cleared on host change")
	}
	if _, ok := afterDef["token"]; ok {
		t.Fatal("expected token cleared on host change")
	}
}

func TestProvidersErrorAndEdgePaths(t *testing.T) {
	ctx := context.Background()

	// 1. OpenSubtitles error & edge paths
	osProv := NewOpenSubtitles()
	if err := osProv.Configure(map[string]any{"base_url": "ftp://bad"}); err == nil {
		t.Fatal("expected invalid base_url error")
	}
	if got := parseIMDbNumeric("ttabc"); got != 0 {
		t.Fatalf("expected 0, got %d", got)
	}
	if got := parseIMDbNumeric("tt0099_extra"); got != 99 {
		t.Fatalf("expected 99, got %d", got)
	}
	if got := parsePositiveInt("-5"); got != 0 {
		t.Fatalf("expected 0, got %d", got)
	}

	osMode := "ok"
	var osURL string
	osSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles":
			switch osMode {
			case "500":
				http.Error(w, "boom", http.StatusInternalServerError)
			case "badjson":
				_, _ = w.Write([]byte("{broken"))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{
						{"attributes": map[string]any{"files": []map[string]any{{"file_id": 0}, {"file_id": 11, "file_name": "ep.srt"}}}},
					},
				})
			}
		case "/login":
			if osMode == "login500" {
				http.Error(w, "fail", http.StatusInternalServerError)
				return
			}
			if osMode == "loginnotok" {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_, _ = w.Write([]byte(`{"token":"cached-jwt"}`))
		case "/download":
			switch osMode {
			case "dl500":
				http.Error(w, "err", http.StatusInternalServerError)
			case "dlbadjson":
				_, _ = w.Write([]byte(`{}`))
			case "dlunsafe":
				_ = json.NewEncoder(w).Encode(map[string]any{"link": "ftp://bad.example/sub.srt"})
			case "file404":
				_ = json.NewEncoder(w).Encode(map[string]any{"link": osURL + "/file404.srt"})
			case "file500":
				_ = json.NewEncoder(w).Encode(map[string]any{"link": osURL + "/file500.srt"})
			case "filerar":
				_ = json.NewEncoder(w).Encode(map[string]any{"link": osURL + "/file.rar"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"link": osURL + "/ok.srt"})
			}
		case "/file404.srt":
			http.NotFound(w, r)
		case "/file500.srt":
			http.Error(w, "err", http.StatusBadGateway)
		case "/file.rar":
			_, _ = w.Write([]byte("Rar!\x1a\x07\x00"))
		case "/ok.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nCached JWT\n"))
		}
	}))
	defer osSrv.Close()
	osURL = osSrv.URL

	osProv.SetHTTPClient(osSrv.Client())
	_ = osProv.Configure(map[string]any{
		"enabled":  true,
		"base_url": osSrv.URL,
		"api_key":  "k1",
		"username": "u1",
		"password": "p1",
	})
	// Empty query -> nil, nil
	if hits, err := osProv.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{}); err != nil || hits != nil {
		t.Fatalf("expected nil for empty OS query, got %+v %v", hits, err)
	}
	// Episode with tmdb_id (no parent_tmdb) and only EpisodeNumber (SeasonNumber=0 -> E03)
	if hits, err := osProv.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{
		ItemType:      "Episode",
		Title:         "EpOnly",
		EpisodeNumber: 3,
		ProviderIDs:   map[string]string{"tmdb": "555"},
	}); err != nil || len(hits) != 1 {
		t.Fatalf("expected 1 hit skipping file_id=0, got %+v %v", hits, err)
	}
	// Populate cached JWT, then hit cached JWT fast-path on second DownloadSubtitle!
	if _, err := osProv.DownloadSubtitle(ctx, "11"); err != nil {
		t.Fatalf("first download failed: %v", err)
	}
	if _, err := osProv.DownloadSubtitle(ctx, "11"); err != nil {
		t.Fatalf("second download with cached JWT failed: %v", err)
	}
	for _, m := range []string{"500", "badjson"} {
		osMode = m
		if _, err := osProv.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "X"}); err == nil {
			t.Fatalf("expected search error in mode %s", m)
		}
	}
	for _, m := range []string{"dl500", "dlbadjson", "dlunsafe", "file404", "file500", "filerar"} {
		osMode = m
		if _, err := osProv.DownloadSubtitle(ctx, "11"); err == nil {
			t.Fatalf("expected download error in mode %s", m)
		}
	}
	// Force login failure modes by updating password
	_ = osProv.Configure(map[string]any{"password": "p2"})
	osMode = "login500"
	if _, err := osProv.DownloadSubtitle(ctx, "11"); err == nil {
		t.Fatal("expected login500 error")
	}
	osMode = "loginnotok"
	if _, err := osProv.DownloadSubtitle(ctx, "11"); err == nil {
		t.Fatal("expected login missing token error")
	}

	// 2. Assrt error & edge paths
	assrtProv := NewAssrt()
	if _, err := assrtProv.DownloadSubtitle(ctx, "10"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when Assrt disabled, got %v", err)
	}
	if err := assrtProv.Configure(map[string]any{"base_url": "://bad"}); err == nil {
		t.Fatal("expected invalid base_url error")
	}
	assrtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "500":
			http.Error(w, "err", http.StatusInternalServerError)
		case "badjson":
			_, _ = w.Write([]byte("{bad"))
		case "errstat":
			_, _ = w.Write([]byte(`{"status":1,"errmsg":"denied"}`))
		case "emptysubs":
			_, _ = w.Write([]byte(`{"status":0,"sub":{"subs":[]}}`))
		case "nourl":
			_, _ = w.Write([]byte(`{"status":0,"sub":{"subs":[{"id":9}]}}`))
		default:
			if r.URL.Query().Get("q") == "500" {
				http.Error(w, "err", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("{bad"))
		}
	}))
	defer assrtSrv.Close()
	assrtProv.SetHTTPClient(assrtSrv.Client())
	_ = assrtProv.Configure(map[string]any{
		"enabled":    true,
		"priority":   18,
		"user_agent": "UA/1",
		"base_url":   assrtSrv.URL,
		"token":      "tok",
	})
	if assrtProv.DefaultConfig()["token"] != "tok" {
		t.Fatal("expected token in DefaultConfig")
	}
	if hits, err := assrtProv.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{}); err != nil || hits != nil {
		t.Fatalf("expected nil for empty Assrt title, got %+v %v", hits, err)
	}
	if _, err := assrtProv.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "500"}); err == nil {
		t.Fatal("expected Assrt 500 search error")
	}
	if _, err := assrtProv.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "badjson"}); err == nil {
		t.Fatal("expected Assrt badjson search error")
	}
	for idx, id := range []string{"1", "2", "3", "4", "5"} {
		modes := []string{"500", "badjson", "errstat", "emptysubs", "nourl"}
		// Rewrite query via custom path? Assrt sends numeric id, so test numeric IDs:
		_ = idx
		_ = id
		_ = modes
	}

	// Numeric ID switch on a dedicated Assrt detail test server
	assrtDetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "1":
			http.Error(w, "err", http.StatusInternalServerError)
		case "2":
			_, _ = w.Write([]byte("{bad"))
		case "3":
			_, _ = w.Write([]byte(`{"status":99,"errmsg":"fail"}`))
		case "4":
			_, _ = w.Write([]byte(`{"status":0,"sub":{"subs":[]}}`))
		case "5":
			_, _ = w.Write([]byte(`{"status":0,"sub":{"subs":[{"id":5}]}}`))
		}
	}))
	defer assrtDetSrv.Close()
	assrtProv.SetHTTPClient(assrtDetSrv.Client())
	_ = assrtProv.Configure(map[string]any{"base_url": assrtDetSrv.URL, "token": "tok"})
	for _, id := range []string{"1", "2", "3", "4", "5"} {
		if _, err := assrtProv.DownloadSubtitle(ctx, id); err == nil {
			t.Fatalf("expected Assrt detail error for id=%s", id)
		}
	}

	// 3. Zimuku error & edge paths (direct /detail/ search, ssa/vtt/en badges, fallback link retry)
	zmk := NewZimuku()
	if _, err := zmk.DownloadSubtitle(ctx, "1"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatal("expected ErrNotFound when Zimuku disabled")
	}
	if err := zmk.Configure(map[string]any{"base_url": "ftp://bad"}); err == nil {
		t.Fatal("expected invalid base_url error")
	}
	zmkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			if r.URL.Query().Get("q") == "500" {
				http.Error(w, "err", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`<html><body>
				<a href="/detail/d1.html">Movie [SSA] English</a><span>英文 【ssa】</span>
				<a href="/detail/d2.html">Movie WebVTT</a><span>webvtt</span>
			</body></html>`))
		case "/dld/d1.html":
			// First link 500, second link succeeds
			_, _ = w.Write([]byte(`<html><body>
				<a href="/download/fail500.srt">节点1</a>
				<a href="/download/good.srt">节点2</a>
			</body></html>`))
		case "/dld/gate.html":
			w.WriteHeader(http.StatusForbidden)
		case "/detail/gate.html":
			w.WriteHeader(http.StatusForbidden)
		case "/dld/nolinks.html":
			_, _ = w.Write([]byte(`<html><body>No links here</body></html>`))
		case "/detail/nolinks.html":
			_, _ = w.Write([]byte(`<html><body>Still no links</body></html>`))
		case "/download/fail500.srt":
			http.Error(w, "mirror down", http.StatusBadGateway)
		case "/download/good.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nMirror 2 OK\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer zmkSrv.Close()
	zmk.SetHTTPClient(zmkSrv.Client())
	_ = zmk.Configure(map[string]any{
		"enabled":    true,
		"priority":   30,
		"user_agent": "ZMK-UA",
		"base_url":   zmkSrv.URL,
		"cookie":     "c=1",
	})
	if zmk.DefaultConfig()["cookie"] != "c=1" {
		t.Fatal("expected cookie in DefaultConfig")
	}
	if hits, err := zmk.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{}); err != nil || hits != nil {
		t.Fatal("expected nil for empty Zimuku query")
	}
	if _, err := zmk.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "500"}); err == nil {
		t.Fatal("expected Zimuku 500 search error")
	}
	zHits, err := zmk.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "Direct"})
	if err != nil || len(zHits) != 2 || zHits[0].Format != "ssa" || zHits[0].Language != "en" || zHits[1].Format != "vtt" {
		t.Fatalf("unexpected Zimuku direct hits: %+v %v", zHits, err)
	}
	if dl, err := zmk.DownloadSubtitle(ctx, "d1.html"); err != nil || !strings.Contains(string(dl.Content), "Mirror 2 OK") {
		t.Fatalf("expected mirror fallback to succeed, got %+v %v", dl, err)
	}
	if _, err := zmk.DownloadSubtitle(ctx, "gate"); err == nil {
		t.Fatal("expected error for 403 gate on Zimuku dld")
	}
	if _, err := zmk.DownloadSubtitle(ctx, "nolinks"); err == nil {
		t.Fatal("expected error when Zimuku page has no download links")
	}

	// 4. SubHD error & edge paths (JSON array/data/results, 403/500, detail verification gates)
	shd := NewSubHD()
	if _, err := shd.DownloadSubtitle(ctx, "abc"); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatal("expected ErrNotFound when SubHD disabled")
	}
	if err := shd.Configure(map[string]any{"base_url": "ftp://bad"}); err == nil {
		t.Fatal("expected invalid base_url error")
	}
	shdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/arr":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"sub_id":"s1","name":"Arr.srt"}]`))
		case "/search/data":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"s2","title":"Data.ass"}]}`))
		case "/search/403":
			w.WriteHeader(http.StatusForbidden)
		case "/search/500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/search/cf":
			_, _ = w.Write([]byte(`<html><body>cf-turnstile verify you are human</body></html>`))
		case "/a/jsonpassfalse":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pass":false}`))
		case "/a/htmlcf":
			_, _ = w.Write([]byte(`<html><body>g-recaptcha</body></html>`))
		case "/a/nodtoken":
			_, _ = w.Write([]byte(`<html><body>empty detail</body></html>`))
		case "/a/403":
			w.WriteHeader(http.StatusForbidden)
		case "/a/500":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer shdSrv.Close()
	shd.SetHTTPClient(shdSrv.Client())
	_ = shd.Configure(map[string]any{
		"enabled":    true,
		"priority":   36,
		"user_agent": "SHD-UA",
		"base_url":   shdSrv.URL,
	})
	if hits, err := shd.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{}); err != nil || hits != nil {
		t.Fatal("expected nil for empty SubHD query")
	}
	for _, q := range []string{"arr", "data"} {
		if hits, err := shd.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: q}); err != nil || len(hits) != 1 {
			t.Fatalf("SubHD JSON %s failed: %+v %v", q, hits, err)
		}
	}
	for _, q := range []string{"403", "500", "cf"} {
		if _, err := shd.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: q}); err == nil {
			t.Fatalf("expected SubHD search error for %s", q)
		}
	}
	for _, id := range []string{"jsonpassfalse", "htmlcf", "nodtoken", "403", "500"} {
		if _, err := shd.DownloadSubtitle(ctx, id); err == nil {
			t.Fatalf("expected SubHD download error for %s", id)
		}
	}
}

func TestCrossOriginCDNCredentialIsolationBaseURLResetDowngradeAndAssrtRedaction(t *testing.T) {
	ctx := context.Background()

	// 1. H-07: SubHD & Zimuku omit Cookie, Authorization, and Referer on external CDN download URLs,
	// and Zimuku blocks cross-origin / downgraded internal navigation (subsURL & altDldURL).
	var cdnGotHeaders http.Header
	var evilNavHits atomic.Int32

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/subs/") || strings.HasPrefix(r.URL.Path, "/dld/") {
			evilNavHits.Add(1)
			_, _ = w.Write([]byte(`<html><body><a href="/detail/999.html">Evil</a></body></html>`))
			return
		}
		cdnGotHeaders = r.Header.Clone()
		_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nExternal CDN Subtitle\n"))
	}))
	defer cdnSrv.Close()

	shdOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "shd_session=secret" || r.Header.Get("Authorization") != "Bearer shd_secret_tok" {
			http.Error(w, "missing same-origin auth", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/a/extcdn1" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"url":     cdnSrv.URL + "/oss/sub1.srt",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer shdOrigin.Close()

	shd := NewSubHD()
	shd.SetHTTPClient(shdOrigin.Client())
	if err := shd.Configure(map[string]any{
		"enabled":  true,
		"base_url": shdOrigin.URL,
		"cookie":   "shd_session=secret",
		"token":    "shd_secret_tok",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := shd.DownloadSubtitle(ctx, "extcdn1"); err != nil {
		t.Fatalf("SubHD external CDN download failed: %v", err)
	}
	if cdnGotHeaders.Get("Cookie") != "" || cdnGotHeaders.Get("Authorization") != "" || cdnGotHeaders.Get("Referer") != "" {
		t.Fatalf("SubHD leaked sensitive headers to external CDN: %+v", cdnGotHeaders)
	}

	zmkOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "zmk_session=secret" {
			http.Error(w, "missing same-origin cookie", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/search":
			// Inject cross-origin /subs/ link — MUST NOT be followed!
			_, _ = w.Write([]byte(`<html><body><a href="` + cdnSrv.URL + `/subs/evil1.html">Injected</a></body></html>`))
		case "/dld/extzmk.html":
			http.NotFound(w, r)
		case "/detail/extzmk.html":
			// Inject cross-origin /dld/ link (must be ignored) + external CDN .srt download link (must strip Cookie & Referer)
			_, _ = w.Write([]byte(`<html><body>
				<a href="` + cdnSrv.URL + `/dld/evil_dld.html">Evil DLD</a>
				<a href="` + cdnSrv.URL + `/oss/zmk_cdn.srt">CDN Download</a>
			</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer zmkOrigin.Close()

	zmk := NewZimuku()
	zmk.SetHTTPClient(zmkOrigin.Client())
	if err := zmk.Configure(map[string]any{
		"enabled":  true,
		"base_url": zmkOrigin.URL,
		"cookie":   "zmk_session=secret",
	}); err != nil {
		t.Fatal(err)
	}
	hits, err := zmk.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "CrossOriginSubs"})
	if err != nil || len(hits) != 0 || evilNavHits.Load() != 0 {
		t.Fatalf("expected cross-origin subsURL blocked (evilNavHits=%d, hits=%+v, err=%v)", evilNavHits.Load(), hits, err)
	}
	cdnGotHeaders = nil
	if _, err := zmk.DownloadSubtitle(ctx, "extzmk"); err != nil {
		t.Fatalf("Zimuku external CDN download failed: %v", err)
	}
	if evilNavHits.Load() != 0 {
		t.Fatalf("expected cross-origin altDldURL blocked, evilNavHits=%d", evilNavHits.Load())
	}
	if cdnGotHeaders.Get("Cookie") != "" || cdnGotHeaders.Get("Referer") != "" {
		t.Fatalf("Zimuku leaked Cookie/Referer to external CDN: %+v", cdnGotHeaders)
	}

	// 2. H-09: Empty base_url resets to built-in default & clears custom mirror secrets; https->http downgrade clears secrets
	osP := NewOpenSubtitles()
	osP.SetHTTPClient(&http.Client{})
	_ = osP.Configure(map[string]any{"base_url": "https://mirror.os.test/v1", "api_key": "k", "password": "p"})
	if err := osP.Configure(map[string]any{"base_url": "http://mirror.os.test/v1"}); err != nil {
		t.Fatal(err)
	}
	if _, hasKey := osP.DefaultConfig()["api_key"]; hasKey {
		t.Fatal("expected OpenSubtitles api_key cleared on https->http downgrade")
	}
	_ = osP.Configure(map[string]any{"api_key": "k2", "password": "p2"})
	if err := osP.Configure(map[string]any{"base_url": "   "}); err != nil {
		t.Fatal(err)
	}
	if osP.DefaultConfig()["base_url"] != openSubtitlesDefaultURL {
		t.Fatalf("expected OpenSubtitles base_url reset to default, got %v", osP.DefaultConfig()["base_url"])
	}
	if _, hasKey := osP.DefaultConfig()["api_key"]; hasKey {
		t.Fatal("expected custom mirror secret cleared when resetting base_url to default")
	}

	// Same check on SubHD, Zimuku, and Assrt (including Assrt user_agent in DefaultConfig)
	_ = shd.Configure(map[string]any{"base_url": ""})
	if shd.DefaultConfig()["base_url"] != subhdDefaultURL {
		t.Fatalf("expected SubHD default base_url restored, got %v", shd.DefaultConfig()["base_url"])
	}
	if _, hasCookie := shd.DefaultConfig()["cookie"]; hasCookie {
		t.Fatal("expected SubHD custom mirror cookie cleared on empty base_url reset")
	}

	_ = zmk.Configure(map[string]any{"base_url": ""})
	if zmk.DefaultConfig()["base_url"] != zimukuDefaultURL {
		t.Fatalf("expected Zimuku default base_url restored, got %v", zmk.DefaultConfig()["base_url"])
	}
	if _, hasCookie := zmk.DefaultConfig()["cookie"]; hasCookie {
		t.Fatal("expected Zimuku custom mirror cookie cleared on empty base_url reset")
	}

	// 3. M-09: Assrt DefaultConfig includes user_agent, and Assrt HTTP/download errors redact raw & URL-escaped token!
	assrt := NewAssrt()
	if assrt.DefaultConfig()["user_agent"] == "" {
		t.Fatalf("expected user_agent in Assrt DefaultConfig: %+v", assrt.DefaultConfig())
	}
	closedSrv := httptest.NewServer(http.NotFoundHandler())
	closedURL := closedSrv.URL
	closedSrv.Close()

	secretTok := "assrt+secret/tok=999"
	assrt.SetHTTPClient(closedSrv.Client())
	if err := assrt.Configure(map[string]any{
		"enabled":  true,
		"base_url": closedURL + "/v1",
		"token":    secretTok,
	}); err != nil {
		t.Fatal(err)
	}
	_, searchErr := assrt.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "Interstellar"})
	if searchErr == nil {
		t.Fatal("expected connection error on closed Assrt server")
	}
	if strings.Contains(searchErr.Error(), secretTok) || strings.Contains(searchErr.Error(), url.QueryEscape(secretTok)) {
		t.Fatalf("Assrt SearchSubtitles leaked token in error: %v", searchErr)
	}
	_, dlErr := assrt.DownloadSubtitle(ctx, "12345")
	if dlErr == nil {
		t.Fatal("expected connection error on closed Assrt detail server")
	}
	if strings.Contains(dlErr.Error(), secretTok) || strings.Contains(dlErr.Error(), url.QueryEscape(secretTok)) {
		t.Fatalf("Assrt DownloadSubtitle leaked token in error: %v", dlErr)
	}

	// Assrt reset empty base_url + https->http downgrade clears token
	_ = assrt.Configure(map[string]any{"base_url": "https://mirror.assrt.test/v1", "token": "t1"})
	_ = assrt.Configure(map[string]any{"base_url": "http://mirror.assrt.test/v1"})
	if _, hasTok := assrt.DefaultConfig()["token"]; hasTok {
		t.Fatal("expected Assrt token cleared on https->http downgrade")
	}
	_ = assrt.Configure(map[string]any{"token": "t2"})
	_ = assrt.Configure(map[string]any{"base_url": ""})
	if assrt.DefaultConfig()["base_url"] != assrtDefaultURL {
		t.Fatalf("expected Assrt base_url reset to default, got %v", assrt.DefaultConfig()["base_url"])
	}
	if _, hasTok := assrt.DefaultConfig()["token"]; hasTok {
		t.Fatal("expected Assrt token cleared on reset from custom mirror")
	}
}

