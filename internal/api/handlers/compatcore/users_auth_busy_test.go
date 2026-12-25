package compatcore

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/auth"
)

func TestAuthenticateUserByIDReturns503AndRefundsOnArgonBusy(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	authSvc := auth.NewService(env.userRepo, env.cfg)
	defer authSvc.Close()
	env.handler.SetAuthService(authSvc)

	u, err := authSvc.CreateUser(ctx, "compatbusy", "busysecret123", false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. With authSvc wired: repeated saturated attempts return 503 and refund rate limit.
	release := auth.SaturateArgonSlotsForTest(5 * time.Millisecond)
	defer release()

	for i := 0; i < 8; i++ {
		req := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", bytes.NewBufferString(`{"Pw":"busysecret123"}`))
		req.RemoteAddr = "198.51.100.55:44444"
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d: expected 503 on ErrAuthBusy, got %d: %s", i, rec.Code, rec.Body.String())
		}
	}

	// 2. Fallback path with authSvc == nil also returns 503 and refunds attempt.
	env.handler.SetAuthService(nil)
	reqNilSvc := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", bytes.NewBufferString(`{"Pw":"busysecret123"}`))
	reqNilSvc.RemoteAddr = "198.51.100.55:44444"
	recNilSvc := httptest.NewRecorder()
	env.router.ServeHTTP(recNilSvc, reqNilSvc)
	env.handler.SetAuthService(authSvc)
	if recNilSvc.Code != http.StatusServiceUnavailable {
		t.Fatalf("authSvc==nil busy expected 503, got %d: %s", recNilSvc.Code, recNilSvc.Body.String())
	}

	// 3. Remote-disabled user path also returns 503 and refunds attempt.
	release()
	localOnly, err := authSvc.CreateUser(ctx, "compatlocalonly", "localpass123", false)
	if err != nil {
		t.Fatal(err)
	}
	pol := localOnly.Policy
	pol.EnableRemoteAccess = false
	if err := env.userRepo.UpdateUserPolicy(ctx, localOnly.ID, pol); err != nil {
		t.Fatal(err)
	}

	release2 := auth.SaturateArgonSlotsForTest(5 * time.Millisecond)
	defer release2()
	reqRem := httptest.NewRequest(http.MethodPost, "/Users/"+localOnly.ID+"/Authenticate", bytes.NewBufferString(`{"Pw":"localpass123"}`))
	reqRem.RemoteAddr = "198.51.100.56:44444"
	recRem := httptest.NewRecorder()
	env.router.ServeHTTP(recRem, reqRem)
	if recRem.Code != http.StatusServiceUnavailable {
		t.Fatalf("remote-disabled busy expected 503, got %d: %s", recRem.Code, recRem.Body.String())
	}
	release2()

	// 4. After releasing Argon2 slots, user can authenticate from the same remote IP cleanly (not rate-limited).
	okReq := httptest.NewRequest(http.MethodPost, "/Users/"+u.ID+"/Authenticate", bytes.NewBufferString(`{"Pw":"busysecret123"}`))
	okReq.RemoteAddr = "198.51.100.55:44444"
	okRec := httptest.NewRecorder()
	env.router.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 after Argon2 slots released (attempts refunded), got %d: %s", okRec.Code, okRec.Body.String())
	}
}
