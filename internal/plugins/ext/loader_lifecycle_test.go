package ext

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestLoaderLoadPluginDirAndUnload(t *testing.T) {
	root := t.TempDir()
	httpDir := filepath.Join(root, "ext.http.demo")
	if err := os.MkdirAll(httpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(httpDir, "manifest.json"), []byte(`{
		"Id": "ext.http.demo",
		"Name": "Demo HTTP",
		"Version": "1.0.0",
		"Endpoint": "https://api.example.com",
		"Kinds": ["metadata"]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	wasmOnlyDir := filepath.Join(root, "ext.wasm.only")
	if err := os.MkdirAll(wasmOnlyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wasmOnlyDir, "manifest.json"), []byte(`{
		"Id": "ext.wasm.only",
		"Name": "Wasm Only",
		"WasmFile": "plugin.wasm"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	loader := NewLoader()
	reg := plugins.NewRegistry()

	p, err := loader.LoadPluginDir(httpDir, reg)
	if err != nil || p == nil {
		t.Fatalf("LoadPluginDir(httpDir) failed: p=%v err=%v", p, err)
	}
	if len(loader.Loaded()) != 1 {
		t.Fatalf("expected 1 loaded plugin, got %d", len(loader.Loaded()))
	}

	// WASM-only dir is cleanly skipped with (nil, nil).
	wp, err := loader.LoadPluginDir(wasmOnlyDir, reg)
	if err != nil || wp != nil {
		t.Fatalf("expected WASM-only dir skipped with (nil, nil), got wp=%v err=%v", wp, err)
	}

	// Unload evicts plugin case-insensitively.
	loader.Unload("EXT.HTTP.DEMO")
	if len(loader.Loaded()) != 0 {
		t.Fatalf("expected 0 loaded plugins after Unload, got %d", len(loader.Loaded()))
	}
}
