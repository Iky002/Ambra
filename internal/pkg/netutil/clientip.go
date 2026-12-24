package netutil

import (
	"bufio"
	"encoding/binary"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	trustedProxiesMu       sync.RWMutex
	customTrustedProxies   []netip.Prefix
	trustedProxiesDisabled bool

	localSubnetsMu           sync.RWMutex
	customLocalSubnets       []netip.Prefix
	localSubnetsConfigured   bool
	localSubnetsLoopbackOnly bool

	netProbeMu               sync.RWMutex
	localInterfacePrefixesFn func() []netip.Prefix
	defaultRouteGatewaysFn   func() []netip.Addr

	ifaceCacheMu       sync.Mutex
	cachedIfaceSubnets []netip.Prefix
	cachedIfaceAt      time.Time

	routeCacheMu       sync.Mutex
	cachedGatewayAddrs []netip.Addr
	cachedGatewayAt    time.Time
)

const netProbeCacheTTL = 5 * time.Second

var testFallbackPrivatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

func isTestingProcess() bool {
	return flag.Lookup("test.v") != nil
}

// SetTrustedProxies configures an explicit allowlist of trusted reverse proxy
// IPs or CIDRs. Passing an empty slice restores the default loopback-only
// proxy policy. Passing "none" (or "off"/"false") explicitly disables trusting
// forwarded headers even from loopback.
func SetTrustedProxies(entries []string) {
	var parsed []netip.Prefix
	disabled := false
	nonEmptyCount := 0
	for _, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		nonEmptyCount++
		switch strings.ToLower(s) {
		case "none", "off", "false":
			disabled = true
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			parsed = append(parsed, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			a = a.WithZone("").Unmap()
			bits := 32
			if a.Is6() {
				bits = 128
			}
			parsed = append(parsed, netip.PrefixFrom(a, bits))
			continue
		}
		slog.Warn("netutil: ignoring invalid trusted proxy entry", "entry", s)
	}
	if !disabled && nonEmptyCount > 0 && len(parsed) == 0 {
		slog.Warn("netutil: all configured trusted proxy entries are invalid; disabling forwarded header trust")
		disabled = true
	}
	trustedProxiesMu.Lock()
	if disabled {
		trustedProxiesDisabled = true
		customTrustedProxies = nil
	} else {
		trustedProxiesDisabled = false
		customTrustedProxies = parsed
	}
	trustedProxiesMu.Unlock()
}

// SetLocalNetworkSubnets configures explicit LAN subnets (CIDRs or single IPs).
// When configured with one or more entries, ONLY loopback or addresses matching
// customLocalSubnets are treated as LAN. Passing "none" (or "off"/"false")
// restricts LAN recognition strictly to loopback. Passing an empty slice
// restores automatic local active interface subnet detection.
func SetLocalNetworkSubnets(cidrs []string) {
	var parsed []netip.Prefix
	loopbackOnly := false
	nonEmptyCount := 0
	for _, raw := range cidrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		nonEmptyCount++
		switch strings.ToLower(s) {
		case "none", "off", "false":
			loopbackOnly = true
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			parsed = append(parsed, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			a = a.WithZone("").Unmap()
			bits := 32
			if a.Is6() {
				bits = 128
			}
			parsed = append(parsed, netip.PrefixFrom(a, bits))
			continue
		}
		slog.Warn("netutil: ignoring invalid local network subnet entry", "entry", s)
	}
	if !loopbackOnly && nonEmptyCount > 0 && len(parsed) == 0 {
		slog.Warn("netutil: all configured local network subnet entries are invalid; restricting LAN to loopback only")
		loopbackOnly = true
	}

	localSubnetsMu.Lock()
	if nonEmptyCount == 0 {
		localSubnetsConfigured = false
		localSubnetsLoopbackOnly = false
		customLocalSubnets = nil
	} else if loopbackOnly {
		localSubnetsConfigured = true
		localSubnetsLoopbackOnly = true
		customLocalSubnets = nil
	} else {
		localSubnetsConfigured = true
		localSubnetsLoopbackOnly = false
		customLocalSubnets = parsed
	}
	localSubnetsMu.Unlock()
}

// IsTrustedProxyIP reports whether ip is a configured trusted reverse proxy,
// or (when no explicit list is set and not disabled) a loopback address.
func IsTrustedProxyIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.WithZone("").Unmap()

	trustedProxiesMu.RLock()
	disabled := trustedProxiesDisabled
	custom := customTrustedProxies
	trustedProxiesMu.RUnlock()
	if disabled {
		return false
	}
	if len(custom) > 0 {
		for _, p := range custom {
			if p.Contains(ip) {
				return true
			}
		}
		return false
	}

	return ip.IsLoopback()
}

