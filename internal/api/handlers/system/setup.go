package system

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	setupAdminRateLimit         = 30
	setupAdminLoopbackRateLimit = 180
	setupAdminRateWindow        = time.Minute
	maxSetupRateBuckets         = 4096
)

func normalizeSetupRateKey(rawIP string) (key string, isLoopback bool) {
	ip := strings.TrimSpace(rawIP)
	if ip == "" {
		return "", false
	}
	if addr, err := netip.ParseAddr(ip); err == nil {
		addr = addr.WithZone("").Unmap()
		if addr.IsLoopback() {
			isLoopback = true
		}
		if addr.Is6() {
			return netip.PrefixFrom(addr, 64).Masked().String(), isLoopback
		}
		return addr.String(), isLoopback
	}
	return ip, false
}

func (h *Handler) checkSetupOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	var allowed []string
	if h.cfg != nil {
		allowed = h.cfg.Snapshot().AllowedOrigins
	}
	return middleware.IsOriginAllowed(origin, r, allowed)
}

func (h *Handler) checkSetupRateLimit(r *http.Request) bool {
	key, isLoopback := normalizeSetupRateKey(netutil.ClientIP(r))
	if key == "" {
		return true
	}
	limit := setupAdminRateLimit
	if isLoopback {
		limit = setupAdminLoopbackRateLimit
	}
	now := time.Now().UTC()
	cutoff := now.Add(-setupAdminRateWindow)

	h.setupRateMu.Lock()
	defer h.setupRateMu.Unlock()
	if h.setupRates == nil {
		h.setupRates = make(map[string][]time.Time)
	}
	for k, ts := range h.setupRates {
		kept := ts[:0]
		for _, t := range ts {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(h.setupRates, k)
		} else {
			h.setupRates[k] = kept
		}
	}
	if len(h.setupRates[key]) >= limit {
		return false
	}
	if _, exists := h.setupRates[key]; !exists && len(h.setupRates) >= maxSetupRateBuckets {
		return false
	}
	h.setupRates[key] = append(h.setupRates[key], now)
	return true
}

const (
	tmdbPluginID = "ambra.builtin.tmdb"
	strmPluginID = "ambra.builtin.strm"
)

// SetupDeps holds optional dependencies used by the Setup Wizard endpoints.
type SetupDeps struct {
	Auth         *auth.Service
	TriggerScan  func(ctx context.Context)
	SyncRankings func(ctx context.Context)
}

type SetupStatusResponse struct {
	Completed       bool   `json:"completed"`
	ServerName      string `json:"server_name"`
	DefaultLanguage string `json:"default_language"`
	HasUsers        bool   `json:"has_users"`
	HasTMDBKey      bool   `json:"has_tmdb_key"`
}

type SetupAdminRequest struct {
	ServerName string `json:"server_name"`
	Language   string `json:"language"`
	Country    string `json:"country"`
	Username   string `json:"username"`
	Password   string `json:"password"`
}

type SetupCompleteRequest struct {
	ServerName    string  `json:"server_name"`
	TMDBApiKey    *string `json:"tmdb_api_key"`
	TMDBLanguage  string  `json:"tmdb_language"`
	EnableSTRM302 *bool   `json:"enable_strm_302"`
	TriggerScan   bool    `json:"trigger_scan"`
	SyncRankings  bool    `json:"sync_rankings"`
}

// RegisterSetupRoutes registers the Web UI Setup Wizard endpoints under /api/setup/*.
func RegisterSetupRoutes(r chi.Router, authMW *middleware.Auth, h *Handler) {
	r.Get("/api/setup/status", h.GetSetupStatus)
	r.Post("/api/setup/admin", h.SetupAdmin)

	r.Group(func(ar chi.Router) {
		ar.Use(authMW.RequireAdmin)
		ar.Post("/api/setup/complete", h.CompleteSetup)
	})
}

