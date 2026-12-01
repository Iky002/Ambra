package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
)

// ErrSelfSourceServer is returned when a migration source URL points to the running Ambra server itself.
var ErrSelfSourceServer = errors.New("source server URL cannot point to this Ambra instance")

var (
	selfIdentityMu sync.RWMutex
	selfListenAddr string
	selfServerID   string
)

// SetSelfServerIdentity records the running Ambra instance's HTTP listen address and ServerID
// so NewSourceClient and TestConnection reject self-referential migration loops.
func SetSelfServerIdentity(httpAddr, serverID string) {
	selfIdentityMu.Lock()
	selfListenAddr = strings.TrimSpace(httpAddr)
	selfServerID = strings.TrimSpace(serverID)
	selfIdentityMu.Unlock()
}

func getSelfServerIdentity() (string, string) {
	selfIdentityMu.RLock()
	defer selfIdentityMu.RUnlock()
	return selfListenAddr, selfServerID
}

const (
	defaultHTTPTimeout = 20 * time.Second
	defaultMaxRetries  = 4
	defaultBaseBackoff = 250 * time.Millisecond
	maxBackoffDelay    = 10 * time.Second
	maxErrorBodyBytes  = 512
)

func truncateErrorBody(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > maxErrorBodyBytes {
		return s[:maxErrorBodyBytes] + "..."
	}
	return s
}

// APIError represents a non-2xx HTTP response returned by the source Emby server.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("source emby returned HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("source emby returned HTTP %d", e.StatusCode)
}

// SourceServerInfo holds basic metadata returned by GET /System/Info.
type SourceServerInfo struct {
	ID              string `json:"Id"`
	ServerName      string `json:"ServerName"`
	Version         string `json:"Version"`
	ProductName     string `json:"ProductName"`
	OperatingSystem string `json:"OperatingSystem"`
	LocalAddress    string `json:"LocalAddress"`
	Status          string `json:"Status"`
}

// SourceUser represents a user entry returned by GET /Users on the source Emby server.
type SourceUser struct {
	ID               string                `json:"Id"`
	Name             string                `json:"Name"`
	HasPassword      bool                  `json:"HasPassword"`
	LastLoginDate    *time.Time            `json:"LastLoginDate,omitempty"`
	LastActivityDate *time.Time            `json:"LastActivityDate,omitempty"`
	Policy           dto.UserPolicy        `json:"Policy"`
	Configuration    dto.UserConfiguration `json:"Configuration"`
}

// SourceVirtualFolder represents a library returned by GET /Library/VirtualFolders.
type SourceVirtualFolder struct {
	Name           string   `json:"Name"`
	ItemID         string   `json:"ItemId"`
	CollectionType string   `json:"CollectionType"`
	Locations      []string `json:"Locations"`
}

// SourceUserData represents the per-user playback/favorite state on a source item.
type SourceUserData struct {
	Played                bool       `json:"Played"`
	PlayCount             int        `json:"PlayCount"`
	PlaybackPositionTicks int64      `json:"PlaybackPositionTicks"`
	IsFavorite            bool       `json:"IsFavorite"`
	LastPlayedDate        *time.Time `json:"LastPlayedDate,omitempty"`
}

// SourceItem represents a media item returned by GET /Users/{id}/Items.
type SourceItem struct {
	ID                string            `json:"Id"`
	Name              string            `json:"Name"`
	OriginalTitle     string            `json:"OriginalTitle,omitempty"`
	Type              string            `json:"Type"`
	ProductionYear    *int              `json:"ProductionYear,omitempty"`
	SeriesName        string            `json:"SeriesName,omitempty"`
	ParentIndexNumber *int              `json:"ParentIndexNumber,omitempty"`
	IndexNumber       *int              `json:"IndexNumber,omitempty"`
	ProviderIDs       map[string]string `json:"ProviderIds,omitempty"`
	UserData          *SourceUserData   `json:"UserData,omitempty"`
}

// SourceItemsPage wraps a paginated /Users/{id}/Items response.
type SourceItemsPage struct {
	Items            []SourceItem `json:"Items"`
	TotalRecordCount int          `json:"TotalRecordCount"`
}

// ClientOption configures SourceClient behavior.
type ClientOption func(*SourceClient)

// WithHTTPClient sets a custom http.Client.
func WithHTTPClient(c *http.Client) ClientOption {
	return func(sc *SourceClient) {
		if c != nil {
			sc.httpClient = c
		}
	}
}

// WithMaxRetries sets the maximum number of retry attempts on 429/503 responses.
func WithMaxRetries(n int) ClientOption {
	return func(sc *SourceClient) {
		if n >= 0 {
			sc.maxRetries = n
		}
	}
}

