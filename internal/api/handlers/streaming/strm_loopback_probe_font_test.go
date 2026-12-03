package streaming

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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/core/playback"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/strm"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestFallbackFontEndpoint(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "fonts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)
	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.systemFontCandidates = []string{} // isolate from host OS fonts

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Missing font -> 404 Not Found
	req := httptest.NewRequest(http.MethodGet, "/System/Fonts/Fallback", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when no fallback font exists, got %d", rec.Code)
	}

	// 2. Custom <DataDir>/fonts/fallback.woff2 -> 200 OK (public, no auth) for GET and HEAD
	fontDir := filepath.Join(tmp, "fonts")
	if err := os.MkdirAll(fontDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fontBytes := []byte("wOF2-fake-cjk-fallback-font-payload")
	fontPath := filepath.Join(fontDir, "fallback.woff2")
	if err := os.WriteFile(fontPath, fontBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	h.SetDataDir(tmp)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/System/Fonts/Fallback", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /System/Fonts/Fallback expected 200, got %d", method, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "font/woff2" {
			t.Fatalf("%s expected Content-Type font/woff2, got %q", method, ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
			t.Fatalf("%s expected Cache-Control public, max-age=86400, got %q", method, cc)
		}
		if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
			t.Fatalf("%s expected X-Content-Type-Options nosniff, got %q", method, nosniff)
		}
		if method == http.MethodGet && rec.Body.String() != string(fontBytes) {
			t.Fatalf("unexpected font body: %q", rec.Body.String())
		}
		if method == http.MethodHead && rec.Body.Len() != 0 {
			t.Fatalf("HEAD response should have empty body, got %d bytes", rec.Body.Len())
		}
	}

	// 3. Content-Type mapping for all supported font extensions
	for ext, want := range map[string]string{
		"a.woff2": "font/woff2",
		"a.ttf":   "font/ttf",
		"a.otf":   "font/otf",
		"a.ttc":   "font/ttc",
		"a.bin":   "application/octet-stream",
	} {
		if got := fallbackFontContentType(ext); got != want {
			t.Fatalf("fallbackFontContentType(%q) = %q, want %q", ext, got, want)
		}
	}
}

func TestStrmLoopbackAllowlistInStreaming(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "loopback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)

	// Allowed loopback server (simulating local Alist/OpenList on 127.0.0.1:<portA>)
	var blockedURL string
	allowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-blocked" {
			http.Redirect(w, r, blockedURL, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("loopback-strm-video-bytes"))
	}))
	defer allowedSrv.Close()

	// Blocked loopback server on a different port
	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("secret-internal-service"))
	}))
	defer blockedSrv.Close()
	blockedURL = blockedSrv.URL + "/secret.mp4"

	allowedParsed, _ := url.Parse(allowedSrv.URL)

	lib, _ := repo.CreateLibrary(ctx, "STRM", "movies", []string{tmp})
	allowedStrm := filepath.Join(tmp, "allowed.strm")
	blockedStrm := filepath.Join(tmp, "blocked.strm")
	redirStrm := filepath.Join(tmp, "redir.strm")
	_ = os.WriteFile(allowedStrm, []byte(allowedSrv.URL+"/movie.mp4\n"), 0o644)
	_ = os.WriteFile(blockedStrm, []byte(blockedSrv.URL+"/secret.mp4\n"), 0o644)
	_ = os.WriteFile(redirStrm, []byte(allowedSrv.URL+"/redirect-blocked\n"), 0o644)

	mkItem := func(name, path string) string {
		id := guid.New()
		rt := int64(600 * 10_000_000)
		_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: id, LibraryID: lib.ID, ParentID: lib.ID,
			Type: "Movie", MediaType: "Video", Name: name, SortName: name,
			Path: path, IsStrm: true, RuntimeTicks: &rt,
		})
		_ = repo.UpsertMediaSourceAndStreams(ctx, id, sqlite.MediaSourceRecord{
			ID: id, Name: name, Path: path, Container: "strm", IsRemote: true, RuntimeTicks: rt,
		})
		return id
	}
	allowedID := mkItem("Allowed", allowedStrm)
	blockedID := mkItem("Blocked", blockedStrm)
	redirID := mkItem("Redir", redirStrm)

	strmPlugin := strm.New(false)
	if err := strmPlugin.Configure(map[string]any{
		"allowed_loopback_hosts": []string{allowedParsed.Host},
	}); err != nil {
		t.Fatal(err)
	}
	reg := plugins.NewRegistry()
	reg.Register(strmPlugin)

	h := New(repo, playback.New(repo, reg, cfg), imaging.New(repo))
	h.SetPluginRegistry(reg)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Allowlisted loopback host -> 200 OK (reverse-proxied)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+allowedID+"/stream?static=true", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "loopback-strm-video-bytes" {
		t.Fatalf("expected 200 with proxied body for allowlisted loopback, got %d %q", rec.Code, rec.Body.String())
	}

	// 2. Non-allowlisted loopback port -> 502 Bad Gateway
	recBlocked := httptest.NewRecorder()
	mux.ServeHTTP(recBlocked, httptest.NewRequest(http.MethodGet, "/Videos/"+blockedID+"/stream?static=true", nil))
	if recBlocked.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for non-allowlisted loopback port, got %d", recBlocked.Code)
	}

	// 3. Redirect from allowlisted loopback to non-allowlisted loopback port -> 502 Bad Gateway
	recRedir := httptest.NewRecorder()
	mux.ServeHTTP(recRedir, httptest.NewRequest(http.MethodGet, "/Videos/"+redirID+"/stream?static=true", nil))
	if recRedir.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when allowlisted loopback redirects to blocked port, got %d", recRedir.Code)
	}

	// 4. 302 redirect mode for allowlisted loopback -> 302 Found
	_ = strmPlugin.Configure(map[string]any{
		"enable_302":             true,
		"allowed_loopback_hosts": []string{allowedParsed.Host},
	})
	rec302 := httptest.NewRecorder()
	mux.ServeHTTP(rec302, httptest.NewRequest(http.MethodGet, "/Videos/"+allowedID+"/stream?static=true", nil))
	if rec302.Code != http.StatusFound || rec302.Header().Get("Location") != allowedSrv.URL+"/movie.mp4" {
		t.Fatalf("expected 302 redirect to allowlisted loopback, got %d loc=%q", rec302.Code, rec302.Header().Get("Location"))
	}
}

