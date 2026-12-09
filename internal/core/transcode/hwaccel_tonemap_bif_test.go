package transcode

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
)

func TestRKMPPDetectionAndFilterParsing(t *testing.T) {
	origCheck := checkFileFn
	defer func() { checkFileFn = origCheck }()

	// 1. Linux with /dev/mpp_service exposes RKMPP H.264 & HEVC CodecInfo
	checkFileFn = func(pattern string) []string {
		if pattern == "/dev/mpp_service" {
			return []string{"/dev/mpp_service"}
		}
		return nil
	}
	rkmppCaps := BuildHWCapabilities(
		[]string{"rkmpp"},
		map[string]bool{"h264_rkmpp": true, "hevc_rkmpp": true, "libx264": true},
		"linux",
	)
	if rkmppCaps.PreferredHWAccel != "rkmpp" {
		t.Fatalf("expected PreferredHWAccel=rkmpp, got %q", rkmppCaps.PreferredHWAccel)
	}
	if rkmppCaps.PreferredH264Encoder != "h264_rkmpp" || rkmppCaps.PreferredHEVCEncoder != "hevc_rkmpp" {
		t.Fatalf("unexpected RKMPP preferred encoders: h264=%q hevc=%q", rkmppCaps.PreferredH264Encoder, rkmppCaps.PreferredHEVCEncoder)
	}
	foundH264, foundHEVC := false, false
	for _, ci := range rkmppCaps.Codecs {
		if ci.ShortName == "h264_rkmpp" && ci.SecondaryFramework == "RKMPP" && ci.IsHardwareCodec {
			foundH264 = true
		}
		if ci.ShortName == "hevc_rkmpp" && ci.SecondaryFramework == "RKMPP" && ci.IsHardwareCodec {
			foundHEVC = true
		}
	}
	if !foundH264 || !foundHEVC {
		t.Fatalf("expected RKMPP H.264 and HEVC CodecInfo entries, got %+v", rkmppCaps.Codecs)
	}

	// 2. Linux with /dev/rga and drm hwaccel alias also detects RKMPP
	checkFileFn = func(pattern string) []string {
		if pattern == "/dev/rga" {
			return []string{"/dev/rga"}
		}
		return nil
	}
	drmCaps := BuildHWCapabilities([]string{"drm"}, map[string]bool{"h264_rkmpp": true}, "linux")
	if drmCaps.PreferredH264Encoder != "h264_rkmpp" {
		t.Fatalf("expected h264_rkmpp via /dev/rga + drm alias, got %q", drmCaps.PreferredH264Encoder)
	}

	// 3. Linux without /dev/mpp_service or /dev/rga skips RKMPP; non-Linux skips RKMPP
	checkFileFn = func(string) []string { return nil }
	noDevCaps := BuildHWCapabilities([]string{"rkmpp"}, map[string]bool{"h264_rkmpp": true, "libx264": true}, "linux")
	if noDevCaps.PreferredH264Encoder != "libx264" {
		t.Fatalf("expected fallback to libx264 without RKMPP device, got %q", noDevCaps.PreferredH264Encoder)
	}
	darwinCaps := BuildHWCapabilities([]string{"rkmpp"}, map[string]bool{"h264_rkmpp": true, "libx264": true}, "darwin")
	if darwinCaps.PreferredH264Encoder != "libx264" {
		t.Fatalf("expected RKMPP skipped on darwin, got %q", darwinCaps.PreferredH264Encoder)
	}

	// 4. ParseFilters & HasFilter
	sampleFilters := `Filters:
  T.. = Timeline support
  .S. = Slice threading
  ..C = Command support
  short
  ..C libplacebo        N->V       Apply various GPU filters from libplacebo
  ... tonemap_vaapi     V->V       VAAPI VPP for tone-mapping
  ... vpp_qsv           V->V       Quick Sync Video VPP
  ... tonemap_cuda      V->V       GPU accelerated HDR tonemapping
  ... tonemap_opencl    V->V       Perform HDR to SDR conversion
  .SC zscale            V->V       Apply resizing and colorspace conversion
  ... tonemap           V->V       Conversion to/from different dynamic ranges
  ... scale_vaapi       V->V       Scale to/from VAAPI surfaces
  ... scale_qsv         V->V       Quick Sync Video scaling
  ... scale_cuda        V->V       GPU accelerated video resizer
  ... scale_rkrga       V->V       Rockchip RGA video scaler
  ... crop              V->V       Untracked filter
`
	parsed := ParseFilters(sampleFilters)
	for _, want := range []string{
		"libplacebo", "tonemap_vaapi", "vpp_qsv", "tonemap_cuda", "tonemap_opencl",
		"zscale", "tonemap", "scale_vaapi", "scale_qsv", "scale_cuda", "scale_rkrga",
	} {
		if !parsed[want] {
			t.Fatalf("expected tracked filter %q to be parsed, got %v", want, parsed)
		}
	}
	if parsed["crop"] {
		t.Fatalf("did not expect untracked filter crop in parsed map")
	}

	var nilCaps *HWCapabilities
	if nilCaps.HasFilter("libplacebo") {
		t.Fatal("nil HWCapabilities.HasFilter must return false")
	}
	rkmppCaps.Filters = parsed
	if !rkmppCaps.HasFilter("  LIBPLACEBO ") || rkmppCaps.HasFilter("nonexistent") {
		t.Fatalf("HasFilter lookup failed on populated Filters map")
	}

	// 5. ProbeHardware populates Filters from ffmpeg -hide_banner -filters
	if runtime.GOOS != "windows" {
		tmp := t.TempDir()
		fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg-filters.sh")
		script := `#!/bin/sh
if [ "$2" = "-hwaccels" ]; then
  printf "Hardware acceleration methods:\n"
elif [ "$2" = "-encoders" ]; then
  printf " V..... libx264 H.264\n"
elif [ "$2" = "-filters" ]; then
  printf " ..C libplacebo N->V libplacebo\n .SC zscale V->V zscale\n"
fi
exit 0
`
		if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		probed := ProbeHardware(context.Background(), fakeFFmpeg)
		if !probed.FFmpegAvailable || !probed.HasFilter("libplacebo") || !probed.HasFilter("zscale") {
			t.Fatalf("expected ProbeHardware to populate Filters, got %+v", probed.Filters)
		}
		if !defaultProbeEncoder(context.Background(), fakeFFmpeg, "h264_rkmpp", "") {
			t.Fatal("expected defaultProbeEncoder for h264_rkmpp to succeed with mock ffmpeg")
		}
	}
}

