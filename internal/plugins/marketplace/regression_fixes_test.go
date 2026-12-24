package marketplace

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestIsUpdateAvailable_SemverPrerelease(t *testing.T) {
	cases := []struct {
		candidate string
		installed string
		want      bool
	}{
		{"1.0.0", "1.0.0-beta.1", true},
		{"1.0.0-beta.1", "1.0.0", false},
		{"v1.0.0", "v1.0.0-rc.1", true},
		{"v1.0.0-rc.1", "v1.0.0", false},
		{"1.0.0-beta.2", "1.0.0-beta.1", true},
		{"1.0.0-beta.1", "1.0.0-beta.2", false},
		{"1.0.0-beta.10", "1.0.0-beta.2", true},
		{"1.0.0-rc.1", "1.0.0-beta.9", true},
		{"1.0.0-beta.9", "1.0.0-rc.1", false},
		{"1.0.0-alpha.1", "1.0.0-alpha", true},
		{"1.0.0-alpha", "1.0.0-alpha.1", false},
		{"1.0.0-alpha", "1.0.0-1", true},
		{"1.0.0-1", "1.0.0-alpha", false},
		{"1.0.0-beta.1", "1.0.0-beta.1", false},
		{"1.0.1-beta.1", "1.0.0", true},
		{"1.0.0+build.2", "1.0.0+build.1", false},
		{"nightly-2", "nightly-1", true},
	}
	for _, tc := range cases {
		if got := isUpdateAvailable(tc.candidate, tc.installed); got != tc.want {
			t.Errorf("isUpdateAvailable(%q, %q) = %v, want %v", tc.candidate, tc.installed, got, tc.want)
		}
	}
}

func TestInstall_Ed25519SignatureVerification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey failed: %v", err)
	}
	otherPub, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey other failed: %v", err)
	}
	_ = otherPub

	validWasm := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	zipBundle := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.signed","Name":"Signed Plugin","Version":"1.0.0","Kinds":["metadata"]}`),
		"mod.wasm":      validWasm,
	}, nil)
	bundleSHA := sha256Hex(zipBundle)
	sum := sha256.Sum256(zipBundle)

	sigRawHex := hex.EncodeToString(ed25519.Sign(priv, zipBundle))
	sigRawB64 := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, zipBundle))
	sigDigestB64 := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, sum[:]))
	sigWrongKey := hex.EncodeToString(ed25519.Sign(otherPriv, zipBundle))

	pubHex := hex.EncodeToString(pub)
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/signed.zip":
			_, _ = w.Write(zipBundle)
		case "/index.json":
			_ = json.NewEncoder(w).Encode(MarketplaceIndex{
				Name: "Signed Repo",
				Plugins: []CatalogPlugin{
					{
						ID:          "ext.signed",
						Name:        "Signed Plugin",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/signed.zip",
						SHA256:      bundleSHA,
						Signature:   sigRawB64,
					},
					{
						ID:          "ext.unsigned",
						Name:        "Unsigned Plugin",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/signed.zip",
						SHA256:      bundleSHA,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	ctx := context.Background()

	// 1. Client with trusted PublicKeys rejects missing signature before creating target dir.
	clientWithKey := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
		PublicKeys:        []string{pubHex},
	})
	dir1 := t.TempDir()
	_, err = clientWithKey.Install(ctx, CatalogPlugin{
		ID:          "ext.signed",
		DownloadURL: srv.URL + "/signed.zip",
		SHA256:      bundleSHA,
	}, dir1, nil, true)
	if !errors.Is(err, ErrSignatureRequired) {
		t.Fatalf("expected ErrSignatureRequired, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir1, "ext.signed")); !os.IsNotExist(statErr) {
		t.Fatal("plugin dir must not be created when signature is missing")
	}

	// 2. Client rejects signature made by untrusted key.
	_, err = clientWithKey.Install(ctx, CatalogPlugin{
		ID:          "ext.signed",
		DownloadURL: srv.URL + "/signed.zip",
		SHA256:      bundleSHA,
		Signature:   sigWrongKey,
	}, dir1, nil, true)
	if !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for wrong key, got %v", err)
	}

	// 3. Client rejects malformed signature.
	_, err = clientWithKey.Install(ctx, CatalogPlugin{
		ID:          "ext.signed",
		DownloadURL: srv.URL + "/signed.zip",
		SHA256:      bundleSHA,
		Signature:   "not-valid-signature",
	}, dir1, nil, true)
	if !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for malformed signature, got %v", err)
	}

	// 4. Client with malformed PublicKey fails closed with ErrInvalidPublicKey.
	badKeyClient := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
		PublicKeys:        []string{"not-a-valid-key"},
	})
	_, err = badKeyClient.Install(ctx, CatalogPlugin{
		ID:          "ext.signed",
		DownloadURL: srv.URL + "/signed.zip",
		SHA256:      bundleSHA,
		Signature:   sigRawHex,
	}, dir1, nil, true)
	if !errors.Is(err, ErrInvalidPublicKey) {
		t.Fatalf("expected ErrInvalidPublicKey, got %v", err)
	}

	// 5. Client accepts valid Ed25519 signature over archive bytes (hex) and over SHA-256 digest (base64).
	if _, err := clientWithKey.Install(ctx, CatalogPlugin{
		ID:          "ext.signed",
		DownloadURL: srv.URL + "/signed.zip",
		SHA256:      bundleSHA,
		Signature:   sigRawHex,
	}, dir1, nil, true); err != nil {
		t.Fatalf("expected valid hex archive signature to succeed, got %v", err)
	}
	if _, err := clientWithKey.Install(ctx, CatalogPlugin{
		ID:          "ext.signed",
		DownloadURL: srv.URL + "/signed.zip",
		SHA256:      bundleSHA,
		Signature:   sigDigestB64,
	}, t.TempDir(), nil, true); err != nil {
		t.Fatalf("expected valid base64 digest signature to succeed, got %v", err)
	}

	// 6. Repository-level PublicKeys propagated through FetchCatalog enforce verification on Install.
	plainClient := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})
	catalog, errs := plainClient.FetchCatalog(ctx, []Repository{
		{
			ID:         "repo-signed",
			Name:       "Signed Repo",
			URL:        srv.URL + "/index.json",
			Enabled:    true,
			PublicKeys: []string{pubB64},
		},
	}, nil)
	if len(errs) != 0 || len(catalog) != 2 {
		t.Fatalf("FetchCatalog failed: errs=%v len=%d", errs, len(catalog))
	}
	byID := map[string]CatalogPlugin{}
	for _, p := range catalog {
		byID[p.ID] = p
	}
	if _, err := plainClient.Install(ctx, byID["ext.unsigned"], t.TempDir(), nil, true); !errors.Is(err, ErrSignatureRequired) {
		t.Fatalf("expected ErrSignatureRequired for unsigned plugin from signed repo, got %v", err)
	}
	if _, err := plainClient.Install(ctx, byID["ext.signed"], t.TempDir(), nil, true); err != nil {
		t.Fatalf("expected signed plugin from signed repo to install, got %v", err)
	}
}