// WithBaseBackoff sets the initial exponential backoff delay.
func WithBaseBackoff(d time.Duration) ClientOption {
	return func(sc *SourceClient) {
		if d > 0 {
			sc.baseBackoff = d
		}
	}
}

// WithSleepFunc overrides the sleep implementation used between retries (useful in tests).
func WithSleepFunc(fn func(ctx context.Context, d time.Duration) error) ClientOption {
	return func(sc *SourceClient) {
		if fn != nil {
			sc.sleepFn = fn
		}
	}
}

// WithSelfListenAddr sets the current Ambra HTTP listen address to block self-connections.
func WithSelfListenAddr(httpAddr string) ClientOption {
	return func(sc *SourceClient) {
		sc.selfListenAddr = strings.TrimSpace(httpAddr)
	}
}

// WithSelfServerID sets the current Ambra ServerID to block self-connections during TestConnection.
func WithSelfServerID(serverID string) ClientOption {
	return func(sc *SourceClient) {
		sc.selfServerID = strings.TrimSpace(serverID)
	}
}

// SourceClient communicates with a legacy Emby server over HTTP with automatic
// exponential backoff retry on rate-limit / transient availability responses (429/503).
type SourceClient struct {
	baseURL        string
	apiKey         string
	httpClient     *http.Client
	maxRetries     int
	baseBackoff    time.Duration
	sleepFn        func(ctx context.Context, d time.Duration) error
	selfListenAddr string
	selfServerID   string
}

func normalizeMigrationHost(raw string) string {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(raw)), "[]")
	return strings.TrimRight(h, ".")
}

func isLocalhostDomain(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

func isSelfDialAddr(ip netip.Addr, port int, listenAddr string) bool {
	if !ip.IsValid() || port <= 0 {
		return false
	}
	listenAddr = strings.TrimSpace(listenAddr)
	if listenAddr == "" {
		return false
	}
	listenHost, listenPortStr, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return false
	}
	listenPort, err := strconv.Atoi(listenPortStr)
	if err != nil || listenPort <= 0 || port != listenPort {
		return false
	}

	targetIP := ip.WithZone("").Unmap()
	listenHost = normalizeMigrationHost(listenHost)
	isWildcardListen := listenHost == "" || listenHost == "0.0.0.0" || listenHost == "::"

	if isLocalhostDomain(listenHost) && targetIP.IsLoopback() {
		return true
	}
	if listenIP, lErr := netip.ParseAddr(listenHost); lErr == nil {
		listenIP = listenIP.WithZone("").Unmap()
		if targetIP == listenIP || (targetIP.IsLoopback() && listenIP.IsLoopback()) {
			return true
		}
		if listenIP.IsUnspecified() {
			isWildcardListen = true
		}
	}
	if isWildcardListen {
		if targetIP.IsLoopback() || targetIP.IsUnspecified() {
			return true
		}
		if ifaces, iErr := net.Interfaces(); iErr == nil {
			for _, iface := range ifaces {
				addrs, aErr := iface.Addrs()
				if aErr != nil {
					continue
				}
				for _, raw := range addrs {
					var ifIP net.IP
					switch v := raw.(type) {
					case *net.IPNet:
						ifIP = v.IP
					case *net.IPAddr:
						ifIP = v.IP
					}
					if addr, ok := netip.AddrFromSlice(ifIP); ok && addr.WithZone("").Unmap() == targetIP {
						return true
					}
				}
			}
		}
	}
	return false
}

func isSelfListenTarget(parsed *url.URL, listenAddr string) bool {
	listenAddr = strings.TrimSpace(listenAddr)
	if parsed == nil || listenAddr == "" {
		return false
	}
	listenHost, listenPortStr, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return false
	}
	listenPort, err := strconv.Atoi(listenPortStr)
	if err != nil || listenPort <= 0 {
		return false
	}

	targetPort := 80
	if strings.EqualFold(parsed.Scheme, "https") {
		targetPort = 443
	}
	if p := parsed.Port(); p != "" {
		tp, pErr := strconv.Atoi(p)
		if pErr != nil || tp <= 0 {
			return false
		}
		targetPort = tp
	}
	if targetPort != listenPort {
		return false
	}

	targetHost := normalizeMigrationHost(parsed.Hostname())
	listenHost = normalizeMigrationHost(listenHost)

	isWildcardListen := listenHost == "" || listenHost == "0.0.0.0" || listenHost == "::"
	if isLocalhostDomain(targetHost) || targetHost == "0.0.0.0" || targetHost == "::" {
		if isWildcardListen || isLocalhostDomain(listenHost) || listenHost == "127.0.0.1" || listenHost == "::1" {
			return true
		}
		if listenIP, lErr := netip.ParseAddr(listenHost); lErr == nil && (listenIP.WithZone("").Unmap().IsLoopback() || listenIP.IsUnspecified()) {
			return true
		}
	}
	if targetHost == listenHost && listenHost != "" {
		return true
	}
	if targetIP, ipErr := netip.ParseAddr(targetHost); ipErr == nil {
		return isSelfDialAddr(targetIP, targetPort, listenAddr)
	}
	return false
}

