package updater

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	// ConfigKey is the server_config key used to persist update checker state.
	ConfigKey = "system:update_status"
	// DefaultCheckURL is the default GitHub Releases latest endpoint for Ambra.
	DefaultCheckURL = "https://api.github.com/repos/Iky002/Ambra/releases/latest"

	defaultCooldown    = 60 * time.Second
	defaultHTTPTimeout = 10 * time.Second
	maxResponseBytes   = 2 << 20 // 2 MiB
)

// UpdateInfo describes the current update status and preferences.
type UpdateInfo struct {
	CurrentVersion      string `json:"CurrentVersion"`
	LatestVersion       string `json:"LatestVersion,omitempty"`
	UpdateAvailable     bool   `json:"UpdateAvailable"`
	ReleaseUrl          string `json:"ReleaseUrl,omitempty"`
	PublishedAt         string `json:"PublishedAt,omitempty"`
	ReleaseNotes        string `json:"ReleaseNotes,omitempty"`
	CheckedAt           string `json:"CheckedAt,omitempty"`
	DeploymentType      string `json:"DeploymentType"` // "docker" or "binary"
	RuntimeOS           string `json:"RuntimeOS"`
	RuntimeArch         string `json:"RuntimeArch"`
	AssetName           string `json:"AssetName,omitempty"`
	AssetUrl            string `json:"AssetUrl,omitempty"`
	AutoCheckEnabled    bool   `json:"AutoCheckEnabled"`
	UpdateCheckUrl      string `json:"UpdateCheckUrl,omitempty"`
	IgnoredVersion      string `json:"IgnoredVersion,omitempty"`
	LastNotifiedVersion string `json:"LastNotifiedVersion,omitempty"`
	LastError           string `json:"LastError,omitempty"`
	ETag                string `json:"-"` // persisted internally in separate storage struct
}