func TestBuildFFmpegArgsHardwareDecodeAndScale(t *testing.T) {
	cases := []struct {
		name         string
		caps         *HWCapabilities
		params       SessionParams
		wantContains []string
		wantAbsent   []string
	}{
		{
			name: "VAAPI full GPU pipeline with scale_vaapi",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_vaapi",
				VAAPIDevice:          "/dev/dri/renderD129",
				Filters:              map[string]bool{"scale_vaapi": true},
			},
			params: SessionParams{InputPath: "/media/v.mkv", VideoCodec: "h264", MaxWidth: 1280, MaxHeight: 720},
			wantContains: []string{
				"-vaapi_device /dev/dri/renderD129",
				"-hwaccel vaapi -hwaccel_device /dev/dri/renderD129 -hwaccel_output_format vaapi",
				"-vf scale_vaapi=w='min(1280,iw)':h='min(720,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
			},
			wantAbsent: []string{"hwupload"},
		},
		{
			name: "QSV full GPU pipeline with scale_qsv width only",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_qsv",
				Filters:              map[string]bool{"scale_qsv": true},
			},
			params: SessionParams{InputPath: "/media/v.mkv", VideoCodec: "h264", MaxWidth: 1920},
			wantContains: []string{
				"-hwaccel qsv -hwaccel_output_format qsv",
				"-vf scale_qsv=w='min(1920,iw)':h=-2",
				"-c:v h264_qsv",
			},
			wantAbsent: []string{"-pix_fmt nv12"},
		},
		{
			name: "CUDA full GPU pipeline with scale_cuda height only",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_nvenc",
				Filters:              map[string]bool{"scale_cuda": true},
			},
			params: SessionParams{InputPath: "/media/v.mkv", VideoCodec: "h264", MaxHeight: 1080},
			wantContains: []string{
				"-hwaccel cuda -hwaccel_output_format cuda",
				"-vf scale_cuda=w=-2:h='min(1080,ih)'",
				"-c:v h264_nvenc",
			},
			wantAbsent: []string{"-pix_fmt yuv420p"},
		},
		{
			name: "CUDA hybrid decode when CPU scale needed",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_nvenc",
			},
			params: SessionParams{InputPath: "/media/v.mkv", VideoCodec: "h264", MaxWidth: 1280, MaxHeight: 720},
			wantContains: []string{
				"-hwaccel cuda",
				"-vf scale='min(1280,iw)':'min(720,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
				"-pix_fmt yuv420p",
			},
			wantAbsent: []string{"-hwaccel_output_format cuda"},
		},
		{
			name: "VideoToolbox hwaccel input arg",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_videotoolbox",
			},
			params: SessionParams{InputPath: "/media/v.mkv", VideoCodec: "h264"},
			wantContains: []string{
				"-hwaccel videotoolbox",
				"-c:v h264_videotoolbox",
			},
		},
		{
			name: "RKMPP full drm_prime pipeline with scale_rkrga",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_rkmpp",
				Filters:              map[string]bool{"scale_rkrga": true},
			},
			params: SessionParams{InputPath: "/media/v.mkv", VideoCodec: "h264", MaxWidth: 1280, MaxHeight: 720},
			wantContains: []string{
				"-hwaccel rkmpp -hwaccel_output_format drm_prime",
				"-vf scale_rkrga=w='min(1280,iw)':h='min(720,ih)':force_original_aspect_ratio=decrease",
				"-c:v h264_rkmpp",
			},
			wantAbsent: []string{"-pix_fmt nv12"},
		},
		{
			name: "RKMPP hybrid decode with CPU scale emits -pix_fmt nv12",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_rkmpp",
			},
			params: SessionParams{InputPath: "/media/v.mkv", VideoCodec: "h264", MaxWidth: 1280},
			wantContains: []string{
				"-hwaccel rkmpp",
				"-pix_fmt nv12",
			},
			wantAbsent: []string{"-hwaccel_output_format drm_prime"},
		},
		{
			name: "DirectStream copy never emits -hwaccel",
			caps: &HWCapabilities{
				PreferredH264Encoder: "h264_vaapi",
				VAAPIDevice:          "/dev/dri/renderD128",
			},
			params:       SessionParams{InputPath: "/media/v.mkv", VideoCodec: "copy"},
			wantContains: []string{"-c:v copy"},
			wantAbsent:   []string{"-hwaccel", "-vaapi_device"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := BuildFFmpegArgs(tc.params, 0, "/tmp/out", tc.caps)
			joined := strings.Join(args, " ")
			idxIn := indexOf(args, "-i")
			if idxHW := indexOf(args, "-hwaccel"); idxHW >= 0 && idxHW >= idxIn {
				t.Fatalf("-hwaccel must appear before -i: %s", joined)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(joined, want) {
					t.Fatalf("expected %q in args: %s", want, joined)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(joined, absent) {
					t.Fatalf("did not expect %q in args: %s", absent, joined)
				}
			}
		})
	}
}

