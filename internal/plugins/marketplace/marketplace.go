package marketplace

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	// ConfigKeyRepos is the server_config key storing the JSON array of Repository entries.
	ConfigKeyRepos = "plugin_marketplace:repos"

	maxIndexBytes           = 4 << 20  // 4 MiB
	maxDownloadBytes        = 32 << 20 // 32 MiB
	maxZipUncompressedBytes = 64 << 20 // 64 MiB
	maxZipFiles             = 256
	maxPluginIDLen          = 128
)

var (
	ErrInvalidURL          = errors.New("marketplace: invalid or disallowed url")
	ErrInvalidPluginID     = errors.New("marketplace: invalid plugin id")
	ErrBuiltInPlugin       = errors.New("marketplace: cannot overwrite built-in plugin")
	ErrPermissionsRequired = errors.New("marketplace: plugin requires explicit permission acceptance")
	ErrInvalidSHA256       = errors.New("marketplace: valid 64-char hex sha256 is required")
	ErrChecksumMismatch    = errors.New("marketplace: downloaded package sha256 mismatch")
	ErrPackageTooLarge     = errors.New("marketplace: package exceeds maximum allowed size")
	ErrUnsafeArchive       = errors.New("marketplace: unsafe archive contents")
	ErrNotFound            = errors.New("marketplace: not found")
	ErrRepositoryExists    = errors.New("marketplace: repository already exists")
	ErrSignatureRequired   = errors.New("marketplace: package signature is required")
	ErrInvalidSignature    = errors.New("marketplace: invalid package signature")
	ErrInvalidPublicKey    = errors.New("marketplace: invalid ed25519 public key")
)

var (
	validPluginIDRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	validSHA256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Repository represents a configured remote plugin marketplace index source.
type Repository struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	URL        string   `json:"url"`
	Enabled    bool     `json:"enabled"`
	PublicKeys []string `json:"public_keys,omitempty"`
}

// MarketplaceIndex is the remote JSON schema served by a marketplace repository URL.
type MarketplaceIndex struct {
	Name      string          `json:"name"`
	UpdatedAt string          `json:"updated_at,omitempty"`
	Plugins   []CatalogPlugin `json:"plugins"`
}

// CatalogPlugin describes a plugin entry in a remote marketplace index.
type CatalogPlugin struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	Description      string   `json:"description"`
	Author           string   `json:"author,omitempty"`
	Runtime          string   `json:"runtime"` // "wasm" or "http"
	Kinds            []string `json:"kinds"`
	Permissions      []string `json:"permissions"`
	DownloadURL          string   `json:"download_url"`
	SHA256               string   `json:"sha256"`
	Signature            string   `json:"signature,omitempty"`
	Homepage             string   `json:"homepage,omitempty"`
	MinAmbraVersion      string   `json:"min_ambra_version,omitempty"`
	RepositoryID         string   `json:"repository_id,omitempty"`
	RepositoryName       string   `json:"repository_name,omitempty"`
	RepositoryPublicKeys []string `json:"-"`
	Installed            bool     `json:"installed"`
	InstalledVersion     string   `json:"installed_version,omitempty"`
	UpdateAvailable      bool     `json:"update_available"`
}

// Options configures a marketplace Client.
type Options struct {
	HTTPClient        *http.Client
	AllowInsecureHTTP bool
	AllowPrivateLAN   bool
	PublicKeys        []string
}

// Client fetches remote plugin catalogs and safely installs verified plugin packages.
type Client struct {
	httpClient        *http.Client
	allowInsecureHTTP bool
	allowPrivateLAN   bool
	publicKeys        []string
}

// NewClient creates a marketplace Client with SSRF-safe defaults.
func NewClient(opts Options) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		if opts.AllowPrivateLAN {
			hc = netutil.NewSafeHTTPClient(30*time.Second, true)
		} else {
			hc = netutil.NewSafeHTTPClientNoLoopback(30*time.Second, false)
		}
	}
	var pubKeys []string
	for _, k := range opts.PublicKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			pubKeys = append(pubKeys, trimmed)
		}
	}
	return &Client{
		httpClient:        hc,
		allowInsecureHTTP: opts.AllowInsecureHTTP,
		allowPrivateLAN:   opts.AllowPrivateLAN,
		publicKeys:        pubKeys,
	}
}

