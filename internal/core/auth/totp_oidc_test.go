package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTOTP_RFC6238AndVerify(t *testing.T) {
	// RFC 6238 Appendix B SHA-1 test vector: ASCII "12345678901234567890"
	const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

	// T = 59s -> 8-digit 94287082 -> 6-digit 287082
	code, err := GenerateTOTPCode(rfcSecret, time.Unix(59, 0).UTC())
	if err != nil {
		t.Fatalf("GenerateTOTPCode failed: %v", err)
	}
	if code != "287082" {
		t.Fatalf("expected RFC 6238 code 287082, got %s", code)
	}

	// Secret generation
	sec1, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	sec2, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret 2: %v", err)
	}
	if len(sec1) != 32 || sec1 == sec2 || strings.Contains(sec1, "=") {
		t.Fatalf("unexpected generated secrets: %q / %q", sec1, sec2)
	}

	// OTPAuth URI
	uri := BuildOTPAuthURI("My Server", "alice@example.com", sec1)
	if !strings.HasPrefix(uri, "otpauth://totp/My%20Server:alice@example.com?") ||
		!strings.Contains(uri, "secret="+sec1) ||
		!strings.Contains(uri, "algorithm=SHA1&digits=6&period=30") {
		t.Fatalf("unexpected otpauth URI: %s", uri)
	}
	defURI := BuildOTPAuthURI("", "", sec1)
	if !strings.HasPrefix(defURI, "otpauth://totp/Ambra:user?") {
		t.Fatalf("unexpected default otpauth URI: %s", defURI)
	}

	// Verify +/- 1 step skew
	base := time.Unix(1_700_000_010, 0).UTC()
	curCode, err := GenerateTOTPCode(sec1, base)
	if err != nil {
		t.Fatal(err)
	}
	prevCode, _ := GenerateTOTPCode(sec1, base.Add(-30*time.Second))
	nextCode, _ := GenerateTOTPCode(sec1, base.Add(30*time.Second))
	farPast, _ := GenerateTOTPCode(sec1, base.Add(-90*time.Second))
	farFuture, _ := GenerateTOTPCode(sec1, base.Add(90*time.Second))

	if !VerifyTOTPCode(sec1, curCode, base) {
		t.Fatal("expected current TOTP code to verify")
	}
	if !VerifyTOTPCode(sec1, " "+curCode[:3]+" "+curCode[3:]+" ", base) {
		t.Fatal("expected spaced TOTP code to verify")
	}
	if !VerifyTOTPCode(sec1, prevCode, base) {
		t.Fatal("expected -30s skewed TOTP code to verify")
	}
	if !VerifyTOTPCode(sec1, nextCode, base) {
		t.Fatal("expected +30s skewed TOTP code to verify")
	}
	if farPast != curCode && farPast != prevCode && farPast != nextCode && VerifyTOTPCode(sec1, farPast, base) {
		t.Fatal("expected -90s TOTP code to fail")
	}
	if farFuture != curCode && farFuture != prevCode && farFuture != nextCode && VerifyTOTPCode(sec1, farFuture, base) {
		t.Fatal("expected +90s TOTP code to fail")
	}

	// Error and invalid input branches
	if _, err := GenerateTOTPCode("", base); err == nil {
		t.Fatal("expected error for empty secret")
	}
	if _, err := GenerateTOTPCode("!!!invalid!!!", base); err == nil {
		t.Fatal("expected error for invalid base32 secret")
	}
	if _, err := GenerateTOTPCode(sec1, time.Unix(-1, 0)); err == nil {
		t.Fatal("expected error for negative unix time")
	}
	if VerifyTOTPCode(sec1, "12345", base) || VerifyTOTPCode(sec1, "12345a", base) || VerifyTOTPCode("!!!", "123456", base) {
		t.Fatal("expected invalid code/secret to return false")
	}
}

