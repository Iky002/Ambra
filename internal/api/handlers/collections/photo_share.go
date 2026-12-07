package collections

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	photoSharesConfigKey   = "photo_shares"
	maxPhotoShares         = 500
	maxSharedImageFileSize = 50 << 20 // 50 MiB
	maxSharePasswordBytes  = 72       // bcrypt limit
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

	// Verify caller has access to all requested items.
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

func (h *Handler) validatePublicShareAccess(w http.ResponseWriter, r *http.Request) (*photoShareRecord, bool) {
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
	if share.isExpired(time.Now().Unix()) {
		httpx.Error(w, http.StatusGone, "share link has expired")
		return nil, false
	}
	if share.PasswordHash != "" {
		pw := extractSharePassword(r)
		if !verifySharePassword(share.PasswordHash, pw) {
			httpx.JSON(w, http.StatusUnauthorized, map[string]bool{
				"RequiresPassword": true,
			})
			return nil, false
		}
	}
	return share, true
}

func (h *Handler) resolveSharedPhotoItems(ctx context.Context, share *photoShareRecord) ([]dto.BaseItemDto, error) {
	items := make([]dto.BaseItemDto, 0, len(share.ItemIDs))
	seen := make(map[string]struct{}, len(share.ItemIDs))

	addDTO := func(d *dto.BaseItemDto) {
		if d == nil {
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
		d, err := h.repo.GetItemByID(ctx, h.serverID(), "", id)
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
	for _, id := range share.ItemIDs {
		if guid.Normalize(id) == normID {
			rec, err := h.repo.GetItemRecordByID(ctx, normID)
			if err != nil || rec == nil {
				return nil, false
			}
			return rec, true
		}
	}
	if share.ParentID != "" {
		rec, err := h.repo.GetItemRecordByID(ctx, normID)
		if err != nil || rec == nil || !strings.EqualFold(rec.Type, "Photo") {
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
	share, ok := h.validatePublicShareAccess(w, r)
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

func readSafeSharedImageFile(path string) ([]byte, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	openPath := path
	if lfi.Mode()&os.ModeSymlink != 0 {
		resolvedTarget, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(resolvedDir, resolvedTarget)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return nil, fmt.Errorf("image symlink %q escapes parent directory", filepath.Base(path))
		}
		tfi, err := os.Stat(resolvedTarget)
		if err != nil {
			return nil, err
		}
		if !tfi.Mode().IsRegular() {
			return nil, fmt.Errorf("image symlink target %q is not a regular file", filepath.Base(path))
		}
		openPath = resolvedTarget
	} else if !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("image path %q is not a regular file", filepath.Base(path))
	}

	f, err := os.Open(openPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > maxSharedImageFileSize {
		return nil, fmt.Errorf("image file %q exceeds max size", filepath.Base(path))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSharedImageFileSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSharedImageFileSize {
		return nil, fmt.Errorf("image file %q exceeds max size", filepath.Base(path))
	}
	return data, nil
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
	share, ok := h.validatePublicShareAccess(w, r)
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
	if imgRec, err := h.repo.GetImageByItemAndType(r.Context(), rec.ID, "Primary", 0); err == nil && imgRec != nil && imgRec.Path != "" {
		imgPath = imgRec.Path
	} else if strings.EqualFold(rec.Type, "Photo") && rec.Path != "" {
		imgPath = rec.Path
	}
	if imgPath == "" {
		httpx.Error(w, http.StatusNotFound, "image not found")
		return
	}

	data, err := readSafeSharedImageFile(imgPath)
	if err != nil {
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		slog.Error("failed to read shared photo image", "item_id", rec.ID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load image")
		return
	}

	ct := sharedImageContentType(imgPath, data)
	if imaging.IsFFmpegFallbackImage(imgPath, ct, data) {
		jpegData, tErr := imaging.TranscodeToJPEG(r.Context(), imgPath)
		if tErr != nil {
			slog.Error("failed to transcode shared photo image", "item_id", rec.ID, "error", tErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to decode image")
			return
		}
		data = jpegData
		ct = "image/jpeg"
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	if share.PasswordHash != "" {
		w.Header().Set("Cache-Control", "private, max-age=3600")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
