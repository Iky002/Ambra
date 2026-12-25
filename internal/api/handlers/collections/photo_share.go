package collections

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	photoSharesConfigKey     = "photo_shares"
	maxPhotoShares           = 500
	maxPhotoSharesPerUser    = 50
	maxPhotoShareItems       = 500
	maxSharedImageFileSize   = 50 << 20 // 50 MiB
	maxSharePasswordBytes    = 72       // bcrypt limit
	photoSharePwRateLimit    = 20
	photoSharePwRateWindow   = time.Minute
	photoShareRateMaxBuckets = 4096
	photoShareCookieName     = "ambra_share_auth"
	photoShareCookieTTL      = 2 * time.Hour
)

type photoShareRecord struct {
	Token        string   `json:"Token"`
	Name         string   `json:"Name"`
	OwnerUserID  string   `json:"OwnerUserId"`
	ItemIDs      []string `json:"ItemIds,omitempty"`
	ParentID     string   `json:"ParentId,omitempty"`
	PasswordHash string   `json:"PasswordHash,omitempty"`
	CreatedAt    int64    `json:"CreatedAt"`
	ExpiresAt    int64    `json:"ExpiresAt,omitempty"`
}

// PhotoShareView is the sanitized API representation of a photo share link (never exposes PasswordHash).
type PhotoShareView struct {
	Token       string   `json:"Token"`
	Name        string   `json:"Name"`
	OwnerUserID string   `json:"OwnerUserId,omitempty"`
	ItemIDs     []string `json:"ItemIds,omitempty"`
	ParentID    string   `json:"ParentId,omitempty"`
	HasPassword bool     `json:"HasPassword"`
	CreatedAt   int64    `json:"CreatedAt"`
	ExpiresAt   int64    `json:"ExpiresAt,omitempty"`
}

type publicPhotoShareResponse struct {
	Share            PhotoShareView    `json:"Share"`
	Items            []dto.BaseItemDto `json:"Items"`
	TotalRecordCount int               `json:"TotalRecordCount"`
}

func (r photoShareRecord) toView(includeOwner bool) PhotoShareView {
	v := PhotoShareView{
		Token:       r.Token,
		Name:        r.Name,
		HasPassword: r.PasswordHash != "",
		CreatedAt:   r.CreatedAt,
		ExpiresAt:   r.ExpiresAt,
	}
	if includeOwner {
		v.OwnerUserID = r.OwnerUserID
		v.ItemIDs = r.ItemIDs
		v.ParentID = r.ParentID
	}
	return v
}

func (r photoShareRecord) isExpired(now int64) bool {
	return r.ExpiresAt > 0 && now > r.ExpiresAt
}

