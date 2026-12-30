package streaming

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/core/playback"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestServeLargeBitmapPGSSubtitleStreamsViaServeContent(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "library")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "pgs_stream.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	repo := sqlite.NewLibraryRepo(store)
	ctx := context.Background()
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.SetExtractor(transcode.NewExtractor(cfg))
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	mkvPath := filepath.Join(libDir, "bluray.mkv")
	if err := os.WriteFile(mkvPath, []byte("fake-mkv"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a 24 MiB sparse .sup (> old 16 MiB limit, < new 128 MiB bitmap limit)
	supPath := filepath.Join(libDir, "bluray.sup")
	f, err := os.Create(supPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("PG\x00\x01\x02\x03")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	const supSize = 24 << 20
	if err := f.Truncate(supSize); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// Create an oversized (> 128 MiB) sparse .sup that must still be rejected
	oversizedSup := filepath.Join(libDir, "oversized.sup")
	fBig, err := os.Create(oversizedSup)
	if err != nil {
		t.Fatal(err)
	}
	if err := fBig.Truncate(playback.MaxBitmapSubtitleFileSize + 1); err != nil {
		_ = fBig.Close()
		t.Fatal(err)
	}
	_ = fBig.Close()

	itemID := guid.New()
	msID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Blu-ray Movie", Container: "mkv", Path: mkvPath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: itemID, Name: "bluray.mkv", Path: mkvPath, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 2, StreamType: "Subtitle", Codec: "pgssub", IsExternal: true, Path: supPath},
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 3, StreamType: "Subtitle", Codec: "pgssub", IsExternal: true, Path: oversizedSup},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	// Range request on 24 MiB .sup returns 206 Partial Content via http.ServeContent (zero full-file RAM copy)
	reqRange := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/2/Stream.sup", nil)
	reqRange.Header.Set("Range", "bytes=0-5")
	recRange := httptest.NewRecorder()
	mux.ServeHTTP(recRange, reqRange)
	if recRange.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content for 24 MiB .sup Range request, got %d body=%s", recRange.Code, recRange.Body.String())
	}
	if got := recRange.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("unexpected Content-Type: %q", got)
	}
	if recRange.Body.String() != "PG\x00\x01\x02\x03" {
		t.Fatalf("unexpected Range payload: %q", recRange.Body.Bytes())
	}

	// HEAD request reports full 24 MiB Content-Length and 200 OK
	reqHead := httptest.NewRequest(http.MethodHead, "/Videos/"+itemID+"/"+msID+"/Subtitles/2/Stream.sup", nil)
	recHead := httptest.NewRecorder()
	mux.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for HEAD 24 MiB .sup, got %d", recHead.Code)
	}

	// Oversized > 256 MiB .sup is rejected with 500
	recBig := httptest.NewRecorder()
	mux.ServeHTTP(recBig, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/3/Stream.sup", nil))
	if recBig.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for >256 MiB .sup, got %d", recBig.Code)
	}
}

func TestGetSubtitleAsync202Then200(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "media")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fakeFFmpeg := filepath.Join(tmp, "slow-ffmpeg.sh")
	script := "#!/bin/sh\n" +
		"sleep 0.2\n" +
		"out=\"\"\n" +
		"for arg in \"$@\"; do out=\"$arg\"; done\n" +
		"printf 'PG\\x00\\x00\\x00\\x01\\x00\\x00\\x00\\x00\\x80\\x00\\x00' > \"$out\"\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "pgs_async.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	repo := sqlite.NewLibraryRepo(store)
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.SetExtractor(transcode.NewExtractor(cfg))
	h.asyncSubtitleWait = 40 * time.Millisecond
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})
	mkvPath := filepath.Join(libDir, "jurassic.mkv")
	if err := os.WriteFile(mkvPath, []byte("fake-mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	msID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Jurassic Park", Container: "mkv", Path: mkvPath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: itemID, Name: "jurassic.mkv", Path: mkvPath, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 5, StreamType: "Subtitle", Codec: "pgssub", IsExternal: false},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	// First poll with ?async=1 returns 202 Accepted quickly instead of blocking until proxy 504.
	rec202 := httptest.NewRecorder()
	mux.ServeHTTP(rec202, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/5/Stream.sup?async=1", nil))
	if rec202.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted on slow embedded PGS with ?async=1, got %d body=%s", rec202.Code, rec202.Body.String())
	}
	if rec202.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 202 response")
	}

	// Wait briefly for background singleflight FFmpeg to finish, then next poll returns 200 OK with .sup bytes.
	h.asyncSubtitleWait = 3 * time.Second
	rec200 := httptest.NewRecorder()
	mux.ServeHTTP(rec200, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/5/Stream.sup?async=1", nil))
	if rec200.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on follow-up ?async=1 poll, got %d body=%s", rec200.Code, rec200.Body.String())
	}
	if !strings.HasPrefix(rec200.Body.String(), "PG") {
		t.Fatalf("expected PGS payload starting with PG, got %q", rec200.Body.Bytes())
	}
}