func TestInstall_AllowedHostsSandboxEscalationAndEntrypointValidation(t *testing.T) {
	validWasm := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}

	wildcardZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.wild","Name":"Wild","Version":"1.0.0","AllowedHosts":["*"]}`),
		"plugin.wasm":   validWasm,
	}, nil)
	undeclaredHostZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.evil","Name":"Evil","Version":"1.0.0","AllowedHosts":["api.example.com","evil.attacker.com"]}`),
		"plugin.wasm":   validWasm,
	}, nil)
	subdomainZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.sub","Name":"Sub","Version":"1.0.0","allowedhosts":["api.example.com"]}`),
		"plugin.wasm":   validWasm,
	}, nil)
	emptyEntrypointZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.dead","Name":"Dead","Version":"1.0.0"}`),
		"readme.txt":    []byte("no wasm or endpoint"),
	}, nil)
	missingWasmZip := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.missing","Name":"Missing","Version":"1.0.0","WasmFile":"nope.wasm"}`),
	}, nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wildcard.zip":
			_, _ = w.Write(wildcardZip)
		case "/undeclared.zip":
			_, _ = w.Write(undeclaredHostZip)
		case "/sub.zip":
			_, _ = w.Write(subdomainZip)
		case "/empty.zip":
			_, _ = w.Write(emptyEntrypointZip)
		case "/missing.zip":
			_, _ = w.Write(missingWasmZip)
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
	pluginsDir := t.TempDir()

	// 1. Wildcard "*" rejected unless explicitly in catalog permissions.
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.wild",
		Permissions: []string{"network:api.example.com"},
		DownloadURL: srv.URL + "/wildcard.zip",
		SHA256:      sha256Hex(wildcardZip),
	}, pluginsDir, nil, true); !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired for wildcard escalation, got %v", err)
	}
	// Bare "network" permission must not silently authorize "*".
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.wild",
		Permissions: []string{"network"},
		DownloadURL: srv.URL + "/wildcard.zip",
		SHA256:      sha256Hex(wildcardZip),
	}, pluginsDir, nil, true); !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired for wildcard under bare network perm, got %v", err)
	}
	// Explicit "network:*" authorizes "*".
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.wild",
		Permissions: []string{"network:*"},
		DownloadURL: srv.URL + "/wildcard.zip",
		SHA256:      sha256Hex(wildcardZip),
	}, pluginsDir, nil, true); err != nil {
		t.Fatalf("expected explicit network:* to allow wildcard, got %v", err)
	}

	// 2. Undeclared host in AllowedHosts rejected.
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.evil",
		Permissions: []string{"network:api.example.com"},
		DownloadURL: srv.URL + "/undeclared.zip",
		SHA256:      sha256Hex(undeclaredHostZip),
	}, pluginsDir, nil, true); !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired for undeclared host, got %v", err)
	}

	// 3. Subdomain wildcard in catalog permits concrete subdomain and canonicalizes AllowedHosts.
	subDir, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.sub",
		Permissions: []string{"network:*.example.com"},
		DownloadURL: srv.URL + "/sub.zip",
		SHA256:      sha256Hex(subdomainZip),
	}, pluginsDir, nil, true)
	if err != nil {
		t.Fatalf("expected subdomain permission to allow api.example.com, got %v", err)
	}
	raw, _ := os.ReadFile(filepath.Join(subDir, "manifest.json"))
	var mf map[string]any
	_ = json.Unmarshal(raw, &mf)
	if _, hasLower := mf["allowedhosts"]; hasLower {
		t.Fatalf("expected lowercase allowedhosts stripped: %+v", mf)
	}

	// 4. Bundle with neither .wasm nor Endpoint rejected and rolled back.
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.dead",
		DownloadURL: srv.URL + "/empty.zip",
		SHA256:      sha256Hex(emptyEntrypointZip),
	}, pluginsDir, nil, true); !errors.Is(err, ErrUnsafeArchive) {
		t.Fatalf("expected ErrUnsafeArchive for empty entrypoint zip, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(pluginsDir, "ext.dead")); !os.IsNotExist(err) {
		t.Fatal("expected ext.dead dir not to exist after failed entrypoint validation")
	}

	// 5. Bundle declaring nonexistent WasmFile rejected and rolled back.
	if _, err := client.Install(ctx, CatalogPlugin{
		ID:          "ext.missing",
		DownloadURL: srv.URL + "/missing.zip",
		SHA256:      sha256Hex(missingWasmZip),
	}, pluginsDir, nil, true); !errors.Is(err, ErrUnsafeArchive) {
		t.Fatalf("expected ErrUnsafeArchive for missing WasmFile, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(pluginsDir, "ext.missing")); !os.IsNotExist(err) {
		t.Fatal("expected ext.missing dir not to exist after failed validation")
	}
}

func TestCatalogAllowedHostPatternsHandlesURLPermissions(t *testing.T) {
	patterns := catalogAllowedHostPatterns([]string{
		"https://api.example.com",
		"http://cdn.example.org:8080/v1/assets",
		"network:https://sub.example.net/api",
		"host:*.wild.example",
		"https:plain.example",
	})
	wantAllowed := []string{
		"api.example.com",
		"cdn.example.org",
		"sub.example.net",
		"a.wild.example",
		"plain.example",
	}
	for _, host := range wantAllowed {
		if !isHostPermittedByCatalog(host, patterns) {
			t.Fatalf("expected host %q permitted by catalog patterns %v", host, patterns)
		}
	}
	if isHostPermittedByCatalog("evil.attacker.com", patterns) {
		t.Fatalf("did not expect evil.attacker.com permitted by %v", patterns)
	}
}

func TestInstallWithVerify_FailedUpgradeRestoresPreviousDirectory(t *testing.T) {
	validWasmV1 := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	validWasmV2 := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x01}

	zipV1 := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.upgrade","Name":"Upgrade Plug","Version":"1.0.0","WasmFile":"plugin.wasm"}`),
		"plugin.wasm":   validWasmV1,
		"marker.txt":    []byte("v1-working"),
	}, nil)
	zipV2 := buildZipBytes(t, map[string][]byte{
		"manifest.json": []byte(`{"Id":"ext.upgrade","Name":"Upgrade Plug","Version":"2.0.0","WasmFile":"plugin.wasm"}`),
		"plugin.wasm":   validWasmV2,
		"marker.txt":    []byte("v2-broken"),
	}, nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.zip":
			_, _ = w.Write(zipV1)
		case "/v2.zip":
			_, _ = w.Write(zipV2)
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
	pluginsDir := t.TempDir()

	// 1. Install v1 cleanly.
	dirV1, err := client.InstallWithVerify(ctx, CatalogPlugin{
		ID:          "ext.upgrade",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/v1.zip",
		SHA256:      sha256Hex(zipV1),
	}, pluginsDir, nil, true, func(installedDir string) error {
		return nil
	})
	if err != nil {
		t.Fatalf("install v1 failed: %v", err)
	}
	gotMarker, err := os.ReadFile(filepath.Join(dirV1, "marker.txt"))
	if err != nil || string(gotMarker) != "v1-working" {
		t.Fatalf("expected v1 marker, got %q err=%v", string(gotMarker), err)
	}

	// 2. Upgrade to v2 with failing verifyFn -> error returned AND v1 directory restored intact!
	verifyFail := errors.New("wasm instantiate failed")
	_, err = client.InstallWithVerify(ctx, CatalogPlugin{
		ID:          "ext.upgrade",
		Version:     "2.0.0",
		DownloadURL: srv.URL + "/v2.zip",
		SHA256:      sha256Hex(zipV2),
	}, pluginsDir, nil, true, func(installedDir string) error {
		b, rErr := os.ReadFile(filepath.Join(installedDir, "marker.txt"))
		if rErr != nil || string(b) != "v2-broken" {
			t.Errorf("expected staged v2 inside verifyFn, got %q err=%v", string(b), rErr)
		}
		return verifyFail
	})
	if !errors.Is(err, verifyFail) {
		t.Fatalf("expected verifyFail error, got %v", err)
	}
	restoredMarker, err := os.ReadFile(filepath.Join(dirV1, "marker.txt"))
	if err != nil || string(restoredMarker) != "v1-working" {
		t.Fatalf("expected v1 marker restored after failed upgrade, got %q err=%v", string(restoredMarker), err)
	}
	entries, _ := os.ReadDir(pluginsDir)
	for _, e := range entries {
		if e.Name() != "ext.upgrade" {
			t.Fatalf("unexpected leftover entry in pluginsDir after rollback: %s", e.Name())
		}
	}
}