type storedUpdateState struct {
	UpdateInfo
	StoredETag string `json:"etag,omitempty"`
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	HTMLURL     string        `json:"html_url"`
	PublishedAt string        `json:"published_at"`
	Body        string        `json:"body"`
	Assets      []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// Service checks for newer Ambra releases and persists cached status in SQLite.
type Service struct {
	store          *sqlite.Store
	currentVersion string

	mu            sync.RWMutex
	httpClient    *http.Client
	customClient  bool
	notifyFn      func(ctx context.Context, info UpdateInfo)
	cooldown      time.Duration
	dockerEnvPath string
	goos          string
	goarch        string
	nowFn         func() time.Time
	cached        *UpdateInfo

	sf singleflight.Group
}

// New creates a new update checker Service.
func New(store *sqlite.Store, currentVersion string) *Service {
	ver := strings.TrimSpace(currentVersion)
	if ver == "" {
		ver = "dev"
	}
	return &Service{
		store:          store,
		currentVersion: ver,
		httpClient:     netutil.NewSafeHTTPClientNoLoopback(defaultHTTPTimeout, false),
		cooldown:       defaultCooldown,
		dockerEnvPath:  "/.dockerenv",
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		nowFn:          time.Now,
	}
}

// SetHTTPClient overrides the HTTP client (primarily for unit tests).
// Passing nil restores the default SSRF-safe HTTP client.
func (s *Service) SetHTTPClient(client *http.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if client == nil {
		s.httpClient = netutil.NewSafeHTTPClientNoLoopback(defaultHTTPTimeout, false)
		s.customClient = false
		return
	}
	s.httpClient = client
	s.customClient = true
}

// SetNotifyFunc registers an optional callback invoked when a new update version is discovered.
func (s *Service) SetNotifyFunc(fn func(ctx context.Context, info UpdateInfo)) {
	s.mu.Lock()
	s.notifyFn = fn
	s.mu.Unlock()
}

// SetCooldown configures the minimum interval between non-forced checks.
// A zero or negative duration disables the cooldown.
func (s *Service) SetCooldown(d time.Duration) {
	s.mu.Lock()
	if d < 0 {
		d = 0
	}
	s.cooldown = d
	s.mu.Unlock()
}

func (s *Service) detectDeploymentType() string {
	s.mu.RLock()
	p := s.dockerEnvPath
	s.mu.RUnlock()
	if p != "" {
		if _, err := os.Stat(p); err == nil {
			return "docker"
		}
	}
	return "binary"
}

func (s *Service) defaultInfo() UpdateInfo {
	s.mu.RLock()
	goos := s.goos
	goarch := s.goarch
	s.mu.RUnlock()
	return UpdateInfo{
		CurrentVersion:   s.currentVersion,
		DeploymentType:   s.detectDeploymentType(),
		RuntimeOS:        goos,
		RuntimeArch:      goarch,
		AutoCheckEnabled: true,
	}
}

func (s *Service) normalizeInfo(info UpdateInfo) UpdateInfo {
	s.mu.RLock()
	goos := s.goos
	goarch := s.goarch
	s.mu.RUnlock()

	info.CurrentVersion = s.currentVersion
	info.DeploymentType = s.detectDeploymentType()
	info.RuntimeOS = goos
	info.RuntimeArch = goarch
	info.UpdateAvailable = isUpdateAvailable(s.currentVersion, info.LatestVersion, info.IgnoredVersion)
	return info
}

func (s *Service) loadState(ctx context.Context) UpdateInfo {
	s.mu.RLock()
	if s.cached != nil {
		cp := *s.cached
		s.mu.RUnlock()
		return s.normalizeInfo(cp)
	}
	s.mu.RUnlock()

	info := s.defaultInfo()
	if s.store != nil && s.store.Reader != nil {
		var raw string
		err := s.store.Reader.QueryRowContext(ctx,
			`SELECT value_json FROM server_config WHERE key = ?`, ConfigKey,
		).Scan(&raw)
		if err == nil && strings.TrimSpace(raw) != "" {
			var st storedUpdateState
			if jsonErr := json.Unmarshal([]byte(raw), &st); jsonErr == nil {
				info = st.UpdateInfo
				info.ETag = st.StoredETag
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			info.LastError = err.Error()
		}
	}
	info = s.normalizeInfo(info)

	s.mu.Lock()
	cp := info
	s.cached = &cp
	s.mu.Unlock()
	return info
}

func (s *Service) saveState(ctx context.Context, info UpdateInfo) error {
	info = s.normalizeInfo(info)

	s.mu.Lock()
	cp := info
	s.cached = &cp
	nowFn := s.nowFn
	s.mu.Unlock()

	if s.store == nil || s.store.Writer == nil {
		return nil
	}
	st := storedUpdateState{
		UpdateInfo: info,
		StoredETag: info.ETag,
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.store.Writer.ExecContext(ctx, `
		INSERT INTO server_config (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
	`, ConfigKey, string(raw), nowFn().Unix())
	return err
}

// GetCachedInfo returns the last persisted update status without making a network request.
func (s *Service) GetCachedInfo(ctx context.Context) UpdateInfo {
	return s.loadState(ctx)
}

// RunScheduledCheck performs an update check when AutoCheckEnabled is true.
func (s *Service) RunScheduledCheck(ctx context.Context) error {
	info := s.loadState(ctx)
	if !info.AutoCheckEnabled {
		return nil
	}
	_, err := s.CheckNow(ctx, false)
	return err
}

// UpdatePreferences updates AutoCheckEnabled, UpdateCheckUrl, and/or IgnoredVersion.
func (s *Service) UpdatePreferences(ctx context.Context, autoEnabled *bool, checkURL *string, ignoredVersion *string) (UpdateInfo, error) {
	info := s.loadState(ctx)

	if checkURL != nil {
		trimmed := strings.TrimSpace(*checkURL)
		if trimmed != "" {
			if err := s.validateCheckURL(trimmed); err != nil {
				return info, err
			}
		}
		if trimmed != info.UpdateCheckUrl {
			info.UpdateCheckUrl = trimmed
			info.ETag = ""
		}
	}
	if autoEnabled != nil {
		info.AutoCheckEnabled = *autoEnabled
	}
	if ignoredVersion != nil {
		info.IgnoredVersion = strings.TrimSpace(*ignoredVersion)
	}

	if err := s.saveState(ctx, info); err != nil {
		return info, err
	}
	return s.loadState(ctx), nil
}

func (s *Service) validateCheckURL(rawURL string) error {
	s.mu.RLock()
	custom := s.customClient
	s.mu.RUnlock()

	if !custom {
		return netutil.ValidateRemoteURLNoLoopback(rawURL, false)
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported url scheme %q", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("url host is empty")
	}
	return nil
}

// CheckNow queries the configured release endpoint for the latest version.
// Concurrent calls are coalesced via singleflight, and non-forced checks respect the cooldown.
func (s *Service) CheckNow(ctx context.Context, force bool) (UpdateInfo, error) {
	info := s.loadState(ctx)

	s.mu.RLock()
	cooldown := s.cooldown
	nowFn := s.nowFn
	s.mu.RUnlock()

	if !force && cooldown > 0 && info.CheckedAt != "" {
		if lastChecked, err := time.Parse(time.RFC3339, info.CheckedAt); err == nil {
			if nowFn().UTC().Sub(lastChecked) < cooldown {
				return info, nil
			}
		}
	}

	sfKey := "check"
	if force {
		sfKey = "check:force"
	}
	res, err, _ := s.sf.Do(sfKey, func() (any, error) {
		return s.doCheck(ctx)
	})
	if res == nil {
		return s.loadState(ctx), err
	}
	return res.(UpdateInfo), err
}

func (s *Service) doCheck(ctx context.Context) (UpdateInfo, error) {
	info := s.loadState(ctx)

	s.mu.RLock()
	client := s.httpClient
	notifyFn := s.notifyFn
	goos := s.goos
	goarch := s.goarch
	nowFn := s.nowFn
	s.mu.RUnlock()

	targetURL := strings.TrimSpace(info.UpdateCheckUrl)
	if targetURL == "" {
		targetURL = DefaultCheckURL
	}
	if err := s.validateCheckURL(targetURL); err != nil {
		info.CheckedAt = nowFn().UTC().Format(time.RFC3339)
		info.LastError = err.Error()
		_ = s.saveState(ctx, info)
		return s.loadState(ctx), err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		info.CheckedAt = nowFn().UTC().Format(time.RFC3339)
		info.LastError = err.Error()
		_ = s.saveState(ctx, info)
		return s.loadState(ctx), err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Ambra/"+s.currentVersion)
	if info.ETag != "" {
		req.Header.Set("If-None-Match", info.ETag)
	}

	resp, err := client.Do(req)
	if err != nil {
		info.CheckedAt = nowFn().UTC().Format(time.RFC3339)
		info.LastError = err.Error()
		_ = s.saveState(ctx, info)
		return s.loadState(ctx), err
	}
	defer resp.Body.Close()

	nowStr := nowFn().UTC().Format(time.RFC3339)

	if resp.StatusCode == http.StatusNotModified {
		info.CheckedAt = nowStr
		info.LastError = ""
		_ = s.saveState(ctx, info)
		return s.loadState(ctx), nil
	}

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("update check failed with HTTP %d", resp.StatusCode)
		info.CheckedAt = nowStr
		info.LastError = err.Error()
		_ = s.saveState(ctx, info)
		return s.loadState(ctx), err
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		info.CheckedAt = nowStr
		info.LastError = err.Error()
		_ = s.saveState(ctx, info)
		return s.loadState(ctx), err
	}

	var rel githubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		info.CheckedAt = nowStr
		info.LastError = fmt.Sprintf("decode release response: %v", err)
		_ = s.saveState(ctx, info)
		return s.loadState(ctx), err
	}

	info.LatestVersion = strings.TrimSpace(rel.TagName)
	info.ReleaseUrl = strings.TrimSpace(rel.HTMLURL)
	info.PublishedAt = strings.TrimSpace(rel.PublishedAt)
	info.ReleaseNotes = rel.Body
	info.CheckedAt = nowStr
	info.LastError = ""
	if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
		info.ETag = etag
	}
	info.AssetName, info.AssetUrl = matchReleaseAsset(rel.Assets, goos, goarch)
	info = s.normalizeInfo(info)

	shouldNotify := notifyFn != nil &&
		info.UpdateAvailable &&
		info.LatestVersion != "" &&
		!sameVersion(info.LastNotifiedVersion, info.LatestVersion)

	if shouldNotify {
		info.LastNotifiedVersion = info.LatestVersion
	}

	_ = s.saveState(ctx, info)
	finalInfo := s.loadState(ctx)

	if shouldNotify {
		notifyFn(ctx, finalInfo)
	}

	return finalInfo, nil
}

func matchReleaseAsset(assets []githubAsset, goos, goarch string) (string, string) {
	fullPrefix := fmt.Sprintf("ambra-full-%s-%s", strings.ToLower(goos), strings.ToLower(goarch))
	litePrefix := fmt.Sprintf("ambra-lite-%s-%s", strings.ToLower(goos), strings.ToLower(goarch))

	var liteMatch *githubAsset
	for i := range assets {
		nameLower := strings.ToLower(strings.TrimSpace(assets[i].Name))
		if strings.HasPrefix(nameLower, fullPrefix) {
			return assets[i].Name, assets[i].BrowserDownloadURL
		}
		if liteMatch == nil && strings.HasPrefix(nameLower, litePrefix) {
			liteMatch = &assets[i]
		}
	}
	if liteMatch != nil {
		return liteMatch.Name, liteMatch.BrowserDownloadURL
	}
	return "", ""
}

func isUpdateAvailable(current, latest, ignored string) bool {
	if strings.TrimSpace(latest) == "" {
		return false
	}
	cmp, ok := CompareSemVer(current, latest)
	if !ok || cmp >= 0 {
		return false
	}
	if strings.TrimSpace(ignored) != "" && sameVersion(ignored, latest) {
		return false
	}
	return true
}

func sameVersion(a, b string) bool {
	na := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(a), "v"), "V")
	nb := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(b), "v"), "V")
	return na != "" && na == nb
}

