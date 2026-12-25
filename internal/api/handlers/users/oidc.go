package users

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	oidcStateTTL          = 10 * time.Minute
	oidcMaxStates         = 500
	oidcExchangeTTL       = 60 * time.Second
	oidcMaxExchange       = 500
	oidcSessionCookieName = "ambra_oidc_session"
	oidcSessionCookieMax  = int(oidcStateTTL / time.Second)
)

type oidcPendingState struct {
	CodeVerifier     string
	Nonce            string
	SessionToken     string
	Issuer           string
	ClientID         string
	RedirectURL      string
	TokenEndpoint    string
	UserInfoEndpoint string
	ExpiresAt        time.Time
}

type oidcExchangeEntry struct {
	UserID       string
	ClientInfo   auth.ClientInfo
	SessionToken string
	ExpiresAt    time.Time
}

// SetOIDCHTTPClient overrides the HTTP client used for OIDC discovery, token exchange, and userinfo
// requests (intended for unit tests with httptest.NewServer).
func (h *Handler) SetOIDCHTTPClient(c *http.Client) {
	h.oidcMu.Lock()
	h.oidcHTTPClient = c
	h.oidcMu.Unlock()
}

func (h *Handler) getOIDCHTTPClient() *http.Client {
	h.oidcMu.Lock()
	c := h.oidcHTTPClient
	h.oidcMu.Unlock()
	if c != nil {
		return c
	}
	return auth.DefaultOIDCClient()
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	remoteHost := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remoteHost); err == nil {
		remoteHost = host
	}
	remoteHost = strings.Trim(remoteHost, "[]")
	remoteIP, err := netip.ParseAddr(remoteHost)
	if err != nil || !netutil.IsTrustedProxyIP(remoteIP.WithZone("").Unmap()) {
		return false
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = strings.TrimSpace(proto[:idx])
	}
	return strings.EqualFold(proto, "https")
}

func readOIDCSessionCookie(r *http.Request) string {
	c, err := r.Cookie(oidcSessionCookieName)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(c.Value)
}

func constantTimeEqualNonEmpty(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (h *Handler) loadOIDCConfig(ctx context.Context) (auth.OIDCConfig, error) {
	cfg := auth.DefaultOIDCConfig()
	if h.userRepo == nil {
		return cfg, nil
	}
	raw, err := h.userRepo.GetServerConfig(ctx, auth.OIDCConfigKey)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			return cfg, nil
		}
		return cfg, err
	}
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return auth.DefaultOIDCConfig(), nil
	}
	if strings.TrimSpace(cfg.Scopes) == "" {
		cfg.Scopes = auth.OIDCDefaultScopes
	}
	if strings.TrimSpace(cfg.ProviderName) == "" {
		cfg.ProviderName = "SSO"
	}
	return cfg, nil
}

