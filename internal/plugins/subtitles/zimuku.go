package subtitles

import (
	"context"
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
	zimukuID          = "ambra.builtin.zimuku"
	zimukuTag         = "zmk"
	zimukuDefaultURL  = "https://srtku.com"
	zimukuDefaultPrio = 32
)

var (
	_ plugins.SubtitleProvider      = (*ZimukuProvider)(nil)
	_ plugins.DefaultConfigExporter = (*ZimukuProvider)(nil)

	reZimukuDetailAnchor = regexp.MustCompile(`(?is)<a[^>]+href=["']([^"']*?/detail/([A-Za-z0-9_-]+)\.html)["']([^>]*)>(.*?)</a>`)
	reZimukuSubsAnchor   = regexp.MustCompile(`(?is)<a[^>]+href=["']([^"']*?/subs/[A-Za-z0-9_-]+\.html)["']`)
	reZimukuDldLink      = regexp.MustCompile(`(?is)href=["']([^"']*?/dld/[A-Za-z0-9_-]+\.html)["']`)
	reZimukuDownHref     = regexp.MustCompile(`(?is)<a[^>]+href=["']([^"']*?(?:/download/[^\s"'<>]+|[^\s"'<>]+\.(?:zip|gz|ass|ssa|srt|vtt)(?:\?[^\s"'<>]*)?))["']`)
	reTitleAttr          = regexp.MustCompile(`(?is)\btitle=["']([^"']+)["']`)
)

// ZimukuProvider implements plugins.SubtitleProvider for Zimuku / srtku mirrors.
type ZimukuProvider struct {
	mu           sync.RWMutex
	enabled      bool
	priority     int
	baseURL      string
	cookie       string
	userAgent    string
	customClient bool
	client       *http.Client
}

type zimukuSnapshot struct {
	enabled      bool
	priority     int
	baseURL      string
	cookie       string
	userAgent    string
	customClient bool
	client       *http.Client
}

// NewZimuku constructs a new Zimuku subtitle provider (disabled by default).
func NewZimuku() *ZimukuProvider {
	return &ZimukuProvider{
		enabled:   false,
		priority:  zimukuDefaultPrio,
		baseURL:   zimukuDefaultURL,
		userAgent: defaultBrowserUserAgent,
		client:    newSafeSubtitleClient(defaultHTTPTimeout),
	}
}

func (p *ZimukuProvider) snapshot() zimukuSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return zimukuSnapshot{
		enabled:      p.enabled,
		priority:     p.priority,
		baseURL:      p.baseURL,
		cookie:       p.cookie,
		userAgent:    p.userAgent,
		customClient: p.customClient,
		client:       p.client,
	}
}

// SetHTTPClient overrides the HTTP client (used in unit tests).
func (p *ZimukuProvider) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	p.mu.Lock()
	p.client = wrapSubtitleHTTPClient(c, true)
	p.customClient = true
	p.mu.Unlock()
}

func (p *ZimukuProvider) DefaultConfig() map[string]any {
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
	return out
}

func (p *ZimukuProvider) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          zimukuID,
		Name:        "Zimuku 字幕库",
		Version:     "1.0.0",
		Description: "默认关闭；启用后可从字幕库（支持自定义镜像域名如 srtku.com）在线搜索并下载中文字幕包，自动挑选最佳 ASS/SRT 字幕并转码 UTF-8。",
		Author:      "Ambra Team",
		BuiltIn:     true,
		Enabled:     snap.enabled,
		Priority:    snap.priority,
		Kinds:       []plugins.Kind{plugins.KindSubtitle},
	}
}

