package users

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestLoginActivitySanitizationPasswordBoundsAndPlaylistSessionRedaction(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()

	// 1. sanitizeActivityUsername strips control chars, caps at 64 runes, and maps empty to "unknown".
	if got := sanitizeActivityUsername("\r\n\t\x00   "); got != "unknown" {
		t.Fatalf("expected 'unknown' for blank/control username, got %q", got)
	}
	longName := "bad\x1b\n" + strings.Repeat("界", 80)
	clean := sanitizeActivityUsername(longName)
	if strings.ContainsAny(clean, "\x1b\n") || utf8.RuneCountInString(clean) != maxLoggedUsernameRunes {
		t.Fatalf("expected 64 clean runes, got len=%d runes=%d val=%q", len(clean), utf8.RuneCountInString(clean), clean)
	}

	// 2. shouldLogAuthFailure throttles repeat (ip, user) and caps per-IP burst.
	now := time.Now().UTC()
	if !env.handler.shouldLogAuthFailure("198.51.100.20", "u1", now) {
		t.Fatal("first failure for u1 should log")
	}
	if env.handler.shouldLogAuthFailure("198.51.100.20", "u1", now.Add(time.Second)) {
		t.Fatal("repeat failure within throttle window should be suppressed")
	}
	_ = env.handler.shouldLogAuthFailure("198.51.100.20", "u2", now)
	_ = env.handler.shouldLogAuthFailure("198.51.100.20", "u3", now)
	if env.handler.shouldLogAuthFailure("198.51.100.20", "u4", now) {
		t.Fatal("4th distinct username from same IP within window should hit burst cap")
	}

	// 3. CreateUser with IsAdministrator=true and empty password -> 400; UpdateUserPassword > MaxPasswordBytes -> 400.
	createAdminNoPw := httptest.NewRequest(http.MethodPost, "/Users/New",
		bytes.NewBufferString(`{"Name":"badadmin","Password":"","IsAdministrator":true}`))
	createAdminNoPw.Header.Set("X-Emby-Token", env.adminTok)
	createAdminNoPw.Header.Set("Content-Type", "application/json")
	recCreate := httptest.NewRecorder()
	env.router.ServeHTTP(recCreate, createAdminNoPw)
	if recCreate.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 creating passwordless admin, got %d (%s)", recCreate.Code, recCreate.Body.String())
	}

	longPwBody, _ := json.Marshal(map[string]any{
		"CurrentPw": "viewerpw",
		"NewPw":     strings.Repeat("x", auth.MaxPasswordBytes+5),
	})
	reqPw := httptest.NewRequest(http.MethodPost, "/Users/"+env.viewer.ID+"/Password", bytes.NewReader(longPwBody))
	reqPw.Header.Set("X-Emby-Token", env.viewerTok)
	reqPw.Header.Set("Content-Type", "application/json")
	recPw := httptest.NewRecorder()
	env.router.ServeHTTP(recPw, reqPw)
	if recPw.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized NewPw, got %d (%s)", recPw.Code, recPw.Body.String())
	}

	// 4. ListSessions redacts NowPlayingItem when a session plays a playlist that is no longer accessible (turned private)!
	libRepo := sqlite.NewLibraryRepo(env.store)
	env.handler.SetLibraryRepo(libRepo)

	pl, err := libRepo.CreatePlaylist(ctx, "Shared Then Revoked Playlist", "Audio", env.admin.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.userRepo.SetServerConfig(ctx, "item_visibility_"+pl.ID, `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}
	playBody, _ := json.Marshal(map[string]any{
		"ItemId":        pl.ID,
		"MediaSourceId": pl.ID,
		"PositionTicks": 1000,
	})
	reqPlay := httptest.NewRequest(http.MethodPost, "/Sessions/Playing", bytes.NewReader(playBody))
	reqPlay.Header.Set("X-Emby-Token", env.viewerTok)
	reqPlay.Header.Set("Content-Type", "application/json")
	recPlay := httptest.NewRecorder()
	env.router.ServeHTTP(recPlay, reqPlay)
	if recPlay.Code != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Playing (public playlist): %d %s", recPlay.Code, recPlay.Body.String())
	}

	// Admin flips playlist back to private -> viewer's GET /Sessions must redact NowPlayingItem & MediaSourceId!
	if err := env.userRepo.SetServerConfig(ctx, "item_visibility_"+pl.ID, `{"IsPublic":false}`); err != nil {
		t.Fatal(err)
	}

	reqList := httptest.NewRequest(http.MethodGet, "/Sessions", nil)
	reqList.Header.Set("X-Emby-Token", env.viewerTok)
	recList := httptest.NewRecorder()
	env.router.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /Sessions: %d %s", recList.Code, recList.Body.String())
	}
	var sessions []dto.SessionInfo
	if err := json.Unmarshal(recList.Body.Bytes(), &sessions); err != nil {
		t.Fatal(err)
	}
	if len(sessions) == 0 {
		t.Fatal("expected viewer session in GET /Sessions")
	}
	for _, s := range sessions {
		if s.NowPlayingItem != nil || s.PlayState.MediaSourceId != "" {
			t.Fatalf("GET /Sessions leaked revoked private playlist NowPlayingItem: %+v", s)
		}
	}
}

func TestPolicyTighteningRateBucketEvictionAndUserDeletionHook(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()

	// 1. verifyUserPassword helper branches.
	if verifyUserPassword(nil, "", "") {
		t.Fatal("nil user should return false")
	}
	if !verifyUserPassword(&sqlite.UserRecord{PasswordHash: ""}, "", emptyPasswordSHA1) {
		t.Fatal("empty password hash with emptyPasswordSHA1 should return true")
	}
	hPw, _ := auth.HashPassword("s3cr3t")
	if !verifyUserPassword(&sqlite.UserRecord{PasswordHash: hPw}, "s3cr3t", "") {
		t.Fatal("valid hashed password should return true")
	}

	// 2. hasRemovedEnabledFolder, expandNormalizedUnratedSet, hasTightenedBlockUnrated, sameNormalizedTagSet, policyRequiresWSDisconnect.
	if hasRemovedEnabledFolder(nil, []string{"lib1"}) {
		t.Fatal("empty oldFolders should return false")
	}
	if !hasRemovedEnabledFolder([]string{"", "lib-a", "lib-b"}, []string{"lib-a"}) {
		t.Fatal("removing lib-b should return true")
	}
	if hasRemovedEnabledFolder([]string{"lib-a"}, []string{"lib-a", "lib-b"}) {
		t.Fatal("adding folder without removing should return false")
	}
	if !hasTightenedBlockUnrated([]string{"movie"}, []string{"all"}) {
		t.Fatal("switching to 'all' should tighten unrated block")
	}
	if hasTightenedBlockUnrated([]string{"*"}, []string{"movie"}) {
		t.Fatal("old '*' already blocks all")
	}
	if !hasTightenedBlockUnrated(nil, []string{"music"}) {
		t.Fatal("blocking music should tighten unrated block")
	}
	if sameNormalizedTagSet([]string{"a"}, []string{"a", "b"}) || sameNormalizedTagSet([]string{"a"}, []string{"b"}) {
		t.Fatal("different tag sets should return false")
	}

	basePol := dto.UserPolicy{
		EnableAllFolders:    false,
		EnabledFolders:      []string{"lib1", "lib2"},
		EnableRemoteAccess:  true,
		EnableLiveTvAccess:  true,
		EnableMediaPlayback: true,
		AllowedTags:         []string{"family"},
	}
	narrowFolders := basePol
	narrowFolders.EnabledFolders = []string{"lib1"}
	if !policyRequiresWSDisconnect(basePol, false, narrowFolders) {
		t.Fatal("expected WS disconnect when enabled folder removed")
	}
	changedAllowed := basePol
	changedAllowed.AllowedTags = []string{"kids"}
	if !policyRequiresWSDisconnect(basePol, false, changedAllowed) {
		t.Fatal("expected WS disconnect when AllowedTags changed")
	}
	noMedia := basePol
	noMedia.EnableMediaPlayback = false
	if !policyRequiresWSDisconnect(basePol, false, noMedia) {
		t.Fatal("expected WS disconnect when EnableMediaPlayback disabled")
	}
	noLive := basePol
	noLive.EnableLiveTvAccess = false
	if !policyRequiresWSDisconnect(basePol, false, noLive) {
		t.Fatal("expected WS disconnect when EnableLiveTvAccess disabled")
	}

	// 3. Rate bucket eviction, loopback vs remote recordLoginFailure, and refundLoginAttempt.
	now := time.Now().UTC()
	buckets := map[string][]time.Time{
		"locked":   {now, now, now},
		"unlocked": {now.Add(-time.Second)},
	}
	if !evictOldestRateBucketKeyLocked(buckets, 3) || buckets["unlocked"] != nil {
		t.Fatalf("expected unlocked bucket evicted first, got %+v", buckets)
	}
	if !evictOldestRateBucketKeyLocked(buckets, 3) || len(buckets) != 0 {
		t.Fatalf("expected locked bucket evicted when no unlocked bucket remains, got %+v", buckets)
	}
	if evictOldestRateBucketKeyLocked(buckets, 3) {
		t.Fatal("expected false on empty bucket map")
	}

	env.handler.recordLoginFailure("127.0.0.1", "alice", now)
	env.handler.recordLoginFailure("203.0.113.9", "alice", now)
	env.handler.refundLoginAttempt("127.0.0.1", "alice", now)
	env.handler.refundLoginAttempt("203.0.113.9", "alice", now)

	// 4. SetOnUserDeleted callback invoked when admin deletes a user.
	var deletedUID string
	env.handler.SetOnUserDeleted(func(_ context.Context, uid string) {
		deletedUID = uid
	})
	tempUser, err := env.authSvc.CreateUser(ctx, "to_delete", "pw1234", false)
	if err != nil {
		t.Fatal(err)
	}
	delReq := httptest.NewRequest(http.MethodDelete, "/Users/"+tempUser.ID, nil)
	delReq.Header.Set("X-Emby-Token", env.adminTok)
	delRec := httptest.NewRecorder()
	env.router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent || deletedUID != tempUser.ID {
		t.Fatalf("expected 204 and onUserDeleted(%s), got code=%d deletedUID=%q", tempUser.ID, delRec.Code, deletedUID)
	}
}
