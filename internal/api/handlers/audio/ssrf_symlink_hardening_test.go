package audio

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/strm"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func buildMinimalFLACWithLyrics(lyrics string) []byte {
	// Minimal FLAC stream: "fLaC" + last-metadata-block VORBIS_COMMENT (type 4 | 0x80 = 0x84)
	vendor := []byte("test")
	comment := []byte("LYRICS=" + lyrics)
	vc := make([]byte, 0, 4+len(vendor)+4+4+len(comment))
	var tmp [4]byte
	binary.LittleEndian.PutUint32(tmp[:], uint32(len(vendor)))
	vc = append(vc, tmp[:]...)
	vc = append(vc, vendor...)
	binary.LittleEndian.PutUint32(tmp[:], 1)
	vc = append(vc, tmp[:]...)
	binary.LittleEndian.PutUint32(tmp[:], uint32(len(comment)))
	vc = append(vc, tmp[:]...)
	vc = append(vc, comment...)

	out := []byte("fLaC")
	out = append(out, 0x84, byte(len(vc)>>16), byte(len(vc)>>8), byte(len(vc)))
	out = append(out, vc...)
	return out
}

func TestAudioLoopbackSSRFBlockedAndAllowlisted(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "audio_ssrf.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var hits atomic.Int32
	loopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("LOOPBACK_AUDIO"))
	}))
	defer loopbackSrv.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(st)
	libDir := filepath.Join(tmp, "music")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Music", "music", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	strmPath := filepath.Join(libDir, "loopback.strm")
	if err := os.WriteFile(strmPath, []byte(loopbackSrv.URL+"/song.mp3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, Type: "Audio", MediaType: "Audio", Name: "Loopback Song", Path: strmPath, IsStrm: true,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	cfg.EnableSTRM302 = false
	h := New(repo, cfg)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Default handler MUST block loopback STRM across direct stream, universal transcode, and audio HLS
	for _, ep := range []string{
		"/Audio/" + itemID + "/stream?proxy=1",
		"/Audio/" + itemID + "/universal.mp3?Container=flac",
		"/Audio/" + itemID + "/master.m3u8",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("GET %s expected 502 blocking loopback SSRF, got %d body=%q", ep, rec.Code, rec.Body.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits to loopback server when blocked, got %d", hits.Load())
	}

	// 2. Allowlisted loopback host via STRM plugin registry IS permitted for proxy
	u, _ := url.Parse(loopbackSrv.URL)
	strmPlugin := strm.New(false)
	if err := strmPlugin.Configure(map[string]any{
		"allowed_loopback_hosts": []string{u.Host},
	}); err != nil {
		t.Fatal(err)
	}
	reg := plugins.NewRegistry()
	reg.Register(strmPlugin)
	h.SetPluginRegistry(reg)

	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/Audio/"+itemID+"/stream?proxy=1", nil))
	if recOK.Code != http.StatusOK || recOK.Body.String() != "LOOPBACK_AUDIO" {
		t.Fatalf("allowlisted loopback expected 200 LOOPBACK_AUDIO, got %d %q", recOK.Code, recOK.Body.String())
	}
}

func TestAudioLocalSymlinkContainmentAllPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test skipped on windows")
	}
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "music")
	outsideDir := filepath.Join(tmp, "outside")
	for _, d := range []string{libDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st, err := sqlite.Open(filepath.Join(tmp, "audio_symlink.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(st)
	lib, err := repo.CreateLibrary(ctx, "Music", "music", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	// Outside FLAC file containing embedded lyrics
	outsideFLAC := filepath.Join(outsideDir, "secret.flac")
	if err := os.WriteFile(outsideFLAC, buildMinimalFLACWithLyrics("[00:01.00]SECRET_LYRIC"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeFLAC := filepath.Join(libDir, "escape.flac")
	if err := os.Symlink(outsideFLAC, escapeFLAC); err != nil {
		t.Fatal(err)
	}
	escItemID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: escItemID, LibraryID: lib.ID, Type: "Audio", MediaType: "Audio", Name: "Escape FLAC", Path: escapeFLAC, Container: "flac",
	}); err != nil {
		t.Fatal(err)
	}

	// Outside STRM file with valid public URL, symlinked inside library
	outsideStrm := filepath.Join(outsideDir, "secret.strm")
	if err := os.WriteFile(outsideStrm, []byte("https://93.184.216.34/secret.mp3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeStrm := filepath.Join(libDir, "escape.strm")
	if err := os.Symlink(outsideStrm, escapeStrm); err != nil {
		t.Fatal(err)
	}
	escStrmID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: escStrmID, LibraryID: lib.ID, Type: "Audio", MediaType: "Audio", Name: "Escape STRM", Path: escapeStrm, IsStrm: true,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg.sh")
	marker := filepath.Join(tmp, "ffmpeg-ran.marker")
	if err := os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\necho ran > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = fakeFFmpeg

	h := New(repo, cfg)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. streamTranscodeAudioWithHeaders (universal transcode) rejects escaping symlink with 403
	recTrans := httptest.NewRecorder()
	mux.ServeHTTP(recTrans, httptest.NewRequest(http.MethodGet, "/Audio/"+escItemID+"/universal.mp3?Container=mp3", nil))
	if recTrans.Code != http.StatusForbidden {
		t.Fatalf("universal transcode escaping symlink expected 403, got %d body=%q", recTrans.Code, recTrans.Body.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("ffmpeg must not be invoked on escaping audio symlink")
	}

	// 2. handleLyrics embedded-tag fallback rejects escaping symlink with 403 and never leaks lyrics
	recLyr := httptest.NewRecorder()
	mux.ServeHTTP(recLyr, httptest.NewRequest(http.MethodGet, "/Audio/"+escItemID+"/Lyrics", nil))
	if recLyr.Code != http.StatusForbidden {
		t.Fatalf("lyrics embedded fallback escaping symlink expected 403, got %d body=%q", recLyr.Code, recLyr.Body.String())
	}
	if strings.Contains(recLyr.Body.String(), "SECRET_LYRIC") {
		t.Fatal("escaping symlink leaked embedded lyrics from outside library")
	}

	// 3. buildAudioHLSSessionParams rejects escaping symlink with 403
	recHLS := httptest.NewRecorder()
	mux.ServeHTTP(recHLS, httptest.NewRequest(http.MethodGet, "/Audio/"+escItemID+"/master.m3u8", nil))
	if recHLS.Code != http.StatusForbidden {
		t.Fatalf("audio HLS escaping symlink expected 403, got %d body=%q", recHLS.Code, recHLS.Body.String())
	}

	// 4. readFirstLineAudioURL and STRM resolution reject escaping .strm symlink
	if got := readFirstLineAudioURL(escapeStrm); got != "" {
		t.Fatalf("readFirstLineAudioURL must reject escaping symlink, got %q", got)
	}
	recStrm := httptest.NewRecorder()
	mux.ServeHTTP(recStrm, httptest.NewRequest(http.MethodGet, "/Audio/"+escStrmID+"/stream", nil))
	if recStrm.Code != http.StatusBadGateway {
		t.Fatalf("escaping .strm symlink expected 502, got %d body=%q", recStrm.Code, recStrm.Body.String())
	}
}
