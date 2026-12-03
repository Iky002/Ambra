package session

import (
	"context"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSession_TranscodingInfoAndRemoteEndPoint(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{ServerID: "srv-1"}
	mgr := NewManager(nil, cfg, nil)

	user := &sqlite.UserRecord{ID: "u1", Name: "Alice"}
	client := auth.ClientInfo{Client: "Ambra Web", Device: "Chrome", DeviceID: "dev-1", Version: "1.0"}

	sess := mgr.TouchSession(user, client)
	mgr.SetSessionRemoteEndPoint("", "1.2.3.4")
	mgr.SetSessionRemoteEndPoint(sess.Id, " 192.168.1.50 ")

	mgr.SetTranscodingInfoProvider(func(deviceID, playSessionID string) *dto.TranscodingInfo {
		if deviceID == "dev-1" && playSessionID == "ps-1" {
			return &dto.TranscodingInfo{
				VideoCodec:               "h264",
				AudioCodec:               "aac",
				Framerate:                48.5,
				HardwareAccelerationType: "vaapi",
				TranscodeReasons:         []string{"VideoCodecNotSupported"},
			}
		}
		return nil
	})

	// Before playback starts, TranscodingInfo is nil
	if got, ok := mgr.GetSession(sess.Id); !ok || got.TranscodingInfo != nil || got.RemoteEndPoint != "192.168.1.50" {
		t.Fatalf("unexpected pre-playback session: %+v ok=%v", got, ok)
	}

	// Start playback
	err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{
		ItemId:        "item-1",
		PlaySessionId: "ps-1",
		PlayMethod:    "Transcode",
		Item:          &dto.BaseItemDto{Id: "item-1", Name: "Dune", Type: "Movie"},
	})
	if err != nil {
		t.Fatalf("ReportPlaybackStart: %v", err)
	}

	// ListSessions & GetSession populate TranscodingInfo
	list := mgr.ListSessions()
	if len(list) != 1 || list[0].TranscodingInfo == nil || list[0].TranscodingInfo.Framerate != 48.5 {
		t.Fatalf("expected TranscodingInfo in ListSessions, got %+v", list)
	}
	got, ok := mgr.GetSession(sess.Id)
	if !ok || got.TranscodingInfo == nil || got.TranscodingInfo.HardwareAccelerationType != "vaapi" {
		t.Fatalf("expected TranscodingInfo in GetSession, got %+v", got)
	}

	// Verify cloneSession deep-copies TranscodingInfo
	cloned := cloneSession(got)
	cloned.TranscodingInfo.TranscodeReasons[0] = "Mutated"
	if got.TranscodingInfo.TranscodeReasons[0] != "VideoCodecNotSupported" {
		t.Fatalf("cloneSession did not deep-copy TranscodeReasons")
	}
}

func TestSession_PlaybackHistoryRecording(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{ServerID: "srv-1"}
	mgr := NewManager(nil, cfg, nil)

	var recorded []sqlite.PlaybackHistoryRecord
	mgr.SetPlaybackHistoryRecorder(func(_ context.Context, rec sqlite.PlaybackHistoryRecord) {
		recorded = append(recorded, rec)
	})

	user := &sqlite.UserRecord{ID: "u1", Name: "Alice"}
	client := auth.ClientInfo{Client: "Ambra Web", Device: "Chrome", DeviceID: "dev-1", Version: "1.0"}

	// 1. Short playback (< 5s) should NOT be recorded
	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{
		ItemId: "item-short",
		Item:   &dto.BaseItemDto{Id: "item-short", Name: "Trailer", Type: "Movie"},
	}); err != nil {
		t.Fatalf("start short: %v", err)
	}
	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{ItemId: "item-short"}); err != nil {
		t.Fatalf("stop short: %v", err)
	}
	if len(recorded) != 0 {
		t.Fatalf("expected 0 records for <5s playback, got %d", len(recorded))
	}

	// 2. Normal playback (>= 5s) records full metadata and defaults empty PlayMethod to DirectPlay
	sess := mgr.TouchSession(user, client)
	mgr.SetSessionRemoteEndPoint(sess.Id, "203.0.113.10")
	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{
		ItemId: "item-movie",
		Item:   &dto.BaseItemDto{Id: "item-movie", Name: "Interstellar", Type: "Movie"},
	}); err != nil {
		t.Fatalf("start movie: %v", err)
	}
	// Backdate playbackStartedAt by 120 seconds
	mgr.mu.Lock()
	mgr.sessions[sess.Id].playbackStartedAt = time.Now().UTC().Add(-120 * time.Second)
	mgr.mu.Unlock()

	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{ItemId: "item-movie"}); err != nil {
		t.Fatalf("stop movie: %v", err)
	}
	if len(recorded) != 1 {
		t.Fatalf("expected 1 history record, got %d", len(recorded))
	}
	r := recorded[0]
	if r.UserID != "u1" || r.UserName != "Alice" || r.ItemName != "Interstellar" || r.ItemType != "Movie" {
		t.Fatalf("unexpected item/user metadata: %+v", r)
	}
	if r.PlayMethod != "DirectPlay" || r.ClientName != "Ambra Web" || r.DeviceName != "Chrome" || r.RemoteIP != "203.0.113.10" {
		t.Fatalf("unexpected client/method metadata: %+v", r)
	}
	if r.DurationSeconds < 119 || r.DurationSeconds > 125 {
		t.Fatalf("unexpected DurationSeconds: %d", r.DurationSeconds)
	}

	// 3. Extremely long elapsed duration is capped at 24h
	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{
		ItemId:     "item-long",
		PlayMethod: "Transcode",
		Item:       &dto.BaseItemDto{Id: "item-long", Name: "Marathon", Type: "Movie"},
	}); err != nil {
		t.Fatalf("start long: %v", err)
	}
	mgr.mu.Lock()
	mgr.sessions[sess.Id].playbackStartedAt = time.Now().UTC().Add(-48 * time.Hour)
	mgr.mu.Unlock()

	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{ItemId: "item-long"}); err != nil {
		t.Fatalf("stop long: %v", err)
	}
	if len(recorded) != 2 || recorded[1].DurationSeconds != maxRecordedPlaybackSeconds || recorded[1].PlayMethod != "Transcode" {
		t.Fatalf("expected capped 24h Transcode record, got %+v", recorded)
	}
}

