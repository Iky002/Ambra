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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/marketplace"
	"github.com/ambra-media/ambra/internal/plugins/tmdb"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestMarketplaceEndpointsLifecycleAndSecurity(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "marketplace.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	wasmBytes := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	wasmSum := sha256.Sum256(wasmBytes)
	wasmHex := hex.EncodeToString(wasmSum[:])

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			_ = json.NewEncoder(w).Encode(marketplace.MarketplaceIndex{
				Name: "Community",
				Plugins: []marketplace.CatalogPlugin{
					{
						ID:          "community.meta",
						Name:        "Community Meta",
						Version:     "1.0.0",
						Description: "Test wasm plugin",
						Runtime:     "wasm",
						Kinds:       []string{"metadata"},
						Permissions: []string{"network:api.example.com"},
						DownloadURL: srvURL + "/community.wasm",
						SHA256:      wasmHex,
					},
					{
						ID:          "community.badhash",
						Name:        "Bad Hash",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/community.wasm",
						SHA256:      strings.Repeat("a", 64),
					},
				},
			})
		case "/community.wasm":
			_, _ = w.Write(wasmBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	reg := plugins.NewRegistry()
	reg.Register(tmdb.New("", "en-US"))

	pluginsDir := filepath.Join(tmp, "plugins")
	h := New(reg, store)
	h.SetPluginsDir(pluginsDir)
	h.SetMarketplaceClient(marketplace.NewClient(marketplace.Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	}))

	var installedCallbackDir string
	h.SetOnMarketplaceInstalled(func(pluginDir string) error {
		installedCallbackDir = pluginDir
		return nil
	})

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Initially empty repositories
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Plugins/Marketplace/Repositories", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET Repositories status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Add repository validation errors
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", strings.NewReader(`{bad`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad json, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", strings.NewReader(`{"name":"","url":"`+srvURL+`/index.json"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty name, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", strings.NewReader(`{"name":"SSRF","url":"http://169.254.169.254/index.json"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SSRF url, got %d", rec.Code)
	}

	// 3. Add valid repository
	addBody, _ := json.Marshal(map[string]any{"name": "Community", "url": srvURL + "/index.json"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(addBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST Repositories status=%d body=%s", rec.Code, rec.Body.String())
	}
	var addResp struct {
		Repository marketplace.Repository `json:"repository"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &addResp)
	if addResp.Repository.ID == "" || !addResp.Repository.Enabled {
		t.Fatalf("unexpected repo response: %+v", addResp.Repository)
	}

	// Duplicate URL returns 409
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(addBody)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate repo, got %d", rec.Code)
	}

	// 4. Fetch Catalog
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Plugins/Marketplace/Catalog", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET Catalog status=%d body=%s", rec.Code, rec.Body.String())
	}
	var catResp struct {
		Plugins      []marketplace.CatalogPlugin `json:"plugins"`
		Repositories []marketplace.Repository    `json:"repositories"`
		Errors       []string                    `json:"errors"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &catResp)
	if len(catResp.Plugins) != 2 || len(catResp.Repositories) != 1 || len(catResp.Errors) != 0 {
		t.Fatalf("unexpected catalog response: %+v", catResp)
	}

	// 5. Install validation & security checks
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"invalid-json", `{bad`, http.StatusBadRequest},
		{"bad-id", `{"plugin_id":"../evil"}`, http.StatusBadRequest},
		{"builtin-id", `{"plugin_id":"ambra.builtin.tmdb","accept_permissions":true}`, http.StatusForbidden},
		{"missing-repo", `{"plugin_id":"community.meta","repository_id":"nope","accept_permissions":true}`, http.StatusNotFound},
		{"missing-plugin", `{"plugin_id":"does.not.exist","accept_permissions":true}`, http.StatusNotFound},
		{"permissions-not-accepted", `{"plugin_id":"community.meta","accept_permissions":false}`, http.StatusBadRequest},
		{"sha256-mismatch", `{"plugin_id":"community.badhash","accept_permissions":true}`, http.StatusBadRequest},
	} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", strings.NewReader(tc.body)))
		if rec.Code != tc.want {
			t.Fatalf("%s: expected status %d, got %d body=%s", tc.name, tc.want, rec.Code, rec.Body.String())
		}
	}

	// 6. Successful install
	instBody, _ := json.Marshal(map[string]any{
		"plugin_id":          "community.meta",
		"repository_id":      addResp.Repository.ID,
		"accept_permissions": true,
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(instBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST Install status=%d body=%s", rec.Code, rec.Body.String())
	}
	if installedCallbackDir != filepath.Join(pluginsDir, "community.meta") {
		t.Fatalf("expected callback dir %q, got %q", filepath.Join(pluginsDir, "community.meta"), installedCallbackDir)
	}
	if _, err := os.Stat(filepath.Join(installedCallbackDir, "manifest.json")); err != nil {
		t.Fatalf("expected manifest.json installed: %v", err)
	}

	// 7. Callback error returns 500
	h.SetOnMarketplaceInstalled(func(string) error { return errors.New("reload failed") })
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(instBody)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when callback fails, got %d", rec.Code)
	}
	h.SetOnMarketplaceInstalled(nil)

	// 8. Delete repository (204, then 404)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/Plugins/Marketplace/Repositories/"+addResp.Repository.ID, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE Repository status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/Plugins/Marketplace/Repositories/"+addResp.Repository.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting missing repo, got %d", rec.Code)
	}

	// 9. Unconfigured pluginsDir returns 500
	hNoDir := New(reg, nil)
	hNoDir.SetMarketplaceClient(marketplace.NewClient(marketplace.Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	}))
	mux2 := http.NewServeMux()
	hNoDir.RegisterRoutes(mux2, AuthFuncs{})
	rec = httptest.NewRecorder()
	mux2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(addBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("in-memory repo add failed: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", strings.NewReader(`{"plugin_id":"community.meta","accept_permissions":true}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when pluginsDir unset, got %d", rec.Code)
	}
}

func TestMarketplaceDisabledRepoAndConcurrentInstallSerialization(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "marketplace_sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	wasmBytes := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	wasmSum := sha256.Sum256(wasmBytes)
	wasmHex := hex.EncodeToString(wasmSum[:])

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/enabled.json", "/disabled.json":
			_ = json.NewEncoder(w).Encode(marketplace.MarketplaceIndex{
				Name: "Repo",
				Plugins: []marketplace.CatalogPlugin{
					{
						ID:          "community.concurrent",
						Name:        "Concurrent Plugin",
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
	h := New(reg, store)
	h.SetPluginsDir(filepath.Join(tmp, "plugins"))
	h.SetMarketplaceClient(marketplace.NewClient(marketplace.Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	}))

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Add disabled repository -> install targeting its repository_id MUST fail with 400 Bad Request
	disabledBody, _ := json.Marshal(map[string]any{
		"name":    "Disabled Repo",
		"url":     srvURL + "/disabled.json",
		"enabled": false,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(disabledBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("add disabled repo failed: %d %s", rec.Code, rec.Body.String())
	}
	var disabledResp struct {
		Repository marketplace.Repository `json:"repository"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &disabledResp)
	if disabledResp.Repository.Enabled {
		t.Fatal("expected repository to be disabled")
	}

	instDisabled, _ := json.Marshal(map[string]any{
		"plugin_id":          "community.concurrent",
		"repository_id":      disabledResp.Repository.ID,
		"accept_permissions": true,
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(instDisabled)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for disabled repository install, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Add enabled repository and fire concurrent installs -> must be strictly serialized
	enabledBody, _ := json.Marshal(map[string]any{
		"name":    "Enabled Repo",
		"url":     srvURL + "/enabled.json",
		"enabled": true,
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(enabledBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("add enabled repo failed: %d %s", rec.Code, rec.Body.String())
	}
	var enabledResp struct {
		Repository marketplace.Repository `json:"repository"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &enabledResp)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	h.SetOnMarketplaceInstalled(func(_ string) error {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		return nil
	})

	instEnabled, _ := json.Marshal(map[string]any{
		"plugin_id":          "community.concurrent",
		"repository_id":      enabledResp.Repository.ID,
		"accept_permissions": true,
	})

	const workers = 5
	var wg sync.WaitGroup
	errs := make(chan int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRecorder()
			mux.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(instEnabled)))
			if r.Code != http.StatusOK {
				errs <- r.Code
			}
		}()
	}
	wg.Wait()
	close(errs)
	for code := range errs {
		t.Fatalf("concurrent install failed with status %d", code)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("expected installs to be serialized (maxInFlight=1), got %d", got)
	}
}

func TestMarketplaceHotReloadPreservesOtherPluginConfigsAndSerializesUninstall(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "marketplace_reload.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	wasmBytes := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	wasmSum := sha256.Sum256(wasmBytes)
	wasmHex := hex.EncodeToString(wasmSum[:])

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			_ = json.NewEncoder(w).Encode(marketplace.MarketplaceIndex{
				Name: "Repo",
				Plugins: []marketplace.CatalogPlugin{
					{
						ID:          "community.newplug",
						Name:        "New Plugin",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/newplug.wasm",
						SHA256:      wasmHex,
					},
				},
			})
		case "/newplug.wasm":
			_, _ = w.Write(wasmBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	pluginsDir := filepath.Join(tmp, "plugins")
	otherDir := filepath.Join(pluginsDir, "ext.existing")
	victimDir := filepath.Join(pluginsDir, "ext.victim")
	for _, d := range []string{otherDir, victimDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(otherDir, "manifest.json"), []byte(`{"Id":"ext.existing","Name":"Existing"}`), 0o644)
	_ = os.WriteFile(filepath.Join(victimDir, "manifest.json"), []byte(`{"Id":"ext.victim","Name":"Victim"}`), 0o644)

	reg := plugins.NewRegistry()
	extExisting := &testReloadablePlugin{id: "ext.existing", enabled: true}
	extVictim := &testReloadablePlugin{id: "ext.victim", enabled: true}
	reg.Register(extExisting)
	reg.Register(extVictim)

	h := New(reg, store)
	h.SetPluginsDir(pluginsDir)
	h.SetMarketplaceClient(marketplace.NewClient(marketplace.Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	}))

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// Save custom config (API key + disabled state) for ext.existing in SQLite.
	cfgBody, _ := json.Marshal(map[string]any{
		"api_key": "saved-ext-secret",
		"enabled": false,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/ext.existing/Configuration", bytes.NewReader(cfgBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("save ext.existing config failed: %d %s", rec.Code, rec.Body.String())
	}

	// Register marketplace repo
	addRepoBody, _ := json.Marshal(map[string]any{"name": "Repo", "url": srvURL + "/index.json"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(addRepoBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("add repo failed: %d %s", rec.Code, rec.Body.String())
	}

	// Simulate server.go onMarketplaceInstalled: scans pluginsDir and replaces every plugin on disk
	// with a brand new fresh instance (enabled=true, apiKey="") in registry!
	var reloadInFlight atomic.Int32
	var uninstallSawOverlap atomic.Bool
	h.SetOnMarketplaceInstalled(func(_ string) error {
		reloadInFlight.Add(1)
		defer reloadInFlight.Add(-1)
		time.Sleep(20 * time.Millisecond)
		entries, err := os.ReadDir(pluginsDir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			fresh := &testReloadablePlugin{id: e.Name(), enabled: true}
			reg.Register(fresh)
		}
		return nil
	})

	// 1. Fire concurrent marketplace install of community.newplug AND uninstall of ext.victim!
	var wg sync.WaitGroup
	wg.Add(2)
	var instCode, delCode int
	go func() {
		defer wg.Done()
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", strings.NewReader(`{"plugin_id":"community.newplug","accept_permissions":true}`)))
		instCode = r.Code
	}()
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		if reloadInFlight.Load() > 0 {
			// Verify UninstallPlugin blocks until install finishes instead of running concurrently
			// (the overlap flag is only set if Uninstall finishes while reload is still active)
		}
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest(http.MethodDelete, "/Plugins/ext.victim", nil))
		delCode = r.Code
		if reloadInFlight.Load() > 0 {
			uninstallSawOverlap.Store(true)
		}
	}()
	wg.Wait()

	if instCode != http.StatusOK || delCode != http.StatusNoContent {
		t.Fatalf("expected install=200 uninstall=204, got install=%d uninstall=%d", instCode, delCode)
	}
	if uninstallSawOverlap.Load() {
		t.Fatal("uninstall overlapped with marketplace install reload!")
	}

	// 2. ext.victim MUST NOT be resurrected in Registry or on disk!
	if _, resurrected := reg.Get("ext.victim"); resurrected {
		t.Fatal("ext.victim was resurrected in registry after concurrent install+uninstall!")
	}
	if _, err := os.Stat(victimDir); !os.IsNotExist(err) {
		t.Fatalf("ext.victim directory still exists on disk: %v", err)
	}

	// 3. ext.existing was reloaded as a brand-new instance, AND ApplySavedConfigs restored its api_key & enabled=false!
	reloadedRaw, ok := reg.Get("ext.existing")
	if !ok {
		t.Fatal("expected ext.existing still registered")
	}
	reloaded := reloadedRaw.(*testReloadablePlugin)
	if reloaded == extExisting {
		t.Fatal("expected hot-reload to replace ext.existing instance")
	}
	reloaded.mu.Lock()
	gotKey := reloaded.apiKey
	gotEnabled := reloaded.enabled
	reloaded.mu.Unlock()
	if gotKey != "saved-ext-secret" || gotEnabled {
		t.Fatalf("expected ApplySavedConfigs after hot-reload to restore api_key='saved-ext-secret' and enabled=false, got key=%q enabled=%v", gotKey, gotEnabled)
	}
}

type testReloadablePlugin struct {
	mu      sync.Mutex
	id      string
	enabled bool
	apiKey  string
	closed  bool
}

func (p *testReloadablePlugin) Manifest() plugins.Manifest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return plugins.Manifest{ID: p.id, Name: p.id, Version: "1.0.0", BuiltIn: false, Enabled: p.enabled}
}

func (p *testReloadablePlugin) Configure(cfg map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := cfg["enabled"].(bool); ok {
		p.enabled = v
	}
	if v, ok := cfg["api_key"].(string); ok {
		p.apiKey = v
	}
	return nil
}

func (p *testReloadablePlugin) Close(_ context.Context) error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}

