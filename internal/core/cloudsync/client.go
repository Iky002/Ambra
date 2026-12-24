package cloudsync

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
)

const (
	ProviderWebDAV   = "webdav"
	ProviderAlist    = "alist"
	ProviderOpenList = "openlist"

	defaultHTTPTimeout    = 30 * time.Second
	maxResponseBodyBytes  = 16 << 20 // 16 MiB
	maxErrorBodyBytes     = 512
	defaultAlistPerPage   = 100
	maxAlistPages         = 500
	webdavPropfindPayload = `<?xml version="1.0" encoding="utf-8"?>` +
		`<D:propfind xmlns:D="DAV:">` +
		`<D:prop>` +
		`<D:displayname/>` +
		`<D:resourcetype/>` +
		`<D:getcontentlength/>` +
		`<D:getlastmodified/>` +
		`</D:prop>` +
		`</D:propfind>`
)

// RemoteEntry represents a single file or directory returned by a remote WebDAV or Alist/OpenList provider.
type RemoteEntry struct {
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	IsDir    bool      `json:"is_dir"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified,omitempty"`
	RawURL   string    `json:"raw_url,omitempty"`
}

// Client communicates with WebDAV and Alist/OpenList remote storage endpoints using SSRF-safe HTTP clients.
type Client struct {
	httpClient      *http.Client
	allowPrivateLAN bool
	alistPerPage    int

	mu            sync.Mutex
	privateClient *http.Client
	publicClient  *http.Client
}

// NewClient constructs a Client whose underlying HTTP transport enforces SSRF rules respecting allowPrivateLAN.
func NewClient(allowPrivateLAN bool) *Client {
	primary := netutil.NewSafeHTTPClient(defaultHTTPTimeout, allowPrivateLAN)
	c := &Client{
		httpClient:      primary,
		allowPrivateLAN: allowPrivateLAN,
		alistPerPage:    defaultAlistPerPage,
	}
	if allowPrivateLAN {
		c.privateClient = primary
	} else {
		c.publicClient = primary
	}
	return c
}

