package transcode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
)

func TestBuildFFmpegArgs71AudioDownmix(t *testing.T) {
	const wantPan = "pan=stereo|FL<1.0*FL+0.707*FC+0.707*BL+0.707*SL|FR<1.0*FR+0.707*FC+0.707*BR+0.707*SR"

	// 1. 7.1 (8ch) TrueHD / DTS-HD MA downmixed to stereo includes SL and SR side channels.
	args71 := BuildFFmpegArgs(SessionParams{
		InputPath:           "/media/truehd_71.mkv",
		VideoCodec:          "copy",
		AudioCodec:          "aac",
		AudioChannels:       2,
		SourceAudioChannels: 8,
	}, 0, "/tmp/out", SoftwareOnlyCapabilities())
	afIdx := indexOf(args71, "-af")
	if afIdx < 0 || afIdx+1 >= len(args71) || args71[afIdx+1] != wantPan {
		t.Fatalf("expected 7.1 pan=stereo filter %q, got args: %v", wantPan, args71)
	}

	// 2. 5.1 (6ch) downmixed to stereo also uses the updated pan filter.
	args51 := BuildFFmpegArgs(SessionParams{
		InputPath:           "/media/dts_51.mkv",
		VideoCodec:          "copy",
		AudioCodec:          "aac",
		AudioChannels:       2,
		SourceAudioChannels: 6,
	}, 0, "/tmp/out", SoftwareOnlyCapabilities())
	afIdx51 := indexOf(args51, "-af")
	if afIdx51 < 0 || args51[afIdx51+1] != wantPan {
		t.Fatalf("expected 5.1 pan=stereo filter %q, got args: %v", wantPan, args51)
	}

	// 3. Multi-channel output (7.1 -> 5.1) does NOT inject pan=stereo.
	argsMulti := BuildFFmpegArgs(SessionParams{
		InputPath:           "/media/truehd_71.mkv",
		VideoCodec:          "copy",
		AudioCodec:          "eac3",
		AudioChannels:       6,
		SourceAudioChannels: 8,
	}, 0, "/tmp/out", SoftwareOnlyCapabilities())
	if indexOf(argsMulti, "-af") >= 0 {
		t.Fatalf("did not expect -af pan=stereo when target AudioChannels=6, got: %v", argsMulti)
	}

	// 4. Audio copy does NOT inject pan=stereo.
	argsCopy := BuildFFmpegArgs(SessionParams{
		InputPath:           "/media/truehd_71.mkv",
		VideoCodec:          "copy",
		AudioCodec:          "copy",
		AudioChannels:       2,
		SourceAudioChannels: 8,
	}, 0, "/tmp/out", SoftwareOnlyCapabilities())
	if indexOf(argsCopy, "-af") >= 0 {
		t.Fatalf("did not expect -af pan=stereo when AudioCodec=copy, got: %v", argsCopy)
	}
}

