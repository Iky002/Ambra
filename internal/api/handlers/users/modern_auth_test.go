package users

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
)

func TestModernAuth_TOTP2FALifecycle(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_010, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// 1. Initial status is disabled (self and admin allowed, other forbidden, missing 404)
	rec := doReq(env.router, http.MethodGet, "/Users/"+env.viewer.ID+"/2FA/Status", env.viewerTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for self 2FA status, got %d: %s", rec.Code, rec.Body.String())
	}
	var statusResp struct {
		Enabled                bool `json:"Enabled"`
		RemainingRecoveryCodes int  `json:"RemainingRecoveryCodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatal(err)
	}
	if statusResp.Enabled || statusResp.RemainingRecoveryCodes != 0 {
		t.Fatalf("unexpected initial 2FA status: %+v", statusResp)
	}

	// Admin can inspect viewer's status
	rec = doReq(env.router, http.MethodGet, "/Users/"+env.viewer.ID+"/2FA/Status", env.adminTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin checking viewer 2FA status, got %d", rec.Code)
	}
	// Viewer cannot inspect admin's status
	rec = doReq(env.router, http.MethodGet, "/Users/"+env.admin.ID+"/2FA/Status", env.viewerTok, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer checking admin 2FA status, got %d", rec.Code)
	}
	// Missing user -> 404
	rec = doReq(env.router, http.MethodGet, "/Users/00000000000000000000000000000000/2FA/Status", env.adminTok, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown user 2FA status, got %d", rec.Code)
	}

	// 2. Verify before Setup fails
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"123456"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when verifying without pending setup, got %d", rec.Code)
	}

	// Admin cannot Setup or Verify another user's 2FA (self-only)
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", env.adminTok, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for admin Setup2FA on viewer, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.adminTok, `{"Code":"123456"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for admin Verify2FA on viewer, got %d", rec.Code)
	}

	// 3. Viewer starts Setup2FA
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", env.viewerTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for Setup2FA, got %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("expected Cache-Control private, no-store, got %q", cc)
	}
	var setupResp struct {
		Secret     string `json:"Secret"`
		OtpAuthUri string `json:"OtpAuthUri"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &setupResp); err != nil {
		t.Fatal(err)
	}
	if len(setupResp.Secret) != 32 || !strings.HasPrefix(setupResp.OtpAuthUri, "otpauth://totp/") {
		t.Fatalf("unexpected Setup2FA response: %+v", setupResp)
	}

	// 4. Verify with bad JSON and wrong code
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{bad`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed Verify2FA body, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"000000"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for wrong TOTP verify code, got %d", rec.Code)
	}

	// 5. Verify with valid TOTP code
	validCode, err := auth.GenerateTOTPCode(setupResp.Secret, now)
	if err != nil {
		t.Fatal(err)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"`+validCode+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for Verify2FA, got %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("expected Cache-Control private, no-store, got %q", cc)
	}
	var verifyResp struct {
		Enabled       bool     `json:"Enabled"`
		RecoveryCodes []string `json:"RecoveryCodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &verifyResp); err != nil {
		t.Fatal(err)
	}
	if !verifyResp.Enabled || len(verifyResp.RecoveryCodes) != 8 {
		t.Fatalf("unexpected Verify2FA response: %+v", verifyResp)
	}

	// 5b. Setup2FA while already enabled returns 409 Conflict (prevents secret overwrite)
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", env.viewerTok, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for Setup2FA when already enabled, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Login without TotpCode -> 401 with X-Ambra-Requires-2FA: true
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when 2FA code missing, got %d", rec.Code)
	}
	if rec.Header().Get("X-Ambra-Requires-2FA") != "true" {
		t.Fatalf("expected X-Ambra-Requires-2FA: true header, got %q", rec.Header().Get("X-Ambra-Requires-2FA"))
	}

	// 7. Login with invalid TotpCode -> 401
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw","TotpCode":"999999"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong TotpCode, got %d", rec.Code)
	}

	// 7b. Replaying the enrollment TOTP code in the same time step fails (replay protection)
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw","TotpCode":"`+validCode+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when replaying enrollment TOTP code, got %d", rec.Code)
	}

	// 8. Advance 30s and login with fresh valid TOTP code -> 200, then replay fails -> 401
	now = now.Add(30 * time.Second)
	loginCode, err := auth.GenerateTOTPCode(setupResp.Secret, now)
	if err != nil {
		t.Fatal(err)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw","TotpCode":"`+loginCode+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid TotpCode login, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw","TotpCode":"`+loginCode+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when replaying already-used TOTP code, got %d", rec.Code)
	}

	// 8b. Verify exported Verify2FAForLogin sentinel errors directly
	ctx := context.Background()
	if err := env.handler.Verify2FAForLogin(ctx, env.viewer.ID, ""); err != auth.Err2FARequired {
		t.Fatalf("expected Err2FARequired, got %v", err)
	}
	if err := env.handler.Verify2FAForLogin(ctx, env.viewer.ID, loginCode); err != auth.ErrInvalid2FACode {
		t.Fatalf("expected ErrInvalid2FACode for replayed code, got %v", err)
	}
	now = now.Add(30 * time.Second)
	nextLoginCode, _ := auth.GenerateTOTPCode(setupResp.Secret, now)
	if err := env.handler.Verify2FAForLogin(ctx, env.viewer.ID, nextLoginCode); err != nil {
		t.Fatalf("expected nil for fresh Verify2FAForLogin, got %v", err)
	}
	if err := env.handler.Verify2FAForLogin(ctx, env.admin.ID, ""); err != nil {
		t.Fatalf("expected nil for user without 2FA enabled, got %v", err)
	}

	// 9. Login with one-time recovery code -> 200, decrements remaining count, cannot reuse
	recoveryCode := verifyResp.RecoveryCodes[0]
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw","TotpCode":"`+recoveryCode+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid recovery code login, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doReq(env.router, http.MethodGet, "/Users/"+env.viewer.ID+"/2FA/Status", env.viewerTok, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &statusResp)
	if !statusResp.Enabled || statusResp.RemainingRecoveryCodes != 7 {
		t.Fatalf("expected 7 remaining recovery codes, got %+v", statusResp)
	}
	// Reusing the same recovery code fails
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw","TotpCode":"`+recoveryCode+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when reusing consumed recovery code, got %d", rec.Code)
	}

	// 10. Disable2FA: forbidden for another non-admin, bad JSON, wrong CurrentPw (400 not 401), then valid CurrentPw
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/2FA/Disable", env.viewerTok, `{"CurrentPw":"adminpw"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer disabling admin 2FA, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", env.viewerTok, `{bad`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed Disable2FA body, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", env.viewerTok, `{"CurrentPw":"wrongpw"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for wrong CurrentPw on Disable2FA, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", env.viewerTok, `{"CurrentPw":"viewerpw"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for self Disable2FA, got %d: %s", rec.Code, rec.Body.String())
	}

	// Login without TotpCode succeeds again
	rec = doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after disabling 2FA, got %d", rec.Code)
	}

	// 11. Re-enable and have Admin disable without CurrentPw
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", env.viewerTok, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &setupResp)
	validCode, _ = auth.GenerateTOTPCode(setupResp.Secret, now)
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"`+validCode+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 re-enabling 2FA, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", env.adminTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin Disable2FA, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doReq(env.router, http.MethodPost, "/Users/00000000000000000000000000000000/2FA/Disable", env.adminTok, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for admin Disable2FA on unknown user, got %d", rec.Code)
	}
}

