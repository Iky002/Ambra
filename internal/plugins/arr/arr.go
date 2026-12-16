package arr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	// PluginID is the built-in plugin identifier for the *arr & qBittorrent integration.
	PluginID = "arr"

	defaultTimeout         = 15 * time.Second
	defaultPriority        = 50
	defaultQualityProfile  = 1
	defaultQBitCategory    = "ambra"
	maxResponseBytes       = 1 << 20 // 1 MiB
	maxErrorBodyBytes      = 512
)

var (
	_ plugins.Plugin                = (*Plugin)(nil)
	_ plugins.DefaultConfigExporter = (*Plugin)(nil)
)

// Config holds the runtime configuration for Sonarr, Radarr, and qBittorrent.
type Config struct {
	Enabled                bool   `json:"Enabled"`
	AutoApprove            bool   `json:"AutoApprove"`
	SonarrUrl              string `json:"SonarrUrl"`
	SonarrApiKey           string `json:"SonarrApiKey"`
	SonarrRootFolder       string `json:"SonarrRootFolder"`
	SonarrQualityProfileId int    `json:"SonarrQualityProfileId"`
	RadarrUrl              string `json:"RadarrUrl"`
	RadarrApiKey           string `json:"RadarrApiKey"`
	RadarrRootFolder       string `json:"RadarrRootFolder"`
	RadarrQualityProfileId int    `json:"RadarrQualityProfileId"`
	QBittorrentUrl         string `json:"QBittorrentUrl"`
	QBittorrentUsername    string `json:"QBittorrentUsername"`
	QBittorrentPassword    string `json:"QBittorrentPassword"`
	QBittorrentCategory    string `json:"QBittorrentCategory"`
}

// Plugin implements the built-in Sonarr / Radarr / qBittorrent integration (disabled by default).
type Plugin struct {
	mu     sync.RWMutex
	cfg    Config
	client *http.Client
}

// New creates a new *arr & qBittorrent plugin instance (disabled by default).
func New() *Plugin {
	return &Plugin{
		cfg: Config{
			Enabled:                false,
			AutoApprove:            false,
			SonarrQualityProfileId: defaultQualityProfile,
			RadarrQualityProfileId: defaultQualityProfile,
			QBittorrentCategory:    defaultQBitCategory,
		},
		client: netutil.NewSafeHTTPClient(defaultTimeout, true),
	}
}

// SetHTTPClient overrides the HTTP client used for outbound *arr/qBittorrent calls (useful for testing).
func (p *Plugin) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	p.mu.Lock()
	p.client = c
	p.mu.Unlock()
}

func (p *Plugin) snapshot() (Config, *http.Client) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	c := p.client
	if c == nil {
		c = netutil.NewSafeHTTPClient(defaultTimeout, true)
	}
	return p.cfg, c
}

// Manifest returns the plugin's metadata and current enabled state.
func (p *Plugin) Manifest() plugins.Manifest {
	cfg, _ := p.snapshot()
	return plugins.Manifest{
		ID:          PluginID,
		Name:        "Sonarr / Radarr / qBittorrent",
		Version:     "1.0.0",
		Description: "Disabled by default. Connects Ambra media requests to Sonarr, Radarr, and qBittorrent.",
		Author:      "Ambra Team",
		BuiltIn:     true,
		Enabled:     cfg.Enabled,
		Priority:    defaultPriority,
		Kinds:       []plugins.Kind{plugins.KindNotifier},
	}
}

// Config returns a copy of the plugin's current configuration as a map.
func (p *Plugin) Config() map[string]any {
	cfg, _ := p.snapshot()
	return map[string]any{
		"Enabled":                cfg.Enabled,
		"AutoApprove":            cfg.AutoApprove,
		"SonarrUrl":              cfg.SonarrUrl,
		"SonarrApiKey":           cfg.SonarrApiKey,
		"SonarrRootFolder":       cfg.SonarrRootFolder,
		"SonarrQualityProfileId": cfg.SonarrQualityProfileId,
		"RadarrUrl":              cfg.RadarrUrl,
		"RadarrApiKey":           cfg.RadarrApiKey,
		"RadarrRootFolder":       cfg.RadarrRootFolder,
		"RadarrQualityProfileId": cfg.RadarrQualityProfileId,
		"QBittorrentUrl":         cfg.QBittorrentUrl,
		"QBittorrentUsername":    cfg.QBittorrentUsername,
		"QBittorrentPassword":    cfg.QBittorrentPassword,
		"QBittorrentCategory":    cfg.QBittorrentCategory,
	}
}

