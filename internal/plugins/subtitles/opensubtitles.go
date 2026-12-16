package subtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	openSubtitlesID          = "ambra.builtin.opensubtitles"
	openSubtitlesTag         = "os"
	openSubtitlesDefaultURL  = "https://api.opensubtitles.com/api/v1"
	openSubtitlesDefaultUA   = "Ambra v1.0"
	openSubtitlesDefaultPrio = 25
	openSubtitlesTokenTTL    = 12 * time.Hour
)

var (
	errOSUnauthorized                                = errors.New("opensubtitles unauthorized")
	_                 plugins.SubtitleProvider       = (*OpenSubtitlesProvider)(nil)
	_                 plugins.DefaultConfigExporter  = (*OpenSubtitlesProvider)(nil)
)

// OpenSubtitlesProvider implements plugins.SubtitleProvider using OpenSubtitles REST API v1.
type OpenSubtitlesProvider struct {
	mu           sync.RWMutex
	enabled      bool
	priority     int
	baseURL      string
	apiKey       string
	username     string
	password     string
	userAgent    string
	jwtToken     string
	jwtExpiry    time.Time
	authEpoch    uint64
	customClient bool
	client       *http.Client

	loginMu sync.Mutex
}

type openSubtitlesSnapshot struct {
	enabled      bool
	priority     int
	baseURL      string
	apiKey       string
	username     string
	password     string
	userAgent    string
	authEpoch    uint64
	customClient bool
	client       *http.Client
}

// NewOpenSubtitles constructs a new OpenSubtitles REST API v1 provider (disabled by default).
func NewOpenSubtitles() *OpenSubtitlesProvider {
	return &OpenSubtitlesProvider{
		enabled:   false,
		priority:  openSubtitlesDefaultPrio,
		baseURL:   openSubtitlesDefaultURL,
		userAgent: openSubtitlesDefaultUA,
		client:    newSafeSubtitleClient(defaultHTTPTimeout),
	}
}

func (p *OpenSubtitlesProvider) snapshot() openSubtitlesSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return openSubtitlesSnapshot{
		enabled:      p.enabled,
		priority:     p.priority,
		baseURL:      p.baseURL,
		apiKey:       p.apiKey,
		username:     p.username,
		password:     p.password,
		userAgent:    p.userAgent,
		authEpoch:    p.authEpoch,
		customClient: p.customClient,
		client:       p.client,
	}
}

// SetHTTPClient overrides the HTTP client (used in unit tests).
func (p *OpenSubtitlesProvider) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	p.mu.Lock()
	p.client = wrapSubtitleHTTPClient(c, true)
	p.customClient = true
	p.mu.Unlock()
}

func (p *OpenSubtitlesProvider) DefaultConfig() map[string]any {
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
	if p.username != "" {
		out["username"] = p.username
	}
	if p.password != "" {
		out["password"] = p.password
	}
	return out
}

func (p *OpenSubtitlesProvider) Manifest() plugins.Manifest {
	snap := p.snapshot()
	return plugins.Manifest{
		ID:          openSubtitlesID,
		Name:        "OpenSubtitles",
		Version:     "1.0.0",
		Description: "默认关闭；启用并填写 OpenSubtitles REST API v1 Key（可选填写账号密码提升下载配额）后，支持按片名、IMDb/TMDB ID 与文件 Hash 在线搜索下载多语言字幕。",
		Author:      "Ambra Team",
		BuiltIn:     true,
		Enabled:     snap.enabled,
		Priority:    snap.priority,
		Kinds:       []plugins.Kind{plugins.KindSubtitle},
	}
}

