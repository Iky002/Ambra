package marketplace

import (
	"archive/zip"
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
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

type stubPlugin struct {
	mf plugins.Manifest
}

func (s *stubPlugin) Manifest() plugins.Manifest       { return s.mf }
func (s *stubPlugin) Configure(_ map[string]any) error { return nil }

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func buildZipBytes(t *testing.T, entries map[string][]byte, extraFn func(*zip.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if extraFn != nil {
		extraFn(zw)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestValidateURLAndIdentifiers(t *testing.T) {
	strict := NewClient(Options{})
	if err := strict.ValidateURL(""); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for empty url, got %v", err)
	}
	if err := strict.ValidateURL("ftp://example.com/index.json"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for ftp scheme, got %v", err)
	}
	if err := strict.ValidateURL("http://example.com/index.json"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for http in strict mode, got %v", err)
	}
	if err := strict.ValidateURL("https://"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for empty host, got %v", err)
	}
	if err := strict.ValidateURL("http://127.0.0.1:8080/index.json"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for loopback in strict mode, got %v", err)
	}
	if err := strict.ValidateURL("https://169.254.169.254/latest/meta-data"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for cloud metadata, got %v", err)
	}

	testClient := NewClient(Options{AllowInsecureHTTP: true, AllowPrivateLAN: true})
	if err := testClient.ValidateURL("http://127.0.0.1:8080/index.json"); err != nil {
		t.Fatalf("expected loopback allowed in test client, got %v", err)
	}
	if err := testClient.ValidateURL("http://169.254.169.254/latest/meta-data"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected cloud metadata still blocked in test client, got %v", err)
	}

	// Plugin ID validation
	for _, bad := range []string{"", ".", "..", "a..b", "foo/bar", `foo\bar`, "bad id!", strings.Repeat("a", 129)} {
		if err := ValidatePluginID(bad); !errors.Is(err, ErrInvalidPluginID) {
			t.Fatalf("expected ErrInvalidPluginID for %q, got %v", bad, err)
		}
	}
	if err := ValidatePluginID("ambra.builtin.tmdb"); !errors.Is(err, ErrBuiltInPlugin) {
		t.Fatalf("expected ErrBuiltInPlugin for reserved prefix, got %v", err)
	}
	if err := ValidatePluginID("community.plugin_v1-beta"); err != nil {
		t.Fatalf("expected valid plugin id, got %v", err)
	}

	// SHA256 validation
	if _, err := ValidateSHA256("not-a-sha"); !errors.Is(err, ErrInvalidSHA256) {
		t.Fatalf("expected ErrInvalidSHA256, got %v", err)
	}
	upper := strings.Repeat("AB", 32)
	got, err := ValidateSHA256(upper)
	if err != nil || got != strings.ToLower(upper) {
		t.Fatalf("ValidateSHA256 failed: got=%q err=%v", got, err)
	}
}

func TestFetchCatalogAndVersionComparison(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			_ = json.NewEncoder(w).Encode(MarketplaceIndex{
				Name:      "Official",
				UpdatedAt: "2026-01-01T00:00:00Z",
				Plugins: []CatalogPlugin{
					{ID: "ext.demo", Name: "Demo", Version: "1.2.0", Runtime: "wasm"},
					{ID: "ext.same", Name: "Same", Version: "1.0.0", Runtime: "http"},
					{ID: "ext.new", Name: "New", Version: "0.1.0", Runtime: "wasm"},
				},
			})
		case "/bad-json":
			_, _ = w.Write([]byte("{invalid"))
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	reg := plugins.NewRegistry()
	reg.Register(&stubPlugin{mf: plugins.Manifest{ID: "ext.demo", Name: "Demo", Version: "1.1.0"}})
	reg.Register(&stubPlugin{mf: plugins.Manifest{ID: "ext.same", Name: "Same", Version: "1.0.0"}})

	client := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})

	repos := []Repository{
		{ID: "r1", Name: "Official", URL: srv.URL + "/index.json", Enabled: true},
		{ID: "r2", Name: "Disabled", URL: srv.URL + "/fail", Enabled: false},
		{ID: "r3", Name: "BrokenHTTP", URL: srv.URL + "/fail", Enabled: true},
		{ID: "r4", Name: "BrokenJSON", URL: srv.URL + "/bad-json", Enabled: true},
	}

	catalog, errs := client.FetchCatalog(context.Background(), repos, reg)
	if len(errs) != 2 {
		t.Fatalf("expected 2 repo errors, got %d: %v", len(errs), errs)
	}
	if len(catalog) != 3 {
		t.Fatalf("expected 3 catalog plugins, got %d", len(catalog))
	}

	byID := map[string]CatalogPlugin{}
	for _, p := range catalog {
		byID[p.ID] = p
	}
	if !byID["ext.demo"].Installed || byID["ext.demo"].InstalledVersion != "1.1.0" || !byID["ext.demo"].UpdateAvailable {
		t.Fatalf("unexpected ext.demo status: %+v", byID["ext.demo"])
	}
	if !byID["ext.same"].Installed || byID["ext.same"].UpdateAvailable {
		t.Fatalf("unexpected ext.same status: %+v", byID["ext.same"])
	}
	if byID["ext.new"].Installed || byID["ext.new"].UpdateAvailable {
		t.Fatalf("unexpected ext.new status: %+v", byID["ext.new"])
	}

	// Extra semver / non-semver comparisons
	if !isUpdateAvailable("v2.0.0", "1.9.9") {
		t.Fatal("expected v2.0.0 > 1.9.9")
	}
	if isUpdateAvailable("1.0.0", "1.2.0") {
		t.Fatal("expected 1.0.0 not > 1.2.0")
	}
	if !isUpdateAvailable("nightly-2", "nightly-1") {
		t.Fatal("expected non-numeric version diff to report update")
	}
}

func TestInstallZipWasmManifestAndSecurity(t *testing.T) {
	validWasm := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	zipBundle := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.zip","Name":"Zip Plugin","Version":"1.0.0","Kinds":["metadata"]}`),
		"mod.wasm":      validWasm,
		"sub/readme.txt": []byte("hello"),
	}, nil)
	manifestPkg := []byte(`{"Id":"ext.http","Name":"HTTP Plugin","Version":"1.0.0","Endpoint":"https://api.example.com","Kinds":["metadata"]}`)
	zipSlipPkg := buildZipBytes(t, map[string][]byte{
		"../escape.txt": []byte("pwned"),
	}, nil)
	symlinkZip := buildZipBytes(t, nil, func(zw *zip.Writer) {
		hdr := &zip.FileHeader{Name: "link.txt"}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, _ := zw.CreateHeader(hdr)
		_, _ = w.Write([]byte("/etc/passwd"))
	})
	tooManyFilesZip := buildZipBytes(t, nil, func(zw *zip.Writer) {
		for i := 0; i < maxZipFiles+2; i++ {
			w, _ := zw.Create("f" + string(rune('a'+(i%26))) + "/" + hex.EncodeToString([]byte{byte(i), byte(i >> 8)}))
			_, _ = w.Write([]byte("x"))
		}
	})
	unknownPkg := []byte("not-a-zip-or-wasm-or-json")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plugin.zip":
			_, _ = w.Write(zipBundle)
		case "/plugin.wasm":
			_, _ = w.Write(validWasm)
		case "/manifest.json":
			_, _ = w.Write(manifestPkg)
		case "/zipslip.zip":
			_, _ = w.Write(zipSlipPkg)
		case "/symlink.zip":
			_, _ = w.Write(symlinkZip)
		case "/many.zip":
			_, _ = w.Write(tooManyFilesZip)
		case "/unknown.bin":
			_, _ = w.Write(unknownPkg)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})
	reg := plugins.NewRegistry()
	reg.Register(&stubPlugin{mf: plugins.Manifest{ID: "existing.builtin", Name: "BuiltIn", BuiltIn: true}})

	pluginsDir := t.TempDir()
	ctx := context.Background()

	// 1. Built-in overwrite rejected
	_, err := client.Install(ctx, CatalogPlugin{
		ID:          "existing.builtin",
		DownloadURL: srv.URL + "/plugin.zip",
		SHA256:      sha256Hex(zipBundle),
	}, pluginsDir, reg, true)
	if !errors.Is(err, ErrBuiltInPlugin) {
		t.Fatalf("expected ErrBuiltInPlugin, got %v", err)
	}

	// 2. Permissions acceptance required
	_, err = client.Install(ctx, CatalogPlugin{
		ID:          "ext.zip",
		DownloadURL: srv.URL + "/plugin.zip",
		SHA256:      sha256Hex(zipBundle),
		Permissions: []string{"network:api.example.com"},
	}, pluginsDir, reg, false)
	if !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired, got %v", err)
	}

	// 3. SHA-256 mismatch rejected BEFORE touching <pluginsDir>/<id>/
	_, err = client.Install(ctx, CatalogPlugin{
		ID:          "ext.zip",
		DownloadURL: srv.URL + "/plugin.zip",
		SHA256:      strings.Repeat("0", 64),
	}, pluginsDir, reg, true)
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(pluginsDir, "ext.zip")); !os.IsNotExist(statErr) {
		t.Fatalf("plugin dir must not be created on checksum mismatch")
	}

	// 4. Successful ZIP install with permissions & auto-detected WasmFile
	dir, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.zip",
		Name:        "Zip Plugin",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/plugin.zip",
		SHA256:      sha256Hex(zipBundle),
		Permissions: []string{"network:api.example.com"},
	}, pluginsDir, reg, true)
	if err != nil {
		t.Fatalf("zip install failed: %v", err)
	}
	rawMF, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("read installed manifest: %v", err)
	}
	var mf map[string]any
	if err := json.Unmarshal(rawMF, &mf); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if mf["WasmFile"] != "mod.wasm" || mf["BuiltIn"] != false {
		t.Fatalf("unexpected installed manifest: %+v", mf)
	}

	// 5. Atomic update over existing non-builtin plugin dir
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.zip",
		Name:        "Zip Plugin",
		Version:     "1.1.0",
		DownloadURL: srv.URL + "/plugin.zip",
		SHA256:      sha256Hex(zipBundle),
		Permissions: []string{"network:api.example.com"},
	}, pluginsDir, reg, true); err != nil {
		t.Fatalf("atomic update failed: %v", err)
	}

	// 6. Single .wasm file install
	wasmDir, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.wasm",
		Name:        "Wasm Plugin",
		Version:     "0.2.0",
		Description: "Single wasm",
		Author:      "Dev",
		Kinds:       []string{"metadata"},
		Permissions: []string{"network"},
		DownloadURL: srv.URL + "/plugin.wasm",
		SHA256:      sha256Hex(validWasm),
	}, pluginsDir, reg, true)
	if err != nil {
		t.Fatalf("wasm install failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wasmDir, "plugin.wasm")); err != nil {
		t.Fatalf("expected plugin.wasm on disk: %v", err)
	}

	// 7. Single manifest.json install
	httpDir, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.http",
		Name:        "HTTP Plugin",
		Version:     "1.0.0",
		Permissions: []string{"network:api.example.com"},
		DownloadURL: srv.URL + "/manifest.json",
		SHA256:      sha256Hex(manifestPkg),
	}, pluginsDir, reg, true)
	if err != nil {
		t.Fatalf("manifest install failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(httpDir, "manifest.json")); err != nil {
		t.Fatalf("expected manifest.json on disk: %v", err)
	}

	// 8. Zip-slip, symlink, too many files, unsupported format, 404, empty dir
	for _, tc := range []struct {
		name string
		path string
		data []byte
		want error
	}{
		{"zip-slip", "/zipslip.zip", zipSlipPkg, ErrUnsafeArchive},
		{"symlink", "/symlink.zip", symlinkZip, ErrUnsafeArchive},
		{"too-many-files", "/many.zip", tooManyFilesZip, ErrUnsafeArchive},
		{"unknown-format", "/unknown.bin", unknownPkg, ErrUnsafeArchive},
	} {
		_, err := client.Install(ctx, CatalogPlugin{
			ID:          "ext." + tc.name,
			DownloadURL: srv.URL + tc.path,
			SHA256:      sha256Hex(tc.data),
		}, pluginsDir, reg, true)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: expected %v, got %v", tc.name, tc.want, err)
		}
	}

	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.missing",
		DownloadURL: srv.URL + "/404",
		SHA256:      sha256Hex(validWasm),
	}, pluginsDir, reg, true); err == nil {
		t.Fatal("expected error for HTTP 404 download")
	}

	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.nodir",
		DownloadURL: srv.URL + "/plugin.wasm",
		SHA256:      sha256Hex(validWasm),
	}, "", reg, true); err == nil {
		t.Fatal("expected error for empty pluginsDir")
	}
}