func (p *ZimukuProvider) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	nextEnabled := p.enabled
	nextPriority := p.priority
	nextBaseURL := p.baseURL
	nextCookie := p.cookie
	nextUA := p.userAgent

	if v, ok := getBool(cfg, "enabled", "Enabled"); ok {
		nextEnabled = v
	}
	if v, ok := getInt(cfg, "priority", "Priority"); ok {
		nextPriority = v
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
			trimmed = zimukuDefaultURL
		} else {
			var err error
			trimmed, err = validateConfigurableBaseURL("zimuku", v, p.baseURL, p.customClient)
			if err != nil {
				return err
			}
		}
		if baseURLOriginChanged(p.baseURL, trimmed) && !hasNewCookie {
			nextCookie = ""
		}
		nextBaseURL = trimmed
	}

	p.enabled = nextEnabled
	p.priority = nextPriority
	p.baseURL = nextBaseURL
	p.cookie = nextCookie
	p.userAgent = nextUA
	return nil
}

func (p *ZimukuProvider) requestHeaders(snap zimukuSnapshot, targetURL, referer string) map[string]string {
	h := map[string]string{
		"User-Agent": snap.userAgent,
		"Accept":     "text/html,application/xhtml+xml,*/*;q=0.8",
	}
	if isSameOriginNoDowngrade(snap.baseURL, targetURL) {
		if snap.cookie != "" {
			h["Cookie"] = snap.cookie
		}
		if referer != "" && isSameOriginNoDowngrade(referer, targetURL) {
			h["Referer"] = referer
		}
	}
	return h
}

func (p *ZimukuProvider) SearchSubtitles(ctx context.Context, q plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	snap := p.snapshot()
	if !snap.enabled {
		return nil, nil
	}

	keyword := firstNonEmpty(q.Title, q.OriginalTitle)
	if keyword == "" {
		return nil, nil
	}

	searchURL := snap.baseURL + "/search?q=" + url.QueryEscape(keyword)
	body, resp, err := doBoundedGet(ctx, snap.client, searchURL, p.requestHeaders(snap, searchURL, snap.baseURL+"/"), maxAPIResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("zimuku: search request failed: %w", err)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("zimuku: upstream blocked or requires interactive verification (status %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("zimuku: search returned status %d", resp.StatusCode)
	}

	pageHTML := string(body)
	epToken := formatEpisodeQueryToken(q)
	hits := parseZimukuDetailRows(pageHTML, epToken, q.Language)
	if len(hits) == 0 {
		// Follow the first /subs/<id>.html subject page if present (same-origin, no scheme downgrade only).
		if sm := reZimukuSubsAnchor.FindStringSubmatch(pageHTML); len(sm) >= 2 {
			subsURL, relErr := resolveRelativeURL(searchURL, sm[1])
			if relErr == nil && isSameOriginNoDowngrade(snap.baseURL, subsURL) {
				if vErr := ValidateDownloadURL(subsURL, snap.customClient); vErr == nil {
					subBody, subResp, subErr := doBoundedGet(ctx, snap.client, subsURL, p.requestHeaders(snap, subsURL, searchURL), maxAPIResponseBytes)
					if subErr == nil && subResp.StatusCode >= 200 && subResp.StatusCode < 300 {
						hits = parseZimukuDetailRows(string(subBody), epToken, q.Language)
					}
				}
			}
		}
	}

	if len(hits) == 0 && looksLikeVerificationChallenge(pageHTML) {
		return nil, errors.New("zimuku: upstream requires interactive verification")
	}
	return hits, nil
}

func parseZimukuDetailRows(pageHTML, epToken, defaultLang string) []plugins.RemoteSubtitleInfo {
	matches := reZimukuDetailAnchor.FindAllStringSubmatchIndex(pageHTML, 30)
	if len(matches) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(matches))
	out := make([]plugins.RemoteSubtitleInfo, 0, len(matches))
	for _, idx := range matches {
		detailID := pageHTML[idx[4]:idx[5]]
		if detailID == "" || seen[detailID] {
			continue
		}
		attrs := pageHTML[idx[6]:idx[7]]
		inner := pageHTML[idx[8]:idx[9]]

		title := ""
		if tm := reTitleAttr.FindStringSubmatch(attrs); len(tm) >= 2 {
			title = strings.TrimSpace(html.UnescapeString(tm[1]))
		}
		if title == "" {
			title = stripHTMLText(inner)
		}
		if title == "" {
			continue
		}
		seen[detailID] = true

		// Inspect surrounding snippet (~600 chars) for format and language badges.
		winEnd := idx[1] + 600
		if winEnd > len(pageHTML) {
			winEnd = len(pageHTML)
		}
		windowText := pageHTML[idx[0]:winEnd]

		lang := inferChinesePageLanguage(title+" "+windowText, defaultLang)
		fmtExt := inferPageSubtitleFormat(title + " " + stripHTMLText(windowText))
		subID := encodeProviderSubID(zimukuTag, detailID, epToken, lang, fmtExt)

		out = append(out, plugins.RemoteSubtitleInfo{
			ID:                 subID,
			Name:               title,
			ProviderName:       "Zimuku 字幕库",
			Language:           lang,
			ThreeLetterISOLang: ThreeLetterISOLanguage(lang),
			Format:             fmtExt,
		})
	}
	return out
}

