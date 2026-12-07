package cloudsync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/httpx"
	corecloud "github.com/ambra-media/ambra/internal/core/cloudsync"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func setupHandlerTest(t *testing.T) (*http.ServeMux, *corecloud.Service) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "handler.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	svc := corecloud.NewService(st)
	h := New(svc)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		RequireAuth: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test-Role") == "" {
					httpx.Error(w, http.StatusUnauthorized, "unauthorized")
					return
				}
				next.ServeHTTP(w, r)
			})
		},
		RequireAdmin: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				role := r.Header.Get("X-Test-Role")
				if role == "" {
					httpx.Error(w, http.StatusUnauthorized, "unauthorized")
					return
				}
				if role != "admin" {
					httpx.Error(w, http.StatusForbidden, "admin required")
					return
				}
				next.ServeHTTP(w, r)
			})
		},
	})
	return mux, svc
}

func doReq(t *testing.T, mux *http.ServeMux, method, target, role string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	switch v := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(v))
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if role != "" {
		req.Header.Set("X-Test-Role", role)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestHandler_AdminOnlyRBAC(t *testing.T) {
	mux, _ := setupHandlerTest(t)

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/admin/cloud-mounts"},
		{http.MethodPost, "/api/admin/cloud-mounts"},
		{http.MethodDelete, "/api/admin/cloud-mounts/some-id"},
		{http.MethodPost, "/api/admin/cloud-mounts/some-id/sync"},
		{http.MethodPost, "/api/admin/cloud-mounts/browse"},
	}

	for _, rt := range routes {
		recUnauth := doReq(t, mux, rt.method, rt.path, "", nil)
		if recUnauth.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s unauthenticated: expected 401, got %d", rt.method, rt.path, recUnauth.Code)
		}
		recUser := doReq(t, mux, rt.method, rt.path, "user", nil)
		if recUser.Code != http.StatusForbidden {
			t.Fatalf("%s %s non-admin: expected 403, got %d", rt.method, rt.path, recUser.Code)
		}
	}
}

func TestHandler_CRUD_Browse_Sync_And_SecretMasking(t *testing.T) {
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "nas" || pass != "topsecret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprint(w, `<?xml version="1.0"?>
<D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
  <D:response><D:href>/dav/Film.mkv</D:href><D:propstat><D:prop><D:getcontentlength>42</D:getcontentlength></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
	}))
	defer davSrv.Close()

	mux, _ := setupHandlerTest(t)
	strmDir := filepath.Join(t.TempDir(), "strm")

	// 1. Initial GET returns empty list
	rec := doReq(t, mux, http.MethodGet, "/api/admin/cloud-mounts", "admin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET mounts: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Mounts []corecloud.MountConfig `json:"mounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Mounts) != 0 {
		t.Fatalf("expected empty mounts list, got %s err=%v", rec.Body.String(), err)
	}

	// 2. POST create mount (omitting allow_private_lan and delete_orphans -> default true)
	createPayload := map[string]any{
		"name":           "NAS WebDAV",
		"provider":       "webdav",
		"enabled":        true,
		"base_url":       davSrv.URL + "/dav",
		"remote_path":    "/",
		"username":       "nas",
		"password":       "topsecret",
		"token":          "tok123",
		"local_strm_dir": strmDir,
	}
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts", "admin", createPayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST create: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created corecloud.MountConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ID == "" || created.Password != corecloud.MaskedSecret || created.Token != corecloud.MaskedSecret {
		t.Fatalf("expected masked secrets & generated ID, got %+v", created)
	}
	if !created.AllowPrivateLAN || !created.DeleteOrphans {
		t.Fatalf("expected default true for allow_private_lan & delete_orphans, got %+v", created)
	}
	if strings.Contains(rec.Body.String(), "topsecret") || strings.Contains(rec.Body.String(), "tok123") {
		t.Fatalf("secret leaked in POST response: %s", rec.Body.String())
	}

	// 3. POST update with masked password -> secret preserved
	falseVal := false
	updatePayload := map[string]any{
		"id":                created.ID,
		"name":              "NAS WebDAV Renamed",
		"provider":          "webdav",
		"enabled":           true,
		"base_url":          davSrv.URL + "/dav",
		"remote_path":       "/",
		"username":          "nas",
		"password":          corecloud.MaskedSecret,
		"token":             "",
		"local_strm_dir":    strmDir,
		"allow_private_lan": true,
		"delete_orphans":    falseVal,
	}
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts", "admin", updatePayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST update: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated corecloud.MountConfig
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.DeleteOrphans {
		t.Fatalf("expected delete_orphans=false after explicit update")
	}

	// 4. GET mounts masks secrets
	rec = doReq(t, mux, http.MethodGet, "/api/admin/cloud-mounts", "admin", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "topsecret") {
		t.Fatalf("GET mounts failed or leaked secret: %d %s", rec.Code, rec.Body.String())
	}

	// 5. POST browse using saved mount_id (proves preserved real password works!)
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/browse", "admin", map[string]any{
		"mount_id": created.ID,
		"path":     "/",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST browse: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var browseResp struct {
		Entries []corecloud.RemoteEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &browseResp); err != nil || len(browseResp.Entries) != 1 {
		t.Fatalf("expected 1 browsed entry, got %s err=%v", rec.Body.String(), err)
	}

	// 6. POST sync
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/"+created.ID+"/sync", "admin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST sync: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var stats corecloud.SyncStats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil || stats.Created != 1 {
		t.Fatalf("expected 1 created strm, got %+v err=%v", stats, err)
	}
	if _, err := os.Stat(filepath.Join(strmDir, "Film.strm")); err != nil {
		t.Fatalf("expected Film.strm on disk: %v", err)
	}

	// 7. DELETE mount
	rec = doReq(t, mux, http.MethodDelete, "/api/admin/cloud-mounts/"+created.ID, "admin", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE mount: expected 204, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, http.MethodDelete, "/api/admin/cloud-mounts/"+created.ID, "admin", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE: expected 404, got %d", rec.Code)
	}
}

