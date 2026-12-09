package compatcore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPlayingItemsEnforceEnableMediaPlayback(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	noPlayPol := sqlite.DefaultUserPolicy(false)
	noPlayPol.EnableMediaPlayback = false
	if err := env.userRepo.UpdateUserPolicy(ctx, env.user2.ID, noPlayPol); err != nil {
		t.Fatalf("UpdateUserPolicy: %v", err)
	}
	reloaded, err := env.userRepo.GetUserByID(ctx, env.user2.ID)
	if err != nil {
		t.Fatal(err)
	}

	userAC := &middleware.AuthContext{User: reloaded, Token: "u2-tok", Client: auth.ClientInfo{DeviceID: "d-u2"}}
	adminAC := &middleware.AuthContext{User: env.admin, Token: "adm-tok", Client: auth.ClientInfo{DeviceID: "d-adm"}}

	lib, _ := env.libRepo.CreateLibrary(ctx, "Movies", "movies", []string{t.TempDir()})
	item := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Blocked Play Movie",
	}
	if err := env.libRepo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/Users/" + env.user2.ID + "/PlayingItems/" + item.ID},
		{http.MethodPost, "/Users/" + env.user2.ID + "/PlayingItems/" + item.ID + "/Progress?PositionTicks=1000"},
		{http.MethodDelete, "/Users/" + env.user2.ID + "/PlayingItems/" + item.ID},
	}

	for _, ep := range endpoints {
		// Non-admin with EnableMediaPlayback=false -> 403 Forbidden
		req := httptest.NewRequest(ep.method, ep.path, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), userAC))
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s: expected 403 when EnableMediaPlayback=false, got %d (%s)", ep.method, ep.path, rec.Code, rec.Body.String())
		}

		// Admin acting on same user -> allowed (204)
		reqAdm := httptest.NewRequest(ep.method, ep.path, nil)
		reqAdm = reqAdm.WithContext(middleware.WithAuthContext(reqAdm.Context(), adminAC))
		recAdm := httptest.NewRecorder()
		env.router.ServeHTTP(recAdm, reqAdm)
		if recAdm.Code != http.StatusNoContent {
			t.Fatalf("%s %s (admin): expected 204, got %d (%s)", ep.method, ep.path, recAdm.Code, recAdm.Body.String())
		}
	}
}

func TestAuthenticateUserByIDAtomicRateLimitReservation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	authSvc := auth.NewService(env.userRepo, env.cfg)
	env.handler.SetAuthService(authSvc)

	u, err := authSvc.CreateUser(ctx, "burst_user", "CorrectPass!1", false)
	if err != nil {
		t.Fatal(err)
	}

	fixedTime := time.Now().UTC()
	env.handler.setNowFn(func() time.Time { return fixedTime })
	t.Cleanup(func() { env.handler.setNowFn(nil) })

	ip := "198.51.100.77"
	// Pre-fill 28 of 30 allowed failures for (ip, u.ID), leaving exactly 2 slots before 429.
	for i := 0; i < authByIDRateLimit-2; i++ {
		env.handler.recordAuthByIDFailure(ip, u.ID, fixedTime)
	}

	// Launch 8 concurrent bad-password requests: atomic reservation MUST allow at most 2 to reach 401
	// and reject the remaining 6 immediately with 429 (no TOCTOU bypass across Argon2id).
	const workers = 8
	var got401, got429 atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", strings.NewReader(`{"Pw":"wrongpw"}`))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = ip + ":54321"
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusUnauthorized:
				got401.Add(1)
			case http.StatusTooManyRequests:
				got429.Add(1)
			default:
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}
	wg.Wait()
	if got401.Load() != 2 || got429.Load() != workers-2 {
		t.Fatalf("expected atomic reservation 2x401 + %dx429, got 401=%d 429=%d", workers-2, got401.Load(), got429.Load())
	}

	// Successful login from a fresh IP clears failures (does not accumulate against limit).
	freshIP := "198.51.100.78"
	for i := 0; i < 5; i++ {
		env.handler.recordAuthByIDFailure(freshIP, u.ID, fixedTime)
	}
	reqOK := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", strings.NewReader(`{"Pw":"CorrectPass!1"}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.RemoteAddr = freshIP + ":54322"
	recOK := httptest.NewRecorder()
	env.router.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid credentials, got %d (%s)", recOK.Code, recOK.Body.String())
	}
	env.handler.mu.RLock()
	remaining := len(env.handler.authByIDRates[normalizeAuthByIDRateKey(freshIP, u.ID)])
	env.handler.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected failure bucket cleared on successful authByID, got %d entries", remaining)
	}
}