// NewSourceClient validates the source Emby URL and API key and constructs a SourceClient.
func NewSourceClient(baseURL, apiKey string, opts ...ClientOption) (*SourceClient, error) {
	baseURL = strings.TrimSpace(baseURL)
	apiKey = strings.TrimSpace(apiKey)
	if baseURL == "" {
		return nil, errors.New("source server URL is required")
	}
	if apiKey == "" {
		return nil, errors.New("source API key is required")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid source server URL: %q", baseURL)
	}
	normalized := strings.TrimRight(parsed.String(), "/")

	defAddr, defSrvID := getSelfServerIdentity()
	sc := &SourceClient{
		baseURL:        normalized,
		apiKey:         apiKey,
		httpClient:     netutil.NewSafeHTTPClient(defaultHTTPTimeout, true),
		maxRetries:     defaultMaxRetries,
		baseBackoff:    defaultBaseBackoff,
		sleepFn:        defaultSleep,
		selfListenAddr: defAddr,
		selfServerID:   defSrvID,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(sc)
		}
	}
	if isSelfListenTarget(parsed, sc.selfListenAddr) {
		return nil, ErrSelfSourceServer
	}
	sc.httpClient = wrapSourceHTTPClient(sc.httpClient, sc.selfListenAddr)
	return sc, nil
}

func wrapDialContextAgainstSelf(baseDial func(ctx context.Context, network, addr string) (net.Conn, error), selfAddr string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	selfAddr = strings.TrimSpace(selfAddr)
	if selfAddr == "" {
		return baseDial
	}
	_, selfPortStr, lErr := net.SplitHostPort(selfAddr)
	selfPort, pErr := strconv.Atoi(selfPortStr)
	hasValidSelfPort := lErr == nil && pErr == nil && selfPort > 0

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if hasValidSelfPort {
			if host, portStr, err := net.SplitHostPort(addr); err == nil {
				if port, portErr := strconv.Atoi(portStr); portErr == nil && port == selfPort {
					normHost := normalizeMigrationHost(host)
					if isSelfListenTarget(&url.URL{Scheme: "http", Host: net.JoinHostPort(normHost, portStr)}, selfAddr) {
						return nil, ErrSelfSourceServer
					}
					if _, ipErr := netip.ParseAddr(normHost); ipErr != nil && normHost != "" {
						if ipAddrs, rErr := net.DefaultResolver.LookupIPAddr(ctx, normHost); rErr == nil {
							for _, ia := range ipAddrs {
								if resolvedIP, ok := netip.AddrFromSlice(ia.IP); ok && isSelfDialAddr(resolvedIP, port, selfAddr) {
									return nil, ErrSelfSourceServer
								}
							}
						}
					}
				}
			}
		}
		conn, err := baseDial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if hasValidSelfPort && conn != nil && conn.RemoteAddr() != nil {
			if rHost, rPortStr, sErr := net.SplitHostPort(conn.RemoteAddr().String()); sErr == nil {
				if rPort, rpErr := strconv.Atoi(rPortStr); rpErr == nil && rPort == selfPort {
					if rIP, ipErr := netip.ParseAddr(strings.Trim(rHost, "[]")); ipErr == nil && isSelfDialAddr(rIP, rPort, selfAddr) {
						_ = conn.Close()
						return nil, ErrSelfSourceServer
					}
				}
			}
		}
		return conn, nil
	}
}

func wrapSourceHTTPClient(base *http.Client, selfAddr string) *http.Client {
	if base == nil {
		base = netutil.NewSafeHTTPClient(defaultHTTPTimeout, true)
	}
	cloned := *base
	selfAddr = strings.TrimSpace(selfAddr)
	if selfAddr != "" {
		var baseTr *http.Transport
		if tr, ok := base.Transport.(*http.Transport); ok && tr != nil {
			baseTr = tr.Clone()
		} else if base.Transport == nil {
			if defTr, ok := http.DefaultTransport.(*http.Transport); ok && defTr != nil {
				baseTr = defTr.Clone()
			}
		}
		if baseTr != nil {
			baseDial := baseTr.DialContext
			if baseDial == nil {
				d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
				baseDial = d.DialContext
			}
			baseTr.DialContext = wrapDialContextAgainstSelf(baseDial, selfAddr)
			cloned.Transport = baseTr
		}
	}
	prevCheck := base.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req != nil && req.URL != nil && isSelfListenTarget(req.URL, selfAddr) {
			return ErrSelfSourceServer
		}
		if prevCheck != nil {
			return prevCheck(req, via)
		}
		if req != nil && req.URL != nil && len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("X-Emby-Token")
			req.Header.Del("X-MediaBrowser-Token")
		}
		return nil
	}
	return &cloned
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// BaseURL returns the normalized base URL of the source Emby server.
func (c *SourceClient) BaseURL() string {
	return c.baseURL
}

