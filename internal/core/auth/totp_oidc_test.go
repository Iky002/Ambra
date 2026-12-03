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
