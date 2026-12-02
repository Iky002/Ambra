package subtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	subhdID          = "ambra.builtin.subhd"
	subhdTag         = "subhd"
	subhdDefaultURL  = "https://subhd.tv"
	subhdDefaultPrio = 35
)

var (
	_ plugins.SubtitleProvider      = (*SubHDProvider)(nil)
	_ plugins.DefaultConfigExporter = (*SubHDProvider)(nil)

	reSubHDCardAnchor = regexp.MustCompile(`(?is)<a[^>]+href=["'](?:https?://[^/"']+)?/a/([A-Za-z0-9_-]+)(?:\.html)?["']([^>]*)>(.*?)</a>`)
	reSubHDDirectDown = regexp.MustCompile(`(?is)href=["']([^"']*?(?:/down/[^\s"'<>]+|/download/[^\s"'<>]+|[^\s"'<>]+\.(?:zip|gz|ass|ssa|srt|vtt)(?:\?[^\s"'<>]*)?))["']`)
	reSubHDDToken     = regexp.MustCompile(`(?is)(?:data-dtoken|dtoken)\s*[:=]\s*["']([A-Za-z0-9_.-]+)["']`)
)

// SubHDProvider implements plugins.SubtitleProvider for SubHD and compatible JSON/HTML mirrors.
type SubHDProvider struct {
	mu           sync.RWMutex
	enabled      bool
	priority     int
	baseURL      string
	cookie       string
	token        string
	userAgent    string
	customClient bool
	client       *http.Client
}

type subhdSnapshot struct {
	enabled      bool
	priority     int
	baseURL      string
	cookie       string
	token        string
	userAgent    string
	customClient bool
	client       *http.Client
}

// NewSubHD constructs a new SubHD subtitle provider (disabled by default).
func NewSubHD() *SubHDProvider {
	return &SubHDProvider{
		enabled:   false,
		priority:  subhdDefaultPrio,
		baseURL:   subhdDefaultURL,
		userAgent: defaultBrowserUserAgent,
		client:    newSafeSubtitleClient(defaultHTTPTimeout),
	}
}

func (p *SubHDProvider) snapshot() subhdSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return subhdSnapshot{
		enabled:      p.enabled,
		priority:     p.priority,
		baseURL:      p.baseURL,
		cookie:       p.cookie,
		token:        p.token,
		userAgent:    p.userAgent,
		customClient: p.customClient,
		client:       p.client,
	}
}

// SetHTTPClient overrides the HTTP client (used in unit tests).
func (p *SubHDProvider) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	p.mu.Lock()
	p.client = wrapSubtitleHTTPClient(c, true)
	p.customClient = true
	p.mu.Unlock()
}

func (p *SubHDProvider) DefaultConfig() map[string]any {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := map[string]any{
		"enabled":    p.enabled,
		"priority":   p.priority,
		"base_url":   p.baseURL,
		"user_agent": p.userAgent,
	}
	if p.cookie != "" {
		out["cookie"] = p.cookie
	}
	if p.token != "" {
		out["token"] = p.token
	}
	return out
}

func (p *SubHDProvider) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          subhdID,
		Name:        "SubHD 字幕站",
		Version:     "1.0.0",
		Description: "默认关闭；启用后可从 SubHD（支持自定义镜像域名与可选 Cookie/Token）在线搜索并下载影视字幕，自动解压 ZIP/GZ 并转码 UTF-8。",
		Author:      "Ambra Team",
		BuiltIn:     true,
		Enabled:     snap.enabled,
		Priority:    snap.priority,
		Kinds:       []plugins.Kind{plugins.KindSubtitle},
	}
}

