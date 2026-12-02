package subtitles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	assrtID          = "ambra.builtin.assrt"
	assrtTag         = "assrt"
	assrtDefaultURL  = "https://api.assrt.net/v1"
	assrtDefaultPrio = 28
)

var (
	_ plugins.SubtitleProvider      = (*AssrtProvider)(nil)
	_ plugins.DefaultConfigExporter = (*AssrtProvider)(nil)
)

// AssrtProvider implements plugins.SubtitleProvider using the Assrt (射手网伪) v1 REST API.
type AssrtProvider struct {
	mu           sync.RWMutex
	enabled      bool
	priority     int
	baseURL      string
	token        string
	userAgent    string
	customClient bool
	client       *http.Client
}

type assrtSnapshot struct {
	enabled      bool
	priority     int
	baseURL      string
	token        string
	userAgent    string
	customClient bool
	client       *http.Client
}

// NewAssrt constructs a new Assrt v1 subtitle provider (disabled by default).
func NewAssrt() *AssrtProvider {
	return &AssrtProvider{
		enabled:   false,
		priority:  assrtDefaultPrio,
		baseURL:   assrtDefaultURL,
		userAgent: defaultBrowserUserAgent,
		client:    newSafeSubtitleClient(defaultHTTPTimeout),
	}
}

func (p *AssrtProvider) snapshot() assrtSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return assrtSnapshot{
		enabled:      p.enabled,
		priority:     p.priority,
		baseURL:      p.baseURL,
		token:        p.token,
		userAgent:    p.userAgent,
		customClient: p.customClient,
		client:       p.client,
	}
}

// SetHTTPClient overrides the HTTP client (used in unit tests).
func (p *AssrtProvider) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	p.mu.Lock()
	p.client = wrapSubtitleHTTPClient(c, true)
	p.customClient = true
	p.mu.Unlock()
}

func (p *AssrtProvider) DefaultConfig() map[string]any {
	snap := p.snapshot()
	out := map[string]any{
		"enabled":    snap.enabled,
		"priority":   snap.priority,
		"base_url":   snap.baseURL,
		"user_agent": snap.userAgent,
	}
	if snap.token != "" {
		out["token"] = snap.token
	}
	return out
}

func (p *AssrtProvider) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          assrtID,
		Name:        "Assrt 射手网(伪)",
		Version:     "1.0.0",
		Description: "默认关闭；启用并填写射手网(伪) API Token 后，支持在线搜索与下载中英双语 ASS/SRT 特效及精校字幕（自动解压归档并转码 UTF-8）。",
		Author:      "Ambra Team",
		BuiltIn:     true,
		Enabled:     snap.enabled,
		Priority:    snap.priority,
		Kinds:       []plugins.Kind{plugins.KindSubtitle},
	}
}

