package transcode

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestLogicalPlaySessionHelpers(t *testing.T) {
	if got := StripABRPlaySessionSuffix("ps1-abr-1080p-8000000"); got != "ps1" {
		t.Fatalf("StripABRPlaySessionSuffix(ps1-abr-1080p-8000000) = %q, want ps1", got)
	}
	if got := StripABRPlaySessionSuffix("u1:ps1-abr-720p-4000000"); got != "u1:ps1" {
		t.Fatalf("StripABRPlaySessionSuffix(u1:ps1-abr-720p-4000000) = %q, want u1:ps1", got)
	}
	if got := StripABRPlaySessionSuffix("abr-1080p-8000000"); got != "abr-1080p-8000000" {
		t.Fatalf("StripABRPlaySessionSuffix(abr-1080p-8000000) = %q, want unchanged", got)
	}
	if got := StripABRPlaySessionSuffix("ps1-abr-bad-4000000"); got != "ps1-abr-bad-4000000" {
		t.Fatalf("StripABRPlaySessionSuffix(bad) = %q, want unchanged", got)
	}
	if got := LogicalPlaySessionID("u1:ps1-abr-1080p-8000000"); got != "ps1" {
		t.Fatalf("LogicalPlaySessionID = %q, want ps1", got)
	}

	if !matchesPlaySessionID("u1:ps1-abr-1080p-8000000", "u1:ps1") {
		t.Fatal("expected scoped ABR rung to match scoped base")
	}
	if !matchesPlaySessionID("u1:ps1-abr-1080p-8000000", "ps1") {
		t.Fatal("expected scoped ABR rung to match raw base")
	}
	if !matchesPlaySessionID("ps1", "u1:ps1") {
		t.Fatal("expected raw session PS to match scoped query PS")
	}
	if matchesPlaySessionID("u2:ps1", "u1:ps1") {
		t.Fatal("different user-scoped prefixes must NOT match")
	}
	if matchesPlaySessionID("", "ps1") || matchesPlaySessionID("ps1", "") {
		t.Fatal("empty play session IDs must not match")
	}
}

func TestStopSessionsScopedAndActiveTranscodingInfoUnified(t *testing.T) {
	cfg := config.Default(t.TempDir())
	mgr := NewManager(cfg, WithCapabilities(SoftwareOnlyCapabilities()))
	defer mgr.Close()

	// Register non-admin ABR rungs for u1, non-admin raw LiveTV session for u1, and another user u2's session with same logical PS.
	if _, err := mgr.RegisterSession(SessionParams{
		UserID: "u1", DeviceID: "dev1", ItemID: "item1", MediaSourceID: "ms1",
		PlaySessionID: "u1:ps-abr-1-abr-1080p-8000000", InputPath: "/m/v.mkv", VideoCodec: "h264", VideoBitrate: 8_000_000, MaxHeight: 1080,
	}); err != nil {
		t.Fatalf("register 1080p: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := mgr.RegisterSession(SessionParams{
		UserID: "u1", DeviceID: "dev1", ItemID: "item1", MediaSourceID: "ms1",
		PlaySessionID: "u1:ps-abr-1-abr-720p-4000000", InputPath: "/m/v.mkv", VideoCodec: "h264", VideoBitrate: 4_000_000, MaxHeight: 720,
	}); err != nil {
		t.Fatalf("register 720p: %v", err)
	}
	if _, err := mgr.RegisterSession(SessionParams{
		UserID: "u1", DeviceID: "dev1", ItemID: "livetv-ch1", MediaSourceID: "ch1",
		PlaySessionID: "ps-live-1", InputPath: "/m/v.mkv", VideoCodec: "h264",
	}); err != nil {
		t.Fatalf("register livetv: %v", err)
	}
	if _, err := mgr.RegisterSession(SessionParams{
		UserID: "u2", DeviceID: "dev2", ItemID: "item1", MediaSourceID: "ms1",
		PlaySessionID: "u2:ps-abr-1-abr-1080p-8000000", InputPath: "/m/v.mkv", VideoCodec: "h264",
	}); err != nil {
		t.Fatalf("register u2: %v", err)
	}

	// ActiveTranscodingInfo resolves non-admin user-scoped ABR session using raw PlaySessionId, preferring latest accessed rung (720p).
	info := mgr.ActiveTranscodingInfo("dev1", "ps-abr-1")
	if info == nil {
		t.Fatal("expected non-nil ActiveTranscodingInfo for raw PlaySessionId matching user-scoped ABR session")
	}
	if info.Height != 720 {
		t.Fatalf("expected latest ABR rung height=720, got %d", info.Height)
	}
	// Exact rung match still wins when explicitly queried.
	infoExact := mgr.ActiveTranscodingInfo("dev1", "u1:ps-abr-1-abr-1080p-8000000")
	if infoExact == nil || infoExact.Height != 1080 {
		t.Fatalf("expected exact ABR rung height=1080, got %+v", infoExact)
	}

	// Non-admin u1 stopping ps-abr-1 stops BOTH u1 ABR rungs, NOT u2's session.
	if stopped := mgr.StopSessionsScoped("u1", "u1:ps-abr-1", "", false); stopped != 2 {
		t.Fatalf("expected u1 stop of ps-abr-1 to stop 2 ABR rungs, got %d", stopped)
	}
	// Non-admin u1 stopping raw LiveTV session via user-scoped PlaySessionId stops it.
	if stopped := mgr.StopSessionsScoped("u1", "u1:ps-live-1", "", false); stopped != 1 {
		t.Fatalf("expected u1 stop of ps-live-1 to stop 1 session, got %d", stopped)
	}
	// u2's session must still be active.
	if rem := mgr.ActiveSessions(); len(rem) != 1 || rem[0].PlaySessionID != "u2:ps-abr-1-abr-1080p-8000000" {
		t.Fatalf("expected only u2 session remaining, got %+v", rem)
	}
	// Admin stopping raw ps-abr-1 stops u2's scoped ABR session.
	if stopped := mgr.StopSessionsScoped("admin", "ps-abr-1", "", true); stopped != 1 {
		t.Fatalf("expected admin raw stop of ps-abr-1 to stop u2 session, got %d", stopped)
	}
}

