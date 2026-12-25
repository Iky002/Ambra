package users

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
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
	invitesConfigKey       = "auth:invites"
	maxActiveInvites       = 200
	defaultInviteHours     = 72
	maxInviteHours         = 720
	defaultInviteMaxUses   = 1
	maxInviteMaxUses       = 100
	minInvitePasswordChars = 6
)

// UserInvite represents an administrator-issued registration invite link.
type UserInvite struct {
	Code               string   `json:"Code"`
	Label              string   `json:"Label,omitempty"`
	CreatedBy          string   `json:"CreatedBy"`
	CreatedAt          int64    `json:"CreatedAt"`
	ExpiresAt          int64    `json:"ExpiresAt"`
	MaxUses            int      `json:"MaxUses"`
	UsedCount          int      `json:"UsedCount"`
	EnableAllFolders   bool     `json:"EnableAllFolders"`
	EnabledFolders     []string `json:"EnabledFolders,omitempty"`
	EnableRemoteAccess bool     `json:"EnableRemoteAccess"`
}

func (inv UserInvite) isActive(nowUnix int64) bool {
	return inv.ExpiresAt > nowUnix && inv.UsedCount < inv.MaxUses
}

func (h *Handler) loadInvitesLocked(ctx context.Context) ([]UserInvite, error) {
	if h.userRepo == nil {
		return []UserInvite{}, nil
	}
	raw, err := h.userRepo.GetServerConfig(ctx, invitesConfigKey)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			return []UserInvite{}, nil
		}
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return []UserInvite{}, nil
	}
	var list []UserInvite
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return []UserInvite{}, nil
	}
	if list == nil {
		return []UserInvite{}, nil
	}
	return list, nil
}

func (h *Handler) saveInvitesLocked(ctx context.Context, list []UserInvite) error {
	if h.userRepo == nil {
		return nil
	}
	if list == nil {
		list = []UserInvite{}
	}
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return h.userRepo.SetServerConfig(ctx, invitesConfigKey, string(b))
}

func findInviteIndex(list []UserInvite, code string) int {
	code = strings.TrimSpace(code)
	if code == "" {
		return -1
	}
	found := -1
	for i := range list {
		if subtle.ConstantTimeCompare([]byte(list[i].Code), []byte(code)) == 1 && found == -1 {
			found = i
		}
	}
	return found
}

// ListInvites handles GET /api/admin/invites (admin-only).
func (h *Handler) ListInvites(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	h.inviteMu.Lock()
	list, err := h.loadInvitesLocked(r.Context())
	h.inviteMu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load invites")
		return
	}
	httpx.JSON(w, http.StatusOK, list)
}

type createInviteRequest struct {
	Label              string   `json:"Label"`
	ExpiresInHours     int      `json:"ExpiresInHours"`
	MaxUses            int      `json:"MaxUses"`
	EnableAllFolders   *bool    `json:"EnableAllFolders,omitempty"`
	EnabledFolders     []string `json:"EnabledFolders,omitempty"`
	EnableRemoteAccess *bool    `json:"EnableRemoteAccess,omitempty"`
}