// TestConnection queries GET /System/Info on the source Emby server.
func (c *SourceClient) TestConnection(ctx context.Context) (*SourceServerInfo, error) {
	var info SourceServerInfo
	if err := c.doJSON(ctx, "/System/Info", nil, &info); err != nil {
		return nil, err
	}
	if c.selfServerID != "" && info.ID != "" && guid.Normalize(info.ID) == guid.Normalize(c.selfServerID) {
		return nil, ErrSelfSourceServer
	}
	info.Status = "ok"
	return &info, nil
}

// ListUsers fetches all users from GET /Users on the source Emby server.
func (c *SourceClient) ListUsers(ctx context.Context) ([]SourceUser, error) {
	var users []SourceUser
	if err := c.doJSON(ctx, "/Users", nil, &users); err != nil {
		return nil, err
	}
	if users == nil {
		users = []SourceUser{}
	}
	return users, nil
}

// ListVirtualFolders fetches all virtual folders/libraries from GET /Library/VirtualFolders.
func (c *SourceClient) ListVirtualFolders(ctx context.Context) ([]SourceVirtualFolder, error) {
	var folders []SourceVirtualFolder
	if err := c.doJSON(ctx, "/Library/VirtualFolders", nil, &folders); err != nil {
		return nil, err
	}
	if folders == nil {
		folders = []SourceVirtualFolder{}
	}
	return folders, nil
}

// FetchUserItemsPage fetches a page of media items and user playback/favorite data for a user.
func (c *SourceClient) FetchUserItemsPage(ctx context.Context, userID string, startIndex, limit int) (*SourceItemsPage, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, errors.New("source user ID is required")
	}
	if startIndex < 0 {
		startIndex = 0
	}
	if limit <= 0 {
		limit = 200
	}

	q := url.Values{}
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie,Series,Episode")
	q.Set("Fields", "ProviderIds,ProductionYear,OriginalTitle,UserData")
	q.Set("EnableUserData", "true")
	q.Set("StartIndex", strconv.Itoa(startIndex))
	q.Set("Limit", strconv.Itoa(limit))

	path := fmt.Sprintf("/Users/%s/Items", url.PathEscape(userID))
	var page SourceItemsPage
	if err := c.doJSON(ctx, path, q, &page); err != nil {
		return nil, err
	}
	if page.Items == nil {
		page.Items = []SourceItem{}
	}
	return &page, nil
}

func (c *SourceClient) doJSON(ctx context.Context, path string, query url.Values, out any) error {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Emby-Token", c.apiKey)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if errors.Is(err, ErrSelfSourceServer) {
				return ErrSelfSourceServer
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = fmt.Errorf("request %s: %w", path, err)
			if attempt < c.maxRetries {
				if sleepErr := c.sleepFn(ctx, c.backoffDelay(attempt, "")); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return lastErr
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("read response %s: %w", path, readErr)
			if attempt < c.maxRetries {
				if sleepErr := c.sleepFn(ctx, c.backoffDelay(attempt, "")); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return lastErr
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			lastErr = &APIError{
				StatusCode: resp.StatusCode,
				Message:    truncateErrorBody(body),
			}
			if attempt < c.maxRetries {
				delay := c.backoffDelay(attempt, resp.Header.Get("Retry-After"))
				if sleepErr := c.sleepFn(ctx, delay); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return lastErr
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &APIError{
				StatusCode: resp.StatusCode,
				Message:    truncateErrorBody(body),
			}
		}

		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("decode %s response: %w", path, err)
		}
		return nil
	}

	return lastErr
}

func (c *SourceClient) backoffDelay(attempt int, retryAfter string) time.Duration {
	delay := c.baseBackoff << attempt
	if delay > maxBackoffDelay {
		delay = maxBackoffDelay
	}
	if retryAfter != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
			ra := time.Duration(secs) * time.Second
			if ra > maxBackoffDelay {
				ra = maxBackoffDelay
			}
			if ra > delay {
				delay = ra
			}
		}
	}
	return delay
}