func (h *Handler) persistBuiltinPluginConfig(pluginID string, updates map[string]any) {
	if h.userRepo == nil || len(updates) == 0 {
		return
	}
	key := "plugin:" + pluginID
	h.extraConfigMu.Lock()
	defer h.extraConfigMu.Unlock()
	saved := make(map[string]any)
	if raw, err := h.userRepo.GetServerConfig(context.Background(), key); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &saved)
	}
	if saved == nil {
		saved = make(map[string]any)
	}
	for k, v := range updates {
		saved[k] = v
	}
	if raw, err := json.Marshal(saved); err == nil {
		_ = h.userRepo.SetServerConfig(context.Background(), key, string(raw))
	}
}

func isDefaultTMDBBaseURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.User != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	return strings.EqualFold(u.Hostname(), "api.themoviedb.org")
}

func extractTMDBBaseURL(cfgMap map[string]any) string {
	for k, v := range cfgMap {
		nk := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(k), "_", ""))
		if nk == "baseurl" {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func (h *Handler) effectiveTMDBBaseURL() string {
	if h.userRepo != nil {
		if raw, err := h.userRepo.GetServerConfig(context.Background(), "plugin:"+tmdbPluginID); err == nil && strings.TrimSpace(raw) != "" {
			var saved map[string]any
			if json.Unmarshal([]byte(raw), &saved) == nil {
				if bu := extractTMDBBaseURL(saved); bu != "" {
					return bu
				}
			}
		}
	}
	if h.registry != nil {
		if p, ok := h.registry.Get(tmdbPluginID); ok {
			if exporter, ok := p.(plugins.DefaultConfigExporter); ok {
				if bu := extractTMDBBaseURL(exporter.DefaultConfig()); bu != "" {
					return bu
				}
			}
		}
	}
	return "https://api.themoviedb.org/3"
}

func (h *Handler) effectiveMetadataCountryCode() string {
	if h.userRepo == nil {
		return ""
	}
	h.extraConfigMu.Lock()
	extra := h.loadExtraConfigLocked(context.Background())
	h.extraConfigMu.Unlock()
	if v, ok := extra["MetadataCountryCode"].(string); ok {
		return strings.ToUpper(strings.TrimSpace(v))
	}
	return ""
}

// SyncTMDBPlugin synchronizes the live built-in TMDB plugin and persisted plugin
// configuration from current server config and extended metadata settings.
func (h *Handler) SyncTMDBPlugin() {
	h.syncTMDBPlugin()
}

func (h *Handler) syncTMDBPlugin() {
	if h.cfg == nil {
		return
	}
	snap := h.cfg.Snapshot()
	apiKey := snap.TMDBApiKey
	lang := snap.TMDBLanguage
	countryCode := h.effectiveMetadataCountryCode()
	envOverridden := h.cfg.IsTMDBKeyEnvOverridden()
	effBaseURL := h.effectiveTMDBBaseURL()
	if h.registry != nil {
		if p, ok := h.registry.Get(tmdbPluginID); ok {
			cfgMap := map[string]any{
				"language":     lang,
				"country_code": countryCode,
			}
			if !envOverridden || isDefaultTMDBBaseURL(effBaseURL) {
				cfgMap["api_key"] = apiKey
			}
			_ = p.Configure(cfgMap)
		}
	}
	updates := map[string]any{
		"language":     lang,
		"country_code": countryCode,
	}
	if !envOverridden {
		updates["api_key"] = apiKey
	}
	h.persistBuiltinPluginConfig(tmdbPluginID, updates)
}

func (h *Handler) syncSTRMPlugin() {
	if h.cfg == nil {
		return
	}
	enable302 := h.cfg.Snapshot().EnableSTRM302
	if h.registry != nil {
		if p, ok := h.registry.Get(strmPluginID); ok {
			_ = p.Configure(map[string]any{
				"enable_302": enable302,
			})
		}
	}
	h.persistBuiltinPluginConfig(strmPluginID, map[string]any{
		"enable_302": enable302,
	})
}

func (h *Handler) GetSetupStatus(w http.ResponseWriter, r *http.Request) {
	hasUsers := false
	if h.userRepo != nil {
		if users, err := h.userRepo.ListUsers(r.Context()); err == nil && len(users) > 0 {
			hasUsers = true
		}
	}
	snap := h.cfg.Snapshot()
	lang := strings.TrimSpace(snap.TMDBLanguage)
	completed := snap.IsStartupWizardCompleted
	serverName := snap.ServerName
	hasTMDBKey := strings.TrimSpace(snap.TMDBApiKey) != ""
	if lang == "" {
		lang = "zh-CN"
	}
	httpx.JSON(w, http.StatusOK, SetupStatusResponse{
		Completed:       completed,
		ServerName:      serverName,
		DefaultLanguage: lang,
		HasUsers:        hasUsers,
		HasTMDBKey:      hasTMDBKey,
	})
}

func (h *Handler) SetupAdmin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !netutil.IsLocalOrLANRequest(r) && h.cfg != nil && !h.cfg.Snapshot().IsGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
		return
	}
	if !h.checkSetupOrigin(r) {
		httpx.Error(w, http.StatusForbidden, "cross-origin setup request forbidden")
		return
	}
	if h.cfg != nil && h.cfg.Snapshot().IsStartupWizardCompleted {
		httpx.Error(w, http.StatusForbidden, "setup wizard is already completed")
		return
	}
	if !h.checkSetupRateLimit(r) {
		httpx.Error(w, http.StatusTooManyRequests, "too many setup attempts")
		return
	}
	if h.setup.Auth == nil {
		httpx.Error(w, http.StatusInternalServerError, "auth service unavailable")
		return
	}
	h.setup.Auth.WithSetupLock(func() {
		if h.cfg != nil && h.cfg.Snapshot().IsStartupWizardCompleted {
			httpx.Error(w, http.StatusForbidden, "setup wizard is already completed")
			return
		}

		ac, hasAC := middleware.AuthFromContext(r.Context())
		isAuthAdmin := hasAC && ac != nil && ac.IsAdmin()

		if h.userRepo != nil {
			count, err := h.userRepo.CountUsers(r.Context())
			if err != nil {
				httpx.Error(w, http.StatusInternalServerError, "failed to check existing users")
				return
			}
			if count > 0 && !isAuthAdmin {
				httpx.Error(w, http.StatusForbidden, "admin user already exists")
				return
			}
		}

		var req SetupAdminRequest
		if err := httpx.DecodeJSONLimit(r, &req, 0); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid json body")
			return
		}

		if auth.ContainsControlChar(req.Username) || auth.ContainsControlChar(req.ServerName) {
			httpx.Error(w, http.StatusBadRequest, "invalid control characters in username or server name")
			return
		}
		username := strings.TrimSpace(req.Username)
		if username == "" || len([]rune(username)) > 64 {
			httpx.Error(w, http.StatusBadRequest, "username is required")
			return
		}
		if len(req.Password) < 4 {
			httpx.Error(w, http.StatusBadRequest, "password must be at least 4 characters")
			return
		}

		tmdbLangChanged := false
		h.cfg.Update(func(c *config.Config) {
			if name := strings.TrimSpace(req.ServerName); name != "" {
				c.ServerName = name
			}
			if lang := strings.TrimSpace(req.Language); lang != "" {
				c.TMDBLanguage = lang
				tmdbLangChanged = true
			}
		})
		if saveErr := h.cfg.Save(); saveErr != nil {
			httpx.Error(w, http.StatusInternalServerError, "failed to save configuration")
			return
		}
		countryChanged := false
		if country := strings.TrimSpace(req.Country); country != "" && h.userRepo != nil {
			h.extraConfigMu.Lock()
			extra := h.loadExtraConfigLocked(r.Context())
			extra["MetadataCountryCode"] = strings.ToUpper(country)
			_ = h.saveExtraConfigLocked(r.Context(), extra)
			h.extraConfigMu.Unlock()
			countryChanged = true
		}
		if tmdbLangChanged || countryChanged {
			h.syncTMDBPlugin()
		}
		h.syncSTRMPlugin()

		ctx := r.Context()
		if _, err := h.setup.Auth.CreateUser(ctx, username, req.Password, true); err != nil {
			if !errors.Is(err, auth.ErrUserExists) {
				httpx.Error(w, http.StatusInternalServerError, "failed to create admin user")
				return
			}
			if !isAuthAdmin {
				httpx.Error(w, http.StatusForbidden, "admin user already exists")
				return
			}
			if h.userRepo == nil {
				httpx.Error(w, http.StatusInternalServerError, "user repository unavailable")
				return
			}
			existing, lookupErr := h.userRepo.GetUserByName(ctx, username)
			if lookupErr != nil {
				httpx.Error(w, http.StatusInternalServerError, "failed to load existing user")
				return
			}
			if pwErr := h.setup.Auth.ChangePassword(ctx, existing.ID, "", req.Password, true); pwErr != nil {
				httpx.Error(w, http.StatusInternalServerError, "failed to update admin password")
				return
			}
			if !existing.IsAdmin || !existing.Policy.IsAdministrator || existing.IsDisabled || existing.Policy.IsDisabled {
				policy := existing.Policy
				policy.IsAdministrator = true
				policy.IsDisabled = false
				if polErr := h.userRepo.UpdateUserPolicy(ctx, existing.ID, policy); polErr != nil {
					httpx.Error(w, http.StatusInternalServerError, "failed to promote admin user")
					return
				}
				h.setup.Auth.InvalidateUserCache(existing.ID)
			}
		}

		clientInfo := middleware.ExtractClientInfo(r)
		if clientInfo.Client == "" {
			clientInfo.Client = "Ambra Web Setup"
		}
		authRes, err := h.setup.Auth.AuthenticateByName(ctx, username, req.Password, "", clientInfo)
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "failed to authenticate admin user")
			return
		}

		httpx.JSON(w, http.StatusOK, authRes)
	})
}