func TestModernAuth_UserInviteLinks(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// Non-admin blocked on admin invite routes
	rec := doReq(env.router, http.MethodGet, "/api/admin/invites", env.viewerTok, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer listing invites, got %d", rec.Code)
	}

	// Initial list is empty
	rec = doReq(env.router, http.MethodGet, "/api/admin/invites", env.adminTok, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("expected 200 [], got %d: %s", rec.Code, rec.Body.String())
	}

	// Bad JSON on create
	rec = doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{bad`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed invite body, got %d", rec.Code)
	}

	// Create invite with specific folders & clamping check
	rec = doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{
		"Label": "Family Invite",
		"ExpiresInHours": 9999,
		"MaxUses": 500,
		"EnableAllFolders": false,
		"EnabledFolders": ["lib-movies", "lib-shows"],
		"EnableRemoteAccess": false
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating invite, got %d: %s", rec.Code, rec.Body.String())
	}
	var inv UserInvite
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}
	if inv.Code == "" || inv.MaxUses != maxInviteMaxUses || inv.ExpiresAt != now.Add(maxInviteHours*time.Hour).Unix() {
		t.Fatalf("unexpected created invite: %+v", inv)
	}
	if inv.EnableAllFolders || len(inv.EnabledFolders) != 2 || inv.EnableRemoteAccess {
		t.Fatalf("unexpected invite permissions: %+v", inv)
	}

	// Create single-use default invite
	rec = doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{"Label":"Single Use"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating single-use invite, got %d", rec.Code)
	}
	var singleInv UserInvite
	_ = json.Unmarshal(rec.Body.Bytes(), &singleInv)
	if singleInv.MaxUses != 1 || singleInv.ExpiresAt != now.Add(defaultInviteHours*time.Hour).Unix() || !singleInv.EnableAllFolders || !singleInv.EnableRemoteAccess {
		t.Fatalf("unexpected default invite: %+v", singleInv)
	}

	// Public GET /api/invites/{Code}
	rec = doReq(env.router, http.MethodGet, "/api/invites/"+inv.Code, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid invite info, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("expected Cache-Control private, no-store")
	}
	var infoResp struct {
		Valid         bool   `json:"Valid"`
		Label         string `json:"Label"`
		ExpiresAt     int64  `json:"ExpiresAt"`
		RemainingUses int    `json:"RemainingUses"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &infoResp)
	if !infoResp.Valid || infoResp.Label != "Family Invite" || infoResp.RemainingUses != 100 {
		t.Fatalf("unexpected invite info: %+v", infoResp)
	}

	// Missing invite -> 404
	rec = doReq(env.router, http.MethodGet, "/api/invites/does-not-exist", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown invite, got %d", rec.Code)
	}

	// Register validation errors
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+inv.Code+"/Register", "", `{bad`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed register JSON, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+inv.Code+"/Register", "", `{"Username":" ","Password":"longenough"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty username, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+inv.Code+"/Register", "", `{"Username":"newbie","Password":"123"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short password, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+inv.Code+"/Register", "", `{"Username":"newbie","Password":"`+strings.Repeat("a", auth.MaxPasswordBytes+1)+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for too-long password, got %d", rec.Code)
	}

	// Duplicate username returns 409 and does NOT consume the single-use invite
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+singleInv.Code+"/Register", "", `{"Username":"viewer","Password":"password123"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate username, got %d", rec.Code)
	}

	// Valid registration on single-use invite -> 201 Created
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+singleInv.Code+"/Register", "", `{"Username":"invited_one","Password":"password123"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for invite registration, got %d: %s", rec.Code, rec.Body.String())
	}
	var createdUser dto.UserDto
	_ = json.Unmarshal(rec.Body.Bytes(), &createdUser)
	if createdUser.Name != "invited_one" || createdUser.Policy.IsAdministrator || !createdUser.Policy.EnableAllFolders || !createdUser.Policy.EnableRemoteAccess {
		t.Fatalf("unexpected registered user: %+v", createdUser)
	}
	if createdUser.Policy.EnableVideoPlaybackTranscoding || createdUser.Policy.EnableAudioPlaybackTranscoding ||
		createdUser.Policy.EnableSyncTranscoding || createdUser.Policy.EnableContentDownloading {
		t.Fatalf("expected all 4 transcode/download permissions false by default for invited user, got %+v", createdUser.Policy)
	}

	// Exhausted single-use invite now returns 404 on both GET and Register
	rec = doReq(env.router, http.MethodGet, "/api/invites/"+singleInv.Code, "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for exhausted invite info, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+singleInv.Code+"/Register", "", `{"Username":"invited_two","Password":"password123"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for exhausted invite register, got %d", rec.Code)
	}

	// Register on restricted-folder invite applies folder & remote access policy
	rec = doReq(env.router, http.MethodPost, "/api/invites/"+inv.Code+"/Register", "", `{"Username":"family_member","Password":"password123"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for restricted invite registration, got %d: %s", rec.Code, rec.Body.String())
	}
	var famUser dto.UserDto
	_ = json.Unmarshal(rec.Body.Bytes(), &famUser)
	if famUser.Policy.IsAdministrator || famUser.Policy.EnableAllFolders || famUser.Policy.EnableRemoteAccess || len(famUser.Policy.EnabledFolders) != 2 {
		t.Fatalf("expected restricted invite policy applied, got %+v", famUser.Policy)
	}

	// Admin delete invite
	rec = doReq(env.router, http.MethodDelete, "/api/admin/invites/"+inv.Code, env.adminTok, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting invite, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodDelete, "/api/admin/invites/"+inv.Code, env.adminTok, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting already-deleted invite, got %d", rec.Code)
	}
}

func TestModernAuth_OIDCFullFlow(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// Mock OIDC Identity Provider
	currentClaimUser := "viewer"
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
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if r.FormValue("code") == "" || r.FormValue("code_verifier") == "" {
				http.Error(w, "missing params", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(auth.OIDCTokenResponse{
				AccessToken: "mock-access-token",
				TokenType:   "Bearer",
			})
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer mock-access-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(auth.OIDCUserInfo{
				Sub:               "sub-" + currentClaimUser,
				PreferredUsername: currentClaimUser,
				Email:             currentClaimUser + "@example.com",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idp.Close()
	env.handler.SetOIDCHTTPClient(idp.Client())

	// 1. Default status is disabled
	rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/status", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for OIDC status, got %d", rec.Code)
	}
	var statusResp struct {
		Enabled      bool   `json:"Enabled"`
		ProviderName string `json:"ProviderName"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &statusResp)
	if statusResp.Enabled {
		t.Fatalf("expected OIDC disabled by default, got %+v", statusResp)
	}

	// Login while disabled -> 404
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for OIDC login when disabled, got %d", rec.Code)
	}

	// Non-admin cannot view/update OIDC config
	rec = doReq(env.router, http.MethodGet, "/api/admin/auth/oidc", env.viewerTok, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer GET OIDC config, got %d", rec.Code)
	}

	// Admin GET default config
	rec = doReq(env.router, http.MethodGet, "/api/admin/auth/oidc", env.adminTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin GET OIDC config, got %d", rec.Code)
	}

	// Admin POST invalid JSON and invalid URL
	rec = doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, `{bad`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed OIDC config, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, `{"Enabled":true,"Issuer":"ftp://bad"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid OIDC Issuer, got %d", rec.Code)
	}

	// Admin enables OIDC with mock IdP
	cfgBody, _ := json.Marshal(auth.OIDCConfig{
		Enabled:        true,
		ProviderName:   "MockSSO",
		Issuer:         idp.URL,
		ClientID:       "ambra-client",
		ClientSecret:   "my-secret-value",
		RedirectURL:    "http://ambra.local/api/auth/oidc/callback",
		Scopes:         "openid profile email",
		AutoCreateUser: false,
	})
	rec = doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(cfgBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 updating OIDC config, got %d: %s", rec.Code, rec.Body.String())
	}
	var maskedCfg auth.OIDCConfig
	_ = json.Unmarshal(rec.Body.Bytes(), &maskedCfg)
	if maskedCfg.ClientSecret != auth.OIDCMaskedSecret {
		t.Fatalf("expected masked ClientSecret, got %q", maskedCfg.ClientSecret)
	}

	// Preserving secret on re-save with "********"
	rec = doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(mustMarshal(t, maskedCfg)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 re-saving OIDC config with masked secret, got %d", rec.Code)
	}
	loadedCfg, _ := env.handler.loadOIDCConfig(context.Background())
	if loadedCfg.ClientSecret != "my-secret-value" {
		t.Fatalf("expected underlying ClientSecret preserved, got %q", loadedCfg.ClientSecret)
	}

	// Public status now enabled
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/status", "", "")
	_ = json.Unmarshal(rec.Body.Bytes(), &statusResp)
	if !statusResp.Enabled || statusResp.ProviderName != "MockSSO" {
		t.Fatalf("unexpected OIDC status: %+v", statusResp)
	}

	// 2. OIDCLogin redirects 302 to mock IdP with state, PKCE challenge, and CSRF session cookie
	loginReq := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/login", nil)
	loginReq.RemoteAddr = "127.0.0.1:1234"
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	env.router.ServeHTTP(rec, loginReq)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 from OIDCLogin, got %d: %s", rec.Code, rec.Body.String())
	}
	sessCookie := extractOIDCSessionCookie(t, rec)
	if !sessCookie.HttpOnly || !sessCookie.Secure || sessCookie.SameSite != http.SameSiteLaxMode || sessCookie.Path != "/" || sessCookie.MaxAge != oidcSessionCookieMax {
		t.Fatalf("unexpected OIDC session cookie attributes: %+v", sessCookie)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	if state == "" || loc.Query().Get("code_challenge") == "" || loc.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("missing PKCE/state params in redirect URL: %s", loc.String())
	}

	// 3. Callback error paths & CSRF protection
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/callback?error=access_denied", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on IdP error callback, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/callback", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on missing state/code, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/callback?state=invalid&code=abc", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown state, got %d", rec.Code)
	}
	// Missing or mismatched CSRF cookie must be rejected without consuming the victim's valid state
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-1", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on OIDCCallback without session cookie, got %d", rec.Code)
	}
	wrongCookie := &http.Cookie{Name: oidcSessionCookieName, Value: "wrong-token"}
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-1", "", "", wrongCookie)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on OIDCCallback with wrong session cookie, got %d", rec.Code)
	}

	// 4. Account takeover prevention: OIDC user claiming preferred_username="viewer" MUST NOT auto-link to pre-existing local "viewer"
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-1", "", "", sessCookie)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when unbound OIDC subject matches local username and AutoCreateUser=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// Replaying the same state fails
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-1", "", "", sessCookie)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on replayed state, got %d", rec.Code)
	}

	// 5. Enable AutoCreateUser=true -> creates a NEW non-admin user even when preferred_username="viewer" is taken,
	// persists immutable (issuer, sub) -> user_id binding, and redirects to HashRouter URL /web/#/login?oidc_code=...
	maskedCfg.AutoCreateUser = true
	rec = doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(mustMarshal(t, maskedCfg)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 enabling AutoCreateUser, got %d", rec.Code)
	}

	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie = extractOIDCSessionCookie(t, rec)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	state = loc.Query().Get("state")
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-2", "", "", sessCookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 for auto-created OIDC user, got %d: %s", rec.Code, rec.Body.String())
	}
	oidcCode := extractHashOIDCCode(t, rec.Header().Get("Location"))

	// Exchange without cookie or with wrong cookie fails with 401
	rec = doReq(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+oidcCode+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on OIDCExchange without session cookie, got %d", rec.Code)
	}
	rec = doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+oidcCode+`"}`, wrongCookie)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on OIDCExchange with wrong session cookie, got %d", rec.Code)
	}

	// Exchange with valid cookie succeeds and clears the cookie (MaxAge: -1)
	rec = doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+oidcCode+`"}`, sessCookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from OIDCExchange, got %d: %s", rec.Code, rec.Body.String())
	}
	cleared := extractOIDCSessionCookie(t, rec)
	if cleared.MaxAge != -1 {
		t.Fatalf("expected OIDC session cookie cleared (MaxAge -1), got %d", cleared.MaxAge)
	}
	var authRes dto.AuthenticationResult
	if err := json.Unmarshal(rec.Body.Bytes(), &authRes); err != nil {
		t.Fatal(err)
	}
	if authRes.AccessToken == "" || authRes.User.Id == env.viewer.ID || authRes.User.Policy.IsAdministrator {
		t.Fatalf("expected newly created non-admin user distinct from local viewer, got %+v", authRes.User)
	}
	if authRes.User.Policy.EnableVideoPlaybackTranscoding || authRes.User.Policy.EnableAudioPlaybackTranscoding ||
		authRes.User.Policy.EnableSyncTranscoding || authRes.User.Policy.EnableContentDownloading {
		t.Fatalf("expected all 4 transcode/download permissions false by default for OIDC user, got %+v", authRes.User.Policy)
	}
	boundUserID := authRes.User.Id

	// Replaying the same oidc_code fails with 401
	rec = doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+oidcCode+`"}`, sessCookie)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed oidc_code, got %d", rec.Code)
	}
	// Bad JSON on exchange
	rec = doReq(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{bad`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on malformed exchange JSON, got %d", rec.Code)
	}

	// 6. Subsequent OIDC login with same (issuer, sub) resolves the exact same bound user even if AutoCreateUser=false
	maskedCfg.AutoCreateUser = false
	rec = doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(mustMarshal(t, maskedCfg)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 disabling AutoCreateUser, got %d", rec.Code)
	}
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie = extractOIDCSessionCookie(t, rec)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	state = loc.Query().Get("state")
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-3", "", "", sessCookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 for previously bound OIDC subject, got %d: %s", rec.Code, rec.Body.String())
	}
	oidcCode = extractHashOIDCCode(t, rec.Header().Get("Location"))
	rec = doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+oidcCode+`"}`, sessCookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 exchanging bound user code, got %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &authRes)
	if authRes.User.Id != boundUserID {
		t.Fatalf("expected bound user ID %s, got %s", boundUserID, authRes.User.Id)
	}

	// 7. Unknown user with AutoCreateUser=false -> 403
	currentClaimUser = "brand_new_sso_user"
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie = extractOIDCSessionCookie(t, rec)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	state = loc.Query().Get("state")
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-4", "", "", sessCookie)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when AutoCreateUser is false, got %d: %s", rec.Code, rec.Body.String())
	}

	// 8. Suffix fallback when all candidate usernames are already taken
	maskedCfg.AutoCreateUser = true
	_ = doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, string(mustMarshal(t, maskedCfg)))
	_, _ = env.authSvc.CreateUser(context.Background(), "taken_user", "pw123456", false)
	_, _ = env.authSvc.CreateUser(context.Background(), "taken_user@example.com", "pw123456", false)
	_, _ = env.authSvc.CreateUser(context.Background(), "sub-taken_user", "pw123456", false)
	currentClaimUser = "taken_user"
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie = extractOIDCSessionCookie(t, rec)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	state = loc.Query().Get("state")
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-5", "", "", sessCookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 with suffixed username, got %d: %s", rec.Code, rec.Body.String())
	}
	oidcCode = extractHashOIDCCode(t, rec.Header().Get("Location"))
	rec = doReqWithCookie(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"`+oidcCode+`"}`, sessCookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 exchanging suffixed user code, got %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &authRes)
	if !strings.HasPrefix(authRes.User.Name, "taken_user_") {
		t.Fatalf("expected suffixed username taken_user_<suffix>, got %q", authRes.User.Name)
	}

	// 9. Disabled bound user rejected on callback
	boundUser, err := env.userRepo.GetUserByID(context.Background(), boundUserID)
	if err != nil {
		t.Fatal(err)
	}
	pol := boundUser.Policy
	pol.IsDisabled = true
	if err := env.userRepo.UpdateUserPolicy(context.Background(), boundUser.ID, pol); err != nil {
		t.Fatal(err)
	}
	currentClaimUser = "viewer"
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie = extractOIDCSessionCookie(t, rec)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	state = loc.Query().Get("state")
	rec = doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=auth-code-6", "", "", sessCookie)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled OIDC user, got %d", rec.Code)
	}
}

func doReqWithCookie(r http.Handler, method, path, token, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func extractOIDCSessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == oidcSessionCookieName {
			return c
		}
	}
	t.Fatalf("missing %s cookie in response", oidcSessionCookieName)
	return nil
}

func extractHashOIDCCode(t *testing.T, loc string) string {
	t.Helper()
	const prefix = "/web/#/login?oidc_code="
	if !strings.HasPrefix(loc, prefix) || strings.Contains(loc, "AccessToken") {
		t.Fatalf("unexpected HashRouter callback redirect URL: %s", loc)
	}
	code, err := url.QueryUnescape(strings.TrimPrefix(loc, prefix))
	if err != nil || code == "" {
		t.Fatalf("failed to parse oidc_code from %s: %v", loc, err)
	}
	return code
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func doRemoteReq(r http.Handler, method, path, token, body, remoteIP string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = remoteIP + ":12345"
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestModernAuth_EdgeCasesAndEviction(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }
	ctx := context.Background()

	// 1. Default OIDC HTTP client (non-nil, shared singleton) when no test client is injected
	c1 := env.handler.getOIDCHTTPClient()
	c2 := env.handler.getOIDCHTTPClient()
	if c1 == nil || c1 != c2 {
		t.Fatalf("expected shared non-nil default OIDC HTTP client, got %p vs %p", c1, c2)
	}

	// 2. Corrupt JSON in server_config: 2FA fails closed (500), invites & OIDC config degrade cleanly
	_ = env.userRepo.SetServerConfig(ctx, user2FAKey(env.viewer.ID), "{corrupt")
	_ = env.userRepo.SetServerConfig(ctx, invitesConfigKey, "{corrupt")
	_ = env.userRepo.SetServerConfig(ctx, auth.OIDCConfigKey, "{corrupt")
	if rec := doReq(env.router, http.MethodGet, "/Users/"+env.viewer.ID+"/2FA/Status", env.viewerTok, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 (fail closed) on corrupt 2FA JSON, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"viewer","Pw":"viewerpw"}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 (fail closed) on login with corrupt 2FA JSON, got %d", rec.Code)
	}
	// Reset corrupt 2FA JSON for rest of test
	_ = env.userRepo.SetServerConfig(ctx, user2FAKey(env.viewer.ID), "")
	if rec := doReq(env.router, http.MethodGet, "/api/admin/invites", env.adminTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on corrupt invites JSON, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/status", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on corrupt OIDC JSON, got %d", rec.Code)
	}
	// OIDC config with blank scopes/provider name restores defaults
	_ = env.userRepo.SetServerConfig(ctx, auth.OIDCConfigKey, `{"Enabled":false}`)
	if cfg, err := env.handler.loadOIDCConfig(ctx); err != nil || cfg.Scopes != auth.OIDCDefaultScopes || cfg.ProviderName != "SSO" {
		t.Fatalf("expected default OIDC scopes/provider, got %+v err=%v", cfg, err)
	}

	// 3. API key caller on 2FA endpoints (allowed for Status/Disable as admin, forbidden for Setup/Verify)
	apiKey, err := env.authSvc.CreateAPIKey(ctx, "ci-bot")
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", apiKey.Token, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for API key Setup2FA, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", apiKey.Token, `{"Code":"123456"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for API key Verify2FA, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/api/admin/invites", apiKey.Token, `{"EnabledFolders":["lib-1"]}`); rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for API key CreateInvite, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Max active invites cap (200) and pruning of expired invites
	many := make([]UserInvite, 0, maxActiveInvites+1)
	for i := 0; i < maxActiveInvites; i++ {
		many = append(many, UserInvite{
			Code:      "code-" + string(rune('a'+i%26)) + "-" + time.Unix(int64(i), 0).UTC().Format("150405"),
			ExpiresAt: now.Add(time.Hour).Unix(),
			MaxUses:   1,
		})
	}
	_ = env.handler.saveInvitesLocked(ctx, many)
	if rec := doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{"Label":"overflow"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when 200 active invites reached, got %d", rec.Code)
	}
	// Expire one invite so next creation prunes it and succeeds
	many[0].ExpiresAt = now.Add(-time.Minute).Unix()
	_ = env.handler.saveInvitesLocked(ctx, many)
	if rec := doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{"Label":"fits"}`); rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 after pruning expired invite, got %d", rec.Code)
	}
	// Empty invite code lookup returns -1
	if idx := findInviteIndex(many, "   "); idx != -1 {
		t.Fatalf("expected -1 for blank invite code, got %d", idx)
	}

	// 5. OIDC state and exchange code TTL expiration + bounded eviction (>500)
	if _, ok := env.handler.consumeOIDCState("", "tok", now); ok {
		t.Fatal("expected false for empty OIDC state")
	}
	if _, ok := env.handler.consumeOIDCExchangeCode("", "tok", now); ok {
		t.Fatal("expected false for empty OIDC exchange code")
	}
	env.handler.storeOIDCState("expired-st", oidcPendingState{SessionToken: "tok", ExpiresAt: now.Add(-time.Second)}, now)
	if _, ok := env.handler.consumeOIDCState("expired-st", "tok", now); ok {
		t.Fatal("expected expired OIDC state to be rejected")
	}
	env.handler.storeOIDCExchangeCode("expired-code", "tok", env.viewer.ID, auth.ClientInfo{}, now.Add(-2*oidcExchangeTTL))
	if _, ok := env.handler.consumeOIDCExchangeCode("expired-code", "tok", now); ok {
		t.Fatal("expected expired OIDC exchange code to be rejected")
	}
	for i := 0; i <= oidcMaxStates+2; i++ {
		env.handler.storeOIDCState(
			"st-"+string(rune('a'+i%26))+"-"+time.Unix(int64(i), 0).UTC().Format("150405"),
			oidcPendingState{SessionToken: "tok", ExpiresAt: now.Add(time.Duration(i+1) * time.Second)},
			now,
		)
	}
	if len(env.handler.oidcStates) > oidcMaxStates {
		t.Fatalf("expected oidcStates bounded to %d, got %d", oidcMaxStates, len(env.handler.oidcStates))
	}
	for i := 0; i <= oidcMaxExchange+2; i++ {
		env.handler.storeOIDCExchangeCode(
			"ex-"+string(rune('a'+i%26))+"-"+time.Unix(int64(i), 0).UTC().Format("150405"),
			"tok",
			env.viewer.ID,
			auth.ClientInfo{},
			now.Add(time.Duration(i)*time.Millisecond),
		)
	}
	if len(env.handler.oidcCodes) > oidcMaxExchange {
		t.Fatalf("expected oidcCodes bounded to %d, got %d", oidcMaxExchange, len(env.handler.oidcCodes))
	}

	// 6. Remote access disabled blocks public invite & OIDC endpoints
	disableRemote := false
	enableRemote := true
	env.handler.cfg.Update(func(c *config.Config) { c.EnableRemoteAccessGlobal = &disableRemote })
	remoteIP := "203.0.113.10"
	if rec := doRemoteReq(env.router, http.MethodGet, "/api/invites/any", "", "", remoteIP); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote GetInviteInfo when global remote access disabled, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodPost, "/api/invites/any/Register", "", `{}`, remoteIP); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote RegisterWithInvite when global remote access disabled, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "", remoteIP); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote OIDCLogin when global remote access disabled, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodGet, "/api/auth/oidc/callback?state=s&code=c", "", "", remoteIP); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote OIDCCallback when global remote access disabled, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"x"}`, remoteIP); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote OIDCExchange when global remote access disabled, got %d", rec.Code)
	}
	env.handler.cfg.Update(func(c *config.Config) { c.EnableRemoteAccessGlobal = &enableRemote })

	// 7. Rate limiting on public invite & OIDC login/callback/exchange endpoints
	rlIP := "198.51.100.77"
	for i := 0; i < authByNameIPRateLimit; i++ {
		env.handler.recordLoginFailure(rlIP, "", now)
	}
	if rec := doRemoteReq(env.router, http.MethodGet, "/api/invites/any", "", "", rlIP); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for rate-limited GetInviteInfo, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodPost, "/api/invites/any/Register", "", `{"Username":"u","Password":"password123"}`, rlIP); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for rate-limited RegisterWithInvite, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "", rlIP); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for rate-limited OIDCLogin, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodGet, "/api/auth/oidc/callback?state=s&code=c", "", "", rlIP); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for rate-limited OIDCCallback, got %d", rec.Code)
	}
	if rec := doRemoteReq(env.router, http.MethodPost, "/api/auth/oidc/exchange", "", `{"Code":"x"}`, rlIP); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for rate-limited OIDCExchange, got %d", rec.Code)
	}

	// 8. OIDC upstream error branches (discovery fail, token fail, missing userinfo_endpoint, userinfo fail, empty claims, remote-access user policy)
	mode := "discovery_fail"
	var badIdP *httptest.Server
	badIdP = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			if mode == "discovery_fail" {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			ui := badIdP.URL + "/userinfo"
			if mode == "no_userinfo_ep" {
				ui = ""
			}
			_ = json.NewEncoder(w).Encode(auth.OIDCDiscovery{
				Issuer:                badIdP.URL,
				AuthorizationEndpoint: badIdP.URL + "/authorize",
				TokenEndpoint:         badIdP.URL + "/token",
				UserInfoEndpoint:      ui,
			})
		case "/token":
			if mode == "token_fail" {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(auth.OIDCTokenResponse{AccessToken: "tok"})
		case "/userinfo":
			if mode == "userinfo_fail" {
				http.Error(w, "bad", http.StatusInternalServerError)
				return
			}
			if mode == "empty_claims" {
				_ = json.NewEncoder(w).Encode(auth.OIDCUserInfo{})
				return
			}
			_ = json.NewEncoder(w).Encode(auth.OIDCUserInfo{Sub: "sub-viewer", PreferredUsername: "viewer"})
		}
	}))
	defer badIdP.Close()
	env.handler.SetOIDCHTTPClient(badIdP.Client())

	_ = env.handler.saveOIDCConfig(ctx, auth.OIDCConfig{
		Enabled:      true,
		ProviderName: "BadIdP",
		Issuer:       badIdP.URL,
		ClientID:     "cid",
		RedirectURL:  "http://ambra.local/api/auth/oidc/callback",
		Scopes:       auth.OIDCDefaultScopes,
	})

	auth.ClearOIDCDiscoveryCache()
	if rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on discovery failure, got %d", rec.Code)
	}

	for _, tc := range []string{"token_fail", "no_userinfo_ep", "userinfo_fail", "empty_claims"} {
		mode = tc
		auth.ClearOIDCDiscoveryCache()
		rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
		if rec.Code != http.StatusFound {
			t.Fatalf("[%s] expected 302 from login, got %d", tc, rec.Code)
		}
		sessCookie := extractOIDCSessionCookie(t, rec)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		st := loc.Query().Get("state")
		cbRec := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(st)+"&code=c", "", "", sessCookie)
		if cbRec.Code != http.StatusBadGateway {
			t.Fatalf("[%s] expected 502 from callback, got %d: %s", tc, cbRec.Code, cbRec.Body.String())
		}
	}

	// Remote user with EnableRemoteAccess=false rejected on OIDC callback (pre-bound subject)
	mode = "ok"
	auth.ClearOIDCDiscoveryCache()
	_ = env.handler.saveOIDCBindingsLocked(ctx, map[string]string{
		auth.OIDCSubjectBindingKey(badIdP.URL, "sub-viewer"): env.viewer.ID,
	})
	pol := env.viewer.Policy
	pol.EnableRemoteAccess = false
	_ = env.userRepo.UpdateUserPolicy(ctx, env.viewer.ID, pol)
	rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie := extractOIDCSessionCookie(t, rec)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	st := loc.Query().Get("state")
	cbReq := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(st)+"&code=c", nil)
	cbReq.RemoteAddr = "203.0.113.55:12345"
	cbReq.AddCookie(sessCookie)
	cbRec := httptest.NewRecorder()
	env.router.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote OIDC callback when user EnableRemoteAccess=false, got %d: %s", cbRec.Code, cbRec.Body.String())
	}

	// OIDC disabled mid-flow returns 404 on callback
	rec = doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
	sessCookie = extractOIDCSessionCookie(t, rec)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	st = loc.Query().Get("state")
	_ = env.handler.saveOIDCConfig(ctx, auth.DefaultOIDCConfig())
	if cbRec := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(st)+"&code=c", "", "", sessCookie); cbRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when OIDC disabled before callback, got %d", cbRec.Code)
	}
}