func TestHandler_ErrorResponsesAndFallbackAuth(t *testing.T) {
	mux, _ := setupHandlerTest(t)

	// Invalid JSON on POST mount & browse -> 400
	rec := doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts", "admin", "{bad-json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad mount json, got %d", rec.Code)
	}
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/browse", "admin", "{bad-json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad browse json, got %d", rec.Code)
	}

	// Oversized body -> 413
	huge := `{"name":"` + strings.Repeat("a", int(httpx.DefaultMaxJSONBodyBytes)+16) + `"}`
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts", "admin", huge)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized mount body, got %d", rec.Code)
	}
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/browse", "admin", huge)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized browse body, got %d", rec.Code)
	}

	// Validation error -> 400
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts", "admin", map[string]any{
		"name":     "Bad",
		"provider": "webdav",
		"base_url": "ftp://invalid",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid config, got %d", rec.Code)
	}

	// Sync nonexistent -> 404
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/does-not-exist/sync", "admin", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent sync, got %d", rec.Code)
	}

	// Browse unreachable/bad remote -> 502
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer deadSrv.Close()
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/browse", "admin", map[string]any{
		"provider": "alist",
		"base_url": deadSrv.URL,
		"path":     "/",
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for remote failure, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Passthrough fallback when AuthFuncs fields are nil
	dbPath := filepath.Join(t.TempDir(), "passthrough.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mux2 := http.NewServeMux()
	New(corecloud.NewService(st)).RegisterRoutes(mux2, AuthFuncs{})
	rec = doReq(t, mux2, http.MethodGet, "/api/admin/cloud-mounts", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with passthrough auth, got %d", rec.Code)
	}

	// Whitespace Id on DELETE and sync -> 400
	rec = doReq(t, mux, http.MethodDelete, "/api/admin/cloud-mounts/%20", "admin", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for blank delete Id, got %d", rec.Code)
	}
	rec = doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/%20/sync", "admin", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for blank sync Id, got %d", rec.Code)
	}

	// ListMounts backend error -> 502
	muxErr := http.NewServeMux()
	New(corecloud.NewService(nil)).RegisterRoutes(muxErr, AuthFuncs{})
	rec = doReq(t, muxErr, http.MethodGet, "/api/admin/cloud-mounts", "", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for nil store ListMounts, got %d", rec.Code)
	}
}

func TestHandler_SyncInProgressConflict(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":0,"content":[]}}`)
	}))
	defer slowSrv.Close()

	mux, _ := setupHandlerTest(t)
	rec := doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts", "admin", map[string]any{
		"name":           "Slow Mount",
		"provider":       "alist",
		"base_url":       slowSrv.URL,
		"remote_path":    "/",
		"local_strm_dir": filepath.Join(t.TempDir(), "slow-strm"),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create mount: %d %s", rec.Code, rec.Body.String())
	}
	var created corecloud.MountConfig
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	done := make(chan int, 1)
	go func() {
		r1 := doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/"+created.ID+"/sync", "admin", nil)
		done <- r1.Code
	}()

	<-started

	rec2 := doReq(t, mux, http.MethodPost, "/api/admin/cloud-mounts/"+created.ID+"/sync", "admin", nil)
	if rec2.Code != http.StatusConflict {
		close(release)
		t.Fatalf("expected 409 Conflict for concurrent sync, got %d body=%s", rec2.Code, rec2.Body.String())
	}

	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("expected first sync 200 OK, got %d", code)
	}
}


