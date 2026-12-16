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