// ValidateURL verifies that rawURL is an allowed marketplace repository or download URL.
// HTTPS is required unless AllowInsecureHTTP is enabled or the host is loopback (for local/test use).
// SSRF targets (cloud metadata, link-local, and private IPs unless AllowPrivateLAN is set) are blocked.
func (c *Client) ValidateURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%w: empty url", ErrInvalidURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrInvalidURL)
	}

	switch scheme {
	case "https":
		// always allowed as a scheme
	case "http":
		if !c.allowInsecureHTTP && !isLoopbackHost(host) {
			return fmt.Errorf("%w: https is required", ErrInvalidURL)
		}
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, u.Scheme)
	}

	if c.allowPrivateLAN {
		if err := netutil.ValidateRemoteURL(trimmed, true); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidURL, err)
		}
	} else {
		if err := netutil.ValidateRemoteURLNoLoopback(trimmed, false); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidURL, err)
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(lower); err == nil {
		return addr.WithZone("").Unmap().IsLoopback()
	}
	return false
}

// ValidatePluginID checks that id is a safe slug without path traversal or reserved built-in prefixes.
func ValidatePluginID(id string) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || len(trimmed) > maxPluginIDLen {
		return fmt.Errorf("%w: empty or too long", ErrInvalidPluginID)
	}
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, `/\`) {
		return fmt.Errorf("%w: path traversal characters not allowed", ErrInvalidPluginID)
	}
	if !validPluginIDRe.MatchString(trimmed) {
		return fmt.Errorf("%w: must match [a-zA-Z0-9._-]+", ErrInvalidPluginID)
	}
	if plugins.IsBuiltInID(trimmed) {
		return fmt.Errorf("%w: reserved built-in prefix %q", ErrBuiltInPlugin, plugins.BuiltInIDPrefix)
	}
	return nil
}

// ValidateSHA256 validates and normalizes a 64-hex-character SHA-256 digest.
func ValidateSHA256(sum string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(sum))
	if !validSHA256Re.MatchString(norm) {
		return "", ErrInvalidSHA256
	}
	return norm, nil
}

// FetchIndex downloads and parses a MarketplaceIndex from repoURL.
func (c *Client) FetchIndex(ctx context.Context, repoURL string) (*MarketplaceIndex, error) {
	if err := c.ValidateURL(repoURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(repoURL), nil)
	if err != nil {
		return nil, fmt.Errorf("marketplace: build index request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("marketplace: fetch index: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("marketplace: index returned HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexBytes+1))
	if err != nil {
		return nil, fmt.Errorf("marketplace: read index body: %w", err)
	}
	if len(raw) > maxIndexBytes {
		return nil, fmt.Errorf("marketplace: index exceeds %d bytes", maxIndexBytes)
	}

	var idx MarketplaceIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, fmt.Errorf("marketplace: decode index json: %w", err)
	}
	if idx.Plugins == nil {
		idx.Plugins = []CatalogPlugin{}
	}
	return &idx, nil
}

// FetchCatalog aggregates plugins across all enabled repositories and annotates installation state from reg.
func (c *Client) FetchCatalog(ctx context.Context, repos []Repository, reg *plugins.Registry) ([]CatalogPlugin, []string) {
	result := make([]CatalogPlugin, 0)
	errs := make([]string, 0)

	for _, repo := range repos {
		if !repo.Enabled {
			continue
		}
		idx, err := c.FetchIndex(ctx, repo.URL)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s (%s): %v", repo.Name, repo.ID, err))
			continue
		}
		repoName := strings.TrimSpace(repo.Name)
		if repoName == "" {
			repoName = strings.TrimSpace(idx.Name)
		}
		for _, p := range idx.Plugins {
			p.RepositoryID = repo.ID
			p.RepositoryName = repoName
			if len(repo.PublicKeys) > 0 {
				p.RepositoryPublicKeys = append([]string(nil), repo.PublicKeys...)
			}
			if p.Kinds == nil {
				p.Kinds = []string{}
			}
			if p.Permissions == nil {
				p.Permissions = []string{}
			}
			if reg != nil {
				if installed, ok := reg.Get(p.ID); ok && installed != nil {
					mf := installed.Manifest()
					p.Installed = true
					p.InstalledVersion = mf.Version
					p.UpdateAvailable = isUpdateAvailable(p.Version, mf.Version)
				}
			}
			result = append(result, p)
		}
	}
	return result, errs
}

func splitSemverParts(v string) (core string, prerelease string) {
	// Strip optional SemVer build metadata (+...) which does not affect precedence.
	if plus := strings.IndexByte(v, '+'); plus >= 0 {
		v = v[:plus]
	}
	if dash := strings.IndexByte(v, '-'); dash >= 0 {
		return v[:dash], v[dash+1:]
	}
	return v, ""
}

func comparePrerelease(cPre, iPre string) int {
	if cPre == iPre {
		return 0
	}
	if cPre == "" {
		return 1 // release > prerelease
	}
	if iPre == "" {
		return -1 // prerelease < release
	}
	cIDs := strings.Split(cPre, ".")
	iIDs := strings.Split(iPre, ".")
	minLen := len(cIDs)
	if len(iIDs) < minLen {
		minLen = len(iIDs)
	}
	for idx := 0; idx < minLen; idx++ {
		ca, ia := cIDs[idx], iIDs[idx]
		if ca == ia {
			continue
		}
		cn, cerr := strconv.Atoi(ca)
		in, ierr := strconv.Atoi(ia)
		cNum := cerr == nil && cn >= 0
		iNum := ierr == nil && in >= 0
		switch {
		case cNum && iNum:
			if cn > in {
				return 1
			}
			return -1
		case cNum && !iNum:
			return -1 // numeric identifiers always have lower precedence than non-numeric
		case !cNum && iNum:
			return 1
		default:
			if ca > ia {
				return 1
			}
			return -1
		}
	}
	if len(cIDs) > len(iIDs) {
		return 1
	}
	if len(cIDs) < len(iIDs) {
		return -1
	}
	return 0
}

func isUpdateAvailable(candidate, installed string) bool {
	c := strings.TrimPrefix(strings.TrimSpace(candidate), "v")
	i := strings.TrimPrefix(strings.TrimSpace(installed), "v")
	if c == "" || i == "" || c == i {
		return false
	}
	cCore, cPre := splitSemverParts(c)
	iCore, iPre := splitSemverParts(i)
	cParts := strings.Split(cCore, ".")
	iParts := strings.Split(iCore, ".")
	maxLen := len(cParts)
	if len(iParts) > maxLen {
		maxLen = len(iParts)
	}
	for idx := 0; idx < maxLen; idx++ {
		var cv, iv int
		var cerr, ierr error
		if idx < len(cParts) {
			cv, cerr = strconv.Atoi(cParts[idx])
		}
		if idx < len(iParts) {
			iv, ierr = strconv.Atoi(iParts[idx])
		}
		if cerr != nil || ierr != nil {
			return c != i
		}
		if cv != iv {
			return cv > iv
		}
	}
	return comparePrerelease(cPre, iPre) > 0
}

// Install downloads, SHA-256 verifies, unpacks, and atomically installs a marketplace plugin into pluginsDir.
func (c *Client) Install(ctx context.Context, plugin CatalogPlugin, pluginsDir string, reg *plugins.Registry, acceptPermissions bool) (string, error) {
	return c.InstallWithVerify(ctx, plugin, pluginsDir, reg, acceptPermissions, nil)
}

// InstallWithVerify downloads, SHA-256 verifies, unpacks, and atomically installs a marketplace plugin
// into pluginsDir. When verifyFn is non-nil, it is invoked after swapping the staged bundle into targetDir;
// if verifyFn returns an error, the broken install is removed and any prior plugin directory is restored.
func (c *Client) InstallWithVerify(ctx context.Context, plugin CatalogPlugin, pluginsDir string, reg *plugins.Registry, acceptPermissions bool, verifyFn func(installedDir string) error) (string, error) {
	if strings.TrimSpace(pluginsDir) == "" {
		return "", errors.New("marketplace: plugins directory is not configured")
	}
	if err := ValidatePluginID(plugin.ID); err != nil {
		return "", err
	}
	if reg != nil {
		if existing, ok := reg.Get(plugin.ID); ok && existing != nil && existing.Manifest().BuiltIn {
			return "", fmt.Errorf("%w: %s", ErrBuiltInPlugin, plugin.ID)
		}
	}
	if len(plugin.Permissions) > 0 && !acceptPermissions {
		return "", ErrPermissionsRequired
	}
	expectedSHA, err := ValidateSHA256(plugin.SHA256)
	if err != nil {
		return "", err
	}
	if err := c.ValidateURL(plugin.DownloadURL); err != nil {
		return "", err
	}

	trustedKeys := c.trustedPublicKeysFor(plugin)
	payload, err := c.downloadAndVerify(ctx, plugin.DownloadURL, expectedSHA, plugin.Signature, trustedKeys)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		return "", fmt.Errorf("marketplace: create plugins dir: %w", err)
	}

	stageDir, err := os.MkdirTemp(pluginsDir, ".install-"+plugin.ID+"-*")
	if err != nil {
		return "", fmt.Errorf("marketplace: create staging dir: %w", err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if err := unpackPackage(payload, plugin, stageDir, acceptPermissions, c.allowPrivateLAN); err != nil {
		return "", err
	}

	targetDir := filepath.Join(pluginsDir, plugin.ID)
	if err := atomicSwapDir(pluginsDir, stageDir, targetDir, plugin.ID, verifyFn); err != nil {
		return "", err
	}
	cleanupStage = false
	return targetDir, nil
}

func (c *Client) trustedPublicKeysFor(plugin CatalogPlugin) []string {
	if len(c.publicKeys) == 0 && len(plugin.RepositoryPublicKeys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(c.publicKeys)+len(plugin.RepositoryPublicKeys))
	out := make([]string, 0, len(c.publicKeys)+len(plugin.RepositoryPublicKeys))
	for _, raw := range append(append([]string(nil), c.publicKeys...), plugin.RepositoryPublicKeys...) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func decodeFixedBytes(raw string, wantLen int) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty value")
	}
	if b, err := hex.DecodeString(trimmed); err == nil && len(b) == wantLen {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(trimmed); err == nil && len(b) == wantLen {
			return b, nil
		}
	}
	return nil, fmt.Errorf("expected %d-byte hex or base64 value", wantLen)
}

// ParseEd25519PublicKey parses a hex- or base64-encoded 32-byte Ed25519 public key.
func ParseEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	b, err := decodeFixedBytes(raw, ed25519.PublicKeySize)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPublicKey, err)
	}
	return ed25519.PublicKey(b), nil
}

// VerifyPackageSignature verifies an Ed25519 signature over either the raw archive bytes
// or its SHA-256 digest (32-byte binary digest or 64-char lowercase hex) against trustedKeys.
func VerifyPackageSignature(data []byte, signature string, trustedKeys []string) error {
	if len(trustedKeys) == 0 {
		return nil
	}
	if strings.TrimSpace(signature) == "" {
		return ErrSignatureRequired
	}
	sigBytes, err := decodeFixedBytes(signature, ed25519.SignatureSize)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	keys := make([]ed25519.PublicKey, 0, len(trustedKeys))
	for _, rawKey := range trustedKeys {
		pub, err := ParseEd25519PublicKey(rawKey)
		if err != nil {
			return err
		}
		keys = append(keys, pub)
	}
	sum := sha256.Sum256(data)
	hexSum := []byte(hex.EncodeToString(sum[:]))
	for _, pub := range keys {
		if ed25519.Verify(pub, data, sigBytes) ||
			ed25519.Verify(pub, sum[:], sigBytes) ||
			ed25519.Verify(pub, hexSum, sigBytes) {
			return nil
		}
	}
	return ErrInvalidSignature
}

func (c *Client) downloadAndVerify(ctx context.Context, downloadURL, expectedSHA, signature string, trustedKeys []string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(downloadURL), nil)
	if err != nil {
		return nil, fmt.Errorf("marketplace: build download request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("marketplace: download package: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("marketplace: package download returned HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("marketplace: read package: %w", err)
	}
	if len(data) > maxDownloadBytes {
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrPackageTooLarge, maxDownloadBytes)
	}

	sum := sha256.Sum256(data)
	gotSHA := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(gotSHA), []byte(expectedSHA)) != 1 {
		return nil, fmt.Errorf("%w: expected %s got %s", ErrChecksumMismatch, expectedSHA, gotSHA)
	}
	if err := VerifyPackageSignature(data, signature, trustedKeys); err != nil {
		return nil, err
	}
	return data, nil
}

func unpackPackage(data []byte, plugin CatalogPlugin, stageDir string, acceptPermissions, allowPrivateLAN bool) error {
	ext := strings.ToLower(path.Ext(urlPath(plugin.DownloadURL)))

	switch {
	case isZipPayload(data) || ext == ".zip":
		if err := extractZipSafe(data, stageDir); err != nil {
			return err
		}
		return ensureManifestWithOptions(stageDir, plugin, "", acceptPermissions, allowPrivateLAN)
	case isWasmPayload(data) || ext == ".wasm":
		wasmName := "plugin.wasm"
		if err := os.WriteFile(filepath.Join(stageDir, wasmName), data, 0o644); err != nil {
			return fmt.Errorf("marketplace: write wasm file: %w", err)
		}
		return ensureManifestWithOptions(stageDir, plugin, wasmName, acceptPermissions, allowPrivateLAN)
	case ext == ".json" || bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")):
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			return fmt.Errorf("marketplace: invalid manifest json package: %w", err)
		}
		if m == nil {
			return fmt.Errorf("%w: manifest json package must be a JSON object", ErrUnsafeArchive)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "manifest.json"), data, 0o644); err != nil {
			return fmt.Errorf("marketplace: write manifest file: %w", err)
		}
		return ensureManifestWithOptions(stageDir, plugin, "", acceptPermissions, allowPrivateLAN)
	default:
		return fmt.Errorf("%w: unsupported package format", ErrUnsafeArchive)
	}
}

func urlPath(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Path
}

func isZipPayload(data []byte) bool {
	return len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && (data[2] == 3 || data[2] == 5) && (data[3] == 4 || data[3] == 6)
}

func isWasmPayload(data []byte) bool {
	return len(data) >= 4 && data[0] == 0x00 && data[1] == 'a' && data[2] == 's' && data[3] == 'm'
}

func extractZipSafe(data []byte, stageDir string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnsafeArchive, err)
	}
	if len(zr.File) > maxZipFiles {
		return fmt.Errorf("%w: archive contains more than %d files", ErrUnsafeArchive, maxZipFiles)
	}

	absStage, err := filepath.Abs(stageDir)
	if err != nil {
		return err
	}

	var totalUncompressed int64
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlinks are not allowed (%s)", ErrUnsafeArchive, f.Name)
		}
		if strings.Contains(f.Name, `\`) || strings.HasPrefix(f.Name, "/") {
			return fmt.Errorf("%w: invalid archive entry path %q", ErrUnsafeArchive, f.Name)
		}
		cleaned := path.Clean(f.Name)
		if cleaned == "." || cleaned == "" {
			continue
		}
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
			return fmt.Errorf("%w: zip-slip path traversal %q", ErrUnsafeArchive, f.Name)
		}

		targetPath := filepath.Join(absStage, filepath.FromSlash(cleaned))
		rel, err := filepath.Rel(absStage, targetPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("%w: path escapes staging directory %q", ErrUnsafeArchive, f.Name)
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return fmt.Errorf("marketplace: mkdir %q: %w", cleaned, err)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return fmt.Errorf("marketplace: mkdir parent %q: %w", cleaned, err)
		}

		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("marketplace: open zip entry %q: %w", f.Name, err)
		}
		remaining := maxZipUncompressedBytes - totalUncompressed
		if remaining < 0 {
			_ = rc.Close()
			return fmt.Errorf("%w: uncompressed size exceeds %d bytes", ErrPackageTooLarge, maxZipUncompressedBytes)
		}
		content, err := io.ReadAll(io.LimitReader(rc, remaining+1))
		_ = rc.Close()
		if err != nil {
			return fmt.Errorf("marketplace: read zip entry %q: %w", f.Name, err)
		}
		totalUncompressed += int64(len(content))
		if totalUncompressed > maxZipUncompressedBytes {
			return fmt.Errorf("%w: uncompressed size exceeds %d bytes", ErrPackageTooLarge, maxZipUncompressedBytes)
		}

		if err := os.WriteFile(targetPath, content, 0o644); err != nil {
			return fmt.Errorf("marketplace: write zip entry %q: %w", cleaned, err)
		}
	}
	return nil
}

func hasNonEmptyManifestValue(v any) bool {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val) != ""
	case []any:
		for _, item := range val {
			if item != nil && strings.TrimSpace(fmt.Sprint(item)) != "" {
				return true
			}
		}
	case []string:
		for _, item := range val {
			if strings.TrimSpace(item) != "" {
				return true
			}
		}
	}
	return false
}

func manifestStringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func canonicalManifestStringField(m map[string]any, canonicalKey string) string {
	if s := manifestStringField(m, canonicalKey); s != "" {
		return s
	}
	var matchingKeys []string
	for k := range m {
		if strings.EqualFold(k, canonicalKey) {
			matchingKeys = append(matchingKeys, k)
		}
	}
	sort.Strings(matchingKeys)
	for _, k := range matchingKeys {
		if s := manifestStringField(m, k); s != "" {
			return s
		}
	}
	return ""
}

func ensureManifest(stageDir string, plugin CatalogPlugin, wasmFile string, acceptPermissions bool) error {
	return ensureManifestWithOptions(stageDir, plugin, wasmFile, acceptPermissions, false)
}

func extractManifestStringSlice(v any) ([]string, bool) {
	if v == nil {
		return nil, true
	}
	switch val := v.(type) {
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			trimmed := strings.TrimSpace(s)
			if trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, true
	case []string:
		out := make([]string, 0, len(val))
		for _, s := range val {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, true
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return nil, true
		}
		return []string{trimmed}, true
	default:
		return nil, false
	}
}

func normalizeHostPattern(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if s == "*" {
		return "*"
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			s = u.Hostname()
		}
	} else {
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			s = s[:slash]
		}
		if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
			s = host
		}
	}
	s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
	return s
}

func catalogAllowedHostPatterns(perms []string) []string {
	var patterns []string
	seen := make(map[string]struct{})
	add := func(pat string) {
		if pat == "" {
			return
		}
		if _, exists := seen[pat]; exists {
			return
		}
		seen[pat] = struct{}{}
		patterns = append(patterns, pat)
	}
	prefixes := []string{"network:", "http:", "https:", "host:", "hosts:", "allowed_host:"}
	for _, raw := range perms {
		trimmed := strings.TrimSpace(raw)
		lower := strings.ToLower(trimmed)
		if lower == "*" {
			add("*")
			continue
		}
		if schemeIdx := strings.Index(trimmed, "://"); schemeIdx > 0 && !strings.Contains(trimmed[:schemeIdx], ":") {
			add(normalizeHostPattern(trimmed))
			continue
		}
		for _, pfx := range prefixes {
			if strings.HasPrefix(lower, pfx) {
				rest := strings.TrimSpace(trimmed[len(pfx):])
				add(normalizeHostPattern(rest))
				break
			}
		}
	}
	return patterns
}

func isHostPermittedByCatalog(requestedHost string, catalogPatterns []string) bool {
	req := normalizeHostPattern(requestedHost)
	if req == "" {
		return false
	}
	if req == "*" {
		for _, pat := range catalogPatterns {
			if pat == "*" {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(req, "*.") {
		reqSuffix := req[1:]
		if len(reqSuffix) <= 1 {
			return false
		}
		for _, pat := range catalogPatterns {
			if pat == "*" || pat == req {
				return true
			}
			if strings.HasPrefix(pat, "*.") {
				patSuffix := pat[1:]
				if len(patSuffix) > 1 && strings.HasSuffix(reqSuffix, patSuffix) {
					return true
				}
			}
		}
		return false
	}
	for _, pat := range catalogPatterns {
		if pat == "*" || pat == req {
			return true
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:]
			if len(suffix) > 1 && strings.HasSuffix(req, suffix) && len(req) > len(suffix) {
				return true
			}
		}
	}
	return false
}

func validateStageWasmFile(stageDir, wasmFile string) error {
	trimmed := strings.TrimSpace(wasmFile)
	if trimmed == "" {
		return fmt.Errorf("%w: empty WasmFile", ErrUnsafeArchive)
	}
	if strings.Contains(trimmed, `\`) || strings.HasPrefix(trimmed, "/") || !strings.HasSuffix(strings.ToLower(trimmed), ".wasm") {
		return fmt.Errorf("%w: invalid WasmFile %q", ErrUnsafeArchive, wasmFile)
	}
	absStage, err := filepath.Abs(stageDir)
	if err != nil {
		return err
	}
	target := filepath.Clean(filepath.Join(absStage, filepath.FromSlash(trimmed)))
	rel, err := filepath.Rel(absStage, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%w: WasmFile %q escapes plugin directory", ErrUnsafeArchive, wasmFile)
	}
	info, err := os.Lstat(target)
	if err != nil {
		return fmt.Errorf("%w: WasmFile %q not found in plugin bundle", ErrUnsafeArchive, wasmFile)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: WasmFile %q must be a regular file", ErrUnsafeArchive, wasmFile)
	}
	return nil
}

func ensureManifestWithOptions(stageDir string, plugin CatalogPlugin, wasmFile string, acceptPermissions, allowPrivateLAN bool) error {
	manifestPath := filepath.Join(stageDir, "manifest.json")
	m := make(map[string]any)
	if raw, err := os.ReadFile(manifestPath); err == nil {
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("marketplace: parse bundle manifest.json: %w", err)
		}
		if m == nil {
			return fmt.Errorf("%w: bundle manifest.json must be a JSON object", ErrUnsafeArchive)
		}
	}

	// Inspect bundle manifest for network-capable fields (AllowedHosts / Endpoint) case-insensitively.
	var allowedHostKeys []string
	for k, v := range m {
		if strings.EqualFold(k, "AllowedHosts") {
			allowedHostKeys = append(allowedHostKeys, k)
		}
		if (strings.EqualFold(k, "AllowedHosts") || strings.EqualFold(k, "Endpoint")) && hasNonEmptyManifestValue(v) {
			if !acceptPermissions {
				return fmt.Errorf("%w: bundle manifest declares network access (%s)", ErrPermissionsRequired, k)
			}
		}
	}
	sort.Strings(allowedHostKeys)
	var requestedAllowedHosts []string
	seenReqHosts := make(map[string]struct{})
	for _, k := range allowedHostKeys {
		hosts, ok := extractManifestStringSlice(m[k])
		if !ok {
			return fmt.Errorf("%w: invalid AllowedHosts field in bundle manifest", ErrUnsafeArchive)
		}
		for _, h := range hosts {
			norm := normalizeHostPattern(h)
			if norm == "" {
				return fmt.Errorf("%w: invalid AllowedHosts entry %q", ErrUnsafeArchive, h)
			}
			if _, dup := seenReqHosts[norm]; dup {
				continue
			}
			seenReqHosts[norm] = struct{}{}
			requestedAllowedHosts = append(requestedAllowedHosts, norm)
		}
	}

	// Validate requested AllowedHosts against catalog-declared permissions to prevent sandbox escalation.
	if len(requestedAllowedHosts) > 0 {
		if !acceptPermissions {
			return fmt.Errorf("%w: bundle manifest declares AllowedHosts", ErrPermissionsRequired)
		}
		catalogPatterns := catalogAllowedHostPatterns(plugin.Permissions)
		for _, host := range requestedAllowedHosts {
			if !isHostPermittedByCatalog(host, catalogPatterns) {
				return fmt.Errorf("%w: bundle AllowedHosts entry %q is not permitted by catalog permissions", ErrPermissionsRequired, host)
			}
		}
	}

	// Preserve non-security canonical values before stripping all case-insensitive colliding keys.
	existingName := manifestStringField(m, "Name")
	existingVersion := manifestStringField(m, "Version")
	existingDesc := manifestStringField(m, "Description")
	existingAuthor := manifestStringField(m, "Author")
	existingWasm := canonicalManifestStringField(m, "WasmFile")
	existingEndpoint := canonicalManifestStringField(m, "Endpoint")
	existingKinds, hasKinds := m["Kinds"]
	existingEnabled, hasEnabled := m["Enabled"]

	// Remove all case-insensitive colliding keys to prevent Go encoding/json case-variant shadowing.
	for k := range m {
		switch strings.ToLower(k) {
		case "id", "builtin", "permissions", "name", "version", "description", "author", "wasmfile", "kinds", "enabled", "endpoint", "noloopback", "blockprivatelan", "allowedhosts":
			delete(m, k)
		}
	}

	if len(requestedAllowedHosts) > 0 {
		m["AllowedHosts"] = requestedAllowedHosts
	}

	if existingEndpoint != "" {
		if !acceptPermissions {
			return fmt.Errorf("%w: bundle manifest declares Endpoint", ErrPermissionsRequired)
		}
		if err := netutil.ValidateRemoteURLNoLoopback(existingEndpoint, allowPrivateLAN); err != nil {
			var dnsErr *net.DNSError
			if !errors.As(err, &dnsErr) {
				return fmt.Errorf("%w: unsafe manifest endpoint %q: %v", ErrInvalidURL, existingEndpoint, err)
			}
		}
		parsedEP, err := url.Parse(existingEndpoint)
		if err != nil || strings.TrimSpace(parsedEP.Hostname()) == "" {
			return fmt.Errorf("%w: invalid manifest endpoint %q", ErrInvalidURL, existingEndpoint)
		}
		catalogPatterns := catalogAllowedHostPatterns(plugin.Permissions)
		if !isHostPermittedByCatalog(parsedEP.Hostname(), catalogPatterns) {
			return fmt.Errorf("%w: bundle Endpoint host %q is not permitted by catalog permissions", ErrPermissionsRequired, parsedEP.Hostname())
		}
		m["Endpoint"] = existingEndpoint
		m["NoLoopback"] = true
		m["BlockPrivateLAN"] = !allowPrivateLAN
	}

	m["Id"] = plugin.ID
	m["BuiltIn"] = false

	perms := make([]string, len(plugin.Permissions))
	copy(perms, plugin.Permissions)
	m["Permissions"] = perms

	switch {
	case existingName != "":
		m["Name"] = existingName
	case plugin.Name != "":
		m["Name"] = plugin.Name
	default:
		m["Name"] = plugin.ID
	}

	if existingVersion != "" {
		m["Version"] = existingVersion
	} else {
		m["Version"] = plugin.Version
	}
	if existingDesc != "" {
		m["Description"] = existingDesc
	} else if plugin.Description != "" {
		m["Description"] = plugin.Description
	}
	if existingAuthor != "" {
		m["Author"] = existingAuthor
	} else if plugin.Author != "" {
		m["Author"] = plugin.Author
	}
	if hasEnabled {
		m["Enabled"] = existingEnabled
	} else {
		m["Enabled"] = true
	}
	if hasKinds && existingKinds != nil {
		m["Kinds"] = existingKinds
	} else if len(plugin.Kinds) > 0 {
		m["Kinds"] = plugin.Kinds
	}
	if wasmFile != "" {
		m["WasmFile"] = wasmFile
	} else if existingWasm != "" {
		m["WasmFile"] = existingWasm
	} else if found := findFirstWasmFile(stageDir); found != "" {
		m["WasmFile"] = found
	}

	finalWasm := manifestStringField(m, "WasmFile")
	finalEndpoint := manifestStringField(m, "Endpoint")
	if finalWasm != "" {
		if err := validateStageWasmFile(stageDir, finalWasm); err != nil {
			return err
		}
	}
	if finalWasm == "" && finalEndpoint == "" {
		return fmt.Errorf("%w: plugin bundle must contain a valid .wasm module or declare a valid Endpoint", ErrUnsafeArchive)
	}

	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marketplace: marshal manifest.json: %w", err)
	}
	return os.WriteFile(manifestPath, out, 0o644)
}

func findFirstWasmFile(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".wasm") {
			return e.Name()
		}
	}
	return ""
}

func atomicSwapDir(pluginsDir, stageDir, targetDir, pluginID string, verifyFn func(installedDir string) error) error {
	if _, err := os.Stat(targetDir); err == nil {
		backupDir := filepath.Join(pluginsDir, fmt.Sprintf(".backup-%s-%d", pluginID, time.Now().UnixNano()))
		if err := os.Rename(targetDir, backupDir); err != nil {
			return fmt.Errorf("marketplace: backup existing plugin dir: %w", err)
		}
		if err := os.Rename(stageDir, targetDir); err != nil {
			_ = os.Rename(backupDir, targetDir)
			return fmt.Errorf("marketplace: activate staged plugin dir: %w", err)
		}
		if verifyFn != nil {
			if err := verifyFn(targetDir); err != nil {
				_ = os.RemoveAll(targetDir)
				if restoreErr := os.Rename(backupDir, targetDir); restoreErr != nil {
					return fmt.Errorf("%w (rollback restore failed: %v)", err, restoreErr)
				}
				return err
			}
		}
		_ = os.RemoveAll(backupDir)
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("marketplace: stat target plugin dir: %w", err)
	}
	if err := os.Rename(stageDir, targetDir); err != nil {
		return fmt.Errorf("marketplace: activate staged plugin dir: %w", err)
	}
	if verifyFn != nil {
		if err := verifyFn(targetDir); err != nil {
			_ = os.RemoveAll(targetDir)
			return err
		}
	}
	return nil
}
