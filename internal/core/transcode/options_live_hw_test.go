package transcode

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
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
	for _, offMode := range []string{"none", "off", "disabled", "0", "false", "software"} {
		swCaps := multiCaps.WithPreferredMode(offMode)
		if swCaps == nil {
			t.Fatalf("WithPreferredMode(%q) expected SoftwareOnlyCapabilities, got nil", offMode)
		}
		if swCaps.PreferredHWAccel != "" || swCaps.PreferredH264Encoder != "libx264" || swCaps.PreferredHEVCEncoder != "libx265" || swCaps.PreferredAV1Encoder != "libsvtav1" {
			t.Fatalf("WithPreferredMode(%q) unexpected software caps: %+v", offMode, swCaps)
		}
	}

	// 5. IsLive: true / BuildLiveMediaPlaylist omits VOD and ENDLIST and never pre-declares 900 fake future segments.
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
	if strings.Count(livePL, "#EXTINF:") != 1 || strings.Contains(livePL, "hls1/main/1.ts") || strings.Contains(livePL, "hls1/main/899.ts") {
		t.Fatalf("expected minimal single-segment live fallback instead of 900 fake future segments:\n%s", livePL)
	}
}

func TestSubtitleAllowLoopbackIsolatedFromInputPath(t *testing.T) {
	// SubtitleAllowLoopback=true permits loopback SubtitlePath without widening AllowLoopback for InputPath.
	pSubOnly := SessionParams{
		InputPath:             "http://127.0.0.1:18080/video.ts",
		SubtitlePath:          "http://127.0.0.1:18080/sub.srt",
		AllowLoopback:         false,
		SubtitleAllowLoopback: true,
	}
	if err := validateSessionPathsWithClient(pSubOnly, true, nil); err == nil {
		t.Fatal("expected loopback InputPath to be rejected when AllowLoopback=false even if SubtitleAllowLoopback=true")
	}

	pSubAllowed := SessionParams{
		InputPath:             "https://93.184.216.34/video.ts",
		SubtitlePath:          "http://127.0.0.1:18080/sub.srt",
		AllowLoopback:         false,
		SubtitleAllowLoopback: true,
	}
	if err := validateSessionPathsWithClient(pSubAllowed, true, nil); err != nil {
		t.Fatalf("expected loopback SubtitlePath to pass when SubtitleAllowLoopback=true, got: %v", err)
	}

	pInputOnly := SessionParams{
		InputPath:             "http://127.0.0.1:18080/video.ts",
		SubtitlePath:          "http://127.0.0.1:18080/sub.srt",
		AllowLoopback:         true,
		SubtitleAllowLoopback: false,
	}
	if err := validateSessionPathsWithClient(pInputOnly, true, nil); err == nil {
		t.Fatal("expected loopback SubtitlePath to be rejected when SubtitleAllowLoopback=false even if AllowLoopback=true")
	}
}