func (h *Handler) CompleteSetup(w http.ResponseWriter, r *http.Request) {
	if !h.checkSetupOrigin(r) {
		httpx.Error(w, http.StatusForbidden, "cross-origin setup request forbidden")
		return
	}
	if h.userRepo != nil {
		count, err := h.userRepo.CountUsers(r.Context())
		if err == nil && count == 0 {
			httpx.Error(w, http.StatusBadRequest, "at least one administrator account must be created before completing setup")
			return
		}
	}
	var req SetupCompleteRequest
	if r.Body != nil {
		if err := httpx.DecodeJSONLimit(r, &req, 0); err != nil && !errors.Is(err, io.EOF) {
			httpx.Error(w, http.StatusBadRequest, "invalid json body")
			return
		}
	}

	h.cfg.Update(func(c *config.Config) {
		if name := strings.TrimSpace(req.ServerName); name != "" && !auth.ContainsControlChar(name) {
			c.ServerName = name
		}
		if req.TMDBApiKey != nil {
			if trimmed := strings.TrimSpace(*req.TMDBApiKey); trimmed != maskedSecretPlaceholder {
				c.TMDBApiKey = trimmed
			}
		}
		if lang := strings.TrimSpace(req.TMDBLanguage); lang != "" {
			c.TMDBLanguage = lang
		}
		if req.EnableSTRM302 != nil {
			c.EnableSTRM302 = *req.EnableSTRM302
		}
		c.IsStartupWizardCompleted = true
	})

	if saveErr := h.cfg.Save(); saveErr != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to save configuration")
		return
	}
	h.syncTMDBPlugin()
	h.syncSTRMPlugin()

	if req.TriggerScan && h.setup.TriggerScan != nil {
		go h.setup.TriggerScan(context.Background())
	}
	if req.SyncRankings && h.setup.SyncRankings != nil {
		go h.setup.SyncRankings(context.Background())
	}

	httpx.JSON(w, http.StatusOK, map[string]bool{
		"completed": true,
	})
}
