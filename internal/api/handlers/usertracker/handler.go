// Package usertracker manages private per-user Simkl and WeTrakr bindings
// (manual token entry and OAuth Device Code authorization) for the authenticated user.
package usertracker

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins/simkl"
	"github.com/ambra-media/ambra/internal/plugins/trackerutil"
	"github.com/ambra-media/ambra/internal/plugins/wetrakr"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	maxClientIDLen    = 256
	maxSecretLen      = 4096
	maxDeviceTTLSecs  = 3600
)

type pendingDeviceAuth struct {
	flowID           string
	clientID         string
	clientSecret     string
	deviceCode       string
	scrobblePlayback *bool
	syncWatched      *bool
	expiresAt        time.Time
	polling          bool
}

type Handler struct {
	simkl   *simkl.Plugin
	wetrakr *wetrakr.Plugin
	users   *sqlite.UserRepo

	mu             sync.Mutex
	pendingSimkl   map[string]pendingDeviceAuth
	pendingWeTrakr map[string]pendingDeviceAuth
}

type SimklStatus struct {
	Enabled                bool   `json:"Enabled"`
	Configured             bool   `json:"Configured"`
	ClientID               string `json:"ClientId"`
	ClientSecretConfigured bool   `json:"ClientSecretConfigured"`
	AccessTokenConfigured  bool   `json:"AccessTokenConfigured"`
	RefreshTokenConfigured bool   `json:"RefreshTokenConfigured"`
	ScrobblePlayback       bool   `json:"ScrobblePlayback"`
	SyncWatched            bool   `json:"SyncWatched"`
}

type WeTrakrStatus struct {
	Enabled                bool   `json:"Enabled"`
	Configured             bool   `json:"Configured"`
	ClientID               string `json:"ClientId"`
	AccessTokenConfigured  bool   `json:"AccessTokenConfigured"`
	RefreshTokenConfigured bool   `json:"RefreshTokenConfigured"`
	ScrobblePlayback       bool   `json:"ScrobblePlayback"`
	SyncWatched            bool   `json:"SyncWatched"`
}

type DeviceCodeResponse struct {
	UserCode                string `json:"UserCode"`
	VerificationURL         string `json:"VerificationUrl"`
	VerificationURLComplete string `json:"VerificationUrlComplete,omitempty"`
	ExpiresIn               int    `json:"ExpiresIn"`
	Interval                int    `json:"Interval"`
}

type DeviceTokenResponse struct {
	Status string `json:"Status"`
}

func New(simklPlugin *simkl.Plugin, wetrakrPlugin *wetrakr.Plugin, users *sqlite.UserRepo) *Handler {
	return &Handler{
		simkl:          simklPlugin,
		wetrakr:        wetrakrPlugin,
		users:          users,
		pendingSimkl:   make(map[string]pendingDeviceAuth),
		pendingWeTrakr: make(map[string]pendingDeviceAuth),
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, requireAuth func(http.Handler) http.Handler) {
	for _, method := range []string{"GET", "POST", "DELETE"} {
		mux.Handle(method+" /Users/Me/Simkl", requireAuth(http.HandlerFunc(h.handleSimkl)))
		mux.Handle(method+" /Users/Me/WeTrakr", requireAuth(http.HandlerFunc(h.handleWeTrakr)))
	}
	mux.Handle("POST /Users/Me/Simkl/DeviceCode", requireAuth(http.HandlerFunc(h.handleSimklDeviceCode)))
	mux.Handle("POST /Users/Me/Simkl/DeviceToken", requireAuth(http.HandlerFunc(h.handleSimklDeviceToken)))
	mux.Handle("POST /Users/Me/WeTrakr/DeviceCode", requireAuth(http.HandlerFunc(h.handleWeTrakrDeviceCode)))
	mux.Handle("POST /Users/Me/WeTrakr/DeviceToken", requireAuth(http.HandlerFunc(h.handleWeTrakrDeviceToken)))
}

func requirePersonalUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	ac, ok := middleware.AuthFromContext(r.Context())
	// API keys represent server applications, not a personal user account.
	if !ok || ac.User == nil || ac.IsAPIKey {
		httpx.Error(w, http.StatusForbidden, "A personal user session is required")
		return "", false
	}
	uid := guid.Normalize(ac.User.ID)
	if uid == "" {
		httpx.Error(w, http.StatusForbidden, "A personal user session is required")
		return "", false
	}
	return uid, true
}

