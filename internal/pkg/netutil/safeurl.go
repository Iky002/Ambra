package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	maxRedirects      = 5
	dnsLookupTimeout  = 5 * time.Second
	dialTimeout       = 10 * time.Second
	respHeaderTimeout = 30 * time.Second
)

var (
	// cgnatPrefix is RFC 6598 Shared Address Space (100.64.0.0/10).
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	// Always-blocked special/transition/reserved/cloud-metadata prefixes & IPs.
	alwaysBlockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("64:ff9b::/96"),       // NAT64 well-known
		netip.MustParsePrefix("64:ff9b:1::/48"),     // NAT64 local-use
		netip.MustParsePrefix("2002::/16"),          // 6to4
		netip.MustParsePrefix("2001::/32"),          // Teredo
		netip.MustParsePrefix("240.0.0.0/4"),        // IPv4 reserved + broadcast
		netip.MustParsePrefix("198.18.0.0/15"),      // Benchmark testing
		netip.MustParsePrefix("fd00:ec2::254/128"),  // AWS IPv6 IMDS
		netip.MustParsePrefix("100.100.100.200/32"), // Alibaba Cloud metadata
	}
	deprecatedIPv4CompatPrefix = netip.MustParsePrefix("::/96")

	sensitiveRedirectHeaders = []string{
		"Authorization",
		"Proxy-Authorization",
		"Cookie",
		"Cookie2",
		"Api-Key",
		"X-Api-Key",
		"Client-Key",
		"trakt-api-key",
		"simkl-api-key",
		"wetrakr-api-key",
		"X-Emby-Token",
		"X-MediaBrowser-Token",
		"X-Emby-Authorization",
		"Referer",
	}
)

// ValidateRemoteURL validates that rawURL uses http or https, has a non-empty host,
// and resolves only to permitted IP addresses.
//
// When allowPrivateLAN is true, loopback and RFC1918/ULA private addresses are allowed
// (for self-hosted LAN services such as NAS/Alist), while cloud metadata / link-local
// (169.254.0.0/16, fe80::/10), unspecified (0.0.0.0/8, ::), and multicast addresses
// are always blocked.
//
// When allowPrivateLAN is false, loopback (127.0.0.0/8, ::1), private RFC1918/ULA
// (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7), and CGNAT (100.64.0.0/10)
// addresses are also blocked.
func ValidateRemoteURL(rawURL string, allowPrivateLAN bool) error {
	return validateRemoteURLWithOpts(rawURL, allowPrivateLAN, allowPrivateLAN)
}

// ValidateRemoteURLNoLoopback validates rawURL like ValidateRemoteURL, but
// ALWAYS rejects loopback addresses (127.0.0.0/8, ::1, localhost, *.localhost)
// even when allowPrivateLAN is true (for webhooks and Live TV LAN streams).
func ValidateRemoteURLNoLoopback(rawURL string, allowPrivateLAN bool) error {
	return validateRemoteURLWithOpts(rawURL, allowPrivateLAN, false)
}

func validateRemoteURLWithOpts(rawURL string, allowPrivateLAN, allowLoopback bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("empty url")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported url scheme %q", u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return errors.New("url host is empty")
	}

	ctx, cancel := context.WithTimeout(context.Background(), dnsLookupTimeout)
	defer cancel()
	_, err = resolveAndValidateHostWithOpts(ctx, host, allowPrivateLAN, allowLoopback)
	return err
}

// ValidateIP checks whether ip is allowed under the allowPrivateLAN policy.
func ValidateIP(ip net.IP, allowPrivateLAN bool) error {
	if ip == nil {
		return errors.New("nil ip address")
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return fmt.Errorf("invalid ip address %q", ip.String())
	}
	return validateAddrWithOpts(addr, allowPrivateLAN, allowPrivateLAN)
}

func validateAddr(addr netip.Addr, allowPrivateLAN bool) error {
	return validateAddrWithOpts(addr, allowPrivateLAN, allowPrivateLAN)
}

func validateAddrWithOpts(addr netip.Addr, allowPrivateLAN, allowLoopback bool) error {
	if !addr.IsValid() {
		return errors.New("invalid ip address")
	}
	// Strip IPv6 zone and unmap IPv4-mapped IPv6 (e.g. ::ffff:169.254.169.254, ::ffff:127.0.0.1).
	addr = addr.WithZone("").Unmap()

	// Always block unspecified (0.0.0.0, ::), IPv4 "this network" (0.0.0.0/8),
	// link-local unicast (169.254.0.0/16 cloud metadata, fe80::/10), and multicast.
	if addr.IsUnspecified() || (addr.Is4() && addr.As4()[0] == 0) {
		return fmt.Errorf("blocked unspecified address %s", addr)
	}
	if addr.IsLinkLocalUnicast() {
		return fmt.Errorf("blocked link-local address %s", addr)
	}
	if addr.IsMulticast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() {
		return fmt.Errorf("blocked multicast address %s", addr)
	}
	for _, pfx := range alwaysBlockedPrefixes {
		if pfx.Contains(addr) {
			return fmt.Errorf("blocked reserved or metadata address %s", addr)
		}
	}
	if addr.Is6() && !addr.IsLoopback() && deprecatedIPv4CompatPrefix.Contains(addr) {
		return fmt.Errorf("blocked deprecated ipv4-compatible address %s", addr)
	}

	if !allowLoopback && addr.IsLoopback() {
		return fmt.Errorf("blocked loopback address %s", addr)
	}
	if !allowPrivateLAN {
		if addr.IsLoopback() {
			return fmt.Errorf("blocked loopback address %s", addr)
		}
		if addr.IsPrivate() {
			return fmt.Errorf("blocked private address %s", addr)
		}
		if addr.Is4() && cgnatPrefix.Contains(addr) {
			return fmt.Errorf("blocked shared/cgnat address %s", addr)
		}
	}
	return nil
}

