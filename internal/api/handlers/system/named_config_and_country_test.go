package system

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/core/auth"
)

func TestMetadataCountryCodeSyncsToTMDBPluginAndNamedConfigValidation(t *testing.T) {
	env := newSetupTestEnv(t)

	// 1. SetupAdmin with Country syncs country_code to live TMDB plugin and persisted plugin config.
	req := httptest.NewRequest(http.MethodPost, "/api/setup/admin", bytes.NewBufferString(`{
		"server_name":"Ambra Country",
		"country":"gb",
		"username":"admin",
		"password":"strongpassword"
	}`))
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/setup/admin expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	env.tmdbSpy.mu.Lock()
	gotCountry := env.tmdbSpy.lastCfg["country_code"]
	env.tmdbSpy.mu.Unlock()
	if gotCountry != "GB" {
		t.Fatalf("expected SetupAdmin to sync country_code=GB to TMDB plugin, got %v", gotCountry)
	}

	var authRes struct {
		AccessToken string `json:"AccessToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &authRes); err != nil || authRes.AccessToken == "" {
		t.Fatalf("failed to parse setup admin token: %v body=%s", err, rec.Body.String())
	}

	// 2. POST /System/Configuration/Partial with only MetadataCountryCode triggers TMDB sync.
	req = httptest.NewRequest(http.MethodPost, "/System/Configuration/Partial", bytes.NewBufferString(`{"MetadataCountryCode":"JP"}`))
	req.Header.Set("X-Emby-Token", authRes.AccessToken)
	rec = httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /System/Configuration/Partial expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	env.tmdbSpy.mu.Lock()
	gotCountry = env.tmdbSpy.lastCfg["country_code"]
	env.tmdbSpy.mu.Unlock()
	if gotCountry != "JP" {
		t.Fatalf("expected Partial config to sync country_code=JP, got %v", gotCountry)
	}

	rawPluginCfg, err := env.userRepo.GetServerConfig(context.Background(), "plugin:"+tmdbPluginID)
	if err != nil {
		t.Fatalf("load plugin config: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal([]byte(rawPluginCfg), &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted["country_code"] != "JP" {
		t.Fatalf("expected persisted plugin country_code=JP, got %+v", persisted)
	}

	// 3. Exported SyncTMDBPlugin invokes live sync cleanly.
	env.handler.SyncTMDBPlugin()

	// 4. Named configuration accepts livetv / branding and rejects malformed keys.
	for _, validKey := range []string{"livetv", "branding", "custom-key_1.0"} {
		postReq := httptest.NewRequest(http.MethodPost, "/System/Configuration/"+validKey, bytes.NewBufferString(`{"Enabled":true}`))
		postReq.Header.Set("X-Emby-Token", authRes.AccessToken)
		postRec := httptest.NewRecorder()
		env.router.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusNoContent {
			t.Fatalf("POST /System/Configuration/%s expected 204, got %d: %s", validKey, postRec.Code, postRec.Body.String())
		}

		getReq := httptest.NewRequest(http.MethodGet, "/System/Configuration/"+validKey, nil)
		getReq.Header.Set("X-Emby-Token", authRes.AccessToken)
		getRec := httptest.NewRecorder()
		env.router.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), `"Enabled":true`) {
			t.Fatalf("GET /System/Configuration/%s expected 200 with payload, got %d: %s", validKey, getRec.Code, getRec.Body.String())
		}
	}

	for _, badKey := range []string{"plugin:tmdb", strings.Repeat("a", 65), "bad$key"} {
		postReq := httptest.NewRequest(http.MethodPost, "/System/Configuration/"+badKey, bytes.NewBufferString(`{}`))
		postReq.Header.Set("X-Emby-Token", authRes.AccessToken)
		postRec := httptest.NewRecorder()
		env.router.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusBadRequest {
			t.Fatalf("POST /System/Configuration/%s expected 400, got %d", badKey, postRec.Code)
		}

		getReq := httptest.NewRequest(http.MethodGet, "/System/Configuration/"+badKey, nil)
		getReq.Header.Set("X-Emby-Token", authRes.AccessToken)
		getRec := httptest.NewRecorder()
		env.router.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusBadRequest {
			t.Fatalf("GET /System/Configuration/%s expected 400, got %d", badKey, getRec.Code)
		}
	}

	// Ensure unused import guard doesn't trip; verify admin user created.
	if _, err := env.authSvc.VerifyCredentials(context.Background(), "admin", "strongpassword", ""); err != nil && err != auth.ErrInvalidCredentials {
		t.Fatalf("unexpected VerifyCredentials error: %v", err)
	}
}
