package audio

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type flushTrackingWriter struct {
	bytes.Buffer
	flushes int
}

func (f *flushTrackingWriter) Flush() {
	f.flushes++
}

func TestBuildAudioFFmpegArgsWithStreamAndLowOverheadFlags(t *testing.T) {
	withIdx := strings.Join(buildAudioFFmpegArgsWithStream("/media/movie.mkv", "mp4", "aac", 192000, 0, 2, 0, 3), " ")
	for _, want := range []string{"-vn", "-sn", "-dn", "-threads 1", "-map 0:3", "-c:a aac", "-movflags frag_keyframe+empty_moov", "-frag_duration 1000000"} {
		if !strings.Contains(withIdx, want) {
			t.Fatalf("missing %q in args: %s", want, withIdx)
		}
	}

	withoutIdx := strings.Join(buildAudioFFmpegArgsWithStream("/music/song.flac", "mp3", "libmp3lame", 192000, 0, 2, 44100, -1), " ")
	if strings.Contains(withoutIdx, "-map ") {
		t.Fatalf("did not expect -map when audioStreamIndex < 0, got: %s", withoutIdx)
	}
	for _, want := range []string{"-vn", "-sn", "-dn", "-threads 1"} {
		if !strings.Contains(withoutIdx, want) {
			t.Fatalf("missing %q in args: %s", want, withoutIdx)
		}
	}
}

func TestAudioTranscodePacingAndCancellation(t *testing.T) {
	burst, rate := audioTranscodePaceParams(192_000, "aac", 2, 48_000)
	if burst < 512*1024 {
		t.Fatalf("expected AAC burst >= 512 KiB, got %d", burst)
	}
	if rate < 96*1024 {
		t.Fatalf("expected AAC steady rate >= 96 KiB/s (4x), got %d", rate)
	}

	// Lossless FLAC/PCM must never be throttled down to 192 kbps lossy rate.
	flacBurst, flacRate := audioTranscodePaceParams(192_000, "flac", 2, 48_000)
	if flacBurst < 2*1024*1024 {
		t.Fatalf("expected FLAC burst >= 2 MiB, got %d", flacBurst)
	}
	if flacRate < 768*1024 {
		t.Fatalf("expected FLAC steady rate >= 768 KiB/s, got %d", flacRate)
	}
	pcmBurst, pcmRate := audioTranscodePaceParams(192_000, "pcm_s16le", 2, 96_000)
	if pcmBurst < 2*1024*1024 || pcmRate < 1_536_000 {
		t.Fatalf("expected 96kHz PCM high pacing headroom, got burst=%d rate=%d", pcmBurst, pcmRate)
	}

	// Small burst (<= burstBytes) completes immediately with zero pacing sleep.
	small := bytes.Repeat([]byte("a"), 32*1024)
	wFast := &flushTrackingWriter{}
	start := time.Now()
	if err := copyPacedAudioStream(context.Background(), wFast, bytes.NewReader(small), 0, 64*1024, 32*1024); err != nil {
		t.Fatalf("copyPacedAudioStream fast burst failed: %v", err)
	}
	if wFast.Len() != len(small) {
		t.Fatalf("wrote %d bytes, want %d", wFast.Len(), len(small))
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("expected unthrottled burst, took %v", time.Since(start))
	}

	// Payload exceeding burstBytes paces smoothly and flushes before sleeping.
	payload := bytes.Repeat([]byte("b"), 48*1024)
	wPaced := &flushTrackingWriter{}
	paceStart := time.Now()
	if err := copyPacedAudioStream(context.Background(), wPaced, bytes.NewReader(payload), 0, 16*1024, 320*1024); err != nil {
		t.Fatalf("copyPacedAudioStream paced failed: %v", err)
	}
	if wPaced.Len() != len(payload) {
		t.Fatalf("wrote %d bytes, want %d", wPaced.Len(), len(payload))
	}
	if wPaced.flushes == 0 {
		t.Fatalf("expected flusher to flush before pacing sleep")
	}
	if time.Since(paceStart) < 25*time.Millisecond {
		t.Fatalf("expected paced transfer to sleep, finished too quickly in %v", time.Since(paceStart))
	}

	// Context cancellation aborts pacing sleep immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	huge := bytes.Repeat([]byte("c"), 128*1024)
	wCancel := &flushTrackingWriter{}
	cancelStart := time.Now()
	err := copyPacedAudioStream(ctx, wCancel, bytes.NewReader(huge), 0, 16*1024, 16*1024)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if time.Since(cancelStart) > 250*time.Millisecond {
		t.Fatalf("expected prompt cancel abort, took %v", time.Since(cancelStart))
	}
}