func TestABRRungSwitchSharesStreamSlot(t *testing.T) {
	cfg := config.Default(t.TempDir())
	mgr := NewManager(cfg, WithCapabilities(SoftwareOnlyCapabilities()))
	defer mgr.Close()

	p1080 := SessionParams{
		UserID: "u1", ItemID: "item1", MediaSourceID: "ms1",
		PlaySessionID: "u1:ps1-abr-1080p-8000000", InputPath: "/m/v.mkv",
	}
	p720 := SessionParams{
		UserID: "u1", ItemID: "item1", MediaSourceID: "ms1",
		PlaySessionID: "u1:ps1-abr-720p-4000000", InputPath: "/m/v.mkv",
	}
	pDistinct := SessionParams{
		UserID: "u1", ItemID: "item1", MediaSourceID: "ms1",
		PlaySessionID: "u1:ps2-abr-1080p-8000000", InputPath: "/m/v.mkv",
	}

	rel1, ok := mgr.TryAcquireStreamSlotForUser(LogicalSessionKey(p1080), "u1", 1, 1)
	if !ok {
		t.Fatal("expected initial 1080p ABR slot to succeed at limit=1")
	}
	if _, err := mgr.RegisterSession(p1080); err != nil {
		t.Fatalf("RegisterSession 1080p: %v", err)
	}
	rel1()

	// Switching to 720p rung on the same logical PlaySessionId must succeed even at limit=1.
	rel2, ok := mgr.TryAcquireStreamSlotForUser(SessionKey(p720), "u1", 1, 1)
	if !ok {
		t.Fatal("expected 720p ABR rung switch to succeed under limit=1")
	}
	if _, err := mgr.RegisterSession(p720); err != nil {
		t.Fatalf("RegisterSession 720p: %v", err)
	}
	rel2()

	if total := mgr.TotalActiveTranscodes(); total != 1 {
		t.Fatalf("expected 2 ABR rungs of same playback to count as 1 logical stream, got %d", total)
	}
	if userCnt := mgr.ActiveTranscodesForUser("u1"); userCnt != 1 {
		t.Fatalf("expected user active count 1, got %d", userCnt)
	}

	// A distinct PlaySessionId must be rejected at limit=1 and allowed at limit=2.
	if _, ok := mgr.TryAcquireStreamSlotForUser(LogicalSessionKey(pDistinct), "u1", 1, 1); ok {
		t.Fatal("expected distinct PlaySessionId to be rejected at limit=1")
	}
	rel3, ok := mgr.TryAcquireStreamSlotForUser(LogicalSessionKey(pDistinct), "u1", 2, 2)
	if !ok {
		t.Fatal("expected distinct PlaySessionId to succeed at limit=2")
	}
	defer rel3()
	if total := mgr.TotalActiveTranscodes(); total != 2 {
		t.Fatalf("expected 2 logical streams, got %d", total)
	}
}

