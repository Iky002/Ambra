package bangumi

import (
	"bytes"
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
	pluginID         = "ambra.builtin.bangumi"
	defaultBaseURL   = "https://api.bgm.tv/v0"
	defaultUserAgent = "Ambra/1.0 (https://github.com/Iky002/Ambra)"
	defaultPriority  = 38
	defaultTimeout   = 12 * time.Second
	maxResponseBytes = 4 << 20 // 4 MiB
	maxTags          = 8
)

var (
	_ plugins.MetadataProvider      = (*Provider)(nil)
	_ plugins.ImageProvider         = (*Provider)(nil)
	_ plugins.DefaultConfigExporter = (*Provider)(nil)
)

// Provider implements plugins.MetadataProvider and plugins.ImageProvider for Bangumi v0 API.
type Provider struct {
	mu           sync.RWMutex
	enabled      bool
	priority     int
	baseURL      string
	accessToken  string
	userAgent    string
	customClient bool
	client       *http.Client
}

type providerSnapshot struct {
	enabled     bool
	priority    int
	baseURL     string
	accessToken string
	userAgent   string
	client      *http.Client
}

// New constructs a new Bangumi v0 scraper/artwork plugin (disabled by default).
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
		enabled:     p.enabled,
		priority:    p.priority,
		baseURL:     p.baseURL,
		accessToken: p.accessToken,
		userAgent:   p.userAgent,
		client:      p.client,
	}
}

// SetHTTPClient overrides the HTTP client used for Bangumi requests (used in tests).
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
	if p.accessToken != "" {
		out["access_token"] = p.accessToken
	}
	return out
}

func (p *Provider) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          pluginID,
		Name:        "Bangumi 番组计划",
		Version:     "1.0.0",
		Description: "默认关闭；启用后对接 Bangumi v0 API（可选填写 Access Token 提升配额），精准刮削番剧、剧场版与单集的中文简介、评分、标签、角色与封面。",
		Author:      "Ambra Team",
		BuiltIn:     true,
		Enabled:     snap.enabled,
		Priority:    snap.priority,
		Kinds:       []plugins.Kind{plugins.KindMetadata, plugins.KindImage},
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
	nextToken := p.accessToken
	nextUA := p.userAgent

	if v, ok := getBool(cfg, "enabled", "Enabled"); ok {
		nextEnabled = v
	}
	if v, ok := getInt(cfg, "priority", "Priority"); ok {
		nextPriority = v
	}
	hasNewToken := false
	if v, ok := getString(cfg, "access_token", "AccessToken", "token", "Token", "api_key", "ApiKey"); ok {
		hasNewToken = true
		nextToken = strings.TrimSpace(v)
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
				return fmt.Errorf("bangumi: invalid base_url %q: must use http or https scheme with host", v)
			}
			if !p.customClient && trimmed != p.baseURL {
				if err := netutil.ValidateRemoteURLNoLoopback(trimmed, false); err != nil {
					var dnsErr *net.DNSError
					if !errors.As(err, &dnsErr) {
						return fmt.Errorf("bangumi: unsafe base_url %q: %w", v, err)
					}
				}
			}
		}
		if baseURLOriginChanged(p.baseURL, trimmed) && !hasNewToken {
			nextToken = ""
		}
		nextBaseURL = trimmed
	}

	p.enabled = nextEnabled
	p.priority = nextPriority
	p.baseURL = nextBaseURL
	p.accessToken = nextToken
	p.userAgent = nextUA
	return nil
}

// FetchMetadata resolves and fetches Bangumi anime/episode metadata.
func (p *Provider) FetchMetadata(ctx context.Context, q plugins.MediaQuery) (*plugins.MetadataResult, error) {
	snap := p.snapshot()
	if !snap.enabled {
		return nil, nil
	}
	itemType := strings.ToLower(strings.TrimSpace(q.ItemType))
	if itemType == "season" {
		return nil, nil
	}
	if itemType == "episode" && q.EpisodeNumber <= 0 {
		return nil, nil
	}

	subjectID, err := p.resolveSubjectID(ctx, snap, q)
	if err != nil || subjectID == "" {
		return nil, err
	}

	if itemType == "episode" {
		return p.fetchEpisode(ctx, snap, subjectID, q.SeasonNumber, q.EpisodeNumber)
	}

	sub, err := p.fetchSubject(ctx, snap, subjectID)
	if err != nil || sub == nil {
		return nil, err
	}
	return subjectToMetadata(sub, subjectID), nil
}

// FetchImages returns poster artwork from Bangumi subject images.
func (p *Provider) FetchImages(ctx context.Context, q plugins.MediaQuery) ([]plugins.RemoteImageHit, error) {
	snap := p.snapshot()
	if !snap.enabled {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(q.ItemType)) {
	case "season", "episode":
		return nil, nil
	}

	subjectID, err := p.resolveSubjectID(ctx, snap, q)
	if err != nil || subjectID == "" {
		return nil, err
	}

	sub, err := p.fetchSubject(ctx, snap, subjectID)
	if err != nil || sub == nil {
		return nil, err
	}

	primary := sub.posterURL()
	if primary == "" {
		return nil, nil
	}
	return []plugins.RemoteImageHit{
		{
			ProviderName: "Bangumi",
			URL:          primary,
			ThumbnailURL: sub.posterThumbURL(),
			Type:         "Primary",
			Language:     "zh",
			Rating:       sub.Rating.Score,
		},
	}, nil
}