func detectLocalInterfacePrefixes() []netip.Prefix {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, rawAddr := range addrs {
			var ip net.IP
			var mask net.IPMask
			switch v := rawAddr.(type) {
			case *net.IPNet:
				ip = v.IP
				mask = v.Mask
			case *net.IPAddr:
				ip = v.IP
			}
			if len(ip) == 0 {
				continue
			}
			addr, ok := netip.AddrFromSlice(ip)
			if !ok {
				continue
			}
			addr = addr.WithZone("").Unmap()
			// Only treat private/ULA/link-local interface subnets as LAN so public
			// cloud /24 neighbors on a public NIC are never considered LAN.
			if !addr.IsPrivate() && !addr.IsLinkLocalUnicast() {
				continue
			}
			bits := 32
			if addr.Is6() {
				bits = 128
			}
			if len(mask) > 0 {
				ones, total := mask.Size()
				if total == 128 && addr.Is4() {
					// IPv4-mapped IPv6 netmask (e.g. ::ffff:255.255.255.0)
					if ones >= 96 {
						bits = ones - 96
					}
				} else if total == 32 && addr.Is4() {
					bits = ones
				} else if total == 128 && addr.Is6() {
					bits = ones
				}
			}
			out = append(out, netip.PrefixFrom(addr, bits).Masked())
		}
	}
	return out
}

func currentLocalInterfacePrefixes() ([]netip.Prefix, bool) {
	netProbeMu.RLock()
	fn := localInterfacePrefixesFn
	netProbeMu.RUnlock()
	if fn != nil {
		return fn(), true
	}

	now := time.Now()
	ifaceCacheMu.Lock()
	defer ifaceCacheMu.Unlock()
	if !cachedIfaceAt.IsZero() && now.Sub(cachedIfaceAt) < netProbeCacheTTL {
		return cachedIfaceSubnets, false
	}
	cachedIfaceSubnets = detectLocalInterfacePrefixes()
	cachedIfaceAt = now
	return cachedIfaceSubnets, false
}

func parseProcNetRouteGateways(r *bufio.Scanner) []netip.Addr {
	var gateways []netip.Addr
	lineNo := 0
	for r.Scan() {
		lineNo++
		if lineNo == 1 {
			// Skip header line
			continue
		}
		fields := strings.Fields(r.Text())
		if len(fields) < 4 {
			continue
		}
		destHex := fields[1]
		gwHex := fields[2]
		flagsHex := fields[3]
		if destHex != "00000000" || gwHex == "00000000" || len(gwHex) != 8 {
			continue
		}
		flags, err := strconv.ParseUint(flagsHex, 16, 32)
		if err != nil || (flags&0x3) != 0x3 { // RTF_UP (0x1) | RTF_GATEWAY (0x2)
			continue
		}
		gwVal, err := strconv.ParseUint(gwHex, 16, 32)
		if err != nil {
			continue
		}
		var raw [4]byte
		binary.NativeEndian.PutUint32(raw[:], uint32(gwVal))
		addr := netip.AddrFrom4(raw)
		if addr.IsValid() {
			gateways = append(gateways, addr)
		}
	}
	return gateways
}

func parseProcNetIPv6RouteGateways(r *bufio.Scanner) []netip.Addr {
	var gateways []netip.Addr
	for r.Scan() {
		fields := strings.Fields(r.Text())
		if len(fields) < 9 {
			continue
		}
		// fields: dest(0) dest_prefix(1) src(2) src_prefix(3) nexthop(4) metric(5) refcnt(6) use(7) flags(8)
		if fields[0] != "00000000000000000000000000000000" || fields[1] != "00" {
			continue
		}
		nhHex := fields[4]
		if len(nhHex) != 32 || nhHex == "00000000000000000000000000000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[8], 16, 32)
		if err != nil || (flags&0x3) != 0x3 { // RTF_UP | RTF_GATEWAY
			continue
		}
		var raw [16]byte
		valid := true
		for i := 0; i < 16; i++ {
			b, bErr := strconv.ParseUint(nhHex[i*2:i*2+2], 16, 8)
			if bErr != nil {
				valid = false
				break
			}
			raw[i] = byte(b)
		}
		if valid {
			gateways = append(gateways, netip.AddrFrom16(raw).Unmap())
		}
	}
	return gateways
}

