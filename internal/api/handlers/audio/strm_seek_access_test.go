package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAudioV0107AuditStrm302StartTimeSeekAndPermissionDenied(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "audio_v0107.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("PROXIED_MP3"))
	}))
	defer upstream.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(tmp)

	// Fake ffmpeg binary that echoes its argv so we can verify -ss transcoding on StartTimeTicks > 0
	if runtime.GOOS != "windows" {
		fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg.sh")
		_ = os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755)
		cfg.FFmpegPath = fakeFFmpeg
	}

	mp3Path := filepath.Join(tmp, "track.mp3")
	lrcPath := filepath.Join(tmp, "track.lrc")
	strmPath := filepath.Join(tmp, "remote.strm")
	_ = os.WriteFile(mp3Path, []byte("LOCAL_MP3_BYTES"), 0o644)
	_ = os.WriteFile(lrcPath, []byte("[00:01.00]Hello\n"), 0o644)
	_ = os.WriteFile(strmPath, []byte("https://93.184.216.34/song.mp3\n"), 0o644)

	localID := guid.New()
	strmID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: localID, LibraryID: "lib1", Type: "Audio", MediaType: "Audio", Name: "Local Song", Path: mp3Path,
	})
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: strmID, LibraryID: "lib1", Type: "Audio", MediaType: "Audio", Name: "Remote Song", Path: strmPath, IsStrm: true,
	})

	h := New(repo, cfg)
	h.SetProxyClient(upstream.Client())
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. [M-12] Default .strm with EnableSTRM302=true returns 302 Found + Cache-Control: no-store
	for _, ep := range []string{
		"/Audio/" + strmID + "/stream",
		"/Audio/" + strmID + "/universal?Container=mp3",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusFound {
			t.Fatalf("GET %s expected 302 Found, got %d body=%q", ep, rec.Code, rec.Body.String())
		}
		if loc := rec.Header().Get("Location"); loc != "https://93.184.216.34/song.mp3" {
			t.Fatalf("GET %s unexpected Location %q", ep, loc)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s expected Cache-Control: no-store, got %q", ep, cc)
		}
	}

	// SetStreamResolverFull with is302=true redirects, and ?proxy=1 forces proxy instead of 302
	h.SetStreamResolverFull(func(_ context.Context, _ string) (string, bool, error) {
		return upstream.URL + "/song.mp3", true, nil
	})
	rec302 := httptest.NewRecorder()
	mux.ServeHTTP(rec302, httptest.NewRequest(http.MethodGet, "/Audio/"+strmID+"/stream", nil))
	if rec302.Code != http.StatusFound || rec302.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("SetStreamResolverFull(is302=true) expected 302 no-store, got %d cc=%q", rec302.Code, rec302.Header().Get("Cache-Control"))
	}
	recProxy := httptest.NewRecorder()
	mux.ServeHTTP(recProxy, httptest.NewRequest(http.MethodGet, "/Audio/"+strmID+"/stream?proxy=1", nil))
	if recProxy.Code != http.StatusOK || recProxy.Body.String() != "PROXIED_MP3" {
		t.Fatalf("?proxy=1 expected 200 PROXIED_MP3, got %d %q", recProxy.Code, recProxy.Body.String())
	}
	recUnivProxy := httptest.NewRecorder()
	mux.ServeHTTP(recUnivProxy, httptest.NewRequest(http.MethodGet, "/Audio/"+strmID+"/universal?Container=mp3&proxy=1", nil))
	if recUnivProxy.Code != http.StatusOK || recUnivProxy.Body.String() != "PROXIED_MP3" {
		t.Fatalf("universal ?proxy=1 expected 200 PROXIED_MP3, got %d %q", recUnivProxy.Code, recUnivProxy.Body.String())
	}
	// ResolverFull error -> 502
	h.SetStreamResolverFull(func(_ context.Context, _ string) (string, bool, error) {
		return "", false, os.ErrNotExist
	})
	recErr := httptest.NewRecorder()
	mux.ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "/Audio/"+strmID+"/stream", nil))
	if recErr.Code != http.StatusBadGateway {
		t.Fatalf("SetStreamResolverFull error expected 502, got %d", recErr.Code)
	}
	h.SetStreamResolverFull(nil)

	// 2. [M-12] handleUniversal with StartTimeTicks > 0 skips direct play and invokes FFmpeg -ss
	if runtime.GOOS != "windows" {
		recSeek := httptest.NewRecorder()
		mux.ServeHTTP(recSeek, httptest.NewRequest(http.MethodGet, "/Audio/"+localID+"/universal?Container=mp3&StartTimeTicks=150000000", nil))
		if recSeek.Code != http.StatusOK {
			t.Fatalf("universal StartTimeTicks expected 200, got %d body=%q", recSeek.Code, recSeek.Body.String())
		}
		if !strings.Contains(recSeek.Body.String(), "-ss 15.000") {
			t.Fatalf("expected FFmpeg transcode with -ss 15.000 when StartTimeTicks > 0, got %q", recSeek.Body.String())
		}
	}

	// 3. [Task 1 / M-7] Permission denied on audio stream, transcode, and lyrics
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		var logBuf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })

		_ = os.Chmod(mp3Path, 0o000)
		_ = os.Chmod(lrcPath, 0o000)
		t.Cleanup(func() {
			_ = os.Chmod(mp3Path, 0o644)
			_ = os.Chmod(lrcPath, 0o644)
		})

		for _, tc := range []struct {
			name string
			url  string
			path string
		}{
			{"direct stream", "/Audio/" + localID + "/stream", mp3Path},
			{"lyrics", "/Audio/" + localID + "/Lyrics", lrcPath},
		} {
			logBuf.Reset()
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s permission denied expected 403, got %d body=%q", tc.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "permission denied reading media file") || strings.Contains(rec.Body.String(), tmp) {
				t.Fatalf("%s unexpected sanitized response: %q", tc.name, rec.Body.String())
			}
			logOut := logBuf.String()
			if !strings.Contains(logOut, "uid=") || !strings.Contains(logOut, "gid=") || !strings.Contains(logOut, tc.path) {
				t.Fatalf("%s expected uid/gid/path in slog output, got %q", tc.name, logOut)
			}
		}

		// Directory path on serveAudioFile -> 404, missing file -> 404
		dirRec := httptest.NewRecorder()
		serveAudioFile(dirRec, httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil), tmp)
		if dirRec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for directory audio file, got %d", dirRec.Code)
		}
		missRec := httptest.NewRecorder()
		serveAudioFile(missRec, httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil), filepath.Join(tmp, "nope.mp3"))
		if missRec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for missing audio file, got %d", missRec.Code)
		}

		// streamTranscodeAudio edge cases: blocked SSRF URL (502), missing local (404),
		// permission denied on unreadable parent dir (403), HEAD (200), semaphore full (503), bad ffmpeg (500)
		ssrfRec := httptest.NewRecorder()
		h.streamTranscodeAudio(ssrfRec, httptest.NewRequest(http.MethodGet, "/", nil), "http://169.254.169.254/a.mp3", "mp3", "mp3", 128000, 0, 2, 44100)
		if ssrfRec.Code != http.StatusBadGateway {
			t.Fatalf("streamTranscodeAudio SSRF expected 502, got %d", ssrfRec.Code)
		}
		missTransRec := httptest.NewRecorder()
		h.streamTranscodeAudio(missTransRec, httptest.NewRequest(http.MethodGet, "/", nil), filepath.Join(tmp, "missing.flac"), "mp3", "mp3", 128000, 0, 2, 44100)
		if missTransRec.Code != http.StatusNotFound {
			t.Fatalf("streamTranscodeAudio missing expected 404, got %d", missTransRec.Code)
		}
		noExecDir := filepath.Join(tmp, "lockeddir")
		_ = os.MkdirAll(noExecDir, 0o755)
		lockedSub := filepath.Join(noExecDir, "a.flac")
		_ = os.WriteFile(lockedSub, []byte("FLAC"), 0o644)
		_ = os.Chmod(noExecDir, 0o000)
		t.Cleanup(func() { _ = os.Chmod(noExecDir, 0o755) })
		permTransRec := httptest.NewRecorder()
		h.streamTranscodeAudio(permTransRec, httptest.NewRequest(http.MethodGet, "/", nil), lockedSub, "mp3", "mp3", 128000, 0, 2, 44100)
		if permTransRec.Code != http.StatusForbidden {
			t.Fatalf("streamTranscodeAudio permission denied expected 403, got %d", permTransRec.Code)
		}
		_ = os.Chmod(mp3Path, 0o644)
		headTransRec := httptest.NewRecorder()
		h.streamTranscodeAudio(headTransRec, httptest.NewRequest(http.MethodHead, "/", nil), mp3Path, "mp3", "mp3", 128000, 0, 2, 44100)
		if headTransRec.Code != http.StatusOK {
			t.Fatalf("streamTranscodeAudio HEAD expected 200, got %d", headTransRec.Code)
		}
		// Fill semaphore -> 503
		for i := 0; i < cap(h.transcodeSem); i++ {
			h.transcodeSem <- struct{}{}
		}
		semRec := httptest.NewRecorder()
		h.streamTranscodeAudio(semRec, httptest.NewRequest(http.MethodGet, "/", nil), mp3Path, "mp3", "mp3", 128000, 0, 2, 44100)
		if semRec.Code != http.StatusServiceUnavailable {
			t.Fatalf("streamTranscodeAudio full semaphore expected 503, got %d", semRec.Code)
		}
		for i := 0; i < cap(h.transcodeSem); i++ {
			<-h.transcodeSem
		}
		// Bad ffmpeg path -> sanitized 500
		cfg.Update(func(c *config.Config) { c.FFmpegPath = filepath.Join(tmp, "no-such-ffmpeg") })
		badFFRec := httptest.NewRecorder()
		h.streamTranscodeAudio(badFFRec, httptest.NewRequest(http.MethodGet, "/", nil), mp3Path, "mp3", "mp3", 128000, 0, 2, 44100)
		if badFFRec.Code != http.StatusInternalServerError || strings.Contains(badFFRec.Body.String(), "no-such-ffmpeg") {
			t.Fatalf("streamTranscodeAudio bad ffmpeg expected sanitized 500, got %d %q", badFFRec.Code, badFFRec.Body.String())
		}
	}

	// sanitizeProxyAudioContentType & isContainerAllowed edge cases
	if sanitizeProxyAudioContentType("audio/mpeg; charset=utf-8", "") != "audio/mpeg" ||
		sanitizeProxyAudioContentType("text/html", "") != "application/octet-stream" ||
		sanitizeProxyAudioContentType("", "audio/flac") != "audio/flac" ||
		sanitizeProxyAudioContentType("", "") != "application/octet-stream" ||
		sanitizeProxyAudioContentType("invalid/type;=", "") != "application/octet-stream" ||
		sanitizeProxyAudioContentType("application/ogg", "") != "application/ogg" {
		t.Fatal("unexpected sanitizeProxyAudioContentType behavior")
	}
	if !isContainerAllowed(".mp3", []string{"*"}) || isContainerAllowed(".flac", []string{"mp3"}) {
		t.Fatal("unexpected isContainerAllowed behavior")
	}

	// 4. DB closed error is sanitized (no raw sqlite error leaked)
	st.Close()
	recDBErr := httptest.NewRecorder()
	mux.ServeHTTP(recDBErr, httptest.NewRequest(http.MethodGet, "/Audio/"+localID+"/stream", nil))
	if recDBErr.Code != http.StatusInternalServerError || strings.Contains(recDBErr.Body.String(), "sql:") {
		t.Fatalf("expected sanitized 500 on closed DB, got %d %q", recDBErr.Code, recDBErr.Body.String())
	}
	recUnivDBErr := httptest.NewRecorder()
	mux.ServeHTTP(recUnivDBErr, httptest.NewRequest(http.MethodGet, "/Audio/"+localID+"/universal", nil))
	if recUnivDBErr.Code != http.StatusInternalServerError || strings.Contains(recUnivDBErr.Body.String(), "sql:") {
		t.Fatalf("expected sanitized 500 on closed DB universal, got %d %q", recUnivDBErr.Code, recUnivDBErr.Body.String())
	}
	recLrcDBErr := httptest.NewRecorder()
	mux.ServeHTTP(recLrcDBErr, httptest.NewRequest(http.MethodGet, "/Audio/"+localID+"/Lyrics", nil))
	if recLrcDBErr.Code != http.StatusInternalServerError || strings.Contains(recLrcDBErr.Body.String(), "sql:") {
		t.Fatalf("expected sanitized 500 on closed DB lyrics, got %d %q", recLrcDBErr.Code, recLrcDBErr.Body.String())
	}
}

