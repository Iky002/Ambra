package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestEmbyPrefixAndCase(t *testing.T) {
	r := chi.NewRouter()
	r.Use(EmbyPrefixAndCase)

	r.Get("/System/Info/Public", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("public-info"))
	})
	r.Get("/Users/{Id}/Items", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("uid:" + chi.URLParam(r, "Id")))
	})
	r.Get("/web/index.html", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("web-ui"))
	})
	r.Get("/api/admin/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ambra-api"))
	})

	cases := []struct {
		path string
		want string
	}{
		{"/System/Info/Public", "public-info"},
		{"/emby/System/Info/Public", "public-info"},
		{"/emby/system/info/public", "public-info"},
		{"/EMBY/SYSTEM/INFO/PUBLIC", "public-info"},
		{"/emby/users/AbC123Def/items", "uid:AbC123Def"},
		{"/web/index.html", "web-ui"},
		{"/api/admin/health", "ambra-api"},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("GET %s: got status=%d body=%q, want 200 %q", tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestParseAuthorizationHeaderAndTokenSources(t *testing.T) {
	// 1. X-Emby-Authorization header
	req := httptest.NewRequest(http.MethodGet, "/Users?api_key=query-tok", nil)
	req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Emby Web", Device="Chrome", DeviceId="dev-123", Version="4.8.0", Token="auth-tok"`)
	info := ExtractClientInfo(req)
	if info.Client != "Emby Web" || info.Device != "Chrome" || info.DeviceID != "dev-123" || info.Version != "4.8.0" || info.Token != "auth-tok" {
		t.Fatalf("unexpected parsed auth header: %+v", info)
	}

	// 2. X-MediaBrowser-Token takes precedence over Authorization
	req.Header.Set("X-MediaBrowser-Token", "mb-tok")
	if got := ExtractClientInfo(req).Token; got != "mb-tok" {
		t.Fatalf("expected mb-tok, got %q", got)
	}

	// 3. X-Emby-Token has highest precedence
	req.Header.Set("X-Emby-Token", "emby-tok")
	if got := ExtractClientInfo(req).Token; got != "emby-tok" {
		t.Fatalf("expected emby-tok, got %q", got)
	}

	// 4. Query api_key fallback
	req2 := httptest.NewRequest(http.MethodGet, "/Users?API_KEY=qs-tok", nil)
	if got := ExtractClientInfo(req2).Token; got != "qs-tok" {
		t.Fatalf("expected qs-tok, got %q", got)
	}
}

func TestAuthMiddlewareRBAC(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	cfg := config.Default(dir)
	repo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(repo, cfg)
	ctx := context.Background()

	if _, err := authSvc.CreateUser(ctx, "admin", "pw", true); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := authSvc.CreateUser(ctx, "viewer", "pw", false); err != nil {
		t.Fatalf("create viewer: %v", err)
	}

	adminRes, err := authSvc.AuthenticateByName(ctx, "admin", "pw", "", auth.ClientInfo{DeviceID: "d-admin"})
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	viewerRes, err := authSvc.AuthenticateByName(ctx, "viewer", "pw", "", auth.ClientInfo{DeviceID: "d-viewer"})
	if err != nil {
		t.Fatalf("auth viewer: %v", err)
	}
	apiKey, err := authSvc.CreateAPIKey(ctx, "Sonarr")
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}

	mw := NewAuth(authSvc, nil)
	r := chi.NewRouter()
	r.Use(CORS)
	r.With(mw.RequireAuth).Get("/me", func(w http.ResponseWriter, r *http.Request) {
		ac, ok := AuthFromContext(r.Context())
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		if ac.User != nil {
			_, _ = w.Write([]byte(ac.User.Name))
		} else {
			_, _ = w.Write([]byte("apikey:" + ac.APIKeyName))
		}
	})
	r.With(mw.RequireAdmin).Get("/admin-only", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Unauthenticated -> 401
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/me", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// Viewer on /me -> 200
	req := httptest.NewRequest(http.MethodGet, "/me", nil)
	req.Header.Set("X-Emby-Token", viewerRes.AccessToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "viewer" {
		t.Fatalf("viewer /me: status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Viewer on /admin-only -> 403
	req = httptest.NewRequest(http.MethodGet, "/admin-only", nil)
	req.Header.Set("X-Emby-Token", viewerRes.AccessToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer /admin-only: expected 403, got %d", rec.Code)
	}

	// Admin on /admin-only -> 200
	req = httptest.NewRequest(http.MethodGet, "/admin-only", nil)
	req.Header.Set("X-Emby-Token", adminRes.AccessToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin /admin-only: expected 200, got %d", rec.Code)
	}

	// API Key on /admin-only -> 200
	req = httptest.NewRequest(http.MethodGet, "/admin-only?api_key="+apiKey.Token, nil)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("apikey /admin-only: expected 200, got %d", rec.Code)
	}

	// CORS preflight OPTIONS (same-origin allowed by default; cross-origin not reflected) -> 204
	req = httptest.NewRequest(http.MethodOptions, "/me", nil)
	req.Host = "localhost:3000"
	req.Header.Set("Origin", "http://localhost:3000")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
		t.Fatalf("CORS same-origin preflight failed: status=%d header=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}
	reqCross := httptest.NewRequest(http.MethodOptions, "/me", nil)
	reqCross.Host = "localhost:8096"
	reqCross.Header.Set("Origin", "http://evil.example")
	recCross := httptest.NewRecorder()
	r.ServeHTTP(recCross, reqCross)
	if recCross.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("CORS cross-origin preflight should not reflect origin by default, got %q", recCross.Header().Get("Access-Control-Allow-Origin"))
	}

	// Global EnableRemoteAccess=false blocks external non-APIKey requests while allowing LAN and APIKey (C-01)
	cfg.Update(func(c *config.Config) {
		f := false
		c.EnableRemoteAccessGlobal = &f
	})
	mw.SetConfig(cfg)

	reqExt := httptest.NewRequest(http.MethodGet, "/me", nil)
	reqExt.RemoteAddr = "203.0.113.77:54321"
	reqExt.Header.Set("X-Emby-Token", adminRes.AccessToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqExt)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for external user when global remote access disabled, got %d", rec.Code)
	}

	reqExtKey := httptest.NewRequest(http.MethodGet, "/admin-only?api_key="+apiKey.Token, nil)
	reqExtKey.RemoteAddr = "203.0.113.77:54321"
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqExtKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for API key even from external IP, got %d", rec.Code)
	}

	reqLAN := httptest.NewRequest(http.MethodGet, "/me", nil)
	reqLAN.RemoteAddr = "127.0.0.1:54321"
	reqLAN.Header.Set("X-Emby-Token", adminRes.AccessToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqLAN)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback request when global remote access disabled, got %d", rec.Code)
	}
}

func TestAuthMiddlewareStreamUserIDPropagation(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mw_stream_uid.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(t.TempDir())
	authSvc := auth.NewService(sqlite.NewUserRepo(store), cfg)
	if _, err := authSvc.CreateUser(ctx, "admin", "secret123", true); err != nil {
		t.Fatal(err)
	}
	adminRes, err := authSvc.AuthenticateByName(ctx, "admin", "secret123", "", auth.ClientInfo{Client: "Web", DeviceID: "dev-1"})
	if err != nil {
		t.Fatal(err)
	}
	apiKey, err := authSvc.CreateAPIKey(ctx, "Automation")
	if err != nil {
		t.Fatal(err)
	}

	mw := NewAuth(authSvc, nil)
	r := chi.NewRouter()
	r.Use(mw.ParseAuth)
	r.Get("/public", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(plugins.StreamUserIDFromContext(r.Context())))
	})
	r.With(mw.RequireAuth).Get("/protected", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(plugins.StreamUserIDFromContext(r.Context())))
	})

	// 1. Authenticated user -> receives verified user ID, ignoring any client-spoofed query/header.
	req := httptest.NewRequest(http.MethodGet, "/protected?userId=spoofed&UserId=evil", nil)
	req.Header.Set("X-Emby-Token", adminRes.AccessToken)
	req.Header.Set("X-User-Id", "spoofed")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != adminRes.User.Id {
		t.Fatalf("expected verified user ID %q, got status=%d body=%q", adminRes.User.Id, rec.Code, rec.Body.String())
	}

	// 2. API key -> stream user ID is empty/omitted.
	reqKey := httptest.NewRequest(http.MethodGet, "/protected?api_key="+apiKey.Token+"&userId=spoofed", nil)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqKey)
	if rec.Code != http.StatusOK || rec.Body.String() != "" {
		t.Fatalf("expected empty stream user ID for API key, got status=%d body=%q", rec.Code, rec.Body.String())
	}

	// 3. Anonymous request -> stream user ID is empty/omitted (even if parent ctx had a stale value).
	reqAnon := httptest.NewRequest(http.MethodGet, "/public?userId=spoofed", nil).
		WithContext(plugins.WithStreamUserID(context.Background(), "stale-uid"))
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqAnon)
	if rec.Code != http.StatusOK || rec.Body.String() != "" {
		t.Fatalf("expected empty stream user ID for anonymous request, got status=%d body=%q", rec.Code, rec.Body.String())
	}
}
