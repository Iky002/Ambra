package pluginadmin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/marketplace"
)

func TestMarketplaceInstallRollbackOnCallbackErrorAndUninstallHook(t *testing.T) {
	wasmBytes := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	wasmSum := sha256.Sum256(wasmBytes)
	wasmHex := hex.EncodeToString(wasmSum[:])

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			_ = json.NewEncoder(w).Encode(marketplace.MarketplaceIndex{
				Name: "Rollback Repo",
				Plugins: []marketplace.CatalogPlugin{
					{
						ID:          "community.rollback",
						Name:        "Rollback Plugin",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/plugin.wasm",
						SHA256:      wasmHex,
					},
				},
			})
		case "/plugin.wasm":
			_, _ = w.Write(wasmBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	reg := plugins.NewRegistry()
	h := New(reg, nil)
	pluginsDir := t.TempDir()
	h.SetPluginsDir(pluginsDir)
	h.SetMarketplaceClient(marketplace.NewClient(marketplace.Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	}))

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	addBody, _ := json.Marshal(map[string]any{
		"name": "Rollback Repo",
		"url":  srv.URL + "/index.json",
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(addBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("add repo status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Failing onMarketplaceInstalled callback must return 500 AND roll back extracted dir.
	h.SetOnMarketplaceInstalled(func(string) error {
		return errors.New("compile failed")
	})
	instBody, _ := json.Marshal(map[string]any{
		"plugin_id":          "community.rollback",
		"accept_permissions": true,
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(instBody)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on callback failure, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(pluginsDir, "community.rollback")); !os.IsNotExist(err) {
		t.Fatalf("expected extracted plugin directory rolled back on callback error, stat err=%v", err)
	}

	// SetOnPluginUninstalled callback is invoked when uninstalling an external plugin.
	extPlugin := &testLifecyclePlugin{
		mf: plugins.Manifest{
			ID:      "community.uninst",
			Name:    "Uninst Plugin",
			Version: "1.0.0",
			BuiltIn: false,
			Enabled: true,
		},
	}
	reg.Register(extPlugin)
	var unloadedIDs []string
	h.SetOnPluginUninstalled(func(pluginID string) {
		unloadedIDs = append(unloadedIDs, pluginID)
	})
	if err := h.UninstallPlugin(context.Background(), "community.uninst"); err != nil {
		t.Fatalf("UninstallPlugin failed: %v", err)
	}
	if len(unloadedIDs) != 1 || unloadedIDs[0] != "community.uninst" {
		t.Fatalf("expected onPluginUninstalled called with community.uninst, got %v", unloadedIDs)
	}

	// Failed marketplace upgrade must return 500 AND preserve the previously working plugin directory on disk!
	h.SetOnMarketplaceInstalled(func(string) error { return nil })
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(instBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("initial install expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	markerPath := filepath.Join(pluginsDir, "community.rollback", "v1.marker")
	if err := os.WriteFile(markerPath, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	h.SetOnMarketplaceInstalled(func(string) error { return errors.New("upgrade reload failed") })
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(instBody)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed upgrade expected 500, got %d body=%s", rec.Code, rec.Body.String())
	}
	gotMarker, err := os.ReadFile(markerPath)
	if err != nil || string(gotMarker) != "keep-me" {
		t.Fatalf("expected previous plugin directory preserved after failed upgrade, marker=%q err=%v", string(gotMarker), err)
	}

	// UninstallPlugin must invoke onPluginUninstalled while still holding lifecycleMu
	// so a concurrent install cannot interleave before eviction completes.
	extPlugin2 := &testLifecyclePlugin{
		mf: plugins.Manifest{
			ID:      "community.uninst.lock",
			Name:    "Uninst Lock Plugin",
			Version: "1.0.0",
			BuiltIn: false,
			Enabled: true,
		},
	}
	reg.Register(extPlugin2)
	callbackEntered := make(chan struct{})
	callbackRelease := make(chan struct{})
	h.SetOnPluginUninstalled(func(string) {
		close(callbackEntered)
		<-callbackRelease
	})
	uninstDone := make(chan error, 1)
	go func() {
		uninstDone <- h.UninstallPlugin(context.Background(), "community.uninst.lock")
	}()
	<-callbackEntered
	if h.lifecycleMu.TryLock() {
		h.lifecycleMu.Unlock()
		close(callbackRelease)
		<-uninstDone
		t.Fatal("expected lifecycleMu to remain locked while onPluginUninstalled executes")
	}
	close(callbackRelease)
	if err := <-uninstDone; err != nil {
		t.Fatalf("UninstallPlugin failed: %v", err)
	}
}

type testLifecyclePlugin struct {
	mf plugins.Manifest
}

func (p *testLifecyclePlugin) Manifest() plugins.Manifest       { return p.mf }
func (p *testLifecyclePlugin) Configure(_ map[string]any) error { return nil }
