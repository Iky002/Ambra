package users

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

const user2FAKeyPrefix = "user_2fa:"

type user2FAState struct {
	Secret             string   `json:"Secret,omitempty"`
	PendingSecret      string   `json:"PendingSecret,omitempty"`
	Enabled            bool     `json:"Enabled"`
	RecoveryCodeHashes []string `json:"RecoveryCodeHashes,omitempty"`
	LastUsedStep       int64    `json:"LastUsedStep,omitempty"`
	UpdatedAt          int64    `json:"UpdatedAt"`
}

func user2FAKey(userID string) string {
	return user2FAKeyPrefix + guid.Normalize(userID)
}

func (h *Handler) load2FAStateLocked(ctx context.Context, userID string) (user2FAState, error) {
	if h.userRepo == nil {
		return user2FAState{}, nil
	}
	raw, err := h.userRepo.GetServerConfig(ctx, user2FAKey(userID))
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			return user2FAState{}, nil
		}
		return user2FAState{}, err
	}
	if strings.TrimSpace(raw) == "" {
		return user2FAState{}, nil
	}
	var st user2FAState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return user2FAState{}, err
	}
	return st, nil
}

func (h *Handler) save2FAStateLocked(ctx context.Context, userID string, st user2FAState) error {
	if h.userRepo == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return h.userRepo.SetServerConfig(ctx, user2FAKey(userID), string(b))
}

func (h *Handler) delete2FAState(ctx context.Context, userID string) {
	normID := guid.Normalize(userID)
	if normID == "" || h.userRepo == nil {
		return
	}
	h.twoFAMu.Lock()
	defer h.twoFAMu.Unlock()
	if st := h.userRepo.Store(); st != nil && st.Writer != nil {
		_, _ = st.Writer.ExecContext(ctx, `DELETE FROM server_config WHERE key = ?`, user2FAKey(normID))
	}
}

func (h *Handler) serverIssuerName() string {
	cfg := h.cfg
	if cfg == nil && h.authSvc != nil {
		cfg = h.authSvc.Config()
	}
	if cfg != nil {
		if name := strings.TrimSpace(cfg.Snapshot().ServerName); name != "" {
			return name
		}
	}
	return "Ambra"
}

// Verify2FAForLogin verifies a user's 2FA TOTP or recovery code during login.
// Returns nil if 2FA is not enabled or the code is valid, auth.Err2FARequired if 2FA is enabled
// and totpCode is empty, or auth.ErrInvalid2FACode if the provided code is invalid or replayed.
func (h *Handler) Verify2FAForLogin(ctx context.Context, userID, totpCode string) error {
	required, valid, err := h.verify2FAForLogin(ctx, userID, totpCode, h.now())
	if err != nil {
		return err
	}
	if !required {
		return nil
	}
	if strings.TrimSpace(totpCode) == "" {
		return auth.Err2FARequired
	}
	if !valid {
		return auth.ErrInvalid2FACode
	}
	return nil
}

// verify2FAForLogin checks whether userID has 2FA enabled and validates totpCode (TOTP or recovery code).
// Returns (required, valid, err). If required is false, 2FA is not enabled for the user.
func (h *Handler) verify2FAForLogin(ctx context.Context, userID, totpCode string, now time.Time) (bool, bool, error) {
	h.twoFAMu.Lock()
	defer h.twoFAMu.Unlock()

	st, err := h.load2FAStateLocked(ctx, userID)
	if err != nil {
		return false, false, err
	}
	if !st.Enabled || strings.TrimSpace(st.Secret) == "" {
		return false, true, nil
	}
	code := strings.TrimSpace(totpCode)
	if code == "" {
		return true, false, nil
	}
	if step, ok := auth.VerifyTOTPCodeStep(st.Secret, code, now); ok {
		if st.LastUsedStep > 0 && step <= st.LastUsedStep {
			return true, false, nil
		}
		st.LastUsedStep = step
		st.UpdatedAt = now.Unix()
		if err := h.save2FAStateLocked(ctx, userID, st); err != nil {
			return true, false, err
		}
		return true, true, nil
	}
	if remaining, ok := auth.VerifyRecoveryCode(code, st.RecoveryCodeHashes); ok {
		st.RecoveryCodeHashes = remaining
		st.UpdatedAt = now.Unix()
		if err := h.save2FAStateLocked(ctx, userID, st); err != nil {
			return true, false, err
		}
		return true, true, nil
	}
	return true, false, nil
}

