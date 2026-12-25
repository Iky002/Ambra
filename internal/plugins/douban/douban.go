package douban

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	pluginID         = "ambra.builtin.douban"
	defaultBaseURL   = "https://frodo.douban.com/api/v2"
	defaultUserAgent = "Ambra/1.0"
	defaultPriority  = 35
	defaultTimeout   = 12 * time.Second
	maxResponseBytes = 4 << 20 // 4 MiB
	maxActors        = 15
	maxPhotoHits     = 12
)

var (
	_ plugins.MetadataProvider      = (*Provider)(nil)
	_ plugins.ImageProvider         = (*Provider)(nil)
	_ plugins.DefaultConfigExporter = (*Provider)(nil)

	reDatePrefix = regexp.MustCompile(`\b(\d{4}-\d{2}-\d{2})\b`)
	reYearPrefix = regexp.MustCompile(`\b((?:19|20)\d{2})\b`)
)

// Provider implements plugins.MetadataProvider and plugins.ImageProvider for Douban.
type Provider struct {
	mu           sync.RWMutex
	enabled      bool
	priority     int
	baseURL      string
	apiKey       string
	cookie       string
	userAgent    string
	customClient bool
	client       *http.Client
}

type providerSnapshot struct {
	enabled   bool
	priority  int
	baseURL   string
	apiKey    string
	cookie    string
	userAgent string
	client    *http.Client
}

// New constructs a new Douban scraper/artwork plugin (disabled by default).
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
		cookie:    p.cookie,
		userAgent: p.userAgent,
		client:    p.client,
	}
}

// SetHTTPClient overrides the HTTP client used for Douban requests (used in tests).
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
	if p.cookie != "" {
		out["cookie"] = p.cookie
	}
	return out
}

func (p *Provider) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          pluginID,
		Name:        "Douban 豆瓣刮削器",
		Version:     "1.0.0",
		Description: "默认关闭；启用后可从豆瓣（支持自定义镜像/代理 API 与可选 API Key/Cookie）刮削国产剧、电影与综艺的中文元数据、评分、演职员与海报。",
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
	nextAPIKey := p.apiKey
	nextCookie := p.cookie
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
	hasNewCookie := false
	if v, ok := getString(cfg, "cookie", "Cookie"); ok {
		hasNewCookie = true
		nextCookie = strings.TrimSpace(v)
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
				return fmt.Errorf("douban: invalid base_url %q: must use http or https scheme with host", v)
			}
			if !p.customClient && trimmed != p.baseURL {
				if err := netutil.ValidateRemoteURLNoLoopback(trimmed, false); err != nil {
					var dnsErr *net.DNSError
					if !errors.As(err, &dnsErr) {
						return fmt.Errorf("douban: unsafe base_url %q: %w", v, err)
					}
				}
			}
		}
		if baseURLOriginChanged(p.baseURL, trimmed) {
			if !hasNewKey {
				nextAPIKey = ""
			}
			if !hasNewCookie {
				nextCookie = ""
			}
		}
		nextBaseURL = trimmed
	}

	p.enabled = nextEnabled
	p.priority = nextPriority
	p.baseURL = nextBaseURL
	p.apiKey = nextAPIKey
	p.cookie = nextCookie
	p.userAgent = nextUA
	return nil
}

// FetchMetadata resolves and fetches Douban subject metadata.
func (p *Provider) FetchMetadata(ctx context.Context, q plugins.MediaQuery) (*plugins.MetadataResult, error) {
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

	detail, err := p.fetchSubjectDetail(ctx, snap, subjectID, isTVQuery(q))
	if err != nil || detail == nil {
		return nil, err
	}

	return detailToMetadata(detail, subjectID), nil
}

// FetchImages returns poster and backdrop artwork candidates from Douban.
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

	tv := isTVQuery(q)
	detail, err := p.fetchSubjectDetail(ctx, snap, subjectID, tv)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{})
	var hits []plugins.RemoteImageHit
	addHit := func(imgType, rawURL, thumbURL string, w, h int, rating float64) {
		u := strings.TrimSpace(rawURL)
		if u == "" {
			return
		}
		if _, dup := seen[u]; dup {
			return
		}
		seen[u] = struct{}{}
		hits = append(hits, plugins.RemoteImageHit{
			ProviderName: "Douban",
			URL:          u,
			ThumbnailURL: strings.TrimSpace(thumbURL),
			Type:         imgType,
			Language:     "zh",
			Width:        w,
			Height:       h,
			Rating:       rating,
		})
	}

	if detail != nil {
		rating := detail.ratingValue()
		if poster := detail.posterURL(); poster != "" {
			addHit("Primary", poster, detail.posterThumbURL(), 0, 0, rating)
		}
		if backdrop := detail.backdropURL(); backdrop != "" {
			addHit("Backdrop", backdrop, backdrop, 0, 0, rating)
		}
	}

	photos, photoErr := p.fetchSubjectPhotos(ctx, snap, subjectID, tv)
	if photoErr == nil {
		count := 0
		for _, ph := range photos {
			if count >= maxPhotoHits {
				break
			}
			u, w, h := ph.bestURL()
			if u == "" {
				continue
			}
			addHit("Backdrop", u, ph.thumbURL(), w, h, 0)
			count++
		}
	}

	return hits, nil
}

