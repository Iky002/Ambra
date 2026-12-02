package netutil

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestSetTrustedProxiesAllInvalidDisablesForwarding(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxies(nil) })

	SetTrustedProxies([]string{"not-an-ip", "999.999.999.999/32", "bad/cidr"})
	if IsTrustedProxyIP(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("all-invalid trusted proxy config must disable trust instead of falling back to loopback")
	}
	if IsTrustedProxyIP(netip.MustParseAddr("::1")) {
		t.Fatal("all-invalid trusted proxy config must disable IPv6 loopback trust")
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:41234"
	req.Header.Set("X-Forwarded-For", "198.51.100.88")
	if got := ClientIP(req); got != "127.0.0.1" {
		t.Fatalf("expected RemoteAddr 127.0.0.1 when all proxy entries invalid, got %q", got)
	}
}

func TestM01_UntrustedProxyForwardingHeadersDenyLocalOrLAN(t *testing.T) {
	SetTrustedProxies(nil)
	SetLocalNetworkSubnets(nil)
	t.Cleanup(func() {
		SetTrustedProxies(nil)
		SetLocalNetworkSubnets(nil)
	})

	// Direct loopback & LAN requests WITHOUT forwarding headers remain local/LAN.
	for _, remoteAddr := range []string{"127.0.0.1:44444", "[::1]:44444", "192.168.1.25:55555"} {
		req := httptest.NewRequest(http.MethodGet, "/System/Info/Public", nil)
		req.RemoteAddr = remoteAddr
		if !IsLocalOrLANRequest(req) {
			t.Fatalf("expected direct peer %s without forwarding headers to be local/LAN", remoteAddr)
		}
	}

	// Untrusted Docker bridge / LAN reverse proxy carrying forwarding headers MUST return false!
	headers := []struct {
		key string
		val string
	}{
		{"X-Forwarded-For", "203.0.113.42"},
		{"X-Real-IP", "198.51.100.7"},
		{"Forwarded", "for=203.0.113.42;proto=https"},
		{"CF-Connecting-IP", "203.0.113.99"},
	}
	for _, peer := range []string{"172.17.0.2:50000", "192.168.1.1:50000"} {
		for _, hdr := range headers {
			req := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", nil)
			req.RemoteAddr = peer
			req.Header.Set(hdr.key, hdr.val)
			if IsLocalOrLANRequest(req) {
				t.Fatalf("expected IsLocalOrLANRequest=false when untrusted peer %s sends %s=%q", peer, hdr.key, hdr.val)
			}
			// ClientIP must still attribute to the direct TCP peer when proxy is untrusted.
			if got := ClientIP(req); got == "203.0.113.42" || got == "198.51.100.7" || got == "203.0.113.99" {
				t.Fatalf("ClientIP must ignore untrusted %s header from %s, got %q", hdr.key, peer, got)
			}
		}
	}

	// When trusted proxies are explicitly disabled ("none"), even loopback carrying forwarding headers is non-LAN
	// and ClientIP attributes to 127.0.0.1.
	SetTrustedProxies([]string{"none"})
	for _, hdr := range headers {
		req := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", nil)
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set(hdr.key, hdr.val)
		if IsLocalOrLANRequest(req) {
			t.Fatalf("expected IsLocalOrLANRequest=false on loopback with trustedProxies=none and %s", hdr.key)
		}
		if got := ClientIP(req); got != "127.0.0.1" {
			t.Fatalf("expected ClientIP=127.0.0.1 when trustedProxies=none, got %q", got)
		}
	}

	// Trusted proxy resolves RFC 7239 Forwarded / CF-Connecting-IP accurately.
	SetTrustedProxies([]string{"127.0.0.1"})

	reqRFCExt := httptest.NewRequest(http.MethodGet, "/", nil)
	reqRFCExt.RemoteAddr = "127.0.0.1:8080"
	reqRFCExt.Header.Set("Forwarded", `for="[2001:db8::1]:4711";proto=https`)
	if got := ClientIP(reqRFCExt); got != "2001:db8::1" {
		t.Fatalf("expected ClientIP=2001:db8::1 from RFC 7239 Forwarded, got %q", got)
	}
	if IsLocalOrLANRequest(reqRFCExt) {
		t.Fatal("expected external IP via trusted proxy Forwarded header to be non-LAN")
	}

	reqCF := httptest.NewRequest(http.MethodGet, "/", nil)
	reqCF.RemoteAddr = "127.0.0.1:8080"
	reqCF.Header.Set("CF-Connecting-IP", "192.168.10.20")
	if got := ClientIP(reqCF); got != "192.168.10.20" {
		t.Fatalf("expected ClientIP=192.168.10.20 from CF-Connecting-IP, got %q", got)
	}
	if !IsLocalOrLANRequest(reqCF) {
		t.Fatal("expected LAN IP via trusted proxy CF-Connecting-IP to be LAN")
	}

	// Trusted proxy sending malformed/unparseable forwarding header fails closed (non-LAN).
	reqMalformed := httptest.NewRequest(http.MethodGet, "/", nil)
	reqMalformed.RemoteAddr = "127.0.0.1:8080"
	reqMalformed.Header.Set("Forwarded", "for=unknown")
	if IsLocalOrLANRequest(reqMalformed) {
		t.Fatal("expected unparseable Forwarded header from trusted proxy to fail closed as non-LAN")
	}
}

