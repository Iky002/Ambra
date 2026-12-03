package compatcore

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/auth"
)

func TestAuthenticateUserByID_2FAEnforcement(t *testing.T) {
	for _, withAuthSvc := range []bool{true, false} {
		name := "without_authSvc"
		if withAuthSvc {
			name = "with_authSvc"
		}
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			ctx := context.Background()
			authSvc := auth.NewService(env.userRepo, env.cfg)
			if withAuthSvc {
				env.handler.SetAuthService(authSvc)
			}

			u, err := authSvc.CreateUser(ctx, "twofa_user", "secretpw", false)
			if err != nil {
				t.Fatal(err)
			}

			validCode := "654321"
			var usedCode bool
			var forceErr error
			env.handler.Set2FAVerifier(func(_ context.Context, userID, totpCode string) error {
				if forceErr != nil {
					return forceErr
				}
				if userID != u.ID {
					return nil
				}
				if strings.TrimSpace(totpCode) == "" {
					return auth.Err2FARequired
				}
				if totpCode != validCode || usedCode {
					return auth.ErrInvalid2FACode
				}
				usedCode = true
				return nil
			})
			t.Cleanup(func() { env.handler.Set2FAVerifier(nil) })

			router := env.handler.BuildRouter(AuthFuncs{})

			doAuth := func(body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}

			// 1. Missing TotpCode -> 401 with X-Ambra-Requires-2FA: true
			rec := doAuth(`{"Pw":"secretpw"}`)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 when TotpCode missing, got %d: %s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Ambra-Requires-2FA") != "true" {
				t.Fatalf("expected X-Ambra-Requires-2FA: true header, got %q", rec.Header().Get("X-Ambra-Requires-2FA"))
			}

			// 2. Invalid TotpCode -> 401 with X-Ambra-Requires-2FA: true
			rec = doAuth(`{"Pw":"secretpw","TotpCode":"000000"}`)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 when TotpCode invalid, got %d: %s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Ambra-Requires-2FA") != "true" {
				t.Fatalf("expected X-Ambra-Requires-2FA: true header on invalid code, got %q", rec.Header().Get("X-Ambra-Requires-2FA"))
			}

			// 3. Valid TotpCode -> 200 OK with AccessToken
			rec = doAuth(`{"Pw":"secretpw","TotpCode":"654321"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 for valid TotpCode, got %d: %s", rec.Code, rec.Body.String())
			}
			var res dto.AuthenticationResult
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if res.AccessToken == "" || res.User.Id != u.ID {
				t.Fatalf("unexpected auth result: %+v", res)
			}

			// 4. Replayed TotpCode -> 401 with X-Ambra-Requires-2FA: true
			rec = doAuth(`{"Pw":"secretpw","TotpCode":"654321"}`)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 for replayed TotpCode, got %d", rec.Code)
			}
			if rec.Header().Get("X-Ambra-Requires-2FA") != "true" {
				t.Fatalf("expected X-Ambra-Requires-2FA: true header on replay, got %q", rec.Header().Get("X-Ambra-Requires-2FA"))
			}

			// 5. Internal error from verifier -> 500 fail closed
			forceErr = errors.New("db error")
			rec = doAuth(`{"Pw":"secretpw","TotpCode":"654321"}`)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("expected 500 on verifier internal error, got %d", rec.Code)
			}
			forceErr = nil

			// 6. Clearing verifier allows password-only login
			env.handler.Set2FAVerifier(nil)
			rec = doAuth(`{"Pw":"secretpw"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 after clearing 2FA verifier, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAuthenticateUserByID_RemoteEmptyPasswordRejected(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	authSvc := auth.NewService(env.userRepo, env.cfg)
	env.handler.SetAuthService(authSvc)

	u, err := authSvc.CreateUser(ctx, "nopass_user", "", false)
	if err != nil {
		t.Fatal(err)
	}
	pol := u.Policy
	pol.EnableRemoteAccess = true
	if err := env.userRepo.UpdateUserPolicy(ctx, u.ID, pol); err != nil {
		t.Fatal(err)
	}

	router := env.handler.BuildRouter(AuthFuncs{})

	// Remote request with empty-password user -> 401 Unauthorized
	remoteReq := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", strings.NewReader(`{"Pw":""}`))
	remoteReq.RemoteAddr = "203.0.113.10:44321"
	remoteReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, remoteReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for remote empty-password AuthenticateByID, got %d: %s", rec.Code, rec.Body.String())
	}

	// Local request with empty-password user -> 200 OK
	localReq := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", strings.NewReader(`{"Pw":""}`))
	localReq.RemoteAddr = "127.0.0.1:44321"
	localReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, localReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for local empty-password AuthenticateByID, got %d: %s", rec.Code, rec.Body.String())
	}
}