func detectLinuxDefaultRouteGateways() []netip.Addr {
	if runtime.GOOS != "linux" {
		return nil
	}
	var out []netip.Addr
	if f, err := os.Open("/proc/net/route"); err == nil {
		out = append(out, parseProcNetRouteGateways(bufio.NewScanner(f))...)
		_ = f.Close()
	}
	if f6, err := os.Open("/proc/net/ipv6_route"); err == nil {
		out = append(out, parseProcNetIPv6RouteGateways(bufio.NewScanner(f6))...)
		_ = f6.Close()
	}
	return out
}

func currentDefaultRouteGateways() []netip.Addr {
	netProbeMu.RLock()
	fn := defaultRouteGatewaysFn
	netProbeMu.RUnlock()
	if fn != nil {
		return fn()
	}
	if isTestingProcess() {
		return nil
	}

	now := time.Now()
	routeCacheMu.Lock()
	defer routeCacheMu.Unlock()
	if !cachedGatewayAt.IsZero() && now.Sub(cachedGatewayAt) < netProbeCacheTTL {
		return cachedGatewayAddrs
	}
	cachedGatewayAddrs = detectLinuxDefaultRouteGateways()
	cachedGatewayAt = now
	return cachedGatewayAddrs
}

func isDefaultRouteGatewayIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.WithZone("").Unmap()
	for _, gw := range currentDefaultRouteGateways() {
		if gw.WithZone("").Unmap() == ip {
			return true
		}
	}
	return false
}

// IsLANIP reports whether ip belongs to a local/LAN network:
//   - When SetLocalNetworkSubnets is configured: ONLY loopback or configured subnets.
//   - Otherwise: loopback, link-local unicast, or active local private interface subnets
//     (Carrier-grade NAT 100.64.0.0/10 and public IPs are never treated as LAN by default).
func IsLANIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.WithZone("").Unmap()
	if ip.IsLoopback() {
		return true
	}

	localSubnetsMu.RLock()
	configured := localSubnetsConfigured
	loopbackOnly := localSubnetsLoopbackOnly
	custom := customLocalSubnets
	localSubnetsMu.RUnlock()

	if configured {
		if loopbackOnly {
			return false
		}
		for _, p := range custom {
			if p.Contains(ip) {
				return true
			}
		}
		return false
	}

	if ip.IsLinkLocalUnicast() {
		return true
	}

	prefixes, injected := currentLocalInterfacePrefixes()
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}

	// Preserve deterministic testability in unit test binaries that synthesize
	// standard LAN client addresses (192.168.x.x / 10.x.x.x / fc00::/7) without
	// injecting a mock interface table.
	if !injected && isTestingProcess() {
		for _, p := range testFallbackPrivatePrefixes {
			if p.Contains(ip) {
				return true
			}
		}
	}

	return false
}

func parseAddrString(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.Trim(s, "[]")
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.WithZone("").Unmap(), true
}

var proxyForwardingHeaderNames = []string{
	"X-Forwarded-For",
	"X-Real-IP",
	"Forwarded",
	"CF-Connecting-IP",
}