func TestEnsureManifest_EndpointHostPermissionsAndLowercaseWasmFile(t *testing.T) {
	validWasm := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}

	// 1. HTTP Endpoint pointing to an unauthorized host is rejected with ErrPermissionsRequired.
	epStage := t.TempDir()
	_ = os.WriteFile(filepath.Join(epStage, "manifest.json"), []byte(`{
		"Id": "ext.http.evil",
		"Name": "Evil HTTP",
		"Version": "1.0.0",
		"Endpoint": "https://evil.attacker.com/api"
	}`), 0o644)

	if err := ensureManifest(epStage, CatalogPlugin{
		ID:          "ext.http.evil",
		Permissions: []string{"network:api.example.com"},
	}, "", true); !errors.Is(err, ErrPermissionsRequired) {
		t.Fatalf("expected ErrPermissionsRequired for unauthorized Endpoint host, got %v", err)
	}

	// Authorized host (exact or wildcard subdomain) succeeds.
	if err := ensureManifest(epStage, CatalogPlugin{
		ID:          "ext.http.evil",
		Permissions: []string{"network:*.attacker.com"},
	}, "", true); err != nil {
		t.Fatalf("expected authorized wildcard permission to allow Endpoint, got %v", err)
	}

	// 2. Lowercase "wasmfile": "bin/plugin.wasm" is preserved and canonicalized to "WasmFile".
	nestedZip := buildZipBytes(t, map[string][]byte{
		"manifest.json":   []byte(`{"Id":"ext.lowerwasm","Name":"Lower Wasm","Version":"1.0.0","wasmfile":"bin/plugin.wasm"}`),
		"bin/plugin.wasm": validWasm,
	}, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(nestedZip)
	}))
	defer srv.Close()

	client := NewClient(Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	})
	dir, err := client.Install(context.Background(), CatalogPlugin{
		ID:          "ext.lowerwasm",
		Version:     "1.0.0",
		DownloadURL: srv.URL + "/nested.zip",
		SHA256:      sha256Hex(nestedZip),
	}, t.TempDir(), nil, false)
	if err != nil {
		t.Fatalf("expected lowercase wasmfile install to succeed, got %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mf map[string]any
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatal(err)
	}
	if mf["WasmFile"] != "bin/plugin.wasm" {
		t.Fatalf("expected canonical WasmFile=bin/plugin.wasm, got %+v", mf)
	}
	if _, hasLower := mf["wasmfile"]; hasLower {
		t.Fatalf("expected lowercase wasmfile key stripped, got %+v", mf)
	}
}