func TestUniversalAudioStreamIndexValidationAndDirectPlayPreservation(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "audio_idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	lib, err := repo.CreateLibrary(ctx, "Media", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	mkvPath := filepath.Join(tmp, "movie.mkv")
	mp3Path := filepath.Join(tmp, "song.mp3")
	if err := os.WriteFile(mkvPath, []byte("fake-mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mp3Path, []byte("ID3_DIRECT_MP3"), 0o644); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(tmp, "ffmpeg_args.txt")
	fakeFFmpeg := filepath.Join(tmp, "fake_ffmpeg.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"" + argsLog + "\"\nprintf 'FAKE_M4A_BYTES'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg

	movieItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Multi Audio Movie", Container: "mkv", Path: mkvPath,
	}
	if err := repo.UpsertItem(ctx, movieItem); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, movieItem.ID, []sqlite.MediaSourceRecord{{
		ID: "ms-mkv-1", ItemID: movieItem.ID, Name: "movie.mkv", Path: mkvPath, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hevc"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "ac3"},
			{StreamIndex: 4, StreamType: "Audio", Codec: "dts"},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	songItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Audio", MediaType: "Audio", Name: "Single Track MP3", Container: "mp3", Path: mp3Path,
	}
	if err := repo.UpsertItem(ctx, songItem); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, songItem.ID, []sqlite.MediaSourceRecord{{
		ID: "ms-mp3-1", ItemID: songItem.ID, Name: "song.mp3", Path: mp3Path, Container: "mp3",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Audio", Codec: "mp3"},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	noTranscodePol := sqlite.DefaultUserPolicy(false)
	noTranscodePol.EnableAudioPlaybackTranscoding = false
	viewer := &sqlite.UserRecord{ID: guid.New(), Name: "viewer", Policy: noTranscodePol, Config: sqlite.DefaultUserConfig()}
	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}

	h := New(repo, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Valid embedded audio stream index on MKV forwards -map 0:4 & -frag_duration 1000000
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/Audio/"+movieItem.ID+"/universal?Container=aac,m4a&TranscodingContainer=m4a&AudioCodec=aac&AudioBitrate=192000&MaxAudioChannels=2&AudioStreamIndex=4", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /Audio/{Id}/universal expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	recorded, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read recorded ffmpeg args: %v", err)
	}
	argStr := string(recorded)
	for _, want := range []string{"-map 0:4", "-vn", "-sn", "-dn", "-threads 1", "-frag_duration 1000000"} {
		if !strings.Contains(argStr, want) {
			t.Fatalf("expected ffmpeg args to contain %q, got: %s", want, argStr)
		}
	}

	// 2. Non-audio stream index (0 = Video) or non-numeric index returns 400 Bad Request
	for _, bad := range []string{"0", "99", "abc", "-1"} {
		recBad := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodGet, "/Audio/"+movieItem.ID+"/universal?Container=aac,m4a&TranscodingContainer=m4a&AudioStreamIndex="+bad, nil)
		reqBad = reqBad.WithContext(middleware.WithAuthContext(reqBad.Context(), &middleware.AuthContext{User: admin}))
		mux.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("AudioStreamIndex=%s expected 400, got %d body=%s", bad, recBad.Code, recBad.Body.String())
		}
	}

	// 3. Single-track MP3 with AudioStreamIndex=0 still DirectPlays even when EnableAudioPlaybackTranscoding=false
	recDirect := httptest.NewRecorder()
	reqDirect := httptest.NewRequest(http.MethodGet, "/Audio/"+songItem.ID+"/universal?Container=mp3,aac&AudioStreamIndex=0", nil)
	reqDirect = reqDirect.WithContext(middleware.WithAuthContext(reqDirect.Context(), &middleware.AuthContext{User: viewer}))
	mux.ServeHTTP(recDirect, reqDirect)
	if recDirect.Code != http.StatusOK || recDirect.Body.String() != "ID3_DIRECT_MP3" {
		t.Fatalf("expected single-track MP3 with AudioStreamIndex=0 to DirectPlay (200), got %d body=%q", recDirect.Code, recDirect.Body.String())
	}
}
