package streaming

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func TestSubtitleExtractionContainmentAndToggle(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "library")
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "sub_contain.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	fakeFFmpeg := filepath.Join(tmp, "fake_ffmpeg.sh")
	script := `#!/bin/sh
out=""
for arg in "$@"; do out="$arg"; done
printf 'WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nExtracted OK\n' > "$out"
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	repo := sqlite.NewLibraryRepo(store)
	ctx := context.Background()
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer tcMgr.Close()
	tcMgr.SetStore(store)

	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.SetExtractor(transcode.NewExtractor(cfg))
	h.SetTranscodeManager(tcMgr)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	addItem := func(name, mediaPath string, extraStreams ...sqlite.MediaStreamRecord) (string, string) {
		itemID := guid.New()
		msID := guid.New()
		_ = repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: itemID, LibraryID: lib.ID, Type: "Movie", MediaType: "Video", Name: name, Container: "mkv", Path: mediaPath,
		})
		streams := append([]sqlite.MediaStreamRecord{
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 2, StreamType: "Subtitle", Codec: "subrip", IsExternal: false, Path: ""},
		}, extraStreams...)
		_ = repo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
			ID: msID, ItemID: itemID, Name: name, Path: mediaPath, Container: "mkv", Streams: streams,
		}})
		return itemID, msID
	}

	// 1. Symlink escaping registered library -> 403
	secretOutside := filepath.Join(outsideDir, "secret.mkv")
	_ = os.WriteFile(secretOutside, []byte("secret"), 0o644)
	escapeLink := filepath.Join(libDir, "escape.mkv")
	if err := os.Symlink(secretOutside, escapeLink); err != nil {
		t.Fatal(err)
	}
	escID, escMS := addItem("Escape", escapeLink)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+escID+"/"+escMS+"/Subtitles/2/Stream.vtt", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for symlink outside library, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Symlink inside library resolving to .strm -> 403
	strmFile := filepath.Join(libDir, "target.strm")
	_ = os.WriteFile(strmFile, []byte("http://127.0.0.1/secret\n"), 0o644)
	strmLink := filepath.Join(libDir, "fake.mkv")
	if err := os.Symlink(strmFile, strmLink); err != nil {
		t.Fatal(err)
	}
	strmID, strmMS := addItem("StrmLink", strmLink)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+strmID+"/"+strmMS+"/Subtitles/2/Stream.vtt", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for symlink resolving to .strm, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Non-regular file (FIFO) inside library -> 403 without blocking
	fifoPath := filepath.Join(libDir, "pipe.mkv")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatal(err)
	}
	fifoID, fifoMS := addItem("FIFO", fifoPath)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+fifoID+"/"+fifoMS+"/Subtitles/2/Stream.vtt", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for FIFO media file, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Valid local regular file inside library succeeds when EnableSubtitleExtraction=true
	goodMKV := filepath.Join(libDir, "good.mkv")
	extSRT := filepath.Join(libDir, "good.srt")
	_ = os.WriteFile(goodMKV, []byte("valid-mkv"), 0o644)
	_ = os.WriteFile(extSRT, []byte("1\n00:00:01,000 --> 00:00:02,000\nExternal OK\n"), 0o644)
	goodID, goodMS := addItem("Good", goodMKV, sqlite.MediaStreamRecord{
		StreamIndex: 3, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: extSRT,
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+goodID+"/"+goodMS+"/Subtitles/2/Stream.vtt", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Extracted OK") {
		t.Fatalf("expected 200 extracted VTT, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Disable EnableSubtitleExtraction -> embedded extraction returns 404, external subtitle still returns 200
	ffOpts, _ := json.Marshal(map[string]any{"EnableSubtitleExtraction": false})
	if _, err := store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`,
		"encoding_ffmpeg_options", string(ffOpts), time.Now().UTC().Unix(),
	); err != nil {
		t.Fatal(err)
	}
	tcMgr.ReloadEncodingOptions(ctx)

	recEmbOff := httptest.NewRecorder()
	mux.ServeHTTP(recEmbOff, httptest.NewRequest(http.MethodGet, "/Videos/"+goodID+"/"+goodMS+"/Subtitles/2/Stream.vtt", nil))
	if recEmbOff.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when EnableSubtitleExtraction=false, got %d", recEmbOff.Code)
	}
	recExtOK := httptest.NewRecorder()
	mux.ServeHTTP(recExtOK, httptest.NewRequest(http.MethodGet, "/Videos/"+goodID+"/"+goodMS+"/Subtitles/3/Stream.vtt", nil))
	if recExtOK.Code != http.StatusOK || !strings.Contains(recExtOK.Body.String(), "External OK") {
		t.Fatalf("expected external subtitle 200 when EnableSubtitleExtraction=false, got %d body=%s", recExtOK.Code, recExtOK.Body.String())
	}
}
