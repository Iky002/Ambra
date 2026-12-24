package users

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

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