func (p *Provider) resolveSubjectID(ctx context.Context, snap providerSnapshot, q plugins.MediaQuery) (string, error) {
	if id := lookupProviderID(q.ProviderIDs, "douban", "douban_id"); id != "" {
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
	return pickBestCandidate(candidates, q.Title, q.OriginalTitle, q.Year), nil
}

type searchCandidate struct {
	ID    string
	Title string
	Year  int
}

type doubanSearchResponse struct {
	Items []struct {
		TargetID string `json:"target_id"`
		Target   struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Year  string `json:"year"`
		} `json:"target"`
	} `json:"items"`
	Subjects []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Year  string `json:"year"`
	} `json:"subjects"`
}

func (p *Provider) searchSubjects(ctx context.Context, snap providerSnapshot, title string) ([]searchCandidate, error) {
	params := url.Values{}
	params.Set("q", title)
	params.Set("type", "movie")
	weixinURL := snap.baseURL + "/search/weixin?" + params.Encode()

	body, status, err := p.doGet(ctx, snap, weixinURL)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		fallbackParams := url.Values{}
		fallbackParams.Set("q", title)
		body, status, err = p.doGet(ctx, snap, snap.baseURL+"/search/movie?"+fallbackParams.Encode())
		if err != nil {
			return nil, err
		}
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("douban search HTTP %d", status)
	}

	var parsed doubanSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("douban search decode: %w", err)
	}

	out := make([]searchCandidate, 0, len(parsed.Items)+len(parsed.Subjects))
	for _, item := range parsed.Items {
		id := strings.TrimSpace(item.Target.ID)
		if id == "" {
			id = strings.TrimSpace(item.TargetID)
		}
		if id == "" {
			continue
		}
		out = append(out, searchCandidate{
			ID:    id,
			Title: strings.TrimSpace(item.Target.Title),
			Year:  parseYearString(item.Target.Year),
		})
	}
	for _, sub := range parsed.Subjects {
		id := strings.TrimSpace(sub.ID)
		if id == "" {
			continue
		}
		out = append(out, searchCandidate{
			ID:    id,
			Title: strings.TrimSpace(sub.Title),
			Year:  parseYearString(sub.Year),
		})
	}
	return out, nil
}