// Get2FAStatus handles GET /Users/{Id}/2FA/Status (self or admin).
func (h *Handler) Get2FAStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ac, ok := middleware.AuthFromContext(r.Context())
	if !ok || ac == nil || (!ac.IsAPIKey && ac.User == nil) {
		httpx.Error(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	targetID := guid.Normalize(chi.URLParam(r, "Id"))
	isSelf := !ac.IsAPIKey && ac.User != nil && guid.Normalize(ac.User.ID) == targetID
	if !ac.IsAdmin() && !isSelf {
		httpx.Error(w, http.StatusForbidden, "Forbidden")
		return
	}
	if _, err := h.userRepo.GetUserByID(r.Context(), targetID); err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "User not found")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to load user")
		return
	}

	h.twoFAMu.Lock()
	st, err := h.load2FAStateLocked(r.Context(), targetID)
	h.twoFAMu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load 2FA status")
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"Enabled":                st.Enabled,
		"RemainingRecoveryCodes": len(st.RecoveryCodeHashes),
	})
}

// Setup2FA handles POST /Users/{Id}/2FA/Setup (self only).
func (h *Handler) Setup2FA(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ac, ok := middleware.AuthFromContext(r.Context())
	if !ok || ac == nil || ac.IsAPIKey || ac.User == nil {
		httpx.Error(w, http.StatusForbidden, "Only the user can set up their own two-factor authentication")
		return
	}
	targetID := guid.Normalize(chi.URLParam(r, "Id"))
	if guid.Normalize(ac.User.ID) != targetID {
		httpx.Error(w, http.StatusForbidden, "Forbidden")
		return
	}

	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to generate TOTP secret")
		return
	}

	h.twoFAMu.Lock()
	st, err := h.load2FAStateLocked(r.Context(), targetID)
	if err != nil {
		h.twoFAMu.Unlock()
		httpx.Error(w, http.StatusInternalServerError, "failed to load 2FA state")
		return
	}
	if st.Enabled {
		h.twoFAMu.Unlock()
		httpx.Error(w, http.StatusConflict, "two-factor authentication is already enabled; disable it first")
		return
	}
	st.PendingSecret = secret
	st.UpdatedAt = h.now().Unix()
	err = h.save2FAStateLocked(r.Context(), targetID, st)
	h.twoFAMu.Unlock()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to save 2FA setup")
		return
	}

	uri := auth.BuildOTPAuthURI(h.serverIssuerName(), ac.User.Name, secret)
	httpx.JSON(w, http.StatusOK, map[string]string{
		"Secret":     secret,
		"OtpAuthUri": uri,
	})
}

type verify2FARequest struct {
	Code string `json:"Code"`
}

// Verify2FA handles POST /Users/{Id}/2FA/Verify (self only).
func (h *Handler) Verify2FA(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ac, ok := middleware.AuthFromContext(r.Context())
	if !ok || ac == nil || ac.IsAPIKey || ac.User == nil {
		httpx.Error(w, http.StatusForbidden, "Only the user can verify their own two-factor authentication")
		return
	}
	targetID := guid.Normalize(chi.URLParam(r, "Id"))
	if guid.Normalize(ac.User.ID) != targetID {
		httpx.Error(w, http.StatusForbidden, "Forbidden")
		return
	}

	var req verify2FARequest
	if err := httpx.DecodeJSONLimit(r, &req, 16<<10); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	now := h.now()
	ip := netutil.ClientIP(r)
	rateKey := "2fa:" + targetID
	if !h.tryReserveLoginAttempt(ip, rateKey, now) {
		httpx.Error(w, http.StatusTooManyRequests, "Too many two-factor authentication attempts")
		return
	}

	h.twoFAMu.Lock()
	st, err := h.load2FAStateLocked(r.Context(), targetID)
	if err != nil {
		h.twoFAMu.Unlock()
		h.refundLoginAttempt(ip, rateKey, now)
		httpx.Error(w, http.StatusInternalServerError, "failed to load 2FA state")
		return
	}
	if strings.TrimSpace(st.PendingSecret) == "" {
		h.twoFAMu.Unlock()
		h.refundLoginAttempt(ip, rateKey, now)
		httpx.Error(w, http.StatusBadRequest, "no pending two-factor authentication setup")
		return
	}
	step, ok := auth.VerifyTOTPCodeStep(st.PendingSecret, req.Code, now)
	if !ok {
		h.twoFAMu.Unlock()
		httpx.Error(w, http.StatusBadRequest, "invalid verification code")
		return
	}

	plain, hashes, err := auth.GenerateRecoveryCodes(8)
	if err != nil {
		h.twoFAMu.Unlock()
		h.refundLoginAttempt(ip, rateKey, now)
		httpx.Error(w, http.StatusInternalServerError, "failed to generate recovery codes")
		return
	}

	st.Secret = st.PendingSecret
	st.PendingSecret = ""
	st.Enabled = true
	st.RecoveryCodeHashes = hashes
	st.LastUsedStep = step
	st.UpdatedAt = now.Unix()
	if err := h.save2FAStateLocked(r.Context(), targetID, st); err != nil {
		h.twoFAMu.Unlock()
		h.refundLoginAttempt(ip, rateKey, now)
		httpx.Error(w, http.StatusInternalServerError, "failed to enable 2FA")
		return
	}
	h.twoFAMu.Unlock()

	h.clearLoginFailures(ip, rateKey, now)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"Enabled":       true,
		"RecoveryCodes": plain,
	})
}