// CreateInvite handles POST /api/admin/invites (admin-only).
func (h *Handler) CreateInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var req createInviteRequest
	if err := httpx.DecodeJSONLimit(r, &req, 64<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	hours := req.ExpiresInHours
	if hours <= 0 {
		hours = defaultInviteHours
	}
	if hours > maxInviteHours {
		hours = maxInviteHours
	}
	maxUses := req.MaxUses
	if maxUses <= 0 {
		maxUses = defaultInviteMaxUses
	}
	if maxUses > maxInviteMaxUses {
		maxUses = maxInviteMaxUses
	}

	enableAllFolders := true
	if req.EnableAllFolders != nil {
		enableAllFolders = *req.EnableAllFolders
	} else if len(req.EnabledFolders) > 0 {
		enableAllFolders = false
	}
	enableRemote := true
	if req.EnableRemoteAccess != nil {
		enableRemote = *req.EnableRemoteAccess
	}

	createdBy := "admin"
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
		if ac.User != nil && strings.TrimSpace(ac.User.Name) != "" {
			createdBy = ac.User.Name
		} else if strings.TrimSpace(ac.APIKeyName) != "" {
			createdBy = ac.APIKeyName
		}
	}

	code, err := auth.GenerateRandomURLToken(16)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate invite code")
		return
	}

	now := h.now()
	nowUnix := now.Unix()

	h.inviteMu.Lock()
	defer h.inviteMu.Unlock()

	list, err := h.loadInvitesLocked(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load invites")
		return
	}

	// Prune inactive invites when checking capacity so expired/exhausted entries don't block new ones.
	active := make([]UserInvite, 0, len(list))
	for _, inv := range list {
		if inv.isActive(nowUnix) {
			active = append(active, inv)
		}
	}
	if len(active) >= maxActiveInvites {
		httpx.Error(w, http.StatusBadRequest, "maximum number of active invites reached")
		return
	}

	var folders []string
	if !enableAllFolders && len(req.EnabledFolders) > 0 {
		folders = append([]string(nil), req.EnabledFolders...)
	}

	inv := UserInvite{
		Code:               code,
		Label:              strings.TrimSpace(req.Label),
		CreatedBy:          createdBy,
		CreatedAt:          nowUnix,
		ExpiresAt:          now.Add(time.Duration(hours) * time.Hour).Unix(),
		MaxUses:            maxUses,
		UsedCount:          0,
		EnableAllFolders:   enableAllFolders,
		EnabledFolders:     folders,
		EnableRemoteAccess: enableRemote,
	}
	active = append(active, inv)
	if err := h.saveInvitesLocked(r.Context(), active); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to save invite")
		return
	}

	httpx.JSON(w, http.StatusCreated, inv)
}

// DeleteInvite handles DELETE /api/admin/invites/{Code} (admin-only).
func (h *Handler) DeleteInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	code := strings.TrimSpace(chi.URLParam(r, "Code"))

	h.inviteMu.Lock()
	defer h.inviteMu.Unlock()

	list, err := h.loadInvitesLocked(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load invites")
		return
	}
	idx := findInviteIndex(list, code)
	if idx < 0 {
		httpx.Error(w, http.StatusNotFound, "invite not found")
		return
	}
	list = append(list[:idx], list[idx+1:]...)
	if err := h.saveInvitesLocked(r.Context(), list); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to revoke invite")
		return
	}
	httpx.NoContent(w)
}

// GetInviteInfo handles GET /api/invites/{Code} (public, IP rate limited).
func (h *Handler) GetInviteInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	isLocal := netutil.IsLocalOrLANRequest(r)
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
		return
	}
	now := h.now()
	ip := netutil.ClientIP(r)
	if h.isLoginRateLimited(ip, "", now) {
		httpx.Error(w, http.StatusTooManyRequests, "Too many requests")
		return
	}

	code := strings.TrimSpace(chi.URLParam(r, "Code"))
	h.inviteMu.Lock()
	list, err := h.loadInvitesLocked(r.Context())
	h.inviteMu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load invites")
		return
	}

	idx := findInviteIndex(list, code)
	if idx < 0 || !list[idx].isActive(now.Unix()) {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusNotFound, "invite not found or expired")
		return
	}

	inv := list[idx]
	httpx.JSON(w, http.StatusOK, map[string]any{
		"Valid":         true,
		"Label":         inv.Label,
		"ExpiresAt":     inv.ExpiresAt,
		"RemainingUses": inv.MaxUses - inv.UsedCount,
	})
}

type registerWithInviteRequest struct {
	Username string `json:"Username"`
	Password string `json:"Password"`
}

