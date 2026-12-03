package fanart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	pluginID         = "ambra.builtin.fanart"
	defaultBaseURL   = "https://webservice.fanart.tv/v3"
	defaultUserAgent = "Ambra/1.0"
	defaultPriority  = 40
	defaultTimeout   = 12 * time.Second
	maxResponseBytes = 4 << 20 // 4 MiB
)

var (
	_ plugins.ImageProvider         = (*Provider)(nil)
	_ plugins.DefaultConfigExporter = (*Provider)(nil)
)

// Provider implements plugins.ImageProvider using Fanart.tv v3 API.
type Provider struct {
	mu           sync.RWMutex
	enabled      bool
	priority     int
	baseURL      string
	apiKey       string
	clientKey    string
	userAgent    string
	customClient bool
	client       *http.Client
}

type providerSnapshot struct {
	enabled   bool
	priority  int
	baseURL   string
	apiKey    string
	clientKey string
	userAgent string
	client    *http.Client
}

// New constructs a new Fanart.tv artwork provider plugin (disabled by default).
func New() *Provider {
	return &Provider{
		enabled:   false,
		priority:  defaultPriority,
		baseURL:   defaultBaseURL,
		userAgent: defaultUserAgent,
		client:    netutil.NewSafeHTTPClientNoLoopback(defaultTimeout, false),
	}
}

func (p *Provider) snapshot() providerSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return providerSnapshot{
		enabled:   p.enabled,
		priority:  p.priority,
		baseURL:   p.baseURL,
		apiKey:    p.apiKey,
		clientKey: p.clientKey,
		userAgent: p.userAgent,
		client:    p.client,
	}
}

// SetHTTPClient overrides the HTTP client used for Fanart.tv requests (used in tests).
func (p *Provider) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	p.mu.Lock()
	p.client = c
	p.customClient = true
	p.mu.Unlock()
}

func (p *Provider) DefaultConfig() map[string]any {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := map[string]any{
		"enabled":    p.enabled,
		"priority":   p.priority,
		"base_url":   p.baseURL,
		"user_agent": p.userAgent,
	}
	if p.apiKey != "" {
		out["api_key"] = p.apiKey
	}
	if p.clientKey != "" {
		out["client_key"] = p.clientKey
	}
	return out
}

func (p *Provider) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          pluginID,
		Name:        "Fanart.tv 艺术图源",
		Version:     "1.0.0",
		Description: "默认关闭；启用并填写 Fanart.tv API Key（可选 Personal Client Key）后，按 TMDB / IMDb / TVDB ID 获取高清 ClearLogo、ClearArt、Thumb、Banner、DiscArt 与海报背景图。",
		Author:      "Ambra Team",
		BuiltIn:     true,
		Enabled:     snap.enabled,
		Priority:    snap.priority,
		Kinds:       []plugins.Kind{plugins.KindImage},
	}
}

func (p *Provider) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	nextEnabled := p.enabled
	nextPriority := p.priority
	nextBaseURL := p.baseURL
	nextAPIKey := p.apiKey
	nextClientKey := p.clientKey
	nextUA := p.userAgent

	if v, ok := getBool(cfg, "enabled", "Enabled"); ok {
		nextEnabled = v
	}
	if v, ok := getInt(cfg, "priority", "Priority"); ok {
		nextPriority = v
	}
	hasNewKey := false
	if v, ok := getString(cfg, "api_key", "ApiKey"); ok {
		hasNewKey = true
		nextAPIKey = strings.TrimSpace(v)
	}
	hasNewClientKey := false
	if v, ok := getString(cfg, "client_key", "ClientKey"); ok {
		hasNewClientKey = true
		nextClientKey = strings.TrimSpace(v)
	}
	if v, ok := getString(cfg, "user_agent", "UserAgent"); ok && strings.TrimSpace(v) != "" {
		nextUA = strings.TrimSpace(v)
	}
	if v, ok := getString(cfg, "base_url", "BaseURL", "BaseUrl"); ok {
		var trimmed string
		if strings.TrimSpace(v) == "" {
			trimmed = defaultBaseURL
		} else {
			trimmed = strings.TrimRight(strings.TrimSpace(v), "/")
			u, err := url.Parse(trimmed)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("fanart: invalid base_url %q: must use http or https scheme with host", v)
			}
			if !p.customClient && trimmed != p.baseURL {
				if err := netutil.ValidateRemoteURLNoLoopback(trimmed, false); err != nil {
					var dnsErr *net.DNSError
					if !errors.As(err, &dnsErr) {
						return fmt.Errorf("fanart: unsafe base_url %q: %w", v, err)
					}
				}
			}
		}
		if baseURLOriginChanged(p.baseURL, trimmed) {
			if !hasNewKey {
				nextAPIKey = ""
			}
			if !hasNewClientKey {
				nextClientKey = ""
			}
		}
		nextBaseURL = trimmed
	}

	p.enabled = nextEnabled
	p.priority = nextPriority
	p.baseURL = nextBaseURL
	p.apiKey = nextAPIKey
	p.clientKey = nextClientKey
	p.userAgent = nextUA
	return nil
}

