package users

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/auth"
)

func TestAuthenticateByNameAndChangePasswordReturn503AndRefundOnArgonBusy(t *testing.T) {
	env := setupUsersEnv(t)

	// 1. Saturate Argon2id slots and hit AuthenticateByName repeatedly (> rate limit) from remote IP.
	// Every busy attempt must return 503 and refund its rate-limit slot so the client is NOT locked out.
	release := auth.SaturateArgonSlotsForTest(5 * time.Millisecond)
	defer release()

	for i := 0; i < 8; i++ {
		req := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", bytes.NewBufferString(`{"Username":"viewer","Pw":"viewerpw"}`))
		req.RemoteAddr = "198.51.100.77:54321"
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d: expected 503 on ErrAuthBusy, got %d: %s", i, rec.Code, rec.Body.String())
		}
	}

	// 2. Remote-disabled user path also returns 503 and refunds attempt on ErrAuthBusy.
	noRemoteUser, err := env.authSvc.CreateUser(context.Background(), "localonly", "", false)
	if err != nil {
		t.Fatalf("CreateUser localonly: %v", err)
	}
	release()
	if err := env.authSvc.ChangePassword(context.Background(), noRemoteUser.ID, "", "localpw123", true); err != nil {
		t.Fatalf("set password for localonly: %v", err)
	}
	pol := noRemoteUser.Policy
	pol.EnableRemoteAccess = false
	if err := env.userRepo.UpdateUserPolicy(context.Background(), noRemoteUser.ID, pol); err != nil {
		t.Fatalf("UpdateUserPolicy: %v", err)
	}

	release2 := auth.SaturateArgonSlotsForTest(5 * time.Millisecond)
	defer release2()
	req := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", bytes.NewBufferString(`{"Username":"localonly","Pw":"localpw123"}`))
	req.RemoteAddr = "198.51.100.88:54321"
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("remote-disabled busy expected 503, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. ChangePassword returns 503 and refunds attempt when Argon2id is saturated.
	pwReq := httptest.NewRequest(http.MethodPost, "/Users/"+env.viewer.ID+"/Password", bytes.NewBufferString(`{"CurrentPw":"viewerpw","NewPw":"newviewerpw"}`))
	pwReq.Header.Set("X-Emby-Token", env.viewerTok)
	pwReq.RemoteAddr = "198.51.100.77:54321"
	pwRec := httptest.NewRecorder()
	env.router.ServeHTTP(pwRec, pwReq)
	if pwRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ChangePassword busy expected 503, got %d: %s", pwRec.Code, pwRec.Body.String())
	}
	release2()

	// 4. After releasing slots, viewer can immediately authenticate from the same remote IP (proving refund worked).
	okReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", bytes.NewBufferString(`{"Username":"viewer","Pw":"viewerpw"}`))
	okReq.RemoteAddr = "198.51.100.77:54321"
	okRec := httptest.NewRecorder()
	env.router.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 after Argon2 slots released (attempts refunded), got %d: %s", okRec.Code, okRec.Body.String())
	}
}

