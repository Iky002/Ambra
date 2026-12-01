package session

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPlaybackItemAccessCheckerAndMissingItemRejection(t *testing.T) {
	mgr, _, repo, _, user, itemID := setupSessionTest(t)
	ctx := context.Background()
	client := auth.ClientInfo{Client: "Web", Device: "Browser", DeviceID: "dev-rbac"}

	// 1. Non-existent itemID is rejected even before setting a custom checker (because libRepo exists).
	missingID := guid.New()
	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{ItemId: missingID}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected ErrItemAccessDenied on Start for missing item, got %v", err)
	}
	if err := mgr.ReportPlaybackProgress(ctx, user, client, PlaybackProgressRequest{ItemId: missingID, PositionTicks: 1000, IsPaused: true}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected ErrItemAccessDenied on Progress for missing item, got %v", err)
	}
	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{ItemId: missingID, PositionTicks: 5000}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected ErrItemAccessDenied on Stopped for missing item, got %v", err)
	}

	// Verify neither user_item_data nor activity_logs were polluted.
	if _, err := repo.GetUserItemData(ctx, user.ID, missingID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("missing item must not write user_item_data, err=%v", err)
	}
	logs, total, err := repo.ListActivityLogs(ctx, 0, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 || len(logs) != 0 {
		t.Fatalf("missing item must not write activity_logs, got total=%d logs=%+v", total, logs)
	}

	// 2. SetItemAccessChecker denies unauthorized existing item across Start/Progress/Stopped.
	denyAll := true
	mgr.SetItemAccessChecker(func(_ context.Context, u *sqlite.UserRecord, id string) bool {
		return !denyAll && u != nil && id == itemID
	})

	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{ItemId: itemID, PositionTicks: 100}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected ErrItemAccessDenied on Start when checker denies, got %v", err)
	}
	if err := mgr.ReportPlaybackProgress(ctx, user, client, PlaybackProgressRequest{ItemId: itemID, PositionTicks: 200, IsPaused: true}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected ErrItemAccessDenied on Progress when checker denies, got %v", err)
	}
	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{ItemId: itemID, PositionTicks: 300}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected ErrItemAccessDenied on Stopped when checker denies, got %v", err)
	}
	if _, err := repo.GetUserItemData(ctx, user.ID, itemID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("denied item must not write user_item_data, err=%v", err)
	}
	if _, total, _ := repo.ListActivityLogs(ctx, 0, 50, nil); total != 0 {
		t.Fatalf("denied item must not write activity_logs, got total=%d", total)
	}

	// 3. When checker allows, Start -> Progress (using NowPlayingItem fallback) -> Stopped all succeed.
	denyAll = false
	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{ItemId: itemID, PositionTicks: 100}); err != nil {
		t.Fatalf("allowed Start failed: %v", err)
	}
	if err := mgr.ReportPlaybackProgress(ctx, user, client, PlaybackProgressRequest{PositionTicks: 500, IsPaused: true}); err != nil {
		t.Fatalf("allowed Progress failed: %v", err)
	}
	// If access is revoked mid-playback, Progress/Stopped using empty ItemId fallback must also be denied!
	denyAll = true
	if err := mgr.ReportPlaybackProgress(ctx, user, client, PlaybackProgressRequest{PositionTicks: 600, IsPaused: false}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected Progress denied after access revocation, got %v", err)
	}
	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{PositionTicks: 700}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected Stopped denied after access revocation, got %v", err)
	}

	denyAll = false
	if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{PositionTicks: 500}); err != nil {
		t.Fatalf("allowed Stopped failed: %v", err)
	}

	// Checker allowing a non-existent ID still fails existence check when libRepo is set.
	mgr.SetItemAccessChecker(func(_ context.Context, _ *sqlite.UserRecord, _ string) bool { return true })
	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{ItemId: missingID}); !errors.Is(err, ErrItemAccessDenied) {
		t.Fatalf("expected non-existent item rejected even if checker returns true, got %v", err)
	}
}

