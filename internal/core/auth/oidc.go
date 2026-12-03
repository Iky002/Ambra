package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
)

const (
	OIDCConfigKey     = "auth:oidc_config"
	OIDCDefaultScopes = "openid profile email"
	OIDCMaskedSecret  = "********"
	maxOIDCRespBytes  = 1 << 20 // 1 MiB
)

// OIDCConfig holds the server-wide OpenID Connect / OAuth2 SSO configuration.
type OIDCConfig struct {
	Enabled        bool   `json:"Enabled"`
	ProviderName   string `json:"ProviderName"`
	Issuer         string `json:"Issuer"`
	ClientID       string `json:"ClientID"`
	ClientSecret   string `json:"ClientSecret,omitempty"`
	RedirectURL    string `json:"RedirectURL"`
	Scopes         string `json:"Scopes"`
	AutoCreateUser bool   `json:"AutoCreateUser"`
}

// OIDCDiscovery represents the subset of /.well-known/openid-configuration needed for auth code + PKCE.
type OIDCDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserInfoEndpoint      string `json:"userinfo_endpoint"`
}

// OIDCTokenResponse represents the OAuth2 token endpoint JSON response.
type OIDCTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	IDToken     string `json:"id_token,omitempty"`
	ExpiresIn   int    `json:"expires_in,omitempty"`
}

// OIDCUserInfo represents standard claims returned from the OIDC userinfo endpoint.
type OIDCUserInfo struct {
	Sub               string `json:"sub"`
	PreferredUsername string `json:"preferred_username"`
	Name              string `json:"name"`
	Email             string `json:"email"`
}

// DefaultOIDCConfig returns the default disabled OIDC configuration.
func DefaultOIDCConfig() OIDCConfig {
	return OIDCConfig{
		Enabled:      false,
		ProviderName: "SSO",
		Scopes:       OIDCDefaultScopes,
	}
}

// MaskSecret returns a copy of cfg with ClientSecret replaced by OIDCMaskedSecret when configured.
func (c OIDCConfig) MaskSecret() OIDCConfig {
	out := c
	if strings.TrimSpace(out.ClientSecret) != "" {
		out.ClientSecret = OIDCMaskedSecret
	}
	return out
}

func validateHTTPURL(raw, fieldName string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid %s URL", fieldName)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return nil, fmt.Errorf("%s must be an http or https URL with a host", fieldName)
	}
	return u, nil
}

// ValidateOIDCConfig validates an OIDC configuration before persistence.
func ValidateOIDCConfig(cfg OIDCConfig) error {
	if strings.TrimSpace(cfg.Issuer) != "" {
		if _, err := validateHTTPURL(cfg.Issuer, "Issuer"); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.RedirectURL) != "" {
		if _, err := validateHTTPURL(cfg.RedirectURL, "RedirectURL"); err != nil {
			return err
		}
	}
	if cfg.Enabled {
		if strings.TrimSpace(cfg.Issuer) == "" {
			return errors.New("Issuer is required when OIDC is enabled")
		}
		if strings.TrimSpace(cfg.ClientID) == "" {
			return errors.New("ClientID is required when OIDC is enabled")
		}
		if strings.TrimSpace(cfg.RedirectURL) == "" {
			return errors.New("RedirectURL is required when OIDC is enabled")
		}
	}
	return nil
}

// MergeOIDCSecret normalizes incoming OIDC config and preserves existing.ClientSecret when
// OIDCMaskedSecret is submitted, UNLESS the Issuer host changed or scheme was downgraded https -> http.
func MergeOIDCSecret(existing, incoming OIDCConfig) OIDCConfig {
	out := incoming
	out.ProviderName = strings.TrimSpace(out.ProviderName)
	out.Issuer = strings.TrimSpace(out.Issuer)
	out.ClientID = strings.TrimSpace(out.ClientID)
	out.RedirectURL = strings.TrimSpace(out.RedirectURL)
	out.Scopes = strings.TrimSpace(out.Scopes)
	if out.Scopes == "" {
		out.Scopes = OIDCDefaultScopes
	}
	if out.ProviderName == "" {
		out.ProviderName = "SSO"
	}

	if out.ClientSecret == OIDCMaskedSecret {
		oldURL, oldErr := url.Parse(strings.TrimSpace(existing.Issuer))
		newURL, newErr := url.Parse(out.Issuer)
		hostChanged := oldErr != nil || newErr != nil || !strings.EqualFold(oldURL.Host, newURL.Host)
		downgraded := oldErr == nil && newErr == nil &&
			strings.EqualFold(oldURL.Scheme, "https") && strings.EqualFold(newURL.Scheme, "http")
		if hostChanged || downgraded {
			out.ClientSecret = ""
		} else {
			out.ClientSecret = existing.ClientSecret
		}
	}
	return out
}

// GenerateRandomURLToken returns a URL-safe base64-encoded random token of numBytes entropy.
func GenerateRandomURLToken(numBytes int) (string, error) {
	if numBytes <= 0 {
		numBytes = 32
	}
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// GeneratePKCE generates a PKCE code_verifier and its S256 code_challenge per RFC 7636.
func GeneratePKCE() (verifier, challenge string, err error) {
	verifier, err = GenerateRandomURLToken(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func defaultOIDCClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return netutil.NewSafeHTTPClientNoLoopback(15*time.Second, true)
}

// FetchOIDCDiscovery fetches and validates <issuer>/.well-known/openid-configuration.
func FetchOIDCDiscovery(ctx context.Context, client *http.Client, issuer string) (*OIDCDiscovery, error) {
	if _, err := validateHTTPURL(issuer, "Issuer"); err != nil {
		return nil, err
	}
	wellKnown := strings.TrimRight(strings.TrimSpace(issuer), "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, fmt.Errorf("build discovery request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := defaultOIDCClient(client).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch OIDC discovery: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OIDC discovery returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCRespBytes))
	if err != nil {
		return nil, fmt.Errorf("read OIDC discovery: %w", err)
	}
	var doc OIDCDiscovery
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode OIDC discovery: %w", err)
	}
	if _, err := validateHTTPURL(doc.AuthorizationEndpoint, "authorization_endpoint"); err != nil {
		return nil, err
	}
	if _, err := validateHTTPURL(doc.TokenEndpoint, "token_endpoint"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(doc.UserInfoEndpoint) != "" {
		if _, err := validateHTTPURL(doc.UserInfoEndpoint, "userinfo_endpoint"); err != nil {
			return nil, err
		}
	}
	return &doc, nil
}

// ExchangeOIDCCode exchanges an authorization code + PKCE verifier at the OIDC token endpoint.
func ExchangeOIDCCode(ctx context.Context, client *http.Client, tokenEndpoint string, cfg OIDCConfig, code, codeVerifier string) (*OIDCTokenResponse, error) {
	if _, err := validateHTTPURL(tokenEndpoint, "token_endpoint"); err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", cfg.RedirectURL)
	form.Set("client_id", cfg.ClientID)
	if codeVerifier != "" {
		form.Set("code_verifier", codeVerifier)
	}
	if cfg.ClientSecret != "" {
		form.Set("client_secret", cfg.ClientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := defaultOIDCClient(client).Do(req)
	if err != nil {
		return nil, fmt.Errorf("exchange OIDC code: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OIDC token endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCRespBytes))
	if err != nil {
		return nil, fmt.Errorf("read OIDC token response: %w", err)
	}
	var tok OIDCTokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode OIDC token response: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, errors.New("OIDC token response missing access_token")
	}
	return &tok, nil
}

// FetchOIDCUserInfo fetches claims from the OIDC userinfo endpoint using the Bearer access token.
func FetchOIDCUserInfo(ctx context.Context, client *http.Client, userInfoEndpoint, accessToken string) (*OIDCUserInfo, error) {
	if _, err := validateHTTPURL(userInfoEndpoint, "userinfo_endpoint"); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build userinfo request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := defaultOIDCClient(client).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch OIDC userinfo: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OIDC userinfo endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCRespBytes))
	if err != nil {
		return nil, fmt.Errorf("read OIDC userinfo: %w", err)
	}
	var info OIDCUserInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("decode OIDC userinfo: %w", err)
	}
	return &info, nil
}

// OIDCCandidateUsernames returns ordered, sanitized candidate usernames from OIDC userinfo claims.
func OIDCCandidateUsernames(info *OIDCUserInfo) []string {
	if info == nil {
		return nil
	}
	raw := []string{info.PreferredUsername, info.Email, info.Sub}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, c := range raw {
		c = strings.TrimSpace(c)
		if c == "" || ContainsControlChar(c) {
			continue
		}
		key := strings.ToLower(c)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}