func (h *Handler) saveOIDCConfig(ctx context.Context, cfg auth.OIDCConfig) error {
	if h.userRepo == nil {
		return nil
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return h.userRepo.SetServerConfig(ctx, auth.OIDCConfigKey, string(b))
}

func (h *Handler) loadOIDCBindingsLocked(ctx context.Context) (map[string]string, error) {
	if h.userRepo == nil {
		return map[string]string{}, nil
	}
	raw, err := h.userRepo.GetServerConfig(ctx, auth.OIDCBindingsKey)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var bindings map[string]string
	if err := json.Unmarshal([]byte(raw), &bindings); err != nil {
		return nil, err
	}
	if bindings == nil {
		return map[string]string{}, nil
	}
	return bindings, nil
}

func (h *Handler) saveOIDCBindingsLocked(ctx context.Context, bindings map[string]string) error {
	if h.userRepo == nil {
		return nil
	}
	if bindings == nil {
		bindings = map[string]string{}
	}
	b, err := json.Marshal(bindings)
	if err != nil {
		return err
	}
	return h.userRepo.SetServerConfig(ctx, auth.OIDCBindingsKey, string(b))
}

// PruneOIDCBindingsForUser removes any persisted OIDC subject bindings linked to userID.
func (h *Handler) PruneOIDCBindingsForUser(ctx context.Context, userID string) {
	if h == nil {
		return
	}
	normID := guid.Normalize(userID)
	if normID == "" || h.userRepo == nil {
		return
	}
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	bindings, err := h.loadOIDCBindingsLocked(ctx)
	if err != nil || len(bindings) == 0 {
		return
	}
	changed := false
	for k, uid := range bindings {
		if guid.Normalize(uid) == normID {
			delete(bindings, k)
			changed = true
		}
	}
	if changed {
		_ = h.saveOIDCBindingsLocked(ctx, bindings)
	}
}

func verifyOIDCIDTokenNonce(idToken, expectedNonce string) error {
	parts := strings.Split(strings.TrimSpace(idToken), ".")
	if len(parts) != 3 || parts[1] == "" {
		return errors.New("malformed OIDC id_token")
	}
	payloadB64 := strings.TrimRight(parts[1], "=")
	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return errors.New("invalid OIDC id_token payload encoding")
	}
	var claims struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return errors.New("invalid OIDC id_token payload JSON")
	}
	if expectedNonce != "" || claims.Nonce != "" {
		if !constantTimeEqualNonEmpty(claims.Nonce, expectedNonce) {
			return errors.New("OIDC id_token nonce mismatch")
		}
	}
	return nil
}

func (h *Handler) createUniqueOIDCUserWithHash(ctx context.Context, candidates []string, passwordHash string) (*sqlite.UserRecord, error) {
	for _, cand := range candidates {
		u, err := h.authSvc.CreateUserWithPasswordHash(ctx, cand, passwordHash, false)
		if err == nil {
			return u, nil
		}
		if !errors.Is(err, auth.ErrUserExists) {
			return nil, err
		}
	}
	base := candidates[0]
	for i := 0; i < 5; i++ {
		suffix, err := auth.GenerateRandomURLToken(6)
		if err != nil {
			return nil, err
		}
		if len(suffix) > 6 {
			suffix = suffix[:6]
		}
		u, err := h.authSvc.CreateUserWithPasswordHash(ctx, base+"_"+suffix, passwordHash, false)
		if err == nil {
			return u, nil
		}
		if !errors.Is(err, auth.ErrUserExists) {
			return nil, err
		}
	}
	return nil, auth.ErrUserExists
}

// GetOIDCConfig handles GET /api/admin/auth/oidc (admin-only).
func (h *Handler) GetOIDCConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	cfg, err := h.loadOIDCConfig(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC config")
		return
	}
	httpx.JSON(w, http.StatusOK, cfg.MaskSecret())
}

// UpdateOIDCConfig handles POST /api/admin/auth/oidc (admin-only).
func (h *Handler) UpdateOIDCConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var incoming auth.OIDCConfig
	if err := httpx.DecodeJSONLimit(r, &incoming, 64<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()

	existing, err := h.loadOIDCConfig(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load existing OIDC config")
		return
	}
	merged := auth.MergeOIDCSecret(existing, incoming)
	if err := auth.ValidateOIDCConfig(merged); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.saveOIDCConfig(r.Context(), merged); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to save OIDC config")
		return
	}
	if existing.Issuer != "" {
		auth.InvalidateOIDCDiscoveryCache(existing.Issuer)
	}
	if merged.Issuer != "" {
		auth.InvalidateOIDCDiscoveryCache(merged.Issuer)
	}
	httpx.JSON(w, http.StatusOK, merged.MaskSecret())
}

// GetOIDCStatus handles GET /api/auth/oidc/status (public).
func (h *Handler) GetOIDCStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	cfg, err := h.loadOIDCConfig(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC status")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"Enabled":      cfg.Enabled,
		"ProviderName": cfg.ProviderName,
	})
}