func TestBuildFFmpegArgsHDRAndDolbyVisionToneMapping(t *testing.T) {
	// 1. DV Profile 5 with libplacebo on software encoder
	swPlaceboCaps := SoftwareOnlyCapabilities()
	swPlaceboCaps.Filters = map[string]bool{"libplacebo": true}
	dvArgs := BuildFFmpegArgs(SessionParams{
		InputPath:            "/media/dv5.mkv",
		VideoCodec:           "h264",
		VideoRangeType:       "DOVI",
		ToneMappingAlgorithm: "bt2390",
	}, 0, "/tmp/out", swPlaceboCaps)
	dvVF := dvArgs[indexOf(dvArgs, "-vf")+1]
	wantDV := "libplacebo=tonemapping=bt2390:peak_detect=true:colorspace=bt709:color_primaries=bt709:color_trc=bt709:format=yuv420p"
	if dvVF != wantDV {
		t.Fatalf("DV Profile 5 libplacebo filter got %q, want %q", dvVF, wantDV)
	}

	// 2. DV Profile 5 with libplacebo on VAAPI uploads to VAAPI after libplacebo
	vaapiPlaceboCaps := &HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		VAAPIDevice:          "/dev/dri/renderD128",
		Filters:              map[string]bool{"libplacebo": true},
	}
	dvVAAPI := BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/dv5.mkv",
		VideoCodec:     "h264",
		VideoRangeType: "DOVI",
	}, 0, "/tmp/out", vaapiPlaceboCaps)
	dvVAAPIVF := dvVAAPI[indexOf(dvVAAPI, "-vf")+1]
	if !strings.Contains(dvVAAPIVF, "libplacebo=tonemapping=hable:") || !strings.HasSuffix(dvVAAPIVF, ",format=nv12,hwupload") {
		t.Fatalf("expected libplacebo followed by VAAPI hwupload, got %q", dvVAAPIVF)
	}

	// 3. VAAPI tonemap_vaapi honors valid ToneMappingAlgorithm when tonemap_vaapi filter is available
	vaapiCaps := &HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		VAAPIDevice:          "/dev/dri/renderD128",
		Filters:              map[string]bool{"tonemap_vaapi": true},
	}
	vaArgs := BuildFFmpegArgs(SessionParams{
		InputPath:            "/media/hdr10.mkv",
		VideoCodec:           "h264",
		VideoRangeType:       "HDR10Plus",
		ToneMappingAlgorithm: "mobius",
	}, 0, "/tmp/out", vaapiCaps)
	vaVF := vaArgs[indexOf(vaArgs, "-vf")+1]
	if vaVF != "tonemap_vaapi=format=nv12:matrix=bt709:primaries=bt709:transfer=bt709:tonemap=mobius" {
		t.Fatalf("unexpected VAAPI tonemap filter: %q", vaVF)
	}

	// 3b. VAAPI WITHOUT tonemap_vaapi filter falls back to software tonemap + format=nv12,hwupload
	vaapiNoTM := &HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		VAAPIDevice:          "/dev/dri/renderD128",
		Filters:              map[string]bool{},
	}
	vaFallbackArgs := BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/hdr10.mkv",
		VideoCodec:     "h264",
		VideoRangeType: "HDR10",
	}, 0, "/tmp/out", vaapiNoTM)
	vaFallbackVF := vaFallbackArgs[indexOf(vaFallbackArgs, "-vf")+1]
	if strings.Contains(vaFallbackVF, "tonemap_vaapi") || !strings.Contains(vaFallbackVF, "zscale=") || !strings.HasSuffix(vaFallbackVF, ",format=nv12,hwupload") {
		t.Fatalf("expected VAAPI without tonemap_vaapi to use software tonemap + hwupload, got %q", vaFallbackVF)
	}

	// 4. VAAPI HDR + CPU scale (no scale_vaapi) uses format=p010,hwupload,tonemap_vaapi
	vaHybrid := BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/hlg.mkv",
		VideoCodec:     "h264",
		VideoRangeType: "HLG",
		MaxWidth:       1280,
	}, 0, "/tmp/out", vaapiCaps)
	vaHybridVF := vaHybrid[indexOf(vaHybrid, "-vf")+1]
	if !strings.Contains(vaHybridVF, "scale='min(1280,iw)':-2,format=p010,hwupload,tonemap_vaapi=") {
		t.Fatalf("unexpected VAAPI hybrid HDR+scale filter: %q", vaHybridVF)
	}

	// 5. QSV with vpp_qsv filter uses hardware vpp_qsv tonemap
	qsvCaps := &HWCapabilities{
		PreferredH264Encoder: "h264_qsv",
		Filters:              map[string]bool{"vpp_qsv": true},
	}
	qsvArgs := BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/hdr10.mkv",
		VideoCodec:     "h264",
		VideoRangeType: "DOVIWithHDR10",
	}, 0, "/tmp/out", qsvCaps)
	qsvJoined := strings.Join(qsvArgs, " ")
	if !strings.Contains(qsvJoined, "-hwaccel qsv -hwaccel_output_format qsv") ||
		!strings.Contains(qsvJoined, "-vf vpp_qsv=tonemap=1:format=nv12") {
		t.Fatalf("expected QSV hardware vpp_qsv tonemap, got: %s", qsvJoined)
	}

	// 5b. QSV HDR + CPU scale (no scale_qsv) falls back to software tonemap instead of dropping tonemapping
	qsvScaleArgs := BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/hdr10.mkv",
		VideoCodec:     "h264",
		VideoRangeType: "HDR10",
		MaxWidth:       1280,
	}, 0, "/tmp/out", qsvCaps)
	qsvScaleVFIdx := indexOf(qsvScaleArgs, "-vf")
	if qsvScaleVFIdx < 0 || !strings.Contains(qsvScaleArgs[qsvScaleVFIdx+1], "tonemap=") || !strings.Contains(qsvScaleArgs[qsvScaleVFIdx+1], "scale='min(1280,iw)':-2") || strings.Contains(qsvScaleArgs[qsvScaleVFIdx+1], "vpp_qsv") {
		t.Fatalf("expected QSV HDR+CPU scale to fall back to software tonemap + CPU scale, got: %v", qsvScaleArgs)
	}

	// 6. CUDA with tonemap_cuda filter uses hardware tonemap_cuda
	cudaCaps := &HWCapabilities{
		PreferredH264Encoder: "h264_nvenc",
		Filters:              map[string]bool{"tonemap_cuda": true},
	}
	cudaArgs := BuildFFmpegArgs(SessionParams{
		InputPath:            "/media/hdr10.mkv",
		VideoCodec:           "h264",
		VideoRangeType:       "HDR10",
		ToneMappingAlgorithm: "reinhard",
	}, 0, "/tmp/out", cudaCaps)
	cudaJoined := strings.Join(cudaArgs, " ")
	if !strings.Contains(cudaJoined, "-hwaccel cuda -hwaccel_output_format cuda") ||
		!strings.Contains(cudaJoined, "-vf tonemap_cuda=format=nv12:tonemap=reinhard") {
		t.Fatalf("expected CUDA hardware tonemap_cuda, got: %s", cudaJoined)
	}

	// 6b. CUDA HDR + CPU scale (no scale_cuda) falls back to software tonemap instead of dropping tonemapping
	cudaScaleArgs := BuildFFmpegArgs(SessionParams{
		InputPath:            "/media/hdr10.mkv",
		VideoCodec:           "h264",
		VideoRangeType:       "HDR10",
		ToneMappingAlgorithm: "reinhard",
		MaxWidth:             1280,
	}, 0, "/tmp/out", cudaCaps)
	cudaScaleVFIdx := indexOf(cudaScaleArgs, "-vf")
	if cudaScaleVFIdx < 0 || !strings.Contains(cudaScaleArgs[cudaScaleVFIdx+1], "tonemap=reinhard") || !strings.Contains(cudaScaleArgs[cudaScaleVFIdx+1], "scale='min(1280,iw)':-2") || strings.Contains(cudaScaleArgs[cudaScaleVFIdx+1], "tonemap_cuda") {
		t.Fatalf("expected CUDA HDR+CPU scale to fall back to software tonemap + CPU scale, got: %v", cudaScaleArgs)
	}

	// 7. SDR VideoRangeType does not trigger tonemapping
	sdrArgs := BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/sdr.mkv",
		VideoCodec:     "h264",
		VideoRangeType: "SDR",
	}, 0, "/tmp/out", SoftwareOnlyCapabilities())
	if indexOf(sdrArgs, "-vf") >= 0 {
		t.Fatalf("did not expect -vf for SDR source, got: %v", sdrArgs)
	}

	// 8. RKMPP HDR falls back to software tonemap with format=nv12 and honors peak/alg
	rkmppCaps := &HWCapabilities{PreferredH264Encoder: "h264_rkmpp"}
	rkArgs := BuildFFmpegArgs(SessionParams{
		InputPath:            "/media/hdr.mkv",
		VideoCodec:           "h264",
		VideoRangeType:       "HDR10",
		ToneMappingAlgorithm: "mobius",
		ToneMappingPeak:      200,
	}, 0, "/tmp/out", rkmppCaps)
	rkVF := rkArgs[indexOf(rkArgs, "-vf")+1]
	if rkVF != "zscale=t=linear:npl=200,tonemap=mobius,zscale=p=bt709:t=bt709:m=bt709,format=nv12" {
		t.Fatalf("unexpected RKMPP software tonemap filter: %q", rkVF)
	}
}

