// Package simkl implements a built-in Simkl API v2 scrobble and watched-history sync plugin.
package simkl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/trackerutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	PluginID             = "ambra.builtin.simkl"
	defaultBaseURL       = "https://api.simkl.com"
	defaultPriority      = 41
	defaultAppName       = "ambra"
	defaultAppVersion    = "1.0"
	defaultOAuthScope    = "media:read media:write"
	refreshLeadSeconds   = 3600
	maxErrBodyPreview    = 1024
	maxResponseBodyBytes = 1 << 20
)

var (
	_ plugins.Plugin                = (*Plugin)(nil)
	_ plugins.DefaultConfigExporter = (*Plugin)(nil)
	_ plugins.ServerConfigFilter    = (*Plugin)(nil)
)

var (
	errRefreshUnavailable = errors.New("simkl refresh token unavailable")
	errBindingChanged     = errors.New("simkl binding changed during token refresh")
)

// UserConfigStore persists per-user Simkl bindings and atomically updates refreshed OAuth tokens.
type UserConfigStore interface {
	GetUserSimklConfig(context.Context, string) (*sqlite.SimklConfig, error)
	UpdateUserSimklTokens(ctx context.Context, userID, clientID, expectedRefreshToken, newAccessToken, newRefreshToken string, tokenExpiresAt int64) (bool, error)
}

// Plugin implements a built-in Simkl scrobble and watched-history sync notifier.
type Plugin struct {
	mu          sync.RWMutex
	enabled     bool
	userConfigs UserConfigStore
	priority    int
	baseURL     string
	client      *http.Client
	nowFunc     func() time.Time

	runtime      *trackerutil.EventRuntime
	throttler    *trackerutil.WriteThrottler
	refreshLocks trackerutil.PerUserLocker
}

type configSnapshot struct {
	enabled          bool
	clientID         string
	clientSecret     string
	accessToken      string
	refreshToken     string
	tokenExpiresAt   int64
	scrobblePlayback bool
	syncWatched      bool
	priority         int
	baseURL          string
	client           *http.Client
}

// New creates a new Simkl plugin instance (disabled by default).
func New() *Plugin {
	return &Plugin{
		enabled:   false,
		priority:  defaultPriority,
		baseURL:   defaultBaseURL,
		client:    netutil.NewSafeHTTPClient(trackerutil.DefaultTimeout, false),
		nowFunc:   time.Now,
		runtime:   trackerutil.NewEventRuntime(),
		throttler: trackerutil.NewWriteThrottler(trackerutil.DefaultMinWriteInterval),
	}
}

func (p *Plugin) SetUserConfigStore(store UserConfigStore) {
	p.mu.Lock()
	p.userConfigs = store
	p.mu.Unlock()
}

// SetMinWriteInterval configures the minimum interval between outgoing Simkl write requests.
func (p *Plugin) SetMinWriteInterval(d time.Duration) {
	p.throttler.SetInterval(d)
}

// SetBaseURL overrides the Simkl API base URL (intended for tests).
func (p *Plugin) SetBaseURL(raw string) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return
	}
	p.mu.Lock()
	p.baseURL = trimmed
	p.mu.Unlock()
}

// SetHTTPClient overrides the HTTP client used for Simkl API calls (useful in tests).
func (p *Plugin) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	p.mu.Lock()
	p.client = c
	p.mu.Unlock()
}

func (p *Plugin) now() time.Time {
	p.mu.RLock()
	fn := p.nowFunc
	p.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (p *Plugin) snapshot() configSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return configSnapshot{
		enabled:  p.enabled,
		priority: p.priority,
		baseURL:  p.baseURL,
		client:   p.client,
	}
}