func pickBestCandidate(candidates []searchCandidate, title, origTitle string, wantYear int) string {
	if len(candidates) == 0 {
		return ""
	}
	normTitle := normalizeTitle(title)
	normOrig := normalizeTitle(origTitle)

	bestID := ""
	bestScore := -1
	for _, c := range candidates {
		score := 0
		normCand := normalizeTitle(c.Title)
		switch {
		case normTitle != "" && normCand == normTitle:
			score += 100
		case normOrig != "" && normCand == normOrig:
			score += 95
		case normTitle != "" && (strings.Contains(normCand, normTitle) || strings.Contains(normTitle, normCand)):
			score += 50
		case normOrig != "" && (strings.Contains(normCand, normOrig) || strings.Contains(normOrig, normCand)):
			score += 45
		default:
			score += 10
		}
		if wantYear > 0 && c.Year > 0 {
			diff := c.Year - wantYear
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
		if score > bestScore {
			bestScore = score
			bestID = c.ID
		}
	}
	return bestID
}

type doubanPerson struct {
	Name   string `json:"name"`
	Avatar struct {
		Normal string `json:"normal"`
		Large  string `json:"large"`
	} `json:"avatar"`
	Avatars struct {
		Large  string `json:"large"`
		Medium string `json:"medium"`
	} `json:"avatars"`
}

func (dp doubanPerson) imageURL() string {
	for _, u := range []string{dp.Avatar.Normal, dp.Avatar.Large, dp.Avatars.Large, dp.Avatars.Medium} {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

type doubanTagList []string

func (tl *doubanTagList) UnmarshalJSON(data []byte) error {
	var strList []string
	if err := json.Unmarshal(data, &strList); err == nil {
		*tl = strList
		return nil
	}
	var objList []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &objList); err == nil {
		out := make([]string, 0, len(objList))
		for _, item := range objList {
			if name := strings.TrimSpace(item.Name); name != "" {
				out = append(out, name)
			}
		}
		*tl = out
		return nil
	}
	return nil
}

type doubanStringList []string

func (sl *doubanStringList) UnmarshalJSON(data []byte) error {
	var list []string
	if err := json.Unmarshal(data, &list); err == nil {
		*sl = list
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		if strings.TrimSpace(single) != "" {
			*sl = []string{single}
		}
		return nil
	}
	return nil
}

type doubanSubjectDetail struct {
	ID            string           `json:"id"`
	Title         string           `json:"title"`
	OriginalTitle string           `json:"original_title"`
	Intro         string           `json:"intro"`
	Summary       string           `json:"summary"`
	Year          string           `json:"year"`
	Pubdate       doubanStringList `json:"pubdate"`
	Rating        struct {
		Value   float64 `json:"value"`
		Average float64 `json:"average"`
	} `json:"rating"`
	Genres    []string       `json:"genres"`
	Countries []string       `json:"countries"`
	Directors []doubanPerson `json:"directors"`
	Actors    []doubanPerson `json:"actors"`
	Pic       struct {
		Large  string `json:"large"`
		Normal string `json:"normal"`
	} `json:"pic"`
	Images struct {
		Large  string `json:"large"`
		Medium string `json:"medium"`
	} `json:"images"`
	CoverURL    string        `json:"cover_url"`
	BackdropURL string        `json:"backdrop_url"`
	Tags        doubanTagList `json:"tags"`
	IMDb        string        `json:"imdb"`
	Photos      []doubanPhoto `json:"photos"`
}

func (d *doubanSubjectDetail) ratingValue() float64 {
	if d.Rating.Value > 0 {
		return d.Rating.Value
	}
	return d.Rating.Average
}

func (d *doubanSubjectDetail) posterURL() string {
	for _, u := range []string{d.Pic.Large, d.Images.Large, d.CoverURL, d.Pic.Normal, d.Images.Medium} {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (d *doubanSubjectDetail) posterThumbURL() string {
	for _, u := range []string{d.Pic.Normal, d.Images.Medium, d.Pic.Large, d.CoverURL} {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (d *doubanSubjectDetail) backdropURL() string {
	if u := strings.TrimSpace(d.BackdropURL); u != "" {
		return u
	}
	for _, ph := range d.Photos {
		if u, _, _ := ph.bestURL(); u != "" {
			return u
		}
	}
	return ""
}

type doubanPhoto struct {
	Image struct {
		Large struct {
			URL    string `json:"url"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		} `json:"large"`
		Normal struct {
			URL    string `json:"url"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		} `json:"normal"`
	} `json:"image"`
	Cover string `json:"cover"`
	Thumb string `json:"thumb"`
}

func (ph doubanPhoto) bestURL() (string, int, int) {
	if u := strings.TrimSpace(ph.Image.Large.URL); u != "" {
		return u, ph.Image.Large.Width, ph.Image.Large.Height
	}
	if u := strings.TrimSpace(ph.Image.Normal.URL); u != "" {
		return u, ph.Image.Normal.Width, ph.Image.Normal.Height
	}
	if u := strings.TrimSpace(ph.Cover); u != "" {
		return u, 0, 0
	}
	return "", 0, 0
}

func (ph doubanPhoto) thumbURL() string {
	for _, u := range []string{ph.Image.Normal.URL, ph.Thumb, ph.Cover, ph.Image.Large.URL} {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

type doubanPhotosResponse struct {
	Photos []doubanPhoto `json:"photos"`
}

func (p *Provider) fetchSubjectDetail(ctx context.Context, snap providerSnapshot, id string, preferTV bool) (*doubanSubjectDetail, error) {
	escapedID := url.PathEscape(id)
	endpoints := []string{snap.baseURL + "/movie/" + escapedID}
	if preferTV {
		endpoints = []string{
			snap.baseURL + "/tv/" + escapedID,
			snap.baseURL + "/movie/" + escapedID,
		}
	}

	var lastStatus int
	for idx, ep := range endpoints {
		body, status, err := p.doGet(ctx, snap, ep)
		if err != nil {
			return nil, err
		}
		lastStatus = status
		if status == http.StatusNotFound && idx < len(endpoints)-1 {
			continue
		}
		if status == http.StatusNotFound {
			return nil, nil
		}
		if status < 200 || status >= 300 {
			return nil, fmt.Errorf("douban subject HTTP %d", status)
		}
		var detail doubanSubjectDetail
		if err := json.Unmarshal(body, &detail); err != nil {
			return nil, fmt.Errorf("douban subject decode: %w", err)
		}
		return &detail, nil
	}
	return nil, fmt.Errorf("douban subject HTTP %d", lastStatus)
}

func (p *Provider) fetchSubjectPhotos(ctx context.Context, snap providerSnapshot, id string, preferTV bool) ([]doubanPhoto, error) {
	escapedID := url.PathEscape(id)
	endpoints := []string{snap.baseURL + "/movie/" + escapedID + "/photos"}
	if preferTV {
		endpoints = []string{
			snap.baseURL + "/tv/" + escapedID + "/photos",
			snap.baseURL + "/movie/" + escapedID + "/photos",
		}
	}

	for idx, ep := range endpoints {
		body, status, err := p.doGet(ctx, snap, ep)
		if err != nil {
			return nil, err
		}
		if status == http.StatusNotFound && idx < len(endpoints)-1 {
			continue
		}
		if status < 200 || status >= 300 {
			return nil, fmt.Errorf("douban photos HTTP %d", status)
		}
		var parsed doubanPhotosResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("douban photos decode: %w", err)
		}
		return parsed.Photos, nil
	}
	return nil, nil
}

func detailToMetadata(d *doubanSubjectDetail, fallbackID string) *plugins.MetadataResult {
	id := strings.TrimSpace(d.ID)
	if id == "" {
		id = fallbackID
	}
	overview := strings.TrimSpace(d.Intro)
	if overview == "" {
		overview = strings.TrimSpace(d.Summary)
	}
	premiereDate := extractPremiereDate(d.Pubdate)
	year := parseYearString(d.Year)
	if year == 0 && premiereDate != "" {
		year = parseYearString(premiereDate)
	}

	people := make([]plugins.PersonCredit, 0, len(d.Directors)+len(d.Actors))
	for _, dir := range d.Directors {
		name := strings.TrimSpace(dir.Name)
		if name == "" {
			continue
		}
		people = append(people, plugins.PersonCredit{
			Name:     name,
			Type:     "Director",
			ImageURL: dir.imageURL(),
		})
	}
	for idx, act := range d.Actors {
		if idx >= maxActors {
			break
		}
		name := strings.TrimSpace(act.Name)
		if name == "" {
			continue
		}
		people = append(people, plugins.PersonCredit{
			Name:     name,
			Type:     "Actor",
			ImageURL: act.imageURL(),
		})
	}

	providerIDs := map[string]string{"Douban": id}
	if imdb := strings.TrimSpace(d.IMDb); imdb != "" {
		providerIDs["Imdb"] = imdb
	}

	tags := dedupeStrings(append(append([]string(nil), d.Tags...), d.Countries...))

	return &plugins.MetadataResult{
		Name:            strings.TrimSpace(d.Title),
		OriginalTitle:   strings.TrimSpace(d.OriginalTitle),
		Overview:        overview,
		Year:            year,
		PremiereDate:    premiereDate,
		CommunityRating: d.ratingValue(),
		Genres:          dedupeStrings(d.Genres),
		Tags:            tags,
		People:          people,
		ProviderIDs:     providerIDs,
		PosterURL:       d.posterURL(),
		BackdropURL:     d.backdropURL(),
	}
}

func (p *Provider) doGet(ctx context.Context, snap providerSnapshot, rawURL string) ([]byte, int, error) {
	finalURL := rawURL
	sameOrigin := isSameOriginNoDowngrade(snap.baseURL, rawURL)
	if sameOrigin && snap.apiKey != "" {
		if u, err := url.Parse(rawURL); err == nil {
			q := u.Query()
			if q.Get("apikey") == "" {
				q.Set("apikey", snap.apiKey)
				u.RawQuery = q.Encode()
				finalURL = u.String()
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, finalURL, nil)
	if err != nil {
		return nil, 0, redactSecretError(err, snap.apiKey, snap.cookie)
	}
	req.Header.Set("User-Agent", snap.userAgent)
	req.Header.Set("Accept", "application/json")
	if sameOrigin {
		if snap.apiKey != "" {
			req.Header.Set("X-Api-Key", snap.apiKey)
		}
		if snap.cookie != "" {
			req.Header.Set("Cookie", snap.cookie)
		}
	}

	resp, err := snap.client.Do(req)
	if err != nil {
		return nil, 0, redactSecretError(err, snap.apiKey, snap.cookie)
	}
	defer resp.Body.Close()

	data, err := readBounded(resp.Body, maxResponseBytes)
	if err != nil {
		return nil, resp.StatusCode, redactSecretError(err, snap.apiKey, snap.cookie)
	}
	return data, resp.StatusCode, nil
}

func isTVQuery(q plugins.MediaQuery) bool {
	return strings.EqualFold(strings.TrimSpace(q.ItemType), "series")
}

func extractPremiereDate(pubdates []string) string {
	for _, raw := range pubdates {
		if m := reDatePrefix.FindStringSubmatch(raw); len(m) > 1 {
			return m[1]
		}
	}
	return ""
}

func parseYearString(raw string) int {
	if m := reYearPrefix.FindStringSubmatch(raw); len(m) > 1 {
		if y, err := strconv.Atoi(m[1]); err == nil {
			return y
		}
	}
	return 0
}

func normalizeTitle(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		trimmed := strings.TrimSpace(item)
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