func TestEncodingOptionsSubtitleExtractionAndTonemapParams(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "enc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	mgr := NewManager(cfg, WithCapabilities(SoftwareOnlyCapabilities()))
	defer mgr.Close()

	// Defaults: EnableSubtitleExtraction=true, ToneMappingMode="auto", Desat=0, Param=0.
	def := mgr.EncodingOptionsSnapshot()
	if !def.EnableSubtitleExtraction || def.ToneMappingMode != "auto" || def.ToneMappingDesat != 0 || def.ToneMappingParam != 0 {
		t.Fatalf("unexpected default EncodingOptions: %+v", def)
	}

	ctx := context.Background()
	ffBytes, _ := json.Marshal(map[string]any{
		"EnableSubtitleExtraction": false,
	})
	tmBytes, _ := json.Marshal(map[string]any{
		"EnableToneMapping":    true,
		"ToneMappingMode":      "software",
		"ToneMappingAlgorithm": "mobius",
		"ToneMappingPeak":      200,
		"ToneMappingDesat":     1.5,
		"ToneMappingParam":     0.4,
	})
	now := time.Now().UTC().Unix()
	if _, err := store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?), (?, ?, ?)`,
		"encoding_ffmpeg_options", string(ffBytes), now,
		"encoding_full_tonemap", string(tmBytes), now,
	); err != nil {
		t.Fatal(err)
	}

	mgr.SetStore(store)
	snap := mgr.EncodingOptionsSnapshot()
	if snap.EnableSubtitleExtraction {
		t.Fatal("expected EnableSubtitleExtraction=false after ReloadEncodingOptions")
	}
	if snap.ToneMappingMode != "software" || snap.ToneMappingAlgorithm != "mobius" || snap.ToneMappingPeak != 200 || snap.ToneMappingDesat != 1.5 || snap.ToneMappingParam != 0.4 {
		t.Fatalf("unexpected reloaded tonemap options: %+v", snap)
	}

	// Verify ApplyEncodingOptions + BuildFFmpegArgs forces software tonemap with desat & param even when VAAPI tonemap filter exists.
	vaapiCaps := &HWCapabilities{
		VAAPIDevice:          "/dev/dri/renderD128",
		PreferredH264Encoder: "h264_vaapi",
		AvailableEncoders:    map[string]bool{"h264_vaapi": true},
		Filters:              map[string]bool{"tonemap_vaapi": true},
	}
	params := mgr.ApplyEncodingOptions(SessionParams{
		InputPath:  filepath.Join(tmp, "hdr.mkv"),
		VideoCodec: "h264",
		AudioCodec: "aac",
		IsHDR:      true,
	})
	args := BuildFFmpegArgs(params, 0, tmp, vaapiCaps)
	joined := strings.Join(args, " ")
	wantFilter := "zscale=t=linear:npl=200,tonemap=mobius:desat=1.5:param=0.4,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p"
	if !strings.Contains(joined, wantFilter) {
		t.Fatalf("expected software tonemap filter %q in args, got:\n%s", wantFilter, joined)
	}
	if strings.Contains(joined, "tonemap_vaapi") {
		t.Fatalf("expected ToneMappingMode=software to skip tonemap_vaapi, got:\n%s", joined)
	}
	// bt2390 is unsupported by FFmpeg's CPU tonemap filter and must safely map to hable.
	btFilter := buildSoftwareTonemapFilterWithParams("bt2390", 100, 0, 0, "yuv420p")
	if !strings.Contains(btFilter, "tonemap=hable") || strings.Contains(btFilter, "bt2390") {
		t.Fatalf("expected bt2390 to map to hable in CPU tonemap filter, got: %s", btFilter)
	}
}