func validClientID(s string) bool {
	return s != "" && len(s) <= maxClientIDLen && !strings.ContainsAny(s, "\r\n\x00")
}

func validSecret(s string) bool {
	return s != "" && s != "********" && len(s) <= maxSecretLen && !strings.ContainsAny(s, "\r\n\x00")
}

func clampDeviceTTL(expiresIn int) int {
	if expiresIn <= 0 {
		return 600
	}
	if expiresIn > maxDeviceTTLSecs {
		return maxDeviceTTLSecs
	}
	return expiresIn
}

func clearPollingLocked(m map[string]pendingDeviceAuth, userID, flowID string) {
	if cur, ok := m[userID]; ok && cur.flowID == flowID {
		cur.polling = false
		m[userID] = cur
	}
}

func pruneExpiredLocked(m map[string]pendingDeviceAuth, now time.Time) {
	for k, v := range m {
		if now.After(v.expiresAt) {
			delete(m, k)
		}
	}
}

func (h *Handler) handleSimkl(w http.ResponseWriter, r *http.Request) {
	userID, ok := requirePersonalUser(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodDelete {
		h.mu.Lock()
		delete(h.pendingSimkl, userID)
		err := h.users.DeleteUserSimklConfig(r.Context(), userID)
		h.mu.Unlock()
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "Unable to remove Simkl binding")
			return
		}
		httpx.NoContent(w)
		return
	}

	var input struct {
		ClientID         *string `json:"ClientId"`
		ClientSecret     *string `json:"ClientSecret"`
		AccessToken      *string `json:"AccessToken"`
		RefreshToken     *string `json:"RefreshToken"`
		ScrobblePlayback *bool   `json:"ScrobblePlayback"`
		SyncWatched      *bool   `json:"SyncWatched"`
	}
	var trimmedClientID, trimmedClientSecret, trimmedAccessToken, trimmedRefreshToken string
	if r.Method == http.MethodPost {
		if h.simkl == nil || !h.simkl.Manifest().Enabled {
			httpx.Error(w, http.StatusForbidden, "Simkl is disabled by the administrator")
			return
		}
		if err := httpx.DecodeJSONLimit(r, &input, 16<<10); err != nil {
			httpx.Error(w, http.StatusBadRequest, "Invalid Simkl configuration")
			return
		}
		if input.ClientID != nil {
			trimmedClientID = strings.TrimSpace(*input.ClientID)
			if !validClientID(trimmedClientID) {
				httpx.Error(w, http.StatusBadRequest, "A valid Client ID and Access Token are required")
				return
			}
		}
		if input.ClientSecret != nil {
			trimmedClientSecret = strings.TrimSpace(*input.ClientSecret)
			if trimmedClientSecret != "" && !validSecret(trimmedClientSecret) {
				httpx.Error(w, http.StatusBadRequest, "Invalid Client Secret")
				return
			}
		}
		if input.AccessToken != nil {
			trimmedAccessToken = strings.TrimSpace(*input.AccessToken)
			if !validSecret(trimmedAccessToken) {
				httpx.Error(w, http.StatusBadRequest, "A valid Client ID and Access Token are required")
				return
			}
		}
		if input.RefreshToken != nil {
			trimmedRefreshToken = strings.TrimSpace(*input.RefreshToken)
			if trimmedRefreshToken != "" && !validSecret(trimmedRefreshToken) {
				httpx.Error(w, http.StatusBadRequest, "Invalid Refresh Token")
				return
			}
		}
	}

	h.mu.Lock()
	cfg, err := h.users.GetUserSimklConfig(r.Context(), userID)
	if err != nil {
		h.mu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, "Unable to load Simkl binding")
		return
	}
	if cfg == nil {
		cfg = &sqlite.SimklConfig{ScrobblePlayback: true, SyncWatched: true}
	}
	if r.Method == http.MethodPost {
		clientChanged := false
		if input.ClientID != nil {
			if trimmedClientID != cfg.ClientID {
				if input.AccessToken == nil {
					h.mu.Unlock()
					httpx.Error(w, http.StatusBadRequest, "A new Client ID requires a new Access Token")
					return
				}
				clientChanged = true
			}
			cfg.ClientID = trimmedClientID
		}
		if input.ClientSecret != nil {
			cfg.ClientSecret = trimmedClientSecret
		} else if clientChanged {
			cfg.ClientSecret = ""
		}
		if input.AccessToken != nil {
			cfg.AccessToken = trimmedAccessToken
			if input.RefreshToken == nil {
				cfg.RefreshToken = ""
				cfg.TokenExpiresAt = 0
			}
		}
		if input.RefreshToken != nil {
			cfg.RefreshToken = trimmedRefreshToken
			cfg.TokenExpiresAt = 0
		}
		if input.ScrobblePlayback != nil {
			cfg.ScrobblePlayback = *input.ScrobblePlayback
		}
		if input.SyncWatched != nil {
			cfg.SyncWatched = *input.SyncWatched
		}
		if !validClientID(cfg.ClientID) || !validSecret(cfg.AccessToken) {
			h.mu.Unlock()
			httpx.Error(w, http.StatusBadRequest, "A valid Client ID and Access Token are required")
			return
		}
		if err := h.users.SaveUserSimklConfig(r.Context(), userID, *cfg); err != nil {
			h.mu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "Unable to save Simkl binding")
			return
		}
		delete(h.pendingSimkl, userID)
	}
	h.mu.Unlock()

	httpx.JSON(w, http.StatusOK, SimklStatus{
		Enabled:                h.simkl != nil && h.simkl.Manifest().Enabled,
		Configured:             cfg.ClientID != "" && cfg.AccessToken != "",
		ClientID:               cfg.ClientID,
		ClientSecretConfigured: cfg.ClientSecret != "",
		AccessTokenConfigured:  cfg.AccessToken != "",
		RefreshTokenConfigured: cfg.RefreshToken != "",
		ScrobblePlayback:       cfg.ScrobblePlayback,
		SyncWatched:            cfg.SyncWatched,
	})
}

