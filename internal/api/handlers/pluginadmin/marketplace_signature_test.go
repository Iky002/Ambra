package pluginadmin

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/marketplace"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestMarketplaceRepositoryPublicKeysAndSignatureVerification(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "marketplace_sig.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	_, wrongPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate wrong ed25519 key: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	wasmBytes := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	wasmSum := sha256.Sum256(wasmBytes)
	wasmHex := hex.EncodeToString(wasmSum[:])

	validSig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, wasmBytes))
	badSig := base64.StdEncoding.EncodeToString(ed25519.Sign(wrongPriv, wasmBytes))

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			_ = json.NewEncoder(w).Encode(marketplace.MarketplaceIndex{
				Name: "SignedRepo",
				Plugins: []marketplace.CatalogPlugin{
					{
						ID:          "signed.unsigned",
						Name:        "Unsigned Plugin",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/plugin.wasm",
						SHA256:      wasmHex,
					},
					{
						ID:          "signed.badsig",
						Name:        "Bad Signature Plugin",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/plugin.wasm",
						SHA256:      wasmHex,
						Signature:   badSig,
					},
					{
						ID:          "signed.valid",
						Name:        "Valid Signed Plugin",
						Version:     "1.0.0",
						Runtime:     "wasm",
						DownloadURL: srvURL + "/plugin.wasm",
						SHA256:      wasmHex,
						Signature:   validSig,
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
	pluginsDir := filepath.Join(tmp, "plugins")
	h := New(reg, store)
	h.SetPluginsDir(pluginsDir)
	h.SetMarketplaceClient(marketplace.NewClient(marketplace.Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	}))

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Invalid public key is rejected with 400 Bad Request
	badRepoBody, _ := json.Marshal(map[string]any{
		"name":        "BadKeyRepo",
		"url":         srvURL + "/index.json",
		"public_keys": []string{"not-a-valid-ed25519-key"},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(badRepoBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid public_keys, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Valid public key is accepted (201) and persisted across handler reloads
	addRepoBody, _ := json.Marshal(map[string]any{
		"name":        "SignedRepo",
		"url":         srvURL + "/index.json",
		"public_keys": []string{pubB64},
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Repositories", bytes.NewReader(addRepoBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid signed repo, got %d: %s", rec.Code, rec.Body.String())
	}
	var addResp struct {
		Repository marketplace.Repository `json:"repository"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &addResp); err != nil {
		t.Fatalf("unmarshal add repo response: %v", err)
	}
	if len(addResp.Repository.PublicKeys) != 1 || addResp.Repository.PublicKeys[0] != pubB64 {
		t.Fatalf("expected persisted public_keys [%q], got %+v", pubB64, addResp.Repository.PublicKeys)
	}

	// Verify persistence via fresh handler backed by the same store
	hReloaded := New(reg, store)
	hReloaded.SetPluginsDir(pluginsDir)
	hReloaded.SetMarketplaceClient(marketplace.NewClient(marketplace.Options{
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
		AllowPrivateLAN:   true,
	}))
	muxReloaded := http.NewServeMux()
	hReloaded.RegisterRoutes(muxReloaded, AuthFuncs{})

	listRec := httptest.NewRecorder()
	muxReloaded.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/Plugins/Marketplace/Repositories", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET Repositories status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Repositories []marketplace.Repository `json:"repositories"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list repos: %v", err)
	}
	if len(listResp.Repositories) != 1 || len(listResp.Repositories[0].PublicKeys) != 1 || listResp.Repositories[0].PublicKeys[0] != pubB64 {
		t.Fatalf("expected reloaded repo to retain public_keys, got %+v", listResp.Repositories)
	}

	// 3. Unsigned plugin install from signed repo -> 400 Bad Request
	unsignedBody, _ := json.Marshal(map[string]any{
		"plugin_id":          "signed.unsigned",
		"repository_id":      addResp.Repository.ID,
		"accept_permissions": true,
	})
	rec = httptest.NewRecorder()
	muxReloaded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(unsignedBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsigned plugin on signed repo, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Bad signature plugin install from signed repo -> 400 Bad Request
	badSigBody, _ := json.Marshal(map[string]any{
		"plugin_id":          "signed.badsig",
		"repository_id":      addResp.Repository.ID,
		"accept_permissions": true,
	})
	rec = httptest.NewRecorder()
	muxReloaded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(badSigBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad signature plugin on signed repo, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Validly signed plugin install -> 200 OK
	validBody, _ := json.Marshal(map[string]any{
		"plugin_id":          "signed.valid",
		"repository_id":      addResp.Repository.ID,
		"accept_permissions": true,
	})
	rec = httptest.NewRecorder()
	muxReloaded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Plugins/Marketplace/Install", bytes.NewReader(validBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for validly signed plugin, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(pluginsDir, "signed.valid", "manifest.json")); err != nil {
		t.Fatalf("expected signed.valid manifest.json to be installed: %v", err)
	}
}