func (p *ZimukuProvider) DownloadSubtitle(ctx context.Context, subtitleID string) (*plugins.SubtitleDownloadResult, error) {
	snap := p.snapshot()
	if !snap.enabled {
		return nil, fmt.Errorf("zimuku: provider disabled: %w", sqlite.ErrNotFound)
	}

	rawID, epHint, langHint, fmtHint, ok := decodeProviderSubID(zimukuID, zimukuTag, subtitleID)
	if !ok {
		return nil, fmt.Errorf("zimuku: invalid subtitle id %q: %w", subtitleID, sqlite.ErrNotFound)
	}
	rawID = strings.TrimSuffix(rawID, ".html")
	if !reSafeTokenID.MatchString(rawID) {
		return nil, fmt.Errorf("zimuku: invalid detail id %q: %w", rawID, sqlite.ErrNotFound)
	}

	detailPageURL := snap.baseURL + "/detail/" + rawID + ".html"
	dldURL := snap.baseURL + "/dld/" + rawID + ".html"

	dldBody, dldResp, err := doBoundedGet(ctx, snap.client, dldURL, p.requestHeaders(snap, dldURL, detailPageURL), maxAPIResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("zimuku: fetch dld page failed: %w", err)
	}

	var dlLinks []string
	activeReferer := dldURL
	if dldResp.StatusCode >= 200 && dldResp.StatusCode < 300 {
		dlLinks = extractZimukuDownloadLinks(dldURL, string(dldBody))
	}

	// Fallback: inspect /detail/<id>.html if /dld/<id>.html was 404 or used an alternate /dld/ slug.
	if len(dlLinks) == 0 {
		detBody, detResp, detErr := doBoundedGet(ctx, snap.client, detailPageURL, p.requestHeaders(snap, detailPageURL, snap.baseURL+"/"), maxAPIResponseBytes)
		if detErr == nil && detResp.StatusCode == http.StatusNotFound && dldResp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("zimuku: subtitle %q not found: %w", rawID, sqlite.ErrNotFound)
		}
		if detErr == nil && detResp.StatusCode >= 200 && detResp.StatusCode < 300 {
			detHTML := string(detBody)
			if dm := reZimukuDldLink.FindStringSubmatch(detHTML); len(dm) >= 2 {
				if altDldURL, rErr := resolveRelativeURL(detailPageURL, dm[1]); rErr == nil && altDldURL != dldURL && isSameOriginNoDowngrade(snap.baseURL, altDldURL) {
					if vErr := ValidateDownloadURL(altDldURL, snap.customClient); vErr == nil {
						altBody, altResp, altErr := doBoundedGet(ctx, snap.client, altDldURL, p.requestHeaders(snap, altDldURL, detailPageURL), maxAPIResponseBytes)
						if altErr == nil && altResp.StatusCode >= 200 && altResp.StatusCode < 300 {
							activeReferer = altDldURL
							dlLinks = extractZimukuDownloadLinks(altDldURL, string(altBody))
						}
					}
				}
			}
			if len(dlLinks) == 0 {
				activeReferer = detailPageURL
				dlLinks = extractZimukuDownloadLinks(detailPageURL, detHTML)
			}
		}
	}

	if len(dlLinks) == 0 {
		if dldResp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("zimuku: subtitle %q not found: %w", rawID, sqlite.ErrNotFound)
		}
		if dldResp.StatusCode == http.StatusForbidden || dldResp.StatusCode == http.StatusServiceUnavailable || looksLikeVerificationChallenge(string(dldBody)) {
			return nil, errors.New("zimuku: upstream requires interactive verification")
		}
		return nil, errors.New("zimuku: no download links found on page")
	}

	var lastErr error
	for _, dlURL := range dlLinks {
		if err := ValidateDownloadURL(dlURL, snap.customClient); err != nil {
			lastErr = err
			continue
		}
		rawSub, fileResp, dlErr := doBoundedGet(ctx, snap.client, dlURL, p.requestHeaders(snap, dlURL, activeReferer), maxSubtitleDownloadBytes)
		if dlErr != nil {
			lastErr = dlErr
			continue
		}
		if fileResp.StatusCode < 200 || fileResp.StatusCode >= 300 {
			lastErr = fmt.Errorf("download status %d", fileResp.StatusCode)
			continue
		}
		fnHint := firstNonEmpty(filenameFromResponse(fileResp, dlURL), fmtHint)
		utf8Bytes, format, lang, decErr := ExtractAndDecodeSubtitle(rawSub, fnHint, epHint, firstNonEmpty(langHint, "zh-CN"))
		if decErr != nil {
			lastErr = decErr
			continue
		}
		return &plugins.SubtitleDownloadResult{
			Language: lang,
			Format:   format,
			Content:  utf8Bytes,
		}, nil
	}

	if lastErr != nil {
		return nil, fmt.Errorf("zimuku: download failed: %w", lastErr)
	}
	return nil, errors.New("zimuku: all download links failed")
}