func TestBuildFFmpegArgsDolbyVisionRPUStripping(t *testing.T) {
	caps := SoftwareOnlyCapabilities()

	// 1. DirectStream (VideoCodec=="copy") + DOVIWithHDR10 + StripDolbyVision -> injects -bsf:v hevc_metadata=remove_dovi=1
	for _, vrt := range []string{"DOVIWithHDR10", "doviwithhdr10", "DOVIWithHDR10Plus", "DOVIWithHLG", "DOVIWithSDR", ""} {
		args := BuildFFmpegArgs(SessionParams{
			InputPath:        "/media/dv_p8.mkv",
			VideoCodec:       "copy",
			AudioCodec:       "aac",
			VideoRangeType:   vrt,
			StripDolbyVision: true,
		}, 0, "/tmp/out", caps)
		bsfIdx := indexOf(args, "-bsf:v")
		if bsfIdx < 0 || bsfIdx+1 >= len(args) || args[bsfIdx+1] != "hevc_metadata=remove_dovi=1" {
			t.Fatalf("VideoRangeType=%q: expected -bsf:v hevc_metadata=remove_dovi=1, got: %v", vrt, args)
		}
		if cvIdx := indexOf(args, "-c:v"); cvIdx < 0 || args[cvIdx+1] != "copy" {
			t.Fatalf("VideoRangeType=%q: expected -c:v copy, got: %v", vrt, args)
		}
	}

	// 2. StripDolbyVision=false does NOT inject -bsf:v
	argsNoStrip := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/dv_p8.mkv",
		VideoCodec:       "copy",
		AudioCodec:       "aac",
		VideoRangeType:   "DOVIWithHDR10",
		StripDolbyVision: false,
	}, 0, "/tmp/out", caps)
	if indexOf(argsNoStrip, "-bsf:v") >= 0 {
		t.Fatalf("did not expect -bsf:v when StripDolbyVision=false, got: %v", argsNoStrip)
	}

	// 3. Profile 5 DOVI (no HDR10 base layer) and non-DV ranges do NOT inject -bsf:v even if StripDolbyVision=true
	for _, vrt := range []string{"DOVI", "HDR10", "HLG", "SDR"} {
		args := BuildFFmpegArgs(SessionParams{
			InputPath:        "/media/dv_p5.mkv",
			VideoCodec:       "copy",
			AudioCodec:       "aac",
			VideoRangeType:   vrt,
			StripDolbyVision: true,
		}, 0, "/tmp/out", caps)
		if indexOf(args, "-bsf:v") >= 0 {
			t.Fatalf("VideoRangeType=%q: did not expect -bsf:v, got: %v", vrt, args)
		}
	}

	// 4. Full video transcode (VideoCodec!="copy") does NOT inject -bsf:v
	argsTranscode := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/dv_p8.mkv",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		VideoRangeType:   "DOVIWithHDR10",
		StripDolbyVision: true,
	}, 0, "/tmp/out", caps)
	if indexOf(argsTranscode, "-bsf:v") >= 0 {
		t.Fatalf("did not expect -bsf:v when transcoding video, got: %v", argsTranscode)
	}

	// 5. sessionParamsDiffer detects StripDolbyVision change
	p1 := SessionParams{
		InputPath:        "/media/dv_p8.mkv",
		VideoCodec:       "copy",
		VideoRangeType:   "DOVIWithHDR10",
		StripDolbyVision: false,
	}
	p2 := p1
	p2.StripDolbyVision = true
	if !sessionParamsDiffer(p1, p2) {
		t.Fatal("expected sessionParamsDiffer to detect StripDolbyVision change")
	}
	if sessionParamsDiffer(p2, p2) {
		t.Fatal("expected identical SessionParams with StripDolbyVision=true not to differ")
	}
}

func TestBIFHDRMetadataAndFilterHelpers(t *testing.T) {
	tests := []struct {
		name      string
		opts      BIFOptions
		wantHDR   bool
		wantKnown bool
	}{
		{"empty", BIFOptions{}, false, false},
		{"IsHDR_true", BIFOptions{IsHDR: true}, true, true},
		{"VideoRange_HDR", BIFOptions{VideoRange: "HDR"}, true, true},
		{"VideoRange_DolbyVision", BIFOptions{VideoRange: "DolbyVision"}, true, true},
		{"VideoRange_SDR", BIFOptions{VideoRange: "SDR"}, false, true},
		{"VideoRangeType_HDR10", BIFOptions{VideoRangeType: "HDR10"}, true, true},
		{"VideoRangeType_HDR10Plus", BIFOptions{VideoRangeType: "HDR10Plus"}, true, true},
		{"VideoRangeType_HLG", BIFOptions{VideoRangeType: "HLG"}, true, true},
		{"VideoRangeType_DOVIWithHDR10", BIFOptions{VideoRangeType: "DOVIWithHDR10"}, true, true},
		{"VideoRangeType_DOVI", BIFOptions{VideoRangeType: "DOVI"}, true, true},
		{"VideoRangeType_SDR", BIFOptions{VideoRangeType: "SDR"}, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotHDR, gotKnown := isHDRBIFMetadata(tc.opts)
			if gotHDR != tc.wantHDR || gotKnown != tc.wantKnown {
				t.Fatalf("isHDRBIFMetadata(%+v) = (%v, %v), want (%v, %v)", tc.opts, gotHDR, gotKnown, tc.wantHDR, tc.wantKnown)
			}
		})
	}

	wantSDR := "fps=1/10,scale='min(320,iw)':-2"
	if got := buildBIFVideoFilter(10, 320, false); got != wantSDR {
		t.Fatalf("buildBIFVideoFilter(sdr) = %q, want %q", got, wantSDR)
	}
	wantHDR := "fps=1/10,scale='min(320,iw)':-2,zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
	if got := buildBIFVideoFilter(10, 320, true); got != wantHDR {
		t.Fatalf("buildBIFVideoFilter(hdr) = %q, want %q", got, wantHDR)
	}
}

func TestGenerateBIFHDRTonemappingAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mocks require unix")
	}

	tmp := t.TempDir()
	mediaFile := filepath.Join(tmp, "hdr_movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("dummy-hdr-media"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fake ffmpeg that handles both `-filters` probe and BIF frame extraction.
	argsLog := filepath.Join(tmp, "bif_hdr_args.log")
	filterModeFile := filepath.Join(tmp, "filter_mode.txt")
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg-hdr-bif.sh")
	ffScript := fmt.Sprintf(`#!/bin/sh
if [ "$2" = "-filters" ]; then
  mode=$(cat %q 2>/dev/null || echo "both")
  if [ "$mode" = "both" ]; then
    printf "Filters:\n  .SC zscale V->V Apply resizing\n  ... tonemap V->V Tonemap\n"
    exit 0
  elif [ "$mode" = "missing" ]; then
    printf "Filters:\n  .SC zscale V->V Apply resizing\n"
    exit 0
  else
    exit 1
  fi
fi
printf "%%s\n" "$@" > %q
for last; do :; done
outDir=$(dirname "$last")
printf "FAKEJPEGDATA" > "$outDir/frame_000001.jpg"
exit 0
`, filterModeFile, argsLog)
	if err := os.WriteFile(fakeFFmpeg, []byte(ffScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Fake ffprobe for auto-detecting HDR color_transfer / color_primaries.
	probeModeFile := filepath.Join(tmp, "probe_mode.txt")
	fakeFFprobe := filepath.Join(tmp, "fake-ffprobe-hdr.sh")
	probeScript := fmt.Sprintf(`#!/bin/sh
mode=$(cat %q 2>/dev/null || echo "sdr")
case "$mode" in
  pq)
    printf "color_transfer=smpte2084\ncolor_primaries=bt2020\n"
    exit 0
    ;;
  hlg)
    printf "color_transfer=arib-std-b67\ncolor_primaries=bt709\n"
    exit 0
    ;;
  bt2020)
    printf "color_transfer=unknown\ncolor_primaries=bt2020\n"
    exit 0
    ;;
  sdr)
    printf "color_transfer=bt709\ncolor_primaries=bt709\n"
    exit 0
    ;;
  *)
    exit 1
    ;;
esac
`, probeModeFile)
	if err := os.WriteFile(fakeFFprobe, []byte(probeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	cfg.FFprobePath = fakeFFprobe
	ext := NewExtractor(cfg)

	readLastVF := func(t *testing.T) string {
		t.Helper()
		raw, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("read args log: %v", err)
		}
		logged := strings.Split(strings.TrimSpace(string(raw)), "\n")
		idx := indexOf(logged, "-vf")
		if idx < 0 || idx+1 >= len(logged) {
			t.Fatalf("missing -vf in logged args: %v", logged)
		}
		return logged[idx+1]
	}

	wantTonemapVF := "fps=1/10,scale='min(320,iw)':-2," + bifHDRTonemapFilter
	wantSDRVF := "fps=1/10,scale='min(320,iw)':-2"

	// 1. Explicit HDR options with pre-probed Capabilities (zscale + tonemap) -> applies tonemapping.
	capsWithTM := &HWCapabilities{Filters: map[string]bool{"zscale": true, "tonemap": true}}
	if _, err := ext.GenerateBIFWithOptions(context.Background(), mediaFile, "item-hdr-opts", 320, 10, BIFOptions{
		VideoRangeType: "DOVIWithHDR10",
		Capabilities:   capsWithTM,
	}); err != nil {
		t.Fatalf("GenerateBIFWithOptions HDR: %v", err)
	}
	if got := readLastVF(t); got != wantTonemapVF {
		t.Fatalf("expected HDR tonemapped -vf %q, got %q", wantTonemapVF, got)
	}

	// 2. Explicit HDR options when Capabilities lacks tonemap -> graceful fallback to SDR filter.
	capsNoTM := &HWCapabilities{Filters: map[string]bool{"zscale": true}}
	if _, err := ext.GenerateBIFWithOptions(context.Background(), mediaFile, "item-hdr-notm", 320, 10, BIFOptions{
		VideoRange:   "HDR",
		Capabilities: capsNoTM,
	}); err != nil {
		t.Fatalf("GenerateBIFWithOptions HDR fallback: %v", err)
	}
	if got := readLastVF(t); got != wantSDRVF {
		t.Fatalf("expected fallback -vf %q when tonemap filter missing, got %q", wantSDRVF, got)
	}

	// 3. Explicit SDR option does not tonemap even when Capabilities has zscale + tonemap.
	if _, err := ext.GenerateBIFWithOptions(context.Background(), mediaFile, "item-sdr-opts", 320, 10, BIFOptions{
		VideoRange:   "SDR",
		Capabilities: capsWithTM,
	}); err != nil {
		t.Fatalf("GenerateBIFWithOptions SDR: %v", err)
	}
	if got := readLastVF(t); got != wantSDRVF {
		t.Fatalf("expected SDR -vf %q, got %q", wantSDRVF, got)
	}

	// 4. GenerateBIFWithContextAndOptions with nil Capabilities probes ffmpeg -filters.
	_ = os.WriteFile(filterModeFile, []byte("both"), 0o600)
	if _, err := ext.GenerateBIFWithContextAndOptions(context.Background(), mediaFile, "item-hdr-probe-both", 320, 10, BIFOptions{
		VideoRangeType: "HLG",
	}); err != nil {
		t.Fatalf("GenerateBIFWithContextAndOptions HDR: %v", err)
	}
	if got := readLastVF(t); got != wantTonemapVF {
		t.Fatalf("expected probed HDR tonemapped -vf %q, got %q", wantTonemapVF, got)
	}

	// 5. Probed ffmpeg -filters missing tonemap -> graceful fallback.
	_ = os.WriteFile(filterModeFile, []byte("missing"), 0o600)
	if _, err := ext.GenerateBIFWithContextAndOptions(context.Background(), mediaFile, "item-hdr-probe-missing", 320, 10, BIFOptions{
		VideoRangeType: "HDR10",
	}); err != nil {
		t.Fatalf("GenerateBIFWithContextAndOptions HDR missing filter: %v", err)
	}
	if got := readLastVF(t); got != wantSDRVF {
		t.Fatalf("expected fallback -vf %q when probed ffmpeg lacks tonemap, got %q", wantSDRVF, got)
	}

	// 6. Probed ffmpeg -filters error -> graceful fallback.
	_ = os.WriteFile(filterModeFile, []byte("fail"), 0o600)
	if _, err := ext.GenerateBIFWithOptions(context.Background(), mediaFile, "item-hdr-probe-err", 320, 10, BIFOptions{
		IsHDR: true,
	}); err != nil {
		t.Fatalf("GenerateBIFWithOptions HDR probe err: %v", err)
	}
	if got := readLastVF(t); got != wantSDRVF {
		t.Fatalf("expected fallback -vf %q when ffmpeg -filters fails, got %q", wantSDRVF, got)
	}

	// 7. Auto-detection via ffprobe when BIFOptions is empty: PQ, HLG, bt2020 -> tonemap; SDR / error -> no tonemap.
	_ = os.WriteFile(filterModeFile, []byte("both"), 0o600)
	for _, tc := range []struct {
		mode   string
		itemID string
		wantVF string
	}{
		{"pq", "item-auto-pq", wantTonemapVF},
		{"hlg", "item-auto-hlg", wantTonemapVF},
		{"bt2020", "item-auto-bt2020", wantTonemapVF},
		{"sdr", "item-auto-sdr", wantSDRVF},
		{"fail", "item-auto-fail", wantSDRVF},
	} {
		_ = os.WriteFile(probeModeFile, []byte(tc.mode), 0o600)
		if _, err := ext.GenerateBIF(context.Background(), mediaFile, tc.itemID, 320, 10); err != nil {
			t.Fatalf("GenerateBIF auto-detect mode=%s: %v", tc.mode, err)
		}
		if got := readLastVF(t); got != tc.wantVF {
			t.Fatalf("mode=%s: got -vf %q, want %q", tc.mode, got, tc.wantVF)
		}
	}

	// 8. probeMediaIsHDR with empty ffprobePath and nonexistent media returns false safely.
	if probeMediaIsHDR(context.Background(), "", filepath.Join(tmp, "nonexistent.mkv")) {
		t.Fatal("expected probeMediaIsHDR to return false for nonexistent file")
	}
}
