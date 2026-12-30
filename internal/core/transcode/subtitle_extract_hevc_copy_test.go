package transcode

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
)

func TestSubtitleExtractTimeoutAndLowOverheadArgs(t *testing.T) {
	if defaultSubtitleExtractTimeout < 5*time.Minute {
		t.Fatalf("defaultSubtitleExtractTimeout = %v, want >= 5m for large Blu-ray MKVs", defaultSubtitleExtractTimeout)
	}

	args := BuildSubtitleExtractArgs("/media/bluray.mkv", 9, "sup", "/tmp/out.sup")
	joined := strings.Join(args, " ")
	for _, want := range []string{"-vn", "-an", "-dn", "-threads 1", "-map 0:9", "-c:s copy"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildSubtitleExtractArgs missing %q in %q", want, joined)
		}
	}
	if idxIn, idxVN := slices.Index(args, "-i"), slices.Index(args, "-vn"); idxIn < 0 || idxVN < idxIn {
		t.Fatalf("expected -vn after -i, got %v", args)
	}
}

func TestBuildFFmpegArgsHEVCCopyFMP4AddsHvc1Tag(t *testing.T) {
	caps := SoftwareOnlyCapabilities()

	hevcFmp4 := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/hevc_movie.mkv",
		VideoCodec:       "copy",
		SourceVideoCodec: "hevc",
		AudioCodec:       "aac",
		AudioBitrate:     192000,
		AudioChannels:    2,
		SegmentContainer: "m4s",
		SegmentDuration:  6,
	}, 0, "/tmp/hls", caps)
	joined := strings.Join(hevcFmp4, " ")
	if !strings.Contains(joined, "-c:v copy") || !strings.Contains(joined, "-tag:v hvc1") {
		t.Fatalf("expected -c:v copy and -tag:v hvc1 for HEVC fMP4 copy, got: %s", joined)
	}

	// TS container or H.264 source should not emit -tag:v hvc1
	hevcTS := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/hevc_movie.mkv",
		VideoCodec:       "copy",
		SourceVideoCodec: "hevc",
		AudioCodec:       "aac",
		AudioBitrate:     192000,
		AudioChannels:    2,
		SegmentContainer: "ts",
		SegmentDuration:  6,
	}, 0, "/tmp/hls", caps)
	if strings.Contains(strings.Join(hevcTS, " "), "-tag:v hvc1") {
		t.Fatalf("unexpected -tag:v hvc1 for ts container: %v", hevcTS)
	}

	h264Fmp4 := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/h264_movie.mkv",
		VideoCodec:       "copy",
		SourceVideoCodec: "h264",
		AudioCodec:       "aac",
		AudioBitrate:     192000,
		AudioChannels:    2,
		SegmentContainer: "m4s",
		SegmentDuration:  6,
	}, 0, "/tmp/hls", caps)
	if strings.Contains(strings.Join(h264Fmp4, " "), "-tag:v hvc1") {
		t.Fatalf("unexpected -tag:v hvc1 for h264 copy: %v", h264Fmp4)
	}
}

func TestExtractSubtitleAsyncPendingThenReady(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg.sh")
	script := "#!/bin/sh\n" +
		"sleep 0.2\n" +
		"out=\"\"\n" +
		"for arg in \"$@\"; do out=\"$arg\"; done\n" +
		"printf 'PG\\x00\\x00\\x00\\x01' > \"$out\"\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg

	ext := NewExtractor(cfg)
	ctx := context.Background()

	// 1. Short waitTimeout returns pending=true while background FFmpeg keeps running.
	p, pending, err := ext.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-async", "ms-1", 4, "sup", 40*time.Millisecond)
	if err != nil {
		t.Fatalf("ExtractSubtitleAsync unexpected error: %v", err)
	}
	if !pending || p != "" {
		t.Fatalf("expected pending=true and empty path on slow extraction, got pending=%v path=%q", pending, p)
	}

	// 2. Follow-up poll waits on the same singleflight job and returns the extracted cached .sup path.
	p2, pending2, err := ext.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-async", "ms-1", 4, "sup", 3*time.Second)
	if err != nil {
		t.Fatalf("second ExtractSubtitleAsync failed: %v", err)
	}
	if pending2 || p2 == "" {
		t.Fatalf("expected pending=false with valid path, got pending=%v path=%q", pending2, p2)
	}
	raw, err := os.ReadFile(p2)
	if err != nil || !strings.HasPrefix(string(raw), "PG") {
		t.Fatalf("unexpected extracted .sup content: err=%v data=%q", err, raw)
	}

	// 3. Subsequent call hits cache immediately without spawning FFmpeg.
	p3, pending3, err := ext.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-async", "ms-1", 4, "sup", 1*time.Millisecond)
	if err != nil || pending3 || p3 != p2 {
		t.Fatalf("expected immediate cache hit, got path=%q pending=%v err=%v", p3, pending3, err)
	}
}

func TestBuildSubtitleStreamExtractArgs(t *testing.T) {
	args := BuildSubtitleStreamExtractArgs("/media/bluray.mkv", 9)
	joined := strings.Join(args, " ")
	for _, want := range []string{"-vn", "-an", "-dn", "-threads 1", "-map 0:9", "-c:s copy", "-f sup", "pipe:1"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildSubtitleStreamExtractArgs missing %q in %q", want, joined)
		}
	}
	if idxIn, idxVN := slices.Index(args, "-i"), slices.Index(args, "-vn"); idxIn < 0 || idxVN < idxIn {
		t.Fatalf("expected -vn after -i, got %v", args)
	}
}