func TestRecoveryCodes(t *testing.T) {
	plain, hashes, err := GenerateRecoveryCodes(0) // defaults to 8
	if err != nil {
		t.Fatalf("GenerateRecoveryCodes: %v", err)
	}
	if len(plain) != 8 || len(hashes) != 8 {
		t.Fatalf("expected 8 codes and hashes, got %d / %d", len(plain), len(hashes))
	}
	for i, c := range plain {
		if len(c) != 14 || c[4] != '-' || c[9] != '-' {
			t.Fatalf("unexpected recovery code format: %q", c)
		}
		if HashRecoveryCode(c) != hashes[i] {
			t.Fatalf("hash mismatch at %d", i)
		}
	}

	// Verify with lowercase and without dashes
	stripped := strings.ToLower(strings.ReplaceAll(plain[2], "-", ""))
	remaining, ok := VerifyRecoveryCode(stripped, hashes)
	if !ok {
		t.Fatal("expected recovery code to verify")
	}
	if len(remaining) != 7 {
		t.Fatalf("expected 7 remaining hashes, got %d", len(remaining))
	}

	// Reusing the same code must fail
	if _, ok := VerifyRecoveryCode(plain[2], remaining); ok {
		t.Fatal("expected reused recovery code to fail")
	}
	if _, ok := VerifyRecoveryCode("", remaining); ok {
		t.Fatal("expected empty code to fail")
	}
	if _, ok := VerifyRecoveryCode(plain[0], nil); ok {
		t.Fatal("expected nil hashes to fail")
	}
}

func TestOIDCConfigAndHelpers(t *testing.T) {
	def := DefaultOIDCConfig()
	if def.Enabled || def.Scopes != OIDCDefaultScopes {
		t.Fatalf("unexpected default OIDC config: %+v", def)
	}

	// Validation
	if err := ValidateOIDCConfig(def); err != nil {
		t.Fatalf("disabled default config should be valid: %v", err)
	}
	if err := ValidateOIDCConfig(OIDCConfig{Issuer: "ftp://bad.example.com"}); err == nil {
		t.Fatal("expected error for non-http Issuer")
	}
	if err := ValidateOIDCConfig(OIDCConfig{RedirectURL: "javascript:alert(1)"}); err == nil {
		t.Fatal("expected error for non-http RedirectURL")
	}
	if err := ValidateOIDCConfig(OIDCConfig{Enabled: true}); err == nil {
		t.Fatal("expected error when Enabled without Issuer")
	}
	if err := ValidateOIDCConfig(OIDCConfig{Enabled: true, Issuer: "https://idp.example.com"}); err == nil {
		t.Fatal("expected error when Enabled without ClientID")
	}
	if err := ValidateOIDCConfig(OIDCConfig{Enabled: true, Issuer: "https://idp.example.com", ClientID: "cid"}); err == nil {
		t.Fatal("expected error when Enabled without RedirectURL")
	}
	validCfg := OIDCConfig{
		Enabled:      true,
		ProviderName: "Authentik",
		Issuer:       "https://idp.example.com/application/o/ambra/",
		ClientID:     "cid",
		ClientSecret: "super-secret",
		RedirectURL:  "https://ambra.example.com/api/auth/oidc/callback",
		Scopes:       OIDCDefaultScopes,
	}
	if err := ValidateOIDCConfig(validCfg); err != nil {
		t.Fatalf("expected valid OIDC config, got %v", err)
	}
	if masked := validCfg.MaskSecret(); masked.ClientSecret != OIDCMaskedSecret {
		t.Fatalf("expected masked secret, got %q", masked.ClientSecret)
	}

	// MergeOIDCSecret: preserve on same host + https
	sameHost := MergeOIDCSecret(validCfg, OIDCConfig{
		Enabled:      true,
		Issuer:       "https://idp.example.com/other-path",
		ClientID:     "cid",
		ClientSecret: OIDCMaskedSecret,
		RedirectURL:  validCfg.RedirectURL,
	})
	if sameHost.ClientSecret != "super-secret" || sameHost.Scopes != OIDCDefaultScopes || sameHost.ProviderName != "SSO" {
		t.Fatalf("expected preserved secret & defaults, got %+v", sameHost)
	}

	// Clear secret on Issuer host change
	diffHost := MergeOIDCSecret(validCfg, OIDCConfig{
		Enabled:      true,
		Issuer:       "https://evil.example.com/",
		ClientID:     "cid",
		ClientSecret: OIDCMaskedSecret,
		RedirectURL:  validCfg.RedirectURL,
	})
	if diffHost.ClientSecret != "" {
		t.Fatalf("expected secret cleared on host change, got %q", diffHost.ClientSecret)
	}

	// Clear secret on https -> http downgrade
	downgraded := MergeOIDCSecret(validCfg, OIDCConfig{
		Enabled:      true,
		Issuer:       "http://idp.example.com/application/o/ambra/",
		ClientID:     "cid",
		ClientSecret: OIDCMaskedSecret,
		RedirectURL:  validCfg.RedirectURL,
	})
	if downgraded.ClientSecret != "" {
		t.Fatalf("expected secret cleared on https->http downgrade, got %q", downgraded.ClientSecret)
	}

	// PKCE & random token
	tok, err := GenerateRandomURLToken(0)
	if err != nil || len(tok) < 32 {
		t.Fatalf("unexpected random token: %q, err=%v", tok, err)
	}
	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(verifier))
	expectedChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if challenge != expectedChallenge {
		t.Fatalf("PKCE challenge mismatch: got %q, want %q", challenge, expectedChallenge)
	}

	// Candidate usernames
	if got := OIDCCandidateUsernames(nil); got != nil {
		t.Fatalf("expected nil for nil userinfo, got %v", got)
	}
	cands := OIDCCandidateUsernames(&OIDCUserInfo{
		PreferredUsername: "alice",
		Email:             "ALICE",
		Sub:               "sub-123",
	})
	if len(cands) != 2 || cands[0] != "alice" || cands[1] != "sub-123" {
		t.Fatalf("unexpected candidate usernames: %v", cands)
	}
	ctrlCands := OIDCCandidateUsernames(&OIDCUserInfo{
		PreferredUsername: "bad\nname",
		Email:             "bob@example.com",
	})
	if len(ctrlCands) != 1 || ctrlCands[0] != "bob@example.com" {
		t.Fatalf("expected control-char username filtered, got %v", ctrlCands)
	}
}

