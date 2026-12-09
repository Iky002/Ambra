package marketplace

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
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
)

var (
	validPluginIDRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	validSHA256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Repository represents a configured remote plugin marketplace index source.
type Repository struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Enabled bool   `json:"enabled"`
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
	DownloadURL      string   `json:"download_url"`
	SHA256           string   `json:"sha256"`
	Homepage         string   `json:"homepage,omitempty"`
	MinAmbraVersion  string   `json:"min_ambra_version,omitempty"`
	RepositoryID     string   `json:"repository_id,omitempty"`
	RepositoryName   string   `json:"repository_name,omitempty"`
	Installed        bool     `json:"installed"`
	InstalledVersion string   `json:"installed_version,omitempty"`
	UpdateAvailable  bool     `json:"update_available"`
}

// Options configures a marketplace Client.
type Options struct {
	HTTPClient        *http.Client
	AllowInsecureHTTP bool
	AllowPrivateLAN   bool
}

// Client fetches remote plugin catalogs and safely installs verified plugin packages.
type Client struct {
	httpClient        *http.Client
	allowInsecureHTTP bool
	allowPrivateLAN   bool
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
	return &Client{
		httpClient:        hc,
		allowInsecureHTTP: opts.AllowInsecureHTTP,
		allowPrivateLAN:   opts.AllowPrivateLAN,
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

func isUpdateAvailable(candidate, installed string) bool {
	c := strings.TrimPrefix(strings.TrimSpace(candidate), "v")
	i := strings.TrimPrefix(strings.TrimSpace(installed), "v")
	if c == "" || i == "" || c == i {
		return false
	}
	cParts := strings.Split(c, ".")
	iParts := strings.Split(i, ".")
	maxLen := len(cParts)
	if len(iParts) > maxLen {
		maxLen = len(iParts)
	}
	for idx := 0; idx < maxLen; idx++ {
		var cv, iv int
		var cerr, ierr error
		if idx < len(cParts) {
			cv, cerr = strconv.Atoi(strings.SplitN(cParts[idx], "-", 2)[0])
		}
		if idx < len(iParts) {
			iv, ierr = strconv.Atoi(strings.SplitN(iParts[idx], "-", 2)[0])
		}
		if cerr != nil || ierr != nil {
			return c != i
		}
		if cv != iv {
			return cv > iv
		}
	}
	return false
}

// Install downloads, SHA-256 verifies, unpacks, and atomically installs a marketplace plugin into pluginsDir.
func (c *Client) Install(ctx context.Context, plugin CatalogPlugin, pluginsDir string, reg *plugins.Registry, acceptPermissions bool) (string, error) {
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

	payload, err := c.downloadAndVerify(ctx, plugin.DownloadURL, expectedSHA)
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
	if err := atomicSwapDir(pluginsDir, stageDir, targetDir, plugin.ID); err != nil {
		return "", err
	}
	cleanupStage = false
	return targetDir, nil
}

func (c *Client) downloadAndVerify(ctx context.Context, downloadURL, expectedSHA string) ([]byte, error) {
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
	for k, v := range m {
		if (strings.EqualFold(k, "AllowedHosts") || strings.EqualFold(k, "Endpoint")) && hasNonEmptyManifestValue(v) {
			if !acceptPermissions {
				return fmt.Errorf("%w: bundle manifest declares network access (%s)", ErrPermissionsRequired, k)
			}
		}
	}

	// Preserve non-security canonical values before stripping all case-insensitive colliding keys.
	existingName := manifestStringField(m, "Name")
	existingVersion := manifestStringField(m, "Version")
	existingDesc := manifestStringField(m, "Description")
	existingAuthor := manifestStringField(m, "Author")
	existingWasm := manifestStringField(m, "WasmFile")
	existingEndpoint := canonicalManifestStringField(m, "Endpoint")
	existingKinds, hasKinds := m["Kinds"]
	existingEnabled, hasEnabled := m["Enabled"]

	// Remove all case-insensitive colliding keys to prevent Go encoding/json case-variant shadowing.
	for k := range m {
		switch strings.ToLower(k) {
		case "id", "builtin", "permissions", "name", "version", "description", "author", "wasmfile", "kinds", "enabled", "endpoint", "noloopback", "blockprivatelan":
			delete(m, k)
		}
	}

	if existingEndpoint != "" {
		if err := netutil.ValidateRemoteURLNoLoopback(existingEndpoint, allowPrivateLAN); err != nil {
			var dnsErr *net.DNSError
			if !errors.As(err, &dnsErr) {
				return fmt.Errorf("%w: unsafe manifest endpoint %q: %v", ErrInvalidURL, existingEndpoint, err)
			}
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

func atomicSwapDir(pluginsDir, stageDir, targetDir, pluginID string) error {
	if _, err := os.Stat(targetDir); err == nil {
		backupDir := filepath.Join(pluginsDir, fmt.Sprintf(".backup-%s-%d", pluginID, time.Now().UnixNano()))
		if err := os.Rename(targetDir, backupDir); err != nil {
			return fmt.Errorf("marketplace: backup existing plugin dir: %w", err)
		}
		if err := os.Rename(stageDir, targetDir); err != nil {
			_ = os.Rename(backupDir, targetDir)
			return fmt.Errorf("marketplace: activate staged plugin dir: %w", err)
		}
		_ = os.RemoveAll(backupDir)
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("marketplace: stat target plugin dir: %w", err)
	}
	if err := os.Rename(stageDir, targetDir); err != nil {
		return fmt.Errorf("marketplace: activate staged plugin dir: %w", err)
	}
	return nil
}