func TestLiveTranscodeFFmpegArgsPlaylistRewriteAndNoSeek(t *testing.T) {
	// 1. BuildFFmpegArgs with IsLive=true NEVER emits -ss or -output_ts_offset even with startSeg > 0 and StartTimeTicks > 0.
	liveArgs := BuildFFmpegArgs(SessionParams{
		InputPath:        "https://93.184.216.34/live/ch1.ts",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		SegmentDuration:  4,
		SegmentContainer: "ts",
		StartTimeTicks:   30 * TicksPerSecond,
		IsLive:           true,
	}, 5, "/tmp/live-seg", SoftwareOnlyCapabilities())
	joined := " " + strings.Join(liveArgs, " ") + " "
	if strings.Contains(joined, " -ss ") {
		t.Fatalf("expected IsLive FFmpeg args to omit -ss, got: %s", joined)
	}
	if strings.Contains(joined, " -output_ts_offset ") {
		t.Fatalf("expected IsLive FFmpeg args to omit -output_ts_offset, got: %s", joined)
	}
	if !strings.Contains(joined, " -start_number 0 ") {
		t.Fatalf("expected IsLive FFmpeg args to use -start_number 0, got: %s", joined)
	}
	if !strings.Contains(joined, " -hls_playlist_type event ") || !strings.Contains(joined, "temp_file+independent_segments") || strings.Contains(joined, "append_list") {
		t.Fatalf("expected live HLS event + temp_file+independent_segments (without append_list) flags, got: %s", joined)
	}

	// 2. RewriteLiveMediaPlaylist rewrites segment filenames & strips #EXT-X-ENDLIST / VOD.
	raw := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:4.000000,\nseg_0.ts\n#EXTINF:4.000000,\nseg_1.ts\n#EXT-X-ENDLIST\n"
	rewritten := RewriteLiveMediaPlaylist(raw, "hls1/main/", url.Values{"transcode": {"true"}, "PlaySessionId": {"ps1"}})
	if strings.Contains(rewritten, "#EXT-X-ENDLIST") || strings.Contains(rewritten, "#EXT-X-PLAYLIST-TYPE:VOD") {
		t.Fatalf("expected ENDLIST and VOD stripped, got:\n%s", rewritten)
	}
	if !strings.Contains(rewritten, "#EXT-X-PLAYLIST-TYPE:EVENT") {
		t.Fatalf("expected EVENT tag in rewritten playlist:\n%s", rewritten)
	}
	if !strings.Contains(rewritten, "hls1/main/seg_0.ts?PlaySessionId=ps1&transcode=true") ||
		!strings.Contains(rewritten, "hls1/main/seg_1.ts?PlaySessionId=ps1&transcode=true") {
		t.Fatalf("expected rewritten segment entries, got:\n%s", rewritten)
	}

	// 3. End-to-end GetLiveMediaPlaylist with a fake ffmpeg script writing live.m3u8 + segments,
	//    verifying no -ss is passed and real growing segments are served.
	if runtime.GOOS == "windows" {
		return
	}
	tmp := t.TempDir()
	argsLog := filepath.Join(tmp, "ffmpeg_args.log")
	mediaFile := filepath.Join(tmp, "input.ts")
	if err := os.WriteFile(mediaFile, []byte("TS-DATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg.sh")
	script := `#!/bin/sh
echo "$@" >> ` + argsLog + `
# Last arg is playlist path (<workDir>/live.m3u8)
for last; do :; done
dir=$(dirname "$last")
printf 'SEG0' > "$dir/seg_0.ts"
printf 'SEG1' > "$dir/seg_1.ts"
cat > "$last" <<'EOF'
#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-PLAYLIST-TYPE:EVENT
#EXTINF:4.000000,
seg_0.ts
#EXTINF:4.000000,
seg_1.ts
#EXT-X-ENDLIST
EOF
sleep 5
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	mgr := NewManager(cfg, WithCapabilities(SoftwareOnlyCapabilities()))
	defer mgr.Close()

	params := SessionParams{
		PlaySessionID:    "ps-live-real",
		DeviceID:         "dev1",
		UserID:           "u1",
		ItemID:           "livetv-ch1",
		MediaSourceID:    "ch1",
		InputPath:        mediaFile,
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		SegmentDuration:  4,
		SegmentContainer: "ts",
		DurationSec:      3600,
		IsLive:           true,
	}
	pl, err := mgr.GetLiveMediaPlaylist(context.Background(), params, "hls1/main/")
	if err != nil {
		t.Fatalf("GetLiveMediaPlaylist failed: %v", err)
	}
	if strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Fatalf("expected #EXT-X-ENDLIST stripped from live playlist:\n%s", pl)
	}
	if !strings.Contains(pl, "hls1/main/seg_0.ts") || !strings.Contains(pl, "hls1/main/seg_1.ts") {
		t.Fatalf("expected rewritten real segments in live playlist:\n%s", pl)
	}
	if strings.Count(pl, "#EXTINF:") != 2 {
		t.Fatalf("expected exactly 2 real segments (not 900 fake future ones), got:\n%s", pl)
	}

	// Requesting a far-ahead segment on an active IsLive session must NOT restart FFmpeg with -ss.
	segCtx, cancelSeg := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelSeg()
	_, _ = mgr.GetSegment(segCtx, params, 25)

	loggedBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read ffmpeg args log: %v", err)
	}
	loggedLines := strings.Split(strings.TrimSpace(string(loggedBytes)), "\n")
	if len(loggedLines) != 1 {
		t.Fatalf("expected live FFmpeg process to start once without seek restart, got %d invocations:\n%s", len(loggedLines), string(loggedBytes))
	}
	if strings.Contains(" "+loggedLines[0]+" ", " -ss ") {
		t.Fatalf("expected no -ss in live FFmpeg invocation, got: %s", loggedLines[0])
	}
}

func TestPerUserStreamSlotIsolationAndGlobalClamp(t *testing.T) {
	cfg := config.Default(t.TempDir())
	mgr := NewManager(cfg, WithCapabilities(SoftwareOnlyCapabilities()))
	defer mgr.Close()

	// 1. User B holding 1 session slot + 1 external slot must NOT block User A (userLimit=1, globalLimit=0).
	relB1, ok := mgr.TryAcquireStreamSlotForUser("user-b:sess1", "user-b", 0, 1)
	if !ok {
		t.Fatal("expected user-b slot 1 to succeed")
	}
	defer relB1()
	relBExt := mgr.RegisterExternalStreamForUser("user-b")
	defer relBExt()

	if mgr.ActiveTranscodesForUser("user-b") != 2 || mgr.ActiveTranscodesForUser("user-a") != 0 {
		t.Fatalf("unexpected per-user counts: user-b=%d user-a=%d", mgr.ActiveTranscodesForUser("user-b"), mgr.ActiveTranscodesForUser("user-a"))
	}

	relA1, ok := mgr.TryAcquireStreamSlotForUser("user-a:sess1", "user-a", 0, 1)
	if !ok {
		t.Fatal("expected user-a (userLimit=1) to NOT be blocked by user-b's active streams")
	}
	// User A's 2nd stream MUST be blocked by userLimit=1.
	if _, ok2 := mgr.TryAcquireStreamSlotForUser("user-a:sess2", "user-a", 0, 1); ok2 {
		t.Fatal("expected user-a's 2nd stream to be rejected by userLimit=1")
	}
	relA1()

	// 2. userLimit > globalLimit cannot bypass stricter globalLimit.
	// Currently user-b holds 2 active streams (total=2).
	if _, okGlobal := mgr.TryAcquireStreamSlotForUser("user-a:global-check", "user-a", 2, 5); okGlobal {
		t.Fatal("expected userLimit=5 to NOT bypass stricter globalLimit=2 when total active is 2")
	}
	if _, okGlobalExt := mgr.TryAcquireStreamSlotForUser("", "user-a", 2, 5); okGlobalExt {
		t.Fatal("expected external stream with userLimit=5 to NOT bypass stricter globalLimit=2")
	}
}

func TestLiveFallbackPlaylistMapRewriteAndPreferredModeCodecs(t *testing.T) {
	// 1. buildMinimalLiveFallbackPlaylist for both TS and fMP4 with query params
	q := url.Values{"PlaySessionId": {"ps-1"}}
	tsM3U := buildMinimalLiveFallbackPlaylist(SessionParams{SegmentDuration: 0, SegmentContainer: "ts"}, "hls1/main/", q)
	if !strings.Contains(tsM3U, "#EXT-X-VERSION:3") || !strings.Contains(tsM3U, "#EXT-X-PLAYLIST-TYPE:EVENT") || !strings.Contains(tsM3U, "hls1/main/0.ts?PlaySessionId=ps-1") {
		t.Fatalf("unexpected TS live fallback playlist:\n%s", tsM3U)
	}
	mp4M3U := buildMinimalLiveFallbackPlaylist(SessionParams{SegmentDuration: 4, SegmentContainer: "mp4"}, "hls1/main/", q)
	if !strings.Contains(mp4M3U, "#EXT-X-VERSION:7") || !strings.Contains(mp4M3U, `#EXT-X-MAP:URI="hls1/main/init.mp4?PlaySessionId=ps-1"`) || !strings.Contains(mp4M3U, "hls1/main/0.mp4?PlaySessionId=ps-1") {
		t.Fatalf("unexpected fMP4 live fallback playlist:\n%s", mp4M3U)
	}

	// 2. rewriteEXTXMapURI handles init_gen_*.mp4, query stripping, path stripping, and malformed lines
	if got := rewriteEXTXMapURI(`#EXT-X-MAP:URI="/tmp/dir/init_gen_3.mp4?old=1"`, "hls1/main/", "tok=a"); got != `#EXT-X-MAP:URI="hls1/main/init.mp4?tok=a"` {
		t.Fatalf("unexpected rewritten EXT-X-MAP: %s", got)
	}
	if got := rewriteEXTXMapURI(`#EXT-X-MAP:NO_URI`, "hls1/main/", ""); got != `#EXT-X-MAP:NO_URI` {
		t.Fatalf("expected unchanged malformed EXT-X-MAP: %s", got)
	}
	if got := rewriteEXTXMapURI(`#EXT-X-MAP:URI="unterminated`, "hls1/main/", ""); got != `#EXT-X-MAP:URI="unterminated` {
		t.Fatalf("expected unchanged unterminated EXT-X-MAP: %s", got)
	}

	// 3. WithPreferredMode codec reordering (H264+HEVC+AV1, nil receiver, auto, unavailable backend)
	var nilCaps *HWCapabilities
	if nilCaps.WithPreferredMode("vaapi") != nil {
		t.Fatal("expected nil for nil receiver with vaapi")
	}
	richCaps := &HWCapabilities{
		PreferredHWAccel:     "nvenc",
		PreferredH264Encoder: "h264_nvenc",
		PreferredHEVCEncoder: "hevc_nvenc",
		PreferredAV1Encoder:  "av1_nvenc",
		AvailableEncoders:    map[string]bool{"h264_nvenc": true, "hevc_nvenc": true, "av1_nvenc": true, "h264_vaapi": true, "hevc_vaapi": true, "av1_vaapi": true},
		Codecs: []CodecInfo{
			{ShortName: "h264_nvenc", VideoMediaType: "h264", IsHardwareCodec: true},
			{ShortName: "hevc_nvenc", VideoMediaType: "hevc", IsHardwareCodec: true},
			{ShortName: "h264_vaapi", VideoMediaType: "h264", IsHardwareCodec: true},
			{ShortName: "hevc_vaapi", VideoMediaType: "hevc", IsHardwareCodec: true},
			{ShortName: "av1_vaapi", VideoMediaType: "av1", IsHardwareCodec: true},
		},
	}
	va := richCaps.WithPreferredMode("vaapi")
	if va.PreferredHWAccel != "vaapi" || va.PreferredH264Encoder != "h264_vaapi" || va.PreferredHEVCEncoder != "hevc_vaapi" || va.PreferredAV1Encoder != "av1_vaapi" {
		t.Fatalf("unexpected vaapi preferred caps: %+v", va)
	}
	if len(va.Codecs) != 5 || va.Codecs[0].ShortName != "h264_vaapi" {
		t.Fatalf("expected vaapi codecs prioritized first, got %+v", va.Codecs)
	}
	if same := richCaps.WithPreferredMode("auto"); same != richCaps {
		t.Fatal("expected auto mode to return receiver unchanged")
	}
	if same := richCaps.WithPreferredMode("rkmpp"); same != richCaps {
		t.Fatal("expected unavailable backend to return receiver unchanged")
	}

	// 4. GetLiveMediaPlaylist fallback when FFmpeg cannot start (invalid binary)
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.FFmpegPath = filepath.Join(tmp, "nonexistent-ffmpeg")
	mgr := NewManager(cfg, WithCapabilities(SoftwareOnlyCapabilities()))
	mgr.livePlaylistWaitTimeout = 50 * time.Millisecond
	defer mgr.Close()

	inputFile := filepath.Join(tmp, "live.ts")
	_ = os.WriteFile(inputFile, []byte("ts"), 0o644)
	pl, err := mgr.GetLiveMediaPlaylist(context.Background(), SessionParams{
		PlaySessionID:   "live-fallback-test",
		ItemID:          "ch-live-1",
		InputPath:       inputFile,
		SegmentDuration: 4,
		IsLive:          true,
	}, "hls1/main/")
	if err != nil {
		t.Fatalf("expected graceful live fallback playlist, got err=%v", err)
	}
	if !strings.Contains(pl, "#EXT-X-PLAYLIST-TYPE:EVENT") || !strings.Contains(pl, "hls1/main/0.ts") {
		t.Fatalf("unexpected fallback live playlist:\n%s", pl)
	}
}