func (p *OpenSubtitlesProvider) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	nextEnabled := p.enabled
	nextPriority := p.priority
	nextBaseURL := p.baseURL
	nextAPIKey := p.apiKey
	nextUsername := p.username
	nextPassword := p.password
	nextUA := p.userAgent

	if v, ok := getBool(cfg, "enabled", "Enabled"); ok {
		nextEnabled = v
	}
	if v, ok := getInt(cfg, "priority", "Priority"); ok {
		nextPriority = v
	}

	authChanged := false
	hasNewKey := false
	hasNewPassword := false

	if v, ok := getString(cfg, "api_key", "ApiKey", "token", "Token"); ok {
		hasNewKey = true
		trimmed := strings.TrimSpace(v)
		if trimmed != nextAPIKey {
			nextAPIKey = trimmed
			authChanged = true
		}
	}
	if v, ok := getString(cfg, "username", "Username"); ok {
		trimmed := strings.TrimSpace(v)
		if trimmed != nextUsername {
			nextUsername = trimmed
			authChanged = true
		}
	}
	if v, ok := getString(cfg, "password", "Password"); ok {
		hasNewPassword = true
		trimmed := strings.TrimSpace(v)
		if trimmed != nextPassword {
			nextPassword = trimmed
			authChanged = true
		}
	}
	if v, ok := getString(cfg, "user_agent", "UserAgent"); ok && strings.TrimSpace(v) != "" {
		nextUA = strings.TrimSpace(v)
	}
	if v, ok := getString(cfg, "base_url", "BaseURL", "BaseUrl"); ok {
		var trimmed string
		if strings.TrimSpace(v) == "" {
			trimmed = openSubtitlesDefaultURL
		} else {
			var err error
			trimmed, err = validateConfigurableBaseURL("opensubtitles", v, p.baseURL, p.customClient)
			if err != nil {
				return err
			}
		}
		if baseURLOriginChanged(p.baseURL, trimmed) {
			if !hasNewKey {
				if nextAPIKey != "" {
					authChanged = true
				}
				nextAPIKey = ""
			}
			if !hasNewPassword {
				if nextPassword != "" {
					authChanged = true
				}
				nextPassword = ""
			}
		}
		if trimmed != p.baseURL {
			nextBaseURL = trimmed
			authChanged = true
		}
	}

	p.enabled = nextEnabled
	p.priority = nextPriority
	p.baseURL = nextBaseURL
	p.apiKey = nextAPIKey
	p.username = nextUsername
	p.password = nextPassword
	p.userAgent = nextUA
	if authChanged {
		p.jwtToken = ""
		p.jwtExpiry = time.Time{}
		p.authEpoch++
	}
	return nil
}