type parsedSemVer struct {
	major int
	minor int
	patch int
	pre   []string
}

func parseSemVer(raw string) (parsedSemVer, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedSemVer{}, false
	}
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		s = s[1:]
	}
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var prePart string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		prePart = s[idx+1:]
		s = s[:idx]
		if prePart == "" {
			return parsedSemVer{}, false
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return parsedSemVer{}, false
	}
	major, err := parseNonNegInt(parts[0])
	if err != nil {
		return parsedSemVer{}, false
	}
	minor, err := parseNonNegInt(parts[1])
	if err != nil {
		return parsedSemVer{}, false
	}
	patch, err := parseNonNegInt(parts[2])
	if err != nil {
		return parsedSemVer{}, false
	}
	var pre []string
	if prePart != "" {
		pre = strings.Split(prePart, ".")
		for _, p := range pre {
			if p == "" {
				return parsedSemVer{}, false
			}
		}
	}
	return parsedSemVer{major: major, minor: minor, patch: patch, pre: pre}, true
}

func parseNonNegInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("non-digit")
		}
	}
	return strconv.Atoi(s)
}

// CompareSemVer compares two semantic version strings (supporting optional leading "v" and prerelease tags).
// Returns (-1, true) if a < b, (0, true) if a == b, (1, true) if a > b, or (0, false) if either is invalid.
func CompareSemVer(a, b string) (int, bool) {
	va, okA := parseSemVer(a)
	vb, okB := parseSemVer(b)
	if !okA || !okB {
		return 0, false
	}
	if va.major != vb.major {
		return cmpInt(va.major, vb.major), true
	}
	if va.minor != vb.minor {
		return cmpInt(va.minor, vb.minor), true
	}
	if va.patch != vb.patch {
		return cmpInt(va.patch, vb.patch), true
	}

	if len(va.pre) == 0 && len(vb.pre) == 0 {
		return 0, true
	}
	if len(va.pre) == 0 {
		return 1, true
	}
	if len(vb.pre) == 0 {
		return -1, true
	}

	n := len(va.pre)
	if len(vb.pre) < n {
		n = len(vb.pre)
	}
	for i := 0; i < n; i++ {
		if va.pre[i] == vb.pre[i] {
			continue
		}
		na, errA := parseNonNegInt(va.pre[i])
		nb, errB := parseNonNegInt(vb.pre[i])
		switch {
		case errA == nil && errB == nil:
			return cmpInt(na, nb), true
		case errA == nil:
			return -1, true
		case errB == nil:
			return 1, true
		case va.pre[i] < vb.pre[i]:
			return -1, true
		default:
			return 1, true
		}
	}
	return cmpInt(len(va.pre), len(vb.pre)), true
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
