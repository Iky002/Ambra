package users

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestDeleteDevice_NonAdminSelfVsOtherUser(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()

	// Create a second device for viewer so revoking it does not kill viewer's active auth token first.
	viewerExtraAuth, err := env.authSvc.AuthenticateByName(ctx, "viewer", "viewerpw", "", auth.ClientInfo{
		Client:   "Web",
		Device:   "ViewerPhone",
		DeviceID: "dev-viewer-phone",
		Version:  "1.0",
	})
	if err != nil {
		t.Fatalf("auth viewer second device: %v", err)
	}

	// Non-admin attempting to revoke admin's device via router -> 403 Forbidden
	rec := doReq(env.router, http.MethodDelete, "/Devices?Id=dev-admin", env.viewerTok, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-admin revokes another user's device, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := env.authSvc.ValidateToken(ctx, env.adminTok); err != nil {
		t.Fatalf("admin token must remain valid after non-admin 403 attempt: %v", err)
	}

	// Non-admin revoking their own device via router -> 204 No Content and token revoked
	rec = doReq(env.router, http.MethodDelete, "/Devices?Id=dev-viewer-phone", env.viewerTok, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 when non-admin revokes own device, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := env.authSvc.ValidateToken(ctx, viewerExtraAuth.AccessToken); err == nil {
		t.Fatal("expected viewer's revoked device token to be invalid")
	}
	// Viewer's other device remains valid
	if _, err := env.authSvc.ValidateToken(ctx, env.viewerTok); err != nil {
		t.Fatalf("expected viewer's other device token to remain valid: %v", err)
	}
}

func TestDeleteDevice_MissingAuthContextAndDBError(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()

	// 1. Direct handler invocation with missing AuthContext -> 401 Unauthorized (fail closed, must NOT revoke admin device)
	reqNoAuth := httptest.NewRequest(http.MethodDelete, "/Devices?Id=dev-admin", nil)
	recNoAuth := httptest.NewRecorder()
	env.handler.DeleteDevice(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when AuthContext is missing, got %d: %s", recNoAuth.Code, recNoAuth.Body.String())
	}

	// 2. Empty non-API-key AuthContext with nil User -> 401 Unauthorized
	reqEmptyAuth := httptest.NewRequest(http.MethodDelete, "/Devices?Id=dev-admin", nil)
	reqEmptyAuth = reqEmptyAuth.WithContext(middleware.WithAuthContext(reqEmptyAuth.Context(), &middleware.AuthContext{}))
	recEmptyAuth := httptest.NewRecorder()
	env.handler.DeleteDevice(recEmptyAuth, reqEmptyAuth)
	if recEmptyAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when AuthContext has nil User and !IsAPIKey, got %d: %s", recEmptyAuth.Code, recEmptyAuth.Body.String())
	}

	// Verify admin token was NOT revoked by unauthenticated calls
	if _, err := env.authSvc.ValidateToken(ctx, env.adminTok); err != nil {
		t.Fatalf("admin token must remain valid after 401 DeleteDevice attempts: %v", err)
	}

	// 3. Non-admin DeleteDevice when SQLite writer fails -> 500 Internal Server Error (not 204)
	// Register an active session so ownership check passes via sessionMgr even after store is closed.
	env.sessionMgr.TouchSession(env.viewer, auth.ClientInfo{
		Client:   "Web",
		Device:   "ViewerDev",
		DeviceID: "dev-viewer",
		Version:  "1.0",
	})
	_ = env.store.Close()

	reqErr := httptest.NewRequest(http.MethodDelete, "/Devices?Id=dev-viewer", nil)
	reqErr = reqErr.WithContext(middleware.WithAuthContext(reqErr.Context(), &middleware.AuthContext{User: env.viewer}))
	recErr := httptest.NewRecorder()
	env.handler.DeleteDevice(recErr, reqErr)
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when non-admin DELETE FROM access_tokens fails, got %d: %s", recErr.Code, recErr.Body.String())
	}
}