func TestDisable2FAReleasesMutexAcrossArgonAndAdminSkipsPasswordCheck(t *testing.T) {
	env := setupUsersEnv(t)

	// Enable 2FA for viewer.
	setupReq := httptest.NewRequest(http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", nil)
	setupReq.Header.Set("X-Emby-Token", env.viewerTok)
	setupRec := httptest.NewRecorder()
	env.router.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("2FA setup failed: %d %s", setupRec.Code, setupRec.Body.String())
	}
	var setupResp struct {
		Secret string `json:"Secret"`
	}
	if err := json.Unmarshal(setupRec.Body.Bytes(), &setupResp); err != nil {
		t.Fatal(err)
	}
	code, err := auth.GenerateTOTPCode(setupResp.Secret, env.handler.now())
	if err != nil {
		t.Fatal(err)
	}
	verReq := httptest.NewRequest(http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", bytes.NewBufferString(`{"Code":"`+code+`"}`))
	verReq.Header.Set("X-Emby-Token", env.viewerTok)
	verRec := httptest.NewRecorder()
	env.router.ServeHTTP(verRec, verReq)
	if verRec.Code != http.StatusOK {
		t.Fatalf("2FA verify failed: %d %s", verRec.Code, verRec.Body.String())
	}

	// 1. Self Disable2FA while Argon2id slots are saturated -> runs outside twoFAMu, returns 503 and does NOT block Get2FAStatus.
	release := auth.SaturateArgonSlotsForTest(120 * time.Millisecond)
	defer release()

	selfDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", bytes.NewBufferString(`{"CurrentPw":"viewerpw"}`))
		req.Header.Set("X-Emby-Token", env.viewerTok)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		selfDone <- rec.Code
	}()

	time.Sleep(15 * time.Millisecond)
	statusStart := time.Now()
	stReq := httptest.NewRequest(http.MethodGet, "/Users/"+env.viewer.ID+"/2FA/Status", nil)
	stReq.Header.Set("X-Emby-Token", env.viewerTok)
	stRec := httptest.NewRecorder()
	env.router.ServeHTTP(stRec, stReq)
	statusElapsed := time.Since(statusStart)
	if stRec.Code != http.StatusOK {
		t.Fatalf("Get2FAStatus expected 200, got %d", stRec.Code)
	}
	if statusElapsed >= 100*time.Millisecond {
		t.Fatalf("Get2FAStatus was blocked by Disable2FA Argon2id work (%v)", statusElapsed)
	}
	if gotCode := <-selfDone; gotCode != http.StatusServiceUnavailable {
		t.Fatalf("self Disable2FA during Argon saturation expected 503, got %d", gotCode)
	}

	// 2. Admin disabling another user's 2FA skips verifyUserPassword entirely — succeeds with 200 even while Argon2id is saturated!
	admReq := httptest.NewRequest(http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", nil)
	admReq.Header.Set("X-Emby-Token", env.adminTok)
	admRec := httptest.NewRecorder()
	env.router.ServeHTTP(admRec, admReq)
	if admRec.Code != http.StatusOK {
		t.Fatalf("admin Disable2FA should skip Argon2id and succeed with 200, got %d: %s", admRec.Code, admRec.Body.String())
	}
	release()
}

func TestOIDCCallbackReleasesMutexAcrossArgon2id(t *testing.T) {
	env := setupUsersEnv(t)

	// Configure a mock OIDC provider.
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"tok-1","token_type":"Bearer"}`))
		case "/userinfo":
			_, _ = w.Write([]byte(`{"sub":"oidc-sub-busy-1","preferred_username":"oidcbusy"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()

	env.handler.SetOIDCHTTPClient(idp.Client())
	oidcCfg := auth.OIDCConfig{
		Enabled:        true,
		ProviderName:   "MockIDP",
		Issuer:         idp.URL,
		ClientID:       "cid",
		ClientSecret:   "csec",
		RedirectURL:    "http://localhost/api/auth/oidc/callback",
		Scopes:         auth.OIDCDefaultScopes,
		AutoCreateUser: true,
	}
	if err := env.handler.saveOIDCConfig(context.Background(), oidcCfg); err != nil {
		t.Fatal(err)
	}

	now := env.handler.now()
	env.handler.storeOIDCState("st-busy-1", oidcPendingState{
		CodeVerifier:     "verifier",
		Nonce:            "nonce",
		SessionToken:     "sess-tok-1",
		Issuer:           idp.URL,
		ClientID:         "cid",
		RedirectURL:      "http://localhost/api/auth/oidc/callback",
		TokenEndpoint:    idp.URL + "/token",
		UserInfoEndpoint: idp.URL + "/userinfo",
		ExpiresAt:        now.Add(5 * time.Minute),
	}, now)

	// Saturate Argon2id slots for 120ms and verify:
	// (a) OIDCCallback does NOT hold oidcMu while waiting for Argon2id (concurrent storeOIDCState returns immediately).
	// (b) OIDCCallback returns 503 Service Unavailable on ErrAuthBusy.
	release := auth.SaturateArgonSlotsForTest(120 * time.Millisecond)
	defer release()

	cbDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/callback?state=st-busy-1&code=auth-code-1", nil)
		req.AddCookie(&http.Cookie{Name: oidcSessionCookieName, Value: "sess-tok-1"})
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		cbDone <- rec.Code
	}()

	time.Sleep(25 * time.Millisecond)
	lockStart := time.Now()
	env.handler.storeOIDCState("st-concurrent", oidcPendingState{
		SessionToken: "other",
		ExpiresAt:    now.Add(time.Minute),
	}, now)
	lockElapsed := time.Since(lockStart)
	if lockElapsed >= 90*time.Millisecond {
		t.Fatalf("oidcMu was held across Argon2id hashing in OIDCCallback (%v)", lockElapsed)
	}
	if gotCode := <-cbDone; gotCode != http.StatusServiceUnavailable {
		t.Fatalf("OIDCCallback during Argon saturation expected 503, got %d", gotCode)
	}
	release()
}