func (p *Provider) resolveSubjectID(ctx context.Context, snap providerSnapshot, q plugins.MediaQuery) (string, error) {
	if id := lookupProviderID(q.ProviderIDs, "bangumi", "bgm", "bangumi_id"); id != "" {
		return id, nil
	}
	title := strings.TrimSpace(q.Title)
	if title == "" {
		title = strings.TrimSpace(q.OriginalTitle)
	}
	if title == "" {
		return "", nil
	}

	candidates, err := p.searchSubjects(ctx, snap, title)
	if err != nil {
		return "", err
	}
	return pickBestSubject(candidates, q.Title, q.OriginalTitle, q.Year), nil
}

type bgmSearchRequest struct {
	Keyword string          `json:"keyword"`
	Filter  bgmSearchFilter `json:"filter"`
}

type bgmSearchFilter struct {
	Type []int `json:"type"`
}

type bgmSearchItem struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	NameCN string `json:"name_cn"`
	Date   string `json:"date"`
	Score  float64 `json:"score"`
}

type bgmSearchResponse struct {
	Data []bgmSearchItem `json:"data"`
}

func (p *Provider) searchSubjects(ctx context.Context, snap providerSnapshot, keyword string) ([]bgmSearchItem, error) {
	payload, err := json.Marshal(bgmSearchRequest{
		Keyword: keyword,
		Filter:  bgmSearchFilter{Type: []int{2}},
	})
	if err != nil {
		return nil, err
	}

	body, status, err := p.doRequest(ctx, snap, http.MethodPost, snap.baseURL+"/search/subjects", payload)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("bangumi search HTTP %d", status)
	}

	var parsed bgmSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("bangumi search decode: %w", err)
	}
	return parsed.Data, nil
}

func pickBestSubject(items []bgmSearchItem, title, origTitle string, wantYear int) string {
	if len(items) == 0 {
		return ""
	}
	normTitle := strings.ToLower(strings.TrimSpace(title))
	normOrig := strings.ToLower(strings.TrimSpace(origTitle))

	bestID := 0
	bestScore := -1.0
	for _, it := range items {
		if it.ID <= 0 {
			continue
		}
		score := 0.0
		cn := strings.ToLower(strings.TrimSpace(it.NameCN))
		jp := strings.ToLower(strings.TrimSpace(it.Name))
		switch {
		case normTitle != "" && (cn == normTitle || jp == normTitle):
			score += 100
		case normOrig != "" && (cn == normOrig || jp == normOrig):
			score += 95
		case normTitle != "" && (strings.Contains(cn, normTitle) || strings.Contains(jp, normTitle)):
			score += 50
		case normOrig != "" && (strings.Contains(cn, normOrig) || strings.Contains(jp, normOrig)):
			score += 45
		default:
			score += 10
		}

		itemYear := parseDateYear(it.Date)
		if wantYear > 0 && itemYear > 0 {
			diff := itemYear - wantYear
			if diff < 0 {
				diff = -diff
			}
			switch diff {
			case 0:
				score += 40
			case 1:
				score += 15
			}
		}
		if it.Score > 0 {
			score += it.Score * 0.5
		}
		if score > bestScore {
			bestScore = score
			bestID = it.ID
		}
	}
	if bestID <= 0 {
		return ""
	}
	return strconv.Itoa(bestID)
}

type bgmTag struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type bgmSubject struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	NameCN  string `json:"name_cn"`
	Summary string `json:"summary"`
	Date    string `json:"date"`
	Rating  struct {
		Score float64 `json:"score"`
	} `json:"rating"`
	Tags   []bgmTag `json:"tags"`
	Images struct {
		Large  string `json:"large"`
		Common string `json:"common"`
		Medium string `json:"medium"`
	} `json:"images"`
}