func (p *SubHDProvider) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	nextEnabled := p.enabled
	nextPriority := p.priority
	nextBaseURL := p.baseURL
	nextCookie := p.cookie
	nextToken := p.token
	nextUA := p.userAgent

	if v, ok := getBool(cfg, "enabled", "Enabled"); ok {
		nextEnabled = v
	}
	if v, ok := getInt(cfg, "priority", "Priority"); ok {
		nextPriority = v
	}

	hasNewCookie := false
	hasNewToken := false
	if v, ok := getString(cfg, "cookie", "Cookie"); ok {
		hasNewCookie = true
		nextCookie = strings.TrimSpace(v)
	}
	if v, ok := getString(cfg, "token", "Token", "api_key", "ApiKey"); ok {
		hasNewToken = true
		nextToken = strings.TrimSpace(v)
	}
	if v, ok := getString(cfg, "user_agent", "UserAgent"); ok && strings.TrimSpace(v) != "" {
		nextUA = strings.TrimSpace(v)
	}
	if v, ok := getString(cfg, "base_url", "BaseURL", "BaseUrl"); ok {
		var trimmed string
		if strings.TrimSpace(v) == "" {
			trimmed = subhdDefaultURL
		} else {
			var err error
			trimmed, err = validateConfigurableBaseURL("subhd", v, p.baseURL, p.customClient)
			if err != nil {
				return err
			}
		}
		if baseURLOriginChanged(p.baseURL, trimmed) {
			if !hasNewCookie {
				nextCookie = ""
			}
			if !hasNewToken {
				nextToken = ""
			}
		}
		nextBaseURL = trimmed
	}

	p.enabled = nextEnabled
	p.priority = nextPriority
	p.baseURL = nextBaseURL
	p.cookie = nextCookie
	p.token = nextToken
	p.userAgent = nextUA
	return nil
}

func (p *SubHDProvider) requestHeaders(snap subhdSnapshot, targetURL, referer string) map[string]string {
	h := map[string]string{
		"User-Agent": snap.userAgent,
		"Accept":     "text/html,application/json;q=0.9,*/*;q=0.8",
	}
	if isSameOriginNoDowngrade(snap.baseURL, targetURL) {
		if snap.cookie != "" {
			h["Cookie"] = snap.cookie
		}
		if snap.token != "" {
			h["Authorization"] = "Bearer " + snap.token
		}
		if referer != "" && isSameOriginNoDowngrade(referer, targetURL) {
			h["Referer"] = referer
		}
	}
	return h
}