// DefaultConfig implements plugins.DefaultConfigExporter so pluginadmin exposes defaults and masks secrets.
func (p *Plugin) DefaultConfig() map[string]any {
	return p.Config()
}

// IsEnabled reports whether the plugin is currently enabled.
func (p *Plugin) IsEnabled() bool {
	cfg, _ := p.snapshot()
	return cfg.Enabled
}

// AutoApprove reports whether media requests should be automatically approved and dispatched.
func (p *Plugin) AutoApprove() bool {
	cfg, _ := p.snapshot()
	return cfg.AutoApprove
}

// HasRadarr reports whether Radarr URL and API key are configured.
func (p *Plugin) HasRadarr() bool {
	cfg, _ := p.snapshot()
	return cfg.RadarrUrl != "" && cfg.RadarrApiKey != ""
}

// HasSonarr reports whether Sonarr URL and API key are configured.
func (p *Plugin) HasSonarr() bool {
	cfg, _ := p.snapshot()
	return cfg.SonarrUrl != "" && cfg.SonarrApiKey != ""
}

// HasQBittorrent reports whether a qBittorrent URL is configured.
func (p *Plugin) HasQBittorrent() bool {
	cfg, _ := p.snapshot()
	return cfg.QBittorrentUrl != ""
}

// Configure updates the plugin's configuration from a key-value map.
func (p *Plugin) Configure(raw map[string]any) error {
	if raw == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev := p.cfg
	next := p.cfg

	var (
		newSonarrKeySupplied bool
		newRadarrKeySupplied bool
		newQBitPassSupplied  bool
	)

	for k, v := range raw {
		if v == nil {
			continue
		}
		switch normalizeConfigKey(k) {
		case "enabled":
			if b, ok := toBool(v); ok {
				next.Enabled = b
			}
		case "autoapprove":
			if b, ok := toBool(v); ok {
				next.AutoApprove = b
			}
		case "sonarrurl":
			s := strings.TrimSpace(fmt.Sprint(v))
			if s == "" {
				next.SonarrUrl = ""
			} else {
				u, err := validateServiceURL(s)
				if err != nil {
					return fmt.Errorf("invalid SonarrUrl: %w", err)
				}
				next.SonarrUrl = u
			}
		case "sonarrapikey":
			val := strings.TrimSpace(fmt.Sprint(v))
			next.SonarrApiKey = val
			if val != "" {
				newSonarrKeySupplied = true
			}
		case "sonarrrootfolder":
			next.SonarrRootFolder = strings.TrimSpace(fmt.Sprint(v))
		case "sonarrqualityprofileid":
			if n, ok := toInt(v); ok {
				if n <= 0 {
					n = defaultQualityProfile
				}
				next.SonarrQualityProfileId = n
			}
		case "radarrurl":
			s := strings.TrimSpace(fmt.Sprint(v))
			if s == "" {
				next.RadarrUrl = ""
			} else {
				u, err := validateServiceURL(s)
				if err != nil {
					return fmt.Errorf("invalid RadarrUrl: %w", err)
				}
				next.RadarrUrl = u
			}
		case "radarrapikey":
			val := strings.TrimSpace(fmt.Sprint(v))
			next.RadarrApiKey = val
			if val != "" {
				newRadarrKeySupplied = true
			}
		case "radarrrootfolder":
			next.RadarrRootFolder = strings.TrimSpace(fmt.Sprint(v))
		case "radarrqualityprofileid":
			if n, ok := toInt(v); ok {
				if n <= 0 {
					n = defaultQualityProfile
				}
				next.RadarrQualityProfileId = n
			}
		case "qbittorrenturl":
			s := strings.TrimSpace(fmt.Sprint(v))
			if s == "" {
				next.QBittorrentUrl = ""
			} else {
				u, err := validateServiceURL(s)
				if err != nil {
					return fmt.Errorf("invalid QBittorrentUrl: %w", err)
				}
				next.QBittorrentUrl = u
			}
		case "qbittorrentusername":
			next.QBittorrentUsername = strings.TrimSpace(fmt.Sprint(v))
		case "qbittorrentpassword":
			val := strings.TrimSpace(fmt.Sprint(v))
			next.QBittorrentPassword = val
			if val != "" {
				newQBitPassSupplied = true
			}
		case "qbittorrentcategory":
			cat := strings.TrimSpace(fmt.Sprint(v))
			if cat == "" {
				cat = defaultQBitCategory
			}
			next.QBittorrentCategory = cat
		}
	}

	if serviceOriginChangedOrDowngraded(prev.SonarrUrl, next.SonarrUrl) && !newSonarrKeySupplied {
		next.SonarrApiKey = ""
	}
	if serviceOriginChangedOrDowngraded(prev.RadarrUrl, next.RadarrUrl) && !newRadarrKeySupplied {
		next.RadarrApiKey = ""
	}
	if serviceOriginChangedOrDowngraded(prev.QBittorrentUrl, next.QBittorrentUrl) && !newQBitPassSupplied {
		next.QBittorrentPassword = ""
	}

	if next.SonarrQualityProfileId <= 0 {
		next.SonarrQualityProfileId = defaultQualityProfile
	}
	if next.RadarrQualityProfileId <= 0 {
		next.RadarrQualityProfileId = defaultQualityProfile
	}
	if next.QBittorrentCategory == "" {
		next.QBittorrentCategory = defaultQBitCategory
	}

	p.cfg = next
	return nil
}

