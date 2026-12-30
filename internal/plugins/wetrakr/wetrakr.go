// Package wetrakr implements a built-in WeTrakr API v1 scrobble and watched-history sync plugin.
package wetrakr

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
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/trackerutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	PluginID             = "ambra.builtin.wetrakr"
	defaultBaseURL       = "https://api.wetrakr.com"
	defaultPriority      = 42
	wetrakrAPIVersion    = "1"
	defaultAppVersion    = "Ambra"
	defaultUserAgent     = "ambra/1.0"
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
	errRefreshUnavailable = errors.New("wetrakr refresh token unavailable")
	errBindingChanged     = errors.New("wetrakr binding changed during token refresh")
)

// UserConfigStore persists per-user WeTrakr bindings and atomically updates rotated OAuth tokens.
type UserConfigStore interface {
	GetUserWeTrakrConfig(context.Context, string) (*sqlite.WeTrakrConfig, error)
	UpdateUserWeTrakrTokens(ctx context.Context, userID, clientID, expectedRefreshToken, newAccessToken, newRefreshToken string, tokenExpiresAt int64) (bool, error)
}

// Plugin implements a built-in WeTrakr scrobble and watched-history sync notifier.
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
	accessToken      string
	refreshToken     string
	tokenExpiresAt   int64
	scrobblePlayback bool
	syncWatched      bool
	priority         int
	baseURL          string
	client           *http.Client
}

// New creates a new WeTrakr plugin instance (disabled by default).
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

// SetMinWriteInterval configures the minimum interval between outgoing WeTrakr write requests.
func (p *Plugin) SetMinWriteInterval(d time.Duration) {
	p.throttler.SetInterval(d)
}

// SetBaseURL overrides the WeTrakr API base URL (intended for tests).
func (p *Plugin) SetBaseURL(raw string) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return
	}
	p.mu.Lock()
	p.baseURL = trimmed
	p.mu.Unlock()
}

// SetHTTPClient overrides the HTTP client used for WeTrakr API calls (useful in tests).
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
	cfg, err := store.GetUserWeTrakrConfig(ctx, userID)
	if err != nil || cfg == nil {
		return snap, err
	}
	return applyConfigToSnapshot(snap, cfg), nil
}

func applyConfigToSnapshot(snap configSnapshot, cfg *sqlite.WeTrakrConfig) configSnapshot {
	if cfg == nil {
		return snap
	}
	snap.clientID = cfg.ClientID
	snap.accessToken = cfg.AccessToken
	snap.refreshToken = cfg.RefreshToken
	snap.tokenExpiresAt = cfg.TokenExpiresAt
	snap.scrobblePlayback = cfg.ScrobblePlayback
	snap.syncWatched = cfg.SyncWatched
	return snap
}

func (p *Plugin) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          PluginID,
		Name:        "WeTrakr Scrobble & Sync",
		Version:     "1.0.0",
		Description: "Allows each user to bind their own WeTrakr account and sync playback and watched history (disabled by default)",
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

// WeTrakr API v1 payload types.

type wetrakrIDs struct {
	Tmdb int    `json:"tmdb,omitempty"`
	Imdb string `json:"imdb,omitempty"`
	Tvdb int    `json:"tvdb,omitempty"`
}

func (id wetrakrIDs) isEmpty() bool {
	return id.Tmdb == 0 && id.Imdb == "" && id.Tvdb == 0
}

type wetrakrMovie struct {
	Title string     `json:"title,omitempty"`
	Year  int        `json:"year,omitempty"`
	IDs   wetrakrIDs `json:"ids"`
}

type wetrakrShow struct {
	Title string     `json:"title,omitempty"`
	Year  int        `json:"year,omitempty"`
	IDs   wetrakrIDs `json:"ids"`
}

type wetrakrEpisode struct {
	Season int `json:"season"`
	Number int `json:"number"`
}