type fanartImageItem struct {
	ID    string `json:"id"`
	URL   string `json:"url"`
	Lang  string `json:"lang"`
	Likes string `json:"likes"`
}

type fanartMovieResponse struct {
	HDMovieLogo     []fanartImageItem `json:"hdmovielogo"`
	MovieLogo       []fanartImageItem `json:"movielogo"`
	MovieBackground []fanartImageItem `json:"moviebackground"`
	MoviePoster     []fanartImageItem `json:"movieposter"`
	MovieThumb      []fanartImageItem `json:"moviethumb"`
	MovieBanner     []fanartImageItem `json:"moviebanner"`
	HDMovieClearArt []fanartImageItem `json:"hdmovieclearart"`
	MovieArt        []fanartImageItem `json:"movieart"`
	MovieDisc       []fanartImageItem `json:"moviedisc"`
}

type fanartTVResponse struct {
	HDTVLogo       []fanartImageItem `json:"hdtvlogo"`
	ClearLogo      []fanartImageItem `json:"clearlogo"`
	ShowBackground []fanartImageItem `json:"showbackground"`
	TVPoster       []fanartImageItem `json:"tvposter"`
	TVThumb        []fanartImageItem `json:"tvthumb"`
	TVBanner       []fanartImageItem `json:"tvbanner"`
	HDClearArt     []fanartImageItem `json:"hdclearart"`
	ClearArt       []fanartImageItem `json:"clearart"`
}

// FetchImages fetches high-resolution artwork candidates from Fanart.tv.
func (p *Provider) FetchImages(ctx context.Context, q plugins.MediaQuery) ([]plugins.RemoteImageHit, error) {
	snap := p.snapshot()
	if !snap.enabled || snap.apiKey == "" {
		return nil, nil
	}

	switch strings.ToLower(strings.TrimSpace(q.ItemType)) {
	case "movie":
		id := lookupProviderID(q.ProviderIDs, "tmdb", "tmdb_id", "imdb", "imdb_id")
		if id == "" {
			return nil, nil
		}
		return p.fetchMovieImages(ctx, snap, id)
	case "series", "season", "episode":
		tvdbID := lookupProviderID(q.ProviderIDs, "tvdb", "tvdb_id")
		if tvdbID == "" {
			return nil, nil
		}
		return p.fetchTVImages(ctx, snap, tvdbID)
	default:
		return nil, nil
	}
}

func (p *Provider) fetchMovieImages(ctx context.Context, snap providerSnapshot, id string) ([]plugins.RemoteImageHit, error) {
	endpoint := snap.baseURL + "/movies/" + url.PathEscape(id)
	body, status, err := p.doGet(ctx, snap, endpoint)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("fanart movies HTTP %d", status)
	}

	var parsed fanartMovieResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("fanart movies decode: %w", err)
	}

	var hits []plugins.RemoteImageHit
	hits = append(hits, buildSortedHits("Logo", parsed.HDMovieLogo, parsed.MovieLogo)...)
	hits = append(hits, buildSortedHits("Backdrop", parsed.MovieBackground)...)
	hits = append(hits, buildSortedHits("Primary", parsed.MoviePoster)...)
	hits = append(hits, buildSortedHits("Thumb", parsed.MovieThumb)...)
	hits = append(hits, buildSortedHits("Banner", parsed.MovieBanner)...)
	hits = append(hits, buildSortedHits("Art", parsed.HDMovieClearArt, parsed.MovieArt)...)
	hits = append(hits, buildSortedHits("Disc", parsed.MovieDisc)...)
	return hits, nil
}

func (p *Provider) fetchTVImages(ctx context.Context, snap providerSnapshot, tvdbID string) ([]plugins.RemoteImageHit, error) {
	endpoint := snap.baseURL + "/tv/" + url.PathEscape(tvdbID)
	body, status, err := p.doGet(ctx, snap, endpoint)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("fanart tv HTTP %d", status)
	}

	var parsed fanartTVResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("fanart tv decode: %w", err)
	}

	var hits []plugins.RemoteImageHit
	hits = append(hits, buildSortedHits("Logo", parsed.HDTVLogo, parsed.ClearLogo)...)
	hits = append(hits, buildSortedHits("Backdrop", parsed.ShowBackground)...)
	hits = append(hits, buildSortedHits("Primary", parsed.TVPoster)...)
	hits = append(hits, buildSortedHits("Thumb", parsed.TVThumb)...)
	hits = append(hits, buildSortedHits("Banner", parsed.TVBanner)...)
	hits = append(hits, buildSortedHits("Art", parsed.HDClearArt, parsed.ClearArt)...)
	return hits, nil
}

