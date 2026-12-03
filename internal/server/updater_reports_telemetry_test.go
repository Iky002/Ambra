package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
)

func TestUpdaterReportsAuthAndTelemetryWiring(t *testing.T) {
	t.Setenv("AMBRA_ADMIN_PASS", "admin12345")
	cfg := config.Default(t.TempDir())
	srv, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Login as admin
	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader([]byte(`{"Username":"admin","Pw":"admin12345"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.RemoteAddr = "127.0.0.1:45123"
	loginRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var authRes struct {
		AccessToken string `json:"AccessToken"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &authRes); err != nil {
		t.Fatal(err)
	}

	// 1. UpdateInfo requires admin and returns CurrentVersion & DeploymentType
	unauthReq := httptest.NewRequest(http.MethodGet, "/emby/System/UpdateInfo", nil)
	unauthRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated UpdateInfo, got %d", unauthRec.Code)
	}

	updReq := httptest.NewRequest(http.MethodGet, "/emby/System/UpdateInfo", nil)
	updReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	updRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(updRec, updReq)
	if updRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/System/UpdateInfo failed: %d %s", updRec.Code, updRec.Body.String())
	}
	var updInfo struct {
		CurrentVersion   string `json:"CurrentVersion"`
		DeploymentType   string `json:"DeploymentType"`
		AutoCheckEnabled bool   `json:"AutoCheckEnabled"`
	}
	if err := json.Unmarshal(updRec.Body.Bytes(), &updInfo); err != nil {
		t.Fatal(err)
	}
	if updInfo.CurrentVersion != config.AmbraVersion || !updInfo.AutoCheckEnabled {
		t.Fatalf("unexpected UpdateInfo: %+v", updInfo)
	}

	// UpdatePreferences persists AutoCheckEnabled toggle
	prefReq := httptest.NewRequest(http.MethodPost, "/emby/System/UpdatePreferences", bytes.NewReader([]byte(`{"AutoCheckEnabled":false}`)))
	prefReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	prefReq.Header.Set("Content-Type", "application/json")
	prefRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(prefRec, prefReq)
	if prefRec.Code != http.StatusOK {
		t.Fatalf("POST /emby/System/UpdatePreferences failed: %d %s", prefRec.Code, prefRec.Body.String())
	}

	// 2. ScheduledTasks includes CheckApplicationUpdate
	tasksReq := httptest.NewRequest(http.MethodGet, "/emby/ScheduledTasks", nil)
	tasksReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	tasksRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(tasksRec, tasksReq)
	if tasksRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/ScheduledTasks failed: %d", tasksRec.Code)
	}
	var taskList []struct {
		Key string `json:"Key"`
	}
	if err := json.Unmarshal(tasksRec.Body.Bytes(), &taskList); err != nil {
		t.Fatal(err)
	}
	foundUpdateTask := false
	for _, tk := range taskList {
		if tk.Key == "CheckApplicationUpdate" {
			foundUpdateTask = true
			break
		}
	}
	if !foundUpdateTask {
		t.Fatalf("expected CheckApplicationUpdate in ScheduledTasks, got %+v", taskList)
	}

	// 3. Playback report endpoint is wired and returns 200
	repReq := httptest.NewRequest(http.MethodGet, "/emby/api/admin/reports/playback?days=7", nil)
	repReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	repRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(repRec, repReq)
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/api/admin/reports/playback failed: %d %s", repRec.Code, repRec.Body.String())
	}

	// 4. Modern Auth routes (OIDC status + Admin invites) are wired
	oidcReq := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/status", nil)
	oidcRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(oidcRec, oidcReq)
	if oidcRec.Code != http.StatusOK {
		t.Fatalf("GET /api/auth/oidc/status failed: %d %s", oidcRec.Code, oidcRec.Body.String())
	}

	invReq := httptest.NewRequest(http.MethodGet, "/api/admin/invites", nil)
	invReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	invRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(invRec, invReq)
	if invRec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/invites failed: %d %s", invRec.Code, invRec.Body.String())
	}

	// 5. Sessions endpoint exposes RemoteEndPoint recorded by auth middleware
	sessReq := httptest.NewRequest(http.MethodGet, "/emby/Sessions", nil)
	sessReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	sessReq.RemoteAddr = "127.0.0.1:45124"
	sessRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(sessRec, sessReq)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Sessions failed: %d", sessRec.Code)
	}
	var sessions []struct {
		RemoteEndPoint string `json:"RemoteEndPoint"`
	}
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sessions); err != nil {
		t.Fatal(err)
	}
	foundIP := false
	for _, s := range sessions {
		if s.RemoteEndPoint == "127.0.0.1" {
			foundIP = true
			break
		}
	}
	if !foundIP {
		t.Fatalf("expected RemoteEndPoint 127.0.0.1 in active sessions, got %+v", sessions)
	}
}