type scrobblePayload struct {
	Progress   float64         `json:"progress"`
	AppVersion string          `json:"app_version"`
	Movie      *wetrakrMovie   `json:"movie,omitempty"`
	Show       *wetrakrShow    `json:"show,omitempty"`
	Episode    *wetrakrEpisode `json:"episode,omitempty"`
}

type trackingMovie struct {
	IDs       wetrakrIDs `json:"ids"`
	Status    string     `json:"status"`
	TrackedAt string     `json:"tracked_at,omitempty"`
}

type trackingEpisode struct {
	Number    int    `json:"number"`
	Status    string `json:"status"`
	TrackedAt string `json:"tracked_at,omitempty"`
}

type trackingSeason struct {
	Number   int               `json:"number"`
	Episodes []trackingEpisode `json:"episodes"`
}

type trackingShow struct {
	IDs     wetrakrIDs       `json:"ids"`
	Seasons []trackingSeason `json:"seasons"`
}

type syncTrackingPayload struct {
	Movies []trackingMovie `json:"movies,omitempty"`
	Shows  []trackingShow  `json:"shows,omitempty"`
}

// StartDeviceAuth initiates a WeTrakr Device Code flow (POST /oauth/device/code).
func (p *Plugin) StartDeviceAuth(ctx context.Context, clientID string) (*trackerutil.DeviceAuthInfo, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, errors.New("wetrakr client_id is required")
	}
	snap := p.snapshot()
	payload, err := json.Marshal(map[string]string{"client_id": clientID})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/oauth/device/code", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("wetrakr device auth request: %w", err)
	}
	setCommonHeaders(req, clientID, "")

	resp, err := snap.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wetrakr device auth: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("wetrakr device auth read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("wetrakr device auth: status %d: %s", resp.StatusCode, trackerutil.TruncateBodyPreview(body, maxErrBodyPreview))
	}

	var parsed struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURL         string `json:"verification_url"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURLComplete string `json:"verification_url_complete"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("wetrakr device auth decode: %w", err)
	}
	deviceCode := strings.TrimSpace(parsed.DeviceCode)
	userCode := strings.TrimSpace(parsed.UserCode)
	if deviceCode == "" || userCode == "" {
		return nil, errors.New("wetrakr device auth response missing device_code or user_code")
	}
	verURL := trackerutil.SanitizeHTTPSURL(parsed.VerificationURL)
	if verURL == "" {
		verURL = trackerutil.SanitizeHTTPSURL(parsed.VerificationURI)
	}
	verComplete := trackerutil.SanitizeHTTPSURL(parsed.VerificationURLComplete)
	if verComplete == "" {
		verComplete = trackerutil.SanitizeHTTPSURL(parsed.VerificationURIComplete)
	}
	if verComplete == "" && verURL != "" {
		verComplete = appendCodeParam(verURL, userCode)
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
		DeviceCode:              deviceCode,
		UserCode:                userCode,
		VerificationURL:         verURL,
		VerificationURLComplete: verComplete,
		ExpiresIn:               expiresIn,
		Interval:                interval,
	}, nil
}