func serviceOriginChangedOrDowngraded(oldRaw, newRaw string) bool {
	oldTrim := strings.TrimSpace(oldRaw)
	newTrim := strings.TrimSpace(newRaw)
	if oldTrim == newTrim {
		return false
	}
	if oldTrim == "" || newTrim == "" {
		return true
	}
	oldU, err1 := url.Parse(oldTrim)
	newU, err2 := url.Parse(newTrim)
	if err1 != nil || err2 != nil {
		return true
	}
	if !strings.EqualFold(oldU.Host, newU.Host) {
		return true
	}
	if strings.EqualFold(oldU.Scheme, "https") && !strings.EqualFold(newU.Scheme, "https") {
		return true
	}
	return false
}

// TestConnection checks connectivity to the specified target ("sonarr", "radarr", or "qbittorrent")
// and returns the remote service version on success.
func (p *Plugin) TestConnection(ctx context.Context, target string) (string, error) {
	cfg, client := p.snapshot()
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "sonarr":
		if cfg.SonarrUrl == "" || cfg.SonarrApiKey == "" {
			return "", errors.New("sonarr url and api key are required")
		}
		return testArrStatus(ctx, client, cfg.SonarrUrl, cfg.SonarrApiKey, "sonarr")
	case "radarr":
		if cfg.RadarrUrl == "" || cfg.RadarrApiKey == "" {
			return "", errors.New("radarr url and api key are required")
		}
		return testArrStatus(ctx, client, cfg.RadarrUrl, cfg.RadarrApiKey, "radarr")
	case "qbittorrent":
		if cfg.QBittorrentUrl == "" {
			return "", errors.New("qbittorrent url is required")
		}
		return testQBittorrent(ctx, client, cfg)
	default:
		return "", fmt.Errorf("unsupported target %q: must be sonarr, radarr, or qbittorrent", target)
	}
}