func (p *OpenSubtitlesProvider) SearchSubtitles(ctx context.Context, q plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	snap := p.snapshot()
	if !snap.enabled || snap.apiKey == "" {
		return nil, nil
	}

	params := url.Values{}
	if langCode := OpenSubtitlesLanguageCode(q.Language); langCode != "" {
		params.Set("languages", langCode)
	}

	isEpisode := strings.EqualFold(q.ItemType, "Episode") || q.SeasonNumber > 0 || q.EpisodeNumber > 0
	if isEpisode {
		if parentIMDbRaw := lookupProviderID(q.ProviderIDs, "parent_imdb", "series_imdb", "parent_imdb_id"); parentIMDbRaw != "" {
			if num := parseIMDbNumeric(parentIMDbRaw); num > 0 {
				params.Set("parent_imdb_id", strconv.Itoa(num))
			}
		} else if imdbRaw := lookupProviderID(q.ProviderIDs, "imdb", "imdb_id"); imdbRaw != "" {
			if num := parseIMDbNumeric(imdbRaw); num > 0 {
				params.Set("parent_imdb_id", strconv.Itoa(num))
			}
		}
	} else if imdbRaw := lookupProviderID(q.ProviderIDs, "imdb", "imdb_id"); imdbRaw != "" {
		if num := parseIMDbNumeric(imdbRaw); num > 0 {
			params.Set("imdb_id", strconv.Itoa(num))
		}
	}

	if isEpisode {
		if parentTMDB := parsePositiveInt(lookupProviderID(q.ProviderIDs, "parent_tmdb", "series_tmdb", "parent_tmdb_id")); parentTMDB > 0 {
			params.Set("parent_tmdb_id", strconv.Itoa(parentTMDB))
		} else if tmdbNum := parsePositiveInt(lookupProviderID(q.ProviderIDs, "tmdb", "tmdb_id")); tmdbNum > 0 {
			params.Set("tmdb_id", strconv.Itoa(tmdbNum))
		}
		if q.SeasonNumber > 0 {
			params.Set("season_number", strconv.Itoa(q.SeasonNumber))
		}
		if q.EpisodeNumber > 0 {
			params.Set("episode_number", strconv.Itoa(q.EpisodeNumber))
		}
	} else if tmdbNum := parsePositiveInt(lookupProviderID(q.ProviderIDs, "tmdb", "tmdb_id")); tmdbNum > 0 {
		params.Set("tmdb_id", strconv.Itoa(tmdbNum))
	}

	if title := firstNonEmpty(q.Title, q.OriginalTitle); title != "" {
		params.Set("query", title)
	}
	if q.Year > 0 {
		params.Set("year", strconv.Itoa(q.Year))
	}
	if hash, _, ok := ComputeOpenSubtitlesHash(q.MediaPath); ok {
		params.Set("moviehash", hash)
	}

	if len(params) == 0 || (params.Get("query") == "" && params.Get("imdb_id") == "" && params.Get("parent_imdb_id") == "" && params.Get("tmdb_id") == "" && params.Get("parent_tmdb_id") == "" && params.Get("moviehash") == "") {
		return nil, nil
	}

	searchURL := snap.baseURL + "/subtitles?" + params.Encode()
	body, resp, err := doBoundedGet(ctx, snap.client, searchURL, map[string]string{
		"Api-Key":    snap.apiKey,
		"User-Agent": snap.userAgent,
		"Accept":     "application/json",
	}, maxAPIResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("opensubtitles: search request failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("opensubtitles: search returned status %d", resp.StatusCode)
	}

	var parsed struct {
		Data []struct {
			Attributes struct {
				Language       string  `json:"language"`
				DownloadCount  int     `json:"download_count"`
				NewDownloadCnt int     `json:"new_download_count"`
				Ratings        float64 `json:"ratings"`
				Release        string  `json:"release"`
				Comments       string  `json:"comments"`
				MoviehashMatch bool    `json:"moviehash_match"`
				Uploader       struct {
					Name string `json:"name"`
				} `json:"uploader"`
				FeatureDetails struct {
					Title     string `json:"title"`
					MovieName string `json:"movie_name"`
				} `json:"feature_details"`
				Files []struct {
					FileID   int64  `json:"file_id"`
					FileName string `json:"file_name"`
				} `json:"files"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("opensubtitles: invalid search JSON: %w", err)
	}

	epToken := formatEpisodeQueryToken(q)
	out := make([]plugins.RemoteSubtitleInfo, 0, len(parsed.Data))
	for _, entry := range parsed.Data {
		attr := entry.Attributes
		lang := NormalizeSubtitleLanguage(firstNonEmpty(attr.Language, q.Language))
		dlCount := attr.DownloadCount
		if attr.NewDownloadCnt > dlCount {
			dlCount = attr.NewDownloadCnt
		}
		for _, f := range attr.Files {
			if f.FileID <= 0 {
				continue
			}
			fmtExt := InferSubtitleFormat(f.FileName, nil)
			name := firstNonEmpty(f.FileName, attr.Release, attr.FeatureDetails.Title, attr.FeatureDetails.MovieName, q.Title)
			subID := encodeProviderSubID(openSubtitlesTag, strconv.FormatInt(f.FileID, 10), epToken, lang, fmtExt)
			out = append(out, plugins.RemoteSubtitleInfo{
				ID:                 subID,
				Name:               name,
				ProviderName:       "OpenSubtitles",
				Language:           lang,
				ThreeLetterISOLang: ThreeLetterISOLanguage(lang),
				Format:             fmtExt,
				Comment:            strings.TrimSpace(attr.Comments),
				Author:             strings.TrimSpace(attr.Uploader.Name),
				CommunityRating:    attr.Ratings,
				DownloadCount:      dlCount,
				IsHashMatch:        attr.MoviehashMatch,
			})
		}
	}
	return out, nil
}

func (p *OpenSubtitlesProvider) DownloadSubtitle(ctx context.Context, subtitleID string) (*plugins.SubtitleDownloadResult, error) {
	snap := p.snapshot()
	if !snap.enabled || snap.apiKey == "" {
		return nil, fmt.Errorf("opensubtitles: provider disabled or unconfigured: %w", sqlite.ErrNotFound)
	}

	rawID, epHint, langHint, fmtHint, ok := decodeProviderSubID(openSubtitlesID, openSubtitlesTag, subtitleID)
	if !ok {
		return nil, fmt.Errorf("opensubtitles: invalid subtitle id %q: %w", subtitleID, sqlite.ErrNotFound)
	}
	fileID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || fileID <= 0 {
		return nil, fmt.Errorf("opensubtitles: non-numeric file_id %q: %w", rawID, sqlite.ErrNotFound)
	}

	var jwt string
	if snap.username != "" && snap.password != "" {
		jwt, err = p.ensureJWT(ctx, snap, false)
		if err != nil {
			return nil, err
		}
	}

	dlLink, dlFileName, err := p.requestDownloadLink(ctx, snap, fileID, jwt)
	if errors.Is(err, errOSUnauthorized) && snap.username != "" && snap.password != "" {
		jwt, err = p.ensureJWT(ctx, snap, true)
		if err != nil {
			return nil, err
		}
		dlLink, dlFileName, err = p.requestDownloadLink(ctx, snap, fileID, jwt)
	}
	if err != nil {
		return nil, err
	}

	if err := ValidateDownloadURL(dlLink, snap.customClient); err != nil {
		return nil, fmt.Errorf("opensubtitles: unsafe download link: %w", err)
	}

	rawSub, resp, err := doBoundedGet(ctx, snap.client, dlLink, map[string]string{
		"User-Agent": snap.userAgent,
	}, maxSubtitleDownloadBytes)
	if err != nil {
		return nil, fmt.Errorf("opensubtitles: download subtitle file: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("opensubtitles: subtitle file not found: %w", sqlite.ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("opensubtitles: subtitle file returned status %d", resp.StatusCode)
	}

	fnHint := firstNonEmpty(dlFileName, filenameFromResponse(resp, dlLink), fmtHint)
	utf8Bytes, format, lang, err := ExtractAndDecodeSubtitle(rawSub, fnHint, epHint, langHint)
	if err != nil {
		return nil, fmt.Errorf("opensubtitles: %w", err)
	}
	return &plugins.SubtitleDownloadResult{
		Language: lang,
		Format:   format,
		Content:  utf8Bytes,
	}, nil
}

func (p *OpenSubtitlesProvider) ensureJWT(ctx context.Context, snap openSubtitlesSnapshot, forceRefresh bool) (string, error) {
	if !forceRefresh {
		p.mu.RLock()
		tok, exp, epoch := p.jwtToken, p.jwtExpiry, p.authEpoch
		p.mu.RUnlock()
		if epoch == snap.authEpoch && tok != "" && time.Now().Before(exp) {
			return tok, nil
		}
	}

	p.loginMu.Lock()
	defer p.loginMu.Unlock()

	if !forceRefresh {
		p.mu.RLock()
		tok, exp, epoch := p.jwtToken, p.jwtExpiry, p.authEpoch
		p.mu.RUnlock()
		if epoch == snap.authEpoch && tok != "" && time.Now().Before(exp) {
			return tok, nil
		}
	}

	payload, _ := json.Marshal(map[string]string{
		"username": snap.username,
		"password": snap.password,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/login", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Api-Key", snap.apiKey)
	req.Header.Set("User-Agent", snap.userAgent)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := snap.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("opensubtitles: login failed: %w", err)
	}
	defer resp.Body.Close()

	body, readErr := readBounded(resp.Body, maxAPIResponseBytes)
	if readErr != nil {
		return "", fmt.Errorf("opensubtitles: read login response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("opensubtitles: login returned status %d", resp.StatusCode)
	}

	var loginResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &loginResp); err != nil || strings.TrimSpace(loginResp.Token) == "" {
		return "", errors.New("opensubtitles: login response missing token")
	}
	tok := strings.TrimSpace(loginResp.Token)

	p.mu.Lock()
	if p.authEpoch == snap.authEpoch {
		p.jwtToken = tok
		p.jwtExpiry = time.Now().Add(openSubtitlesTokenTTL)
	}
	p.mu.Unlock()
	return tok, nil
}

func (p *OpenSubtitlesProvider) requestDownloadLink(ctx context.Context, snap openSubtitlesSnapshot, fileID int64, jwt string) (link, fileName string, err error) {
	payload, _ := json.Marshal(map[string]any{
		"file_id": fileID,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.baseURL+"/download", bytes.NewReader(payload))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Api-Key", snap.apiKey)
	req.Header.Set("User-Agent", snap.userAgent)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}

	resp, err := snap.client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("opensubtitles: download endpoint failed: %w", err)
	}
	defer resp.Body.Close()

	body, readErr := readBounded(resp.Body, maxAPIResponseBytes)
	if readErr != nil {
		return "", "", fmt.Errorf("opensubtitles: read download response: %w", readErr)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return "", "", errOSUnauthorized
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", "", fmt.Errorf("opensubtitles: file_id %d not found: %w", fileID, sqlite.ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("opensubtitles: download endpoint returned status %d", resp.StatusCode)
	}

	var dlResp struct {
		Link     string `json:"link"`
		FileName string `json:"file_name"`
	}
	if err := json.Unmarshal(body, &dlResp); err != nil || strings.TrimSpace(dlResp.Link) == "" {
		return "", "", errors.New("opensubtitles: download response missing link")
	}
	return strings.TrimSpace(dlResp.Link), strings.TrimSpace(dlResp.FileName), nil
}

func parseIMDbNumeric(raw string) int {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "tt")
	var digits strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		} else {
			break
		}
	}
	if digits.Len() == 0 {
		return 0
	}
	n, err := strconv.Atoi(digits.String())
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func parsePositiveInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