func TestBuildFFmpegArgsBitmapSubtitlePostTonemapAndAudioDownmix(t *testing.T) {
	subIdx := 3
	// 1. HDR + scale + VobSub bitmap subtitle: tonemap & scale BEFORE scale2ref & overlay=eof_action=pass
	args := BuildFFmpegArgs(SessionParams{
		InputPath:           "/media/4k_hdr_vobsub.mkv",
		VideoCodec:          "h264",
		AudioCodec:          "opus",
		AudioChannels:       2,
		SourceAudioChannels: 6,
		MaxWidth:            1920,
		MaxHeight:           1080,
		VideoRangeType:      "HDR10",
		SubtitleStreamIndex: &subIdx,
		SubtitleMethod:      "Encode",
		SubtitleCodec:       "dvd_subtitle",
	}, 0, "/tmp/out", SoftwareOnlyCapabilities())

	fcIdx := indexOf(args, "-filter_complex")
	if fcIdx < 0 {
		t.Fatalf("expected -filter_complex in args: %v", args)
	}
	fc := args[fcIdx+1]
	tmPos := strings.Index(fc, "zscale=t=linear:npl=100,tonemap=hable")
	scalePos := strings.Index(fc, "scale='min(1920,iw)':'min(1080,ih)'")
	s2rPos := strings.Index(fc, "[0:3][vbase]scale2ref[sub][vbase];[vbase][sub]overlay=eof_action=pass[v]")
	if tmPos < 0 || scalePos < 0 || s2rPos < 0 || !(tmPos < scalePos && scalePos < s2rPos) {
		t.Fatalf("expected tonemap -> scale -> scale2ref -> overlay=eof_action=pass ordering, got: %q", fc)
	}

	// Audio: opus -> libopus + surround pan downmix
	caIdx := indexOf(args, "-c:a")
	if caIdx < 0 || args[caIdx+1] != "libopus" {
		t.Fatalf("expected -c:a libopus, got: %v", args)
	}
	afIdx := indexOf(args, "-af")
	wantPan := "pan=stereo|FL<1.0*FL+0.707*FC+0.707*BL+0.707*SL|FR<1.0*FR+0.707*FC+0.707*BR+0.707*SR"
	if afIdx < 0 || args[afIdx+1] != wantPan {
		t.Fatalf("expected surround downmix -af %q, got: %v", wantPan, args)
	}

	// 2. HDR + PGS bitmap subtitle on VAAPI: software tonemap before overlay, VAAPI hwupload after overlay
	vaapiCaps := &HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		VAAPIDevice:          "/dev/dri/renderD128",
	}
	vaArgs := BuildFFmpegArgs(SessionParams{
		InputPath:           "/media/hdr_pgs.mkv",
		VideoCodec:          "h264",
		AudioCodec:          "aac",
		AudioChannels:       2,
		SourceAudioChannels: 2, // stereo source -> no pan filter
		IsHDR:               true,
		SubtitleStreamIndex: &subIdx,
		SubtitleMethod:      "Encode",
		SubtitleCodec:       "pgssub",
	}, 0, "/tmp/out", vaapiCaps)
	vaFC := vaArgs[indexOf(vaArgs, "-filter_complex")+1]
	if !strings.Contains(vaFC, "zscale=t=linear:npl=100") || !strings.HasSuffix(vaFC, "overlay=eof_action=pass,format=nv12,hwupload[v]") {
		t.Fatalf("expected VAAPI bitmap HDR burn-in with post-overlay hwupload, got: %q", vaFC)
	}
	if indexOf(vaArgs, "-hwaccel") >= 0 {
		t.Fatalf("did not expect -hwaccel on VAAPI burn-in: %v", vaArgs)
	}
	if indexOf(vaArgs, "-af") >= 0 {
		t.Fatalf("did not expect -af pan filter for stereo source: %v", vaArgs)
	}

	// 3. Negative SourceAudioChannels normalized and sessionParamsDiffer checks new fields
	p1 := SessionParams{SourceAudioChannels: -2, VideoRangeType: "HDR10"}
	p1.normalize()
	if p1.SourceAudioChannels != 0 {
		t.Fatalf("expected negative SourceAudioChannels clamped to 0, got %d", p1.SourceAudioChannels)
	}
	p2 := p1
	p2.SourceAudioChannels = 6
	if !sessionParamsDiffer(p1, p2) {
		t.Fatal("expected sessionParamsDiffer to detect SourceAudioChannels change")
	}
	p3 := p1
	p3.VideoRangeType = "DOVI"
	if !sessionParamsDiffer(p1, p3) {
		t.Fatal("expected sessionParamsDiffer to detect VideoRangeType change")
	}
}