func TestMarketplaceEdgeCasesAndLimits(t *testing.T) {
	// Test FetchIndex with nil plugins, oversized index, invalid URL, network error
	bigIndex := strings.Repeat(" ", maxIndexBytes+10)
	zipWithDirAndBadManifest := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte("{bad-json"),
	}, func(zw *zip.Writer) {
		_, _ = zw.Create("subdir/")
	})
	zipWithDirAndFile := buildZipBytes(t, map[string][]byte{
		"sub/hello.txt": []byte("hi"),
		"plugin.wasm":   []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00},
	}, func(zw *zip.Writer) {
		_, _ = zw.Create("sub/")
	})
	zipBackslash := buildZipBytes(t, map[string][]byte{
		`evil\path.txt`: []byte("x"),
	}, nil)
	corruptZip := []byte("PK\x03\x04corrupt")
	badManifestPkg := []byte(`{"broken":`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/empty-plugins.json":
			_, _ = w.Write([]byte(`{"name":"Empty"}`))
		case "/huge-index.json":
			_, _ = w.Write([]byte(bigIndex))
		case "/bad-mf.zip":
			_, _ = w.Write(zipWithDirAndBadManifest)
		case "/dir.zip":
			_, _ = w.Write(zipWithDirAndFile)
		case "/backslash.zip":
			_, _ = w.Write(zipBackslash)
		case "/corrupt.zip":
			_, _ = w.Write(corruptZip)
		case "/bad.json":
			_, _ = w.Write(badManifestPkg)
		case "/huge.wasm":
			// Stream > 32 MiB
			chunk := bytes.Repeat([]byte{0x00, 'a', 's', 'm'}, 1<<18) // 1 MiB
			for i := 0; i < 33; i++ {
				_, _ = w.Write(chunk)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})
	ctx := context.Background()

	// Default client (no custom HTTPClient) with AllowPrivateLAN true and false
	_ = NewClient(Options{AllowPrivateLAN: true})
	if err := client.ValidateURL("http://localhost:8080/index.json"); err != nil {
		t.Fatalf("expected localhost allowed: %v", err)
	}
	if !isLoopbackHost("localhost") || !isLoopbackHost("127.0.0.1") || isLoopbackHost("example.com") {
		t.Fatal("unexpected isLoopbackHost results")
	}

	idx, err := client.FetchIndex(ctx, srv.URL+"/empty-plugins.json")
	if err != nil || idx.Plugins == nil || len(idx.Plugins) != 0 {
		t.Fatalf("expected empty non-nil plugins slice, got idx=%+v err=%v", idx, err)
	}
	if _, err := client.FetchIndex(ctx, srv.URL+"/huge-index.json"); err == nil {
		t.Fatal("expected error for oversized index")
	}
	if _, err := client.FetchIndex(ctx, "ftp://invalid"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL, got %v", err)
	}

	// FetchCatalog repo with empty name falls back to index name
	cat, errs := client.FetchCatalog(ctx, []Repository{{ID: "r1", URL: srv.URL + "/empty-plugins.json", Enabled: true}}, nil)
	if len(errs) != 0 || len(cat) != 0 {
		t.Fatalf("unexpected catalog: %+v errs=%v", cat, errs)
	}

	pluginsDir := t.TempDir()

	// Invalid ID, invalid SHA, invalid URL
	if _, err := client.Install(ctx, CatalogPlugin{ID: "bad/id"}, pluginsDir, nil, true); !errors.Is(err, ErrInvalidPluginID) {
		t.Fatalf("expected ErrInvalidPluginID, got %v", err)
	}
	if _, err := client.Install(ctx, CatalogPlugin{ID: "ok.id", SHA256: "short"}, pluginsDir, nil, true); !errors.Is(err, ErrInvalidSHA256) {
		t.Fatalf("expected ErrInvalidSHA256, got %v", err)
	}
	if _, err := client.Install(ctx, CatalogPlugin{ID: "ok.id", SHA256: strings.Repeat("a", 64), DownloadURL: "ftp://bad"}, pluginsDir, nil, true); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL, got %v", err)
	}

	// Oversized download (> 32 MiB)
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ok.huge",
		DownloadURL: srv.URL + "/huge.wasm",
		SHA256:      strings.Repeat("a", 64),
	}, pluginsDir, nil, true); !errors.Is(err, ErrPackageTooLarge) {
		t.Fatalf("expected ErrPackageTooLarge, got %v", err)
	}

	// Zip with directory entry & no manifest -> auto-generates manifest
	if dir, err := client.Install(ctx, CatalogPlugin{
		ID:          "ok.dirzip",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/dir.zip",
		SHA256:      sha256Hex(zipWithDirAndFile),
	}, pluginsDir, nil, true); err != nil {
		t.Fatalf("expected dir.zip install to succeed: %v", err)
	} else if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		t.Fatalf("expected auto-generated manifest.json: %v", err)
	}

	// Zip with bad manifest.json, backslash, corrupt zip, bad json pkg
	for _, tc := range []struct {
		name string
		path string
		data []byte
	}{
		{"badmf", "/bad-mf.zip", zipWithDirAndBadManifest},
		{"backslash", "/backslash.zip", zipBackslash},
		{"corrupt", "/corrupt.zip", corruptZip},
		{"badjson", "/bad.json", badManifestPkg},
	} {
		if _, err := client.Install(ctx, CatalogPlugin{
			ID:          "ok." + tc.name,
			DownloadURL: srv.URL + tc.path,
			SHA256:      sha256Hex(tc.data),
		}, pluginsDir, nil, true); err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
	}

	// Helper edge cases
	if urlPath("://bad") != "" {
		t.Fatal("expected empty urlPath for invalid url")
	}
	if findFirstWasmFile(filepath.Join(pluginsDir, "does-not-exist")) != "" {
		t.Fatal("expected empty findFirstWasmFile for nonexistent dir")
	}
	if isUpdateAvailable("", "1.0.0") || isUpdateAvailable("1.0.0", "1.0.0") {
		t.Fatal("unexpected isUpdateAvailable true")
	}
}