func (h *Handler) handleSimklDeviceCode(w http.ResponseWriter, r *http.Request) {
	userID, ok := requirePersonalUser(w, r)
	if !ok {
		return
	}
	if h.simkl == nil || !h.simkl.Manifest().Enabled {
		httpx.Error(w, http.StatusForbidden, "Simkl is disabled by the administrator")
		return
	}
	var input struct {
		ClientID         *string `json:"ClientId"`
		ClientSecret     *string `json:"ClientSecret"`
		ScrobblePlayback *bool   `json:"ScrobblePlayback"`
		SyncWatched      *bool   `json:"SyncWatched"`
	}
	if err := httpx.DecodeJSONLimit(r, &input, 16<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "Invalid device authorization request")
		return
	}

	h.mu.Lock()
	existing, err := h.users.GetUserSimklConfig(r.Context(), userID)
	h.mu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "Unable to load Simkl binding")
		return
	}

	clientID := ""
	if input.ClientID != nil {
		clientID = strings.TrimSpace(*input.ClientID)
	} else if existing != nil {
		clientID = existing.ClientID
	}
	if !validClientID(clientID) {
		httpx.Error(w, http.StatusBadRequest, "A valid Client ID is required")
		return
	}

	clientSecret := ""
	if input.ClientSecret != nil {
		clientSecret = strings.TrimSpace(*input.ClientSecret)
		if clientSecret != "" && !validSecret(clientSecret) {
			httpx.Error(w, http.StatusBadRequest, "Invalid Client Secret")
			return
		}
	} else if existing != nil && existing.ClientID == clientID {
		clientSecret = existing.ClientSecret
	}

	info, err := h.simkl.StartDeviceAuth(r.Context(), clientID)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "Unable to start Simkl device authorization")
		return
	}

	ttl := clampDeviceTTL(info.ExpiresIn)
	now := time.Now()
	h.mu.Lock()
	pruneExpiredLocked(h.pendingSimkl, now)
	h.pendingSimkl[userID] = pendingDeviceAuth{
		flowID:           guid.New(),
		clientID:         clientID,
		clientSecret:     clientSecret,
		deviceCode:       info.DeviceCode,
		scrobblePlayback: input.ScrobblePlayback,
		syncWatched:      input.SyncWatched,
		expiresAt:        now.Add(time.Duration(ttl) * time.Second),
	}
	h.mu.Unlock()

	httpx.JSON(w, http.StatusOK, DeviceCodeResponse{
		UserCode:                info.UserCode,
		VerificationURL:         trackerutil.SanitizeHTTPSURL(info.VerificationURL),
		VerificationURLComplete: trackerutil.SanitizeHTTPSURL(info.VerificationURLComplete),
		ExpiresIn:               ttl,
		Interval:                info.Interval,
	})
}