func TestActivityLogThrottlingAndCap(t *testing.T) {
	mgr, _, repo, _, user, itemID := setupSessionTest(t)
	ctx := context.Background()
	client := auth.ClientInfo{Client: "Web", Device: "Browser", DeviceID: "dev-throttle"}

	// Spam 10 Start and 10 Stopped calls within the 30s cooldown window.
	for i := 0; i < 10; i++ {
		if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{ItemId: itemID, PositionTicks: int64(i * 10)}); err != nil {
			t.Fatalf("start #%d: %v", i, err)
		}
		if err := mgr.ReportPlaybackStopped(ctx, user, client, PlaybackStoppedRequest{ItemId: itemID, PositionTicks: int64(i * 10)}); err != nil {
			t.Fatalf("stop #%d: %v", i, err)
		}
	}

	// Only 1 VideoPlayback + 1 VideoPlaybackStopped should be written within cooldown.
	_, total, err := repo.ListActivityLogs(ctx, 0, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("expected 2 throttled activity logs (1 start + 1 stop), got %d", total)
	}

	// After cooldown elapses, new entries are allowed again.
	mgr.mu.Lock()
	mgr.activityLogCooldown = 10 * time.Millisecond
	mgr.mu.Unlock()
	time.Sleep(20 * time.Millisecond)

	if err := mgr.ReportPlaybackStart(ctx, user, client, PlaybackStartRequest{ItemId: itemID, PositionTicks: 100}); err != nil {
		t.Fatal(err)
	}
	_, total, err = repo.ListActivityLogs(ctx, 0, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("expected 3 activity logs after cooldown elapsed, got %d", total)
	}

	// Verify map capacity cap bounds memory usage even under high cardinality.
	mgr.mu.Lock()
	mgr.activityLogCooldown = time.Hour
	mgr.activityLogThrottle = make(map[activityThrottleKey]time.Time, maxActivityLogThrottleKeys)
	now := time.Now().UTC()
	for i := 0; i < maxActivityLogThrottleKeys; i++ {
		mgr.activityLogThrottle[activityThrottleKey{
			userID:    user.ID,
			itemID:    fmt.Sprintf("item-%d", i),
			eventType: "VideoPlayback",
		}] = now
	}
	mgr.mu.Unlock()

	if !mgr.shouldRecordActivityLog(user.ID, "brand-new-item", "VideoPlayback", now.Add(time.Second)) {
		t.Fatal("expected new key to be recorded after cap eviction")
	}
	mgr.mu.RLock()
	throttleLen := len(mgr.activityLogThrottle)
	mgr.mu.RUnlock()
	if throttleLen > maxActivityLogThrottleKeys {
		t.Fatalf("activityLogThrottle exceeded cap %d: got %d", maxActivityLogThrottleKeys, throttleLen)
	}
}

func TestCanUserIDAccessItemEnforcesPolicyAndDisabledState(t *testing.T) {
	mgr, _, repo, _, user, itemID := setupSessionTest(t)
	ctx := context.Background()

	var nilMgr *Manager
	if nilMgr.CanUserIDAccessItem(ctx, user.ID, itemID) {
		t.Fatal("nil Manager must return false")
	}
	if !mgr.CanUserIDAccessItem(ctx, user.ID, "") {
		t.Fatal("empty itemID should return true")
	}
	if mgr.CanUserIDAccessItem(ctx, "", itemID) || mgr.CanUserIDAccessItem(ctx, guid.New(), itemID) {
		t.Fatal("empty or missing userID must return false")
	}
	if mgr.CanUserIDAccessItem(ctx, user.ID, guid.New()) {
		t.Fatal("missing itemID must return false")
	}
	if !mgr.CanUserIDAccessItem(ctx, user.ID, itemID) {
		t.Fatal("active permitted user should access itemID")
	}

	// Restrict user's EnabledFolders so item's library is excluded -> CanUserIDAccessItem returns false even without custom checker.
	pol := user.Policy
	pol.EnableAllFolders = false
	pol.EnabledFolders = []string{guid.New()}
	if err := repo.UpdateUserPolicy(ctx, user.ID, pol); err != nil {
		t.Fatal(err)
	}
	if mgr.CanUserIDAccessItem(ctx, user.ID, itemID) {
		t.Fatal("expected CanUserIDAccessItem=false when library is excluded from EnabledFolders")
	}

	// Restore folders, then disable user -> CanUserIDAccessItem returns false.
	pol.EnableAllFolders = true
	pol.IsDisabled = true
	if err := repo.UpdateUserPolicy(ctx, user.ID, pol); err != nil {
		t.Fatal(err)
	}
	if mgr.CanUserIDAccessItem(ctx, user.ID, itemID) {
		t.Fatal("expected CanUserIDAccessItem=false for disabled user")
	}
}

