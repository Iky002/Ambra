package collections

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPhotoShareCookieTrustedProxyXForwardedProto(t *testing.T) {
	h := &Handler{}
	share := &photoShareRecord{
		Token:        "tok-share-1",
		PasswordHash: "hashed-secret-value",
	}
	now := time.Now().UTC().Unix()

	// 1. Trusted proxy IP (loopback) with X-Forwarded-Proto: https -> Secure=true
	trustedReq := httptest.NewRequest(http.MethodPost, "/api/public/photos/tok-share-1/unlock", nil)
	trustedReq.RemoteAddr = "127.0.0.1:54321"
	trustedReq.Header.Set("X-Forwarded-Proto", "https")
	trustedRec := httptest.NewRecorder()
	h.setShareAuthCookie(trustedRec, trustedReq, share, now)
	cookies := trustedRec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("expected Secure=true cookie from trusted proxy with X-Forwarded-Proto=https, got %+v", cookies)
	}

	// 2. Untrusted public IP spoofing X-Forwarded-Proto: https -> Secure=false
	untrustedReq := httptest.NewRequest(http.MethodPost, "/api/public/photos/tok-share-1/unlock", nil)
	untrustedReq.RemoteAddr = "198.51.100.42:54321"
	untrustedReq.Header.Set("X-Forwarded-Proto", "https")
	untrustedRec := httptest.NewRecorder()
	h.setShareAuthCookie(untrustedRec, untrustedReq, share, now)
	cookies = untrustedRec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Secure {
		t.Fatalf("expected Secure=false cookie from untrusted peer spoofing X-Forwarded-Proto=https, got %+v", cookies)
	}

	// 3. Direct TLS connection -> Secure=true regardless of peer IP
	tlsReq := httptest.NewRequest(http.MethodPost, "/api/public/photos/tok-share-1/unlock", nil)
	tlsReq.RemoteAddr = "198.51.100.42:54321"
	tlsReq.TLS = &tls.ConnectionState{}
	tlsRec := httptest.NewRecorder()
	h.setShareAuthCookie(tlsRec, tlsReq, share, now)
	cookies = tlsRec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("expected Secure=true cookie for direct TLS request, got %+v", cookies)
	}
}