func (c *Client) httpClientFor(allowPrivateLAN bool) *http.Client {
	if c == nil {
		return netutil.NewSafeHTTPClient(defaultHTTPTimeout, allowPrivateLAN)
	}
	if c.httpClient != nil && c.allowPrivateLAN == allowPrivateLAN {
		return c.httpClient
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if allowPrivateLAN {
		if c.privateClient == nil {
			c.privateClient = netutil.NewSafeHTTPClient(defaultHTTPTimeout, true)
		}
		return c.privateClient
	}
	if c.publicClient == nil {
		c.publicClient = netutil.NewSafeHTTPClient(defaultHTTPTimeout, false)
	}
	return c.publicClient
}

func (c *Client) perPage() int {
	if c != nil && c.alistPerPage > 0 {
		return c.alistPerPage
	}
	return defaultAlistPerPage
}

// ListDir lists entries in remotePath for the given MountConfig.
func (c *Client) ListDir(ctx context.Context, cfg MountConfig, remotePath string) ([]RemoteEntry, error) {
	if err := netutil.ValidateRemoteURL(cfg.BaseURL, cfg.AllowPrivateLAN); err != nil {
		return nil, fmt.Errorf("invalid remote base url: %w", err)
	}

	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	switch provider {
	case ProviderWebDAV:
		return c.listWebDAV(ctx, cfg, remotePath)
	case ProviderAlist, ProviderOpenList:
		return c.listAlist(ctx, cfg, remotePath)
	default:
		return nil, fmt.Errorf("%w: unsupported provider %q", ErrInvalidConfig, cfg.Provider)
	}
}

// --- WebDAV PROPFIND XML Parser ---

type davMultistatus struct {
	XMLName   xml.Name      `xml:"multistatus"`
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davProp struct {
	DisplayName   string          `xml:"displayname"`
	ResourceType  davResourceType `xml:"resourcetype"`
	ContentLength string          `xml:"getcontentlength"`
	LastModified  string          `xml:"getlastmodified"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (c *Client) listWebDAV(ctx context.Context, cfg MountConfig, remotePath string) ([]RemoteEntry, error) {
	baseU, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil {
		return nil, fmt.Errorf("parse base url: %w", err)
	}

	normPath := normalizeRemotePath(remotePath)
	reqURL := joinBaseURL(baseU, normPath, true)

	req, err := http.NewRequestWithContext(ctx, "PROPFIND", reqURL, strings.NewReader(webdavPropfindPayload))
	if err != nil {
		return nil, fmt.Errorf("create propfind request: %w", err)
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	applyWebDAVAuth(req, cfg)

	resp, err := c.httpClientFor(cfg.AllowPrivateLAN).Do(req)
	if err != nil {
		return nil, fmt.Errorf("webdav propfind failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read webdav response: %w", err)
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("webdav propfind status %d: %s", resp.StatusCode, truncateErrorBody(body))
	}

	return parseWebDAVMultistatus(body, baseU, normPath)
}

func applyWebDAVAuth(req *http.Request, cfg MountConfig) {
	if cfg.Username != "" || cfg.Password != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
		return
	}
	if tok := strings.TrimSpace(cfg.Token); tok != "" {
		if strings.HasPrefix(strings.ToLower(tok), "bearer ") {
			req.Header.Set("Authorization", tok)
		} else {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
}

func parseWebDAVMultistatus(body []byte, baseU *url.URL, requestedRelPath string) ([]RemoteEntry, error) {
	var ms davMultistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return nil, fmt.Errorf("parse webdav xml: %w", err)
	}

	basePath := strings.TrimRight(baseU.Path, "/")
	reqClean := strings.TrimRight(normalizeRemotePath(requestedRelPath), "/")
	if reqClean == "" {
		reqClean = "/"
	}

	entries := make([]RemoteEntry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		rawHref := strings.TrimSpace(r.Href)
		if rawHref == "" {
			continue
		}

		prop, ok := selectOKPropstat(r.Propstats)
		if !ok {
			continue
		}

		hrefU, err := url.Parse(rawHref)
		if err != nil {
			continue
		}
		resolvedU := baseU.ResolveReference(hrefU)
		if !sameURLOrigin(baseU.String(), resolvedU.String()) {
			continue
		}

		// url.Parse already unescapes hrefU.Path; avoid double PathUnescape.
		decodedPath := hrefU.Path
		relPath := stripBasePathPrefix(decodedPath, basePath)

		relClean := strings.TrimRight(relPath, "/")
		if relClean == "" {
			relClean = "/"
		}
		// Skip the directory itself in Depth: 1 results.
		if relClean == reqClean {
			continue
		}

		isDir := prop.ResourceType.Collection != nil || strings.HasSuffix(rawHref, "/")
		name := extractEntryName(relPath, prop.DisplayName)
		if name == "" {
			continue
		}

		var size int64
		if s := strings.TrimSpace(prop.ContentLength); s != "" {
			if parsed, perr := strconv.ParseInt(s, 10, 64); perr == nil && parsed >= 0 {
				size = parsed
			}
		}

		modTime := parseRemoteTime(prop.LastModified)
		entryPath := relClean
		if !strings.HasPrefix(entryPath, "/") {
			entryPath = "/" + entryPath
		}

		entries = append(entries, RemoteEntry{
			Name:     name,
			Path:     entryPath,
			IsDir:    isDir,
			Size:     size,
			Modified: modTime,
			RawURL:   resolvedU.String(),
		})
	}

	sortRemoteEntries(entries)
	return entries, nil
}

func selectOKPropstat(propstats []davPropstat) (davProp, bool) {
	if len(propstats) == 0 {
		return davProp{}, true
	}
	for _, ps := range propstats {
		st := strings.TrimSpace(ps.Status)
		if st == "" || strings.Contains(st, " 200") || strings.Contains(st, " 207") {
			return ps.Prop, true
		}
	}
	return davProp{}, false
}

func stripBasePathPrefix(decodedPath, basePath string) string {
	if basePath == "" || basePath == "/" {
		if !strings.HasPrefix(decodedPath, "/") {
			return "/" + decodedPath
		}
		return decodedPath
	}
	if decodedPath == basePath || decodedPath == basePath+"/" {
		return "/"
	}
	if strings.HasPrefix(decodedPath, basePath+"/") {
		return decodedPath[len(basePath):]
	}
	if !strings.HasPrefix(decodedPath, "/") {
		return "/" + decodedPath
	}
	return decodedPath
}

func extractEntryName(relPath, displayName string) string {
	trimmed := strings.TrimRight(relPath, "/")
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
		seg := trimmed[idx+1:]
		if seg != "" {
			return seg
		}
	}
	if trimmed != "" && trimmed != "/" {
		return trimmed
	}
	return strings.TrimSpace(displayName)
}

// --- Alist / OpenList API Client ---

type alistListRequest struct {
	Path     string `json:"path"`
	Password string `json:"password,omitempty"`
	Page     int    `json:"page"`
	PerPage  int    `json:"per_page"`
	Refresh  bool   `json:"refresh"`
}

type alistListResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Content []alistEntry `json:"content"`
		Total   int          `json:"total"`
	} `json:"data"`
}

type alistEntry struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	IsDir    bool   `json:"is_dir"`
	Modified string `json:"modified"`
	Sign     string `json:"sign"`
	RawURL   string `json:"raw_url"`
}

func (c *Client) listAlist(ctx context.Context, cfg MountConfig, remotePath string) ([]RemoteEntry, error) {
	baseU, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil {
		return nil, fmt.Errorf("parse base url: %w", err)
	}

	endpoint := joinBaseURL(baseU, "/api/fs/list", false)
	normPath := normalizeRemotePath(remotePath)
	perPage := c.perPage()
	httpClient := c.httpClientFor(cfg.AllowPrivateLAN)

	var entries []RemoteEntry
	for page := 1; page <= maxAlistPages; page++ {
		payload, err := json.Marshal(alistListRequest{
			Path:     normPath,
			Password: cfg.Password,
			Page:     page,
			PerPage:  perPage,
			Refresh:  false,
		})
		if err != nil {
			return nil, fmt.Errorf("marshal alist request: %w", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("create alist request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tok := strings.TrimSpace(cfg.Token); tok != "" {
			req.Header.Set("Authorization", tok)
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("alist list request failed: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read alist response: %w", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("alist list status %d: %s", resp.StatusCode, truncateErrorBody(body))
		}

		var apiResp alistListResponse
		if err := json.Unmarshal(body, &apiResp); err != nil {
			return nil, fmt.Errorf("decode alist response: %w", err)
		}
		if apiResp.Code != 200 {
			msg := truncateErrorBody([]byte(apiResp.Message))
			if msg == "" {
				msg = "unknown error"
			}
			return nil, fmt.Errorf("alist api error %d: %s", apiResp.Code, msg)
		}

		for _, item := range apiResp.Data.Content {
			if item.Name == "" {
				continue
			}
			entryPath := strings.TrimRight(normPath, "/") + "/" + item.Name
			if !strings.HasPrefix(entryPath, "/") {
				entryPath = "/" + entryPath
			}

			var rawURL string
			if !item.IsDir {
				// Prefer durable Alist/OpenList /d/<path>?sign=<sign> URL over ephemeral expiring item.RawURL.
				rawURL = buildAlistDownloadURL(baseU, entryPath, item.Sign)
			}

			entries = append(entries, RemoteEntry{
				Name:     item.Name,
				Path:     entryPath,
				IsDir:    item.IsDir,
				Size:     item.Size,
				Modified: parseRemoteTime(item.Modified),
				RawURL:   rawURL,
			})
		}

		if len(apiResp.Data.Content) == 0 || len(entries) >= apiResp.Data.Total || len(apiResp.Data.Content) < perPage {
			break
		}
	}

	sortRemoteEntries(entries)
	return entries, nil
}

func buildAlistDownloadURL(baseU *url.URL, entryPath, sign string) string {
	dlPath := "/d" + entryPath
	u := joinBaseURL(baseU, dlPath, false)
	if strings.TrimSpace(sign) != "" {
		return u + "?sign=" + url.QueryEscape(sign)
	}
	return u
}

// --- URL / Time / Sorting Helpers ---

func normalizeRemotePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || trimmed == "/" {
		return "/"
	}
	cleaned := path.Clean("/" + strings.ReplaceAll(trimmed, `\`, "/"))
	if cleaned == "" {
		return "/"
	}
	return cleaned
}

func joinBaseURL(baseU *url.URL, relPath string, trailingSlash bool) string {
	u := *baseU
	u.RawQuery = ""
	u.Fragment = ""

	basePath := strings.TrimRight(baseU.Path, "/")
	joined := basePath + "/" + strings.TrimLeft(relPath, "/")
	if joined == "" {
		joined = "/"
	}
	if trailingSlash && !strings.HasSuffix(joined, "/") {
		joined += "/"
	}
	if !trailingSlash && len(joined) > 1 {
		joined = strings.TrimRight(joined, "/")
	}

	u.Path = joined
	u.RawPath = escapeURLPath(joined)
	return u.String()
}

func escapeURLPath(p string) string {
	if p == "" || p == "/" {
		return "/"
	}
	trailing := strings.HasSuffix(p, "/")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	escaped := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		escaped = append(escaped, url.PathEscape(seg))
	}
	out := "/" + strings.Join(escaped, "/")
	if trailing && !strings.HasSuffix(out, "/") {
		out += "/"
	}
	return out
}

func parseRemoteTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		http.TimeFormat,
		time.RFC1123,
		time.RFC1123Z,
		time.RFC822,
		time.RFC822Z,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func sortRemoteEntries(entries []RemoteEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

func truncateErrorBody(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) <= maxErrorBodyBytes {
		return s
	}
	return s[:maxErrorBodyBytes] + "..."
}

var (
	// ErrMountNotFound is returned when a requested mount ID does not exist.
	ErrMountNotFound = errors.New("cloud mount not found")
	// ErrInvalidConfig is returned when mount configuration fails validation.
	ErrInvalidConfig = errors.New("invalid cloud mount config")
	// ErrSyncInProgress is returned when a sync is already running for the requested mount.
	ErrSyncInProgress = errors.New("cloud mount sync already in progress")
)