func (p *Plugin) snapshotForUser(ctx context.Context, userID string) (configSnapshot, error) {
	snap := p.snapshot()
	p.mu.RLock()
	store := p.userConfigs
	p.mu.RUnlock()
	if !snap.enabled || store == nil || strings.TrimSpace(userID) == "" {
		return snap, nil
	}
	cfg, err := store.GetUserSimklConfig(ctx, userID)
	if err != nil || cfg == nil {
		return snap, err
	}
	snap.clientID = cfg.ClientID
	snap.clientSecret = cfg.ClientSecret
	snap.accessToken = cfg.AccessToken
	snap.refreshToken = cfg.RefreshToken
	snap.tokenExpiresAt = cfg.TokenExpiresAt
	snap.scrobblePlayback = cfg.ScrobblePlayback
	snap.syncWatched = cfg.SyncWatched
	return snap, nil
}

func (p *Plugin) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          PluginID,
		Name:        "Simkl Scrobble & Sync",
		Version:     "1.0.0",
		Description: "Allows each user to bind their own Simkl account and sync playback and watched history (disabled by default)",
		Author:      "Ambra",
		BuiltIn:     true,
		Enabled:     snap.enabled,
		Priority:    snap.priority,
		Kinds:       []plugins.Kind{plugins.KindNotifier},
	}
}

func (p *Plugin) DefaultConfig() map[string]any {
	snap := p.snapshot()
	return map[string]any{
		"enabled":  snap.enabled,
		"priority": snap.priority,
	}
}

// Configure updates plugin configuration in a thread-safe manner.
// Runtime modification of base_url is intentionally disallowed so user OAuth
// tokens can never be redirected to an arbitrary host.
func (p *Plugin) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := trackerutil.FirstBool(cfg, "enabled", "Enabled"); ok {
		p.enabled = v
	}
	if v, ok := trackerutil.FirstInt(cfg, "priority", "Priority"); ok {
		p.priority = v
	}
	return nil
}

// FilterServerConfig keeps only server-wide availability and priority settings.
func (p *Plugin) FilterServerConfig(cfg map[string]any) map[string]any {
	out := make(map[string]any)
	if v, ok := trackerutil.FirstBool(cfg, "enabled", "Enabled"); ok {
		out["enabled"] = v
	}
	if v, ok := trackerutil.FirstInt(cfg, "priority", "Priority"); ok {
		out["priority"] = v
	}
	return out
}

// Simkl API v2 payload types.

type simklIDs struct {
	Tmdb int    `json:"tmdb,omitempty"`
	Imdb string `json:"imdb,omitempty"`
	Tvdb int    `json:"tvdb,omitempty"`
}

type simklMovie struct {
	Title string    `json:"title,omitempty"`
	Year  int       `json:"year,omitempty"`
	IDs   *simklIDs `json:"ids,omitempty"`
}

type simklShow struct {
	Title string    `json:"title,omitempty"`
	Year  int       `json:"year,omitempty"`
	IDs   *simklIDs `json:"ids,omitempty"`
}

type simklEpisode struct {
	Season int       `json:"season"`
	Number int       `json:"number"`
	IDs    *simklIDs `json:"ids,omitempty"`
}

type scrobblePayload struct {
	Movie    *simklMovie   `json:"movie,omitempty"`
	Show     *simklShow    `json:"show,omitempty"`
	Episode  *simklEpisode `json:"episode,omitempty"`
	Progress float64       `json:"progress"`
}

type historyEpisode struct {
	Number int `json:"number"`
}

type historySeason struct {
	Number   int              `json:"number"`
	Episodes []historyEpisode `json:"episodes"`
}

type historyShow struct {
	Title   string          `json:"title,omitempty"`
	Year    int             `json:"year,omitempty"`
	IDs     *simklIDs       `json:"ids,omitempty"`
	Seasons []historySeason `json:"seasons"`
}

type syncHistoryPayload struct {
	Movies []simklMovie  `json:"movies,omitempty"`
	Shows  []historyShow `json:"shows,omitempty"`
}