func resolveAndValidateHost(ctx context.Context, host string, allowPrivateLAN bool) ([]netip.Addr, error) {
	return resolveAndValidateHostWithOpts(ctx, host, allowPrivateLAN, allowPrivateLAN)
}

func resolveAndValidateHostWithOpts(ctx context.Context, host string, allowPrivateLAN, allowLoopback bool) ([]netip.Addr, error) {
	// Check IP literal first (handles both IPv4 and IPv6, with or without zone).
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := validateAddrWithOpts(addr, allowPrivateLAN, allowLoopback); err != nil {
			return nil, err
		}
		return []netip.Addr{addr.Unmap()}, nil
	}

	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if !allowLoopback && (lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost")) {
		return nil, fmt.Errorf("blocked loopback hostname %q", host)
	}

	ipAddrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(ipAddrs) == 0 {
		return nil, fmt.Errorf("host %q resolved to no ip addresses", host)
	}

	validated := make([]netip.Addr, 0, len(ipAddrs))
	for _, ia := range ipAddrs {
		addr, ok := netip.AddrFromSlice(ia.IP)
		if !ok {
			return nil, fmt.Errorf("host %q resolved to invalid ip %q", host, ia.IP.String())
		}
		if err := validateAddrWithOpts(addr, allowPrivateLAN, allowLoopback); err != nil {
			return nil, fmt.Errorf("host %q: %w", host, err)
		}
		validated = append(validated, addr.Unmap())
	}
	return validated, nil
}

// NewSafeHTTPClient returns an *http.Client that validates every resolved IP before dialing
// (preventing DNS rebinding) and validates every redirect target (max 5 redirects, http/https only).
func NewSafeHTTPClient(timeout time.Duration, allowPrivateLAN bool) *http.Client {
	return newSafeHTTPClientWithOpts(timeout, allowPrivateLAN, allowPrivateLAN)
}

// NewSafeHTTPClientNoLoopback returns an *http.Client that enforces SSRF IP validation
// on both DialContext and CheckRedirect while unconditionally blocking loopback addresses
// (even when allowPrivateLAN is true).
func NewSafeHTTPClientNoLoopback(timeout time.Duration, allowPrivateLAN bool) *http.Client {
	return newSafeHTTPClientWithOpts(timeout, allowPrivateLAN, false)
}

type publicOnlyRedirectCtxKey struct{}

func isPublicOnlyRedirectCtx(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(publicOnlyRedirectCtxKey{}).(bool)
	return v
}

func sameRedirectHostname(a, b string) bool {
	na := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(a), "."))
	nb := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(b), "."))
	return na != "" && na == nb
}

func newSafeHTTPClientWithOpts(timeout time.Duration, allowPrivateLAN, allowLoopback bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: respHeaderTimeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
			}
			effAllowLAN, effAllowLoop := allowPrivateLAN, allowLoopback
			if isPublicOnlyRedirectCtx(ctx) {
				effAllowLAN, effAllowLoop = false, false
			}
			ips, err := resolveAndValidateHostWithOpts(ctx, host, effAllowLAN, effAllowLoop)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("unable to dial %q", addr)
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			if req.URL == nil {
				return errors.New("redirect target url is nil")
			}
			crossHostname := isPublicOnlyRedirectCtx(req.Context())
			crossOriginOrDowngrade := false
			schemeDowngrade := false
			for _, hop := range via {
				if hop == nil || hop.URL == nil {
					continue
				}
				if !sameRedirectHostname(hop.URL.Hostname(), req.URL.Hostname()) {
					crossHostname = true
				}
				if !strings.EqualFold(hop.URL.Host, req.URL.Host) {
					crossOriginOrDowngrade = true
				}
				if strings.EqualFold(hop.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
					crossOriginOrDowngrade = true
					schemeDowngrade = true
				}
			}
			if crossOriginOrDowngrade {
				if req.Header != nil {
					for _, hdr := range sensitiveRedirectHeaders {
						req.Header.Del(hdr)
					}
				}
				if req.Body != nil || req.GetBody != nil {
					return errors.New("cross-origin redirect with request body denied")
				}
			}
			if schemeDowngrade {
				return errors.New("blocked redirect downgrade from https to http")
			}
			if crossHostname {
				*req = *req.WithContext(context.WithValue(req.Context(), publicOnlyRedirectCtxKey{}, true))
			}
			ctx, cancel := context.WithTimeout(req.Context(), dnsLookupTimeout)
			defer cancel()
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("blocked redirect target: unsupported url scheme %q", req.URL.Scheme)
			}
			host := strings.TrimSpace(req.URL.Hostname())
			if host == "" {
				return errors.New("blocked redirect target: url host is empty")
			}
			effAllowLAN, effAllowLoop := allowPrivateLAN, allowLoopback
			if crossHostname {
				effAllowLAN, effAllowLoop = false, false
			}
			if _, err := resolveAndValidateHostWithOpts(ctx, host, effAllowLAN, effAllowLoop); err != nil {
				return fmt.Errorf("blocked redirect target: %w", err)
			}
			return nil
		},
	}
}