func (h *Handler) handleSimklDeviceToken(w http.ResponseWriter, r *http.Request) {
	userID, ok := requirePersonalUser(w, r)
	if !ok {
		return
	}
	if h.simkl == nil || !h.simkl.Manifest().Enabled {
		httpx.Error(w, http.StatusForbidden, "Simkl is disabled by the administrator")
		return
	}

	h.mu.Lock()
	pending, exists := h.pendingSimkl[userID]
	if !exists || time.Now().After(pending.expiresAt) {
		delete(h.pendingSimkl, userID)
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "expired"})
		return
	}
	if pending.polling {
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "pending"})
		return
	}
	pending.polling = true
	h.pendingSimkl[userID] = pending
	h.mu.Unlock()

	res, err := h.simkl.PollDeviceToken(r.Context(), pending.clientID, pending.clientSecret, pending.deviceCode)
	if err != nil {
		h.mu.Lock()
		clearPollingLocked(h.pendingSimkl, userID, pending.flowID)
		h.mu.Unlock()
		httpx.Error(w, http.StatusBadGateway, "Unable to verify Simkl device authorization")
		return
	}

	switch res.Status {
	case "pending", "slow_down":
		h.mu.Lock()
		clearPollingLocked(h.pendingSimkl, userID, pending.flowID)
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: res.Status})
		return
	case "expired", "denied":
		h.mu.Lock()
		if cur, ok := h.pendingSimkl[userID]; ok && cur.flowID == pending.flowID {
			delete(h.pendingSimkl, userID)
		}
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: res.Status})
		return
	case "authorized":
		h.mu.Lock()
		cur, stillActive := h.pendingSimkl[userID]
		if !stillActive || cur.flowID != pending.flowID {
			h.mu.Unlock()
			httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "expired"})
			return
		}
		cfg, err := h.users.GetUserSimklConfig(r.Context(), userID)
		if err != nil {
			clearPollingLocked(h.pendingSimkl, userID, pending.flowID)
			h.mu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "Unable to save Simkl binding")
			return
		}
		if cfg == nil {
			cfg = &sqlite.SimklConfig{ScrobblePlayback: true, SyncWatched: true}
		}
		cfg.ClientID = pending.clientID
		cfg.ClientSecret = pending.clientSecret
		cfg.AccessToken = res.AccessToken
		cfg.RefreshToken = res.RefreshToken
		if res.ExpiresIn > 0 {
			cfg.TokenExpiresAt = time.Now().Unix() + int64(res.ExpiresIn)
		} else {
			cfg.TokenExpiresAt = 0
		}
		if pending.scrobblePlayback != nil {
			cfg.ScrobblePlayback = *pending.scrobblePlayback
		}
		if pending.syncWatched != nil {
			cfg.SyncWatched = *pending.syncWatched
		}
		if err := h.users.SaveUserSimklConfig(r.Context(), userID, *cfg); err != nil {
			clearPollingLocked(h.pendingSimkl, userID, pending.flowID)
			h.mu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "Unable to save Simkl binding")
			return
		}
		delete(h.pendingSimkl, userID)
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "authorized"})
		return
	default:
		h.mu.Lock()
		clearPollingLocked(h.pendingSimkl, userID, pending.flowID)
		h.mu.Unlock()
		httpx.Error(w, http.StatusBadGateway, "Unexpected Simkl device authorization response")
	}
}