func generateShareToken() (string, error) {
	// 18 random bytes -> exactly 24 URL-safe base64 characters without padding.
	var buf [18]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func hashSharePassword(password string) (string, error) {
	if len(password) > maxSharePasswordBytes {
		return "", errors.New("password too long (max 72 bytes)")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

func verifySharePassword(hash, candidate string) bool {
	if hash == "" {
		return true
	}
	if candidate == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(candidate)) == nil
}

func extractSharePassword(r *http.Request) string {
	if pw := r.Header.Get("X-Share-Password"); pw != "" {
		return pw
	}
	return r.URL.Query().Get("password")
}

func (h *Handler) loadPhotoShares(ctx context.Context) ([]photoShareRecord, error) {
	if h.store == nil {
		return nil, errors.New("store not configured")
	}
	var raw string
	err := h.store.Reader.QueryRowContext(ctx,
		`SELECT value_json FROM server_config WHERE key = ?`,
		photoSharesConfigKey,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []photoShareRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	var shares []photoShareRecord
	if err := json.Unmarshal([]byte(raw), &shares); err != nil {
		return []photoShareRecord{}, nil
	}
	if shares == nil {
		return []photoShareRecord{}, nil
	}
	return shares, nil
}

func (h *Handler) savePhotoShares(ctx context.Context, shares []photoShareRecord) error {
	if h.store == nil {
		return errors.New("store not configured")
	}
	if shares == nil {
		shares = []photoShareRecord{}
	}
	payload, err := json.Marshal(shares)
	if err != nil {
		return err
	}
	_, err = h.store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		photoSharesConfigKey,
		string(payload),
		time.Now().Unix(),
	)
	return err
}

func (h *Handler) findPhotoShare(ctx context.Context, token string) (*photoShareRecord, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, sqlite.ErrNotFound
	}
	shares, err := h.loadPhotoShares(ctx)
	if err != nil {
		return nil, err
	}
	for i := range shares {
		if shares[i].Token == token {
			cp := shares[i]
			return &cp, nil
		}
	}
	return nil, sqlite.ErrNotFound
}

func (h *Handler) handleListPhotoShares(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	shares, err := h.loadPhotoShares(r.Context())
	if err != nil {
		slog.Error("failed to load photo shares", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	isAdmin := !h.isNonAdminCaller(r)
	views := make([]PhotoShareView, 0, len(shares))
	for _, s := range shares {
		if !isAdmin && guid.Normalize(s.OwnerUserID) != userID {
			continue
		}
		views = append(views, s.toView(true))
	}
	httpx.JSON(w, http.StatusOK, dto.QueryResult[PhotoShareView]{
		Items:            views,
		TotalRecordCount: len(views),
	})
}

func (h *Handler) handleCreatePhotoShare(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	var body struct {
		Name         string   `json:"Name"`
		ItemIds      []string `json:"ItemIds"`
		ParentId     string   `json:"ParentId"`
		ExpiresHours int      `json:"ExpiresHours"`
		Password     string   `json:"Password"`
	}
	if r.Body == nil || httpx.DecodeJSONLimit(r, &body, 0) != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.ExpiresHours < 0 {
		httpx.Error(w, http.StatusBadRequest, "ExpiresHours must be non-negative")
		return
	}

	if len(body.ItemIds) > maxPhotoShareItems {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("too many ItemIds (max %d)", maxPhotoShareItems))
		return
	}

	parentID := guid.Normalize(body.ParentId)
	itemIDs := make([]string, 0, len(body.ItemIds))
	seen := make(map[string]struct{}, len(body.ItemIds))
	for _, rawID := range body.ItemIds {
		norm := guid.Normalize(rawID)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		itemIDs = append(itemIDs, norm)
	}
	if parentID == "" && len(itemIDs) == 0 {
		httpx.Error(w, http.StatusBadRequest, "ItemIds or ParentId is required")
		return
	}

	// Verify caller has access to ParentId (library or item).
	if parentID != "" {
		if lib, libErr := h.repo.GetLibrary(r.Context(), parentID); libErr == nil && lib != nil {
			allowed := h.allowedLibrariesForRequest(r, userID)
			if allowed != nil && !isLibraryAllowed(lib.ID, allowed) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
		} else if rec, recErr := h.repo.GetItemRecordByID(r.Context(), parentID); recErr == nil && rec != nil {
			canView, aErr := h.isItemAccessibleForUser(r, userID, rec)
			if aErr != nil {
				slog.Error("failed to verify parent access", "parent_id", parentID, "error", aErr)
				httpx.Error(w, http.StatusInternalServerError, "internal server error")
				return
			}
			if !canView {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
		} else {
			httpx.Error(w, http.StatusNotFound, "parent not found")
			return
		}
	}

	// Verify caller has access to all requested items and that every item is a Photo.
	for _, id := range itemIDs {
		rec, err := h.repo.GetItemRecordByID(r.Context(), id)
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		if err != nil {
			slog.Error("failed to load item for photo share", "item_id", id, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		canView, aErr := h.isItemAccessibleForUser(r, userID, rec)
		if aErr != nil {
			slog.Error("failed to verify item access for photo share", "item_id", id, "error", aErr)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		if !canView {
			httpx.Error(w, http.StatusForbidden, "access denied")
			return
		}
		if !strings.EqualFold(rec.Type, "Photo") {
			httpx.Error(w, http.StatusBadRequest, "only Photo items can be shared")
			return
		}
	}

	var passwordHash string
	if body.Password != "" {
		var hErr error
		passwordHash, hErr = hashSharePassword(body.Password)
		if hErr != nil {
			httpx.Error(w, http.StatusBadRequest, hErr.Error())
			return
		}
	}

	token, err := generateShareToken()
	if err != nil {
		slog.Error("failed to generate share token", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "Shared Photos"
	}
	now := time.Now().Unix()
	var expiresAt int64
	if body.ExpiresHours > 0 {
		expiresAt = now + int64(body.ExpiresHours)*3600
	}

	h.photoShareMu.Lock()
	defer h.photoShareMu.Unlock()

	shares, err := h.loadPhotoShares(r.Context())
	if err != nil {
		slog.Error("failed to load photo shares", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	// Prune expired shares before enforcing per-user and global quotas.
	active := make([]photoShareRecord, 0, len(shares))
	userCount := 0
	for _, s := range shares {
		if s.isExpired(now) {
			continue
		}
		active = append(active, s)
		if guid.Normalize(s.OwnerUserID) == userID {
			userCount++
		}
	}
	shares = active

	if userCount >= maxPhotoSharesPerUser {
		httpx.Error(w, http.StatusTooManyRequests, "photo share quota exceeded")
		return
	}
	if len(shares) >= maxPhotoShares {
		httpx.Error(w, http.StatusBadRequest, "photo share limit reached")
		return
	}

	rec := photoShareRecord{
		Token:        token,
		Name:         name,
		OwnerUserID:  userID,
		ItemIDs:      itemIDs,
		ParentID:     parentID,
		PasswordHash: passwordHash,
		CreatedAt:    now,
		ExpiresAt:    expiresAt,
	}
	shares = append(shares, rec)
	if err := h.savePhotoShares(r.Context(), shares); err != nil {
		slog.Error("failed to save photo shares", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	httpx.JSON(w, http.StatusOK, rec.toView(true))
}

// PurgeUser removes all photo shares owned by userID.
func (h *Handler) PurgeUser(ctx context.Context, userID string) {
	normID := guid.Normalize(userID)
	if normID == "" || h.store == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h.photoShareMu.Lock()
	defer h.photoShareMu.Unlock()

	shares, err := h.loadPhotoShares(ctx)
	if err != nil {
		slog.Warn("failed to load photo shares during user purge", "user_id", normID, "error", err)
		return
	}
	updated := make([]photoShareRecord, 0, len(shares))
	removed := false
	for _, s := range shares {
		if guid.Normalize(s.OwnerUserID) == normID {
			removed = true
			continue
		}
		updated = append(updated, s)
	}
	if !removed {
		return
	}
	if err := h.savePhotoShares(ctx, updated); err != nil {
		slog.Warn("failed to save photo shares during user purge", "user_id", normID, "error", err)
	}
}

func (h *Handler) handleDeletePhotoShare(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.PathValue("Token"))
	if token == "" {
		httpx.Error(w, http.StatusBadRequest, "share token is required")
		return
	}

	h.photoShareMu.Lock()
	defer h.photoShareMu.Unlock()

	shares, err := h.loadPhotoShares(r.Context())
	if err != nil {
		slog.Error("failed to load photo shares", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	isAdmin := !h.isNonAdminCaller(r)
	updated := make([]photoShareRecord, 0, len(shares))
	found := false
	for _, s := range shares {
		if s.Token == token {
			if !isAdmin && guid.Normalize(s.OwnerUserID) != userID {
				httpx.Error(w, http.StatusForbidden, "forbidden")
				return
			}
			found = true
			continue
		}
		updated = append(updated, s)
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "photo share not found")
		return
	}
	if err := h.savePhotoShares(r.Context(), updated); err != nil {
		slog.Error("failed to save photo shares", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	httpx.NoContent(w)
}

type shareOwnerPolicy struct {
	isAdmin          bool
	allowedLibraries []string
	policy           dto.UserPolicy
}

func (h *Handler) resolveShareOwnerPolicy(ctx context.Context, share *photoShareRecord) (shareOwnerPolicy, bool) {
	if share == nil {
		return shareOwnerPolicy{}, false
	}
	if h.userRepo == nil {
		return shareOwnerPolicy{isAdmin: true}, true
	}
	ownerID := guid.Normalize(share.OwnerUserID)
	if ownerID == "" {
		return shareOwnerPolicy{}, false
	}
	owner, err := h.userRepo.GetUserByID(ctx, ownerID)
	if err != nil || owner == nil || owner.Policy.IsDisabled {
		return shareOwnerPolicy{}, false
	}
	if owner.IsAdmin || owner.Policy.IsAdministrator {
		return shareOwnerPolicy{isAdmin: true, policy: owner.Policy}, true
	}
	var allowed []string
	if h.repo != nil {
		allowed = h.repo.AllowedLibraryIDsForPolicy(ctx, owner.Policy)
	} else if !owner.Policy.EnableAllFolders {
		allowed = make([]string, 0, len(owner.Policy.EnabledFolders))
		for _, fid := range owner.Policy.EnabledFolders {
			if norm := guid.Normalize(fid); norm != "" {
				allowed = append(allowed, norm)
			}
		}
	}
	return shareOwnerPolicy{
		isAdmin:          false,
		allowedLibraries: allowed,
		policy:           owner.Policy,
	}, true
}

func (h *Handler) checkPhotoSharePasswordRateLimit(ip, token string, now time.Time) bool {
	key := strings.TrimSpace(ip) + ":" + strings.TrimSpace(token)
	cutoff := now.Add(-photoSharePwRateWindow)

	h.photoShareRateMu.Lock()
	defer h.photoShareRateMu.Unlock()

	if h.photoSharePwRates == nil {
		h.photoSharePwRates = make(map[string][]time.Time)
	}
	if _, exists := h.photoSharePwRates[key]; !exists && len(h.photoSharePwRates) >= photoShareRateMaxBuckets {
		for k, ts := range h.photoSharePwRates {
			kept := ts[:0]
			for _, t := range ts {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(h.photoSharePwRates, k)
			} else {
				h.photoSharePwRates[k] = kept
			}
		}
		if len(h.photoSharePwRates) >= photoShareRateMaxBuckets {
			return false
		}
	}

	ts := h.photoSharePwRates[key]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= photoSharePwRateLimit {
		h.photoSharePwRates[key] = kept
		return false
	}
	h.photoSharePwRates[key] = append(kept, now)
	return true
}

func (h *Handler) shareCookieSigningKey() []byte {
	h.photoShareCookieKeyMu.Lock()
	defer h.photoShareCookieKeyMu.Unlock()
	if len(h.photoShareCookieKey) == 0 {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			sum := sha256.Sum256([]byte(fmt.Sprintf("ambra-share-%d", time.Now().UnixNano())))
			key = sum[:]
		}
		h.photoShareCookieKey = key
	}
	return h.photoShareCookieKey
}

func sharePasswordHashPrefix(hash string) string {
	if len(hash) > 32 {
		return hash[:32]
	}
	return hash
}

func (h *Handler) computeShareAuthMAC(token, passwordHash string, expUnix int64) []byte {
	mac := hmac.New(sha256.New, h.shareCookieSigningKey())
	_, _ = fmt.Fprintf(mac, "%s|%s|%d", token, sharePasswordHashPrefix(passwordHash), expUnix)
	return mac.Sum(nil)
}

func isShareRequestHTTPS(r *http.Request) bool {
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

func shareAuthCookieName(token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return photoShareCookieName
	}
	return photoShareCookieName + "_" + trimmed
}

func (h *Handler) setShareAuthCookie(w http.ResponseWriter, r *http.Request, share *photoShareRecord, now int64) {
	expUnix := now + int64(photoShareCookieTTL.Seconds())
	sig := base64.RawURLEncoding.EncodeToString(h.computeShareAuthMAC(share.Token, share.PasswordHash, expUnix))
	http.SetCookie(w, &http.Cookie{
		Name:     shareAuthCookieName(share.Token),
		Value:    fmt.Sprintf("%d.%s", expUnix, sig),
		Path:     "/",
		HttpOnly: true,
		Secure:   isShareRequestHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(photoShareCookieTTL.Seconds()),
		Expires:  time.Unix(expUnix, 0).UTC(),
	})
}

func (h *Handler) verifyShareAuthCookieValue(val string, share *photoShareRecord, now int64) bool {
	if val == "" {
		return false
	}
	parts := strings.SplitN(val, ".", 2)
	if len(parts) != 2 {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || expUnix <= now {
		return false
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(gotMAC) == 0 {
		return false
	}
	expectedMAC := h.computeShareAuthMAC(share.Token, share.PasswordHash, expUnix)
	return hmac.Equal(gotMAC, expectedMAC)
}

func (h *Handler) verifyShareAuthCookie(r *http.Request, share *photoShareRecord, now int64) bool {
	if c, err := r.Cookie(shareAuthCookieName(share.Token)); err == nil && c != nil {
		if h.verifyShareAuthCookieValue(c.Value, share, now) {
			return true
		}
	}
	// Backward-compatible read fallback to legacy unscoped cookie name.
	if c, err := r.Cookie(photoShareCookieName); err == nil && c != nil {
		return h.verifyShareAuthCookieValue(c.Value, share, now)
	}
	return false
}

func (h *Handler) validatePublicShareAccess(w http.ResponseWriter, r *http.Request, setCookie bool) (*photoShareRecord, bool) {
	token := strings.TrimSpace(r.PathValue("Token"))
	share, err := h.findPhotoShare(r.Context(), token)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "share not found")
		return nil, false
	}
	if err != nil {
		slog.Error("failed to load photo share", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return nil, false
	}
	nowTime := time.Now()
	now := nowTime.Unix()
	if share.isExpired(now) {
		httpx.Error(w, http.StatusGone, "share link has expired")
		return nil, false
	}
	// Verify share owner still exists and is not disabled.
	if _, ownerOK := h.resolveShareOwnerPolicy(r.Context(), share); !ownerOK {
		httpx.Error(w, http.StatusNotFound, "share not found")
		return nil, false
	}
	if share.PasswordHash != "" {
		if !h.verifyShareAuthCookie(r, share, now) {
			if !h.checkPhotoSharePasswordRateLimit(netutil.ClientIP(r), share.Token, nowTime) {
				httpx.Error(w, http.StatusTooManyRequests, "too many password attempts")
				return nil, false
			}
			pw := extractSharePassword(r)
			if !verifySharePassword(share.PasswordHash, pw) {
				httpx.JSON(w, http.StatusUnauthorized, map[string]bool{
					"RequiresPassword": true,
				})
				return nil, false
			}
			if setCookie {
				h.setShareAuthCookie(w, r, share, now)
			}
		}
	}
	return share, true
}

func (h *Handler) isPhotoAllowedForShareOwner(ctx context.Context, rec *sqlite.ItemRecord, ownerPol shareOwnerPolicy) bool {
	if rec == nil || !strings.EqualFold(rec.Type, "Photo") {
		return false
	}
	if !ownerPol.isAdmin {
		if ownerPol.allowedLibraries != nil && rec.LibraryID != "" && rec.LibraryID != "collections" && !isLibraryAllowed(rec.LibraryID, ownerPol.allowedLibraries) {
			return false
		}
		if blocked, bErr := h.repo.IsItemBlockedByPolicy(ctx, rec, ownerPol.policy); bErr != nil || blocked {
			return false
		}
	}
	return true
}

func (h *Handler) resolveSharedPhotoItems(ctx context.Context, share *photoShareRecord) ([]dto.BaseItemDto, error) {
	ownerPol, ok := h.resolveShareOwnerPolicy(ctx, share)
	if !ok {
		return []dto.BaseItemDto{}, nil
	}

	items := make([]dto.BaseItemDto, 0, len(share.ItemIDs))
	seen := make(map[string]struct{}, len(share.ItemIDs))

	addDTO := func(d *dto.BaseItemDto) {
		if d == nil || !strings.EqualFold(d.Type, "Photo") {
			return
		}
		normID := guid.Normalize(d.Id)
		if _, dup := seen[normID]; dup {
			return
		}
		seen[normID] = struct{}{}
		h.hydratePhotoEXIF(ctx, d)
		dto.SanitizeItemPaths(d)
		items = append(items, *d)
	}

	for _, id := range share.ItemIDs {
		rec, err := h.repo.GetItemRecordByID(ctx, id)
		if err != nil || !h.isPhotoAllowedForShareOwner(ctx, rec, ownerPol) {
			continue
		}
		d, err := h.repo.GetItemByID(ctx, h.serverID(), "", rec.ID)
		if err != nil || d == nil {
			continue
		}
		addDTO(d)
	}

	if share.ParentID != "" {
		filter := sqlite.ItemFilter{
			ServerID:         h.serverID(),
			IncludeItemTypes: []string{"Photo"},
			SortBy:           []string{"PremiereDate", "SortName"},
			SortOrder:        "Descending",
			Limit:            maxCollectionsQueryLimit,
			Fields:           []string{"Overview", "ProviderIds", "DateCreated"},
		}
		if !ownerPol.isAdmin {
			filter.AllowedLibraryIDs = ownerPol.allowedLibraries
			filter.MaxParentalRating = ownerPol.policy.MaxParentalRating
			filter.BlockUnratedItems = ownerPol.policy.BlockUnratedItems
			filter.BlockedTags = ownerPol.policy.BlockedTags
			filter.AllowedTags = ownerPol.policy.AllowedTags
		}
		if lib, libErr := h.repo.GetLibrary(ctx, share.ParentID); libErr == nil && lib != nil {
			filter.LibraryID = lib.ID
			filter.Recursive = true
		} else {
			filter.ParentID = share.ParentID
		}
		children, _, err := h.repo.QueryItems(ctx, filter)
		if err != nil {
			return nil, err
		}
		for i := range children {
			addDTO(&children[i])
		}
	}
	return items, nil
}

func (h *Handler) isItemInShare(ctx context.Context, share *photoShareRecord, itemID string) (*sqlite.ItemRecord, bool) {
	normID := guid.Normalize(itemID)
	if normID == "" {
		return nil, false
	}
	ownerPol, ok := h.resolveShareOwnerPolicy(ctx, share)
	if !ok {
		return nil, false
	}
	for _, id := range share.ItemIDs {
		if guid.Normalize(id) == normID {
			rec, err := h.repo.GetItemRecordByID(ctx, normID)
			if err != nil || !h.isPhotoAllowedForShareOwner(ctx, rec, ownerPol) {
				return nil, false
			}
			return rec, true
		}
	}
	if share.ParentID != "" {
		rec, err := h.repo.GetItemRecordByID(ctx, normID)
		if err != nil || !h.isPhotoAllowedForShareOwner(ctx, rec, ownerPol) {
			return nil, false
		}
		normParent := guid.Normalize(share.ParentID)
		if guid.Normalize(rec.ParentID) == normParent || guid.Normalize(rec.LibraryID) == normParent {
			return rec, true
		}
	}
	return nil, false
}

func (h *Handler) handleGetPublicPhotoShare(w http.ResponseWriter, r *http.Request) {
	share, ok := h.validatePublicShareAccess(w, r, true)
	if !ok {
		return
	}
	items, err := h.resolveSharedPhotoItems(r.Context(), share)
	if err != nil {
		slog.Error("failed to resolve shared photo items", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	httpx.JSON(w, http.StatusOK, publicPhotoShareResponse{
		Share:            share.toView(false),
		Items:            items,
		TotalRecordCount: len(items),
	})
}

func isPathContainedInRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func resolveSafeSharedImagePath(path string, libraryRoots []string) (string, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	openPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	tfi, err := os.Stat(openPath)
	if err != nil {
		return "", err
	}
	if !tfi.Mode().IsRegular() {
		return "", fmt.Errorf("image path %q is not a regular file", filepath.Base(path))
	}
	if tfi.Size() > maxSharedImageFileSize {
		return "", fmt.Errorf("image file %q exceeds max size", filepath.Base(path))
	}

	if len(libraryRoots) > 0 {
		contained := false
		for _, root := range libraryRoots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			resolvedRoot, rErr := filepath.EvalSymlinks(root)
			if rErr != nil {
				continue
			}
			if isPathContainedInRoot(resolvedRoot, openPath) {
				contained = true
				break
			}
		}
		if !contained {
			return "", fmt.Errorf("image path %q escapes library root", filepath.Base(path))
		}
	} else if lfi.Mode()&os.ModeSymlink != 0 {
		resolvedDir, dErr := filepath.EvalSymlinks(filepath.Dir(path))
		if dErr != nil {
			return "", dErr
		}
		if !isPathContainedInRoot(resolvedDir, openPath) {
			return "", fmt.Errorf("image symlink %q escapes parent directory", filepath.Base(path))
		}
	}
	return openPath, nil
}

func sharedImageContentType(path string, data []byte) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	case ".avif":
		return "image/avif"
	case ".heic":
		return "image/heic"
	case ".heif":
		return "image/heif"
	default:
		ct := http.DetectContentType(data)
		if strings.HasPrefix(ct, "image/") {
			return ct
		}
		return "application/octet-stream"
	}
}

func (h *Handler) handleGetPublicPhotoShareImage(w http.ResponseWriter, r *http.Request) {
	share, ok := h.validatePublicShareAccess(w, r, false)
	if !ok {
		return
	}
	itemID := guid.Normalize(r.PathValue("ItemId"))
	rec, belongs := h.isItemInShare(r.Context(), share, itemID)
	if !belongs || rec == nil {
		httpx.Error(w, http.StatusNotFound, "image not found")
		return
	}

	var imgPath string
	var customImgPath string
	if imgRec, err := h.repo.GetImageByItemAndType(r.Context(), rec.ID, "Primary", 0); err == nil && imgRec != nil && imgRec.Path != "" {
		customImgPath = imgRec.Path
		imgPath = imgRec.Path
	} else if strings.EqualFold(rec.Type, "Photo") && rec.Path != "" {
		imgPath = rec.Path
	}
	if imgPath == "" {
		httpx.Error(w, http.StatusNotFound, "image not found")
		return
	}

	lib, libErr := h.repo.GetLibrary(r.Context(), rec.LibraryID)
	if libErr != nil || lib == nil || len(lib.Paths) == 0 {
		httpx.Error(w, http.StatusNotFound, "image not found")
		return
	}

	allowedRoots := make([]string, 0, len(lib.Paths)+1)
	allowedRoots = append(allowedRoots, lib.Paths...)
	if h.cfg != nil {
		if dataDir := strings.TrimSpace(h.cfg.Snapshot().DataDir); dataDir != "" {
			allowedRoots = append(allowedRoots, filepath.Join(dataDir, "metadata", "images", rec.ID))
		}
	}

	openPath, err := resolveSafeSharedImagePath(imgPath, allowedRoots)
	if err != nil && customImgPath != "" && strings.EqualFold(rec.Type, "Photo") && rec.Path != "" && filepath.Clean(rec.Path) != filepath.Clean(customImgPath) {
		if fallbackPath, fbErr := resolveSafeSharedImagePath(rec.Path, lib.Paths); fbErr == nil {
			openPath, err = fallbackPath, nil
		}
	}
	if err != nil {
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		slog.Error("failed to resolve shared photo image", "item_id", rec.ID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load image")
		return
	}

	f, err := os.Open(openPath)
	if err != nil {
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		slog.Error("failed to open shared photo image", "item_id", rec.ID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load image")
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxSharedImageFileSize {
		httpx.Error(w, http.StatusInternalServerError, "failed to load image")
		return
	}

	var sniffBuf [512]byte
	n, readErr := io.ReadFull(f, sniffBuf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		slog.Error("failed to sniff shared photo image", "item_id", rec.ID, "error", readErr)
		httpx.Error(w, http.StatusInternalServerError, "failed to load image")
		return
	}
	head := sniffBuf[:n]
	ct := sharedImageContentType(openPath, head)

	w.Header().Set("X-Content-Type-Options", "nosniff")
	if share.PasswordHash != "" {
		w.Header().Set("Cache-Control", "private, max-age=3600")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}

	if imaging.IsFFmpegFallbackImage(openPath, ct, head) {
		jpegData, tErr := imaging.TranscodeToJPEG(r.Context(), openPath)
		if tErr != nil {
			slog.Error("failed to transcode shared photo image", "item_id", rec.ID, "error", tErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to decode image")
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(jpegData)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(jpegData)
		}
		return
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		slog.Error("failed to seek shared photo image", "item_id", rec.ID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load image")
		return
	}
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, filepath.Base(openPath), fi.ModTime(), f)
}