// StartDeviceAuth initiates a Simkl AUTH v2 Device Code flow (POST /oauth2/device).
func (p *Plugin) StartDeviceAuth(ctx context.Context, clientID string) (*trackerutil.DeviceAuthInfo, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, errors.New("simkl client_id is required")
	}
	snap := p.snapshot()
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("scope", defaultOAuthScope)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/oauth2/device", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("simkl device auth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("simkl-api-key", clientID)
	req.Header.Set("User-Agent", defaultAppName+"/"+defaultAppVersion)

	resp, err := snap.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("simkl device auth: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("simkl device auth read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("simkl device auth: status %d: %s", resp.StatusCode, trackerutil.TruncateBodyPreview(body, maxErrBodyPreview))
	}

	var parsed struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURL         string `json:"verification_url"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		VerificationURLComplete string `json:"verification_url_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("simkl device auth decode: %w", err)
	}
	if strings.TrimSpace(parsed.DeviceCode) == "" || strings.TrimSpace(parsed.UserCode) == "" {
		return nil, errors.New("simkl device auth response missing device_code or user_code")
	}
	verURL := trackerutil.SanitizeHTTPSURL(parsed.VerificationURI)
	if verURL == "" {
		verURL = trackerutil.SanitizeHTTPSURL(parsed.VerificationURL)
	}
	verComplete := trackerutil.SanitizeHTTPSURL(parsed.VerificationURIComplete)
	if verComplete == "" {
		verComplete = trackerutil.SanitizeHTTPSURL(parsed.VerificationURLComplete)
	}
	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 600
	}
	interval := parsed.Interval
	if interval <= 0 {
		interval = 5
	}
	return &trackerutil.DeviceAuthInfo{
		DeviceCode:              strings.TrimSpace(parsed.DeviceCode),
		UserCode:                strings.TrimSpace(parsed.UserCode),
		VerificationURL:         verURL,
		VerificationURLComplete: verComplete,
		ExpiresIn:               expiresIn,
		Interval:                interval,
	}, nil
}