func (h *Handler) storeOIDCState(state string, pending oidcPendingState, now time.Time) {
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	if h.oidcStates == nil {
		h.oidcStates = make(map[string]oidcPendingState)
	}
	for k, v := range h.oidcStates {
		if !now.Before(v.ExpiresAt) {
			delete(h.oidcStates, k)
		}
	}
	for len(h.oidcStates) >= oidcMaxStates {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range h.oidcStates {
			if oldestKey == "" || v.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(h.oidcStates, oldestKey)
	}
	h.oidcStates[state] = pending
}

func (h *Handler) consumeOIDCState(state, sessionToken string, now time.Time) (oidcPendingState, bool) {
	state = strings.TrimSpace(state)
	if state == "" {
		return oidcPendingState{}, false
	}
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	if h.oidcStates == nil {
		return oidcPendingState{}, false
	}
	st, ok := h.oidcStates[state]
	if !ok {
		return oidcPendingState{}, false
	}
	if !now.Before(st.ExpiresAt) {
		delete(h.oidcStates, state)
		return oidcPendingState{}, false
	}
	if !constantTimeEqualNonEmpty(sessionToken, st.SessionToken) {
		return oidcPendingState{}, false
	}
	delete(h.oidcStates, state)
	return st, true
}

func (h *Handler) storeOIDCExchangeCode(code, sessionToken, userID string, clientInfo auth.ClientInfo, now time.Time) {
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	if h.oidcCodes == nil {
		h.oidcCodes = make(map[string]oidcExchangeEntry)
	}
	for k, v := range h.oidcCodes {
		if !now.Before(v.ExpiresAt) {
			delete(h.oidcCodes, k)
		}
	}
	for len(h.oidcCodes) >= oidcMaxExchange {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range h.oidcCodes {
			if oldestKey == "" || v.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(h.oidcCodes, oldestKey)
	}
	h.oidcCodes[code] = oidcExchangeEntry{
		UserID:       userID,
		ClientInfo:   clientInfo,
		SessionToken: sessionToken,
		ExpiresAt:    now.Add(oidcExchangeTTL),
	}
}

func (h *Handler) consumeOIDCExchangeCode(code, sessionToken string, now time.Time) (oidcExchangeEntry, bool) {
	code = strings.TrimSpace(code)
	if code == "" {
		return oidcExchangeEntry{}, false
	}
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	if h.oidcCodes == nil {
		return oidcExchangeEntry{}, false
	}
	entry, ok := h.oidcCodes[code]
	if !ok {
		return oidcExchangeEntry{}, false
	}
	if !now.Before(entry.ExpiresAt) {
		delete(h.oidcCodes, code)
		return oidcExchangeEntry{}, false
	}
	if !constantTimeEqualNonEmpty(sessionToken, entry.SessionToken) {
		return oidcExchangeEntry{}, false
	}
	delete(h.oidcCodes, code)
	return entry, true
}

// OIDCLogin handles GET /api/auth/oidc/login (public, IP rate limited).
func (h *Handler) OIDCLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	isLocal := netutil.IsLocalOrLANRequest(r)
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
		return
	}
	now := h.now()
	ip := netutil.ClientIP(r)
	if !h.checkAuthRateLimit(ip, now) {
		httpx.Error(w, http.StatusTooManyRequests, "Too many authentication attempts")
		return
	}

	cfg, err := h.loadOIDCConfig(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC config")
		return
	}
	if !cfg.Enabled {
		httpx.Error(w, http.StatusNotFound, "OIDC authentication is not enabled")
		return
	}

	doc, err := auth.FetchOIDCDiscovery(r.Context(), h.getOIDCHTTPClient(), cfg.Issuer)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "failed to discover OIDC provider")
		return
	}

	verifier, challenge, err := auth.GeneratePKCE()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate PKCE challenge")
		return
	}
	state, err := auth.GenerateRandomURLToken(24)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate OIDC state")
		return
	}
	nonce, err := auth.GenerateRandomURLToken(24)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate OIDC nonce")
		return
	}
	sessionToken, err := auth.GenerateRandomURLToken(32)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate OIDC session binding token")
		return
	}

	h.storeOIDCState(state, oidcPendingState{
		CodeVerifier:     verifier,
		Nonce:            nonce,
		SessionToken:     sessionToken,
		Issuer:           cfg.Issuer,
		ClientID:         cfg.ClientID,
		RedirectURL:      cfg.RedirectURL,
		TokenEndpoint:    doc.TokenEndpoint,
		UserInfoEndpoint: doc.UserInfoEndpoint,
		ExpiresAt:        now.Add(oidcStateTTL),
	}, now)

	authURL, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "invalid OIDC authorization endpoint")
		return
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", cfg.RedirectURL)
	q.Set("scope", cfg.Scopes)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	authURL.RawQuery = q.Encode()

	http.SetCookie(w, &http.Cookie{
		Name:     oidcSessionCookieName,
		Value:    sessionToken,
		Path:     "/",
		MaxAge:   oidcSessionCookieMax,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, authURL.String(), http.StatusFound)
}

