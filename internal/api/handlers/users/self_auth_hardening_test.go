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
