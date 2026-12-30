package transcode

import (
	"slices"
	"strings"
	"testing"
	"time"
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