func extractZimukuDownloadLinks(pageURL, pageHTML string) []string {
	matches := reZimukuDownHref.FindAllStringSubmatch(pageHTML, 10)
	var out []string
	seen := make(map[string]bool)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		resolved, err := resolveRelativeURL(pageURL, m[1])
		if err != nil || seen[resolved] {
			continue
		}
		seen[resolved] = true
		out = append(out, resolved)
	}
	return out
}

func inferChinesePageLanguage(snippet, fallback string) string {
	low := strings.ToLower(snippet)
	switch {
	case containsAny(low, "繁体", "繁體", "cht", "big5", "zh-tw") && !containsAny(low, "简体", "简英", "chs"):
		return "zh-TW"
	case containsAny(low, "双语", "雙語", "简体", "简英", "简中", "chs", "zh-cn"):
		return "zh-CN"
	case containsAny(low, "英文", "english") && !containsAny(low, "中", "简", "繁", "双语", "雙語"):
		return "en"
	default:
		return NormalizeSubtitleLanguage(firstNonEmpty(fallback, "zh-CN"))
	}
}

func inferPageSubtitleFormat(snippet string) string {
	low := strings.ToLower(snippet)
	switch {
	case containsAny(low, ".ass", "ass/ssa", "【ass】", "[ass]", " ass "):
		return "ass"
	case containsAny(low, ".ssa", "【ssa】", "[ssa]"):
		return "ssa"
	case containsAny(low, ".vtt", "webvtt"):
		return "vtt"
	case containsAny(low, ".srt", "【srt】", "[srt]", " srt "):
		return "srt"
	default:
		return InferSubtitleFormat(snippet, nil)
	}
}

func looksLikeVerificationChallenge(pageHTML string) bool {
	low := strings.ToLower(pageHTML)
	return containsAny(low,
		"cf-turnstile",
		"cloudflare",
		"g-recaptcha",
		"hcaptcha",
		"安全验证",
		"人机验证",
		"请输入验证码",
		"verify you are human",
	)
}