func TestLiveHLSRestartsAfterFFmpegExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script")
	}
	tmp := t.TempDir()
	counterFile := filepath.Join(tmp, "runs.txt")
	mediaFile := filepath.Join(tmp, "input.ts")
	if err := os.WriteFile(mediaFile, []byte("TS-DATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg.sh")
	script := `#!/bin/sh
echo "run" >> ` + counterFile + `
run_num=$(wc -l < ` + counterFile + ` | tr -d ' ')
for last; do :; done
dir=$(dirname "$last")
printf 'SEG0' > "$dir/seg_0.ts"
if [ "$run_num" -eq 1 ]; then
  cat > "$last" <<'EOF'
#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-PLAYLIST-TYPE:EVENT
#EXTINF:4.000000,
seg_0.ts
EOF
  exit 0
fi
printf 'SEG1' > "$dir/seg_1.ts"
cat > "$last" <<'EOF'
#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-PLAYLIST-TYPE:EVENT
#EXTINF:4.000000,
seg_0.ts
#EXTINF:4.000000,
seg_1.ts
EOF
sleep 5
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	mgr := NewManager(cfg, WithCapabilities(SoftwareOnlyCapabilities()))
	defer mgr.Close()

	params := SessionParams{
		PlaySessionID:    "live-restart-test",
		ItemID:           "ch-restart-1",
		InputPath:        mediaFile,
		SegmentDuration:  4,
		SegmentContainer: "ts",
		IsLive:           true,
	}
	pl1, err := mgr.GetLiveMediaPlaylist(context.Background(), params, "hls1/main/")
	if err != nil {
		t.Fatalf("first GetLiveMediaPlaylist: %v", err)
	}
	if !strings.Contains(pl1, "hls1/main/seg_0.ts") {
		t.Fatalf("unexpected first playlist:\n%s", pl1)
	}
	// Wait briefly for first fake FFmpeg run to exit so s.running becomes false.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		sess := mgr.sessions[SessionKey(params)]
		mgr.mu.Unlock()
		if sess != nil {
			sess.mu.Lock()
			running := sess.running
			sess.mu.Unlock()
			if !running {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	pl2, err := mgr.GetLiveMediaPlaylist(context.Background(), params, "hls1/main/")
	if err != nil {
		t.Fatalf("second GetLiveMediaPlaylist after exit: %v", err)
	}
	if !strings.Contains(pl2, "hls1/main/seg_1.ts") {
		t.Fatalf("expected restarted FFmpeg to produce fresh playlist with seg_1.ts, got:\n%s", pl2)
	}
}
