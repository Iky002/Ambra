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

func TestCloudMountsSmartPlaylistsSharesAndTasksWiring(t *testing.T) {
	t.Setenv("AMBRA_ADMIN_PASS", "admin12345")
	cfg := config.Default(t.TempDir())
	srv, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Admin login
	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader([]byte(`{"Username":"admin","Pw":"admin12345"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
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

	// 1. /api/admin/cloud-mounts requires admin and returns 200
	unauthMount := httptest.NewRequest(http.MethodGet, "/api/admin/cloud-mounts", nil)
	unauthRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(unauthRec, unauthMount)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth cloud-mounts, got %d", unauthRec.Code)
	}

	mountReq := httptest.NewRequest(http.MethodGet, "/api/admin/cloud-mounts", nil)
	mountReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	mountRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(mountRec, mountReq)
	if mountRec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/cloud-mounts failed: %d %s", mountRec.Code, mountRec.Body.String())
	}

	// 2. /api/smart-playlists and /api/photo-shares are wired
	spReq := httptest.NewRequest(http.MethodGet, "/api/smart-playlists", nil)
	spReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	spRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(spRec, spReq)
	if spRec.Code != http.StatusOK {
		t.Fatalf("GET /api/smart-playlists failed: %d %s", spRec.Code, spRec.Body.String())
	}

	psReq := httptest.NewRequest(http.MethodGet, "/api/photo-shares", nil)
	psReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	psRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(psRec, psReq)
	if psRec.Code != http.StatusOK {
		t.Fatalf("GET /api/photo-shares failed: %d %s", psRec.Code, psRec.Body.String())
	}

	// 3. Public /api/share/{Token} returns 404 (not 401) for unknown token
	pubReq := httptest.NewRequest(http.MethodGet, "/api/share/nonexistent-token", nil)
	pubRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(pubRec, pubReq)
	if pubRec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/share/nonexistent-token expected 404, got %d", pubRec.Code)
	}

	// 4. ScheduledTasks includes SyncCloudMounts and DetectMediaMarkers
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
	found := map[string]bool{}
	for _, tk := range taskList {
		found[tk.Key] = true
	}
	for _, key := range []string{"SyncCloudMounts", "DetectMediaMarkers"} {
		if !found[key] {
			t.Fatalf("expected scheduled task %s in %+v", key, taskList)
		}
	}
}