func buildSortedHits(imgType string, groups ...[]fanartImageItem) []plugins.RemoteImageHit {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	if total == 0 {
		return nil
	}

	seen := make(map[string]struct{}, total)
	hits := make([]plugins.RemoteImageHit, 0, total)
	for _, g := range groups {
		for _, item := range g {
			u := normalizeAssetURL(item.URL)
			if u == "" {
				continue
			}
			if _, dup := seen[u]; dup {
				continue
			}
			seen[u] = struct{}{}
			likes, _ := strconv.ParseFloat(strings.TrimSpace(item.Likes), 64)
			hits = append(hits, plugins.RemoteImageHit{
				ProviderName: "Fanart.tv",
				URL:          u,
				ThumbnailURL: u,
				Type:         imgType,
				Language:     strings.TrimSpace(item.Lang),
				Rating:       likes,
			})
		}
	}

	sort.SliceStable(hits, func(i, j int) bool {
		return hits[i].Rating > hits[j].Rating
	})
	return hits
}

func normalizeAssetURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	const httpPrefix = "http://assets.fanart.tv/"
	if len(trimmed) >= len(httpPrefix) && strings.EqualFold(trimmed[:len(httpPrefix)], httpPrefix) {
		return "https://assets.fanart.tv/" + trimmed[len(httpPrefix):]
	}
	return trimmed
}

func (p *Provider) doGet(ctx context.Context, snap providerSnapshot, rawURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, redactSecretError(err, snap.apiKey, snap.clientKey)
	}
	req.Header.Set("User-Agent", snap.userAgent)
	req.Header.Set("Accept", "application/json")
	if isSameOriginNoDowngrade(snap.baseURL, rawURL) {
		req.Header.Set("api-key", snap.apiKey)
		if snap.clientKey != "" {
			req.Header.Set("client-key", snap.clientKey)
		}
	}

	resp, err := snap.client.Do(req)
	if err != nil {
		return nil, 0, redactSecretError(err, snap.apiKey, snap.clientKey)
	}
	defer resp.Body.Close()

	data, err := readBounded(resp.Body, maxResponseBytes)
	if err != nil {
		return nil, resp.StatusCode, redactSecretError(err, snap.apiKey, snap.clientKey)
	}
	return data, resp.StatusCode, nil
}

func lookupProviderID(ids map[string]string, keys ...string) string {
	if len(ids) == 0 {
		return ""
	}
	for _, want := range keys {
		for k, v := range ids {
			if strings.EqualFold(strings.TrimSpace(k), want) {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func readBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds %d bytes", maxBytes)
	}
	return data, nil
}

type redactedSentinelErr struct {
	msg      string
	sentinel error
}

func (e *redactedSentinelErr) Error() string { return e.msg }
func (e *redactedSentinelErr) Unwrap() error { return e.sentinel }

func redactSecretError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	orig := err.Error()
	msg := orig
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if esc := url.QueryEscape(s); esc != "" && esc != s {
			msg = strings.ReplaceAll(msg, esc, "REDACTED")
		}
		msg = strings.ReplaceAll(msg, s, "REDACTED")
	}
	if msg == orig {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return &redactedSentinelErr{msg: msg, sentinel: context.Canceled}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &redactedSentinelErr{msg: msg, sentinel: context.DeadlineExceeded}
	}
	return errors.New(msg)
}

func urlHostLower(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Host))
}

func baseURLOriginChanged(oldRaw, newRaw string) bool {
	if urlHostLower(oldRaw) != urlHostLower(newRaw) {
		return true
	}
	oldU, err1 := url.Parse(strings.TrimSpace(oldRaw))
	newU, err2 := url.Parse(strings.TrimSpace(newRaw))
	if err1 == nil && err2 == nil && strings.EqualFold(oldU.Scheme, "https") && !strings.EqualFold(newU.Scheme, "https") {
		return true
	}
	return false
}

func isSameOriginNoDowngrade(baseRaw, targetRaw string) bool {
	baseURL, err1 := url.Parse(strings.TrimSpace(baseRaw))
	targetURL, err2 := url.Parse(strings.TrimSpace(targetRaw))
	if err1 != nil || err2 != nil || baseURL.Host == "" || targetURL.Host == "" {
		return false
	}
	if !strings.EqualFold(baseURL.Scheme, "http") && !strings.EqualFold(baseURL.Scheme, "https") {
		return false
	}
	if !strings.EqualFold(targetURL.Scheme, "http") && !strings.EqualFold(targetURL.Scheme, "https") {
		return false
	}
	return strings.EqualFold(targetURL.Host, baseURL.Host) &&
		!(strings.EqualFold(baseURL.Scheme, "https") && !strings.EqualFold(targetURL.Scheme, "https"))
}

func getString(cfg map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if raw, exists := cfg[k]; exists {
			if s, ok := raw.(string); ok {
				return s, true
			}
		}
	}
	return "", false
}

func getBool(cfg map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if raw, exists := cfg[k]; exists {
			if b, ok := raw.(bool); ok {
				return b, true
			}
		}
	}
	return false, false
}

func getInt(cfg map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		if raw, exists := cfg[k]; exists {
			switch v := raw.(type) {
			case int:
				return v, true
			case int64:
				return int(v), true
			case float64:
				return int(v), true
			}
		}
	}
	return 0, false
}
