package users

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/auth"
)

func TestAdminSelfPasswordAndSelf2FADisableRequireCurrentPw(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// 1. Admin changing OWN password WITHOUT CurrentPw -> 401 Unauthorized.
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/Password", env.adminTok, `{"NewPw":"newadminpw1"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when admin changes own password without CurrentPw, got %d: %s", rec.Code, rec.Body.String())
	}
	// Wrong CurrentPw -> 401 Unauthorized.
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/Password", env.adminTok, `{"CurrentPw":"wrongpw","NewPw":"newadminpw1"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when admin changes own password with wrong CurrentPw, got %d: %s", rec.Code, rec.Body.String())
	}
	// Valid CurrentPw but ResetPassword:true / empty NewPw -> 400 Bad Request (ErrWeakPassword).
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/Password", env.adminTok, `{"CurrentPw":"adminpw","ResetPassword":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when admin clears own password, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/Password", env.adminTok, `{"CurrentPw":"adminpw","NewPw":""}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when admin sets empty NewPw, got %d: %s", rec.Code, rec.Body.String())
	}
	// Valid CurrentPw + non-empty NewPw -> 204 No Content.
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/Password", env.adminTok, `{"CurrentPw":"adminpw","NewPw":"adminpw2"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 when admin changes own password with valid CurrentPw, got %d: %s", rec.Code, rec.Body.String())
	}

	// Admin resetting ANOTHER admin's password to empty -> 400 Bad Request (ErrWeakPassword);
	// resetting to non-empty without CurrentPw -> 204 No Content.
	otherAdmin, err := env.authSvc.CreateUser(context.Background(), "admin2", "admin2pw", true)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+otherAdmin.ID+"/Password", env.adminTok, `{"ResetPassword":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when clearing another admin's password, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+otherAdmin.ID+"/Password", env.adminTok, `{"NewPw":"admin2pw_new"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 when admin updates another admin's password to non-empty, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Admin enables 2FA on OWN account, then disabling OWN 2FA MUST require CurrentPw!
	rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/2FA/Setup", env.adminTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin 2FA setup got %d: %s", rec.Code, rec.Body.String())
	}
	var setupResp struct {
		Secret string `json:"Secret"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &setupResp)
	code, err := auth.GenerateTOTPCode(setupResp.Secret, now)
	if err != nil {
		t.Fatal(err)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/2FA/Verify", env.adminTok, `{"Code":"`+code+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin 2FA verify got %d: %s", rec.Code, rec.Body.String())
	}

	// Empty body / missing CurrentPw -> 400
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/2FA/Disable", env.adminTok, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when admin disables own 2FA without body, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/2FA/Disable", env.adminTok, `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when admin disables own 2FA with empty CurrentPw, got %d", rec.Code)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/2FA/Disable", env.adminTok, `{"CurrentPw":"wrong"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when admin disables own 2FA with wrong CurrentPw, got %d", rec.Code)
	}
	// Valid CurrentPw (adminpw2) -> 200 OK
	if rec := doReq(env.router, http.MethodPost, "/Users/"+env.admin.ID+"/2FA/Disable", env.adminTok, `{"CurrentPw":"adminpw2"}`); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when admin disables own 2FA with valid CurrentPw, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestOIDCRandomPasswordAdminSelfDisable2FAWithTOTPAndRecoveryCode(t *testing.T) {
	env := setupUsersEnv(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	env.handler.nowFn = func() time.Time { return now }

	// Simulate an OIDC-auto-created admin with an unknown random local password.
	const randomLocalPw = "random-unknown-oidc-pw-9f8e7d"
	oidcAdmin, err := env.authSvc.CreateUser(context.Background(), "oidc-admin", randomLocalPw, true)
	if err != nil {
		t.Fatal(err)
	}
	oidcRes, err := env.authSvc.AuthenticateByName(context.Background(), "oidc-admin", randomLocalPw, "", auth.ClientInfo{
		Client:   "Web",
		Device:   "Browser",
		DeviceID: "dev-oidc",
		Version:  "1.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	oidcTok := oidcRes.AccessToken

	// 1. Setup and verify 2FA.
	rec := doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Setup", oidcTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("oidc admin 2FA setup got %d: %s", rec.Code, rec.Body.String())
	}
	var setupResp struct {
		Secret string `json:"Secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &setupResp); err != nil {
		t.Fatal(err)
	}
	setupCode, err := auth.GenerateTOTPCode(setupResp.Secret, now)
	if err != nil {
		t.Fatal(err)
	}
	rec = doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Verify", oidcTok, `{"Code":"`+setupCode+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("oidc admin 2FA verify got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Empty or invalid CurrentPw + Code must be rejected (400 Bad Request).
	for _, body := range []string{
		`{}`,
		`{"CurrentPw":"","Code":""}`,
		`{"CurrentPw":"wrong","Code":"000000"}`,
		`{"TotpCode":"` + setupCode + `"}`, // replaying the same step used during Verify must fail
	} {
		if rec := doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Disable", oidcTok, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for body %s, got %d: %s", body, rec.Code, rec.Body.String())
		}
	}

	// 3. Advance to next TOTP window and disable own 2FA using live TOTP Code without CurrentPw -> 200 OK.
	now = now.Add(30 * time.Second)
	nextCode, err := auth.GenerateTOTPCode(setupResp.Secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Disable", oidcTok, `{"Code":"`+nextCode+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when OIDC admin disables own 2FA with valid TOTP Code, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify 2FA status is now disabled.
	rec = doReq(env.router, http.MethodGet, "/Users/"+oidcAdmin.ID+"/2FA/Status", oidcTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("2FA status got %d", rec.Code)
	}
	var statusResp struct {
		Enabled                bool `json:"Enabled"`
		RemainingRecoveryCodes int  `json:"RemainingRecoveryCodes"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &statusResp)
	if statusResp.Enabled || statusResp.RemainingRecoveryCodes != 0 {
		t.Fatalf("expected 2FA disabled with 0 recovery codes, got %+v", statusResp)
	}

	// 4. Re-enable 2FA and verify disabling via Recovery Code via TotpCode field without CurrentPw -> 200 OK.
	now = now.Add(30 * time.Second)
	rec = doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Setup", oidcTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second 2FA setup got %d: %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &setupResp)
	verifyCode2, _ := auth.GenerateTOTPCode(setupResp.Secret, now)
	rec = doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Verify", oidcTok, `{"Code":"`+verifyCode2+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("second 2FA verify got %d: %s", rec.Code, rec.Body.String())
	}
	var verifyResp struct {
		RecoveryCodes []string `json:"RecoveryCodes"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &verifyResp)
	if len(verifyResp.RecoveryCodes) == 0 {
		t.Fatal("expected recovery codes from Verify2FA")
	}
	if rec := doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Disable", oidcTok, `{"TotpCode":"`+verifyResp.RecoveryCodes[0]+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when OIDC admin disables own 2FA with recovery code, got %d: %s", rec.Code, rec.Body.String())
	}
	// Reusing the same recovery code after disable fails since 2FA state and recovery hashes were cleared.
	if rec := doReq(env.router, http.MethodPost, "/Users/"+oidcAdmin.ID+"/2FA/Disable", oidcTok, `{"TotpCode":"`+verifyResp.RecoveryCodes[0]+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when reusing recovery code after disable, got %d", rec.Code)
	}
}