// PushMovieToRadarr submits a movie request to Radarr's v3 API and triggers a search.
func (p *Plugin) PushMovieToRadarr(ctx context.Context, title string, tmdbID int, year int) error {
	cfg, client := p.snapshot()
	if cfg.RadarrUrl == "" || cfg.RadarrApiKey == "" {
		return errors.New("radarr url and api key are required")
	}
	if tmdbID <= 0 {
		return errors.New("valid tmdb id is required for radarr")
	}

	payload := map[string]any{
		"title":            strings.TrimSpace(title),
		"tmdbId":           tmdbID,
		"year":             year,
		"qualityProfileId": cfg.RadarrQualityProfileId,
		"rootFolderPath":   cfg.RadarrRootFolder,
		"monitored":        true,
		"addOptions": map[string]any{
			"searchForMovie": true,
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal radarr payload: %w", err)
	}

	endpoint := cfg.RadarrUrl + "/api/v3/movie"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build radarr request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", cfg.RadarrApiKey)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("radarr request failed: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("radarr returned HTTP %d: %s", resp.StatusCode, truncateErrBody(respBody))
	}
	return nil
}

// PushSeriesToSonarr submits a TV series request to Sonarr's v3 API and triggers a missing-episode search.
// If tvdbID == 0 and tmdbID > 0, it first resolves the TVDB ID via Sonarr's /api/v3/series/lookup?term=tmdb:<id>.
func (p *Plugin) PushSeriesToSonarr(ctx context.Context, title string, tvdbID int, tmdbID int, year int) error {
	cfg, client := p.snapshot()
	if cfg.SonarrUrl == "" || cfg.SonarrApiKey == "" {
		return errors.New("sonarr url and api key are required")
	}

	resolvedTitle := strings.TrimSpace(title)
	resolvedYear := year
	if tvdbID <= 0 && tmdbID > 0 {
		lookupTVDB, lookupTitle, lookupYear, err := lookupSonarrByTMDB(ctx, client, cfg.SonarrUrl, cfg.SonarrApiKey, tmdbID)
		if err != nil {
			return fmt.Errorf("sonarr lookup by tmdb %d: %w", tmdbID, err)
		}
		tvdbID = lookupTVDB
		if resolvedTitle == "" {
			resolvedTitle = lookupTitle
		}
		if resolvedYear == 0 {
			resolvedYear = lookupYear
		}
	}
	if tvdbID <= 0 {
		return errors.New("valid tvdb id is required for sonarr")
	}

	payload := map[string]any{
		"title":            resolvedTitle,
		"tvdbId":           tvdbID,
		"year":             resolvedYear,
		"qualityProfileId": cfg.SonarrQualityProfileId,
		"rootFolderPath":   cfg.SonarrRootFolder,
		"monitored":        true,
		"seasonFolder":     true,
		"addOptions": map[string]any{
			"searchForMissingEpisodes": true,
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal sonarr payload: %w", err)
	}

	endpoint := cfg.SonarrUrl + "/api/v3/series"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build sonarr request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", cfg.SonarrApiKey)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("sonarr request failed: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sonarr returned HTTP %d: %s", resp.StatusCode, truncateErrBody(respBody))
	}
	return nil
}

// PushTorrentToQBittorrent adds a magnet link or torrent URL to qBittorrent under the specified category.
func (p *Plugin) PushTorrentToQBittorrent(ctx context.Context, magnetOrURL string, category string) error {
	cfg, client := p.snapshot()
	if cfg.QBittorrentUrl == "" {
		return errors.New("qbittorrent url is required")
	}
	target := strings.TrimSpace(magnetOrURL)
	if target == "" {
		return errors.New("magnet or torrent url is required")
	}
	cat := strings.TrimSpace(category)
	if cat == "" {
		cat = cfg.QBittorrentCategory
	}

	cookies, err := loginQBittorrent(ctx, client, cfg)
	if err != nil {
		return err
	}

	form := url.Values{}
	form.Set("urls", target)
	if cat != "" {
		form.Set("category", cat)
	}

	endpoint := cfg.QBittorrentUrl + "/api/v2/torrents/add"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("build qbittorrent add request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		req.AddCookie(c)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("qbittorrent add failed: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("qbittorrent returned HTTP %d: %s", resp.StatusCode, truncateErrBody(respBody))
	}
	if !strings.EqualFold(strings.TrimSpace(string(respBody)), "Ok.") {
		return fmt.Errorf("qbittorrent add rejected: %s", truncateErrBody(respBody))
	}
	return nil
}

