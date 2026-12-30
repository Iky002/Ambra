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

