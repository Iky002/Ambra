package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestPlaybackHistoryRepo_RecordAndReport(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "playback_history.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Verify schema migration 8 was recorded
	var v8 int
	if err := st.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 8`).Scan(&v8); err != nil || v8 != 1 {
		t.Fatalf("expected migration 8 recorded, got v8=%d err=%v", v8, err)
	}

	repo := NewPlaybackHistoryRepo(st)

	// Empty report check + days clamping
	emptyRep, err := repo.GetReport(ctx, 0)
	if err != nil {
		t.Fatalf("GetReport empty: %v", err)
	}
	if emptyRep.Days != 30 || emptyRep.TotalPlays != 0 || emptyRep.TotalDurationSeconds != 0 {
		t.Fatalf("unexpected empty report: %+v", emptyRep)
	}
	if emptyRep.PlayMethods["DirectPlay"] != 0 || emptyRep.PlayMethods["DirectStream"] != 0 || emptyRep.PlayMethods["Transcode"] != 0 {
		t.Fatalf("expected initialized PlayMethods map: %+v", emptyRep.PlayMethods)
	}

	clampedRep, err := repo.GetReport(ctx, 999)
	if err != nil || clampedRep.Days != 365 {
		t.Fatalf("expected days clamped to 365, got %+v err=%v", clampedRep, err)
	}

	now := time.Now().UTC()
	today := now.Add(-1 * time.Hour).Unix()
	yesterday := now.Add(-25 * time.Hour).Unix()
	oldRecord := now.Add(-40 * 24 * time.Hour).Unix()

	records := []PlaybackHistoryRecord{
		{
			UserID:          "u1",
			UserName:        "Alice",
			ItemID:          "i1",
			ItemName:        "Inception",
			ItemType:        "Movie",
			PlayMethod:      "DirectPlay",
			ClientName:      "Ambra Web",
			DeviceName:      "Chrome",
			RemoteIP:        "10.0.0.1",
			DurationSeconds: 1200,
			StartedAt:       today,
			EndedAt:         today + 1200,
		},
		{
			UserID:          "u1",
			UserName:        "Alice",
			ItemID:          "i1",
			ItemName:        "Inception",
			ItemType:        "Movie",
			PlayMethod:      "Transcode",
			ClientName:      "Infuse",
			DeviceName:      "Apple TV",
			RemoteIP:        "10.0.0.2",
			DurationSeconds: 600,
			StartedAt:       yesterday,
			EndedAt:         yesterday + 600,
		},
		{
			UserID:          "u2",
			UserName:        "Bob",
			ItemID:          "i2",
			ItemName:        "Pilot",
			ItemType:        "Episode",
			PlayMethod:      "DirectStream",
			ClientName:      "", // defaults to Unknown in report
			DeviceName:      "Safari",
			DurationSeconds: 300,
			StartedAt:       today,
			EndedAt:         today + 300,
		},
		{
			// Defaults test: empty ID, empty PlayMethod, negative duration, zero timestamps
			UserID:          "u2",
			UserName:        "Bob",
			ItemID:          "i3",
			ItemName:        "Short Clip",
			ItemType:        "Movie",
			DurationSeconds: -5,
		},
		{
			// Outside 30-day window
			UserID:          "u3",
			UserName:        "OldUser",
			ItemID:          "i99",
			ItemName:        "Old Movie",
			ItemType:        "Movie",
			PlayMethod:      "DirectPlay",
			ClientName:      "OldClient",
			DurationSeconds: 5000,
			StartedAt:       oldRecord,
			EndedAt:         oldRecord + 5000,
		},
	}

	for _, rec := range records {
		if err := repo.Record(ctx, rec); err != nil {
			t.Fatalf("Record(%+v): %v", rec, err)
		}
	}

	rep, err := repo.GetReport(ctx, 30)
	if err != nil {
		t.Fatalf("GetReport(30): %v", err)
	}
	if rep.TotalPlays != 4 {
		t.Fatalf("TotalPlays = %d, want 4", rep.TotalPlays)
	}
	if rep.TotalDurationSeconds != 2100 {
		t.Fatalf("TotalDurationSeconds = %d, want 2100", rep.TotalDurationSeconds)
	}
	if len(rep.Daily) < 2 {
		t.Fatalf("expected at least 2 daily buckets, got %+v", rep.Daily)
	}
	if len(rep.TopUsers) != 2 || rep.TopUsers[0].UserId != "u1" || rep.TopUsers[0].Plays != 2 || rep.TopUsers[0].DurationSeconds != 1800 {
		t.Fatalf("unexpected TopUsers: %+v", rep.TopUsers)
	}
	if len(rep.TopItems) != 3 || rep.TopItems[0].ItemId != "i1" || rep.TopItems[0].Plays != 2 {
		t.Fatalf("unexpected TopItems: %+v", rep.TopItems)
	}
	if rep.PlayMethods["DirectPlay"] != 2 || rep.PlayMethods["Transcode"] != 1 || rep.PlayMethods["DirectStream"] != 1 {
		t.Fatalf("unexpected PlayMethods: %+v", rep.PlayMethods)
	}
	if rep.Clients["Ambra Web"] != 1 || rep.Clients["Infuse"] != 1 || rep.Clients["Unknown"] != 2 {
		t.Fatalf("unexpected Clients: %+v", rep.Clients)
	}

	// Nil store guards
	var nilRepo *PlaybackHistoryRepo
	if err := nilRepo.Record(ctx, PlaybackHistoryRecord{}); err == nil {
		t.Fatalf("expected error on nil repo Record")
	}
	if _, err := nilRepo.GetReport(ctx, 7); err == nil {
		t.Fatalf("expected error on nil repo GetReport")
	}
}
