package users

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	oidcStateTTL       = 10 * time.Minute
	oidcMaxStates      = 500
	oidcExchangeTTL    = 60 * time.Second
	oidcMaxExchange    = 500
	oidcClientTimeout  = 15 * time.Second
)

type oidcPendingState struct {
	CodeVerifier     string
	Nonce            string
	TokenEndpoint    string
	UserInfoEndpoint string
	ExpiresAt        time.Time
}

type oidcExchangeEntry struct {
	Result    *dto.AuthenticationResult
	ExpiresAt time.Time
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
	return netutil.NewSafeHTTPClientNoLoopback(oidcClientTimeout, true)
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

func (h *Handler) consumeOIDCState(state string, now time.Time) (oidcPendingState, bool) {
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
	delete(h.oidcStates, state)
	if !now.Before(st.ExpiresAt) {
		return oidcPendingState{}, false
	}
	return st, true
}

func (h *Handler) storeOIDCExchangeCode(code string, res *dto.AuthenticationResult, now time.Time) {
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
		Result:    res,
		ExpiresAt: now.Add(oidcExchangeTTL),
	}
}

func (h *Handler) consumeOIDCExchangeCode(code string, now time.Time) (*dto.AuthenticationResult, bool) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, false
	}
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	if h.oidcCodes == nil {
		return nil, false
	}
	entry, ok := h.oidcCodes[code]
	if !ok {
		return nil, false
	}
	delete(h.oidcCodes, code)
	if !now.Before(entry.ExpiresAt) {
		return nil, false
	}
	return entry.Result, true
}

// OIDCLogin handles GET /api/auth/oidc/login (public).
func (h *Handler) OIDCLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	isLocal := netutil.IsLocalOrLANRequest(r)
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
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

	now := h.now()
	h.storeOIDCState(state, oidcPendingState{
		CodeVerifier:     verifier,
		Nonce:            nonce,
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

	http.Redirect(w, r, authURL.String(), http.StatusFound)
}

// OIDCCallback handles GET /api/auth/oidc/callback (public).
func (h *Handler) OIDCCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	isLocal := netutil.IsLocalOrLANRequest(r)
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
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

	now := h.now()
	pending, ok := h.consumeOIDCState(state, now)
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

	client := h.getOIDCHTTPClient()
	tokResp, err := auth.ExchangeOIDCCode(r.Context(), client, pending.TokenEndpoint, cfg, code, pending.CodeVerifier)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "failed to exchange OIDC authorization code")
		return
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

	candidates := auth.OIDCCandidateUsernames(userInfo)
	if len(candidates) == 0 {
		httpx.Error(w, http.StatusBadGateway, "OIDC userinfo missing usable username claim")
		return
	}

	var matchedUser *sqlite.UserRecord
	for _, cand := range candidates {
		u, lookupErr := h.userRepo.GetUserByName(r.Context(), cand)
		if lookupErr == nil && u != nil {
			matchedUser = u
			break
		}
	}

	if matchedUser == nil {
		if !cfg.AutoCreateUser {
			httpx.Error(w, http.StatusForbidden, "User account does not exist and OIDC auto-creation is disabled")
			return
		}
		randomPw, pwErr := auth.GenerateToken()
		if pwErr != nil {
			httpx.Error(w, http.StatusInternalServerError, "failed to generate password for new OIDC user")
			return
		}
		created, createErr := h.authSvc.CreateUser(r.Context(), candidates[0], randomPw, false)
		if createErr != nil {
			httpx.Error(w, http.StatusInternalServerError, "failed to auto-create OIDC user")
			return
		}
		matchedUser = created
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
	res, err := h.authSvc.IssueSessionForUser(r.Context(), matchedUser, clientInfo)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to issue session")
		return
	}

	if h.sessionMgr != nil {
		clientInfo.DeviceID = res.SessionInfo.DeviceId
		clientInfo.Device = res.SessionInfo.DeviceName
		clientInfo.Client = res.SessionInfo.Client
		clientInfo.Version = res.SessionInfo.ApplicationVersion
		res.SessionInfo = h.sessionMgr.TouchSession(matchedUser, clientInfo)
	}
	if h.userRepo != nil {
		_ = h.userRepo.CreateActivityLog(r.Context(), &sqlite.ActivityLogRecord{
			Name:     matchedUser.Name + " has logged in via OIDC",
			Type:     "AuthenticationSucceeded",
			UserID:   matchedUser.ID,
			Severity: "Info",
		})
	}

	exchangeCode, err := auth.GenerateRandomURLToken(32)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate OIDC exchange code")
		return
	}
	h.storeOIDCExchangeCode(exchangeCode, res, now)

	http.Redirect(w, r, "/web/login?oidc_code="+url.QueryEscape(exchangeCode), http.StatusFound)
}

type oidcExchangeRequest struct {
	Code string `json:"Code"`
}

// OIDCExchange handles POST /api/auth/oidc/exchange (public, IP rate limited).
// Atomically exchanges a short-lived one-time oidc_code for the AuthenticationResult so
// the real AccessToken never appears in browser URL history.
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

	res, ok := h.consumeOIDCExchangeCode(req.Code, now)
	if !ok {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusUnauthorized, "invalid or expired OIDC exchange code")
		return
	}

	httpx.JSON(w, http.StatusOK, res)
}
