package transcode

import (
	"strings"
	"testing"
)

func TestSessionParamsAllowLoopbackDisableHWAccelCRFAndLivePlaylist(t *testing.T) {
	// 1. AllowLoopback: default false blocks loopback; true permits loopback remote URLs.
	pBlocked := SessionParams{
		PlaySessionID: "ps-lb-deny",
		DeviceID:      "dev1",
		ItemID:        "item1",
		InputPath:     "http://127.0.0.1:18080/live.ts",
		VideoCodec:    "h264",
		AudioCodec:    "aac",
		AllowLoopback: false,
	}
	if err := validateSessionPathsWithClient(pBlocked, true, nil); err == nil {
		t.Fatal("expected loopback input path to be rejected when AllowLoopback=false")
	}
	pAllowed := pBlocked
	pAllowed.PlaySessionID = "ps-lb-allow"
	pAllowed.AllowLoopback = true
	if err := validateSessionPathsWithClient(pAllowed, true, nil); err != nil {
		t.Fatalf("expected loopback input path to be allowed when AllowLoopback=true, got: %v", err)
	}

	// 2. DisableHWAccel forces software encoder even when VAAPI caps are provided.
	vaapiCaps := &HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		AvailableEncoders:    map[string]bool{"h264_vaapi": true, "h264_nvenc": true, "h264_qsv": true},
		VAAPIDevice:          "/dev/dri/renderD128",
	}
	hwArgs := strings.Join(BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/test.mkv",
		VideoCodec:     "h264",
		AudioCodec:     "aac",
		VideoBitrate:   4_000_000,
		DisableHWAccel: false,
	}, 0, "/tmp/seg", vaapiCaps), " ")
	if !strings.Contains(hwArgs, "-c:v h264_vaapi") {
		t.Fatalf("expected h264_vaapi when DisableHWAccel=false, got: %s", hwArgs)
	}
	swArgs := strings.Join(BuildFFmpegArgs(SessionParams{
		InputPath:      "/media/test.mkv",
		VideoCodec:     "h264",
		AudioCodec:     "aac",
		VideoBitrate:   4_000_000,
		DisableHWAccel: true,
	}, 0, "/tmp/seg", vaapiCaps), " ")
	if !strings.Contains(swArgs, "-c:v libx264") || strings.Contains(swArgs, "vaapi") {
		t.Fatalf("expected libx264 without vaapi when DisableHWAccel=true, got: %s", swArgs)
	}

	// 3. libx264 / libx265 with SoftwareCRF > 0 omits -b:v and uses -crf + -maxrate + -bufsize.
	for _, codec := range []string{"h264", "hevc"} {
		crfArgs := strings.Join(BuildFFmpegArgs(SessionParams{
			InputPath:    "/media/test.mkv",
			VideoCodec:   codec,
			AudioCodec:   "aac",
			VideoBitrate: 4_000_000,
			SoftwareCRF:  23,
		}, 0, "/tmp/seg", nil), " ")
		if !strings.Contains(crfArgs, "-crf 23") {
			t.Fatalf("codec %s: expected -crf 23, got: %s", codec, crfArgs)
		}
		if strings.Contains(crfArgs, "-b:v ") {
			t.Fatalf("codec %s: expected -b:v omitted when SoftwareCRF > 0, got: %s", codec, crfArgs)
		}
		if !strings.Contains(crfArgs, "-maxrate 4000000") || !strings.Contains(crfArgs, "-bufsize 8000000") {
			t.Fatalf("codec %s: expected -maxrate and -bufsize retained with CRF, got: %s", codec, crfArgs)
		}
	}

	// 4. HWCapabilities.WithPreferredMode prioritizes requested backend when available.
	multiCaps := &HWCapabilities{
		PreferredH264Encoder: "h264_nvenc",
		PreferredHEVCEncoder: "hevc_nvenc",
		PreferredAV1Encoder:  "av1_nvenc",
		AvailableEncoders: map[string]bool{
			"h264_nvenc":        true,
			"hevc_nvenc":        true,
			"h264_vaapi":        true,
			"hevc_vaapi":        true,
			"h264_qsv":          true,
			"hevc_qsv":          true,
			"h264_videotoolbox": true,
			"h264_amf":          true,
		},
	}
	for mode, wantH264 := range map[string]string{
		"vaapi":        "h264_vaapi",
		"qsv":          "h264_qsv",
		"nvenc":        "h264_nvenc",
		"videotoolbox": "h264_videotoolbox",
		"amf":          "h264_amf",
	} {
		pref := multiCaps.WithPreferredMode(mode)
		if pref.PreferredH264Encoder != wantH264 {
			t.Fatalf("WithPreferredMode(%q): got %q, want %q", mode, pref.PreferredH264Encoder, wantH264)
		}
		if mode == "videotoolbox" || mode == "amf" {
			if pref.PreferredHEVCEncoder != "libx265" {
				t.Fatalf("WithPreferredMode(%q): expected HEVC reset to libx265, got %q", mode, pref.PreferredHEVCEncoder)
			}
		}
		if mode != "nvenc" && pref.PreferredAV1Encoder != "libsvtav1" {
			t.Fatalf("WithPreferredMode(%q): expected AV1 reset to libsvtav1, got %q", mode, pref.PreferredAV1Encoder)
		}
	}
	for _, offMode := range []string{"none", "off", "disabled"} {
		swCaps := multiCaps.WithPreferredMode(offMode)
		if swCaps == nil {
			t.Fatalf("WithPreferredMode(%q) expected SoftwareOnlyCapabilities, got nil", offMode)
		}
		if swCaps.PreferredHWAccel != "" || swCaps.PreferredH264Encoder != "libx264" || swCaps.PreferredHEVCEncoder != "libx265" || swCaps.PreferredAV1Encoder != "libsvtav1" {
			t.Fatalf("WithPreferredMode(%q) unexpected software caps: %+v", offMode, swCaps)
		}
	}

	// 5. IsLive: true / BuildLiveMediaPlaylist omits VOD and ENDLIST.
	livePL := BuildMediaPlaylist(PlaylistParams{
		ItemID:           "livetv-ch1",
		PlaylistID:       "main",
		DurationSec:      3600,
		SegmentDuration:  4,
		SegmentContainer: "ts",
		IsLive:           true,
	})
	if strings.Contains(livePL, "#EXT-X-PLAYLIST-TYPE:VOD") {
		t.Fatalf("expected live playlist without VOD tag:\n%s", livePL)
	}
	if strings.Contains(livePL, "#EXT-X-ENDLIST") {
		t.Fatalf("expected live playlist without ENDLIST tag:\n%s", livePL)
	}
	if !strings.Contains(livePL, "#EXT-X-PLAYLIST-TYPE:EVENT") || !strings.Contains(livePL, "hls1/main/0.ts") {
		t.Fatalf("expected EVENT playlist with initial segment:\n%s", livePL)
	}
}