func (s *bgmSubject) posterURL() string {
	for _, u := range []string{s.Images.Large, s.Images.Common, s.Images.Medium} {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (s *bgmSubject) posterThumbURL() string {
	for _, u := range []string{s.Images.Medium, s.Images.Common, s.Images.Large} {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (p *Provider) fetchSubject(ctx context.Context, snap providerSnapshot, subjectID string) (*bgmSubject, error) {
	endpoint := snap.baseURL + "/subjects/" + url.PathEscape(subjectID)
	body, status, err := p.doRequest(ctx, snap, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("bangumi subject HTTP %d", status)
	}

	var sub bgmSubject
	if err := json.Unmarshal(body, &sub); err != nil {
		return nil, fmt.Errorf("bangumi subject decode: %w", err)
	}
	return &sub, nil
}

func subjectToMetadata(sub *bgmSubject, fallbackID string) *plugins.MetadataResult {
	id := fallbackID
	if sub.ID > 0 {
		id = strconv.Itoa(sub.ID)
	}
	name := strings.TrimSpace(sub.NameCN)
	if name == "" {
		name = strings.TrimSpace(sub.Name)
	}

	tagsCopy := append([]bgmTag(nil), sub.Tags...)
	sort.SliceStable(tagsCopy, func(i, j int) bool {
		return tagsCopy[i].Count > tagsCopy[j].Count
	})
	topTags := make([]string, 0, maxTags)
	seen := make(map[string]struct{}, maxTags)
	for _, t := range tagsCopy {
		trimmed := strings.TrimSpace(t.Name)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		topTags = append(topTags, trimmed)
		if len(topTags) >= maxTags {
			break
		}
	}

	date := strings.TrimSpace(sub.Date)
	return &plugins.MetadataResult{
		Name:            name,
		OriginalTitle:   strings.TrimSpace(sub.Name),
		Overview:        strings.TrimSpace(sub.Summary),
		Year:            parseDateYear(date),
		PremiereDate:    date,
		CommunityRating: sub.Rating.Score,
		Genres:          topTags,
		Tags:            topTags,
		ProviderIDs:     map[string]string{"Bangumi": id},
		PosterURL:       sub.posterURL(),
	}
}

type bgmEpisode struct {
	ID      int     `json:"id"`
	Type    int     `json:"type"`
	Name    string  `json:"name"`
	NameCN  string  `json:"name_cn"`
	Sort    float64 `json:"sort"`
	Ep      float64 `json:"ep"`
	Airdate string  `json:"airdate"`
	Desc    string  `json:"desc"`
}

const (
	episodePageLimit = 100
	maxEpisodePages  = 20 // safety cap: up to 2000 episodes
)

type bgmEpisodesResponse struct {
	Data   []bgmEpisode `json:"data"`
	Total  int          `json:"total"`
	Limit  int          `json:"limit"`
	Offset int          `json:"offset"`
}

func (p *Provider) fetchEpisode(ctx context.Context, snap providerSnapshot, subjectID string, seasonNum, episodeNum int) (*plugins.MetadataResult, error) {
	epType := 0
	if seasonNum == 0 {
		epType = 1
	}
	want := float64(episodeNum)

	offset := 0
	for page := 0; page < maxEpisodePages; page++ {
		params := url.Values{}
		params.Set("subject_id", subjectID)
		params.Set("type", strconv.Itoa(epType))
		params.Set("limit", strconv.Itoa(episodePageLimit))
		params.Set("offset", strconv.Itoa(offset))

		endpoint := snap.baseURL + "/episodes?" + params.Encode()
		body, status, err := p.doRequest(ctx, snap, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if status == http.StatusNotFound {
			return nil, nil
		}
		if status < 200 || status >= 300 {
			return nil, fmt.Errorf("bangumi episodes HTTP %d", status)
		}

		var parsed bgmEpisodesResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("bangumi episodes decode: %w", err)
		}

		for _, ep := range parsed.Data {
			if ep.Sort == want || ep.Ep == want {
				name := strings.TrimSpace(ep.NameCN)
				if name == "" {
					name = strings.TrimSpace(ep.Name)
				}
				airdate := strings.TrimSpace(ep.Airdate)
				return &plugins.MetadataResult{
					Name:          name,
					OriginalTitle: strings.TrimSpace(ep.Name),
					Overview:      strings.TrimSpace(ep.Desc),
					Year:          parseDateYear(airdate),
					PremiereDate:  airdate,
					ProviderIDs:   map[string]string{"Bangumi": subjectID},
				}, nil
			}
		}

		if len(parsed.Data) == 0 {
			break
		}
		offset += len(parsed.Data)
		if parsed.Total > 0 {
			if offset >= parsed.Total {
				break
			}
		} else if len(parsed.Data) < episodePageLimit {
			break
		}
	}
	return nil, nil
}

func (p *Provider) doRequest(ctx context.Context, snap providerSnapshot, method, rawURL string, bodyPayload []byte) ([]byte, int, error) {
	var bodyReader io.Reader
	if bodyPayload != nil {
		bodyReader = bytes.NewReader(bodyPayload)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, 0, redactSecretError(err, snap.accessToken)
	}
	req.Header.Set("User-Agent", snap.userAgent)
	req.Header.Set("Accept", "application/json")
	if bodyPayload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if snap.accessToken != "" && isSameOriginNoDowngrade(snap.baseURL, rawURL) {
		req.Header.Set("Authorization", "Bearer "+snap.accessToken)
	}

	resp, err := snap.client.Do(req)
	if err != nil {
		return nil, 0, redactSecretError(err, snap.accessToken)
	}
	defer resp.Body.Close()

	data, err := readBounded(resp.Body, maxResponseBytes)
	if err != nil {
		return nil, resp.StatusCode, redactSecretError(err, snap.accessToken)
	}
	return data, resp.StatusCode, nil
}

func parseDateYear(dateStr string) int {
	trimmed := strings.TrimSpace(dateStr)
	if len(trimmed) < 4 {
		return 0
	}
	y, err := strconv.Atoi(trimmed[:4])
	if err != nil || y < 1900 || y > 2100 {
		return 0
	}
	return y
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