// RegisterWithInvite handles POST /api/invites/{Code}/Register (public, IP rate limited).
func (h *Handler) RegisterWithInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	isLocal := netutil.IsLocalOrLANRequest(r)
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled on this server")
		return
	}
	now := h.now()
	ip := netutil.ClientIP(r)
	if h.isLoginRateLimited(ip, "", now) {
		httpx.Error(w, http.StatusTooManyRequests, "Too many requests")
		return
	}

	var req registerWithInviteRequest
	if err := httpx.DecodeJSONLimit(r, &req, 64<<10); err != nil {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" || auth.ContainsControlChar(req.Username) {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusBadRequest, "username is invalid or empty")
		return
	}
	if len(req.Password) < minInvitePasswordChars {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusBadRequest, "password must be at least 6 characters")
		return
	}
	if len(req.Password) > auth.MaxPasswordBytes {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusBadRequest, "password exceeds maximum length")
		return
	}

	code := strings.TrimSpace(chi.URLParam(r, "Code"))

	// Validate username/invite before running expensive Argon2id hashing outside inviteMu.
	if auth.ContainsControlChar(req.Username) {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusBadRequest, auth.ErrInvalidUsername.Error())
		return
	}
	h.inviteMu.Lock()
	list, err := h.loadInvitesLocked(r.Context())
	h.inviteMu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load invites")
		return
	}
	idx := findInviteIndex(list, code)
	if idx < 0 || !list[idx].isActive(now.Unix()) {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusNotFound, "invite not found or expired")
		return
	}
	if existing, err := h.userRepo.GetUserByName(r.Context(), username); err == nil && existing != nil {
		h.recordLoginFailure(ip, "", now)
		httpx.Error(w, http.StatusConflict, "User already exists")
		return
	}

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordTooLong) {
			h.recordLoginFailure(ip, "", now)
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, auth.ErrAuthBusy) {
			httpx.Error(w, http.StatusServiceUnavailable, "Authentication service is temporarily busy")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to hash password")
		return
	}

	// Re-acquire inviteMu to atomically re-validate the invite, create the user with the invite policy
	// already applied (no transient default-policy window), and increment invite usage.
	h.inviteMu.Lock()
	list, err = h.loadInvitesLocked(r.Context())
	if err != nil {
		h.inviteMu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, "failed to load invites")
		return
	}
	idx = findInviteIndex(list, code)
	consumeNow := h.now()
	if idx < 0 || !list[idx].isActive(consumeNow.Unix()) {
		h.inviteMu.Unlock()
		h.recordLoginFailure(ip, "", consumeNow)
		httpx.Error(w, http.StatusGone, "invite is no longer valid or has been exhausted")
		return
	}

	inv := list[idx]
	pol := sqlite.DefaultUserPolicy(false)
	pol.IsAdministrator = false
	pol.EnableAllFolders = inv.EnableAllFolders
	if inv.EnableAllFolders {
		pol.EnabledFolders = []string{}
	} else {
		pol.EnabledFolders = append([]string(nil), inv.EnabledFolders...)
	}
	pol.EnableRemoteAccess = inv.EnableRemoteAccess

	u := &sqlite.UserRecord{
		ID:           guid.New(),
		Name:         username,
		PasswordHash: hash,
		IsAdmin:      false,
		IsDisabled:   false,
		Policy:       pol,
		Config:       sqlite.DefaultUserConfig(),
		CreatedAt:    consumeNow.UTC(),
	}
	if err := h.userRepo.CreateUser(r.Context(), u); err != nil {
		h.inviteMu.Unlock()
		if errors.Is(err, sqlite.ErrUserExists) {
			h.recordLoginFailure(ip, "", consumeNow)
			httpx.Error(w, http.StatusConflict, "User already exists")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to create user")
		return
	}

	list[idx].UsedCount++
	if err := h.saveInvitesLocked(r.Context(), list); err != nil {
		h.inviteMu.Unlock()
		delCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if h.authSvc != nil {
			_ = h.authSvc.RevokeUserTokens(delCtx, u.ID)
			h.authSvc.InvalidateUserCache(u.ID)
		}
		_ = h.userRepo.DeleteUser(delCtx, u.ID)
		cancel()
		httpx.Error(w, http.StatusInternalServerError, "failed to update invite usage")
		return
	}
	h.inviteMu.Unlock()

	if h.userRepo != nil {
		_ = h.userRepo.CreateActivityLog(r.Context(), &sqlite.ActivityLogRecord{
			Name:     u.Name + " registered via invite",
			Type:     "UserCreated",
			UserID:   u.ID,
			Severity: "Info",
		})
	}

	httpx.JSON(w, http.StatusCreated, h.authSvc.ToUserDto(u))
}
