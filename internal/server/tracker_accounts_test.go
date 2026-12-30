package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSimklAndWeTrakrPersonalBindingAPIAndGlobalAvailability(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.EnableDLNA = false
	srv, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	tokens := make(map[string]string)
	ids := make(map[string]string)
	for _, name := range []string{"admin", "alice", "bob"} {
		u, err := srv.Auth.CreateUser(ctx, name, "test-password", name == "admin")
		if err != nil {
			t.Fatal(err)
		}
		res, err := srv.Auth.AuthenticateByName(ctx, name, "test-password", "", auth.ClientInfo{DeviceID: name})
		if err != nil {
			t.Fatal(err)
		}
		tokens[name], ids[name] = res.AccessToken, u.ID
	}

	request := func(method, path, token, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Emby-Token", token)
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}

	for _, tc := range []struct {
		name     string
		pluginID string
		personal string
		lower    string
	}{
		{name: "Simkl", pluginID: "ambra.builtin.simkl", personal: "/emby/Users/Me/Simkl", lower: "/emby/users/me/simkl"},
		{name: "WeTrakr", pluginID: "ambra.builtin.wetrakr", personal: "/emby/Users/Me/WeTrakr", lower: "/emby/users/me/wetrakr"},
	} {
		global := "/emby/Plugins/" + tc.pluginID + "/Configuration"

		// Unauthenticated -> 401; disabled plugin -> 403; non-admin plugin config -> 403.
		request("GET", tc.personal, "", "", 401)
		request("POST", tc.personal, tokens["alice"], `{"ClientId":"alice-app","AccessToken":"alice-secret"}`, 403)
		request("POST", global, tokens["alice"], `{"enabled":true}`, 403)

		// Admin enables plugin; FilterServerConfig must strip access_token and base_url.
		request("POST", global, tokens["admin"], `{"enabled":true,"access_token":"strip-me","base_url":"https://attacker.invalid"}`, 200)
		gl := request("GET", global, tokens["admin"], "", 200)
		if strings.Contains(gl.Body.String(), "token") || strings.Contains(gl.Body.String(), "base_url") {
			t.Fatalf("%s global config leaked restricted fields: %s", tc.name, gl.Body.String())
		}

		// Per-user bindings stay isolated and never echo tokens.
		aliceResp := request("POST", tc.personal, tokens["alice"], `{"ClientId":"alice-app","AccessToken":"alice-secret","SyncWatched":false}`, 200)
		if strings.Contains(aliceResp.Body.String(), "alice-secret") {
			t.Fatalf("%s response leaked token: %s", tc.name, aliceResp.Body.String())
		}
		request("POST", tc.personal, tokens["bob"], `{"ClientId":"bob-app","AccessToken":"bob-secret"}`, 200)

		// Case-insensitive Emby route normalization works.
		lowerResp := request("GET", tc.lower, tokens["alice"], "", 200)
		var status struct {
			Enabled          bool   `json:"Enabled"`
			Configured       bool   `json:"Configured"`
			ClientID         string `json:"ClientId"`
			ScrobblePlayback bool   `json:"ScrobblePlayback"`
			SyncWatched      bool   `json:"SyncWatched"`
		}
		if err := json.Unmarshal(lowerResp.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if !status.Enabled || !status.Configured || status.ClientID != "alice-app" || !status.ScrobblePlayback || status.SyncWatched {
			t.Fatalf("%s unexpected status: %+v", tc.name, status)
		}

		// Lowercase device token route resolves cleanly (returns expired when no flow started).
		dtResp := request("POST", tc.lower+"/devicetoken", tokens["alice"], "", 200)
		if !strings.Contains(dtResp.Body.String(), `"expired"`) {
			t.Fatalf("%s expected expired on idle devicetoken poll, got %s", tc.name, dtResp.Body.String())
		}

		// Admin disabling plugin blocks saves but preserves disconnect.
		request("POST", global, tokens["admin"], `{"enabled":false}`, 200)
		request("POST", tc.personal, tokens["bob"], `{"SyncWatched":false}`, 403)
		request("DELETE", tc.personal, tokens["alice"], "", 204)
	}

	// Restart persistence check for Bob's bindings and global disabled state.
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()

	repo := sqlite.NewUserRepo(restarted.Store)
	if sc, err := repo.GetUserSimklConfig(ctx, ids["bob"]); err != nil || sc == nil || sc.AccessToken != "bob-secret" {
		t.Fatalf("Bob Simkl binding did not survive restart: %+v %v", sc, err)
	}
	if sc, err := repo.GetUserSimklConfig(ctx, ids["alice"]); err != nil || sc != nil {
		t.Fatalf("Alice Simkl disconnect did not survive restart: %+v %v", sc, err)
	}
	if wc, err := repo.GetUserWeTrakrConfig(ctx, ids["bob"]); err != nil || wc == nil || wc.AccessToken != "bob-secret" {
		t.Fatalf("Bob WeTrakr binding did not survive restart: %+v %v", wc, err)
	}
	if wc, err := repo.GetUserWeTrakrConfig(ctx, ids["alice"]); err != nil || wc != nil {
		t.Fatalf("Alice WeTrakr disconnect did not survive restart: %+v %v", wc, err)
	}
}
