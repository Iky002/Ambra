package quickconnect

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestQuickConnectV0103Hardening(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := config.Load(filepath.Join(tmp, "data"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	user, err := authSvc.CreateUser(context.Background(), "alice", "alicepass", false)
	if err != nil {
		t.Fatal(err)
	}

	h := New(authSvc, userRepo, nil)
	h.SetConfig(cfg)

	// 1. Config flag Disable -> Enabled=false and Initiate returns 403
	cfg.EnableQuickConnect = false
	rec := httptest.NewRecorder()
	h.handleEnabled(rec, httptest.NewRequest(http.MethodGet, "/QuickConnect/Enabled", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "false" {
		t.Fatalf("expected false when disabled, got %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.handleInitiate(rec, httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on Initiate when disabled, got %d", rec.Code)
	}

	// 2. Re-enable -> Initiate + API Key admin Authorize with explicit userId
	cfg.EnableQuickConnect = true
	initReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil)
	initReq.RemoteAddr = "198.51.100.1:1111"
	rec = httptest.NewRecorder()
	h.handleInitiate(rec, initReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on Initiate, got %d", rec.Code)
	}
	var state QuickConnectResult
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}

	apiKeyAC := &middleware.AuthContext{IsAPIKey: true, APIKeyName: "automation-key"}
	// Missing userId -> 400
	badAuthReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Authorize?code="+state.Code, nil)
	badAuthReq = badAuthReq.WithContext(middleware.WithAuthContext(badAuthReq.Context(), apiKeyAC))
	rec = httptest.NewRecorder()
	h.handleAuthorize(rec, badAuthReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when API key authorizes without userId, got %d", rec.Code)
	}

	// Explicit userId -> 200
	okAuthReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Authorize?code="+state.Code+"&userId="+user.ID, nil)
	okAuthReq = okAuthReq.WithContext(middleware.WithAuthContext(okAuthReq.Context(), apiKeyAC))
	rec = httptest.NewRecorder()
	h.handleAuthorize(rec, okAuthReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when API key authorizes with userId, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 3. Per-IP pending cap (20): advance fake clock across rate windows (< 10m TTL) -> 21st returns 429
	baseTime := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	curTime := baseTime
	h.now = func() time.Time { return curTime }
	floodIP := "198.51.100.99:2222"
	for i := 0; i < maxPendingPerIP; i++ {
		if i > 0 && i%maxInitiatesPerIPPerMin == 0 {
			curTime = curTime.Add(2 * time.Minute)
		}
		req := httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil)
		req.RemoteAddr = floodIP
		rec = httptest.NewRecorder()
		h.handleInitiate(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("pending session %d expected 200, got %d (%s)", i+1, rec.Code, rec.Body.String())
		}
	}
	curTime = curTime.Add(2 * time.Minute)
	req21 := httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil)
	req21.RemoteAddr = floodIP
	rec = httptest.NewRecorder()
	h.handleInitiate(rec, req21)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 21st pending session from same IP, got %d", rec.Code)
	}
}