func TestRightmostRealIPCFConnectingIPAndCrossHeaderWANRejection(t *testing.T) {
	SetTrustedProxies([]string{"127.0.0.1"})
	SetLocalNetworkSubnets(nil)
	t.Cleanup(func() {
		SetTrustedProxies(nil)
		SetLocalNetworkSubnets(nil)
	})

	// 1. Multi-header & comma-separated X-Real-IP and CF-Connecting-IP use rightmost valid IP.
	reqXRI := httptest.NewRequest(http.MethodGet, "/", nil)
	reqXRI.RemoteAddr = "127.0.0.1:8080"
	reqXRI.Header.Add("X-Real-IP", "192.168.1.50")
	reqXRI.Header.Add("X-Real-IP", "198.51.100.10, 203.0.113.77")
	if got := ClientIP(reqXRI); got != "203.0.113.77" {
		t.Fatalf("ClientIP multi X-Real-IP = %q, want 203.0.113.77", got)
	}
	if IsLocalOrLANRequest(reqXRI) {
		t.Fatal("expected WAN rightmost X-Real-IP to be rejected by IsLocalOrLANRequest")
	}

	reqCF := httptest.NewRequest(http.MethodGet, "/", nil)
	reqCF.RemoteAddr = "127.0.0.1:8080"
	reqCF.Header.Add("CF-Connecting-IP", "10.0.0.8")
	reqCF.Header.Add("CF-Connecting-IP", "203.0.113.88")
	if got := ClientIP(reqCF); got != "203.0.113.88" {
		t.Fatalf("ClientIP multi CF-Connecting-IP = %q, want 203.0.113.88", got)
	}
	if IsLocalOrLANRequest(reqCF) {
		t.Fatal("expected WAN rightmost CF-Connecting-IP to be rejected by IsLocalOrLANRequest")
	}

	// 2. Cross-header LAN bypass: unstripped client X-Forwarded-For with LAN IP MUST NOT bypass
	// a public WAN peer reported in X-Real-IP, CF-Connecting-IP, or Forwarded.
	for _, tc := range []struct {
		name string
		hdr  string
		val  string
	}{
		{"x-real-ip", "X-Real-IP", "203.0.113.21"},
		{"cf-connecting-ip", "CF-Connecting-IP", "203.0.113.22"},
		{"forwarded", "Forwarded", "for=192.168.1.5;proto=https, for=203.0.113.23;proto=https"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "127.0.0.1:8080"
		req.Header.Set("X-Forwarded-For", "192.168.1.99")
		req.Header.Set(tc.hdr, tc.val)
		if IsLocalOrLANRequest(req) {
			t.Fatalf("%s: expected IsLocalOrLANRequest=false when %s reports WAN peer alongside LAN XFF", tc.name, tc.hdr)
		}
	}
}

func TestClientIPPrefersRealIPAndCFConnectingIPOverSpoofedXFF(t *testing.T) {
	SetTrustedProxies([]string{"127.0.0.1", "10.0.0.1"})
	t.Cleanup(func() { SetTrustedProxies(nil) })

	// 1. Nginx configured only with `proxy_set_header X-Real-IP $remote_addr`:
	// attacker spoofing rotating X-Forwarded-For / Forwarded / CF-Connecting-IP cannot bypass X-Real-IP.
	reqXRI := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", nil)
	reqXRI.RemoteAddr = "127.0.0.1:40000"
	reqXRI.Header.Set("X-Real-IP", "203.0.113.50")
	reqXRI.Header.Set("X-Forwarded-For", "198.51.100.1")
	reqXRI.Header.Set("Forwarded", "for=198.51.100.2;proto=https")
	if got := ClientIP(reqXRI); got != "203.0.113.50" {
		t.Fatalf("expected X-Real-IP 203.0.113.50 to beat spoofed X-Forwarded-For, got %q", got)
	}

	// 2. Cloudflare tunnel / edge setting CF-Connecting-IP beats spoofed X-Forwarded-For / Forwarded.
	reqCF := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", nil)
	reqCF.RemoteAddr = "127.0.0.1:40001"
	reqCF.Header.Set("CF-Connecting-IP", "203.0.113.88")
	reqCF.Header.Set("X-Forwarded-For", "1.2.3.4")
	reqCF.Header.Set("Forwarded", "for=5.6.7.8;proto=https")
	if got := ClientIP(reqCF); got != "203.0.113.88" {
		t.Fatalf("expected CF-Connecting-IP 203.0.113.88 to beat spoofed X-Forwarded-For, got %q", got)
	}

	// 3. Multi-tier trusted proxy chain (Cloudflare 10.0.0.1 -> Nginx 127.0.0.1):
	// X-Real-IP is trusted upstream proxy 10.0.0.1, so CF-Connecting-IP / XFF resolves real visitor!
	reqChainCF := httptest.NewRequest(http.MethodGet, "/", nil)
	reqChainCF.RemoteAddr = "127.0.0.1:40002"
	reqChainCF.Header.Set("X-Real-IP", "10.0.0.1")
	reqChainCF.Header.Set("CF-Connecting-IP", "198.51.100.44")
	reqChainCF.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.44, 10.0.0.1")
	if got := ClientIP(reqChainCF); got != "198.51.100.44" {
		t.Fatalf("expected visitor IP 198.51.100.44 through trusted proxy chain, got %q", got)
	}

	reqChainXFF := httptest.NewRequest(http.MethodGet, "/", nil)
	reqChainXFF.RemoteAddr = "127.0.0.1:40003"
	reqChainXFF.Header.Set("X-Real-IP", "10.0.0.1")
	reqChainXFF.Header.Set("X-Forwarded-For", "9.9.9.9, 198.51.100.77, 10.0.0.1")
	if got := ClientIP(reqChainXFF); got != "198.51.100.77" {
		t.Fatalf("expected rightmost untrusted XFF hop 198.51.100.77 when X-Real-IP is trusted proxy, got %q", got)
	}
}