func TestPolicyRequiresWSDisconnectSyncAndSessionDisconnect(t *testing.T) {
	base := sqlite.DefaultUserPolicy(false)

	// 1. EnableMediaPlayback revocation
	noPlay := base
	noPlay.EnableMediaPlayback = false
	if !policyRequiresWSDisconnect(base, false, noPlay) {
		t.Fatal("expected disconnect when EnableMediaPlayback revoked")
	}
	// 2. MaxParentalRating tightening
	pg := 5
	r := 9
	withR := base
	withR.MaxParentalRating = &r
	withPG := base
	withPG.MaxParentalRating = &pg
	if !policyRequiresWSDisconnect(base, false, withPG) {
		t.Fatal("expected disconnect when MaxParentalRating added")
	}
	if !policyRequiresWSDisconnect(withR, false, withPG) {
		t.Fatal("expected disconnect when MaxParentalRating lowered")
	}
	if policyRequiresWSDisconnect(withPG, false, withR) {
		t.Fatal("did not expect disconnect when MaxParentalRating loosened")
	}
	// 3. BlockUnratedItems tightening
	blockMov := base
	blockMov.BlockUnratedItems = []string{"Movie"}
	if !policyRequiresWSDisconnect(base, false, blockMov) {
		t.Fatal("expected disconnect when BlockUnratedItems tightened")
	}
	// 4. BlockedTags addition
	addBlocked := base
	addBlocked.BlockedTags = []string{"nsfw"}
	if !policyRequiresWSDisconnect(base, false, addBlocked) {
		t.Fatal("expected disconnect when BlockedTags added")
	}
	// 5. AllowedTags changes
	addAllowed := base
	addAllowed.AllowedTags = []string{"kids"}
	if !policyRequiresWSDisconnect(base, false, addAllowed) {
		t.Fatal("expected disconnect when AllowedTags changed")
	}
	// 6. Admin promotion
	promoted := base
	promoted.IsAdministrator = true
	if !policyRequiresWSDisconnect(base, false, promoted) {
		t.Fatal("expected disconnect when user promoted to admin")
	}

	// Verify updateUser and copyUserData call disconnectUserSessions (removing active sessions + disconnecting WS).
	env := newTestEnv(t)
	ctx := context.Background()
	authSvc := auth.NewService(env.userRepo, env.cfg)
	env.handler.SetAuthService(authSvc)
	wsSpy := &spyWSHubV0110{}
	env.handler.SetWSHub(wsSpy)
	adminAC := &middleware.AuthContext{User: env.admin, Token: "adm-tok", Client: auth.ClientInfo{DeviceID: "d-adm"}}

	// Seed active session for user2 and revoke EnableMediaPlayback via POST /Users/{Id}
	env.sessions.TouchSession(env.user2, auth.ClientInfo{DeviceID: "dev-u2-1"})
	if _, ok := env.sessions.GetSessionByUserDevice(env.user2.ID, "dev-u2-1"); !ok {
		t.Fatal("expected seeded session for user2")
	}
	reqUpd := httptest.NewRequest(http.MethodPost, "/Users/"+env.user2.ID, strings.NewReader(`{"Policy":{"EnableMediaPlayback":false,"EnableAllFolders":true,"EnableRemoteAccess":true,"EnableLiveTvAccess":true}}`))
	reqUpd.Header.Set("Content-Type", "application/json")
	reqUpd = reqUpd.WithContext(middleware.WithAuthContext(reqUpd.Context(), adminAC))
	recUpd := httptest.NewRecorder()
	env.router.ServeHTTP(recUpd, reqUpd)
	if recUpd.Code != http.StatusNoContent {
		t.Fatalf("updateUser got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	if _, ok := env.sessions.GetSessionByUserDevice(env.user2.ID, "dev-u2-1"); ok {
		t.Fatal("expected updateUser policy tightening to remove user2 active session")
	}

	// Seed another user with tightened policy (BlockedTags) and copyUserData to user2 (after resetting user2 session).
	srcUser, err := authSvc.CreateUser(ctx, "strict_src", "StrictPass!1", false)
	if err != nil {
		t.Fatal(err)
	}
	strictPol := sqlite.DefaultUserPolicy(false)
	strictPol.BlockedTags = []string{"restricted"}
	if err := env.userRepo.UpdateUserPolicy(ctx, srcUser.ID, strictPol); err != nil {
		t.Fatal(err)
	}
	env.sessions.TouchSession(env.user2, auth.ClientInfo{DeviceID: "dev-u2-2"})
	copyBody := `{"CopyFromUserId":"` + srcUser.ID + `","ToUserIds":["` + env.user2.ID + `"],"CopyOptions":["UserPolicy"]}`
	reqCopy := httptest.NewRequest(http.MethodPost, "/Users/"+srcUser.ID+"/CopyData", strings.NewReader(copyBody))
	reqCopy.Header.Set("Content-Type", "application/json")
	reqCopy = reqCopy.WithContext(middleware.WithAuthContext(reqCopy.Context(), adminAC))
	recCopy := httptest.NewRecorder()
	env.router.ServeHTTP(recCopy, reqCopy)
	if recCopy.Code != http.StatusNoContent {
		t.Fatalf("copyUserData got %d: %s", recCopy.Code, recCopy.Body.String())
	}
	if _, ok := env.sessions.GetSessionByUserDevice(env.user2.ID, "dev-u2-2"); ok {
		t.Fatal("expected copyUserData policy tightening to remove user2 active session")
	}
}
