package wasmhost

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestHostLoadPluginDirDefaultEnabledAndUnload(t *testing.T) {
	ctx := context.Background()
	host, err := NewHost(ctx)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	defer func() { _ = host.Close(ctx) }()

	root := t.TempDir()
	// 1. Manifest omitting Enabled must default Enabled to true.
	defaultDir := filepath.Join(root, "ext.wasm.default")
	if err := os.MkdirAll(defaultDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultDir, "plugin.wasm"), buildNoopModule(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultDir, "manifest.json"), []byte(`{
		"Id": "ext.wasm.default",
		"Name": "Default Enabled",
		"WasmFile": "plugin.wasm",
		"Kinds": ["metadata"]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Manifest explicitly setting Enabled: false must remain false.
	disabledDir := filepath.Join(root, "ext.wasm.disabled")
	if err := os.MkdirAll(disabledDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disabledDir, "plugin.wasm"), buildNoopModule(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disabledDir, "manifest.json"), []byte(`{
		"Id": "ext.wasm.disabled",
		"Name": "Explicit Disabled",
		"Enabled": false,
		"WasmFile": "plugin.wasm",
		"Kinds": ["metadata"]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := plugins.NewRegistry()
	pDefault, err := host.LoadPluginDir(ctx, defaultDir, reg)
	if err != nil || pDefault == nil {
		t.Fatalf("LoadPluginDir defaultDir failed: p=%v err=%v", pDefault, err)
	}
	if !pDefault.Manifest().Enabled {
		t.Fatal("expected omitted Enabled to default to true")
	}

	pDisabled, err := host.LoadPluginDir(ctx, disabledDir, reg)
	if err != nil || pDisabled == nil {
		t.Fatalf("LoadPluginDir disabledDir failed: p=%v err=%v", pDisabled, err)
	}
	if pDisabled.Manifest().Enabled {
		t.Fatal("expected explicit Enabled=false to stay false")
	}

	// 3. Unload removes plugin from host.loaded and closes it.
	host.Unload("EXT.WASM.DEFAULT")
	host.mu.RLock()
	_, stillLoaded := host.loaded["ext.wasm.default"]
	host.mu.RUnlock()
	if stillLoaded {
		t.Fatal("expected ext.wasm.default removed from host.loaded after Unload")
	}
	if _, err := pDefault.FetchMetadata(ctx, plugins.MediaQuery{Title: "Test"}); err == nil {
		t.Fatal("expected closed plugin after Unload to return error on invocation")
	}
}