// PollDeviceToken polls Simkl AUTH v2 (POST /oauth2/token) for device authorization completion.
func (p *Plugin) PollDeviceToken(ctx context.Context, clientID, clientSecret, deviceCode string) (*trackerutil.DeviceTokenResult, error) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	deviceCode = strings.TrimSpace(deviceCode)
	if clientID == "" || deviceCode == "" {
		return nil, errors.New("simkl client_id and device_code are required")
	}
	snap := p.snapshot()
	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
	form.Set("client_id", clientID)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	form.Set("device_code", deviceCode)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("simkl device token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("simkl-api-key", clientID)
	req.Header.Set("User-Agent", defaultAppName+"/"+defaultAppVersion)

	resp, err := snap.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("simkl device token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("simkl device token read: %w", err)
	}

	var parsed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Scope        string `json:"scope"`
		Error        string `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.TrimSpace(parsed.AccessToken) != "" {
		if scope := strings.TrimSpace(parsed.Scope); scope != "" && !hasScope(scope, "media:write") {
			return nil, fmt.Errorf("simkl token missing required media:write scope (got %q)", scope)
		}
		return &trackerutil.DeviceTokenResult{
			Status:       "authorized",
			AccessToken:  strings.TrimSpace(parsed.AccessToken),
			RefreshToken: strings.TrimSpace(parsed.RefreshToken),
			ExpiresIn:    parsed.ExpiresIn,
			Scope:        strings.TrimSpace(parsed.Scope),
		}, nil
	}

	switch strings.ToLower(strings.TrimSpace(parsed.Error)) {
	case "authorization_pending":
		return &trackerutil.DeviceTokenResult{Status: "pending"}, nil
	case "slow_down":
		return &trackerutil.DeviceTokenResult{Status: "slow_down"}, nil
	case "expired_token":
		return &trackerutil.DeviceTokenResult{Status: "expired"}, nil
	case "access_denied":
		return &trackerutil.DeviceTokenResult{Status: "denied"}, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &trackerutil.DeviceTokenResult{Status: "slow_down"}, nil
	}
	return nil, fmt.Errorf("simkl device token: status %d: %s", resp.StatusCode, trackerutil.TruncateBodyPreview(body, maxErrBodyPreview))
}

func hasScope(scopeStr, required string) bool {
	for _, tok := range strings.Fields(scopeStr) {
		if strings.EqualFold(tok, required) {
			return true
		}
	}
	return false
}

// RefreshAccessToken serializes per-user Simkl token refresh and atomically persists rotated credentials.
func (p *Plugin) RefreshAccessToken(ctx context.Context, userID, attemptedAccessToken string) (configSnapshot, error) {
	unlock := p.refreshLocks.Lock(userID)
	defer unlock()

	snap := p.snapshot()
	p.mu.RLock()
	store := p.userConfigs
	p.mu.RUnlock()
	if store == nil || strings.TrimSpace(userID) == "" {
		return snap, errRefreshUnavailable
	}

	cur, err := store.GetUserSimklConfig(ctx, userID)
	if err != nil {
		return snap, err
	}
	if cur == nil || cur.ClientID == "" || cur.RefreshToken == "" {
		return snap, errRefreshUnavailable
	}

	// If another goroutine already refreshed this user's token, reuse it immediately.
	if attemptedAccessToken != "" && cur.AccessToken != "" && cur.AccessToken != attemptedAccessToken {
		return applyConfigToSnapshot(snap, cur), nil
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", cur.ClientID)
	if cur.ClientSecret != "" {
		form.Set("client_secret", cur.ClientSecret)
	}
	form.Set("refresh_token", cur.RefreshToken)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return snap, fmt.Errorf("simkl refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("simkl-api-key", cur.ClientID)
	req.Header.Set("User-Agent", defaultAppName+"/"+defaultAppVersion)

	resp, err := snap.client.Do(req)
	if err != nil {
		return snap, fmt.Errorf("simkl refresh: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return snap, fmt.Errorf("simkl refresh read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return snap, fmt.Errorf("simkl refresh: status %d: %s", resp.StatusCode, trackerutil.TruncateBodyPreview(body, maxErrBodyPreview))
	}

	var parsed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return snap, fmt.Errorf("simkl refresh decode: %w", err)
	}
	newAccess := strings.TrimSpace(parsed.AccessToken)
	if newAccess == "" {
		return snap, errors.New("simkl refresh returned empty access_token")
	}

	newRefresh := cur.RefreshToken
	if rt := strings.TrimSpace(parsed.RefreshToken); rt != "" {
		newRefresh = rt
	}
	var newExpiresAt int64
	if parsed.ExpiresIn > 0 {
		newExpiresAt = p.now().Unix() + int64(parsed.ExpiresIn)
	}

	// Atomically update only token columns conditioned on (user_id, client_id, expected_refresh_token).
	updated, err := store.UpdateUserSimklTokens(ctx, userID, cur.ClientID, cur.RefreshToken, newAccess, newRefresh, newExpiresAt)
	if err != nil {
		return snap, err
	}
	if !updated {
		return snap, errBindingChanged
	}
	cur.AccessToken = newAccess
	cur.RefreshToken = newRefresh
	cur.TokenExpiresAt = newExpiresAt
	return applyConfigToSnapshot(snap, cur), nil
}

func applyConfigToSnapshot(snap configSnapshot, cfg *sqlite.SimklConfig) configSnapshot {
	if cfg == nil {
		return snap
	}
	snap.clientID = cfg.ClientID
	snap.clientSecret = cfg.ClientSecret
	snap.accessToken = cfg.AccessToken
	snap.refreshToken = cfg.RefreshToken
	snap.tokenExpiresAt = cfg.TokenExpiresAt
	snap.scrobblePlayback = cfg.ScrobblePlayback
	snap.syncWatched = cfg.SyncWatched
	return snap
}

// ScrobbleStart sends a POST /scrobble/start request to Simkl.
func (p *Plugin) ScrobbleStart(ctx context.Context, userID string, item, series *sqlite.ItemRecord, progressPct float64) error {
	return p.scrobble(ctx, nil, userID, "/scrobble/start", item, series, progressPct)
}

// ScrobblePause sends a POST /scrobble/pause request to Simkl.
func (p *Plugin) ScrobblePause(ctx context.Context, userID string, item, series *sqlite.ItemRecord, progressPct float64) error {
	return p.scrobble(ctx, nil, userID, "/scrobble/pause", item, series, progressPct)
}

// ScrobbleStop sends a POST /scrobble/stop request to Simkl.
func (p *Plugin) ScrobbleStop(ctx context.Context, userID string, item, series *sqlite.ItemRecord, progressPct float64) error {
	return p.scrobble(ctx, nil, userID, "/scrobble/stop", item, series, progressPct)
}

func (p *Plugin) scrobble(ctx context.Context, stopCh <-chan struct{}, userID, endpoint string, item, series *sqlite.ItemRecord, progressPct float64) error {
	snap, err := p.snapshotForUser(ctx, userID)
	if err != nil {
		return err
	}
	if !snap.enabled || !snap.scrobblePlayback || snap.clientID == "" || snap.accessToken == "" {
		return nil
	}
	payload := buildScrobblePayload(item, series, progressPct)
	if payload == nil {
		return nil
	}
	if err := p.throttler.Wait(ctx, stopCh); err != nil {
		return err
	}
	return p.postWithRefresh(ctx, userID, snap, endpoint, nil, payload)
}

// SyncWatched sends a POST /sync/history?skip_auto_watching=yes request to Simkl.
func (p *Plugin) SyncWatched(ctx context.Context, userID string, item, series *sqlite.ItemRecord) error {
	return p.syncBatch(ctx, nil, userID, true, []trackerutil.ItemWithSeries{{Item: item, Series: series}})
}

// SyncUnwatched sends a POST /sync/history/remove request to Simkl.
func (p *Plugin) SyncUnwatched(ctx context.Context, userID string, item, series *sqlite.ItemRecord) error {
	return p.syncBatch(ctx, nil, userID, false, []trackerutil.ItemWithSeries{{Item: item, Series: series}})
}

func (p *Plugin) syncBatch(ctx context.Context, stopCh <-chan struct{}, userID string, watched bool, batch []trackerutil.ItemWithSeries) error {
	snap, err := p.snapshotForUser(ctx, userID)
	if err != nil {
		return err
	}
	if !snap.enabled || !snap.syncWatched || snap.clientID == "" || snap.accessToken == "" {
		return nil
	}
	payload := buildBatchSyncHistoryPayload(batch)
	if payload == nil {
		return nil
	}
	if err := p.throttler.Wait(ctx, stopCh); err != nil {
		return err
	}
	endpoint := "/sync/history"
	var extraQuery map[string]string
	if watched {
		extraQuery = map[string]string{"skip_auto_watching": "yes"}
	} else {
		endpoint = "/sync/history/remove"
	}
	return p.postWithRefresh(ctx, userID, snap, endpoint, extraQuery, payload)
}

func (p *Plugin) postWithRefresh(ctx context.Context, userID string, snap configSnapshot, endpoint string, extraQuery map[string]string, payload any) error {
	// Proactively refresh if token is within 1 hour of expiry and a refresh token is stored.
	proactivelyRefreshed := false
	if snap.refreshToken != "" && snap.tokenExpiresAt > 0 && p.now().Unix() >= snap.tokenExpiresAt-refreshLeadSeconds {
		refreshed, err := p.RefreshAccessToken(ctx, userID, snap.accessToken)
		if err == nil && refreshed.accessToken != "" {
			snap = refreshed
			proactivelyRefreshed = true
		} else if errors.Is(err, errBindingChanged) || errors.Is(err, errRefreshUnavailable) {
			return nil
		}
	}

	status, err := postSimkl(ctx, snap, endpoint, extraQuery, payload)
	if err == nil {
		return nil
	}
	if status == http.StatusUnauthorized && !proactivelyRefreshed && snap.refreshToken != "" && strings.TrimSpace(userID) != "" {
		refreshed, rErr := p.RefreshAccessToken(ctx, userID, snap.accessToken)
		if rErr != nil {
			if errors.Is(rErr, errBindingChanged) || errors.Is(rErr, errRefreshUnavailable) {
				return nil
			}
			return err
		}
		_, retryErr := postSimkl(ctx, refreshed, endpoint, extraQuery, payload)
		return retryErr
	}
	return err
}

func postSimkl(ctx context.Context, snap configSnapshot, endpoint string, extraQuery map[string]string, payload any) (int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("simkl marshal %s: %w", endpoint, err)
	}
	q := url.Values{}
	q.Set("client_id", snap.clientID)
	q.Set("app-name", defaultAppName)
	q.Set("app-version", defaultAppVersion)
	for k, v := range extraQuery {
		q.Set(k, v)
	}
	reqURL := snap.baseURL + endpoint + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("simkl request %s: %w", endpoint, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("simkl-api-key", snap.clientID)
	req.Header.Set("Authorization", "Bearer "+snap.accessToken)
	req.Header.Set("User-Agent", defaultAppName+"/"+defaultAppVersion)

	resp, err := snap.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("simkl post %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		preview, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBodyPreview))
		return resp.StatusCode, fmt.Errorf("simkl %s: status %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(preview)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
	return resp.StatusCode, nil
}

// SubscribeEvents registers EventBus handlers for playback scrobbling and watched-history sync.
func (p *Plugin) SubscribeEvents(bus *eventbus.Bus, repo *sqlite.LibraryRepo) func() {
	return p.runtime.Subscribe(bus, repo, trackerutil.Hooks{
		IsEnabled: func() bool {
			return p.snapshot().enabled
		},
		UserCanScrobble: func(ctx context.Context, userID string) bool {
			snap, err := p.snapshotForUser(ctx, userID)
			return err == nil && snap.enabled && snap.scrobblePlayback && snap.clientID != "" && snap.accessToken != ""
		},
		UserCanSyncWatched: func(ctx context.Context, userID string) bool {
			snap, err := p.snapshotForUser(ctx, userID)
			return err == nil && snap.enabled && snap.syncWatched && snap.clientID != "" && snap.accessToken != ""
		},
		Scrobble: func(ctx context.Context, stopCh <-chan struct{}, userID string, action trackerutil.ScrobbleAction, item, series *sqlite.ItemRecord, progressPct float64) error {
			endpoint := "/scrobble/start"
			switch action {
			case trackerutil.ScrobbleActionPause:
				endpoint = "/scrobble/pause"
			case trackerutil.ScrobbleActionStop:
				endpoint = "/scrobble/stop"
			}
			return p.scrobble(ctx, stopCh, userID, endpoint, item, series, progressPct)
		},
		SyncBatch: func(ctx context.Context, stopCh <-chan struct{}, userID string, watched bool, batch []trackerutil.ItemWithSeries) error {
			return p.syncBatch(ctx, stopCh, userID, watched, batch)
		},
	})
}

func buildScrobblePayload(item, series *sqlite.ItemRecord, progressPct float64) *scrobblePayload {
	if item == nil {
		return nil
	}
	pct := trackerutil.ClampProgress(progressPct)
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "movie":
		m := buildSimklMovie(item)
		if m.Title == "" && m.IDs == nil {
			return nil
		}
		return &scrobblePayload{Movie: &m, Progress: pct}
	case "episode":
		if item.ParentIndexNumber == nil || item.IndexNumber == nil || *item.IndexNumber <= 0 {
			return nil
		}
		show := buildSimklShow(item, series)
		if show.Title == "" && show.IDs == nil {
			return nil
		}
		ep := buildSimklEpisode(item)
		return &scrobblePayload{Show: &show, Episode: &ep, Progress: pct}
	default:
		return nil
	}
}

func showGroupingKey(item, series *sqlite.ItemRecord, show simklShow) string {
	if series != nil && series.ID != "" {
		return "id:" + series.ID
	}
	if item != nil && item.SeriesID != "" {
		return "id:" + item.SeriesID
	}
	if show.IDs != nil {
		if show.IDs.Tmdb > 0 {
			return fmt.Sprintf("tmdb:%d", show.IDs.Tmdb)
		}
		if show.IDs.Tvdb > 0 {
			return fmt.Sprintf("tvdb:%d", show.IDs.Tvdb)
		}
		if show.IDs.Imdb != "" {
			return "imdb:" + strings.ToLower(show.IDs.Imdb)
		}
	}
	return fmt.Sprintf("title:%s:%d", strings.ToLower(show.Title), show.Year)
}

func buildBatchSyncHistoryPayload(batch []trackerutil.ItemWithSeries) *syncHistoryPayload {
	if len(batch) == 0 {
		return nil
	}
	var movies []simklMovie
	type seasonBuilder struct {
		number int
		epSeen map[int]struct{}
		epList []historyEpisode
	}
	type showBuilder struct {
		show        simklShow
		seasonIndex map[int]int
		seasons     []*seasonBuilder
	}
	var showList []*showBuilder
	showIdxByKey := make(map[string]int)

	for _, pair := range batch {
		item := pair.Item
		if item == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(item.Type)) {
		case "movie":
			movies = append(movies, buildSimklMovie(item))
		case "episode":
			if item.ParentIndexNumber == nil || item.IndexNumber == nil {
				continue
			}
			show := buildSimklShow(item, pair.Series)
			key := showGroupingKey(item, pair.Series, show)
			sIdx, exists := showIdxByKey[key]
			if !exists {
				sIdx = len(showList)
				showIdxByKey[key] = sIdx
				showList = append(showList, &showBuilder{
					show:        show,
					seasonIndex: make(map[int]int),
				})
			}
			sb := showList[sIdx]
			seasonNum := *item.ParentIndexNumber
			epNum := *item.IndexNumber
			seaIdx, sExists := sb.seasonIndex[seasonNum]
			if !sExists {
				seaIdx = len(sb.seasons)
				sb.seasonIndex[seasonNum] = seaIdx
				sb.seasons = append(sb.seasons, &seasonBuilder{
					number: seasonNum,
					epSeen: make(map[int]struct{}),
				})
			}
			seab := sb.seasons[seaIdx]
			if _, dup := seab.epSeen[epNum]; !dup {
				seab.epSeen[epNum] = struct{}{}
				seab.epList = append(seab.epList, historyEpisode{Number: epNum})
			}
		}
	}

	var shows []historyShow
	for _, sb := range showList {
		seasons := make([]historySeason, 0, len(sb.seasons))
		for _, seab := range sb.seasons {
			seasons = append(seasons, historySeason{
				Number:   seab.number,
				Episodes: seab.epList,
			})
		}
		shows = append(shows, historyShow{
			Title:   sb.show.Title,
			Year:    sb.show.Year,
			IDs:     sb.show.IDs,
			Seasons: seasons,
		})
	}

	if len(movies) == 0 && len(shows) == 0 {
		return nil
	}
	return &syncHistoryPayload{Movies: movies, Shows: shows}
}

func toSimklIDs(ids trackerutil.ProviderIDs) *simklIDs {
	if ids.IsEmpty() {
		return nil
	}
	out := simklIDs{Tmdb: ids.Tmdb, Imdb: ids.Imdb, Tvdb: ids.Tvdb}
	return &out
}

func buildSimklMovie(item *sqlite.ItemRecord) simklMovie {
	m := simklMovie{Title: strings.TrimSpace(item.Name)}
	if item.ProductionYear != nil && *item.ProductionYear > 0 {
		m.Year = *item.ProductionYear
	}
	m.IDs = toSimklIDs(trackerutil.ExtractProviderIDs(item.Extra.ProviderIDs))
	return m
}

func buildSimklShow(item, series *sqlite.ItemRecord) simklShow {
	s := simklShow{}
	if series != nil {
		s.Title = strings.TrimSpace(series.Name)
		if series.ProductionYear != nil && *series.ProductionYear > 0 {
			s.Year = *series.ProductionYear
		}
		s.IDs = toSimklIDs(trackerutil.ExtractProviderIDs(series.Extra.ProviderIDs))
	} else if item != nil {
		s.Title = strings.TrimSpace(item.Extra.SeriesName)
	}
	return s
}

func buildSimklEpisode(item *sqlite.ItemRecord) simklEpisode {
	ep := simklEpisode{}
	if item.ParentIndexNumber != nil {
		ep.Season = *item.ParentIndexNumber
	}
	if item.IndexNumber != nil {
		ep.Number = *item.IndexNumber
	}
	ep.IDs = toSimklIDs(trackerutil.ExtractProviderIDs(item.Extra.ProviderIDs))
	return ep
}
