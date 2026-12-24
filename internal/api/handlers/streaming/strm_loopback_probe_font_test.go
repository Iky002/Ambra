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
	"github.com/ambra-media/ambra/internal/core/transcode"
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

func TestStreamingBookPhotoRejectionAndSubnetsAndLazyProbeHeaders(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "stream_guard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	ctx := context.Background()
	lib, err := repo.CreateLibrary(ctx, "Media", "mixed", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	cfg.RemoteClientBitrateLimit = 2_000_000
	cfg.LocalNetworkSubnets = []string{"100.64.0.0/10"}
	reg := plugins.NewRegistry()
	engine := playback.New(repo, reg, cfg)
	h := New(repo, engine, imaging.New(repo))
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Book and Photo items MUST be rejected on /Videos/{Id}/stream
	epubPath := filepath.Join(tmp, "novel.epub")
	photoPath := filepath.Join(tmp, "pic.jpg")
	_ = os.WriteFile(epubPath, []byte("EPUBDATA"), 0o644)
	_ = os.WriteFile(photoPath, []byte("JPGDATA"), 0o644)

	bookID := guid.New()
	photoID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: bookID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Book", MediaType: "Book", Name: "Novel", Path: epubPath, Container: "epub",
	})
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: photoID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Photo", MediaType: "Photo", Name: "Pic", Path: photoPath, Container: "jpg",
	})

	for _, id := range []string{bookID, photoID} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+id+"/stream", nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for /Videos/%s/stream, got %d (%s)", id, rec.Code, rec.Body.String())
		}
	}

	// 2. LocalNetworkSubnets exempts matching CGNAT client from RemoteClientBitrateLimit
	vidPath := filepath.Join(tmp, "big.mp4")
	_ = os.WriteFile(vidPath, []byte("VIDEO"), 0o644)
	vidID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: vidID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Big", Path: vidPath, Container: "mp4",
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, vidID, []sqlite.MediaSourceRecord{{
		ID: vidID, ItemID: vidID, Name: "Big", Path: vidPath, Container: "mp4", Bitrate: 10_000_000,
	}})

	reqSubnet := httptest.NewRequest(http.MethodGet, "/Videos/"+vidID+"/stream.mp4", nil)
	reqSubnet.RemoteAddr = "100.64.5.10:5555"
	recSub := httptest.NewRecorder()
	mux.ServeHTTP(recSub, reqSubnet)
	if recSub.Code != http.StatusOK {
		t.Fatalf("expected 200 for client in LocalNetworkSubnets, got %d (%s)", recSub.Code, recSub.Body.String())
	}

	reqWAN := httptest.NewRequest(http.MethodGet, "/Videos/"+vidID+"/stream.mp4", nil)
	reqWAN.RemoteAddr = "203.0.113.5:5555"
	recWAN := httptest.NewRecorder()
	mux.ServeHTTP(recWAN, reqWAN)
	if recWAN.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for WAN client exceeding RemoteClientBitrateLimit, got %d (%s)", recWAN.Code, recWAN.Body.String())
	}

	// 3. lazyProbeStrmSourceWithOpts propagates allowLoopback and custom headers through LoopbackStreamProxy
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	}))
	defer upstream.Close()

	// Fake ffprobe script that curls the proxy URL passed as final argument and emits valid ffprobe JSON
	fakeProbe := filepath.Join(tmp, "fake_ffprobe.sh")
	script := `#!/bin/sh
url=""
for a in "$@"; do url="$a"; done
curl -fsS "$url" >/dev/null || exit 1
printf '{"format":{"duration":"120.0","bit_rate":"5000000","format_name":"mp4"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080}]}'
`
	if err := os.WriteFile(fakeProbe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFprobePath = fakeProbe

	strmID := guid.New()
	strmPath := filepath.Join(tmp, "loop.strm")
	_ = os.WriteFile(strmPath, []byte(upstream.URL+"/video.mp4\n"), 0o644)
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: strmID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Loop", Path: strmPath, IsStrm: true,
	})
	src := &sqlite.MediaSourceRecord{ID: strmID, ItemID: strmID, Name: "Loop", Path: strmPath, Container: "strm", IsRemote: true}
	_ = repo.UpsertMediaSourceAndStreams(ctx, strmID, *src)

	updated, err := h.lazyProbeStrmSourceWithOpts(ctx, strmID, src, upstream.URL+"/video.mp4", map[string]string{"Authorization": "Bearer secret-tok"}, true)
	if err != nil {
		t.Fatalf("lazyProbeStrmSourceWithOpts failed: %v", err)
	}
	if updated == nil || updated.RuntimeTicks <= 0 {
		t.Fatalf("expected probed RuntimeTicks > 0, got %+v", updated)
	}
	if gotAuth != "Bearer secret-tok" {
		t.Fatalf("expected upstream Authorization header 'Bearer secret-tok', got %q", gotAuth)
	}
}

func TestStreamingSubtitleExtractionHonorsStrmLoopbackAllowlist(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "sub_loopback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("FAKE-MKV-BYTES"))
	}))
	defer upstream.Close()
	parsedUp, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	fakeFFmpeg := filepath.Join(tmp, "fake_ffmpeg.sh")
	script := `#!/bin/sh
prev=""
input=""
out=""
for a in "$@"; do
  if [ "$prev" = "-i" ]; then
    input="$a"
  fi
  prev="$a"
  out="$a"
done
curl -fsS "$input" >/dev/null || exit 1
printf 'WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nLoopback Sub\n' > "$out"
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = fakeFFmpeg

	reg := plugins.NewRegistry()
	strmPlugin := strm.New(true)
	if err := strmPlugin.Configure(map[string]any{
		"enabled":                true,
		"allowed_loopback_hosts": parsedUp.Host,
	}); err != nil {
		t.Fatalf("configure strm plugin: %v", err)
	}
	reg.Register(strmPlugin)

	libDir := filepath.Join(tmp, "media")
	_ = os.MkdirAll(libDir, 0o755)
	lib, _ := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})

	strmPath := filepath.Join(libDir, "loopback.strm")
	_ = os.WriteFile(strmPath, []byte(upstream.URL+"/movie.mkv\n"), 0o644)
	itemID := guid.New()
	msID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "LoopSub", Path: strmPath, IsStrm: true,
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: itemID, Name: "loopback.strm", Path: strmPath, Container: "strm", IsRemote: true,
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: false},
		},
	}})

	h := New(repo, playback.New(repo, reg, cfg), imaging.New(repo))
	h.SetPluginRegistry(reg)
	h.SetExtractor(transcode.NewExtractor(cfg))
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Allowlisted loopback STRM host extracts embedded subtitle successfully via ExtractSubtitleWithOptions.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/2/Stream.vtt", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Loopback Sub") {
		t.Fatalf("expected 200 with extracted VTT for allowlisted loopback STRM, got %d body=%q", rec.Code, rec.Body.String())
	}

	// 2. Removing loopback host from allowlist rejects extraction.
	if err := strmPlugin.Configure(map[string]any{
		"enabled":                true,
		"allowed_loopback_hosts": "",
	}); err != nil {
		t.Fatal(err)
	}
	recBlocked := httptest.NewRecorder()
	mux.ServeHTTP(recBlocked, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/2/Stream.vtt", nil))
	if recBlocked.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when loopback host removed from allowlist, got %d body=%q", recBlocked.Code, recBlocked.Body.String())
	}
}