func (h *Handler) handleWeTrakr(w http.ResponseWriter, r *http.Request) {
	userID, ok := requirePersonalUser(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodDelete {
		h.mu.Lock()
		delete(h.pendingWeTrakr, userID)
		err := h.users.DeleteUserWeTrakrConfig(r.Context(), userID)
		h.mu.Unlock()
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "Unable to remove WeTrakr binding")
			return
		}
		httpx.NoContent(w)
		return
	}

	var input struct {
		ClientID         *string `json:"ClientId"`
		AccessToken      *string `json:"AccessToken"`
		RefreshToken     *string `json:"RefreshToken"`
		ScrobblePlayback *bool   `json:"ScrobblePlayback"`
		SyncWatched      *bool   `json:"SyncWatched"`
	}
	var trimmedClientID, trimmedAccessToken, trimmedRefreshToken string
	if r.Method == http.MethodPost {
		if h.wetrakr == nil || !h.wetrakr.Manifest().Enabled {
			httpx.Error(w, http.StatusForbidden, "WeTrakr is disabled by the administrator")
			return
		}
		if err := httpx.DecodeJSONLimit(r, &input, 16<<10); err != nil {
			httpx.Error(w, http.StatusBadRequest, "Invalid WeTrakr configuration")
			return
		}
		if input.ClientID != nil {
			trimmedClientID = strings.TrimSpace(*input.ClientID)
			if !validClientID(trimmedClientID) {
				httpx.Error(w, http.StatusBadRequest, "A valid Client ID and Access Token are required")
				return
			}
		}
		if input.AccessToken != nil {
			trimmedAccessToken = strings.TrimSpace(*input.AccessToken)
			if !validSecret(trimmedAccessToken) {
				httpx.Error(w, http.StatusBadRequest, "A valid Client ID and Access Token are required")
				return
			}
		}
		if input.RefreshToken != nil {
			trimmedRefreshToken = strings.TrimSpace(*input.RefreshToken)
			if trimmedRefreshToken != "" && !validSecret(trimmedRefreshToken) {
				httpx.Error(w, http.StatusBadRequest, "Invalid Refresh Token")
				return
			}
		}
	}

	h.mu.Lock()
	cfg, err := h.users.GetUserWeTrakrConfig(r.Context(), userID)
	if err != nil {
		h.mu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, "Unable to load WeTrakr binding")
		return
	}
	if cfg == nil {
		cfg = &sqlite.WeTrakrConfig{ScrobblePlayback: true, SyncWatched: true}
	}
	if r.Method == http.MethodPost {
		if input.ClientID != nil {
			if trimmedClientID != cfg.ClientID && input.AccessToken == nil {
				h.mu.Unlock()
				httpx.Error(w, http.StatusBadRequest, "A new Client ID requires a new Access Token")
				return
			}
			cfg.ClientID = trimmedClientID
		}
		if input.AccessToken != nil {
			cfg.AccessToken = trimmedAccessToken
			if input.RefreshToken == nil {
				cfg.RefreshToken = ""
				cfg.TokenExpiresAt = 0
			}
		}
		if input.RefreshToken != nil {
			cfg.RefreshToken = trimmedRefreshToken
			cfg.TokenExpiresAt = 0
		}
		if input.ScrobblePlayback != nil {
			cfg.ScrobblePlayback = *input.ScrobblePlayback
		}
		if input.SyncWatched != nil {
			cfg.SyncWatched = *input.SyncWatched
		}
		if !validClientID(cfg.ClientID) || !validSecret(cfg.AccessToken) {
			h.mu.Unlock()
			httpx.Error(w, http.StatusBadRequest, "A valid Client ID and Access Token are required")
			return
		}
		if err := h.users.SaveUserWeTrakrConfig(r.Context(), userID, *cfg); err != nil {
			h.mu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "Unable to save WeTrakr binding")
			return
		}
		delete(h.pendingWeTrakr, userID)
	}
	h.mu.Unlock()

	httpx.JSON(w, http.StatusOK, WeTrakrStatus{
		Enabled:                h.wetrakr != nil && h.wetrakr.Manifest().Enabled,
		Configured:             cfg.ClientID != "" && cfg.AccessToken != "",
		ClientID:               cfg.ClientID,
		AccessTokenConfigured:  cfg.AccessToken != "",
		RefreshTokenConfigured: cfg.RefreshToken != "",
		ScrobblePlayback:       cfg.ScrobblePlayback,
		SyncWatched:            cfg.SyncWatched,
	})
}

