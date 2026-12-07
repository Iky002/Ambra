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