// OIDCCallback handles GET /api/auth/oidc/callback (public, IP rate limited).
func (h *Handler) OIDCCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	isLocal := netutil.IsLocalOrLANRequest(r)
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
		return
	}
	now := h.now()
	ip := netutil.ClientIP(r)
	if !h.checkAuthRateLimit(ip, now) {
		httpx.Error(w, http.StatusTooManyRequests, "Too many authentication attempts")
		return
	}

	if errParam := strings.TrimSpace(r.URL.Query().Get("error")); errParam != "" {
		httpx.Error(w, http.StatusBadRequest, "OIDC authentication failed: "+errParam)
		return
	}

	state := strings.TrimSpace(r.URL.Query().Get("state"))
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if state == "" || code == "" {
		httpx.Error(w, http.StatusBadRequest, "missing OIDC state or code")
		return
	}

	cookieToken := readOIDCSessionCookie(r)
	pending, ok := h.consumeOIDCState(state, cookieToken, now)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "invalid or expired OIDC state")
		return
	}

	cfg, err := h.loadOIDCConfig(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC config")
		return
	}
	if !cfg.Enabled {
		httpx.Error(w, http.StatusNotFound, "OIDC authentication is not enabled")
		return
	}

	normCfgIssuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	normPendingIssuer := strings.TrimRight(strings.TrimSpace(pending.Issuer), "/")
	if normPendingIssuer == "" || normCfgIssuer != normPendingIssuer {
		httpx.Error(w, http.StatusBadRequest, "OIDC provider configuration changed during login")
		return
	}

	exchangeCfg := cfg
	exchangeCfg.Issuer = pending.Issuer
	exchangeCfg.ClientID = pending.ClientID
	exchangeCfg.RedirectURL = pending.RedirectURL

	client := h.getOIDCHTTPClient()
	tokResp, err := auth.ExchangeOIDCCode(r.Context(), client, pending.TokenEndpoint, exchangeCfg, code, pending.CodeVerifier)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "failed to exchange OIDC authorization code")
		return
	}
	if strings.TrimSpace(tokResp.IDToken) != "" {
		if err := verifyOIDCIDTokenNonce(tokResp.IDToken, pending.Nonce); err != nil {
			httpx.Error(w, http.StatusUnauthorized, err.Error())
			return
		}
	}

	if strings.TrimSpace(pending.UserInfoEndpoint) == "" {
		httpx.Error(w, http.StatusBadGateway, "OIDC provider missing userinfo_endpoint")
		return
	}
	userInfo, err := auth.FetchOIDCUserInfo(r.Context(), client, pending.UserInfoEndpoint, tokResp.AccessToken)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "failed to fetch OIDC user info")
		return
	}

	sub := strings.TrimSpace(userInfo.Sub)
	if sub == "" {
		httpx.Error(w, http.StatusBadGateway, "OIDC userinfo missing sub claim")
		return
	}
	bindingKey := auth.OIDCSubjectBindingKey(pending.Issuer, sub)

	h.oidcMu.Lock()
	bindings, bindErr := h.loadOIDCBindingsLocked(r.Context())
	if bindErr != nil {
		h.oidcMu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC user bindings")
		return
	}

	var matchedUser *sqlite.UserRecord
	if boundUserID, exists := bindings[bindingKey]; exists && strings.TrimSpace(boundUserID) != "" {
		u, lookupErr := h.userRepo.GetUserByID(r.Context(), boundUserID)
		if lookupErr == nil && u != nil {
			matchedUser = u
		} else if !errors.Is(lookupErr, sqlite.ErrNotFound) {
			h.oidcMu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "failed to look up bound OIDC user")
			return
		}
	}
	h.oidcMu.Unlock()

	if matchedUser == nil {
		if !cfg.AutoCreateUser {
			httpx.Error(w, http.StatusForbidden, "User account is not linked to OIDC and auto-creation is disabled")
			return
		}
		candidates := auth.OIDCCandidateUsernames(userInfo)
		if len(candidates) == 0 {
			httpx.Error(w, http.StatusBadGateway, "OIDC userinfo missing usable username claim")
			return
		}
		randomPw, pwErr := auth.GenerateToken()
		if pwErr != nil {
			httpx.Error(w, http.StatusInternalServerError, "failed to generate password for new OIDC user")
			return
		}
		pwHash, hashErr := auth.HashPassword(randomPw)
		if hashErr != nil {
			if errors.Is(hashErr, auth.ErrAuthBusy) {
				httpx.Error(w, http.StatusServiceUnavailable, "Authentication service is temporarily busy")
				return
			}
			httpx.Error(w, http.StatusInternalServerError, "failed to auto-create OIDC user")
			return
		}

		h.oidcMu.Lock()
		bindings, bindErr = h.loadOIDCBindingsLocked(r.Context())
		if bindErr != nil {
			h.oidcMu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC user bindings")
			return
		}
		if boundUserID, exists := bindings[bindingKey]; exists && strings.TrimSpace(boundUserID) != "" {
			u, lookupErr := h.userRepo.GetUserByID(r.Context(), boundUserID)
			if lookupErr == nil && u != nil {
				matchedUser = u
			} else if !errors.Is(lookupErr, sqlite.ErrNotFound) {
				h.oidcMu.Unlock()
				httpx.Error(w, http.StatusInternalServerError, "failed to look up bound OIDC user")
				return
			}
		}
		if matchedUser == nil {
			created, createErr := h.createUniqueOIDCUserWithHash(r.Context(), candidates, pwHash)
			if createErr != nil {
				h.oidcMu.Unlock()
				httpx.Error(w, http.StatusInternalServerError, "failed to auto-create OIDC user")
				return
			}
			bindings[bindingKey] = created.ID
			if saveErr := h.saveOIDCBindingsLocked(r.Context(), bindings); saveErr != nil {
				delCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = h.userRepo.DeleteUser(delCtx, created.ID)
				cancel()
				h.oidcMu.Unlock()
				httpx.Error(w, http.StatusInternalServerError, "failed to persist OIDC user binding")
				return
			}
			matchedUser = created
		}
		h.oidcMu.Unlock()
	}

	if matchedUser.IsDisabled || matchedUser.Policy.IsDisabled {
		httpx.Error(w, http.StatusForbidden, "User account is disabled")
		return
	}
	if !isLocal && !matchedUser.Policy.EnableRemoteAccess {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled for this user")
		return
	}

	clientInfo := middleware.ExtractClientInfo(r)
	exchangeCode, err := auth.GenerateRandomURLToken(32)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate OIDC exchange code")
		return
	}
	h.storeOIDCExchangeCode(exchangeCode, pending.SessionToken, matchedUser.ID, clientInfo, now)

	// Refresh the CSRF/session binding cookie so slow IdP round-trips do not expire before OIDCExchange.
	http.SetCookie(w, &http.Cookie{
		Name:     oidcSessionCookieName,
		Value:    pending.SessionToken,
		Path:     "/",
		MaxAge:   int(oidcExchangeTTL / time.Second),
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/web/#/login?oidc_code="+url.QueryEscape(exchangeCode), http.StatusFound)
}

type oidcExchangeRequest struct {
	Code string `json:"Code"`
}

// OIDCExchange handles POST /api/auth/oidc/exchange (public, IP rate limited).
// Atomically exchanges a short-lived one-time oidc_code for a newly issued AuthenticationResult so
// the real AccessToken never appears in browser URL history and abandoned codes never orphan DB tokens.
func (h *Handler) OIDCExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	isLocal := netutil.IsLocalOrLANRequest(r)
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
		return
	}
	now := h.now()
	ip := netutil.ClientIP(r)
	if h.isLoginRateLimited(ip, "", now) {
		httpx.Error(w, http.StatusTooManyRequests, "Too many authentication attempts")
		return
	}

	var req oidcExchangeRequest
	if err := httpx.DecodeJSONLimit(r, &req, 16<<10); err != nil {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	cookieToken := readOIDCSessionCookie(r)
	entry, ok := h.consumeOIDCExchangeCode(req.Code, cookieToken, now)
	if !ok {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusUnauthorized, "invalid or expired OIDC exchange code")
		return
	}

	u, err := h.userRepo.GetUserByID(r.Context(), entry.UserID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusUnauthorized, "User account not found")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to load user")
		return
	}
	if u.IsDisabled || u.Policy.IsDisabled {
		httpx.Error(w, http.StatusForbidden, "User account is disabled")
		return
	}
	if !isLocal && !u.Policy.EnableRemoteAccess {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled for this user")
		return
	}

	clientInfo := entry.ClientInfo
	exClient := middleware.ExtractClientInfo(r)
	if exClient.Client != "" {
		clientInfo.Client = exClient.Client
	}
	if exClient.Device != "" {
		clientInfo.Device = exClient.Device
	}
	if exClient.DeviceID != "" {
		clientInfo.DeviceID = exClient.DeviceID
	}
	if exClient.Version != "" {
		clientInfo.Version = exClient.Version
	}
	if exClient.RemoteAddr != "" {
		clientInfo.RemoteAddr = exClient.RemoteAddr
	}

	res, err := h.authSvc.IssueSessionForUser(r.Context(), u, clientInfo)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to issue session")
		return
	}

	if h.sessionMgr != nil {
		clientInfo.DeviceID = res.SessionInfo.DeviceId
		clientInfo.Device = res.SessionInfo.DeviceName
		clientInfo.Client = res.SessionInfo.Client
		clientInfo.Version = res.SessionInfo.ApplicationVersion
		res.SessionInfo = h.sessionMgr.TouchSession(u, clientInfo)
	}
	if h.userRepo != nil {
		_ = h.userRepo.CreateActivityLog(r.Context(), &sqlite.ActivityLogRecord{
			Name:     u.Name + " has logged in via OIDC",
			Type:     "AuthenticationSucceeded",
			UserID:   u.ID,
			Severity: "Info",
		})
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oidcSessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	httpx.JSON(w, http.StatusOK, res)
}