func TestOIDCClientRoundTrips(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(OIDCDiscovery{
				Issuer:                srv.URL,
				AuthorizationEndpoint: srv.URL + "/authorize",
				TokenEndpoint:         srv.URL + "/token",
				UserInfoEndpoint:      srv.URL + "/userinfo",
			})
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if r.FormValue("code") == "bad-code" {
				http.Error(w, "invalid_grant", http.StatusBadRequest)
				return
			}
			if r.FormValue("code") == "empty-tok" {
				_ = json.NewEncoder(w).Encode(OIDCTokenResponse{})
				return
			}
			_ = json.NewEncoder(w).Encode(OIDCTokenResponse{
				AccessToken: "at-123",
				TokenType:   "Bearer",
			})
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer at-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(OIDCUserInfo{
				Sub:               "sub-1",
				PreferredUsername: "oidcuser",
				Email:             "oidcuser@example.com",
			})
		case "/bad-json/.well-known/openid-configuration":
			_, _ = w.Write([]byte("{not-json"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	client := srv.Client()

	doc, err := FetchOIDCDiscovery(ctx, client, srv.URL)
	if err != nil {
		t.Fatalf("FetchOIDCDiscovery: %v", err)
	}
	if doc.TokenEndpoint != srv.URL+"/token" {
		t.Fatalf("unexpected discovery doc: %+v", doc)
	}

	cfg := OIDCConfig{
		ClientID:     "ambra",
		ClientSecret: "sec",
		RedirectURL:  "https://ambra.local/api/auth/oidc/callback",
	}
	tok, err := ExchangeOIDCCode(ctx, client, doc.TokenEndpoint, cfg, "good-code", "verifier-1")
	if err != nil || tok.AccessToken != "at-123" {
		t.Fatalf("ExchangeOIDCCode failed: tok=%+v err=%v", tok, err)
	}

	info, err := FetchOIDCUserInfo(ctx, client, doc.UserInfoEndpoint, tok.AccessToken)
	if err != nil || info.PreferredUsername != "oidcuser" {
		t.Fatalf("FetchOIDCUserInfo failed: info=%+v err=%v", info, err)
	}

	// Error paths
	if _, err := FetchOIDCDiscovery(ctx, client, "ftp://bad"); err == nil {
		t.Fatal("expected error for bad issuer scheme")
	}
	if _, err := FetchOIDCDiscovery(ctx, client, srv.URL+"/missing"); err == nil {
		t.Fatal("expected error for 404 discovery")
	}
	if _, err := FetchOIDCDiscovery(ctx, client, srv.URL+"/bad-json"); err == nil {
		t.Fatal("expected error for malformed discovery JSON")
	}
	if _, err := ExchangeOIDCCode(ctx, client, doc.TokenEndpoint, cfg, "bad-code", "v"); err == nil {
		t.Fatal("expected error for HTTP 400 token exchange")
	}
	if _, err := ExchangeOIDCCode(ctx, client, doc.TokenEndpoint, cfg, "empty-tok", "v"); err == nil {
		t.Fatal("expected error for empty access_token")
	}
	if _, err := ExchangeOIDCCode(ctx, client, "ftp://bad", cfg, "c", "v"); err == nil {
		t.Fatal("expected error for invalid token endpoint")
	}
	if _, err := FetchOIDCUserInfo(ctx, client, doc.UserInfoEndpoint, "wrong-token"); err == nil {
		t.Fatal("expected error for 401 userinfo")
	}
	if _, err := FetchOIDCUserInfo(ctx, client, "ftp://bad", "at-123"); err == nil {
		t.Fatal("expected error for invalid userinfo endpoint")
	}
	// Default client (no loopback) blocks loopback URL
	if _, err := FetchOIDCDiscovery(ctx, nil, srv.URL); err == nil {
		t.Fatal("expected default safe HTTP client to block loopback")
	}
}

func TestVerifyTOTPCodeStepAndSharedClient(t *testing.T) {
	sec, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_010, 0).UTC()
	baseStep := base.Unix() / totpPeriodSeconds

	prevCode, _ := GenerateTOTPCode(sec, base.Add(-30*time.Second))
	curCode, _ := GenerateTOTPCode(sec, base)
	nextCode, _ := GenerateTOTPCode(sec, base.Add(30*time.Second))

	if step, ok := VerifyTOTPCodeStep(sec, prevCode, base); !ok || step != baseStep-1 {
		t.Fatalf("expected step %d for -30s code, got step=%d ok=%v", baseStep-1, step, ok)
	}
	if step, ok := VerifyTOTPCodeStep(sec, curCode, base); !ok || step != baseStep {
		t.Fatalf("expected step %d for current code, got step=%d ok=%v", baseStep, step, ok)
	}
	if step, ok := VerifyTOTPCodeStep(sec, nextCode, base); !ok || step != baseStep+1 {
		t.Fatalf("expected step %d for +30s code, got step=%d ok=%v", baseStep+1, step, ok)
	}
	if _, ok := VerifyTOTPCodeStep(sec, "abcdef", base); ok {
		t.Fatal("expected non-digit code to fail")
	}

	// Shared default OIDC HTTP client returns the exact same instance
	c1 := DefaultOIDCClient()
	c2 := DefaultOIDCClient()
	if c1 == nil || c1 != c2 {
		t.Fatalf("expected DefaultOIDCClient to return a single shared instance, got %p vs %p", c1, c2)
	}

	// OIDCSubjectBindingKey normalization and separation
	k1 := OIDCSubjectBindingKey("https://idp.example.com/", "sub-123")
	k2 := OIDCSubjectBindingKey("https://idp.example.com", "sub-123")
	k3 := OIDCSubjectBindingKey("https://other.example.com", "sub-123")
	k4 := OIDCSubjectBindingKey("https://idp.example.com", "sub-456")
	if k1 != k2 || k1 == k3 || k1 == k4 || len(k1) != 64 {
		t.Fatalf("unexpected OIDCSubjectBindingKey results: %q %q %q %q", k1, k2, k3, k4)
	}
}

func TestOIDCDiscovery_CacheSingleflightAndValidation(t *testing.T) {
	ClearOIDCDiscoveryCache()
	defer ClearOIDCDiscoveryCache()

	var hits int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			hits++
			_ = json.NewEncoder(w).Encode(OIDCDiscovery{
				Issuer:                srv.URL,
				AuthorizationEndpoint: srv.URL + "/auth",
				TokenEndpoint:         srv.URL + "/token",
				UserInfoEndpoint:      srv.URL + "/userinfo",
			})
		case "/mismatch/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(OIDCDiscovery{
				Issuer:                "https://wrong-issuer.example.com",
				AuthorizationEndpoint: srv.URL + "/auth",
				TokenEndpoint:         srv.URL + "/token",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	doc1, err := FetchOIDCDiscovery(ctx, srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("first discovery failed: %v", err)
	}
	doc2, err := FetchOIDCDiscovery(ctx, srv.Client(), srv.URL+"/")
	if err != nil {
		t.Fatalf("second discovery failed: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected discovery to be cached (1 upstream hit), got %d", hits)
	}
	if doc1.TokenEndpoint != doc2.TokenEndpoint {
		t.Fatalf("cached discovery mismatch: %+v vs %+v", doc1, doc2)
	}

	// Invalidate cache forces refetch
	InvalidateOIDCDiscoveryCache(srv.URL)
	if _, err := FetchOIDCDiscovery(ctx, srv.Client(), srv.URL); err != nil {
		t.Fatalf("refetch after invalidate failed: %v", err)
	}
	if hits != 2 {
		t.Fatalf("expected 2 hits after cache invalidation, got %d", hits)
	}

	// Issuer mismatch rejected
	if _, err := FetchOIDCDiscovery(ctx, srv.Client(), srv.URL+"/mismatch"); err == nil {
		t.Fatal("expected error for discovery issuer mismatch")
	}

	// HTTPS issuer must reject http:// endpoints (downgrade protection)
	var tlsSrv *httptest.Server
	tlsMode := "auth_http"
	tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc := OIDCDiscovery{
			Issuer:                tlsSrv.URL,
			AuthorizationEndpoint: tlsSrv.URL + "/auth",
			TokenEndpoint:         tlsSrv.URL + "/token",
			UserInfoEndpoint:      tlsSrv.URL + "/userinfo",
		}
		switch tlsMode {
		case "auth_http":
			doc.AuthorizationEndpoint = "http://downgrade.example.com/auth"
		case "token_http":
			doc.TokenEndpoint = "http://downgrade.example.com/token"
		case "userinfo_http":
			doc.UserInfoEndpoint = "http://downgrade.example.com/userinfo"
		}
		_ = json.NewEncoder(w).Encode(doc)
	}))
	defer tlsSrv.Close()

	for _, mode := range []string{"auth_http", "token_http", "userinfo_http"} {
		tlsMode = mode
		ClearOIDCDiscoveryCache()
		if _, err := FetchOIDCDiscovery(ctx, tlsSrv.Client(), tlsSrv.URL); err == nil {
			t.Fatalf("[%s] expected HTTPS downgrade error, got nil", mode)
		}
	}
	tlsMode = "ok"
	ClearOIDCDiscoveryCache()
	if doc, err := FetchOIDCDiscovery(ctx, tlsSrv.Client(), tlsSrv.URL); err != nil || doc.Issuer != tlsSrv.URL {
		t.Fatalf("expected valid HTTPS discovery to succeed, got doc=%+v err=%v", doc, err)
	}
}
