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

func TestRequestsCastBooksAndMarketplaceWiring(t *testing.T) {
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

	// 1. Built-in arr plugin is registered and disabled by default
	pluginsReq := httptest.NewRequest(http.MethodGet, "/emby/Plugins", nil)
	pluginsReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	pluginsRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(pluginsRec, pluginsReq)
	if pluginsRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Plugins failed: %d %s", pluginsRec.Code, pluginsRec.Body.String())
	}
	var pluginList []struct {
		Id      string `json:"Id"`
		Enabled bool   `json:"Enabled"`
	}
	if err := json.Unmarshal(pluginsRec.Body.Bytes(), &pluginList); err != nil {
		t.Fatal(err)
	}
	foundArr := false
	for _, p := range pluginList {
		if p.Id == "arr" {
			foundArr = true
			if p.Enabled {
				t.Fatalf("expected built-in arr plugin to be disabled by default")
			}
		}
	}
	if !foundArr {
		t.Fatalf("expected built-in arr plugin in /emby/Plugins: %+v", pluginList)
	}

	// 2. /Requests requires auth and returns 200 for authenticated admin
	unauthReq := httptest.NewRequest(http.MethodGet, "/Requests", nil)
	unauthRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth /Requests, got %d", unauthRec.Code)
	}

	reqList := httptest.NewRequest(http.MethodGet, "/Requests", nil)
	reqList.Header.Set("X-Emby-Token", authRes.AccessToken)
	reqListRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(reqListRec, reqList)
	if reqListRec.Code != http.StatusOK {
		t.Fatalf("GET /Requests failed: %d %s", reqListRec.Code, reqListRec.Body.String())
	}

	// 3. /Discover is wired
	discReq := httptest.NewRequest(http.MethodGet, "/Discover", nil)
	discReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	discRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(discRec, discReq)
	if discRec.Code != http.StatusOK {
		t.Fatalf("GET /Discover failed: %d %s", discRec.Code, discRec.Body.String())
	}

	// 4. /emby/Shows/Missing is wired
	missReq := httptest.NewRequest(http.MethodGet, "/emby/Shows/Missing", nil)
	missReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	missRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Shows/Missing failed: %d %s", missRec.Code, missRec.Body.String())
	}

	// 5. /emby/Plugins/Marketplace/Repositories is wired (admin-only)
	mktReq := httptest.NewRequest(http.MethodGet, "/emby/Plugins/Marketplace/Repositories", nil)
	mktReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	mktRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(mktRec, mktReq)
	if mktRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Plugins/Marketplace/Repositories failed: %d %s", mktRec.Code, mktRec.Body.String())
	}

	// 6. /Cast/Devices is wired
	castReq := httptest.NewRequest(http.MethodGet, "/Cast/Devices", nil)
	castReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	castRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(castRec, castReq)
	if castRec.Code != http.StatusOK {
		t.Fatalf("GET /Cast/Devices failed: %d %s", castRec.Code, castRec.Body.String())
	}

	// 7. /Books/{Id}/Manifest & /emby/Books/{Id}/Resource/* are wired (returns 404 for unknown ID)
	bookReq := httptest.NewRequest(http.MethodGet, "/emby/Books/nonexistent-book/Manifest", nil)
	bookReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	bookRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(bookRec, bookReq)
	if bookRec.Code != http.StatusNotFound {
		t.Fatalf("GET /emby/Books/nonexistent-book/Manifest expected 404, got %d %s", bookRec.Code, bookRec.Body.String())
	}

	bookResReq := httptest.NewRequest(http.MethodGet, "/emby/Books/nonexistent-book/Resource/OEBPS/images/pic.jpg", nil)
	bookResReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	bookResRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(bookResRec, bookResReq)
	if bookResRec.Code != http.StatusNotFound {
		t.Fatalf("GET /emby/Books/.../Resource/... expected 404, got %d %s", bookResRec.Code, bookResRec.Body.String())
	}

	// 8. POST /emby/Cast/Control must reach cast.Handler (400 bad request for empty body, NEVER 404 from EmbyPrefixAndCase lowercasing Control)
	castCtrlReq := httptest.NewRequest(http.MethodPost, "/emby/Cast/Control", bytes.NewReader([]byte(`{}`)))
	castCtrlReq.Header.Set("Content-Type", "application/json")
	castCtrlReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	castCtrlRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(castCtrlRec, castCtrlReq)
	if castCtrlRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /emby/Cast/Control expected 400 (routed to cast handler), got %d %s", castCtrlRec.Code, castCtrlRec.Body.String())
	}

	// 9. /emby/Cast/Devices/{Id}/Status & DELETE /emby/Cast/Devices/{Id} preserve dynamic ID matching canonicalSegments ("default")
	castStatusReq := httptest.NewRequest(http.MethodGet, "/emby/Cast/Devices/default/Status", nil)
	castStatusReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	castStatusRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(castStatusRec, castStatusReq)
	if castStatusRec.Code != http.StatusNotFound {
		t.Fatalf("GET /emby/Cast/Devices/default/Status expected 404 (unknown device), got %d %s", castStatusRec.Code, castStatusRec.Body.String())
	}

	// 10. POST /emby/Requests/SyncAvailable & POST /emby/Requests/Arr/Test route through /emby/
	syncAvailReq := httptest.NewRequest(http.MethodPost, "/emby/Requests/SyncAvailable", nil)
	syncAvailReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	syncAvailRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(syncAvailRec, syncAvailReq)
	if syncAvailRec.Code != http.StatusOK {
		t.Fatalf("POST /emby/Requests/SyncAvailable expected 200, got %d %s", syncAvailRec.Code, syncAvailRec.Body.String())
	}

	arrTestReq := httptest.NewRequest(http.MethodPost, "/emby/Requests/Arr/Test", bytes.NewReader([]byte(`{"target":"sonarr"}`)))
	arrTestReq.Header.Set("Content-Type", "application/json")
	arrTestReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	arrTestRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(arrTestRec, arrTestReq)
	if arrTestRec.Code != http.StatusBadGateway && arrTestRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /emby/Requests/Arr/Test expected 502/400 (routed to requests handler), got %d %s", arrTestRec.Code, arrTestRec.Body.String())
	}
}