func TestSession_ProgressTrackingAndStoppedItemMismatch(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{ServerID: "srv-1"}
	mgr := NewManager(nil, cfg, nil)

	var recorded []sqlite.PlaybackHistoryRecord
	mgr.SetPlaybackHistoryRecorder(func(_ context.Context, rec sqlite.PlaybackHistoryRecord) {
		recorded = append(recorded, rec)
	})

	user := &sqlite.UserRecord{ID: "u1", Name: "Alice"}
	client := auth.ClientInfo{Client: "Ambra Web", Device: "Chrome", DeviceID: "dev-prog", Version: "1.0"}

	// 1. ReportPlaybackProgress without prior ReportPlaybackStart initializes playbackStartedAt and playMethod
	if err := mgr.ReportPlaybackProgress(ctx, user, client, PlaybackProgressRequest{
		ItemId:     "item-a",
		PlayMethod: "DirectStream",
	}); err != nil {
		t.Fatalf("progress item-a: %v", err)
	}

	sid := auth.SessionID(user.ID, client.DeviceID)
	mgr.mu.Lock()
	if mgr.sessions[sid].playbackStartedAt.IsZero() {
		mgr.mu.Unlock()
		t.Fatalf("expected playbackStartedAt initialized on first ReportPlaybackProgress")
	}
	if mgr.sessions[sid].playMethod != "DirectStream" {
		mgr.mu.Unlock()
		t.Fatalf("expected playMethod=DirectStream, got %q", mgr.sessions[sid].playMethod)
	}
	// Backdate startedAt to verify item switch resets it
	oldStart := time.Now().UTC().Add(-10 * time.Minute)
	mgr.sessions[sid].playbackStartedAt = oldStart
	mgr.mu.Unlock()

	// Switching itemID in ReportPlaybackProgress resets playbackStartedAt and updates playMethod
	if err := mgr.ReportPlaybackProgress(ctx, user, client, PlaybackProgressRequest{
		ItemId:     "item-b",
		PlayMethod: "Transcode",
	}); err != nil {
		t.Fatalf("progress item-b: %v", err)
	}
	mgr.mu.Lock()
	if !mgr.sessions[sid].playbackStartedAt.After(oldStart) {
		mgr.mu.Unlock()
		t.Fatalf("expected playbackStartedAt reset when itemID changed")
	}
	if mgr.sessions[sid].playMethod != "Transcode" {
		mgr.mu.Unlock()
		t.Fatalf("expected playMethod updated to Transcode, got %q", mgr.sessions[sid].playMethod)
	}
	mgr.mu.Unlock()

	// 2. ReportPlaybackStopped with a different ItemId must NOT copy ItemName/ItemType/RunTimeTicks from NowPlayingItem
	rt := int64(3600_0000000)
	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{
		ItemId:     "item-playing",
		PlayMethod: "DirectPlay",
		Item:       &dto.BaseItemDto{Id: "item-playing", Name: "Playing Movie", Type: "Movie", RunTimeTicks: &rt},
	}); err != nil {
		t.Fatalf("start item-playing: %v", err)
	}
	mgr.mu.Lock()
	mgr.sessions[sid].playbackStartedAt = time.Now().UTC().Add(-60 * time.Second)
	mgr.mu.Unlock()

	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{
		ItemId:        "item-other",
		PositionTicks: 3500_0000000,
	}); err != nil {
		t.Fatalf("stop item-other: %v", err)
	}
	if len(recorded) != 1 {
		t.Fatalf("expected 1 history record, got %d", len(recorded))
	}
	if recorded[0].ItemID != "itemother" || recorded[0].ItemName != "" || recorded[0].ItemType != "" {
		t.Fatalf("expected empty ItemName/ItemType for mismatched stop item, got %+v", recorded[0])
	}
}