// OIDCBindingEntry describes a persisted OIDC (issuer, sub) hash -> local user binding.
type OIDCBindingEntry struct {
	BindingKey string `json:"BindingKey"`
	UserId     string `json:"UserId"`
	Username   string `json:"Username,omitempty"`
}

type bindOIDCSubjectRequest struct {
	UserID        string `json:"user_id"`
	UserIDPascal  string `json:"UserId"`
	Subject       string `json:"subject"`
	SubjectPascal string `json:"Subject"`
}

// ListOIDCBindings handles GET /api/auth/oidc/bindings (admin-only).
func (h *Handler) ListOIDCBindings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	h.oidcMu.Lock()
	bindings, err := h.loadOIDCBindingsLocked(r.Context())
	h.oidcMu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC bindings")
		return
	}
	items := make([]OIDCBindingEntry, 0, len(bindings))
	for k, uid := range bindings {
		entry := OIDCBindingEntry{
			BindingKey: k,
			UserId:     uid,
		}
		if h.userRepo != nil && strings.TrimSpace(uid) != "" {
			if u, uErr := h.userRepo.GetUserByID(r.Context(), uid); uErr == nil && u != nil {
				entry.Username = u.Name
			}
		}
		items = append(items, entry)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UserId != items[j].UserId {
			return items[i].UserId < items[j].UserId
		}
		return items[i].BindingKey < items[j].BindingKey
	})
	httpx.JSON(w, http.StatusOK, items)
}