func testArrStatus(ctx context.Context, client *http.Client, baseURL, apiKey, name string) (string, error) {
	endpoint := baseURL + "/api/v3/system/status"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("build %s status request: %w", name, err)
	}
	req.Header.Set("X-Api-Key", apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s status request failed: %w", name, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("%s returned HTTP %d: %s", name, resp.StatusCode, truncateErrBody(body))
	}
	var status struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return "", fmt.Errorf("decode %s status: %w", name, err)
	}
	return strings.TrimSpace(status.Version), nil
}

func lookupSonarrByTMDB(ctx context.Context, client *http.Client, baseURL, apiKey string, tmdbID int) (int, string, int, error) {
	endpoint := fmt.Sprintf("%s/api/v3/series/lookup?term=tmdb:%d", baseURL, tmdbID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, "", 0, err
	}
	req.Header.Set("X-Api-Key", apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, "", 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncateErrBody(body))
	}
	var results []struct {
		TvdbID int    `json:"tvdbId"`
		Title  string `json:"title"`
		Year   int    `json:"year"`
	}
	if err := json.Unmarshal(body, &results); err != nil {
		return 0, "", 0, fmt.Errorf("decode lookup response: %w", err)
	}
	for _, r := range results {
		if r.TvdbID > 0 {
			return r.TvdbID, strings.TrimSpace(r.Title), r.Year, nil
		}
	}
	return 0, "", 0, errors.New("no matching series with tvdbId found")
}

func loginQBittorrent(ctx context.Context, client *http.Client, cfg Config) ([]*http.Cookie, error) {
	if cfg.QBittorrentUsername == "" && cfg.QBittorrentPassword == "" {
		return nil, nil
	}
	form := url.Values{}
	form.Set("username", cfg.QBittorrentUsername)
	form.Set("password", cfg.QBittorrentPassword)

	endpoint := cfg.QBittorrentUrl + "/api/v2/auth/login"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build qbittorrent login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent login failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("qbittorrent login HTTP %d: %s", resp.StatusCode, truncateErrBody(body))
	}
	if !strings.EqualFold(strings.TrimSpace(string(body)), "Ok.") {
		return nil, fmt.Errorf("qbittorrent login rejected: %s", truncateErrBody(body))
	}
	return resp.Cookies(), nil
}

func testQBittorrent(ctx context.Context, client *http.Client, cfg Config) (string, error) {
	cookies, err := loginQBittorrent(ctx, client, cfg)
	if err != nil {
		return "", err
	}
	endpoint := cfg.QBittorrentUrl + "/api/v2/app/version"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("build qbittorrent version request: %w", err)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("qbittorrent version request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("qbittorrent version HTTP %d: %s", resp.StatusCode, truncateErrBody(body))
	}
	return strings.TrimSpace(string(body)), nil
}

func validateServiceURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("url scheme must be http or https")
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", errors.New("url host must not be empty")
	}
	if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("url must not contain query or fragment")
	}
	if err := netutil.ValidateRemoteURL(trimmed, true); err != nil {
		return "", err
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func truncateErrBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > maxErrorBodyBytes {
		return s[:maxErrorBodyBytes]
	}
	return s
}

func normalizeConfigKey(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	return strings.ReplaceAll(k, "_", "")
}

func toBool(v any) (bool, bool) {
	switch val := v.(type) {
	case bool:
		return val, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(val))
		return b, err == nil
	case float64:
		return val != 0, true
	case int:
		return val != 0, true
	default:
		return false, false
	}
}

func toInt(v any) (int, bool) {
	switch val := v.(type) {
	case int:
		return val, true
	case int64:
		return int(val), true
	case float64:
		return int(val), true
	case json.Number:
		n, err := val.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(val))
		return n, err == nil
	default:
		return 0, false
	}
}