func TestQuickConnectNoStoreCacheControlHeaders(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := config.Load(filepath.Join(tmp, "data"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	user, err := authSvc.CreateUser(context.Background(), "bob", "bobpass", false)
	if err != nil {
		t.Fatal(err)
	}

	h := New(authSvc, userRepo, nil)
	h.SetConfig(cfg)

	assertNoStore := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("%s: expected Cache-Control='private, no-store', got %q", name, got)
		}
	}

	// 1. Initiate
	recInit := httptest.NewRecorder()
	initReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil)
	initReq.RemoteAddr = "127.0.0.1:1234"
	h.handleInitiate(recInit, initReq)
	assertNoStore("handleInitiate", recInit)
	var state QuickConnectResult
	if err := json.Unmarshal(recInit.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}

	// 2. Connect
	recConn := httptest.NewRecorder()
	connReq := httptest.NewRequest(http.MethodGet, "/QuickConnect/Connect?secret="+state.Secret, nil)
	connReq.RemoteAddr = "127.0.0.1:1234"
	h.handleConnect(recConn, connReq)
	assertNoStore("handleConnect", recConn)

	// 3. Authorize
	recAuthz := httptest.NewRecorder()
	authzReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Authorize?code="+state.Code, nil)
	authzReq.RemoteAddr = "127.0.0.1:1234"
	authzReq = authzReq.WithContext(middleware.WithAuthContext(authzReq.Context(), &middleware.AuthContext{User: user}))
	h.handleAuthorize(recAuthz, authzReq)
	assertNoStore("handleAuthorize", recAuthz)

	// 4. Authenticate
	recAuthn := httptest.NewRecorder()
	authnReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateWithQuickConnect", strings.NewReader(`{"Secret":"`+state.Secret+`"}`))
	authnReq.RemoteAddr = "127.0.0.1:1234"
	h.handleAuthenticate(recAuthn, authnReq)
	assertNoStore("handleAuthenticate", recAuthn)

	// Error paths also set Cache-Control: private, no-store
	cfg.EnableQuickConnect = false
	for _, fn := range []struct {
		name string
		call http.HandlerFunc
	}{
		{"disabled-initiate", h.handleInitiate},
		{"disabled-connect", h.handleConnect},
		{"disabled-authorize", h.handleAuthorize},
		{"disabled-authenticate", h.handleAuthenticate},
	} {
		rec := httptest.NewRecorder()
		fn.call(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		assertNoStore(fn.name, rec)
	}

	// Global remote access disabled rejects non-LAN remote requests across all 4 endpoints with 403.
	cfg.EnableQuickConnect = true
	falseVal := false
	cfg.Update(func(c *config.Config) { c.EnableRemoteAccessGlobal = &falseVal })
	for _, fn := range []http.HandlerFunc{h.handleInitiate, h.handleConnect, h.handleAuthorize, h.handleAuthenticate} {
		rec := httptest.NewRecorder()
		remReq := httptest.NewRequest(http.MethodPost, "/", nil)
		remReq.RemoteAddr = "203.0.113.88:5555"
		remReq = remReq.WithContext(middleware.WithAuthContext(remReq.Context(), &middleware.AuthContext{User: user}))
		fn(rec, remReq)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when global remote access disabled, got %d", rec.Code)
		}
	}
	trueVal := true
	cfg.Update(func(c *config.Config) { c.EnableRemoteAccessGlobal = &trueVal })
	if !New(nil, nil, nil).isGlobalRemoteAccessEnabled() {
		t.Fatal("expected nil cfg + nil authSvc to default global remote access to true")
	}

	// Re-enable and cover JSON body Authorize, API-key target user not found, maxRateLimitBuckets, and deleted/disabled Authenticate.
	cfg.EnableQuickConnect = true
	h2 := New(authSvc, nil, nil) // nil cfg falls back to authSvc.Config() in isGlobalRemoteAccessEnabled
	if !h2.isGlobalRemoteAccessEnabled() {
		t.Fatal("expected global remote access enabled via authSvc.Config() fallback")
	}

	recInit2 := httptest.NewRecorder()
	noIPReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil)
	noIPReq.RemoteAddr = ""
	h.handleInitiate(recInit2, noIPReq)
	var st2 QuickConnectResult
	_ = json.Unmarshal(recInit2.Body.Bytes(), &st2)

	// API key authorize with nonexistent userId -> 404
	apiKeyAC := &middleware.AuthContext{IsAPIKey: true, APIKeyName: "k1"}
	recMissingTarget := httptest.NewRecorder()
	missReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Authorize",
		strings.NewReader(`{"Code":"`+st2.Code+`","UserId":"00000000000000000000000000000099"}`))
	missReq = missReq.WithContext(middleware.WithAuthContext(missReq.Context(), apiKeyAC))
	h.handleAuthorize(recMissingTarget, missReq)
	if recMissingTarget.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent target userId, got %d", recMissingTarget.Code)
	}

	// Admin authorize for another user via JSON body -> 200; then disable bob -> Authenticate returns 403.
	admin, err := authSvc.CreateUser(context.Background(), "qc_adm", "admpass", true)
	if err != nil {
		t.Fatal(err)
	}
	recBodyAuthz := httptest.NewRecorder()
	bodyAuthzReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Authorize",
		strings.NewReader(`{"Code":"`+st2.Code+`","UserId":"`+user.ID+`"}`))
	bodyAuthzReq = bodyAuthzReq.WithContext(middleware.WithAuthContext(bodyAuthzReq.Context(), &middleware.AuthContext{User: admin}))
	h.handleAuthorize(recBodyAuthz, bodyAuthzReq)
	if recBodyAuthz.Code != http.StatusOK {
		t.Fatalf("expected 200 for JSON body authorize, got %d (%s)", recBodyAuthz.Code, recBodyAuthz.Body.String())
	}

	user.IsDisabled = true
	user.Policy.IsDisabled = true
	if err := userRepo.UpdateUserPolicy(context.Background(), user.ID, user.Policy); err != nil {
		t.Fatal(err)
	}
	recDisAuthn := httptest.NewRecorder()
	disAuthnReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateWithQuickConnect",
		strings.NewReader(`{"Secret":"`+st2.Secret+`"}`))
	disAuthnReq.RemoteAddr = "127.0.0.1:1234"
	h.handleAuthenticate(recDisAuthn, disAuthnReq)
	if recDisAuthn.Code != http.StatusForbidden {
		t.Fatalf("expected 403 authenticating disabled user via QuickConnect, got %d", recDisAuthn.Code)
	}

	// Authorize for a user who is then deleted -> Authenticate returns 401.
	tempUser, err := authSvc.CreateUser(context.Background(), "qc_temp", "temppw", false)
	if err != nil {
		t.Fatal(err)
	}
	recInit3 := httptest.NewRecorder()
	h.handleInitiate(recInit3, noIPReq)
	var st3 QuickConnectResult
	_ = json.Unmarshal(recInit3.Body.Bytes(), &st3)
	recAuthz3 := httptest.NewRecorder()
	authz3Req := httptest.NewRequest(http.MethodPost, "/QuickConnect/Authorize?code="+st3.Code, nil)
	authz3Req = authz3Req.WithContext(middleware.WithAuthContext(authz3Req.Context(), &middleware.AuthContext{User: tempUser}))
	h.handleAuthorize(recAuthz3, authz3Req)
	_ = userRepo.DeleteUser(context.Background(), tempUser.ID)
	recDelAuthn := httptest.NewRecorder()
	delAuthnReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateWithQuickConnect",
		strings.NewReader(`{"Secret":"`+st3.Secret+`"}`))
	delAuthnReq.RemoteAddr = "127.0.0.1:1234"
	h.handleAuthenticate(recDelAuthn, delAuthnReq)
	if recDelAuthn.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 authenticating deleted user, got %d", recDelAuthn.Code)
	}

	// Global maxRateLimitBuckets caps on initiateRates & failedAttempts -> 429
	h.mu.Lock()
	future := h.now().Add(time.Hour)
	for i := 0; i < maxRateLimitBuckets; i++ {
		key := string(rune(i+1)) + "-bucket"
		h.initiateRates[key] = &failWindow{count: 1, resetAt: future}
		h.failedAttempts[key] = &failWindow{count: 1, resetAt: future}
	}
	h.mu.Unlock()
	recInitBucketCap := httptest.NewRecorder()
	freshIPReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil)
	freshIPReq.RemoteAddr = "198.51.100.250:9999"
	h.handleInitiate(recInitBucketCap, freshIPReq)
	if recInitBucketCap.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when initiateRates maxRateLimitBuckets reached, got %d", recInitBucketCap.Code)
	}
	recFailBucketCap := httptest.NewRecorder()
	badCodeReq := httptest.NewRequest(http.MethodPost, "/QuickConnect/Authorize?code=999999", nil)
	badCodeReq = badCodeReq.WithContext(middleware.WithAuthContext(badCodeReq.Context(), &middleware.AuthContext{IsAPIKey: true, APIKeyName: "fresh-key", User: admin}))
	h.handleAuthorize(recFailBucketCap, badCodeReq)
	if recFailBucketCap.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when failedAttempts maxRateLimitBuckets reached, got %d", recFailBucketCap.Code)
	}

	// Global maxPendingSessions cap -> 429
	h.mu.Lock()
	if h.countPendingForIPLocked("") != 0 {
		h.mu.Unlock()
		t.Fatal("expected 0 pending for empty IP")
	}
	for i := 0; i < maxPendingSessions; i++ {
		k := strings.Repeat("a", 8) + string(rune(i+1))
		h.bySecret[k] = &pendingSession{expiresAt: future}
	}
	h.mu.Unlock()
	recCap := httptest.NewRecorder()
	h.handleInitiate(recCap, httptest.NewRequest(http.MethodPost, "/QuickConnect/Initiate", nil))
	if recCap.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when maxPendingSessions reached, got %d", recCap.Code)
	}
}