func TestBIFKeyframeSkipAndStrmSidecarLookup(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)

	// 1. FindExistingBIF discovers sidecar <stem>.bif next to .strm files
	strmPath := filepath.Join(tmp, "CloudMovie.strm")
	if err := os.WriteFile(strmPath, []byte("https://cdn.example.com/movie.mkv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sidecarBIF := filepath.Join(tmp, "CloudMovie.bif")
	if err := WriteBIF(sidecarBIF, 10000, [][]byte{[]byte("FAKEJPG")}); err != nil {
		t.Fatal(err)
	}
	ext := NewExtractor(cfg)
	if got := ext.FindExistingBIF(strmPath, "strm-item-1", DefaultBIFWidth); got != sidecarBIF {
		t.Fatalf("expected FindExistingBIF to find .strm sidecar %q, got %q", sidecarBIF, got)
	}

	// 2. GenerateBIF emits -skip_frame nokey before -i
	if runtime.GOOS == "windows" {
		return
	}
	argsLog := filepath.Join(tmp, "bif-ffmpeg-args.txt")
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg-bif.sh")
	script := `#!/bin/sh
printf "%s\n" "$@" > "` + argsLog + `"
for last; do :; done
outDir=$(dirname "$last")
printf "FAKEJPEGDATA" > "$outDir/frame_000001.jpg"
exit 0
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("dummy-media"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = fakeFFmpeg
	ext2 := NewExtractor(cfg)
	outPath, err := ext2.GenerateBIF(context.Background(), mediaFile, "item-keyframe", 320, 10)
	if err != nil {
		t.Fatalf("GenerateBIF failed: %v", err)
	}
	if !fileReady(outPath) {
		t.Fatalf("expected generated BIF at %q", outPath)
	}
	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read logged ffmpeg args: %v", err)
	}
	logged := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	idxSkip := indexOf(logged, "-skip_frame")
	idxIn := indexOf(logged, "-i")
	if idxSkip < 0 || idxSkip+1 >= len(logged) || logged[idxSkip+1] != "nokey" || idxSkip >= idxIn {
		t.Fatalf("expected -skip_frame nokey before -i in BIF ffmpeg args, got: %v", logged)
	}
}

func TestProbeHardwareIndependentContextBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg skipped on windows")
	}
	tmp := t.TempDir()
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg-budget.sh")
	script := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    -hwaccels)
      echo "Hardware acceleration methods:"
      echo "cuda"
      echo "vaapi"
      exit 0
      ;;
    -encoders)
      echo " V..... h264_nvenc           NVIDIA NVENC H.264"
      echo " V..... h264_vaapi           VAAPI H.264"
      echo " V..... libx264              x264"
      exit 0
      ;;
    -filters)
      echo " ... tonemap_vaapi     V->V       VAAPI VPP"
      exit 0
      ;;
    -bsfs)
      echo "Bitstream filters:"
      echo "dovi_rpu"
      exit 0
      ;;
  esac
done
exit 0
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	origCheckFile := checkFileFn
	origProbeEnc := probeEncoderFn
	origStepTimeout := probeStepTimeout
	t.Cleanup(func() {
		checkFileFn = origCheckFile
		probeEncoderFn = origProbeEnc
		probeStepTimeout = origStepTimeout
	})

	probeStepTimeout = 150 * time.Millisecond
	checkFileFn = func(pattern string) []string {
		switch pattern {
		case "/dev/nvidia0":
			return []string{"/dev/nvidia0"}
		case "/dev/dri/renderD*":
			return []string{"/dev/dri/renderD128"}
		default:
			return nil
		}
	}

	var probed []string
	probeEncoderFn = func(ctx context.Context, _ string, encoder, _ string) bool {
		probed = append(probed, encoder)
		if encoder == "h264_nvenc" {
			// Simulate a hanging GPU driver that blocks until its own step context expires!
			<-ctx.Done()
			return false
		}
		// Subsequent healthy encoder MUST receive a fresh non-expired context!
		return ctx.Err() == nil
	}

	caps := ProbeHardware(context.Background(), fakeFFmpeg)
	if !caps.FFmpegAvailable {
		t.Fatal("expected FFmpegAvailable=true")
	}
	if len(probed) < 2 {
		t.Fatalf("expected both hardware encoders to be probed, got %v", probed)
	}
	if caps.PreferredH264Encoder != "h264_vaapi" {
		t.Fatalf("expected healthy h264_vaapi to survive after hanging h264_nvenc probe, got %q", caps.PreferredH264Encoder)
	}
	if caps.DoviStripBSF != "dovi_rpu=strip=1" {
		t.Fatalf("expected probeDoviStripBSF to succeed with fresh context after hanging encoder probe, got %q", caps.DoviStripBSF)
	}
}