func TestServeAudioFileContainmentAndDirectStreamChecks(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "music")
	outsideDir := filepath.Join(tmp, "outside")
	_ = os.MkdirAll(libDir, 0o755)
	_ = os.MkdirAll(outsideDir, 0o755)

	st, err := sqlite.Open(filepath.Join(tmp, "contain.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(tmp)
	cfg.Update(func(c *config.Config) { c.RemoteClientBitrateLimit = 128_000 })

	outsideAudio := filepath.Join(outsideDir, "secret.mp3")
	_ = os.WriteFile(outsideAudio, []byte("ID3-SECRET"), 0o644)
	escapedLink := filepath.Join(libDir, "escaped.mp3")
	_ = os.Symlink(outsideAudio, escapedLink)
	danglingLink := filepath.Join(libDir, "dangling.mp3")
	_ = os.Symlink(filepath.Join(outsideDir, "missing.mp3"), danglingLink)

	h := New(repo, cfg)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Before any library is registered: symlink escaping outside its own parent directory -> 403!
	wNoLibEsc := httptest.NewRecorder()
	rNoLibEsc := httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil)
	rNoLibEsc.RemoteAddr = "127.0.0.1:1234"
	h.serveAudioFile(wNoLibEsc, rNoLibEsc, escapedLink)
	if wNoLibEsc.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for symlink outside parent dir with 0 libraries, got %d", wNoLibEsc.Code)
	}
	wDangling := httptest.NewRecorder()
	h.serveAudioFile(wDangling, rNoLibEsc, danglingLink)
	if wDangling.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for dangling symlink, got %d", wDangling.Code)
	}

	// 2. Register library: symlink escaping outside registered library roots -> 403!
	lib, err := repo.CreateLibrary(ctx, "Music", "music", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}
	escID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: escID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Audio", MediaType: "Audio", Name: "Escaped", Path: escapedLink, Container: "mp3",
	})
	reqEsc := httptest.NewRequest(http.MethodGet, "/Audio/"+escID+"/stream", nil)
	reqEsc.RemoteAddr = "127.0.0.1:1234"
	recEsc := httptest.NewRecorder()
	mux.ServeHTTP(recEsc, reqEsc)
	if recEsc.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for symlink escaping registered library, got %d", recEsc.Code)
	}

	// 3. Non-Audio (Movie) item rejected with 404 on DirectStream!
	validTrack := filepath.Join(libDir, "song.mp3")
	_ = os.WriteFile(validTrack, []byte("ID3-OK"), 0o644)
	movID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: movID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "NotAudio", Path: validTrack, Container: "mp4",
	})
	reqMov := httptest.NewRequest(http.MethodGet, "/Audio/"+movID+"/stream", nil)
	reqMov.RemoteAddr = "127.0.0.1:1234"
	recMov := httptest.NewRecorder()
	mux.ServeHTTP(recMov, reqMov)
	if recMov.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for Video/Movie item on /Audio/{Id}/stream, got %d", recMov.Code)
	}

	// 4. FileSize*8/RuntimeTicks fallback bitrate estimation enforces RemoteClientBitrateLimit on WAN!
	fSize := int64(2_000_000)          // 2 MB
	rtTicks := int64(10 * ticksPerSecond) // 10s => 1.6 Mbps > 128 kbps
	unprobedAudioID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: unprobedAudioID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Audio", MediaType: "Audio", Name: "HighBitrateUnprobed",
		Path: validTrack, Container: "mp3", FileSize: &fSize, RuntimeTicks: &rtTicks,
	})
	reqWAN := httptest.NewRequest(http.MethodGet, "/Audio/"+unprobedAudioID+"/stream", nil)
	reqWAN.RemoteAddr = "8.8.8.8:4444"
	recWAN := httptest.NewRecorder()
	mux.ServeHTTP(recWAN, reqWAN)
	if recWAN.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on WAN when FileSize/RuntimeTicks exceeds RemoteClientBitrateLimit, got %d", recWAN.Code)
	}
	reqLAN := httptest.NewRequest(http.MethodGet, "/Audio/"+unprobedAudioID+"/stream", nil)
	reqLAN.RemoteAddr = "127.0.0.1:4444"
	recLAN := httptest.NewRecorder()
	mux.ServeHTTP(recLAN, reqLAN)
	if recLAN.Code != http.StatusOK {
		t.Fatalf("expected 200 on LAN for valid audio track, got %d", recLAN.Code)
	}

	// 5. Missing item on DirectStream & Lyrics -> 404; directory .lrc sidecar -> 404 (not 500)
	missID := guid.New()
	for _, ep := range []string{"/Audio/" + missID + "/stream", "/Audio/" + missID + "/Lyrics"} {
		r := httptest.NewRequest(http.MethodGet, ep, nil)
		r.RemoteAddr = "127.0.0.1:4444"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s, got %d", ep, w.Code)
		}
	}
	dirLRCTrack := filepath.Join(libDir, "dirlrc.mp3")
	_ = os.WriteFile(dirLRCTrack, []byte("ID3"), 0o644)
	_ = os.MkdirAll(filepath.Join(libDir, "dirlrc.lrc"), 0o755)
	dirLRCID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: dirLRCID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Audio", MediaType: "Audio", Name: "DirLRC", Path: dirLRCTrack, Container: "mp3",
	})
	wDirLRC := httptest.NewRecorder()
	mux.ServeHTTP(wDirLRC, httptest.NewRequest(http.MethodGet, "/Audio/"+dirLRCID+"/Lyrics", nil))
	if wDirLRC.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when .lrc sidecar is a directory, got %d", wDirLRC.Code)
	}

	// 6. proxyRemoteAudioWithHeaders custom headers, Range/If-Range, HEAD, SSRF block, and transport error
	h.httpClient = &http.Client{
		Transport: roundTripAudioFn(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "fail") {
				return nil, errors.New("upstream reset")
			}
			hdr := make(http.Header)
			hdr.Set("Content-Type", "")
			hdr.Set("Content-Length", "6")
			hdr.Set("Accept-Ranges", "bytes")
			hdr.Set("ETag", `"v1"`)
			return &http.Response{
				StatusCode: http.StatusPartialContent,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader("MP3DAT")),
			}, nil
		}),
	}
	rProxy := httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil)
	rProxy.Header.Set("Range", "bytes=0-5")
	rProxy.Header.Set("If-Range", `"v1"`)
	wProxy := httptest.NewRecorder()
	h.proxyRemoteAudioWithHeaders(wProxy, rProxy, "https://93.184.216.34/track.mp3", map[string]string{
		"Referer":       "https://93.184.216.34/",
		"Authorization": "Bearer secret",
		"Bad\r\nKey":    "ignored",
		"X-Other":       "ignored",
	})
	if wProxy.Code != http.StatusPartialContent || wProxy.Body.String() != "MP3DAT" {
		t.Fatalf("unexpected proxy response: %d %q", wProxy.Code, wProxy.Body.String())
	}
	wProxyHead := httptest.NewRecorder()
	h.proxyRemoteAudioWithHeaders(wProxyHead, httptest.NewRequest(http.MethodHead, "/Audio/x/stream", nil), "https://93.184.216.34/track.flac", nil)
	if wProxyHead.Code != http.StatusPartialContent || wProxyHead.Body.Len() != 0 {
		t.Fatalf("expected empty body on HEAD proxy, got %d %q", wProxyHead.Code, wProxyHead.Body.String())
	}
	wProxyErr := httptest.NewRecorder()
	h.proxyRemoteAudioWithHeaders(wProxyErr, httptest.NewRequest(http.MethodGet, "/", nil), "https://93.184.216.34/fail.mp3", nil)
	if wProxyErr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on upstream failure, got %d", wProxyErr.Code)
	}
	wProxySSRF := httptest.NewRecorder()
	h.proxyRemoteAudioWithHeaders(wProxySSRF, httptest.NewRequest(http.MethodGet, "/", nil), "http://169.254.169.254/secret.mp3", nil)
	if wProxySSRF.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on link-local SSRF url, got %d", wProxySSRF.Code)
	}

	// Oversized (>2 MiB) external .lrc sidecar -> 413 RequestEntityTooLarge
	bigLRCTrack := filepath.Join(libDir, "biglrc.mp3")
	_ = os.WriteFile(bigLRCTrack, []byte("ID3"), 0o644)
	_ = os.WriteFile(filepath.Join(libDir, "biglrc.lrc"), bytes.Repeat([]byte("[00:01.00]x\n"), 200_000), 0o644)
	bigLRCID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: bigLRCID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Audio", MediaType: "Audio", Name: "BigLRC", Path: bigLRCTrack, Container: "mp3",
	})
	wBigLRC := httptest.NewRecorder()
	mux.ServeHTTP(wBigLRC, httptest.NewRequest(http.MethodGet, "/Audio/"+bigLRCID+"/Lyrics", nil))
	if wBigLRC.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on >2MiB external LRC, got %d", wBigLRC.Code)
	}

	// Valid external .lrc sidecar -> 200 + intra-dir symlink in serveAudioFile -> 200
	goodLRCTrack := filepath.Join(libDir, "goodlrc.mp3")
	_ = os.WriteFile(goodLRCTrack, []byte("ID3-GOOD"), 0o644)
	_ = os.WriteFile(filepath.Join(libDir, "goodlrc.lrc"), []byte("[00:02.00]Synced line\n"), 0o644)
	goodLRCID := guid.New()
	_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: goodLRCID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Audio", MediaType: "Audio", Name: "GoodLRC", Path: goodLRCTrack, Container: "mp3",
	})
	wGoodLRC := httptest.NewRecorder()
	mux.ServeHTTP(wGoodLRC, httptest.NewRequest(http.MethodGet, "/Audio/"+goodLRCID+"/Lyrics", nil))
	if wGoodLRC.Code != http.StatusOK || !strings.Contains(wGoodLRC.Body.String(), "Synced line") {
		t.Fatalf("expected 200 on valid external LRC, got %d %q", wGoodLRC.Code, wGoodLRC.Body.String())
	}
	inDirLink := filepath.Join(libDir, "alias.mp3")
	_ = os.Symlink(goodLRCTrack, inDirLink)
	wInDir := httptest.NewRecorder()
	serveAudioFile(wInDir, httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil), inDirLink)
	if wInDir.Code != http.StatusOK {
		t.Fatalf("expected 200 on intra-dir symlink via serveAudioFile, got %d", wInDir.Code)
	}

	// 7. extractMP4Lyrics & readMP4DataBoxText 64-bit largesize (boxSize==1), boxSize==0, meta box, and max depth guard
	mp4Path := filepath.Join(tmp, "largebox.m4a")
	var dataPayload bytes.Buffer
	lyricBytes := []byte("[00:01.00]Hello MP4")
	dataBoxLen := uint64(16 + 8 + len(lyricBytes))
	var dataHdr [16]byte
	binary.BigEndian.PutUint32(dataHdr[0:4], 1)
	copy(dataHdr[4:8], "data")
	binary.BigEndian.PutUint64(dataHdr[8:16], dataBoxLen)
	dataPayload.Write(dataHdr[:])
	dataPayload.Write([]byte{0, 0, 0, 1, 0, 0, 0, 0})
	dataPayload.Write(lyricBytes)

	var lyrBox bytes.Buffer
	var lyrHdr [16]byte
	binary.BigEndian.PutUint32(lyrHdr[0:4], 1)
	copy(lyrHdr[4:8], "\xa9lyr")
	binary.BigEndian.PutUint64(lyrHdr[8:16], uint64(16+dataPayload.Len()))
	lyrBox.Write(lyrHdr[:])
	lyrBox.Write(dataPayload.Bytes())

	// Wrap inside 'meta' (4-byte version/flags) inside boxSize==0 'moov'
	var metaBox bytes.Buffer
	var metaHdr [8]byte
	binary.BigEndian.PutUint32(metaHdr[0:4], uint32(8+4+lyrBox.Len()))
	copy(metaHdr[4:8], "meta")
	metaBox.Write(metaHdr[:])
	metaBox.Write([]byte{0, 0, 0, 0})
	metaBox.Write(lyrBox.Bytes())

	var moov bytes.Buffer
	var moovHdr [8]byte
	binary.BigEndian.PutUint32(moovHdr[0:4], 0)
	copy(moovHdr[4:8], "moov")
	moov.Write(moovHdr[:])
	moov.Write(metaBox.Bytes())
	_ = os.WriteFile(mp4Path, moov.Bytes(), 0o644)

	mp4File, _ := os.Open(mp4Path)
	defer mp4File.Close()
	if got, _ := extractMP4Lyrics(mp4File, 0, int64(moov.Len()), maxMP4ScanDepth+1); got != "" {
		t.Fatalf("expected empty on depth > maxMP4ScanDepth, got %q", got)
	}
	if got, err := extractMP4Lyrics(mp4File, 0, int64(moov.Len()), 0); err != nil || got != "[00:01.00]Hello MP4" {
		t.Fatalf("expected extracted 64-bit MP4 lyrics, got %q err=%v", got, err)
	}

	// boxSize==0 'data' box in readMP4DataBoxText
	mp4ZeroData := filepath.Join(tmp, "zerodata.m4a")
	var zeroData bytes.Buffer
	var zdHdr [8]byte
	binary.BigEndian.PutUint32(zdHdr[0:4], 0)
	copy(zdHdr[4:8], "data")
	zeroData.Write(zdHdr[:])
	zeroData.Write([]byte{0, 0, 0, 1, 0, 0, 0, 0})
	zeroData.WriteString("ZeroSizeLyrics")
	_ = os.WriteFile(mp4ZeroData, zeroData.Bytes(), 0o644)
	zf, _ := os.Open(mp4ZeroData)
	defer zf.Close()
	if got := readMP4DataBoxText(zf, 0, int64(zeroData.Len())); got != "ZeroSizeLyrics" {
		t.Fatalf("expected ZeroSizeLyrics, got %q", got)
	}

	// resolveSafeLRCFile & isPathWithinRegisteredLibraries edge cases
	if (*Handler)(nil).isPathWithinRegisteredLibraries(ctx, validTrack) {
		t.Fatal("expected false on nil Handler")
	}
	_, _ = repo.CreateLibrary(ctx, "UncreatedRoot", "music", []string{"", filepath.Join(tmp, "not-yet-created-dir")})
	if h.isPathWithinRegisteredLibraries(ctx, outsideAudio) {
		t.Fatal("expected false for outsideAudio")
	}
	if p, c, err := h.resolveSafeLRCFile(ctx, "https://93.184.216.34/song.mp3"); p != "" || c != "" || err != nil {
		t.Fatalf("expected empty for HTTP audioPath")
	}
	// Symlink .lrc pointing to .strm or outside library is skipped safely
	strmTarget := filepath.Join(libDir, "fake.strm")
	_ = os.WriteFile(strmTarget, []byte("https://93.184.216.34/a.mp3"), 0o644)
	_ = os.Symlink(strmTarget, filepath.Join(libDir, "strmlink.lrc"))
	if p, _, _ := h.resolveSafeLRCFile(ctx, filepath.Join(libDir, "strmlink.mp3")); p != "" {
		t.Fatalf("expected symlink .lrc -> .strm to be rejected, got %q", p)
	}
	outsideLRC := filepath.Join(outsideDir, "escaped.lrc")
	_ = os.WriteFile(outsideLRC, []byte("[00:01.00]secret"), 0o644)
	_ = os.Symlink(outsideLRC, filepath.Join(libDir, "outlink.lrc"))
	if p, _, _ := h.resolveSafeLRCFile(ctx, filepath.Join(libDir, "outlink.mp3")); p != "" {
		t.Fatalf("expected symlink .lrc -> outsideDir to be rejected, got %q", p)
	}
	// Symlink to subdirectory inside libDir in serveAudioFile -> 404 (fi.IsDir)
	subDir := filepath.Join(libDir, "subdir")
	_ = os.MkdirAll(subDir, 0o755)
	dirLink := filepath.Join(libDir, "dirlink.mp3")
	_ = os.Symlink(subDir, dirLink)
	wDirSym := httptest.NewRecorder()
	h.serveAudioFile(wDirSym, httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil), dirLink)
	if wDirSym.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on symlink pointing to subdirectory, got %d", wDirSym.Code)
	}

	// Null-byte path in serveAudioFile & streamTranscodeAudioWithHeaders -> 500, directory -> 404
	wNull := httptest.NewRecorder()
	h.serveAudioFile(wNull, httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil), "bad\x00path.mp3")
	if wNull.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on null-byte path in serveAudioFile, got %d", wNull.Code)
	}
	wTCNull := httptest.NewRecorder()
	h.streamTranscodeAudioWithHeaders(wTCNull, httptest.NewRequest(http.MethodGet, "/", nil), "bad\x00path.mp3", nil, "mp3", "mp3", 128000, 0, 2, 44100)
	if wTCNull.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on null-byte path in streamTranscodeAudioWithHeaders, got %d", wTCNull.Code)
	}
	wTCDir := httptest.NewRecorder()
	h.streamTranscodeAudioWithHeaders(wTCDir, httptest.NewRequest(http.MethodGet, "/", nil), subDir, nil, "mp3", "mp3", 128000, 0, 2, 44100)
	if wTCDir.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on directory in streamTranscodeAudioWithHeaders, got %d", wTCDir.Code)
	}

	// Policy guards in streamTranscodeAudioWithHeaders: EnableMediaPlayback=false & EnableAudioPlaybackTranscoding=false
	for _, pol := range []dto.UserPolicy{
		{EnableMediaPlayback: false},
		{EnableMediaPlayback: true, EnableAudioPlaybackTranscoding: false},
	} {
		u := &sqlite.UserRecord{ID: guid.New(), Policy: pol}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: u}))
		w := httptest.NewRecorder()
		h.streamTranscodeAudioWithHeaders(w, req, validTrack, nil, "mp3", "mp3", 128000, 0, 2, 44100)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on disabled playback/transcode policy, got %d", w.Code)
		}
	}

	// SimultaneousStreamLimit without transcodeMgr enforces activePipeStreams cap -> 429
	cfg.Update(func(c *config.Config) { c.SimultaneousStreamLimit = 1 })
	h.activePipeStreams.Store(1)
	wLim := httptest.NewRecorder()
	h.streamTranscodeAudioWithHeaders(wLim, httptest.NewRequest(http.MethodGet, "/", nil), validTrack, nil, "mp3", "mp3", 128000, 0, 2, 44100)
	h.activePipeStreams.Store(0)
	if wLim.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when activePipeStreams exceeds SimultaneousStreamLimit, got %d", wLim.Code)
	}

	// Control-char URL in proxyRemoteAudioWithHeaders -> 502 + canAccessItem missing item & unknown user
	wCtrlURL := httptest.NewRecorder()
	h.proxyRemoteAudioWithHeaders(wCtrlURL, httptest.NewRequest(http.MethodGet, "/", nil), "https://93.184.216.34/\x7fbad", nil)
	if wCtrlURL.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on invalid upstream URL, got %d", wCtrlURL.Code)
	}
	nonAdmReq := httptest.NewRequest(http.MethodGet, "/", nil)
	nonAdmReq = nonAdmReq.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: &sqlite.UserRecord{ID: guid.New()}}))
	if !h.canAccessItem(nonAdmReq, guid.New()) {
		t.Fatalf("expected true on missing item when userRepo==nil")
	}
	h.SetUserRepo(sqlite.NewUserRepo(st))
	if h.canAccessItem(nonAdmReq, validTrackIDOrFallback(goodLRCID)) {
		t.Fatalf("expected false when caller user does not exist in userRepo")
	}
	for _, ep := range []string{"/Audio/" + goodLRCID + "/master.m3u8", "/Audio/" + goodLRCID + "/hls1/main/0.ts"} {
		r := httptest.NewRequest(http.MethodGet, ep, nil)
		r = r.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: &sqlite.UserRecord{ID: guid.New()}}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on %s for unknown user, got %d", ep, w.Code)
		}
	}
}

func validTrackIDOrFallback(id string) string { return id }

type roundTripAudioFn func(*http.Request) (*http.Response, error)

func (f roundTripAudioFn) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }


