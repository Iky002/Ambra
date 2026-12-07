package transcode

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestBuildHWCapabilities_AV1ProbingAndPriority(t *testing.T) {
	origCheck := checkFileFn
	defer func() { checkFileFn = origCheck }()
	checkFileFn = func(pattern string) []string {
		switch pattern {
		case "/dev/nvidia0", "/dev/nvidiactl":
			return []string{pattern}
		case "/dev/dri/renderD*":
			return []string{"/dev/dri/renderD128"}
		default:
			return nil
		}
	}

	// 1. NVENC active with av1_nvenc -> PreferredAV1Encoder = av1_nvenc
	nvCaps := BuildHWCapabilities([]string{"cuda"}, map[string]bool{
		"h264_nvenc": true,
		"hevc_nvenc": true,
		"av1_nvenc":  true,
		"libsvtav1":  true,
	}, "linux")
	if nvCaps.PreferredHWAccel != "cuda" || nvCaps.PreferredAV1Encoder != "av1_nvenc" {
		t.Fatalf("expected cuda/av1_nvenc, got accel=%q av1=%q", nvCaps.PreferredHWAccel, nvCaps.PreferredAV1Encoder)
	}
	if got := nvCaps.SelectVideoEncoder("av1"); got != "av1_nvenc" {
		t.Fatalf("SelectVideoEncoder(av1) = %q, want av1_nvenc", got)
	}
	if got := nvCaps.SelectVideoEncoder("av01"); got != "av1_nvenc" {
		t.Fatalf("SelectVideoEncoder(av01) = %q, want av1_nvenc", got)
	}

	// 2. Active HW accel is cuda (no av1_nvenc), even if vaapi has av1_vaapi -> priority: active HW accel -> libsvtav1
	mixedCaps := BuildHWCapabilities([]string{"cuda", "vaapi"}, map[string]bool{
		"h264_nvenc": true,
		"av1_vaapi":  true,
		"libsvtav1":  true,
	}, "linux")
	if mixedCaps.PreferredHWAccel != "cuda" {
		t.Fatalf("expected active accel cuda, got %q", mixedCaps.PreferredHWAccel)
	}
	if mixedCaps.PreferredAV1Encoder != "libsvtav1" {
		t.Fatalf("expected fallback to libsvtav1 when active HW accel lacks AV1, got %q", mixedCaps.PreferredAV1Encoder)
	}

	// 3. QSV active with av1_qsv
	qsvCaps := BuildHWCapabilities([]string{"qsv"}, map[string]bool{
		"h264_qsv":  true,
		"av1_qsv":   true,
		"libsvtav1": true,
	}, "linux")
	if qsvCaps.PreferredHWAccel != "qsv" || qsvCaps.PreferredAV1Encoder != "av1_qsv" {
		t.Fatalf("expected qsv/av1_qsv, got accel=%q av1=%q", qsvCaps.PreferredHWAccel, qsvCaps.PreferredAV1Encoder)
	}

	// 4. VAAPI active with av1_vaapi
	vaapiCaps := BuildHWCapabilities([]string{"vaapi"}, map[string]bool{
		"h264_vaapi": true,
		"av1_vaapi":  true,
		"libsvtav1":  true,
	}, "linux")
	if vaapiCaps.PreferredHWAccel != "vaapi" || vaapiCaps.PreferredAV1Encoder != "av1_vaapi" {
		t.Fatalf("expected vaapi/av1_vaapi, got accel=%q av1=%q", vaapiCaps.PreferredHWAccel, vaapiCaps.PreferredAV1Encoder)
	}

	// 5. Windows AMF active with av1_amf
	amfCaps := BuildHWCapabilities([]string{"d3d11va"}, map[string]bool{
		"h264_amf":  true,
		"av1_amf":   true,
		"libsvtav1": true,
	}, "windows")
	if amfCaps.PreferredHWAccel != "d3d11va" || amfCaps.PreferredAV1Encoder != "av1_amf" {
		t.Fatalf("expected d3d11va/av1_amf, got accel=%q av1=%q", amfCaps.PreferredHWAccel, amfCaps.PreferredAV1Encoder)
	}

	// 6. Software-only capabilities & nil fallback
	swCaps := SoftwareOnlyCapabilities()
	if swCaps.PreferredAV1Encoder != "libsvtav1" {
		t.Fatalf("SoftwareOnlyCapabilities PreferredAV1Encoder = %q, want libsvtav1", swCaps.PreferredAV1Encoder)
	}
	var nilCaps *HWCapabilities
	if got := nilCaps.SelectVideoEncoder("av1"); got != "libsvtav1" {
		t.Fatalf("nil SelectVideoEncoder(av1) = %q, want libsvtav1", got)
	}

	// 7. isHardwareEncoder must treat libsvtav1 as software
	if isHardwareEncoder("libsvtav1") {
		t.Fatalf("libsvtav1 must not be classified as hardware encoder")
	}
	for _, hwEnc := range []string{"av1_nvenc", "av1_qsv", "av1_vaapi", "av1_amf"} {
		if !isHardwareEncoder(hwEnc) {
			t.Fatalf("%s should be classified as hardware encoder", hwEnc)
		}
	}
}

func TestBuildFFmpegArgs_AV1Encoders(t *testing.T) {
	cases := []struct {
		name     string
		caps     *HWCapabilities
		crf      int
		wantEnc  string
		wantFlag []string
	}{
		{
			name:     "libsvtav1",
			caps:     SoftwareOnlyCapabilities(),
			crf:      30,
			wantEnc:  "libsvtav1",
			wantFlag: []string{"-c:v libsvtav1", "-preset 8", "-pix_fmt yuv420p", "-b:v 4000000", "-hls_segment_type fmp4"},
		},
		{
			name:     "av1_nvenc",
			caps:     &HWCapabilities{PreferredHWAccel: "cuda", PreferredAV1Encoder: "av1_nvenc"},
			wantEnc:  "av1_nvenc",
			wantFlag: []string{"-hwaccel cuda", "-c:v av1_nvenc", "-preset p4", "-b:v 4000000", "-hls_segment_type fmp4"},
		},
		{
			name:     "av1_qsv",
			caps:     &HWCapabilities{PreferredHWAccel: "qsv", PreferredAV1Encoder: "av1_qsv"},
			wantEnc:  "av1_qsv",
			wantFlag: []string{"-hwaccel qsv", "-c:v av1_qsv", "-preset medium", "-b:v 4000000", "-hls_segment_type fmp4"},
		},
		{
			name:     "av1_vaapi",
			caps:     &HWCapabilities{PreferredHWAccel: "vaapi", PreferredAV1Encoder: "av1_vaapi", VAAPIDevice: "/dev/dri/renderD128"},
			wantEnc:  "av1_vaapi",
			wantFlag: []string{"-vaapi_device /dev/dri/renderD128", "-hwaccel vaapi", "-c:v av1_vaapi", "-b:v 4000000", "-hls_segment_type fmp4"},
		},
		{
			name:     "av1_amf",
			caps:     &HWCapabilities{PreferredHWAccel: "d3d11va", PreferredAV1Encoder: "av1_amf"},
			wantEnc:  "av1_amf",
			wantFlag: []string{"-c:v av1_amf", "-quality balanced", "-pix_fmt yuv420p", "-b:v 4000000", "-hls_segment_type fmp4"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := BuildFFmpegArgs(SessionParams{
				InputPath:    "/media/movie.mkv",
				VideoCodec:   "av1",
				AudioCodec:   "aac",
				VideoBitrate: 4_000_000,
				SoftwareCRF:  tc.crf,
			}, 0, "/tmp/out", tc.caps)
			joined := strings.Join(args, " ")
			for _, f := range tc.wantFlag {
				if !strings.Contains(joined, f) {
					t.Fatalf("expected %q in ffmpeg args: %s", f, joined)
				}
			}
			if tc.name == "libsvtav1" && strings.Contains(joined, " -crf ") {
				t.Fatalf("libsvtav1 must omit -crf when -b:v is set, got: %s", joined)
			}
		})
	}

	// Normalization: av01 -> av1 + fMP4 promotion ("" / "ts" -> "m4s", "mp4" preserved), invalid -> h264
	p := SessionParams{VideoCodec: "av01"}
	p.normalize()
	if p.VideoCodec != "av1" || p.SegmentContainer != "m4s" {
		t.Fatalf("expected av01 normalized to av1/m4s, got %q/%q", p.VideoCodec, p.SegmentContainer)
	}
	pTS := SessionParams{VideoCodec: "av1", SegmentContainer: "ts"}
	pTS.normalize()
	if pTS.SegmentContainer != "m4s" {
		t.Fatalf("expected av1+ts promoted to m4s, got %q", pTS.SegmentContainer)
	}
	pMP4 := SessionParams{VideoCodec: "av1", SegmentContainer: "mp4"}
	pMP4.normalize()
	if pMP4.SegmentContainer != "mp4" {
		t.Fatalf("expected av1+mp4 preserved as mp4, got %q", pMP4.SegmentContainer)
	}
	p2 := SessionParams{VideoCodec: "vp9_invalid"}
	p2.normalize()
	if p2.VideoCodec != "h264" || p2.SegmentContainer != "ts" {
		t.Fatalf("expected invalid codec normalized to h264/ts, got %q/%q", p2.VideoCodec, p2.SegmentContainer)
	}
}

func TestPlaylist_AV1CodecsAndABRLadder(t *testing.T) {
	// Master playlist CODECS attribute for AV1
	m3u8 := BuildMasterPlaylist(PlaylistParams{
		VideoCodec: "av1",
		AudioCodec: "aac",
		Bandwidth:  4_000_000,
		Width:      1920,
		Height:     1080,
	})
	if !strings.Contains(m3u8, `CODECS="av01.0.08M.08,mp4a.40.2"`) {
		t.Fatalf("expected av01.0.08M.08 CODECS in master playlist, got:\n%s", m3u8)
	}

	baseQ := url.Values{
		"api_key":       {"tok123"},
		"PlaySessionId": {"ps1"},
		"VideoCodec":    {"av1"},
		"MaxWidth":      {"9999"},
		"abr":           {"true"},
	}

	// 1080p source, unlimited bitrate, 192kbps audio -> 3 rungs (1080p, 720p, 480p), never upscaling to 4K
	v1080 := BuildABRVariants(1920, 1080, 0, 192_000, "av1", "aac", baseQ)
	if len(v1080) != 3 {
		t.Fatalf("expected 3 rungs for 1080p source, got %d: %+v", len(v1080), v1080)
	}
	if v1080[0].Height != 1080 || v1080[0].Bandwidth != 8_192_000 ||
		v1080[1].Height != 720 || v1080[1].Bandwidth != 4_192_000 ||
		v1080[2].Height != 480 || v1080[2].Bandwidth != 1_692_000 {
		t.Fatalf("unexpected 1080p ladder: %+v", v1080)
	}
	if v1080[0].Codecs != "av01.0.08M.08,mp4a.40.2" {
		t.Fatalf("unexpected AV1 codecs: %q", v1080[0].Codecs)
	}
	if !strings.HasPrefix(v1080[1].URI, "main.m3u8?") ||
		!strings.Contains(v1080[1].URI, "MaxHeight=720") ||
		!strings.Contains(v1080[1].URI, "MaxWidth=1280") ||
		!strings.Contains(v1080[1].URI, "VideoBitRate=4000000") ||
		!strings.Contains(v1080[1].URI, "PlaySessionId=ps1-abr-720p-4000000") ||
		!strings.Contains(v1080[1].URI, "api_key=tok123") ||
		strings.Contains(v1080[1].URI, "abr=true") {
		t.Fatalf("unexpected 720p variant URI: %q", v1080[1].URI)
	}
	// Verify every rung has a distinct PlaySessionId suffix
	if !strings.Contains(v1080[0].URI, "PlaySessionId=ps1-abr-1080p-8000000") ||
		!strings.Contains(v1080[2].URI, "PlaySessionId=ps1-abr-480p-1500000") {
		t.Fatalf("expected distinct PlaySessionId per rung, got: %+v", v1080)
	}

	// Ultrawide 1080p (1920x800) must retain its 1080p rung (bounded to 1920x800, not dropped to 720p!)
	vUltrawide := BuildABRVariants(1920, 800, 0, 192_000, "h264", "aac", nil)
	if len(vUltrawide) != 3 {
		t.Fatalf("expected 3 rungs for 1920x800 ultrawide source, got %d: %+v", len(vUltrawide), vUltrawide)
	}
	if vUltrawide[0].Width != 1920 || vUltrawide[0].Height != 800 || vUltrawide[0].Bandwidth != 8_192_000 {
		t.Fatalf("expected top ultrawide rung 1920x800 @ 8192000, got %+v", vUltrawide[0])
	}
	if !strings.Contains(vUltrawide[0].URI, "PlaySessionId=abr-800p-8000000") {
		t.Fatalf("expected fallback PlaySessionId without base session, got %q", vUltrawide[0].URI)
	}

	// 4K source -> 4 rungs including 2160p
	v4k := BuildABRVariants(3840, 2160, 0, 0, "hevc", "aac", nil)
	if len(v4k) != 4 || v4k[0].Height != 2160 || v4k[0].Bandwidth != 20_000_000 {
		t.Fatalf("expected 4 rungs starting at 2160p for 4K source, got %+v", v4k)
	}

	// 720p source -> 2 rungs (never upscales to 1080p)
	v720 := BuildABRVariants(1280, 720, 0, 0, "h264", "aac", nil)
	if len(v720) != 2 || v720[0].Height != 720 || v720[1].Height != 480 {
		t.Fatalf("expected 720p/480p for 720p source, got %+v", v720)
	}

	// Clamped by maxBitrate = 5 Mbps -> 720p (4M) and 480p (1.5M)
	vCap := BuildABRVariants(1920, 1080, 5_000_000, 0, "h264", "aac", nil)
	if len(vCap) != 2 || vCap[0].Bandwidth > 5_000_000 || vCap[0].Height != 720 {
		t.Fatalf("expected bitrate-clamped 720p/480p, got %+v", vCap)
	}

	// Very low maxBitrate (1 Mbps) -> always at least 1 rung, strictly <= maxBitrate + audioBitrate
	vLow := BuildABRVariants(1920, 1080, 1_000_000, -100, "h264", "aac", nil)
	if len(vLow) != 1 || vLow[0].Bandwidth != 1_000_000 || vLow[0].Height > 480 {
		t.Fatalf("expected 1 clamped fallback rung at 1Mbps, got %+v", vLow)
	}

	// Small source (640x360) -> 1 rung at 640x360, never upscaled
	vSmall := BuildABRVariants(640, 360, 0, 0, "h264", "aac", nil)
	if len(vSmall) != 1 || vSmall[0].Width != 640 || vSmall[0].Height != 360 {
		t.Fatalf("expected 1 non-upscaled 640x360 rung, got %+v", vSmall)
	}

	// Unknown dimensions (0x0) -> 3 standard rungs (1080p, 720p, 480p)
	vUnk := BuildABRVariants(0, 0, 0, 0, "h264", "aac", nil)
	if len(vUnk) != 3 || vUnk[0].Height != 1080 {
		t.Fatalf("expected 3 standard rungs for unknown dimensions, got %+v", vUnk)
	}

	// BuildABRMasterPlaylist output verification
	abrM3U8 := BuildABRMasterPlaylist(v1080)
	if !strings.HasPrefix(abrM3U8, "#EXTM3U\n#EXT-X-VERSION:3\n") {
		t.Fatalf("unexpected ABR master header:\n%s", abrM3U8)
	}
	if strings.Count(abrM3U8, "#EXT-X-STREAM-INF:") != 3 {
		t.Fatalf("expected 3 STREAM-INF entries, got:\n%s", abrM3U8)
	}

	// BuildABRMasterPlaylistWithOptions with fMP4 + subtitles + empty URI skip + default bandwidth
	abrFMP4 := BuildABRMasterPlaylistWithOptions([]ABRVariant{
		{Bandwidth: 0, Width: 1280, Height: 720, Codecs: "av01.0.08M.08,mp4a.40.2", URI: "main.m3u8?MaxHeight=720"},
		{Bandwidth: 1000, URI: "   "},
	}, "m4s", []SubtitleTrackInfo{{Index: 2, Language: "eng", Title: "English", IsDefault: true, URI: "sub.m3u8"}})
	if !strings.Contains(abrFMP4, "#EXT-X-VERSION:7\n") ||
		!strings.Contains(abrFMP4, `TYPE=SUBTITLES`) ||
		!strings.Contains(abrFMP4, `SUBTITLES="subs"`) ||
		strings.Count(abrFMP4, "#EXT-X-STREAM-INF:") != 1 {
		t.Fatalf("unexpected fMP4 ABR master playlist:\n%s", abrFMP4)
	}
}

func TestEnableAV1EncodingOption(t *testing.T) {
	if DefaultEncodingOptions().EnableAV1Encoding {
		t.Fatalf("expected DefaultEncodingOptions().EnableAV1Encoding == false")
	}

	var nilMgr *Manager
	if got := nilMgr.ApplyEncodingOptions(SessionParams{VideoCodec: "av1"}); got.VideoCodec != "av1" {
		t.Fatalf("nil Manager ApplyEncodingOptions should return params unchanged, got %q", got.VideoCodec)
	}

	mgr := NewManager(nil)
	defer mgr.Close()

	// Disabled by default: av1 and av01 downgrade to h264
	if got := mgr.ApplyEncodingOptions(SessionParams{VideoCodec: "av1"}); got.VideoCodec != "h264" {
		t.Fatalf("expected av1 downgraded to h264 when EnableAV1Encoding=false, got %q", got.VideoCodec)
	}
	if got := mgr.ApplyEncodingOptions(SessionParams{VideoCodec: "av01"}); got.VideoCodec != "h264" {
		t.Fatalf("expected av01 downgraded to h264 when EnableAV1Encoding=false, got %q", got.VideoCodec)
	}

	// Enabled via store reload: av1 is preserved
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "enc.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()
	mgr.SetStore(store)
	_, err = store.Writer.Exec(`INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES ('encoding_ffmpeg_options', '{"EnableAV1Encoding":true}', 1)`)
	if err != nil {
		t.Fatalf("insert encoding_ffmpeg_options: %v", err)
	}
	mgr.ReloadEncodingOptions(t.Context())
	if !mgr.EncodingOptionsSnapshot().EnableAV1Encoding {
		t.Fatalf("expected EnableAV1Encoding=true after reload")
	}
	if got := mgr.ApplyEncodingOptions(SessionParams{VideoCodec: "av1"}); got.VideoCodec != "av1" {
		t.Fatalf("expected av1 preserved when EnableAV1Encoding=true, got %q", got.VideoCodec)
	}
}