// BindOIDCSubject handles POST /api/auth/oidc/bindings (admin-only).
// Links a local user_id to an OIDC subject claim under the currently configured Issuer.
func (h *Handler) BindOIDCSubject(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var req bindOIDCSubjectRequest
	if err := httpx.DecodeJSONLimit(r, &req, 16<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	userID := strings.TrimSpace(req.UserID)
	if userID == "" {
		userID = strings.TrimSpace(req.UserIDPascal)
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		subject = strings.TrimSpace(req.SubjectPascal)
	}
	normUserID := guid.Normalize(userID)
	if normUserID == "" {
		httpx.Error(w, http.StatusBadRequest, "user_id is required")
		return
	}
	if subject == "" {
		httpx.Error(w, http.StatusBadRequest, "subject is required")
		return
	}
	u, err := h.userRepo.GetUserByID(r.Context(), normUserID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "User not found")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to load user")
		return
	}

	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()

	cfg, err := h.loadOIDCConfig(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC config")
		return
	}
	if strings.TrimSpace(cfg.Issuer) == "" {
		httpx.Error(w, http.StatusBadRequest, "OIDC issuer is not configured")
		return
	}

	bindings, err := h.loadOIDCBindingsLocked(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC bindings")
		return
	}
	bindingKey := auth.OIDCSubjectBindingKey(cfg.Issuer, subject)
	if existingUID, exists := bindings[bindingKey]; exists && strings.TrimSpace(existingUID) != "" && guid.Normalize(existingUID) != guid.Normalize(u.ID) {
		otherUser, lookupErr := h.userRepo.GetUserByID(r.Context(), existingUID)
		if lookupErr != nil && !errors.Is(lookupErr, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusInternalServerError, "failed to verify existing OIDC binding")
			return
		}
		if lookupErr == nil && otherUser != nil {
			httpx.Error(w, http.StatusConflict, "OIDC subject is already bound to another user")
			return
		}
	}

	bindings[bindingKey] = u.ID
	if err := h.saveOIDCBindingsLocked(r.Context(), bindings); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to save OIDC bindings")
		return
	}

	httpx.JSON(w, http.StatusOK, OIDCBindingEntry{
		BindingKey: bindingKey,
		UserId:     u.ID,
		Username:   u.Name,
	})
}