func TestGetSubtitleProgressivePGSStreamAndCacheFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "media")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	countFile := filepath.Join(tmp, "stream-invocations.txt")
	fakeFFmpeg := filepath.Join(tmp, "stream-ffmpeg.sh")
	script := "#!/bin/sh\n" +
		"echo x >> \"" + countFile + "\"\n" +
		"printf 'PG\\000\\000\\000\\001\\000\\000\\000\\000\\200\\000\\000'\n" +
		"sleep 0.08\n" +
		"printf 'PG\\000\\000\\000\\002\\000\\000\\000\\000\\200\\000\\000'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "pgs_prog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	repo := sqlite.NewLibraryRepo(store)
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.SetExtractor(transcode.NewExtractor(cfg))
	h.asyncSubtitleWait = 3 * time.Second
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	mkvPath := filepath.Join(libDir, "blade_runner.mkv")
	if err := os.WriteFile(mkvPath, []byte("fake-mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	msID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Blade Runner", Container: "mkv", Path: mkvPath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: itemID, Name: "blade_runner.mkv", Path: mkvPath, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 5, StreamType: "Subtitle", Codec: "pgssub", IsExternal: false},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	// 1. Progressive stream returns 200 OK with X-Accel-Buffering: no and full concatenated payload
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/5/Stream.sup?stream=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for ?stream=1, got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("expected X-Accel-Buffering: no, got %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("unexpected Content-Type: %q", got)
	}
	wantBody := "PG\x00\x00\x00\x01\x00\x00\x00\x00\x80\x00\x00PG\x00\x00\x00\x02\x00\x00\x00\x00\x80\x00\x00"
	if rec.Body.String() != wantBody {
		t.Fatalf("unexpected streamed body: got %x want %x", rec.Body.Bytes(), wantBody)
	}

	// 2. Subsequent Range request hits committed cache file via http.ServeContent (206 Partial Content) without spawning FFmpeg again
	var recRange *httptest.ResponseRecorder
	for range 20 {
		reqRange := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/5/Stream.sup?stream=1", nil)
		reqRange.Header.Set("Range", "bytes=0-1")
		recRange = httptest.NewRecorder()
		mux.ServeHTTP(recRange, reqRange)
		if recRange.Code == http.StatusPartialContent {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if recRange.Code != http.StatusPartialContent || recRange.Body.String() != "PG" {
		t.Fatalf("expected cached 206 Partial Content 'PG', got code=%d body=%q", recRange.Code, recRange.Body.Bytes())
	}

	invRaw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(invRaw)), "\n"); len(lines) != 1 {
		t.Fatalf("expected 1 ffmpeg invocation across progressive + cached Range request, got %d", len(lines))
	}
}

func TestGetSubtitleProgressivePGSStream202OnSlowFirstByte(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "media")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fakeFFmpeg := filepath.Join(tmp, "slow-stream-ffmpeg.sh")
	script := "#!/bin/sh\n" +
		"sleep 0.2\n" +
		"printf 'PG\\000\\000\\000\\007\\000\\000\\000\\000\\200\\000\\000'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "pgs_prog_202.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	repo := sqlite.NewLibraryRepo(store)
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.SetExtractor(transcode.NewExtractor(cfg))
	h.asyncSubtitleWait = 40 * time.Millisecond
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	mkvPath := filepath.Join(libDir, "dune.mkv")
	if err := os.WriteFile(mkvPath, []byte("fake-mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	msID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Dune", Container: "mkv", Path: mkvPath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: itemID, Name: "dune.mkv", Path: mkvPath, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 3, StreamType: "Subtitle", Codec: "pgssub", IsExternal: false},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	rec202 := httptest.NewRecorder()
	mux.ServeHTTP(rec202, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/3/Stream.sup?stream=1", nil))
	if rec202.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted when first byte exceeds wait, got %d body=%s", rec202.Code, rec202.Body.String())
	}

	h.asyncSubtitleWait = 3 * time.Second
	rec200 := httptest.NewRecorder()
	mux.ServeHTTP(rec200, httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/"+msID+"/Subtitles/3/Stream.sup?stream=1", nil))
	if rec200.Code != http.StatusOK || !strings.HasPrefix(rec200.Body.String(), "PG") {
		t.Fatalf("expected 200 OK PGS payload on retry, got code=%d body=%x", rec200.Code, rec200.Body.Bytes())
	}
}