func TestSessionManagerUserRepoPruningAndAdditionalUserCleanup(t *testing.T) {
	mgr, _, _, _, user, _ := setupSessionTest(t)
	ctx := context.Background()

	var nilMgr *Manager
	if nilMgr.HasUserRepo() {
		t.Fatal("nil Manager HasUserRepo must be false")
	}
	if !mgr.HasUserRepo() {
		t.Fatal("backed Manager HasUserRepo must be true")
	}
	if _, err := nilMgr.GetUserByID(ctx, user.ID); err == nil {
		t.Fatal("expected error from nil Manager GetUserByID")
	}
	// Hyphenated UUID lookup fallback
	if len(user.ID) == 32 {
		hyph := user.ID[:8] + "-" + user.ID[8:12] + "-" + user.ID[12:16] + "-" + user.ID[16:20] + "-" + user.ID[20:]
		if got, err := mgr.GetUserByID(ctx, hyph); err != nil || got == nil || got.ID != user.ID {
			t.Fatalf("expected hyphenated userID fallback to find %s, got %v err=%v", user.ID, got, err)
		}
	}

	// pruneSessionsLocked: stale TTL cleanup & maxSessions oldest eviction
	now := time.Now().UTC()
	mgr.mu.Lock()
	mgr.sessions["stale-1"] = &sessionEntry{
		info: dto.SessionInfo{Id: "stale-1", UserId: "u-stale", LastActivityDate: now.Add(-sessionStaleTTL - time.Minute)},
	}
	for i := 0; i < maxSessions+2; i++ {
		sid := fmt.Sprintf("active-%d", i)
		mgr.sessions[sid] = &sessionEntry{
			info: dto.SessionInfo{Id: sid, UserId: "u-cap", LastActivityDate: now.Add(-time.Duration(i) * time.Second)},
		}
	}
	mgr.pruneSessionsLocked(now)
	remCount := len(mgr.sessions)
	_, hasStale := mgr.sessions["stale-1"]
	mgr.mu.Unlock()
	if hasStale || remCount >= maxSessions {
		t.Fatalf("expected stale removed and sessions pruned below %d, hasStale=%v count=%d", maxSessions, hasStale, remCount)
	}

	// RemoveSessionsByUser: empty no-op, AdditionalUsers partial retention & full nil cleanup
	mgr.RemoveSessionsByUser("")
	host := mgr.TouchSession(user, auth.ClientInfo{DeviceID: "dev-host"})
	co1 := guid.New()
	co2 := guid.New()
	mgr.mu.Lock()
	mgr.sessions[host.Id].info.AdditionalUsers = []dto.SessionUserInfo{
		{UserId: co1, UserName: "co1"},
		{UserId: co2, UserName: "co2"},
	}
	mgr.mu.Unlock()

	mgr.RemoveSessionsByUser(co1)
	mgr.mu.RLock()
	afterOne := append([]dto.SessionUserInfo(nil), mgr.sessions[host.Id].info.AdditionalUsers...)
	mgr.mu.RUnlock()
	if len(afterOne) != 1 || afterOne[0].UserId != co2 {
		t.Fatalf("expected only co2 retained, got %+v", afterOne)
	}

	mgr.RemoveSessionsByUser(co2)
	mgr.mu.RLock()
	afterTwo := mgr.sessions[host.Id].info.AdditionalUsers
	mgr.mu.RUnlock()
	if afterTwo != nil {
		t.Fatalf("expected AdditionalUsers nil after removing last co-user, got %+v", afterTwo)
	}
}