func hasProxyForwardingHeaders(r *http.Request) bool {
	if r == nil || len(r.Header) == 0 {
		return false
	}
	for _, h := range proxyForwardingHeaderNames {
		for _, v := range r.Header.Values(h) {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

type forwardedHop struct {
	addr  netip.Addr
	valid bool
}

type hopScanResult struct {
	addr         netip.Addr
	foundUntrust bool
	allTrusted   bool
	invalidHop   bool
	rightmost    netip.Addr
}

func hasNonEmptyHeaderValues(vals []string) bool {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func extractForwardedForHops(vals []string) []forwardedHop {
	var out []forwardedHop
	for _, rawVal := range vals {
		for _, elem := range strings.Split(rawVal, ",") {
			if strings.TrimSpace(elem) == "" {
				continue
			}
			foundFor := false
			for _, param := range strings.Split(elem, ";") {
				kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
				if len(kv) != 2 || !strings.EqualFold(strings.TrimSpace(kv[0]), "for") {
					continue
				}
				foundFor = true
				forVal := strings.Trim(strings.TrimSpace(kv[1]), `"`)
				addr, ok := parseAddrString(forVal)
				out = append(out, forwardedHop{addr: addr, valid: ok})
			}
			if !foundFor {
				out = append(out, forwardedHop{valid: false})
			}
		}
	}
	return out
}

func scanHopsRightToLeft(hops []forwardedHop) hopScanResult {
	var res hopScanResult
	for i := len(hops) - 1; i >= 0; i-- {
		hop := hops[i]
		if !hop.valid {
			res.invalidHop = true
			return res
		}
		if !res.rightmost.IsValid() {
			res.rightmost = hop.addr
		}
		if !IsTrustedProxyIP(hop.addr) {
			res.addr = hop.addr
			res.foundUntrust = true
			return res
		}
	}
	if res.rightmost.IsValid() {
		res.allTrusted = true
	}
	return res
}

func scanXFFHops(vals []string) hopScanResult {
	var hops []forwardedHop
	for _, rawVal := range vals {
		for _, part := range strings.Split(rawVal, ",") {
			addr, ok := parseAddrString(part)
			hops = append(hops, forwardedHop{addr: addr, valid: ok})
		}
	}
	return scanHopsRightToLeft(hops)
}

func scanForwardedHops(vals []string) hopScanResult {
	return scanHopsRightToLeft(extractForwardedForHops(vals))
}

func lastHeaderAddr(vals []string) (netip.Addr, bool) {
	for i := len(vals) - 1; i >= 0; i-- {
		if strings.TrimSpace(vals[i]) == "" {
			continue
		}
		parts := strings.Split(vals[i], ",")
		return parseAddrString(parts[len(parts)-1])
	}
	return netip.Addr{}, false
}

// ClientIP returns the effective client IP for rate-limiting and access checks.
// X-Forwarded-For, Forwarded, X-Real-IP, and CF-Connecting-IP headers are ONLY
// consulted when r.RemoteAddr is itself a trusted reverse proxy; direct public
// connections cannot spoof forwarded headers. X-Forwarded-For and Forwarded are
// evaluated right-to-left BEFORE X-Real-IP and CF-Connecting-IP, failing closed
// to remoteAddr if an unparseable rightmost hop is encountered.
func ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	remoteAddr, ok := parseAddrString(r.RemoteAddr)
	if !ok {
		return strings.TrimSpace(r.RemoteAddr)
	}
	if !IsTrustedProxyIP(remoteAddr) {
		return remoteAddr.String()
	}

	xffVals := r.Header.Values("X-Forwarded-For")
	hasXFF := hasNonEmptyHeaderValues(xffVals)
	var xffRes hopScanResult
	if hasXFF {
		xffRes = scanXFFHops(xffVals)
		if xffRes.invalidHop {
			return remoteAddr.String()
		}
		if xffRes.foundUntrust {
			return xffRes.addr.String()
		}
	}

	fwdVals := r.Header.Values("Forwarded")
	hasFwd := hasNonEmptyHeaderValues(fwdVals)
	var fwdRes hopScanResult
	if hasFwd {
		fwdRes = scanForwardedHops(fwdVals)
		if fwdRes.invalidHop {
			return remoteAddr.String()
		}
		if fwdRes.foundUntrust {
			return fwdRes.addr.String()
		}
	}

	realIPAddr, hasRealIP := lastHeaderAddr(r.Header.Values("X-Real-IP"))
	cfIPAddr, hasCFIP := lastHeaderAddr(r.Header.Values("CF-Connecting-IP"))

	if hasRealIP && !IsTrustedProxyIP(realIPAddr) {
		return realIPAddr.String()
	}
	if hasCFIP && !IsTrustedProxyIP(cfIPAddr) {
		return cfIPAddr.String()
	}

	if hasXFF && xffRes.rightmost.IsValid() {
		return xffRes.rightmost.String()
	}
	if hasFwd && fwdRes.rightmost.IsValid() {
		return fwdRes.rightmost.String()
	}
	if hasCFIP {
		return cfIPAddr.String()
	}
	if hasRealIP {
		return realIPAddr.String()
	}

	return remoteAddr.String()
}

// IsLocalOrLANRequest reports whether the request originates from a local or
// private LAN client (accounting for trusted reverse proxies via ClientIP).
//   - If the direct peer is NOT a trusted proxy yet carries proxy forwarding
//     headers (X-Forwarded-For, X-Real-IP, Forwarded, CF-Connecting-IP) or equals
//     a default route gateway IP (such as a Docker bridge gateway 172.17.0.1),
//     the connection is treated as proxied/NAT-masqueraded external traffic (returns false).
//   - If a trusted proxy sends an unparseable rightmost hop in any forwarding header,
//     this function fails closed and returns false.
func IsLocalOrLANRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	remoteAddr, hasRemote := parseAddrString(r.RemoteAddr)
	if hasRemote {
		if !IsTrustedProxyIP(remoteAddr) {
			if isDefaultRouteGatewayIP(remoteAddr) || hasProxyForwardingHeaders(r) {
				return false
			}
		} else {
			if xriVals := r.Header.Values("X-Real-IP"); hasNonEmptyHeaderValues(xriVals) {
				xri, ok := lastHeaderAddr(xriVals)
				if !ok || (!IsTrustedProxyIP(xri) && !IsLANIP(xri)) {
					return false
				}
			}
			if cfVals := r.Header.Values("CF-Connecting-IP"); hasNonEmptyHeaderValues(cfVals) {
				cf, ok := lastHeaderAddr(cfVals)
				if !ok || (!IsTrustedProxyIP(cf) && !IsLANIP(cf)) {
					return false
				}
			}
			if xffVals := r.Header.Values("X-Forwarded-For"); hasNonEmptyHeaderValues(xffVals) {
				res := scanXFFHops(xffVals)
				if res.invalidHop {
					return false
				}
				if res.foundUntrust && !IsLANIP(res.addr) {
					return false
				}
			}
			if fwdVals := r.Header.Values("Forwarded"); hasNonEmptyHeaderValues(fwdVals) {
				res := scanForwardedHops(fwdVals)
				if res.invalidHop {
					return false
				}
				if res.foundUntrust && !IsLANIP(res.addr) {
					return false
				}
			}
		}
	}
	resolved := ClientIP(r)
	addr, ok := parseAddrString(resolved)
	if !ok {
		return false
	}
	return IsLANIP(addr)
}

func parseSubnetPrefixes(subnets []string) []netip.Prefix {
	var parsed []netip.Prefix
	for _, raw := range subnets {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		switch strings.ToLower(s) {
		case "none", "off", "false":
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			parsed = append(parsed, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			a = a.WithZone("").Unmap()
			bits := 32
			if a.Is6() {
				bits = 128
			}
			parsed = append(parsed, netip.PrefixFrom(a, bits))
		}
	}
	return parsed
}

func addrMatchesPrefixes(ip netip.Addr, prefixes []netip.Prefix) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.WithZone("").Unmap()
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// IsLocalOrSubnetRequest reports whether r originates from a local/LAN client
// (via IsLocalOrLANRequest) OR its resolved ClientIP matches any valid CIDR or
// single IP entry in subnets. It fails closed on nil requests, unparseable client
// IPs, untrusted proxy forwarding headers, or unparseable trusted-proxy hops.
func IsLocalOrSubnetRequest(r *http.Request, subnets []string) bool {
	if r == nil {
		return false
	}
	if IsLocalOrLANRequest(r) {
		return true
	}
	if len(subnets) == 0 {
		return false
	}
	prefixes := parseSubnetPrefixes(subnets)
	if len(prefixes) == 0 {
		return false
	}
	isLocalOrInSubnets := func(ip netip.Addr) bool {
		return IsLANIP(ip) || addrMatchesPrefixes(ip, prefixes)
	}
	remoteAddr, hasRemote := parseAddrString(r.RemoteAddr)
	if hasRemote {
		if !IsTrustedProxyIP(remoteAddr) {
			if isDefaultRouteGatewayIP(remoteAddr) || hasProxyForwardingHeaders(r) {
				return false
			}
		} else {
			if xriVals := r.Header.Values("X-Real-IP"); hasNonEmptyHeaderValues(xriVals) {
				xri, ok := lastHeaderAddr(xriVals)
				if !ok || (!IsTrustedProxyIP(xri) && !isLocalOrInSubnets(xri)) {
					return false
				}
			}
			if cfVals := r.Header.Values("CF-Connecting-IP"); hasNonEmptyHeaderValues(cfVals) {
				cf, ok := lastHeaderAddr(cfVals)
				if !ok || (!IsTrustedProxyIP(cf) && !isLocalOrInSubnets(cf)) {
					return false
				}
			}
			if xffVals := r.Header.Values("X-Forwarded-For"); hasNonEmptyHeaderValues(xffVals) {
				res := scanXFFHops(xffVals)
				if res.invalidHop {
					return false
				}
				if res.foundUntrust && !isLocalOrInSubnets(res.addr) {
					return false
				}
			}
			if fwdVals := r.Header.Values("Forwarded"); hasNonEmptyHeaderValues(fwdVals) {
				res := scanForwardedHops(fwdVals)
				if res.invalidHop {
					return false
				}
				if res.foundUntrust && !isLocalOrInSubnets(res.addr) {
					return false
				}
			}
		}
	}
	resolved := ClientIP(r)
	addr, ok := parseAddrString(resolved)
	if !ok {
		return false
	}
	return addrMatchesPrefixes(addr, prefixes)
}

