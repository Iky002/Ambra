package transcode

import (
	"math"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
)

func TestParseFFmpegFPS(t *testing.T) {
	tests := []struct {
		in      string
		wantFPS float64
		wantOK  bool
	}{
		{"frame=  120 fps= 48.2 q=28.0 size=    1024kB", 48.2, true},
		{"frame=10 fps=48 q=22.0", 48, true},
		{"frame=0 fps=0.0 q=0.0", 0, true},
		{"fps= 24.5 ... fps= 61.75 q=20", 61.75, true},
		{"no fps here", 0, false},
		{"fps=   ", 0, false},
		{"fps=abc", 0, false},
		{"fps=.", 0, false},
	}
	for _, tc := range tests {
		got, ok := parseFFmpegFPS([]byte(tc.in))
		if ok != tc.wantOK || (ok && math.Abs(got-tc.wantFPS) > 1e-9) {
			t.Errorf("parseFFmpegFPS(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.wantFPS, tc.wantOK)
		}
	}
}

func TestActiveTranscodingInfo(t *testing.T) {
	var nilMgr *Manager
	if got := nilMgr.ActiveTranscodingInfo("dev1", "ps1"); got != nil {
		t.Fatalf("expected nil from nil manager")
	}

	cfg := &config.Config{DataDir: t.TempDir()}
	m := NewManager(cfg)
	defer m.Close()

	if got := m.ActiveTranscodingInfo("", ""); got != nil {
		t.Fatalf("expected nil for empty ids")
	}
	if got := m.ActiveTranscodingInfo("dev1", "ps1"); got != nil {
		t.Fatalf("expected nil when no sessions exist")
	}

	// Register a video+audio+subtitle burn-in transcode session
	p1 := SessionParams{
		PlaySessionID:    "ps-transcode",
		DeviceID:         "dev-1",
		UserID:           "u1",
		ItemID:           "item-1",
		InputPath:        "/tmp/in.mkv",
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		VideoBitrate:     4_000_000,
		AudioBitrate:     192_000,
		AudioChannels:    2,
		MaxWidth:         1920,
		MaxHeight:        1080,
		SegmentContainer: "mp4",
		SubtitleMethod:   "Encode",
	}
	if _, err := m.RegisterSession(p1); err != nil {
		t.Fatalf("RegisterSession p1: %v", err)
	}

	// Simulate live FFmpeg stderr writing FPS and HW accel type
	m.mu.Lock()
	var s1 *transcodeSession
	for _, s := range m.sessions {
		if s.params.PlaySessionID == "ps-transcode" {
			s1 = s
			break
		}
	}
	m.mu.Unlock()
	if s1 == nil {
		t.Fatal("expected s1 in manager")
	}
	s1.mu.Lock()
	s1.hwAccelType = "vaapi"
	s1.mu.Unlock()
	buf := newSafeRingBuffer(1024)
	buf.onWrite = func(p []byte) {
		if fps, ok := parseFFmpegFPS(p); ok {
			s1.fpsBits.Store(math.Float64bits(fps))
		}
	}
	_, _ = buf.Write([]byte("frame= 200 fps= 52.5 q=24.0 size= 2048kB\r"))

	info := m.ActiveTranscodingInfo("dev-1", "ps-transcode")
	if info == nil {
		t.Fatal("expected TranscodingInfo for ps-transcode")
	}
	if info.VideoCodec != "h264" || info.AudioCodec != "aac" || info.Container != "mp4" {
		t.Fatalf("unexpected codecs/container: %+v", info)
	}
	if info.IsVideoDirect || info.IsAudioDirect {
		t.Fatalf("expected both video and audio transcoded: %+v", info)
	}
	if info.Bitrate != 4_192_000 || info.Width != 1920 || info.Height != 1080 || info.AudioChannels != 2 {
		t.Fatalf("unexpected bitrate/dims: %+v", info)
	}
	if math.Abs(info.Framerate-52.5) > 1e-9 {
		t.Fatalf("Framerate = %v, want 52.5", info.Framerate)
	}
	if info.HardwareAccelerationType != "vaapi" {
		t.Fatalf("HardwareAccelerationType = %q, want vaapi", info.HardwareAccelerationType)
	}
	if len(info.TranscodeReasons) != 3 {
		t.Fatalf("expected 3 transcode reasons, got %v", info.TranscodeReasons)
	}

	// Register a DirectStream (remux) session on another device
	p2 := SessionParams{
		PlaySessionID:    "ps-remux",
		DeviceID:         "dev-2",
		UserID:           "u1",
		ItemID:           "item-2",
		InputPath:        "/tmp/in2.mkv",
		VideoCodec:       "copy",
		AudioCodec:       "copy",
		VideoBitrate:     8_000_000,
		AudioBitrate:     384_000,
		SegmentContainer: "ts",
	}
	if _, err := m.RegisterSession(p2); err != nil {
		t.Fatalf("RegisterSession p2: %v", err)
	}
	info2 := m.ActiveTranscodingInfo("dev-2", "")
	if info2 == nil {
		t.Fatal("expected TranscodingInfo matched by deviceID")
	}
	if !info2.IsVideoDirect || !info2.IsAudioDirect || info2.HardwareAccelerationType != "none" {
		t.Fatalf("unexpected remux info: %+v", info2)
	}
	if len(info2.TranscodeReasons) != 1 || info2.TranscodeReasons[0] != "ContainerNotSupported" {
		t.Fatalf("unexpected remux reasons: %v", info2.TranscodeReasons)
	}

	// Register an AudioOnly session on dev-2 with newer lastAccess -> deviceID lookup picks newest
	p3 := SessionParams{
		PlaySessionID: "ps-audio",
		DeviceID:      "dev-2",
		UserID:        "u1",
		ItemID:        "item-3",
		InputPath:     "/tmp/song.flac",
		AudioCodec:    "aac",
		AudioBitrate:  256_000,
		AudioOnly:     true,
	}
	if _, err := m.RegisterSession(p3); err != nil {
		t.Fatalf("RegisterSession p3: %v", err)
	}
	m.mu.Lock()
	for _, s := range m.sessions {
		if s.params.PlaySessionID == "ps-audio" {
			s.lastAccess.Store(math.MaxInt64 - 1)
		}
	}
	m.mu.Unlock()
	info3 := m.ActiveTranscodingInfo("dev-2", "")
	if info3 == nil || info3.VideoCodec != "" || info3.Bitrate != 256_000 {
		t.Fatalf("expected newest audio-only session, got %+v", info3)
	}

	// Burn-in transcode with VideoCodec="copy" and VideoBitrate=0 normalizes to "h264" and 4_000_000 fallback
	p4 := SessionParams{
		PlaySessionID:    "ps-burnin-copy",
		DeviceID:         "dev-4",
		UserID:           "u1",
		ItemID:           "item-4",
		InputPath:        "/tmp/in4.mkv",
		VideoCodec:       "copy",
		AudioCodec:       "aac",
		VideoBitrate:     0,
		AudioBitrate:     192_000,
		SegmentContainer: "ts",
		SubtitleMethod:   "Encode",
	}
	if _, err := m.RegisterSession(p4); err != nil {
		t.Fatalf("RegisterSession p4: %v", err)
	}
	info4 := m.ActiveTranscodingInfo("dev-4", "ps-burnin-copy")
	if info4 == nil {
		t.Fatal("expected TranscodingInfo for ps-burnin-copy")
	}
	if info4.IsVideoDirect || info4.VideoCodec != "h264" || info4.Bitrate != 4_192_000 {
		t.Fatalf("expected normalized h264 + 4_192_000 bitrate, got %+v", info4)
	}

	// TouchSession refreshes active session and returns false for unknown/nil
	if !m.TouchSession(SessionKey(p4)) {
		t.Fatalf("expected TouchSession to return true for active session")
	}
	if m.TouchSession("nonexistent") || m.TouchSession("") || nilMgr.TouchSession("k") {
		t.Fatalf("expected TouchSession false for missing/empty/nil")
	}

	// Destroyed session returns nil
	s1.mu.Lock()
	s1.destroyed = true
	s1.mu.Unlock()
	if got := m.ActiveTranscodingInfo("dev-1", "ps-transcode"); got != nil {
		t.Fatalf("expected nil for destroyed session, got %+v", got)
	}
}

func TestBuildFFmpegArgs_IncludesStatsFlag(t *testing.T) {
	args := BuildFFmpegArgs(SessionParams{
		InputPath:  "/tmp/test.mkv",
		VideoCodec: "h264",
		AudioCodec: "aac",
	}, 0, t.TempDir(), SoftwareOnlyCapabilities())
	found := false
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "-loglevel" && args[i+1] == "warning" && args[i+2] == "-stats" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected -stats right after -loglevel warning in args: %v", args)
	}
}

func TestSessionParams_DisallowPrivateLAN(t *testing.T) {
	a := SessionParams{InputPath: "http://192.168.1.50/live.ts", DisallowPrivateLAN: false}
	b := SessionParams{InputPath: "http://192.168.1.50/live.ts", DisallowPrivateLAN: true}
	if !sessionParamsDiffer(a, b) {
		t.Fatalf("expected sessionParamsDiffer to detect DisallowPrivateLAN change")
	}
	if err := validateSessionPathsWithClient(a, true, nil); err != nil {
		t.Fatalf("expected private LAN URL allowed when DisallowPrivateLAN=false, got %v", err)
	}
	if err := validateSessionPathsWithClient(b, true, nil); err == nil {
		t.Fatalf("expected private LAN URL rejected when DisallowPrivateLAN=true")
	}
	subDisallowed := SessionParams{
		InputPath:          "https://93.184.216.34/video.ts",
		SubtitlePath:       "http://10.0.0.5/sub.srt",
		DisallowPrivateLAN: true,
	}
	if err := validateSessionPathsWithClient(subDisallowed, true, nil); err == nil {
		t.Fatalf("expected private LAN subtitle URL rejected when DisallowPrivateLAN=true")
	}
}

