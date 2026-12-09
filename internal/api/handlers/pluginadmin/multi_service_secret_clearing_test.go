package pluginadmin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/arr"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestMultiServiceURLHostChangeClearsOnlyMatchingServiceSecrets(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pluginadmin_multi.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg := plugins.NewRegistry()
	arrPlug := arr.New()
	reg.Register(arrPlug)

	h := New(reg, st)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	postCfg := func(payload map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/Plugins/arr/Configuration", bytes.NewReader(raw))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// Initial configuration for Sonarr, Radarr, and qBittorrent.
	rr := postCfg(map[string]any{
		"Enabled":             true,
		"SonarrUrl":           "https://192.168.1.10:8989",
		"SonarrApiKey":        "sonarr-secret-1",
		"RadarrUrl":           "https://192.168.1.11:7878",
		"RadarrApiKey":        "radarr-secret-1",
		"QBittorrentUrl":      "http://192.168.1.12:8080",
		"QBittorrentUsername": "admin",
		"QBittorrentPassword": "qb-password-1",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("initial configure failed: %d %s", rr.Code, rr.Body.String())
	}

	// Change ONLY RadarrUrl host while sending masked placeholders for all secrets:
	// RadarrApiKey MUST be cleared, while SonarrApiKey and QBittorrentPassword MUST be preserved!
	rr = postCfg(map[string]any{
		"SonarrUrl":           "https://192.168.1.10:8989",
		"SonarrApiKey":        maskedSecret,
		"RadarrUrl":           "https://192.168.1.99:7878",
		"RadarrApiKey":        maskedSecret,
		"QBittorrentUrl":      "http://192.168.1.12:8080",
		"QBittorrentPassword": maskedSecret,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("radarr host change failed: %d %s", rr.Code, rr.Body.String())
	}

	live := arrPlug.Config()
	if live["RadarrApiKey"] != "" {
		t.Fatalf("expected RadarrApiKey cleared after RadarrUrl host change, got %q", live["RadarrApiKey"])
	}
	if live["SonarrApiKey"] != "sonarr-secret-1" {
		t.Fatalf("expected SonarrApiKey preserved, got %q", live["SonarrApiKey"])
	}
	if live["QBittorrentPassword"] != "qb-password-1" {
		t.Fatalf("expected QBittorrentPassword preserved, got %q", live["QBittorrentPassword"])
	}

	// HTTPS -> HTTP downgrade on SonarrUrl clears SonarrApiKey while preserving QBittorrentPassword.
	rr = postCfg(map[string]any{
		"SonarrUrl":           "http://192.168.1.10:8989",
		"SonarrApiKey":        maskedSecret,
		"QBittorrentPassword": maskedSecret,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("sonarr downgrade failed: %d %s", rr.Code, rr.Body.String())
	}
	live = arrPlug.Config()
	if live["SonarrApiKey"] != "" {
		t.Fatalf("expected SonarrApiKey cleared on HTTPS->HTTP downgrade, got %q", live["SonarrApiKey"])
	}
	if live["QBittorrentPassword"] != "qb-password-1" {
		t.Fatalf("expected QBittorrentPassword preserved on SonarrUrl downgrade, got %q", live["QBittorrentPassword"])
	}
}

func TestChangedURLHostPrefixesAndStripHelpers(t *testing.T) {
	// Generic BaseUrl change triggers clearAll = true.
	clearAll, pfxs := changedURLHostPrefixes(
		map[string]any{"BaseUrl": "https://api.example.com"},
		map[string]any{"BaseUrl": "https://evil.example.com"},
	)
	if !clearAll || len(pfxs) != 0 {
		t.Fatalf("expected clearAll=true for generic BaseUrl change, got clearAll=%v pfxs=%v", clearAll, pfxs)
	}

	// Prefixed URL change triggers only that prefix.
	clearAll, pfxs = changedURLHostPrefixes(
		map[string]any{"RadarrUrl": "http://10.0.0.1:7878", "SonarrUrl": "http://10.0.0.2:8989"},
		map[string]any{"RadarrUrl": "http://10.0.0.9:7878"},
	)
	if clearAll || !pfxs["radarr"] || len(pfxs) != 1 {
		t.Fatalf("expected only radarr prefix, got clearAll=%v pfxs=%v", clearAll, pfxs)
	}

	// stripSensitiveKeysForPrefixes handles nested maps & slices.
	cleaned, cleared := stripSensitiveKeysForPrefixes(map[string]any{
		"RadarrApiKey":        "rad-k",
		"SonarrApiKey":        "son-k",
		"QBittorrentPassword": "qb-p",
		"nested": map[string]any{
			"RadarrToken": "rad-t",
			"SonarrToken": "son-t",
		},
		"list": []any{
			map[string]any{"RadarrSecret": "rad-s", "SonarrSecret": "son-s"},
			[]any{map[string]any{"RadarrKey": "rad-k2"}},
			"plain",
		},
	}, map[string]bool{"radarr": true})

	if _, exists := cleaned["RadarrApiKey"]; exists {
		t.Fatal("expected RadarrApiKey stripped")
	}
	if cleaned["SonarrApiKey"] != "son-k" || cleaned["QBittorrentPassword"] != "qb-p" {
		t.Fatalf("expected non-matching secrets preserved: %+v", cleaned)
	}
	if len(cleared) != 4 {
		t.Fatalf("expected 4 radarr secrets cleared across top-level/nested/slice, got %v", cleared)
	}
}

type nestedDefaultsCapturePlugin struct {
	id       string
	defaults map[string]any
	lastCfg  map[string]any
}

func (p *nestedDefaultsCapturePlugin) Manifest() plugins.Manifest {
	return plugins.Manifest{ID: p.id, Name: p.id, Enabled: true}
}

func (p *nestedDefaultsCapturePlugin) DefaultConfig() map[string]any {
	return cloneMap(p.defaults)
}

func (p *nestedDefaultsCapturePlugin) Configure(cfg map[string]any) error {
	p.lastCfg = cloneMap(cfg)
	return nil
}

func TestStartupSecretsSliceURLDetectionAndNestedClearedPaths(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pluginadmin_nested_clear.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 1. Startup-configured secrets in DefaultConfig() (with empty SQLite prev) MUST be cleared
	//    at their actual nested paths inside cfgForConfigure on URL host change (NOT flattened!).
	startupPlug := &nestedDefaultsCapturePlugin{
		id: "ext.startup.nested",
		defaults: map[string]any{
			"base_url": "https://api.origin.example.com/v1",
			"api_key":  "startup-top-secret",
			"auth": map[string]any{
				"client_secret": "startup-nested-secret",
			},
			"providers": []any{
				map[string]any{
					"name":      "p0",
					"endpoint":  "https://provider.origin.example.com",
					"api_token": "startup-slice-secret",
				},
			},
		},
	}

	reg := plugins.NewRegistry()
	reg.Register(startupPlug)
	h := New(reg, st)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	post := func(payload map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/Plugins/ext.startup.nested/Configuration", bytes.NewReader(raw)))
		return rr
	}

	// Change ONLY base_url while SQLite prev is still empty -> startup top-level and nested auth secret MUST be cleared at their actual paths!
	rr := post(map[string]any{
		"base_url": "https://93.184.216.34/v1",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("startup host change failed: %d %s", rr.Code, rr.Body.String())
	}
	if startupPlug.lastCfg["api_key"] != "" {
		t.Fatalf("expected startup api_key cleared to empty string, got %#v", startupPlug.lastCfg["api_key"])
	}
	if _, flattened := startupPlug.lastCfg["client_secret"]; flattened {
		t.Fatalf("nested client_secret must NOT be flattened at top level: %+v", startupPlug.lastCfg)
	}
	authObj, ok := startupPlug.lastCfg["auth"].(map[string]any)
	if !ok || authObj["client_secret"] != "" {
		t.Fatalf("expected auth.client_secret cleared at nested path, got %#v", startupPlug.lastCfg["auth"])
	}

	// 2. Save slice-of-maps providers with endpoint + api_token, then change ONLY providers[0].endpoint host
	//    (omitting api_token): changedURLHostPrefixes MUST detect the slice URL host change and clear
	//    providers[0].api_token at its nested slice path WITHOUT flattening api_token at top level!
	rr = post(map[string]any{
		"base_url": "https://93.184.216.34/v1",
		"providers": []any{
			map[string]any{
				"name":      "p0",
				"endpoint":  "https://provider.origin.example.com",
				"api_token": "real-slice-token",
			},
		},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("seed slice providers failed: %d %s", rr.Code, rr.Body.String())
	}

	// Same-host update preserves slice token
	rr = post(map[string]any{
		"providers": []any{
			map[string]any{
				"name":      "p0",
				"endpoint":  "https://provider.origin.example.com/v2",
				"api_token": maskedSecret,
			},
		},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("same-host slice update failed: %d %s", rr.Code, rr.Body.String())
	}
	provsSame := startupPlug.lastCfg["providers"].([]any)
	if provsSame[0].(map[string]any)["api_token"] != "real-slice-token" {
		t.Fatalf("expected slice token preserved on same-host update, got %+v", provsSame[0])
	}

	// Host change inside providers[0].endpoint clears providers[0].api_token at nested path (not top level)!
	rr = post(map[string]any{
		"providers": []any{
			map[string]any{
				"name":     "p0",
				"endpoint": "https://evil.attacker.example.com",
			},
		},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("slice host change failed: %d %s", rr.Code, rr.Body.String())
	}
	if _, flattened := startupPlug.lastCfg["api_token"]; flattened {
		t.Fatalf("slice api_token must NOT be flattened at top level: %+v", startupPlug.lastCfg)
	}
	provsChanged := startupPlug.lastCfg["providers"].([]any)
	if provsChanged[0].(map[string]any)["api_token"] != "" {
		t.Fatalf("expected providers[0].api_token cleared to empty string at nested path, got %+v", provsChanged[0])
	}

	// 3. Direct helper tests for nested slices-of-slices URL change detection & seedDefaultURLHostKeys slices
	clearAll, _ := changedURLHostPrefixes(
		map[string]any{
			"matrix": []any{
				[]any{map[string]any{"endpoint": "https://a.example.com"}},
			},
		},
		map[string]any{
			"matrix": []any{
				[]any{map[string]any{"endpoint": "http://a.example.com"}}, // HTTPS -> HTTP downgrade inside nested slice
			},
		},
	)
	if !clearAll {
		t.Fatal("expected nested slice HTTPS->HTTP downgrade to trigger clearAll=true")
	}

	seeded := seedDefaultURLHostKeys(
		map[string]any{
			"providers": []any{
				map[string]any{"endpoint": "https://default.example.com"},
				[]any{map[string]any{"endpoint": "https://nested.example.com"}},
			},
		},
		map[string]any{
			"providers": []any{
				map[string]any{"name": "p0"},
				[]any{map[string]any{"name": "p1"}},
				"extra",
			},
		},
	)
	seededProvs := seeded["providers"].([]any)
	if seededProvs[0].(map[string]any)["endpoint"] != "https://default.example.com" {
		t.Fatalf("expected seeded slice default endpoint, got %+v", seededProvs)
	}
	if seededProvs[1].([]any)[0].(map[string]any)["endpoint"] != "https://nested.example.com" {
		t.Fatalf("expected seeded nested slice default endpoint, got %+v", seededProvs)
	}
}