type disable2FARequest struct {
	CurrentPw string `json:"CurrentPw"`
	Code      string `json:"Code"`
	TotpCode  string `json:"TotpCode"`
}

// Disable2FA handles POST /Users/{Id}/2FA/Disable (self with CurrentPw or live 2FA/recovery code, OR admin acting on another user).
func (h *Handler) Disable2FA(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ac, ok := middleware.AuthFromContext(r.Context())
	if !ok || ac == nil || (!ac.IsAPIKey && ac.User == nil) {
		httpx.Error(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	targetID := guid.Normalize(chi.URLParam(r, "Id"))
	isSelf := !ac.IsAPIKey && ac.User != nil && guid.Normalize(ac.User.ID) == targetID
	if !ac.IsAdmin() && !isSelf {
		httpx.Error(w, http.StatusForbidden, "Forbidden")
		return
	}

	u, err := h.userRepo.GetUserByID(r.Context(), targetID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "User not found")
			return
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to load user")
		return
	}

	requireCurrentPw := isSelf || !ac.IsAdmin()
	var req disable2FARequest
	if requireCurrentPw {
		if err := httpx.DecodeJSONLimit(r, &req, 16<<10); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid request body")
			return
		}
	} else if r.Body != nil {
		// Drain optional body cleanly if provided by admin acting on another user.
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 16<<10))
	}

	now := h.now()
	ip := netutil.ClientIP(r)
	rateKey := "2fa:" + targetID
	if requireCurrentPw {
		if !h.tryReserveLoginAttempt(ip, rateKey, now) {
			httpx.Error(w, http.StatusTooManyRequests, "Too many two-factor authentication attempts")
			return
		}
	}

	pwOK := false
	if requireCurrentPw && strings.TrimSpace(u.PasswordHash) != "" && req.CurrentPw != "" {
		ok, vErr := auth.VerifyPassword(req.CurrentPw, u.PasswordHash)
		if errors.Is(vErr, auth.ErrAuthBusy) {
			h.refundLoginAttempt(ip, rateKey, now)
			httpx.Error(w, http.StatusServiceUnavailable, "Authentication service is temporarily busy")
			return
		}
		pwOK = vErr == nil && ok
	}

	h.twoFAMu.Lock()
	if requireCurrentPw && !pwOK {
		code := strings.TrimSpace(req.Code)
		if code == "" {
			code = strings.TrimSpace(req.TotpCode)
		}
		codeOK := false
		if code != "" {
			st, loadErr := h.load2FAStateLocked(r.Context(), targetID)
			if loadErr != nil {
				h.twoFAMu.Unlock()
				h.refundLoginAttempt(ip, rateKey, now)
				httpx.Error(w, http.StatusInternalServerError, "failed to load 2FA state")
				return
			}
			if st.Enabled && strings.TrimSpace(st.Secret) != "" {
				if step, matched := auth.VerifyTOTPCodeStep(st.Secret, code, now); matched {
					if st.LastUsedStep == 0 || step > st.LastUsedStep {
						codeOK = true
					}
				} else if _, matched := auth.VerifyRecoveryCode(code, st.RecoveryCodeHashes); matched {
					codeOK = true
				}
			}
		}
		if !codeOK {
			h.twoFAMu.Unlock()
			httpx.Error(w, http.StatusBadRequest, "Current password or valid two-factor code is required")
			return
		}
	}

	err = h.save2FAStateLocked(r.Context(), targetID, user2FAState{
		Enabled:   false,
		UpdatedAt: now.Unix(),
	})
	h.twoFAMu.Unlock()
	if err != nil {
		if requireCurrentPw {
			h.refundLoginAttempt(ip, rateKey, now)
		}
		httpx.Error(w, http.StatusInternalServerError, "failed to disable 2FA")
		return
	}

	if requireCurrentPw {
		h.clearLoginFailures(ip, rateKey, now)
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{
		"Enabled": false,
	})
}