func TestStrmLazyProbeSingleflightOnPlaybackInfo(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "lazyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)

	lib, _ := repo.CreateLibrary(ctx, "STRM", "movies", []string{tmp})
	strmPath := filepath.Join(tmp, "movie.strm")
	_ = os.WriteFile(strmPath, []byte("https://198.51.100.10/movie.mkv\n"), 0o644)

	itemID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "LazyMovie", SortName: "lazymovie",
		Path: strmPath, IsStrm: true,
	})
	_ = repo.UpsertMediaSourceAndStreams(ctx, itemID, sqlite.MediaSourceRecord{
		ID: itemID, Name: "LazyMovie", Path: strmPath, Container: "strm", IsRemote: true, RuntimeTicks: 0,
		Streams: []sqlite.MediaStreamRecord{
			{
				StreamIndex:  0,
				StreamType:   "Subtitle",
				Codec:        "srt",
				Language:     "chi",
				DisplayTitle: "External Chinese",
				IsExternal:   true,
				Path:         filepath.Join(tmp, "movie.chi.srt"),
			},
		},
	})

	reg := plugins.NewRegistry()
	reg.Register(strm.New(false))
	h := New(repo, playback.New(repo, reg, cfg), imaging.New(repo))
	h.SetPluginRegistry(reg)

	var probeCalls atomic.Int32
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	h.probeFunc = func(ctx context.Context, targetURL string) (*scanner.ProbeResult, error) {
		probeCalls.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return &scanner.ProbeResult{
			Container:    "mkv",
			RuntimeTicks: 7200 * 10_000_000,
			Bitrate:      12_000_000,
			Size:         10_800_000_000,
			Streams: []scanner.ProbedStream{
				{Index: 0, StreamType: "Video", Codec: "hevc", Width: 3840, Height: 2160, VideoRange: "DolbyVision", VideoRangeType: "DOVIWithHDR10", BitDepth: 10},
				{Index: 1, StreamType: "Audio", Codec: "eac3", Channels: 6, AudioLayout: "5.1", Language: "eng", IsDefault: true},
			},
		}, nil
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// Launch 3 concurrent PlaybackInfo calls -> singleflight should coalesce into 1 probe call
	var ready sync.WaitGroup
	ready.Add(3)
	var wg sync.WaitGroup
	codes := make([]int, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ready.Done()
			req := httptest.NewRequest(http.MethodPost, "/Items/"+itemID+"/PlaybackInfo", strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			codes[idx] = rec.Code
		}(i)
	}
	ready.Wait()
	<-entered
	time.Sleep(150 * time.Millisecond)
	close(gate)
	wg.Wait()

	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("concurrent request %d expected 200, got %d", i, c)
		}
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to execute probe once, got %d", got)
	}

	// Subsequent PlaybackInfo call must skip probing (RuntimeTicks > 0 now persisted) and return probed metadata + preserved external subtitle
	req2 := httptest.NewRequest(http.MethodPost, "/Items/"+itemID+"/PlaybackInfo", strings.NewReader(`{}`))
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second PlaybackInfo expected 200, got %d", rec2.Code)
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("expected subsequent PlaybackInfo to skip probing, got %d calls", got)
	}
	var pbResp dto.PlaybackInfoResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &pbResp); err != nil {
		t.Fatal(err)
	}
	if len(pbResp.MediaSources) != 1 {
		t.Fatalf("expected 1 media source, got %d", len(pbResp.MediaSources))
	}
	ms := pbResp.MediaSources[0]
	if ms.RunTimeTicks != 7200*10_000_000 {
		t.Fatalf("expected persisted RunTimeTicks=7200s, got %d", ms.RunTimeTicks)
	}
	if len(ms.MediaStreams) != 3 {
		t.Fatalf("expected 2 probed streams + 1 preserved external subtitle, got %d: %+v", len(ms.MediaStreams), ms.MediaStreams)
	}
	foundExtSub := false
	for _, st := range ms.MediaStreams {
		if st.Type == "Subtitle" && st.IsExternal && st.Language == "chi" {
			foundExtSub = true
		}
	}
	if !foundExtSub {
		t.Fatalf("expected existing external subtitle stream to be preserved, got %+v", ms.MediaStreams)
	}

	// Fail-soft test: probe error must not break PlaybackInfo
	failID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: failID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "FailProbe", SortName: "failprobe",
		Path: strmPath, IsStrm: true,
	})
	_ = repo.UpsertMediaSourceAndStreams(ctx, failID, sqlite.MediaSourceRecord{
		ID: failID, Name: "FailProbe", Path: strmPath, Container: "strm", IsRemote: true, RuntimeTicks: 0,
	})
	h.probeFunc = func(ctx context.Context, targetURL string) (*scanner.ProbeResult, error) {
		return nil, errors.New("upstream unreachable")
	}
	recFail := httptest.NewRecorder()
	mux.ServeHTTP(recFail, httptest.NewRequest(http.MethodPost, "/Items/"+failID+"/PlaybackInfo", strings.NewReader(`{}`)))
	if recFail.Code != http.StatusOK {
		t.Fatalf("expected fail-soft 200 when lazy probe errors, got %d", recFail.Code)
	}

	// Exercise default ffprobe path (missing binary -> fail-soft nil), empty probed streams, and nil guards
	h.probeFunc = nil
	cfg.FFprobePath = "/nonexistent/ffprobe-binary-for-test"
	if got, err := h.lazyProbeStrmSource(ctx, failID, &sqlite.MediaSourceRecord{ID: failID, Path: strmPath}, "https://198.51.100.10/movie.mkv"); err != nil || got != nil {
		t.Fatalf("expected nil, nil for missing ffprobe binary, got %v %v", got, err)
	}
	cfg.FFprobePath = ""
	if got, err := h.lazyProbeStrmSource(ctx, failID, &sqlite.MediaSourceRecord{ID: failID, Path: strmPath}, "https://198.51.100.10/movie.mkv"); err != nil || got != nil {
		t.Fatalf("expected nil, nil for empty ffprobe path, got %v %v", got, err)
	}
	if got, err := h.lazyProbeStrmSource(ctx, "", nil, ""); err != nil || got != nil {
		t.Fatalf("expected nil, nil for empty args, got %v %v", got, err)
	}
	existing := []sqlite.MediaStreamRecord{
		{StreamIndex: 5, StreamType: "Subtitle", IsExternal: true, Language: "eng"},
		{StreamIndex: 0, StreamType: "Video"},
	}
	if merged := mergeProbedStreams(failID, failID, existing, nil); len(merged) != 2 {
		t.Fatalf("expected existing streams preserved when probed is empty, got %d", len(merged))
	}
	merged2 := mergeProbedStreams(failID, failID, existing, []scanner.ProbedStream{{Index: 0, StreamType: "Video"}})
	if len(merged2) != 2 || merged2[1].StreamIndex != 5 {
		t.Fatalf("expected non-colliding external subtitle index 5 preserved, got %+v", merged2)
	}
	// Exercise fallbackFontPaths using default system candidates and engine config DataDir
	hDefaultFonts := New(repo, playback.New(repo, reg, cfg), imaging.New(repo))
	if paths := hDefaultFonts.fallbackFontPaths(); len(paths) < len(defaultFallbackFontCandidates) {
		t.Fatalf("expected default fallback font paths, got %+v", paths)
	}
	if hDefaultFonts.isAllowedStrmLoopback("http://127.0.0.1:5244/x") {
		t.Fatal("expected nil registry to return false for isAllowedStrmLoopback")
	}
}