func Test2FA_VerifyAndDisableRateLimiting(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_010, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// Start 2FA setup for viewer
	rec := doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", env.viewerTok, "", "203.0.113.10")
	if rec.Code != http.StatusOK {
		t.Fatalf("Setup2FA status=%d: %s", rec.Code, rec.Body.String())
	}
	var setupResp struct {
		Secret string `json:"Secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &setupResp); err != nil {
		t.Fatal(err)
	}

	// Exhaust Verify2FA rate limit with wrong codes from a non-loopback IP
	for i := 0; i < authByNameRateLimit; i++ {
		r := doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"000000"}`, "203.0.113.10")
		if r.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d: expected 400 for wrong Verify2FA code, got %d", i+1, r.Code)
		}
	}
	// Next Verify2FA attempt must be rate-limited (429)
	r := doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"000000"}`, "203.0.113.10")
	if r.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests after Verify2FA brute force, got %d", r.Code)
	}

	// Advance window and successfully enable 2FA
	now = now.Add(2 * time.Minute)
	validCode, err := auth.GenerateTOTPCode(setupResp.Secret, now)
	if err != nil {
		t.Fatal(err)
	}
	r = doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"`+validCode+`"}`, "203.0.113.10")
	if r.Code != http.StatusOK {
		t.Fatalf("expected 200 for Verify2FA after window reset, got %d: %s", r.Code, r.Body.String())
	}

	// Exhaust Disable2FA rate limit with wrong password/code from a non-loopback IP
	for i := 0; i < authByNameRateLimit; i++ {
		r := doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", env.viewerTok, `{"CurrentPw":"wrong","Code":"111111"}`, "203.0.113.11")
		if r.Code != http.StatusBadRequest {
			t.Fatalf("disable attempt %d: expected 400, got %d", i+1, r.Code)
		}
	}
	r = doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", env.viewerTok, `{"CurrentPw":"wrong"}`, "203.0.113.11")
	if r.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests after Disable2FA brute force, got %d", r.Code)
	}
}

func TestDeleteUser_CleansUp2FAAndOIDCBindings(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()

	// Seed 2FA state for viewer and another user
	other, err := env.authSvc.CreateUser(ctx, "keeper", "keeperpw", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.userRepo.SetServerConfig(ctx, user2FAKey(env.viewer.ID), `{"Secret":"ABC","Enabled":true}`); err != nil {
		t.Fatal(err)
	}
	if err := env.userRepo.SetServerConfig(ctx, user2FAKey(other.ID), `{"Secret":"DEF","Enabled":true}`); err != nil {
		t.Fatal(err)
	}

	// Seed oidc:bindings with entries for both viewer and keeper
	bindings := map[string]string{
		"sub-hash-viewer": env.viewer.ID,
		"sub-hash-keeper": other.ID,
	}
	rawBindings, _ := json.Marshal(bindings)
	if err := env.userRepo.SetServerConfig(ctx, auth.OIDCBindingsKey, string(rawBindings)); err != nil {
		t.Fatal(err)
	}

	// Admin deletes viewer
	rec := doReq(env.router, http.MethodDelete, "/Users/"+env.viewer.ID, env.adminTok, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DeleteUser status=%d: %s", rec.Code, rec.Body.String())
	}

	// viewer's 2FA config must be deleted; keeper's must remain
	if _, err := env.userRepo.GetServerConfig(ctx, user2FAKey(env.viewer.ID)); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("expected viewer 2FA config deleted (ErrNotFound), got err=%v", err)
	}
	if got, err := env.userRepo.GetServerConfig(ctx, user2FAKey(other.ID)); err != nil || got == "" {
		t.Fatalf("expected keeper 2FA config intact, got %q err=%v", got, err)
	}

	// oidc:bindings must prune viewer and keep keeper
	afterRaw, err := env.userRepo.GetServerConfig(ctx, auth.OIDCBindingsKey)
	if err != nil {
		t.Fatalf("GetServerConfig oidc:bindings: %v", err)
	}
	var afterBindings map[string]string
	if err := json.Unmarshal([]byte(afterRaw), &afterBindings); err != nil {
		t.Fatal(err)
	}
	if _, exists := afterBindings["sub-hash-viewer"]; exists {
		t.Fatalf("expected deleted user's OIDC binding pruned, got %+v", afterBindings)
	}
	if afterBindings["sub-hash-keeper"] != other.ID {
		t.Fatalf("expected keeper's OIDC binding preserved, got %+v", afterBindings)
	}
}