func (p *AssrtProvider) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	nextEnabled := p.enabled
	nextPriority := p.priority
	nextBaseURL := p.baseURL
	nextToken := p.token
	nextUA := p.userAgent

	if v, ok := getBool(cfg, "enabled", "Enabled"); ok {
		nextEnabled = v
	}
	if v, ok := getInt(cfg, "priority", "Priority"); ok {
		nextPriority = v
	}

	hasNewToken := false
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
			trimmed = assrtDefaultURL
		} else {
			var err error
			trimmed, err = validateConfigurableBaseURL("assrt", v, p.baseURL, p.customClient)
			if err != nil {
				return err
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
	p.token = nextToken
	p.userAgent = nextUA
	return nil
}

func (p *AssrtProvider) SearchSubtitles(ctx context.Context, q plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	snap := p.snapshot()
	if !snap.enabled || snap.token == "" {
		return nil, nil
	}

	title := firstNonEmpty(q.Title, q.OriginalTitle)
	if title == "" {
		return nil, nil
	}

	epToken := formatEpisodeQueryToken(q)
	keyword := title
	if epToken != "" && !strings.Contains(strings.ToUpper(keyword), strings.ToUpper(epToken)) {
		keyword = keyword + " " + epToken
	}
	// Assrt v1 rejects search queries shorter than 3 characters.
	if utf8.RuneCountInString(keyword) < 3 {
		if q.Year > 0 {
			keyword = fmt.Sprintf("%s %d", keyword, q.Year)
		} else {
			keyword = keyword + " 字幕"
		}
	}

	params := url.Values{}
	params.Set("token", snap.token)
	params.Set("q", keyword)
	params.Set("cnt", "15")
	params.Set("pos", "0")

	searchURL := snap.baseURL + "/sub/search?" + params.Encode()
	body, resp, err := doBoundedGet(ctx, snap.client, searchURL, map[string]string{
		"Authorization": "Bearer " + snap.token,
		"User-Agent":    snap.userAgent,
		"Accept":        "application/json",
	}, maxAPIResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("assrt: search request failed: %w", redactSecretError(err, snap.token))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("assrt: search returned status %d", resp.StatusCode)
	}

	var parsed struct {
		Status int    `json:"status"`
		Errmsg string `json:"errmsg"`
		Sub    struct {
			Subs []struct {
				ID         int64   `json:"id"`
				NativeName string  `json:"native_name"`
				Videoname  string  `json:"videoname"`
				Subtype    string  `json:"subtype"`
				VoteScore  float64 `json:"vote_score"`
				DownCount  int     `json:"down_count"`
				Lang       struct {
					Desc string `json:"desc"`
				} `json:"lang"`
			} `json:"subs"`
		} `json:"sub"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("assrt: invalid search JSON: %w", redactSecretError(err, snap.token))
	}
	if parsed.Status != 0 {
		return nil, redactSecretError(fmt.Errorf("assrt: api status %d: %s", parsed.Status, parsed.Errmsg), snap.token)
	}

	out := make([]plugins.RemoteSubtitleInfo, 0, len(parsed.Sub.Subs))
	for _, item := range parsed.Sub.Subs {
		if item.ID <= 0 {
			continue
		}
		lang := NormalizeSubtitleLanguage(firstNonEmpty(item.Lang.Desc, q.Language, "zh-CN"))
		fmtExt := InferSubtitleFormat(firstNonEmpty(item.Subtype, item.Videoname, item.NativeName), nil)
		name := firstNonEmpty(item.NativeName, item.Videoname, keyword)
		rating := item.VoteScore
		if rating > 10 {
			rating = rating / 10.0
		}
		subID := encodeProviderSubID(assrtTag, strconv.FormatInt(item.ID, 10), epToken, lang, fmtExt)
		out = append(out, plugins.RemoteSubtitleInfo{
			ID:                 subID,
			Name:               name,
			ProviderName:       "Assrt 射手网(伪)",
			Language:           lang,
			ThreeLetterISOLang: ThreeLetterISOLanguage(lang),
			Format:             fmtExt,
			Comment:            strings.TrimSpace(item.Lang.Desc),
			CommunityRating:    rating,
			DownloadCount:      item.DownCount,
		})
	}
	return out, nil
}

func (p *AssrtProvider) DownloadSubtitle(ctx context.Context, subtitleID string) (*plugins.SubtitleDownloadResult, error) {
	snap := p.snapshot()
	if !snap.enabled || snap.token == "" {
		return nil, fmt.Errorf("assrt: provider disabled or unconfigured: %w", sqlite.ErrNotFound)
	}

	rawID, epHint, langHint, fmtHint, ok := decodeProviderSubID(assrtID, assrtTag, subtitleID)
	if !ok {
		return nil, fmt.Errorf("assrt: invalid subtitle id %q: %w", subtitleID, sqlite.ErrNotFound)
	}
	numericID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || numericID <= 0 {
		return nil, fmt.Errorf("assrt: non-numeric subtitle id %q: %w", rawID, sqlite.ErrNotFound)
	}

	params := url.Values{}
	params.Set("token", snap.token)
	params.Set("id", strconv.FormatInt(numericID, 10))

	detailURL := snap.baseURL + "/sub/detail?" + params.Encode()
	body, resp, err := doBoundedGet(ctx, snap.client, detailURL, map[string]string{
		"Authorization": "Bearer " + snap.token,
		"User-Agent":    snap.userAgent,
		"Accept":        "application/json",
	}, maxAPIResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("assrt: detail request failed: %w", redactSecretError(err, snap.token))
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("assrt: subtitle %d not found: %w", numericID, sqlite.ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("assrt: detail returned status %d", resp.StatusCode)
	}

	var parsed struct {
		Status int    `json:"status"`
		Errmsg string `json:"errmsg"`
		Sub    struct {
			Subs []struct {
				ID         int64  `json:"id"`
				Filename   string `json:"filename"`
				NativeName string `json:"native_name"`
				URL        string `json:"url"`
				Lang       struct {
					Desc string `json:"desc"`
				} `json:"lang"`
				Filelist []struct {
					F   string `json:"f"`
					URL string `json:"url"`
				} `json:"filelist"`
			} `json:"subs"`
		} `json:"sub"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("assrt: invalid detail JSON: %w", redactSecretError(err, snap.token))
	}
	if parsed.Status != 0 {
		return nil, redactSecretError(fmt.Errorf("assrt: detail api status %d: %s", parsed.Status, parsed.Errmsg), snap.token)
	}
	if len(parsed.Sub.Subs) == 0 {
		return nil, fmt.Errorf("assrt: subtitle %d empty detail: %w", numericID, sqlite.ErrNotFound)
	}

	detail := parsed.Sub.Subs[0]
	effectiveLang := firstNonEmpty(detail.Lang.Desc, langHint, "zh-CN")

	// Prefer individual uncompressed subtitle entries in filelist[] when available
	// (avoids downloading RAR/7z packages when Assrt exposes per-file URLs).
	bestURL := ""
	bestName := ""
	bestScore := -1_000_000
	for _, fe := range detail.Filelist {
		u := strings.TrimSpace(fe.URL)
		fn := strings.TrimSpace(fe.F)
		if u == "" || !isSupportedSubtitleFilename(fn) {
			continue
		}
		sc := ScoreSubtitleFilename(fn, epHint, effectiveLang)
		if sc > bestScore {
			bestScore = sc
			bestURL = u
			bestName = fn
		}
	}

	if bestURL == "" {
		bestURL = strings.TrimSpace(detail.URL)
		bestName = firstNonEmpty(detail.Filename, detail.NativeName, fmtHint)
	}
	if bestURL == "" {
		return nil, errors.New("assrt: detail response contains no download URL")
	}

	if err := ValidateDownloadURL(bestURL, snap.customClient); err != nil {
		return nil, fmt.Errorf("assrt: unsafe download url: %w", redactSecretError(err, snap.token))
	}

	rawSub, dlResp, err := doBoundedGet(ctx, snap.client, bestURL, map[string]string{
		"User-Agent": snap.userAgent,
	}, maxSubtitleDownloadBytes)
	if err != nil {
		return nil, fmt.Errorf("assrt: download subtitle failed: %w", redactSecretError(err, snap.token))
	}
	if dlResp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("assrt: subtitle download 404: %w", sqlite.ErrNotFound)
	}
	if dlResp.StatusCode < 200 || dlResp.StatusCode >= 300 {
		return nil, fmt.Errorf("assrt: subtitle download status %d", dlResp.StatusCode)
	}

	fnHint := firstNonEmpty(bestName, filenameFromResponse(dlResp, bestURL), fmtHint)
	utf8Bytes, format, lang, err := ExtractAndDecodeSubtitle(rawSub, fnHint, epHint, effectiveLang)
	if err != nil {
		return nil, fmt.Errorf("assrt: %w", redactSecretError(err, snap.token))
	}
	return &plugins.SubtitleDownloadResult{
		Language: lang,
		Format:   format,
		Content:  utf8Bytes,
	}, nil
}