func appendCodeParam(rawURL, userCode string) string {
	clean := trackerutil.SanitizeHTTPSURL(rawURL)
	if clean == "" {
		return ""
	}
	u, err := url.Parse(clean)
	if err != nil {
		return ""
	}
	q := u.Query()
	if q.Get("code") == "" {
		q.Set("code", userCode)
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// PollDeviceToken polls WeTrakr (POST /oauth/device/token) for device authorization completion.
func (p *Plugin) PollDeviceToken(ctx context.Context, clientID, deviceCode string) (*trackerutil.DeviceTokenResult, error) {
	clientID = strings.TrimSpace(clientID)
	deviceCode = strings.TrimSpace(deviceCode)
	if clientID == "" || deviceCode == "" {
		return nil, errors.New("wetrakr client_id and device_code are required")
	}
	snap := p.snapshot()
	payload, err := json.Marshal(map[string]string{
		"code":      deviceCode,
		"client_id": clientID,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/oauth/device/token", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("wetrakr device token request: %w", err)
	}
	setCommonHeaders(req, clientID, "")

	resp, err := snap.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wetrakr device token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("wetrakr device token read: %w", err)
	}

	var parsed struct {
		AccessToken     string `json:"access_token"`
		RefreshToken    string `json:"refresh_token"`
		NewRefreshToken string `json:"new_refresh_token"`
		ExpiresIn       int    `json:"expires_in"`
		Error           string `json:"error"`
		Code            string `json:"code"`
	}
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.TrimSpace(parsed.AccessToken) != "" {
		rt := strings.TrimSpace(parsed.RefreshToken)
		if rt == "" {
			rt = strings.TrimSpace(parsed.NewRefreshToken)
		}
		return &trackerutil.DeviceTokenResult{
			Status:       "authorized",
			AccessToken:  strings.TrimSpace(parsed.AccessToken),
			RefreshToken: rt,
			ExpiresIn:    parsed.ExpiresIn,
		}, nil
	}

	errCode := strings.ToLower(strings.TrimSpace(parsed.Error))
	if errCode == "" {
		errCode = strings.ToLower(strings.TrimSpace(parsed.Code))
	}
	switch errCode {
	case "authorization_pending", "pending":
		return &trackerutil.DeviceTokenResult{Status: "pending"}, nil
	case "slow_down":
		return &trackerutil.DeviceTokenResult{Status: "slow_down"}, nil
	case "expired_token", "invalid_code", "already_used":
		return &trackerutil.DeviceTokenResult{Status: "expired"}, nil
	case "access_denied":
		return &trackerutil.DeviceTokenResult{Status: "denied"}, nil
	}
	switch resp.StatusCode {
	case http.StatusBadRequest:
		if errCode == "" {
			return &trackerutil.DeviceTokenResult{Status: "pending"}, nil
		}
	case http.StatusTooManyRequests:
		return &trackerutil.DeviceTokenResult{Status: "slow_down"}, nil
	case http.StatusNotFound, http.StatusConflict, http.StatusGone:
		return &trackerutil.DeviceTokenResult{Status: "expired"}, nil
	case http.StatusTeapot:
		return &trackerutil.DeviceTokenResult{Status: "denied"}, nil
	}
	return nil, fmt.Errorf("wetrakr device token: status %d: %s", resp.StatusCode, trackerutil.TruncateBodyPreview(body, maxErrBodyPreview))
}

// RefreshAccessToken serializes per-user WeTrakr token refresh and atomically persists rotated refresh tokens.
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

	cur, err := store.GetUserWeTrakrConfig(ctx, userID)
	if err != nil {
		return snap, err
	}
	if cur == nil || cur.ClientID == "" || cur.RefreshToken == "" {
		return snap, errRefreshUnavailable
	}

	// Reuse fresh token if another goroutine already rotated it while we waited for the lock.
	if attemptedAccessToken != "" && cur.AccessToken != "" && cur.AccessToken != attemptedAccessToken {
		return applyConfigToSnapshot(snap, cur), nil
	}

	payload, err := json.Marshal(map[string]string{"refresh_token": cur.RefreshToken})
	if err != nil {
		return snap, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/oauth/token/refresh", bytes.NewReader(payload))
	if err != nil {
		return snap, fmt.Errorf("wetrakr refresh request: %w", err)
	}
	setCommonHeaders(req, cur.ClientID, "")

	resp, err := snap.client.Do(req)
	if err != nil {
		return snap, fmt.Errorf("wetrakr refresh: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return snap, fmt.Errorf("wetrakr refresh read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return snap, fmt.Errorf("wetrakr refresh: status %d: %s", resp.StatusCode, trackerutil.TruncateBodyPreview(body, maxErrBodyPreview))
	}

	var parsed struct {
		AccessToken     string `json:"access_token"`
		RefreshToken    string `json:"refresh_token"`
		NewRefreshToken string `json:"new_refresh_token"`
		ExpiresIn       int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return snap, fmt.Errorf("wetrakr refresh decode: %w", err)
	}
	newAccess := strings.TrimSpace(parsed.AccessToken)
	if newAccess == "" {
		return snap, errors.New("wetrakr refresh returned empty access_token")
	}

	newRefresh := cur.RefreshToken
	if rt := strings.TrimSpace(parsed.RefreshToken); rt != "" {
		newRefresh = rt
	} else if nrt := strings.TrimSpace(parsed.NewRefreshToken); nrt != "" {
		newRefresh = nrt
	}
	var newExpiresAt int64
	if parsed.ExpiresIn > 0 {
		newExpiresAt = p.now().Unix() + int64(parsed.ExpiresIn)
	}

	// Atomically update only token columns conditioned on (user_id, client_id, expected_refresh_token).
	updated, err := store.UpdateUserWeTrakrTokens(ctx, userID, cur.ClientID, cur.RefreshToken, newAccess, newRefresh, newExpiresAt)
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

// ScrobbleStart sends a POST /scrobble/start request to WeTrakr.
func (p *Plugin) ScrobbleStart(ctx context.Context, userID string, item, series *sqlite.ItemRecord, progressPct float64) error {
	return p.scrobble(ctx, nil, userID, "/scrobble/start", item, series, progressPct)
}

// ScrobblePause sends a POST /scrobble/pause request to WeTrakr.
func (p *Plugin) ScrobblePause(ctx context.Context, userID string, item, series *sqlite.ItemRecord, progressPct float64) error {
	return p.scrobble(ctx, nil, userID, "/scrobble/pause", item, series, progressPct)
}

// ScrobbleStop sends a POST /scrobble/stop request to WeTrakr.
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
	return p.postWithRefresh(ctx, userID, snap, endpoint, "", payload)
}

// SyncWatched sends a POST /sync/tracking request to WeTrakr.
func (p *Plugin) SyncWatched(ctx context.Context, userID string, item, series *sqlite.ItemRecord) error {
	return p.syncBatch(ctx, nil, userID, true, []trackerutil.ItemWithSeries{{Item: item, Series: series}})
}

// SyncUnwatched sends a POST /sync/tracking/remove/all request to WeTrakr.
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
	trackedAt := ""
	endpoint := "/sync/tracking/remove/all"
	if watched {
		trackedAt = p.now().UTC().Format("2006-01-02T15:04:05.000Z")
		endpoint = "/sync/tracking"
	}
	payload := buildBatchTrackingPayload(batch, trackedAt)
	if payload == nil {
		return nil
	}
	if err := p.throttler.Wait(ctx, stopCh); err != nil {
		return err
	}
	return p.postWithRefresh(ctx, userID, snap, endpoint, guid.FormatDashed(guid.New()), payload)
}

func (p *Plugin) postWithRefresh(ctx context.Context, userID string, snap configSnapshot, endpoint, idempotencyKey string, payload any) error {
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

	status, err := postWeTrakr(ctx, snap, endpoint, idempotencyKey, payload)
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
		_, retryErr := postWeTrakr(ctx, refreshed, endpoint, idempotencyKey, payload)
		return retryErr
	}
	return err
}

func setCommonHeaders(req *http.Request, clientID, accessToken string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("wetrakr-api-version", wetrakrAPIVersion)
	req.Header.Set("wetrakr-api-key", clientID)
	req.Header.Set("User-Agent", defaultUserAgent)
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
}

func postWeTrakr(ctx context.Context, snap configSnapshot, endpoint, idempotencyKey string, payload any) (int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("wetrakr marshal %s: %w", endpoint, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("wetrakr request %s: %w", endpoint, err)
	}
	setCommonHeaders(req, snap.clientID, snap.accessToken)
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := snap.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("wetrakr post %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		preview, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBodyPreview))
		return resp.StatusCode, fmt.Errorf("wetrakr %s: status %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(preview)))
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

func toWeTrakrIDs(ids trackerutil.ProviderIDs) wetrakrIDs {
	return wetrakrIDs{Tmdb: ids.Tmdb, Imdb: ids.Imdb, Tvdb: ids.Tvdb}
}

func buildScrobblePayload(item, series *sqlite.ItemRecord, progressPct float64) *scrobblePayload {
	if item == nil {
		return nil
	}
	pct := trackerutil.ClampProgress(progressPct)
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "movie":
		ids := toWeTrakrIDs(trackerutil.ExtractProviderIDs(item.Extra.ProviderIDs))
		if ids.isEmpty() {
			return nil
		}
		m := wetrakrMovie{Title: strings.TrimSpace(item.Name), IDs: ids}
		if item.ProductionYear != nil && *item.ProductionYear > 0 {
			m.Year = *item.ProductionYear
		}
		return &scrobblePayload{Progress: pct, AppVersion: defaultAppVersion, Movie: &m}
	case "episode":
		if series == nil || item.ParentIndexNumber == nil || item.IndexNumber == nil || *item.IndexNumber <= 0 {
			return nil
		}
		ids := toWeTrakrIDs(trackerutil.ExtractProviderIDs(series.Extra.ProviderIDs))
		if ids.isEmpty() {
			return nil
		}
		s := wetrakrShow{Title: strings.TrimSpace(series.Name), IDs: ids}
		if series.ProductionYear != nil && *series.ProductionYear > 0 {
			s.Year = *series.ProductionYear
		}
		ep := wetrakrEpisode{Season: *item.ParentIndexNumber, Number: *item.IndexNumber}
		return &scrobblePayload{Progress: pct, AppVersion: defaultAppVersion, Show: &s, Episode: &ep}
	default:
		return nil
	}
}

func showKey(series *sqlite.ItemRecord, ids wetrakrIDs) string {
	if series != nil && series.ID != "" {
		return "id:" + series.ID
	}
	if ids.Tmdb > 0 {
		return fmt.Sprintf("tmdb:%d", ids.Tmdb)
	}
	if ids.Tvdb > 0 {
		return fmt.Sprintf("tvdb:%d", ids.Tvdb)
	}
	return "imdb:" + strings.ToLower(ids.Imdb)
}

func buildBatchTrackingPayload(batch []trackerutil.ItemWithSeries, trackedAt string) *syncTrackingPayload {
	if len(batch) == 0 {
		return nil
	}
	var movies []trackingMovie
	type seasonBuilder struct {
		number int
		epSeen map[int]struct{}
		epList []trackingEpisode
	}
	type showBuilder struct {
		ids         wetrakrIDs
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
			ids := toWeTrakrIDs(trackerutil.ExtractProviderIDs(item.Extra.ProviderIDs))
			if ids.isEmpty() {
				continue
			}
			movies = append(movies, trackingMovie{
				IDs:       ids,
				Status:    "watched",
				TrackedAt: trackedAt,
			})
		case "episode":
			if pair.Series == nil || item.ParentIndexNumber == nil || item.IndexNumber == nil || *item.IndexNumber <= 0 {
				continue
			}
			ids := toWeTrakrIDs(trackerutil.ExtractProviderIDs(pair.Series.Extra.ProviderIDs))
			if ids.isEmpty() {
				continue
			}
			key := showKey(pair.Series, ids)
			sIdx, exists := showIdxByKey[key]
			if !exists {
				sIdx = len(showList)
				showIdxByKey[key] = sIdx
				showList = append(showList, &showBuilder{
					ids:         ids,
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
				seab.epList = append(seab.epList, trackingEpisode{
					Number:    epNum,
					Status:    "watched",
					TrackedAt: trackedAt,
				})
			}
		}
	}

	var shows []trackingShow
	for _, sb := range showList {
		seasons := make([]trackingSeason, 0, len(sb.seasons))
		for _, seab := range sb.seasons {
			seasons = append(seasons, trackingSeason{
				Number:   seab.number,
				Episodes: seab.epList,
			})
		}
		shows = append(shows, trackingShow{
			IDs:     sb.ids,
			Seasons: seasons,
		})
	}

	if len(movies) == 0 && len(shows) == 0 {
		return nil
	}
	return &syncTrackingPayload{Movies: movies, Shows: shows}
}