func (h *Handler) handleWeTrakrDeviceCode(w http.ResponseWriter, r *http.Request) {
	userID, ok := requirePersonalUser(w, r)
	if !ok {
		return
	}
	if h.wetrakr == nil || !h.wetrakr.Manifest().Enabled {
		httpx.Error(w, http.StatusForbidden, "WeTrakr is disabled by the administrator")
		return
	}
	var input struct {
		ClientID         *string `json:"ClientId"`
		ScrobblePlayback *bool   `json:"ScrobblePlayback"`
		SyncWatched      *bool   `json:"SyncWatched"`
	}
	if err := httpx.DecodeJSONLimit(r, &input, 16<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "Invalid device authorization request")
		return
	}

	h.mu.Lock()
	existing, err := h.users.GetUserWeTrakrConfig(r.Context(), userID)
	h.mu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "Unable to load WeTrakr binding")
		return
	}

	clientID := ""
	if input.ClientID != nil {
		clientID = strings.TrimSpace(*input.ClientID)
	} else if existing != nil {
		clientID = existing.ClientID
	}
	if !validClientID(clientID) {
		httpx.Error(w, http.StatusBadRequest, "A valid Client ID is required")
		return
	}

	info, err := h.wetrakr.StartDeviceAuth(r.Context(), clientID)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "Unable to start WeTrakr device authorization")
		return
	}

	ttl := clampDeviceTTL(info.ExpiresIn)
	now := time.Now()
	h.mu.Lock()
	pruneExpiredLocked(h.pendingWeTrakr, now)
	h.pendingWeTrakr[userID] = pendingDeviceAuth{
		flowID:           guid.New(),
		clientID:         clientID,
		deviceCode:       info.DeviceCode,
		scrobblePlayback: input.ScrobblePlayback,
		syncWatched:      input.SyncWatched,
		expiresAt:        now.Add(time.Duration(ttl) * time.Second),
	}
	h.mu.Unlock()

	httpx.JSON(w, http.StatusOK, DeviceCodeResponse{
		UserCode:                info.UserCode,
		VerificationURL:         trackerutil.SanitizeHTTPSURL(info.VerificationURL),
		VerificationURLComplete: trackerutil.SanitizeHTTPSURL(info.VerificationURLComplete),
		ExpiresIn:               ttl,
		Interval:                info.Interval,
	})
}