func makeMockJWT(payload map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	b, _ := json.Marshal(payload)
	pay := base64.RawURLEncoding.EncodeToString(b)
	return hdr + "." + pay + ".mock-signature"
}

func TestOIDCCallback_IDTokenNonceVerification(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	var idTokenToReturn string
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(auth.OIDCDiscovery{
				Issuer:                idp.URL,
				AuthorizationEndpoint: idp.URL + "/authorize",
				TokenEndpoint:         idp.URL + "/token",
				UserInfoEndpoint:      idp.URL + "/userinfo",
			})
		case "/token":
			_ = json.NewEncoder(w).Encode(auth.OIDCTokenResponse{
				AccessToken: "mock-access-token",
				TokenType:   "Bearer",
				IDToken:     idTokenToReturn,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(auth.OIDCUserInfo{
				Sub:               "sub-nonce-user",
				PreferredUsername: "nonce_user",
				Email:             "nonce@example.com",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	env.handler.SetOIDCHTTPClient(idp.Client())

	cfgBody, _ := json.Marshal(auth.OIDCConfig{
		Enabled:        true,
		ProviderName:   "MockSSO",
		Issuer:         idp.URL,
		ClientID:       "ambra-client",
		ClientSecret:   "secret",
		RedirectURL:    "http://ambra.local/api/auth/oidc/callback",
		Scopes:         "openid profile email",
		AutoCreateUser: true,
	})
	if rec := doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(cfgBody)); rec.Code != http.StatusOK {
		t.Fatalf("configure OIDC: %d %s", rec.Code, rec.Body.String())
	}

	startLogin := func() (state, nonce string, cookie *http.Cookie) {
		t.Helper()
		rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
		if rec.Code != http.StatusFound {
			t.Fatalf("OIDCLogin status=%d", rec.Code)
		}
		loc, err := url.Parse(rec.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return loc.Query().Get("state"), loc.Query().Get("nonce"), extractOIDCSessionCookie(t, rec)
	}

	// 1. Mismatched nonce in id_token -> rejected (401)
	state, _, cookie := startLogin()
	idTokenToReturn = makeMockJWT(map[string]any{"sub": "sub-nonce-user", "nonce": "wrong-nonce"})
	rec := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=c1", "", "", cookie)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for mismatched id_token nonce, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Missing nonce claim in id_token when login sent nonce -> rejected (401)
	state, _, cookie = startLogin()
	idTokenToReturn = makeMockJWT(map[string]any{"sub": "sub-nonce-user"})
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=c2", "", "", cookie)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing id_token nonce, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Malformed id_token -> rejected (401)
	state, _, cookie = startLogin()
	idTokenToReturn = "not-a-jwt"
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=c3", "", "", cookie)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for malformed id_token, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Matching nonce in id_token -> succeeds (302)
	state, nonce, cookie := startLogin()
	idTokenToReturn = makeMockJWT(map[string]any{"sub": "sub-nonce-user", "nonce": nonce})
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=c4", "", "", cookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 for matching id_token nonce, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDisable2FA_PasswordlessAccountRequiresTOTPOrRecoveryCode(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()
	now := time.Unix(1_700_100_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// Create a passwordless user (PasswordHash == "")
	u, err := env.authSvc.CreateUser(ctx, "pwless_user", "", false)
	if err != nil {
		t.Fatalf("CreateUser passwordless: %v", err)
	}
	if u.PasswordHash != "" {
		t.Fatalf("expected empty PasswordHash for passwordless user, got %q", u.PasswordHash)
	}
	sessionRes, err := env.authSvc.IssueSessionForUser(ctx, u, auth.ClientInfo{
		Client:   "Web",
		Device:   "Browser",
		DeviceID: "dev-pwless",
		Version:  "1.0",
	})
	if err != nil {
		t.Fatalf("IssueSessionForUser: %v", err)
	}
	tok := sessionRes.AccessToken

	enable2FA := func() (secret string, recoveryCodes []string) {
		t.Helper()
		setupRec := doReq(env.router, http.MethodPost, "/Users/"+u.ID+"/2FA/Setup", tok, "")
		if setupRec.Code != http.StatusOK {
			t.Fatalf("Setup2FA status=%d: %s", setupRec.Code, setupRec.Body.String())
		}
		var sResp struct {
			Secret string `json:"Secret"`
		}
		if err := json.Unmarshal(setupRec.Body.Bytes(), &sResp); err != nil {
			t.Fatal(err)
		}
		code, err := auth.GenerateTOTPCode(sResp.Secret, now)
		if err != nil {
			t.Fatal(err)
		}
		verRec := doReq(env.router, http.MethodPost, "/Users/"+u.ID+"/2FA/Verify", tok, `{"Code":"`+code+`"}`)
		if verRec.Code != http.StatusOK {
			t.Fatalf("Verify2FA status=%d: %s", verRec.Code, verRec.Body.String())
		}
		var vResp struct {
			Enabled       bool     `json:"Enabled"`
			RecoveryCodes []string `json:"RecoveryCodes"`
		}
		if err := json.Unmarshal(verRec.Body.Bytes(), &vResp); err != nil {
			t.Fatal(err)
		}
		if !vResp.Enabled || len(vResp.RecoveryCodes) == 0 {
			t.Fatalf("expected 2FA enabled with recovery codes, got %+v", vResp)
		}
		return sResp.Secret, vResp.RecoveryCodes
	}

	secret, _ := enable2FA()

	// Sending {} or {"CurrentPw":""} MUST NOT disable 2FA on a passwordless account
	for _, body := range []string{`{}`, `{"CurrentPw":""}`} {
		rec := doReq(env.router, http.MethodPost, "/Users/"+u.ID+"/2FA/Disable", tok, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Disable2FA(%s) on passwordless account: expected 400, got %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	// Verify 2FA is still enabled
	stRec := doReq(env.router, http.MethodGet, "/Users/"+u.ID+"/2FA/Status", tok, "")
	var st struct {
		Enabled bool `json:"Enabled"`
	}
	_ = json.Unmarshal(stRec.Body.Bytes(), &st)
	if !st.Enabled {
		t.Fatal("expected 2FA to remain enabled after empty Disable2FA request on passwordless user")
	}

	// Advancing to next TOTP window and supplying a valid TOTP code MUST succeed
	now = now.Add(35 * time.Second)
	totpCode, err := auth.GenerateTOTPCode(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(env.router, http.MethodPost, "/Users/"+u.ID+"/2FA/Disable", tok, `{"Code":"`+totpCode+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("Disable2FA with valid TOTP code expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Re-enable 2FA and verify a valid recovery code also disables it
	now = now.Add(35 * time.Second)
	_, recoveryCodes := enable2FA()
	rec = doReq(env.router, http.MethodPost, "/Users/"+u.ID+"/2FA/Disable", tok, `{"Code":"`+recoveryCodes[0]+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("Disable2FA with valid recovery code expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestOIDC_CookieLifetimeRefreshIssuerSnapshotAndDeferredSession(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()
	now := time.Unix(1_700_200_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(auth.OIDCDiscovery{
				Issuer:                idp.URL,
				AuthorizationEndpoint: idp.URL + "/authorize",
				TokenEndpoint:         idp.URL + "/token",
				UserInfoEndpoint:      idp.URL + "/userinfo",
			})
		case "/token":
			_ = json.NewEncoder(w).Encode(auth.OIDCTokenResponse{
				AccessToken: "idp-access-token",
				TokenType:   "Bearer",
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(auth.OIDCUserInfo{
				Sub:               "sub-deferred-1",
				PreferredUsername: "deferred_user",
				Email:             "deferred@example.com",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	env.handler.SetOIDCHTTPClient(idp.Client())

	baseCfg := auth.OIDCConfig{
		Enabled:        true,
		ProviderName:   "MockSSO",
		Issuer:         idp.URL,
		ClientID:       "ambra-client",
		ClientSecret:   "secret-1",
		RedirectURL:    "http://ambra.local/api/auth/oidc/callback",
		Scopes:         "openid profile email",
		AutoCreateUser: true,
	}
	cfgBody, _ := json.Marshal(baseCfg)
	if rec := doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(cfgBody)); rec.Code != http.StatusOK {
		t.Fatalf("configure OIDC: %d %s", rec.Code, rec.Body.String())
	}

	// 1. OIDCLogin sets session cookie with MaxAge == 600 (matching oidcStateTTL)
	loginRec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	if loginRec.Code != http.StatusFound {
		t.Fatalf("OIDCLogin status=%d", loginRec.Code)
	}
	sessCookie := extractOIDCSessionCookie(t, loginRec)
	if sessCookie.MaxAge != 600 {
		t.Fatalf("expected OIDC session cookie MaxAge=600, got %d", sessCookie.MaxAge)
	}
	loc, _ := url.Parse(loginRec.Header().Get("Location"))
	state1 := loc.Query().Get("state")

	// 2. If admin changes cfg.Issuer mid-login, OIDCCallback MUST reject the state with 400
	changedCfg := baseCfg
	changedCfg.Issuer = idp.URL + "/other-tenant"
	changedBody, _ := json.Marshal(changedCfg)
	if rec := doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(changedBody)); rec.Code != http.StatusOK {
		t.Fatalf("update OIDC issuer: %d %s", rec.Code, rec.Body.String())
	}
	cbReject := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state1)+"&code=c1", "", "", sessCookie)
	if cbReject.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when Issuer changed during OIDC login, got %d: %s", cbReject.Code, cbReject.Body.String())
	}

	// Restore original issuer
	if rec := doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(cfgBody)); rec.Code != http.StatusOK {
		t.Fatalf("restore OIDC issuer: %d", rec.Code)
	}

	countTokens := func() int {
		t.Helper()
		var n int
		if err := env.store.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM access_tokens`).Scan(&n); err != nil {
			t.Fatalf("count access_tokens: %v", err)
		}
		return n
	}
	beforeTokens := countTokens()

	// 3. OIDCCallback refreshes the session cookie and DOES NOT issue a DB access_token yet
	loginRec2 := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie2 := extractOIDCSessionCookie(t, loginRec2)
	loc2, _ := url.Parse(loginRec2.Header().Get("Location"))
	state2 := loc2.Query().Get("state")

	now = now.Add(9 * time.Minute) // still within 10m oidcStateTTL
	cbRec := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state2)+"&code=c2", "", "", sessCookie2)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("expected 302 from OIDCCallback, got %d: %s", cbRec.Code, cbRec.Body.String())
	}
	refreshedCookie := extractOIDCSessionCookie(t, cbRec)
	if refreshedCookie.Value != sessCookie2.Value || refreshedCookie.MaxAge <= 0 {
		t.Fatalf("expected refreshed session cookie with positive MaxAge on OIDCCallback, got %+v", refreshedCookie)
	}
	if afterCbTokens := countTokens(); afterCbTokens != beforeTokens {
		t.Fatalf("expected no access_token persisted before OIDCExchange (before=%d, after=%d)", beforeTokens, afterCbTokens)
	}
	abandonedCode := extractHashOIDCCode(t, cbRec.Header().Get("Location"))

	// 4. Abandoned/expired exchange code fails with 401 and leaves zero orphaned DB tokens
	now = now.Add(oidcExchangeTTL + time.Second)
	expRec := doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+abandonedCode+`"}`, refreshedCookie)
	if expRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired exchange code, got %d", expRec.Code)
	}
	if afterExpTokens := countTokens(); afterExpTokens != beforeTokens {
		t.Fatalf("expected zero orphaned access_tokens after expired exchange (before=%d, after=%d)", beforeTokens, afterExpTokens)
	}

	// 5. Completing OIDCExchange within TTL issues the DB access_token cleanly
	loginRec3 := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie3 := extractOIDCSessionCookie(t, loginRec3)
	loc3, _ := url.Parse(loginRec3.Header().Get("Location"))
	cbRec3 := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(loc3.Query().Get("state"))+"&code=c3", "", "", sessCookie3)
	if cbRec3.Code != http.StatusFound {
		t.Fatalf("callback #3 status=%d", cbRec3.Code)
	}
	refreshedCookie3 := extractOIDCSessionCookie(t, cbRec3)
	validCode := extractHashOIDCCode(t, cbRec3.Header().Get("Location"))
	exRec := doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+validCode+`"}`, refreshedCookie3)
	if exRec.Code != http.StatusOK {
		t.Fatalf("OIDCExchange status=%d: %s", exRec.Code, exRec.Body.String())
	}
	if afterExTokens := countTokens(); afterExTokens != beforeTokens+1 {
		t.Fatalf("expected 1 new access_token persisted on OIDCExchange (before=%d, after=%d)", beforeTokens, afterExTokens)
	}
}

func TestOIDC_BindingsAPIAndAutoCreateFalseFlow(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_300_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(auth.OIDCDiscovery{
				Issuer:                idp.URL,
				AuthorizationEndpoint: idp.URL + "/authorize",
				TokenEndpoint:         idp.URL + "/token",
				UserInfoEndpoint:      idp.URL + "/userinfo",
			})
		case "/token":
			_ = json.NewEncoder(w).Encode(auth.OIDCTokenResponse{AccessToken: "tok"})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(auth.OIDCUserInfo{
				Sub:               "corp-sub-viewer-42",
				PreferredUsername: "viewer_sso",
				Email:             "viewer@corp.example",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	env.handler.SetOIDCHTTPClient(idp.Client())

	cfgBody, _ := json.Marshal(auth.OIDCConfig{
		Enabled:        true,
		ProviderName:   "CorpSSO",
		Issuer:         idp.URL,
		ClientID:       "ambra-client",
		ClientSecret:   "secret",
		RedirectURL:    "http://ambra.local/api/auth/oidc/callback",
		Scopes:         "openid profile email",
		AutoCreateUser: false,
	})
	if rec := doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(cfgBody)); rec.Code != http.StatusOK {
		t.Fatalf("configure OIDC: %d %s", rec.Code, rec.Body.String())
	}

	// 1. RBAC: non-admin cannot list or create OIDC bindings
	if rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/bindings", env.viewerTok, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin GET /api/auth/oidc/bindings, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/api/auth/oidc/bindings", env.viewerTok, `{"user_id":"`+env.viewer.ID+`","subject":"corp-sub-viewer-42"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin POST /api/auth/oidc/bindings, got %d", rec.Code)
	}

	// 2. Admin links existing local viewer account to OIDC subject
	bindRec := doReq(env.router, http.MethodPost, "/api/auth/oidc/bindings", env.adminTok, `{"user_id":"`+env.viewer.ID+`","subject":"corp-sub-viewer-42"}`)
	if bindRec.Code != http.StatusOK {
		t.Fatalf("BindOIDCSubject status=%d: %s", bindRec.Code, bindRec.Body.String())
	}
	var boundEntry OIDCBindingEntry
	if err := json.Unmarshal(bindRec.Body.Bytes(), &boundEntry); err != nil {
		t.Fatal(err)
	}
	if boundEntry.UserId != env.viewer.ID || boundEntry.Username != "viewer" || boundEntry.BindingKey != auth.OIDCSubjectBindingKey(idp.URL, "corp-sub-viewer-42") {
		t.Fatalf("unexpected binding entry: %+v", boundEntry)
	}

	// 3. Binding same subject to a different existing user returns 409 Conflict
	conflictRec := doReq(env.router, http.MethodPost, "/api/auth/oidc/bindings", env.adminTok, `{"user_id":"`+env.admin.ID+`","subject":"corp-sub-viewer-42"}`)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when binding subject already owned by another user, got %d: %s", conflictRec.Code, conflictRec.Body.String())
	}

	// 4. Admin lists bindings
	listRec := doReq(env.router, http.MethodGet, "/api/auth/oidc/bindings", env.adminTok, "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("ListOIDCBindings status=%d: %s", listRec.Code, listRec.Body.String())
	}
	var list []OIDCBindingEntry
	if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].UserId != env.viewer.ID || list[0].Username != "viewer" {
		t.Fatalf("expected 1 binding for viewer, got %+v", list)
	}

	// 5. With AutoCreateUser=false, OIDC login resolves to the linked local viewer account
	runOIDCFlow := func() (cbStatus int, authRes *dto.AuthenticationResult) {
		t.Helper()
		lRec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
		if lRec.Code != http.StatusFound {
			t.Fatalf("OIDCLogin status=%d", lRec.Code)
		}
		ck := extractOIDCSessionCookie(t, lRec)
		loc, _ := url.Parse(lRec.Header().Get("Location"))
		cb := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(loc.Query().Get("state"))+"&code=auth-code", "", "", ck)
		if cb.Code != http.StatusFound {
			return cb.Code, nil
		}
		refreshed := extractOIDCSessionCookie(t, cb)
		exCode := extractHashOIDCCode(t, cb.Header().Get("Location"))
		ex := doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+exCode+`"}`, refreshed)
		if ex.Code != http.StatusOK {
			t.Fatalf("OIDCExchange status=%d: %s", ex.Code, ex.Body.String())
		}
		var res dto.AuthenticationResult
		if err := json.Unmarshal(ex.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return cb.Code, &res
	}

	cbStatus, authRes := runOIDCFlow()
	if cbStatus != http.StatusFound || authRes == nil || authRes.User.Id != env.viewer.ID {
		t.Fatalf("expected OIDC login to authenticate bound local viewer (%s), got status=%d res=%+v", env.viewer.ID, cbStatus, authRes)
	}

	// 6. Non-admin cannot unlink another user's binding
	if rec := doReq(env.router, http.MethodDelete, "/api/auth/oidc/bindings/"+env.admin.ID, env.viewerTok, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-admin unlinks another user, got %d", rec.Code)
	}

	// 7. Non-admin self-unlinks own binding -> 204; subsequent OIDC login with AutoCreateUser=false -> 403
	if rec := doReq(env.router, http.MethodDelete, "/api/auth/oidc/bindings/"+env.viewer.ID, env.viewerTok, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for self-unlink, got %d: %s", rec.Code, rec.Body.String())
	}
	cbStatus, _ = runOIDCFlow()
	if cbStatus != http.StatusForbidden {
		t.Fatalf("expected 403 after self-unlink with AutoCreateUser=false, got %d", cbStatus)
	}

	// 8. Admin re-binds and admin unlinks; second unlink returns 404
	if rec := doReq(env.router, http.MethodPost, "/api/auth/oidc/bindings", env.adminTok, `{"UserId":"`+env.viewer.ID+`","Subject":"corp-sub-viewer-42"}`); rec.Code != http.StatusOK {
		t.Fatalf("admin re-bind failed: %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodDelete, "/api/auth/oidc/bindings/"+env.viewer.ID, env.adminTok, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("admin unlink expected 204, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodDelete, "/api/auth/oidc/bindings/"+env.viewer.ID, env.adminTok, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second unlink expected 404, got %d", rec.Code)
	}
}

func TestRegisterWithInvite_EnumerationThrottlingAndConcurrentSingleUse(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()
	now := time.Unix(1_700_400_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// 1. Repeated invalid username / short password / existing username probes from a non-loopback IP get rate-limited (429)
	invRec := doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{"Label":"Throttle","MaxUses":5}`)
	if invRec.Code != http.StatusCreated {
		t.Fatalf("CreateInvite status=%d", invRec.Code)
	}
	var inv UserInvite
	if err := json.Unmarshal(invRec.Body.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}

	probeIP := "198.51.100.77"
	hit429 := false
	payloads := []string{
		`{"Username":"viewer","Password":"password123"}`, // ErrUserExists
		`{"Username":" ","Password":"password123"}`,      // invalid username
		`{"Username":"probe","Password":"123"}`,          // short password
	}
	for i := 0; i < authByNameRateLimit+5; i++ {
		body := payloads[i%len(payloads)]
		rec := doRemoteReq(env.router, http.MethodPost, "/api/invites/"+inv.Code+"/Register", "", body, probeIP)
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatal("expected RegisterWithInvite validation/enumeration probes to hit 429 Too Many Requests")
	}

	// 2. Concurrent single-use invite registrations: only 1 succeeds and losing users are rolled back cleanly
	singleRec := doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{"Label":"RaceSingle","MaxUses":1}`)
	if singleRec.Code != http.StatusCreated {
		t.Fatalf("CreateInvite single status=%d", singleRec.Code)
	}
	var singleInv UserInvite
	if err := json.Unmarshal(singleRec.Body.Bytes(), &singleInv); err != nil {
		t.Fatal(err)
	}

	const workers = 4
	codes := make([]int, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			body := fmt.Sprintf(`{"Username":"race_user_%d","Password":"Password123!"}`, idx)
			rec := doReq(env.router, http.MethodPost, "/api/invites/"+singleInv.Code+"/Register", "", body)
			codes[idx] = rec.Code
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount := 0
	var winnerIdx int
	for i, c := range codes {
		if c == http.StatusCreated {
			createdCount++
			winnerIdx = i
		} else if c != http.StatusGone && c != http.StatusNotFound {
			t.Fatalf("worker %d: expected 201, 410, or 404, got %d", i, c)
		}
	}
	if createdCount != 1 {
		t.Fatalf("expected exactly 1 registration to succeed for MaxUses=1 invite, got %d (codes=%v)", createdCount, codes)
	}
	for i := 0; i < workers; i++ {
		uname := fmt.Sprintf("race_user_%d", i)
		u, err := env.userRepo.GetUserByName(ctx, uname)
		if i == winnerIdx {
			if err != nil || u == nil {
				t.Fatalf("expected winning user %s to exist in DB, got err=%v", uname, err)
			}
		} else {
			if err == nil && u != nil {
				t.Fatalf("expected losing user %s to be rolled back from DB, but found %+v", uname, u)
			}
		}
	}
}

func TestUpdateUserPassword_RespectsInjectableClock(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_500_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	remoteIP := "203.0.113.88"
	for i := 0; i < authByNameRateLimit; i++ {
		env.handler.recordLoginFailure(remoteIP, env.viewer.ID, now)
	}
	// Because now is in 2023 while real wall-clock time is years later, returning 429 proves UpdateUserPassword uses h.now().
	rec := doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/Password", env.viewerTok, `{"CurrentPw":"viewerpw","NewPw":"NewPass123!"}`, remoteIP)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 using injectable h.now() at seeded window, got %d: %s", rec.Code, rec.Body.String())
	}

	// Advancing injectable clock past window unlocks UpdateUserPassword.
	now = now.Add(authByNameRateWindow + time.Second)
	rec = doRemoteReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/Password", env.viewerTok, `{"CurrentPw":"viewerpw","NewPw":"NewPass123!"}`, remoteIP)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 after advancing h.nowFn past window, got %d: %s", rec.Code, rec.Body.String())
	}
}