// UnlinkOIDCBinding handles DELETE /api/auth/oidc/bindings/{UserId} (admin or self).
func (h *Handler) UnlinkOIDCBinding(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ac, ok := middleware.AuthFromContext(r.Context())
	if !ok || ac == nil || (!ac.IsAPIKey && ac.User == nil) {
		httpx.Error(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	targetID := guid.Normalize(chi.URLParam(r, "UserId"))
	if targetID == "" {
		httpx.Error(w, http.StatusBadRequest, "UserId is required")
		return
	}
	isSelf := !ac.IsAPIKey && ac.User != nil && guid.Normalize(ac.User.ID) == targetID
	if !ac.IsAdmin() && !isSelf {
		httpx.Error(w, http.StatusForbidden, "Forbidden")
		return
	}

	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()

	bindings, err := h.loadOIDCBindingsLocked(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load OIDC bindings")
		return
	}
	removed := 0
	for k, uid := range bindings {
		if guid.Normalize(uid) == targetID {
			delete(bindings, k)
			removed++
		}
	}
	if removed == 0 {
		httpx.Error(w, http.StatusNotFound, "OIDC binding not found")
		return
	}
	if err := h.saveOIDCBindingsLocked(r.Context(), bindings); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to save OIDC bindings")
		return
	}
	httpx.NoContent(w)
}