func (h *Handler) handleWeTrakrDeviceToken(w http.ResponseWriter, r *http.Request) {
	userID, ok := requirePersonalUser(w, r)
	if !ok {
		return
	}
	if h.wetrakr == nil || !h.wetrakr.Manifest().Enabled {
		httpx.Error(w, http.StatusForbidden, "WeTrakr is disabled by the administrator")
		return
	}

	h.mu.Lock()
	pending, exists := h.pendingWeTrakr[userID]
	if !exists || time.Now().After(pending.expiresAt) {
		delete(h.pendingWeTrakr, userID)
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "expired"})
		return
	}
	if pending.polling {
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "pending"})
		return
	}
	pending.polling = true
	h.pendingWeTrakr[userID] = pending
	h.mu.Unlock()

	res, err := h.wetrakr.PollDeviceToken(r.Context(), pending.clientID, pending.deviceCode)
	if err != nil {
		h.mu.Lock()
		clearPollingLocked(h.pendingWeTrakr, userID, pending.flowID)
		h.mu.Unlock()
		httpx.Error(w, http.StatusBadGateway, "Unable to verify WeTrakr device authorization")
		return
	}

	switch res.Status {
	case "pending", "slow_down":
		h.mu.Lock()
		clearPollingLocked(h.pendingWeTrakr, userID, pending.flowID)
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: res.Status})
		return
	case "expired", "denied":
		h.mu.Lock()
		if cur, ok := h.pendingWeTrakr[userID]; ok && cur.flowID == pending.flowID {
			delete(h.pendingWeTrakr, userID)
		}
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: res.Status})
		return
	case "authorized":
		h.mu.Lock()
		cur, stillActive := h.pendingWeTrakr[userID]
		if !stillActive || cur.flowID != pending.flowID {
			h.mu.Unlock()
			httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "expired"})
			return
		}
		cfg, err := h.users.GetUserWeTrakrConfig(r.Context(), userID)
		if err != nil {
			clearPollingLocked(h.pendingWeTrakr, userID, pending.flowID)
			h.mu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "Unable to save WeTrakr binding")
			return
		}
		if cfg == nil {
			cfg = &sqlite.WeTrakrConfig{ScrobblePlayback: true, SyncWatched: true}
		}
		cfg.ClientID = pending.clientID
		cfg.AccessToken = res.AccessToken
		cfg.RefreshToken = res.RefreshToken
		if res.ExpiresIn > 0 {
			cfg.TokenExpiresAt = time.Now().Unix() + int64(res.ExpiresIn)
		} else {
			cfg.TokenExpiresAt = 0
		}
		if pending.scrobblePlayback != nil {
			cfg.ScrobblePlayback = *pending.scrobblePlayback
		}
		if pending.syncWatched != nil {
			cfg.SyncWatched = *pending.syncWatched
		}
		if err := h.users.SaveUserWeTrakrConfig(r.Context(), userID, *cfg); err != nil {
			clearPollingLocked(h.pendingWeTrakr, userID, pending.flowID)
			h.mu.Unlock()
			httpx.Error(w, http.StatusInternalServerError, "Unable to save WeTrakr binding")
			return
		}
		delete(h.pendingWeTrakr, userID)
		h.mu.Unlock()
		httpx.JSON(w, http.StatusOK, DeviceTokenResponse{Status: "authorized"})
		return
	default:
		h.mu.Lock()
		clearPollingLocked(h.pendingWeTrakr, userID, pending.flowID)
		h.mu.Unlock()
		httpx.Error(w, http.StatusBadGateway, "Unexpected WeTrakr device authorization response")
	}
}