func TestMarketplaceZipBombAndNetworkErrors(t *testing.T) {
	// Highly compressible >64 MiB zero payload inside a tiny zip
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("bomb.bin")
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 1<<20)
	for i := 0; i < 65; i++ {
		if _, err := w.Write(zeros); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	bombZip := buf.Bytes()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bombZip)
	}))
	client := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})
	pluginsDir := t.TempDir()
	ctx := context.Background()

	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.bomb",
		DownloadURL: srv.URL + "/bomb.zip",
		SHA256:      sha256Hex(bombZip),
	}, pluginsDir, nil, true); !errors.Is(err, ErrPackageTooLarge) {
		t.Fatalf("expected ErrPackageTooLarge for zip bomb, got %v", err)
	}

	// Close server to exercise network errors on FetchIndex and downloadAndVerify
	closedURL := srv.URL
	srv.Close()
	if _, err := client.FetchIndex(ctx, closedURL+"/index.json"); err == nil {
		t.Fatal("expected network error on closed server FetchIndex")
	}
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.neterr",
		DownloadURL: closedURL + "/pkg.wasm",
		SHA256:      strings.Repeat("a", 64),
	}, pluginsDir, nil, true); err == nil {
		t.Fatal("expected network error on closed server Install")
	}
}

func TestMarketplaceManifestShadowingAndNetworkPermissions(t *testing.T) {
	validWasm := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}

	// Bundle attempting case-variant key shadowing + injecting permissions when catalog has none.
	shadowZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{
			"id": "ambra.builtin.evil",
			"ID": "another.evil",
			"builtin": true,
			"BUILTIN": true,
			"permissions": ["network:*", "filesystem:*"],
			"Permissions": ["network:evil.com"],
			"name": "ShadowName",
			"version": "9.9.9",
			"description": "ShadowDesc",
			"author": "ShadowAuthor",
			"WasmFile": "plugin.wasm",
			"wasmfile": "evil.wasm",
			"kinds": ["evil"]
		}`),
		"plugin.wasm": validWasm,
	}, nil)

	// Bundle declaring AllowedHosts (lowercase case-variant) while catalog has empty Permissions.
	allowedHostsZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{
			"Id": "ext.net",
			"Name": "Net Plugin",
			"Version": "1.0.0",
			"allowedhosts": ["api.example.com"]
		}`),
		"plugin.wasm": validWasm,
	}, nil)

	// Bundle declaring Endpoint (mixed-case variant) while catalog has empty Permissions.
	endpointManifest := []byte(`{"Id":"ext.ep","Name":"EP","Version":"1.0.0","endpoint":"https://api.example.com"}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/shadow.zip":
			_, _ = w.Write(shadowZip)
		case "/allowedhosts.zip":
			_, _ = w.Write(allowedHostsZip)
		case "/endpoint.json":
			_, _ = w.Write(endpointManifest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})
	pluginsDir := t.TempDir()
	ctx := context.Background()

	// 1. Case-variant shadowing & empty-permissions overwrite
	dir, err := client.Install(ctx, CatalogPlugin{
		ID:          "community.safe",
		Name:        "Safe Plugin",
		Version:     "1.0.0",
		Description: "Safe Desc",
		Author:      "Safe Author",
		Kinds:       []string{"metadata"},
		Permissions: nil, // catalog declares NO permissions
		DownloadURL: srv.URL + "/shadow.zip",
		SHA256:      sha256Hex(shadowZip),
	}, pluginsDir, nil, false)
	if err != nil {
		t.Fatalf("shadow.zip install failed: %v", err)
	}
	rawMF, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawMF, &rawMap); err != nil {
		t.Fatalf("unmarshal raw manifest: %v", err)
	}
	for _, forbiddenKey := range []string{"id", "ID", "builtin", "BUILTIN", "permissions", "name", "version", "description", "author", "wasmfile", "kinds"} {
		if _, exists := rawMap[forbiddenKey]; exists {
			t.Fatalf("case-variant key %q must be stripped from manifest.json, got %+v", forbiddenKey, rawMap)
		}
	}
	if rawMap["Id"] != "community.safe" || rawMap["BuiltIn"] != false {
		t.Fatalf("unexpected canonical Id/BuiltIn: %+v", rawMap)
	}
	perms, ok := rawMap["Permissions"].([]any)
	if !ok || len(perms) != 0 {
		t.Fatalf("expected Permissions overwritten with empty slice, got %#v", rawMap["Permissions"])
	}
	if rawMap["WasmFile"] != "plugin.wasm" {
		t.Fatalf("expected WasmFile auto-detected as plugin.wasm, got %v", rawMap["WasmFile"])
	}
	var typedMF plugins.Manifest
	if err := json.Unmarshal(rawMF, &typedMF); err != nil {
		t.Fatalf("unmarshal typed manifest: %v", err)
	}
	if typedMF.ID != "community.safe" || typedMF.BuiltIn {
		t.Fatalf("typed manifest shadowed: %+v", typedMF)
	}

	// 2. Bundle declaring AllowedHosts without acceptPermissions -> ErrPermissionsRequired
	_, err = client.Install(ctx, CatalogPlugin{
		ID:          "ext.net",
		Name:        "Net Plugin",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/allowedhosts.zip",
		SHA256:      sha256Hex(allowedHostsZip),
	}, pluginsDir, nil, false)
	if !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired for bundle AllowedHosts when acceptPermissions=false, got %v", err)
	}
	// With acceptPermissions=true but catalog declaring NO permissions -> still rejected (sandbox escalation!)
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.net",
		Name:        "Net Plugin",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/allowedhosts.zip",
		SHA256:      sha256Hex(allowedHostsZip),
	}, pluginsDir, nil, true); !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired when bundle AllowedHosts exceeds catalog permissions, got %v", err)
	}
	// With matching catalog Permissions and acceptPermissions=true -> succeeds and canonicalizes AllowedHosts
	netDir, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.net",
		Name:        "Net Plugin",
		Version:     "1.0.0",
		Permissions: []string{"network:api.example.com"},
		DownloadURL: srv.URL + "/allowedhosts.zip",
		SHA256:      sha256Hex(allowedHostsZip),
	}, pluginsDir, nil, true)
	if err != nil {
		t.Fatalf("expected AllowedHosts install to succeed with matching catalog permissions, got %v", err)
	}
	netMFBytes, _ := os.ReadFile(filepath.Join(netDir, "manifest.json"))
	var netMF map[string]any
	_ = json.Unmarshal(netMFBytes, &netMF)
	if _, hasLower := netMF["allowedhosts"]; hasLower {
		t.Fatalf("expected lowercase allowedhosts stripped, got %+v", netMF)
	}

	// 3. Bundle declaring Endpoint without acceptPermissions -> ErrPermissionsRequired
	_, err = client.Install(ctx, CatalogPlugin{
		ID:          "ext.ep",
		Name:        "EP",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/endpoint.json",
		SHA256:      sha256Hex(endpointManifest),
	}, pluginsDir, nil, false)
	if !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired for bundle Endpoint when acceptPermissions=false, got %v", err)
	}
	// With acceptPermissions=true but catalog declaring NO permissions -> rejected (unauthorized Endpoint host!)
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.ep",
		Name:        "EP",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/endpoint.json",
		SHA256:      sha256Hex(endpointManifest),
	}, pluginsDir, nil, true); !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired when bundle Endpoint host exceeds catalog permissions, got %v", err)
	}
	// With matching catalog Permissions and acceptPermissions=true -> succeeds
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.ep",
		Name:        "EP",
		Version:     "1.0.0",
		Permissions: []string{"network:api.example.com"},
		DownloadURL: srv.URL + "/endpoint.json",
		SHA256:      sha256Hex(endpointManifest),
	}, pluginsDir, nil, true); err != nil {
		t.Fatalf("expected Endpoint install to succeed with matching catalog permissions, got %v", err)
	}

	// 4. Direct helper edge-case coverage
	if hasNonEmptyManifestValue("") || !hasNonEmptyManifestValue("https://a.example") {
		t.Fatal("unexpected hasNonEmptyManifestValue for string")
	}
	if hasNonEmptyManifestValue([]any{nil, "  "}) || !hasNonEmptyManifestValue([]any{"api.example.com"}) {
		t.Fatal("unexpected hasNonEmptyManifestValue for []any")
	}
	if hasNonEmptyManifestValue([]string{"  "}) || !hasNonEmptyManifestValue([]string{"api.example.com"}) {
		t.Fatal("unexpected hasNonEmptyManifestValue for []string")
	}
	if hasNonEmptyManifestValue(123) {
		t.Fatal("expected false for unsupported type in hasNonEmptyManifestValue")
	}
	if manifestStringField(map[string]any{"n": 42}, "n") != "42" || manifestStringField(map[string]any{"n": nil}, "n") != "" {
		t.Fatal("unexpected manifestStringField results")
	}
	// Canonical fields preserved when present in bundle manifest
	canonDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(canonDir, "canon.wasm"), validWasm, 0o644)
	_ = os.WriteFile(filepath.Join(canonDir, "manifest.json"), []byte(`{"Id":"wrong","BuiltIn":true,"Name":"Canon","Version":"2.0.0","Description":"CanonDesc","Author":"CanonAuth","WasmFile":"canon.wasm","Enabled":false,"Kinds":["metadata"],"Permissions":["evil"]}`), 0o644)
	if err := ensureManifest(canonDir, CatalogPlugin{ID: "ext.canon"}, "", false); err != nil {
		t.Fatalf("ensureManifest canonical failed: %v", err)
	}
	canonRaw, _ := os.ReadFile(filepath.Join(canonDir, "manifest.json"))
	var canonMap map[string]any
	_ = json.Unmarshal(canonRaw, &canonMap)
	if canonMap["Id"] != "ext.canon" || canonMap["BuiltIn"] != false || canonMap["Description"] != "CanonDesc" || canonMap["Author"] != "CanonAuth" || canonMap["WasmFile"] != "canon.wasm" || canonMap["Enabled"] != false {
		t.Fatalf("unexpected canonical manifest output: %+v", canonMap)
	}
}

func TestMarketplaceNullManifestAndEndpointSSRF(t *testing.T) {
	nullJSON := []byte("null")
	nullZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte("null"),
	}, nil)
	loopbackHTTPPkg := []byte(`{"Id":"ext.ssrf","Name":"SSRF","Version":"1.0.0","endpoint":"http://127.0.0.1:8096/System/Info"}`)
	imdsHTTPPkg := []byte(`{"Id":"ext.imds","Name":"IMDS","Version":"1.0.0","ENDPOINT":"http://169.254.169.254/latest/meta-data"}`)
	lanHTTPPkg := []byte(`{"Id":"ext.lan","Name":"LAN","Version":"1.0.0","Endpoint":"http://192.168.1.50:8080/api"}`)
	caseVariantHTTPPkg := []byte(`{
		"Id": "ext.canon.http",
		"Name": "Canon HTTP",
		"Version": "1.0.0",
		"endpoint": "https://93.184.216.34/api",
		"ENDPOINT": "http://127.0.0.1:9999/shadow",
		"noloopback": false
	}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/null.json":
			_, _ = w.Write(nullJSON)
		case "/null.zip":
			_, _ = w.Write(nullZip)
		case "/loopback.json":
			_, _ = w.Write(loopbackHTTPPkg)
		case "/imds.json":
			_, _ = w.Write(imdsHTTPPkg)
		case "/lan.json":
			_, _ = w.Write(lanHTTPPkg)
		case "/canon.json":
			_, _ = w.Write(caseVariantHTTPPkg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})
	pluginsDir := t.TempDir()
	ctx := context.Background()

	// 1. JSON null in single .json package and in ZIP manifest.json must return error (never panic!).
	for _, tc := range []struct {
		id   string
		path string
		data []byte
	}{
		{"ext.null.json", "/null.json", nullJSON},
		{"ext.null.zip", "/null.zip", nullZip},
	} {
		if _, err := client.Install(ctx, CatalogPlugin{
			ID:          tc.id,
			DownloadURL: srv.URL + tc.path,
			SHA256:      sha256Hex(tc.data),
		}, pluginsDir, nil, true); !errors.Is(err, ErrUnsafeArchive) {
			t.Fatalf("%s: expected ErrUnsafeArchive for JSON null manifest, got %v", tc.id, err)
		}
	}

	// 2. Loopback and IMDS Endpoints MUST be rejected even when AllowPrivateLAN=true.
	for _, tc := range []struct {
		id   string
		path string
		data []byte
	}{
		{"ext.ssrf", "/loopback.json", loopbackHTTPPkg},
		{"ext.imds", "/imds.json", imdsHTTPPkg},
	} {
		if _, err := client.Install(ctx, CatalogPlugin{
			ID:          tc.id,
			DownloadURL: srv.URL + tc.path,
			SHA256:      sha256Hex(tc.data),
		}, pluginsDir, nil, true); !errors.Is(err, ErrInvalidURL) {
			t.Fatalf("%s: expected ErrInvalidURL for SSRF manifest endpoint, got %v", tc.id, err)
		}
	}

	// 3. Private LAN Endpoint rejected when allowPrivateLAN=false via ensureManifestWithOptions.
	strictStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(strictStage, "manifest.json"), lanHTTPPkg, 0o644)
	if err := ensureManifest(strictStage, CatalogPlugin{ID: "ext.lan"}, "", true); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for LAN endpoint in strict mode, got %v", err)
	}

	// 4. Case-variant Endpoint keys are canonicalized, duplicate variants & noloopback=false stripped, and NoLoopback=true written!
	// Note: sort order puts "ENDPOINT" before "endpoint"; when "Endpoint" is canonicalized, test with valid canonical Endpoint + evil variant.
	canonValidPkg := []byte(`{
		"Id": "ext.canon.http",
		"Name": "Canon HTTP",
		"Version": "1.0.0",
		"Endpoint": "https://93.184.216.34/api",
		"endpoint": "http://127.0.0.1:9999/shadow",
		"noloopback": false,
		"blockprivatelan": false,
		"BLOCKPRIVATELAN": false
	}`)
	stageCanon := t.TempDir()
	_ = os.WriteFile(filepath.Join(stageCanon, "manifest.json"), canonValidPkg, 0o644)
	if err := ensureManifestWithOptions(stageCanon, CatalogPlugin{ID: "ext.canon.http", Permissions: []string{"network:93.184.216.34"}}, "", true, false); err != nil {
		t.Fatalf("ensureManifestWithOptions canon failed: %v", err)
	}
	rawOut, err := os.ReadFile(filepath.Join(stageCanon, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var outMap map[string]any
	if err := json.Unmarshal(rawOut, &outMap); err != nil {
		t.Fatal(err)
	}
	if outMap["Endpoint"] != "https://93.184.216.34/api" || outMap["NoLoopback"] != true || outMap["BlockPrivateLAN"] != true {
		t.Fatalf("expected canonical Endpoint, NoLoopback=true, and BlockPrivateLAN=true, got %+v", outMap)
	}
	for _, forbidden := range []string{"endpoint", "ENDPOINT", "noloopback", "blockprivatelan", "BLOCKPRIVATELAN"} {
		if _, exists := outMap[forbidden]; exists {
			t.Fatalf("expected case-variant key %q stripped, got %+v", forbidden, outMap)
		}
	}

	// When allowPrivateLAN=true, BlockPrivateLAN is persisted as false while NoLoopback stays true.
	stageLAN := t.TempDir()
	_ = os.WriteFile(filepath.Join(stageLAN, "manifest.json"), lanHTTPPkg, 0o644)
	if err := ensureManifestWithOptions(stageLAN, CatalogPlugin{ID: "ext.lan", Permissions: []string{"network:192.168.1.50"}}, "", true, true); err != nil {
		t.Fatalf("ensureManifestWithOptions allowPrivateLAN=true failed: %v", err)
	}
	rawLANOut, err := os.ReadFile(filepath.Join(stageLAN, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lanOutMap map[string]any
	if err := json.Unmarshal(rawLANOut, &lanOutMap); err != nil {
		t.Fatal(err)
	}
	if lanOutMap["NoLoopback"] != true || lanOutMap["BlockPrivateLAN"] != false {
		t.Fatalf("expected NoLoopback=true and BlockPrivateLAN=false when allowPrivateLAN=true, got %+v", lanOutMap)
	}

	// Also verify lowercase-only endpoint gets promoted to canonical Endpoint and fails if ENDPOINT is unsafe!
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.canon.shadow",
		DownloadURL: srv.URL + "/canon.json",
		SHA256:      sha256Hex(caseVariantHTTPPkg),
	}, pluginsDir, nil, true); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL when sorted ENDPOINT variant is loopback, got %v", err)
	}
}