func TestStreamSubtitlePGSProgressiveSharedAndCached(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	countFile := filepath.Join(tmp, "invocations.txt")
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg-stream.sh")
	script := "#!/bin/sh\n" +
		"echo x >> \"" + countFile + "\"\n" +
		"printf 'PG\\000\\000\\000\\001\\000\\000\\000\\000\\200\\000\\000'\n" +
		"sleep 0.15\n" +
		"printf 'PG\\000\\000\\000\\002\\000\\000\\000\\000\\200\\000\\000'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	ext := NewExtractor(cfg)
	ctx := context.Background()

	wantPayload := "PG\x00\x00\x00\x01\x00\x00\x00\x00\x80\x00\x00PG\x00\x00\x00\x02\x00\x00\x00\x00\x80\x00\x00"

	type streamResult struct {
		data          []byte
		firstChunkAt  time.Time
		finishedAt    time.Time
		cachedPath    string
		streamed      bool
		pending       bool
		err           error
	}
	runReader := func() streamResult {
		var r streamResult
		r.cachedPath, r.streamed, r.pending, r.err = ext.StreamSubtitlePGS(
			ctx, mediaFile, nil, false, "item-stream", "ms-1", 4, 256<<20, 3*time.Second,
			func(chunk []byte) error {
				if r.firstChunkAt.IsZero() {
					r.firstChunkAt = time.Now()
				}
				r.data = append(r.data, chunk...)
				return nil
			},
		)
		r.finishedAt = time.Now()
		return r
	}

	resCh := make(chan streamResult, 2)
	go func() { resCh <- runReader() }()
	// Slight stagger so second reader joins the active job while producer is mid-stream
	time.Sleep(20 * time.Millisecond)
	go func() { resCh <- runReader() }()

	r1 := <-resCh
	r2 := <-resCh
	for i, r := range []streamResult{r1, r2} {
		if r.err != nil {
			t.Fatalf("reader %d error: %v", i+1, r.err)
		}
		if r.pending {
			t.Fatalf("reader %d unexpectedly returned pending=true", i+1)
		}
		if !r.streamed {
			t.Fatalf("reader %d expected streamed=true", i+1)
		}
		if string(r.data) != wantPayload {
			t.Fatalf("reader %d payload mismatch: got %x, want %x", i+1, r.data, wantPayload)
		}
		if r.finishedAt.Sub(r.firstChunkAt) < 50*time.Millisecond {
			t.Fatalf("reader %d did not receive first chunk progressively before stream finished (delta=%v)", i+1, r.finishedAt.Sub(r.firstChunkAt))
		}
	}

	// Verify FFmpeg was spawned only once for both concurrent readers
	invRaw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(invRaw)), "\n"); len(lines) != 1 {
		t.Fatalf("expected 1 ffmpeg spawn for concurrent readers, got %d", len(lines))
	}

	// Wait briefly if producer rename is finishing, then verify cache hit without spawning ffmpeg again
	var cachedPath string
	var streamed, pending bool
	for range 20 {
		cachedPath, streamed, pending, err = ext.StreamSubtitlePGS(
			ctx, mediaFile, nil, false, "item-stream", "ms-1", 4, 256<<20, 1*time.Second,
			func(chunk []byte) error {
				t.Fatalf("cache hit must not invoke onChunk")
				return nil
			},
		)
		if err == nil && !streamed && !pending && cachedPath != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil || streamed || pending || cachedPath == "" {
		t.Fatalf("expected cache hit after progressive stream, got path=%q streamed=%v pending=%v err=%v", cachedPath, streamed, pending, err)
	}
	cachedBytes, err := os.ReadFile(cachedPath)
	if err != nil || string(cachedBytes) != wantPayload {
		t.Fatalf("unexpected cached .sup bytes: err=%v got=%x", err, cachedBytes)
	}
}

func TestStreamSubtitlePGSPendingOnSlowFirstByte(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	countFile := filepath.Join(tmp, "invocations.txt")
	fakeFFmpeg := filepath.Join(tmp, "slow-stream.sh")
	script := "#!/bin/sh\n" +
		"echo x >> \"" + countFile + "\"\n" +
		"sleep 0.22\n" +
		"printf 'PG\\000\\000\\000\\011\\000\\000\\000\\000\\200\\000\\000'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "slow.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	ext := NewExtractor(cfg)
	ctx := context.Background()

	// 1. Short firstByteWait yields pending=true while FFmpeg continues in background
	cachedPath, streamed, pending, err := ext.StreamSubtitlePGS(
		ctx, mediaFile, nil, false, "item-slow", "ms-1", 2, 256<<20, 40*time.Millisecond,
		func(chunk []byte) error { return nil },
	)
	if err != nil || streamed || !pending || cachedPath != "" {
		t.Fatalf("expected pending=true on slow first byte, got path=%q streamed=%v pending=%v err=%v", cachedPath, streamed, pending, err)
	}

	// 2. Follow-up call joins the same producer and receives full payload
	var got []byte
	cachedPath2, streamed2, pending2, err := ext.StreamSubtitlePGS(
		ctx, mediaFile, nil, false, "item-slow", "ms-1", 2, 256<<20, 3*time.Second,
		func(chunk []byte) error {
			got = append(got, chunk...)
			return nil
		},
	)
	if err != nil || pending2 {
		t.Fatalf("follow-up StreamSubtitlePGS failed: err=%v pending=%v", err, pending2)
	}
	if streamed2 {
		if !strings.HasPrefix(string(got), "PG") {
			t.Fatalf("unexpected streamed bytes: %x", got)
		}
	} else if cachedPath2 == "" {
		t.Fatalf("expected either streamed bytes or cachedPath")
	}

	invRaw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(invRaw)), "\n"); len(lines) != 1 {
		t.Fatalf("expected single shared ffmpeg invocation, got %d", len(lines))
	}
}