func (p *SubHDProvider) SearchSubtitles(ctx context.Context, q plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	snap := p.snapshot()
	if !snap.enabled {
		return nil, nil
	}

	keyword := firstNonEmpty(q.Title, q.OriginalTitle)
	if keyword == "" {
		return nil, nil
	}

	searchURL := snap.baseURL + "/search/" + url.PathEscape(keyword)
	body, resp, err := doBoundedGet(ctx, snap.client, searchURL, p.requestHeaders(snap, searchURL, snap.baseURL+"/"), maxAPIResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("subhd: search request failed: %w", err)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("subhd: upstream blocked or requires interactive verification (status %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("subhd: search returned status %d", resp.StatusCode)
	}

	epToken := formatEpisodeQueryToken(q)
	trimmed := bytes.TrimSpace(body)
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json") ||
		bytes.HasPrefix(trimmed, []byte("{")) || bytes.HasPrefix(trimmed, []byte("[")) {
		hits, jsonErr := parseSubHDJSONSearch(trimmed, epToken, q.Language)
		if jsonErr == nil {
			return hits, nil
		}
	}

	pageHTML := string(body)
	hits := parseSubHDHTMLSearch(pageHTML, epToken, q.Language)
	if len(hits) == 0 && looksLikeVerificationChallenge(pageHTML) {
		return nil, errors.New("subhd: upstream requires interactive verification")
	}
	return hits, nil
}

type subhdJSONItem struct {
	ID        string  `json:"id"`
	SubID     string  `json:"sub_id"`
	Title     string  `json:"title"`
	Name      string  `json:"name"`
	Format    string  `json:"format"`
	Subtype   string  `json:"subtype"`
	Language  string  `json:"language"`
	Lang      string  `json:"lang"`
	Author    string  `json:"author"`
	Rating    float64 `json:"rating"`
	Downloads int     `json:"downloads"`
}

func parseSubHDJSONSearch(raw []byte, epToken, defaultLang string) ([]plugins.RemoteSubtitleInfo, error) {
	var items []subhdJSONItem
	if bytes.HasPrefix(raw, []byte("[")) {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
	} else {
		var env struct {
			Subtitles []subhdJSONItem `json:"subtitles"`
			Data      []subhdJSONItem `json:"data"`
			Results   []subhdJSONItem `json:"results"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		switch {
		case len(env.Subtitles) > 0:
			items = env.Subtitles
		case len(env.Data) > 0:
			items = env.Data
		default:
			items = env.Results
		}
	}

	out := make([]plugins.RemoteSubtitleInfo, 0, len(items))
	for _, it := range items {
		sid := firstNonEmpty(it.ID, it.SubID)
		if !reSafeTokenID.MatchString(sid) {
			continue
		}
		name := firstNonEmpty(it.Title, it.Name, sid)
		lang := NormalizeSubtitleLanguage(firstNonEmpty(it.Language, it.Lang, defaultLang, "zh-CN"))
		fmtExt := InferSubtitleFormat(firstNonEmpty(it.Format, it.Subtype, name), nil)
		subID := encodeProviderSubID(subhdTag, sid, epToken, lang, fmtExt)
		out = append(out, plugins.RemoteSubtitleInfo{
			ID:                 subID,
			Name:               name,
			ProviderName:       "SubHD 字幕站",
			Language:           lang,
			ThreeLetterISOLang: ThreeLetterISOLanguage(lang),
			Format:             fmtExt,
			Author:             strings.TrimSpace(it.Author),
			CommunityRating:    it.Rating,
			DownloadCount:      it.Downloads,
		})
	}
	return out, nil
}

func parseSubHDHTMLSearch(pageHTML, epToken, defaultLang string) []plugins.RemoteSubtitleInfo {
	matches := reSubHDCardAnchor.FindAllStringSubmatchIndex(pageHTML, 40)
	if len(matches) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(matches))
	out := make([]plugins.RemoteSubtitleInfo, 0, len(matches))
	for _, idx := range matches {
		subID := pageHTML[idx[2]:idx[3]]
		if !reSafeTokenID.MatchString(subID) || seen[subID] {
			continue
		}
		attrs := pageHTML[idx[4]:idx[5]]
		inner := pageHTML[idx[6]:idx[7]]

		title := ""
		if tm := reTitleAttr.FindStringSubmatch(attrs); len(tm) >= 2 {
			title = strings.TrimSpace(html.UnescapeString(tm[1]))
		}
		if title == "" {
			title = stripHTMLText(inner)
		}
		if title == "" || title == "详情" || title == "下载" || strings.EqualFold(title, "download") {
			continue
		}
		seen[subID] = true

		winEnd := idx[1] + 600
		if winEnd > len(pageHTML) {
			winEnd = len(pageHTML)
		}
		windowText := pageHTML[idx[0]:winEnd]

		lang := inferChinesePageLanguage(title+" "+windowText, defaultLang)
		fmtExt := inferPageSubtitleFormat(title + " " + stripHTMLText(windowText))
		encodedID := encodeProviderSubID(subhdTag, subID, epToken, lang, fmtExt)

		out = append(out, plugins.RemoteSubtitleInfo{
			ID:                 encodedID,
			Name:               title,
			ProviderName:       "SubHD 字幕站",
			Language:           lang,
			ThreeLetterISOLang: ThreeLetterISOLanguage(lang),
			Format:             fmtExt,
		})
	}
	return out
}

func (p *SubHDProvider) DownloadSubtitle(ctx context.Context, subtitleID string) (*plugins.SubtitleDownloadResult, error) {
	snap := p.snapshot()
	if !snap.enabled {
		return nil, fmt.Errorf("subhd: provider disabled: %w", sqlite.ErrNotFound)
	}

	rawID, epHint, langHint, fmtHint, ok := decodeProviderSubID(subhdID, subhdTag, subtitleID)
	if !ok || !reSafeTokenID.MatchString(rawID) {
		return nil, fmt.Errorf("subhd: invalid subtitle id %q: %w", subtitleID, sqlite.ErrNotFound)
	}

	detailURL := snap.baseURL + "/a/" + rawID
	body, resp, err := doBoundedGet(ctx, snap.client, detailURL, p.requestHeaders(snap, detailURL, snap.baseURL+"/"), maxAPIResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("subhd: detail request failed: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("subhd: subtitle %q not found: %w", rawID, sqlite.ErrNotFound)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable {
		return nil, errors.New("subhd: upstream requires interactive verification or denied download")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("subhd: detail returned status %d", resp.StatusCode)
	}

	dlURL, err := p.resolveSubHDDownloadURL(ctx, snap, detailURL, rawID, body, resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}

	if err := ValidateDownloadURL(dlURL, snap.customClient); err != nil {
		return nil, fmt.Errorf("subhd: unsafe download url: %w", err)
	}

	rawSub, dlResp, err := doBoundedGet(ctx, snap.client, dlURL, p.requestHeaders(snap, dlURL, detailURL), maxSubtitleDownloadBytes)
	if err != nil {
		return nil, fmt.Errorf("subhd: download subtitle failed: %w", err)
	}
	if dlResp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("subhd: subtitle file not found: %w", sqlite.ErrNotFound)
	}
	if dlResp.StatusCode < 200 || dlResp.StatusCode >= 300 {
		return nil, fmt.Errorf("subhd: subtitle download status %d", dlResp.StatusCode)
	}

	fnHint := firstNonEmpty(filenameFromResponse(dlResp, dlURL), fmtHint)
	utf8Bytes, format, lang, err := ExtractAndDecodeSubtitle(rawSub, fnHint, epHint, firstNonEmpty(langHint, "zh-CN"))
	if err != nil {
		return nil, fmt.Errorf("subhd: %w", err)
	}
	return &plugins.SubtitleDownloadResult{
		Language: lang,
		Format:   format,
		Content:  utf8Bytes,
	}, nil
}

func (p *SubHDProvider) resolveSubHDDownloadURL(ctx context.Context, snap subhdSnapshot, detailURL, subID string, body []byte, contentType string) (string, error) {
	trimmed := bytes.TrimSpace(body)
	if strings.Contains(strings.ToLower(contentType), "json") || bytes.HasPrefix(trimmed, []byte("{")) {
		var j struct {
			Success     *bool  `json:"success"`
			Pass        *bool  `json:"pass"`
			URL         string `json:"url"`
			DownloadURL string `json:"download_url"`
			Data        struct {
				URL         string `json:"url"`
				DownloadURL string `json:"download_url"`
			} `json:"data"`
		}
		if err := json.Unmarshal(trimmed, &j); err == nil {
			if (j.Pass != nil && !*j.Pass) || (j.Success != nil && !*j.Success) {
				return "", errors.New("subhd: upstream requires interactive verification or denied download")
			}
			u := firstNonEmpty(j.URL, j.DownloadURL, j.Data.URL, j.Data.DownloadURL)
			if u != "" {
				return resolveRelativeURL(detailURL, u)
			}
		}
	}

	pageHTML := string(body)
	if dm := reSubHDDirectDown.FindStringSubmatch(pageHTML); len(dm) >= 2 {
		if resolved, err := resolveRelativeURL(detailURL, dm[1]); err == nil {
			return resolved, nil
		}
	}

	tm := reSubHDDToken.FindStringSubmatch(pageHTML)
	if len(tm) < 2 {
		if looksLikeVerificationChallenge(pageHTML) {
			return "", errors.New("subhd: upstream requires interactive verification or denied download")
		}
		return "", errors.New("subhd: unable to locate download link or dtoken")
	}

	payload, _ := json.Marshal(map[string]string{
		"sub_id": subID,
		"dtoken": tm[1],
	})
	ajaxURL := snap.baseURL + "/ajax/down_ajax"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ajaxURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	for k, v := range p.requestHeaders(snap, ajaxURL, detailURL) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	ajaxResp, err := snap.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("subhd: down_ajax request failed: %w", err)
	}
	defer ajaxResp.Body.Close()

	ajaxBody, readErr := readBounded(ajaxResp.Body, maxAPIResponseBytes)
	if readErr != nil {
		return "", fmt.Errorf("subhd: read down_ajax response: %w", readErr)
	}
	if ajaxResp.StatusCode < 200 || ajaxResp.StatusCode >= 300 {
		return "", fmt.Errorf("subhd: down_ajax returned status %d", ajaxResp.StatusCode)
	}

	var parsed struct {
		Success *bool  `json:"success"`
		Pass    *bool  `json:"pass"`
		URL     string `json:"url"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(ajaxBody, &parsed); err != nil {
		return "", fmt.Errorf("subhd: invalid down_ajax JSON: %w", err)
	}
	if (parsed.Pass != nil && !*parsed.Pass) || (parsed.Success != nil && !*parsed.Success) || strings.TrimSpace(parsed.URL) == "" {
		return "", errors.New("subhd: upstream requires interactive verification or denied download")
	}
	return resolveRelativeURL(detailURL, parsed.URL)
}