func TestModernAuth_InviteSaveFailureRollback(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()

	// Create a single-use invite
	rec := doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{"Label":"RollbackTest","MaxUses":1}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating invite, got %d: %s", rec.Code, rec.Body.String())
	}
	var inv UserInvite
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}

	// Install a SQLite trigger that aborts updates to auth:invites in server_config,
	// forcing saveInvitesLocked to fail AFTER CreateUser and UpdateUserPolicy succeed.
	_, err := env.store.Writer.ExecContext(ctx, `
		CREATE TRIGGER fail_invites_save
		BEFORE UPDATE ON server_config
		WHEN NEW.key = 'auth:invites'
		BEGIN
			SELECT RAISE(ABORT, 'simulated invite save failure');
		END;
	`)
	if err != nil {
		t.Fatalf("failed to create sqlite trigger: %v", err)
	}
	defer func() {
		_, _ = env.store.Writer.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_invites_save`)
	}()

	rec = doReq(env.router, http.MethodPost, "/api/invites/"+inv.Code+"/Register", "", `{"Username":"rolled_back_user","Password":"password123"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when saveInvitesLocked fails, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify the user was rolled back (deleted) and does not exist in DB
	if u, err := env.userRepo.GetUserByName(ctx, "rolled_back_user"); err == nil && u != nil {
		t.Fatalf("expected created user to be rolled back on saveInvitesLocked failure, but found %+v", u)
	}
}

func TestModernAuth_OIDCBindingsAndHTTPSBranches(t *testing.T) {
	env := setupUsersEnv(t)
	ctx := context.Background()

	// 1. isHTTPSRequest branches: nil, TLS, comma-separated X-Forwarded-Proto, plain HTTP
	if isHTTPSRequest(nil) {
		t.Fatal("expected false for nil request")
	}
	tlsReq := httptest.NewRequest(http.MethodGet, "/", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	if !isHTTPSRequest(tlsReq) {
		t.Fatal("expected true when r.TLS is non-nil")
	}
	xfpReq := httptest.NewRequest(http.MethodGet, "/", nil)
	xfpReq.RemoteAddr = "127.0.0.1:1234"
	xfpReq.Header.Set("X-Forwarded-Proto", "https, http")
	if !isHTTPSRequest(xfpReq) {
		t.Fatal("expected true for comma-separated https X-Forwarded-Proto from trusted proxy")
	}
	untrustedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	untrustedReq.RemoteAddr = "198.51.100.10:4321"
	untrustedReq.Header.Set("X-Forwarded-Proto", "https")
	if isHTTPSRequest(untrustedReq) {
		t.Fatal("expected false for X-Forwarded-Proto https from untrusted peer")
	}

	// 2. loadOIDCBindingsLocked / saveOIDCBindingsLocked edge cases
	_ = env.userRepo.SetServerConfig(ctx, auth.OIDCBindingsKey, "   ")
	if m, err := env.handler.loadOIDCBindingsLocked(ctx); err != nil || len(m) != 0 {
		t.Fatalf("expected empty bindings for whitespace config, got %v err=%v", m, err)
	}
	if err := env.handler.saveOIDCBindingsLocked(ctx, nil); err != nil {
		t.Fatalf("expected nil saveOIDCBindingsLocked to succeed: %v", err)
	}
	_ = env.userRepo.SetServerConfig(ctx, auth.OIDCBindingsKey, "null")
	if m, err := env.handler.loadOIDCBindingsLocked(ctx); err != nil || len(m) != 0 {
		t.Fatalf("expected empty bindings for JSON null, got %v err=%v", m, err)
	}

	// 3. Mock IdP for OIDCCallback error branches: corrupt bindings, deleted bound user, binding save failure rollback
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
				Sub:               "sub-rollback",
				PreferredUsername: "oidc_rollback_user",
				Email:             "oidc_rollback@example.com",
			})
		}
	}))
	defer idp.Close()
	env.handler.SetOIDCHTTPClient(idp.Client())
	_ = env.handler.saveOIDCConfig(ctx, auth.OIDCConfig{
		Enabled:        true,
		ProviderName:   "Mock",
		Issuer:         idp.URL,
		ClientID:       "cid",
		RedirectURL:    "http://ambra.local/api/auth/oidc/callback",
		Scopes:         auth.OIDCDefaultScopes,
		AutoCreateUser: true,
	})
	auth.ClearOIDCDiscoveryCache()

	startOIDC := func() (string, *http.Cookie) {
		rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", "")
		if rec.Code != http.StatusFound {
			t.Fatalf("expected 302 from login, got %d", rec.Code)
		}
		loc, _ := url.Parse(rec.Header().Get("Location"))
		return loc.Query().Get("state"), extractOIDCSessionCookie(t, rec)
	}

	// Corrupt oidc:bindings JSON -> 500 fail closed
	_ = env.userRepo.SetServerConfig(ctx, auth.OIDCBindingsKey, "{corrupt")
	st, ck := startOIDC()
	if rec := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(st)+"&code=c", "", "", ck); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on corrupt oidc:bindings JSON, got %d", rec.Code)
	}

	// Binding save failure rolls back created user
	_ = env.handler.saveOIDCBindingsLocked(ctx, map[string]string{
		auth.OIDCSubjectBindingKey(idp.URL, "sub-rollback"): "00000000000000000000000000000099", // deleted/missing user ID
	})
	_, err := env.store.Writer.ExecContext(ctx, `
		CREATE TRIGGER fail_oidc_bindings_save
		BEFORE UPDATE ON server_config
		WHEN NEW.key = 'oidc:bindings'
		BEGIN
			SELECT RAISE(ABORT, 'simulated oidc bindings save failure');
		END;
	`)
	if err != nil {
		t.Fatal(err)
	}
	st, ck = startOIDC()
	if rec := doReqWithCookie(env.router, http.MethodGet, "/api/auth/oidc/callback?state="+url.QueryEscape(st)+"&code=c", "", "", ck); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when saving OIDC binding fails, got %d: %s", rec.Code, rec.Body.String())
	}
	_, _ = env.store.Writer.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_oidc_bindings_save`)
	if u, err := env.userRepo.GetUserByName(ctx, "oidc_rollback_user"); err == nil && u != nil {
		t.Fatalf("expected OIDC user rolled back on binding save failure, found %+v", u)
	}

	// Verify2FAForLogin returns error when 2FA JSON is corrupt
	_ = env.userRepo.SetServerConfig(ctx, user2FAKey(env.viewer.ID), "{corrupt")
	if err := env.handler.Verify2FAForLogin(ctx, env.viewer.ID, "123456"); err == nil {
		t.Fatal("expected error from Verify2FAForLogin on corrupt 2FA JSON")
	}
}

func TestModernAuth_ClosedDBErrorPaths(t *testing.T) {
	env := setupUsersEnv(t)
	// Close DB to deterministically exercise 500 error paths in 2FA, invites, and OIDC handlers
	_ = env.store.Close()

	if rec := doReq(env.router, http.MethodGet, "/api/admin/invites", env.adminTok, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for ListInvites on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/api/admin/invites", env.adminTok, `{}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for CreateInvite on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodDelete, "/api/admin/invites/abc", env.adminTok, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for DeleteInvite on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodGet, "/api/invites/abc", "", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for GetInviteInfo on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/api/invites/abc/Register", "", `{"Username":"u","Password":"password123"}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for RegisterWithInvite on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodGet, "/api/admin/auth/oidc", env.adminTok, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for GetOIDCConfig on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/api/admin/auth/oidc", env.adminTok, `{}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for UpdateOIDCConfig on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/status", "", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for GetOIDCStatus on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodGet, "/api/auth/oidc/login", "", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for OIDCLogin on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodGet, "/Users/"+env.viewer.ID+"/2FA/Status", env.viewerTok, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for Get2FAStatus on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Setup", env.viewerTok, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for Setup2FA on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Verify", env.viewerTok, `{"Code":"123456"}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for Verify2FA on closed DB, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.viewer.ID+"/2FA/Disable", env.viewerTok, `{"CurrentPw":"viewerpw"}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for Disable2FA on closed DB, got %d", rec.Code)
	}
}
