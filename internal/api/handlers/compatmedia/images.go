package compatmedia

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/tmdb"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	maxRemoteImageDownloadBytes = 15 * 1024 * 1024
	remoteImageUserAgent        = "Ambra-Media-Server/1.0"
)

type remoteImageFetcher interface {
	FetchImages(ctx context.Context, itemType, tmdbID string) ([]tmdb.RemoteImageCandidate, error)
}

type remoteImageByTMDBIDFetcher interface {
	FetchImagesByTMDBID(ctx context.Context, itemType, tmdbID string) ([]tmdb.RemoteImageCandidate, error)
}

type imageInfoDTO struct {
	ImageType  string `json:"ImageType"`
	ImageIndex *int   `json:"ImageIndex,omitempty"`
	Path       string `json:"Path,omitempty"`
	Filename   string `json:"Filename,omitempty"`
	Height     int    `json:"Height,omitempty"`
	Width      int    `json:"Width,omitempty"`
	Size       int64  `json:"Size,omitempty"`
	ImageTag   string `json:"ImageTag,omitempty"`
}

func (h *Handler) handleListItemImages(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemOrEntityID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	hidePath := h.isNonAdminCaller(r)
	out := make([]imageInfoDTO, 0)
	if h.store != nil {
		rows, err := h.store.Reader.QueryContext(r.Context(),
			`SELECT image_type, image_index, path, tag, COALESCE(width, 0), COALESCE(height, 0)
			 FROM item_images WHERE item_id = ? ORDER BY image_type ASC, image_index ASC`, itemID)
		if err != nil {
			slog.Error("failed to list item images", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to list item images")
			return
		}
		defer rows.Close()
		for rows.Next() {
			var imgType, imgPath, tag string
			var idx, width, height int
			if err := rows.Scan(&imgType, &idx, &imgPath, &tag, &width, &height); err != nil {
				continue
			}
			var size int64
			if st, err := os.Stat(imgPath); err == nil {
				size = st.Size()
			}
			displayPath := imgPath
			if hidePath {
				displayPath = ""
			}
			idxCopy := idx
			out = append(out, imageInfoDTO{
				ImageType:  imgType,
				ImageIndex: &idxCopy,
				Path:       displayPath,
				Filename:   filepath.Base(imgPath),
				Width:      width,
				Height:     height,
				Size:       size,
				ImageTag:   tag,
			})
		}
	}
	httpx.JSON(w, http.StatusOK, out)
}

func clampImageDim(v int) int {
	if v <= 0 {
		return 0
	}
	if v > maxImageResizeDimension {
		return maxImageResizeDimension
	}
	return v
}

type privateImageResponseWriter struct {
	http.ResponseWriter
}

func (pw *privateImageResponseWriter) WriteHeader(code int) {
	if code == http.StatusOK || code == http.StatusNotModified {
		pw.Header().Set("Cache-Control", "private, max-age=86400")
	}
	pw.ResponseWriter.WriteHeader(code)
}

func (pw *privateImageResponseWriter) Write(b []byte) (int, error) {
	cc := strings.ToLower(strings.TrimSpace(pw.Header().Get("Cache-Control")))
	if cc == "" || strings.HasPrefix(cc, "public") {
		pw.Header().Set("Cache-Control", "private, max-age=86400")
	}
	return pw.ResponseWriter.Write(b)
}

func computeSyntheticLibraryCoverTag(libraryID, childTag string) string {
	normLib := guid.Normalize(libraryID)
	childTag = strings.TrimSpace(childTag)
	if normLib == "" || childTag == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("ambra-libcover:" + normLib + ":" + childTag))
	return hex.EncodeToString(sum[:8])
}

func computeChapterImageTag(itemID string, idx int, startTicks int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("chapter:%s:%d:%d", guid.Normalize(itemID), idx, startTicks)))
	return hex.EncodeToString(sum[:8])
}

func constantTimeTagEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func extractAnonymousTagParam(r *http.Request) string {
	if qTag := strings.TrimSpace(httpx.ParseQuery(r).Get("tag")); qTag != "" {
		return qTag
	}
	pTag := strings.TrimSpace(chi.URLParam(r, "Tag"))
	switch strings.ToLower(pTag) {
	case "", "0", "-", "null", "none", "undefined":
		return ""
	default:
		return pTag
	}
}

func (h *Handler) isGlobalRemoteAccessEnabled() bool {
	if h.cfg != nil {
		return h.cfg.Snapshot().IsGlobalRemoteAccessEnabled()
	}
	return true
}

func (h *Handler) resolveImageCaller(r *http.Request) (req *http.Request, authed bool, remoteDenied bool) {
	isLocal := netutil.IsLocalOrLANRequest(r)
	checkUser := func(u *sqlite.UserRecord) (bool, bool) {
		if u == nil || u.IsDisabled || u.Policy.IsDisabled {
			return false, !isLocal && !h.isGlobalRemoteAccessEnabled()
		}
		if !isLocal {
			if !h.isGlobalRemoteAccessEnabled() {
				return false, true
			}
			if !(u.IsAdmin || u.Policy.IsAdministrator) && !u.Policy.EnableRemoteAccess {
				return false, true
			}
		}
		return true, false
	}

	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAPIKey {
			return r, true, false
		}
		u := ac.User
		if h.userRepo != nil && u != nil {
			if fresh, err := h.userRepo.GetUserByID(r.Context(), guid.Normalize(u.ID)); err == nil && fresh != nil {
				u = fresh
			}
		}
		okAuth, denied := checkUser(u)
		return r, okAuth, denied
	}
	if h.auth.UserIDFromCtx != nil {
		if cid := strings.TrimSpace(h.auth.UserIDFromCtx(r.Context())); cid != "" {
			normCID := guid.Normalize(cid)
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), normCID); err == nil && u != nil {
					okAuth, denied := checkUser(u)
					return r, okAuth, denied
				}
				return r, false, !isLocal && !h.isGlobalRemoteAccessEnabled()
			}
			if !isLocal && !h.isGlobalRemoteAccessEnabled() {
				return r, false, true
			}
			return r, true, false
		}
	}
	if tok := strings.TrimSpace(middleware.ExtractClientInfo(r).Token); tok != "" && h.userRepo != nil {
		if _, err := h.userRepo.GetAPIKey(r.Context(), tok); err == nil {
			r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{IsAPIKey: true}))
			return r, true, false
		}
		if at, err := h.userRepo.GetAccessToken(r.Context(), tok); err == nil && at != nil {
			if u, uErr := h.userRepo.GetUserByID(r.Context(), at.UserID); uErr == nil && u != nil {
				okAuth, denied := checkUser(u)
				if okAuth {
					r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: u}))
				}
				return r, okAuth, denied
			}
		}
	}
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		return r, false, true
	}
	return r, false, false
}

func (h *Handler) handleServeItemImageFull(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	imageType := chi.URLParam(r, "Type")
	idx, err := strconv.Atoi(chi.URLParam(r, "Index"))
	if err != nil || idx < 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid image index")
		return
	}
	r, authed, remoteDenied := h.resolveImageCaller(r)
	if remoteDenied {
		httpx.Error(w, http.StatusForbidden, "remote access is disabled")
		return
	}
	maxW, _ := strconv.Atoi(chi.URLParam(r, "MaxWidth"))
	maxH, _ := strconv.Atoi(chi.URLParam(r, "MaxHeight"))
	format := chi.URLParam(r, "Format")

	opts := imaging.Options{
		MaxWidth:  clampImageDim(maxW),
		MaxHeight: clampImageDim(maxH),
		Format:    format,
	}
	if h.imaging == nil {
		httpx.Error(w, http.StatusNotFound, "image service unavailable")
		return
	}

	if authed {
		if h.repo != nil {
			itemRec, itemErr := h.repo.GetItemRecordByID(r.Context(), itemID)
			if itemErr != nil && !errors.Is(itemErr, sqlite.ErrNotFound) {
				slog.Error("failed to verify item access for image", "item_id", itemID, "error", itemErr)
				httpx.Error(w, http.StatusInternalServerError, "failed to serve item image")
				return
			}
			if itemRec != nil {
				if !h.canAccessItem(r, itemRec) {
					httpx.Error(w, http.StatusForbidden, "access denied")
					return
				}
			} else if !h.canAccessItemOrEntityID(r, itemID) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
		}
	} else if h.repo != nil {
		reqTag := extractAnonymousTagParam(r)
		if reqTag == "" {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		imgRec, imgErr := h.repo.GetImageByItemAndType(r.Context(), itemID, imageType, idx)
		if imgErr != nil && !errors.Is(imgErr, sqlite.ErrNotFound) {
			slog.Error("failed to query image record", "item_id", itemID, "image_type", imageType, "error", imgErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to serve item image")
			return
		}
		if errors.Is(imgErr, sqlite.ErrNotFound) || imgRec == nil {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		tagMatched := constantTimeTagEqual(reqTag, imgRec.Tag)
		if !tagMatched && strings.EqualFold(imageType, "Chapter") {
			if itemRec, rErr := h.repo.GetItemRecordByID(r.Context(), itemID); rErr == nil && itemRec != nil && idx < len(itemRec.Extra.Chapters) {
				expectedChTag := computeChapterImageTag(itemRec.ID, idx, itemRec.Extra.Chapters[idx].StartPositionTicks)
				tagMatched = constantTimeTagEqual(reqTag, expectedChTag)
			}
		}
		if !tagMatched {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
	}

	pw := &privateImageResponseWriter{ResponseWriter: w}
	if err := h.imaging.ServeHTTPWithOptions(pw, r, itemID, imageType, idx, opts); err != nil {
		if errors.Is(err, sqlite.ErrNotFound) || os.IsNotExist(err) {
			// Chapter thumbnails are generated exclusively by the scheduled task; never extract on page load.
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		if errors.Is(err, os.ErrPermission) {
			imgPath := itemID
			if h.repo != nil {
				if rec, rErr := h.repo.GetImageByItemAndType(r.Context(), itemID, imageType, idx); rErr == nil && rec != nil && rec.Path != "" {
					imgPath = rec.Path
				}
			}
			logAndWritePermissionDenied(w, imgPath, err)
			return
		}
		slog.Error("failed to serve item image", "item_id", itemID, "image_type", imageType, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to serve item image")
	}
}

func (h *Handler) resolveItemMediaPath(ctx context.Context, itemID string, rec *sqlite.ItemRecord) (string, error) {
	if sources, err := h.repo.GetMediaSourcesByItemID(ctx, itemID); err == nil && len(sources) > 0 && strings.TrimSpace(sources[0].Path) != "" {
		return sources[0].Path, nil
	}
	if rec != nil && strings.TrimSpace(rec.Path) != "" {
		return rec.Path, nil
	}
	return "", sqlite.ErrNotFound
}

func (h *Handler) handleUploadItemImage(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	imageType, ok := normalizeAllowedImageType(chi.URLParam(r, "Type"))
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "unsupported image type")
		return
	}
	idx := 0
	if rawIdx := chi.URLParam(r, "Index"); rawIdx != "" {
		parsed, err := strconv.Atoi(rawIdx)
		if err != nil || parsed < 0 {
			httpx.Error(w, http.StatusBadRequest, "invalid image index")
			return
		}
		idx = parsed
	}
	if _, err := h.repo.GetItemRecordByID(r.Context(), itemID); errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	} else if err != nil {
		slog.Error("failed to load item for image upload", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 20<<20))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "failed to read image body")
		return
	}
	data := decodeImageBody(rawBody, r.Header.Get("Content-Type"))
	if len(data) == 0 {
		httpx.NoContent(w)
		return
	}
	rasterCT, ok := safeRasterImageType(data)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "unsupported or invalid raster image")
		return
	}

	var prevPath string
	if h.store != nil {
		_ = h.store.Reader.QueryRowContext(r.Context(),
			`SELECT path FROM item_images WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
			itemID, imageType, idx,
		).Scan(&prevPath)
	}

	ext := imageExtForData(data, rasterCT)
	var filePath string
	if h.scanner != nil && idx == 0 {
		if localPath, saved, localErr := h.scanner.SaveItemLocalImage(r.Context(), itemID, imageType, ext, data); localErr == nil && saved && localPath != "" {
			filePath = localPath
		}
	}
	if filePath == "" {
		baseDir := os.TempDir()
		if dataDir := h.configDataDir(); dataDir != "" {
			baseDir = filepath.Join(dataDir, "metadata", "images", itemID)
		} else {
			baseDir = filepath.Join(baseDir, "ambra-images", itemID)
		}
		if err := os.MkdirAll(baseDir, 0o755); err != nil {
			slog.Error("failed to create image directory", "dir", baseDir, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to save image")
			return
		}
		var err error
		filePath, err = safeImageFilePath(baseDir, imageType, idx, ext)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid image path")
			return
		}
		if err := os.WriteFile(filePath, data, 0o644); err != nil {
			slog.Error("failed to write uploaded image", "path", filePath, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to save image")
			return
		}
	}

	width, height := 0, 0
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		width, height = cfg.Width, cfg.Height
	}
	tag := guid.New()[:16]
	if h.store != nil {
		_, err = h.store.Writer.ExecContext(r.Context(), `
			INSERT INTO item_images (item_id, image_type, image_index, path, tag, width, height)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(item_id, image_type, image_index) DO UPDATE SET
				path = excluded.path, tag = excluded.tag, width = excluded.width, height = excluded.height`,
			itemID, imageType, idx, filePath, tag, width, height,
		)
		if err != nil {
			slog.Error("failed to persist uploaded image record", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to save image record")
			return
		}
	}
	h.cleanupReplacedImageFile(prevPath, filePath)
	httpx.NoContent(w)
}

func safeRasterImageType(data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	detected := normalizeContentType(http.DetectContentType(data))
	switch detected {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return detected, true
	default:
		return "", false
	}
}

func (h *Handler) configDataDir() string {
	if h.cfg == nil {
		return ""
	}
	return strings.TrimSpace(h.cfg.Snapshot().DataDir)
}

func (h *Handler) isManagedImageStillReferenced(ctx context.Context, paths ...string) bool {
	if h == nil || h.store == nil || h.store.Reader == nil {
		return false
	}
	seen := make(map[string]bool, len(paths)*2)
	for _, p := range paths {
		raw := strings.TrimSpace(p)
		if raw == "" {
			continue
		}
		candidates := []string{raw, filepath.Clean(raw)}
		for _, c := range candidates {
			if c == "" || c == "." || seen[c] {
				continue
			}
			seen[c] = true
			var cnt int
			if err := h.store.Reader.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM item_images WHERE path = ?`, c,
			).Scan(&cnt); err == nil && cnt > 0 {
				return true
			}
		}
	}
	return false
}

func (h *Handler) cleanupReplacedImageFile(oldPath, newPath string) {
	oldClean := filepath.Clean(strings.TrimSpace(oldPath))
	newClean := filepath.Clean(strings.TrimSpace(newPath))
	if oldClean == "" || oldClean == "." || oldClean == newClean {
		return
	}
	if h.isManagedImageStillReferenced(context.Background(), oldPath, oldClean) {
		return
	}
	managedDirs := []string{filepath.Join(os.TempDir(), "ambra-images")}
	if dataDir := h.configDataDir(); dataDir != "" {
		managedDirs = append(managedDirs, filepath.Join(dataDir, "metadata", "images"))
	}
	for _, root := range managedDirs {
		rel, err := filepath.Rel(filepath.Clean(root), oldClean)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			_ = os.Remove(oldClean)
			return
		}
	}
}

func decodeImageBody(raw []byte, contentType string) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	// If it already looks like binary image magic bytes, keep as-is.
	if bytes.HasPrefix(trimmed, []byte{0x89, 'P', 'N', 'G'}) ||
		bytes.HasPrefix(trimmed, []byte{0xFF, 0xD8, 0xFF}) ||
		bytes.HasPrefix(trimmed, []byte("GIF8")) ||
		bytes.HasPrefix(trimmed, []byte("RIFF")) {
		return trimmed
	}
	// Emby clients often POST base64-encoded image bytes with Content-Type: image/* or text/plain.
	if dec, err := base64.StdEncoding.DecodeString(string(trimmed)); err == nil && len(dec) > 0 {
		return dec
	}
	if strings.Contains(strings.ToLower(contentType), "image/") {
		return raw
	}
	return trimmed
}

func imageExtForData(data []byte, contentType string) string {
	ct := strings.ToLower(contentType)
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if strings.HasPrefix(detected, "image/") {
			ct = detected
		}
	}
	switch {
	case strings.Contains(ct, "png"):
		return ".png"
	case strings.Contains(ct, "gif"):
		return ".gif"
	case strings.Contains(ct, "webp"):
		return ".webp"
	default:
		return ".jpg"
	}
}

func (h *Handler) handleDeleteItemImage(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	imageType := chi.URLParam(r, "Type")
	idx := 0
	if rawIdx := chi.URLParam(r, "Index"); rawIdx != "" {
		parsed, err := strconv.Atoi(rawIdx)
		if err != nil || parsed < 0 {
			httpx.Error(w, http.StatusBadRequest, "invalid image index")
			return
		}
		idx = parsed
	}
	if h.store != nil {
		var imgPath string
		_ = h.store.Reader.QueryRowContext(r.Context(),
			`SELECT path FROM item_images WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
			itemID, imageType, idx,
		).Scan(&imgPath)
		_, _ = h.store.Writer.ExecContext(r.Context(),
			`DELETE FROM item_images WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
			itemID, imageType, idx,
		)
		if imgPath != "" {
			if dataDir := h.configDataDir(); dataDir != "" {
				managedRoot := filepath.Clean(filepath.Join(dataDir, "metadata", "images"))
				cleanImg := filepath.Clean(strings.TrimSpace(imgPath))
				if rel, err := filepath.Rel(managedRoot, cleanImg); err == nil &&
					rel != "." && rel != ".." &&
					!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
					!filepath.IsAbs(rel) &&
					!h.isManagedImageStillReferenced(r.Context(), imgPath, cleanImg) {
					_ = os.Remove(cleanImg)
				}
			}
		}
	}
	httpx.NoContent(w)
}

func (h *Handler) handleUpdateImageIndex(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	imageType := chi.URLParam(r, "Type")
	oldIdx, err := strconv.Atoi(chi.URLParam(r, "Index"))
	if err != nil || oldIdx < 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid image index")
		return
	}
	q := httpx.ParseQuery(r)
	newIdx := q.Int("newIndex", oldIdx)
	if newIdx < 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid newIndex")
		return
	}

	if h.store != nil && oldIdx != newIdx {
		tx, err := h.store.Writer.BeginTx(r.Context(), nil)
		if err != nil {
			slog.Error("failed to begin image index update tx", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
			return
		}
		defer tx.Rollback()

		var oldExists int
		if err := tx.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM item_images WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
			itemID, imageType, oldIdx,
		).Scan(&oldExists); err != nil {
			slog.Error("failed to check source image index", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
			return
		}
		if oldExists > 0 {
			var targetExists int
			if err := tx.QueryRowContext(r.Context(),
				`SELECT COUNT(*) FROM item_images WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
				itemID, imageType, newIdx,
			).Scan(&targetExists); err != nil {
				slog.Error("failed to check target image index", "item_id", itemID, "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
				return
			}
			if targetExists > 0 {
				const tempIdx = -999999
				if _, err := tx.ExecContext(r.Context(),
					`UPDATE item_images SET image_index = ? WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
					tempIdx, itemID, imageType, newIdx,
				); err != nil {
					slog.Error("failed to swap image index step 1", "item_id", itemID, "error", err)
					httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
					return
				}
				if _, err := tx.ExecContext(r.Context(),
					`UPDATE item_images SET image_index = ? WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
					newIdx, itemID, imageType, oldIdx,
				); err != nil {
					slog.Error("failed to swap image index step 2", "item_id", itemID, "error", err)
					httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
					return
				}
				if _, err := tx.ExecContext(r.Context(),
					`UPDATE item_images SET image_index = ? WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
					oldIdx, itemID, imageType, tempIdx,
				); err != nil {
					slog.Error("failed to swap image index step 3", "item_id", itemID, "error", err)
					httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
					return
				}
			} else {
				if _, err := tx.ExecContext(r.Context(),
					`UPDATE item_images SET image_index = ? WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
					newIdx, itemID, imageType, oldIdx,
				); err != nil {
					slog.Error("failed to update image index", "item_id", itemID, "error", err)
					httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
					return
				}
			}
			if err := tx.Commit(); err != nil {
				slog.Error("failed to commit image index update", "item_id", itemID, "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to update image index")
				return
			}
		}
	}
	httpx.NoContent(w)
}

func (h *Handler) handleSetImageURL(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	rawType := strings.TrimSpace(chi.URLParam(r, "Type"))
	if rawType == "" {
		rawType = "Primary"
	}
	imageType, ok := normalizeAllowedImageType(rawType)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "unsupported image type")
		return
	}
	idx := 0
	if rawIdx := chi.URLParam(r, "Index"); rawIdx != "" {
		parsed, err := strconv.Atoi(rawIdx)
		if err != nil || parsed < 0 {
			httpx.Error(w, http.StatusBadRequest, "invalid image index")
			return
		}
		idx = parsed
	}

	q := httpx.ParseQuery(r)
	rawURL := nonEmpty(q.Get("Url"), q.Get("ImageUrl"))
	if r.Body != nil {
		var body struct {
			Url      string `json:"Url"`
			ImageUrl string `json:"ImageUrl"`
		}
		if err := httpx.DecodeJSONLimit(r, &body, 0); err == nil {
			rawURL = nonEmpty(rawURL, body.Url, body.ImageUrl)
		}
	}
	if err := h.validateRemoteImageURL(rawURL); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := h.repo.GetItemRecordByID(r.Context(), itemID); errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	} else if err != nil {
		slog.Error("failed to load item for set image url", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}

	if err := h.downloadAndSaveItemImage(r.Context(), itemID, imageType, idx, rawURL); err != nil {
		slog.Error("failed to download remote image", "item_id", itemID, "url", rawURL, "error", err)
		httpx.Error(w, http.StatusBadGateway, "failed to download remote image")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) handleRemoteImages(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	q := httpx.ParseQuery(r)
	filterType := strings.TrimSpace(q.Get("Type"))
	startIndex := q.Int("StartIndex", 0)
	limit := q.Int("Limit", 0)

	providers := h.listImageProviderNames()
	images := make([]tmdb.RemoteImageCandidate, 0)

	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("failed to load item for remote images", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}
	if !h.canAccessItem(r, rec) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	filterProvider := strings.TrimSpace(q.Get("ProviderName"))
	tmdbID := lookupProviderID(rec.Extra.ProviderIDs, "tmdb")
	hasTMDBProvider := false
	seenURLs := make(map[string]struct{})
	queriedPluginIDs := make(map[string]bool)

	appendCand := func(c tmdb.RemoteImageCandidate) {
		if filterType != "" && !strings.EqualFold(c.Type, filterType) {
			return
		}
		if filterProvider != "" && !strings.EqualFold(c.ProviderName, filterProvider) {
			return
		}
		if c.Url != "" {
			if _, dup := seenURLs[c.Url]; dup {
				return
			}
			seenURLs[c.Url] = struct{}{}
		}
		images = append(images, c)
	}

	if h.registry != nil && tmdbID != "" {
		for _, p := range h.registry.MetadataProviders() {
			var (
				cands []tmdb.RemoteImageCandidate
				fErr  error
				ok    bool
			)
			if byID, okByID := p.(remoteImageByTMDBIDFetcher); okByID {
				ok = true
				cands, fErr = byID.FetchImagesByTMDBID(r.Context(), rec.Type, tmdbID)
			} else if legacy, okLegacy := p.(remoteImageFetcher); okLegacy {
				ok = true
				cands, fErr = legacy.FetchImages(r.Context(), rec.Type, tmdbID)
			}
			if !ok {
				continue
			}
			hasTMDBProvider = true
			queriedPluginIDs[p.Manifest().ID] = true
			if fErr != nil {
				continue
			}
			for _, c := range cands {
				appendCand(c)
			}
		}
	}
	if h.registry != nil {
		mq := plugins.MediaQuery{
			ItemType:      rec.Type,
			Title:         rec.Name,
			OriginalTitle: rec.OriginalTitle,
			Path:          rec.Path,
			ProviderIDs:   rec.Extra.ProviderIDs,
		}
		if rec.ProductionYear != nil {
			mq.Year = *rec.ProductionYear
		}
		if rec.ParentIndexNumber != nil {
			mq.SeasonNumber = *rec.ParentIndexNumber
		}
		if rec.IndexNumber != nil {
			mq.EpisodeNumber = *rec.IndexNumber
		}
		for _, ip := range h.registry.ImageProviders() {
			manifest := ip.Manifest()
			if strings.Contains(strings.ToLower(manifest.ID), "tmdb") {
				hasTMDBProvider = true
			}
			if queriedPluginIDs[manifest.ID] {
				continue
			}
			hits, fErr := ip.FetchImages(r.Context(), mq)
			if fErr != nil {
				continue
			}
			for _, hit := range hits {
				provName := strings.TrimSpace(hit.ProviderName)
				if provName == "" {
					provName = manifest.Name
				}
				providers = ensureProviderName(providers, provName)
				appendCand(tmdb.RemoteImageCandidate{
					ProviderName:    provName,
					Url:             hit.URL,
					ThumbnailUrl:    hit.ThumbnailURL,
					Width:           hit.Width,
					Height:          hit.Height,
					Language:        hit.Language,
					VoteAverage:     hit.Rating,
					CommunityRating: hit.Rating,
					Type:            hit.Type,
				})
			}
		}
	}
	if hasTMDBProvider {
		providers = ensureProviderName(providers, "TheMovieDb")
	}

	total := len(images)
	if startIndex > 0 {
		if startIndex >= len(images) {
			images = []tmdb.RemoteImageCandidate{}
		} else {
			images = images[startIndex:]
		}
	}
	if limit > 0 && len(images) > limit {
		images = images[:limit]
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"Images":           images,
		"TotalRecordCount": total,
		"Providers":        providers,
	})
}

func (h *Handler) handleRemoteImageProviders(w http.ResponseWriter, _ *http.Request) {
	names := h.listImageProviderNames()
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		out = append(out, map[string]any{
			"Name":            n,
			"SupportedImages": []string{"Primary", "Backdrop", "Logo", "Thumb", "Banner", "Art", "Disc"},
		})
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) listImageProviderNames() []string {
	names := []string{}
	if h.registry != nil {
		for _, m := range h.registry.List() {
			if !m.Enabled {
				continue
			}
			for _, k := range m.Kinds {
				if k == "image" || k == "metadata" {
					names = append(names, m.Name)
					break
				}
			}
		}
	}
	return names
}

func (h *Handler) handleDownloadRemoteImage(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	q := httpx.ParseQuery(r)
	rawType := strings.TrimSpace(q.Get("Type"))
	imageURL := nonEmpty(q.Get("ImageUrl"), q.Get("Url"))

	if r.Body != nil {
		var body struct {
			Type     string `json:"Type"`
			ImageUrl string `json:"ImageUrl"`
			Url      string `json:"Url"`
		}
		if err := httpx.DecodeJSONLimit(r, &body, 0); err == nil {
			rawType = nonEmpty(rawType, body.Type)
			imageURL = nonEmpty(imageURL, body.ImageUrl, body.Url)
		}
	}
	if rawType == "" {
		rawType = "Primary"
	}
	imageType, ok := normalizeAllowedImageType(rawType)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "unsupported image type")
		return
	}
	if err := h.validateRemoteImageURL(imageURL); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := h.repo.GetItemRecordByID(r.Context(), itemID); errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	} else if err != nil {
		slog.Error("failed to load item for download remote image", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}

	idx := 0
	if imageType == "Backdrop" && h.store != nil {
		var nextIdx int
		if err := h.store.Reader.QueryRowContext(r.Context(),
			`SELECT COALESCE(MAX(image_index), -1) + 1 FROM item_images WHERE item_id = ? AND LOWER(image_type) = 'backdrop'`,
			itemID,
		).Scan(&nextIdx); err == nil && nextIdx >= 0 {
			idx = nextIdx
		}
	}

	if err := h.downloadAndSaveItemImage(r.Context(), itemID, imageType, idx, imageURL); err != nil {
		slog.Error("failed to download remote image", "item_id", itemID, "url", imageURL, "error", err)
		httpx.Error(w, http.StatusBadGateway, "failed to download remote image")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) handleRemoteImageProxy(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	rawURL := strings.TrimSpace(q.Get("imageUrl"))
	if err := h.validateRemoteImageURL(rawURL); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid imageUrl")
		return
	}
	req.Header.Set("User-Agent", remoteImageUserAgent)

	resp, err := h.getHTTPClient().Do(req)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "failed to fetch remote image")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		httpx.Error(w, http.StatusNotFound, "remote image not found")
		return
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteImageDownloadBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxRemoteImageDownloadBytes {
		httpx.Error(w, http.StatusBadGateway, "invalid remote image payload")
		return
	}

	rasterCT, ok := safeRasterImageType(data)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "remote resource is not a supported raster image")
		return
	}

	w.Header().Set("Content-Type", rasterCT)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *Handler) downloadAndSaveItemImage(ctx context.Context, itemID, imageType string, idx int, rawURL string) error {
	safeType, ok := normalizeAllowedImageType(imageType)
	if !ok {
		return fmt.Errorf("unsupported image type %q", imageType)
	}
	if err := h.validateRemoteImageURL(rawURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", remoteImageUserAgent)

	resp, err := h.getHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("remote image returned status %d", resp.StatusCode)
	}

	ct := normalizeContentType(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") || strings.Contains(ct, "xml") {
		return fmt.Errorf("remote image has non-image content-type %q", ct)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteImageDownloadBytes+1))
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("remote image is empty")
	}
	if len(data) > maxRemoteImageDownloadBytes {
		return errors.New("remote image exceeds 15MB limit")
	}
	rasterCT, ok := safeRasterImageType(data)
	if !ok {
		return errors.New("remote resource is not a supported raster image")
	}

	var prevPath string
	if h.store != nil {
		_ = h.store.Reader.QueryRowContext(ctx,
			`SELECT path FROM item_images WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
			itemID, safeType, idx,
		).Scan(&prevPath)
	}

	ext := imageExtForData(data, rasterCT)
	var filePath string
	if h.scanner != nil && idx == 0 {
		if localPath, saved, localErr := h.scanner.SaveItemLocalImage(ctx, itemID, safeType, ext, data); localErr == nil && saved && localPath != "" {
			filePath = localPath
		}
	}
	if filePath == "" {
		baseDir := filepath.Join(os.TempDir(), "ambra-images", itemID)
		if dataDir := h.configDataDir(); dataDir != "" {
			baseDir = filepath.Join(dataDir, "metadata", "images", itemID)
		}
		if err := os.MkdirAll(baseDir, 0o755); err != nil {
			return err
		}

		filePath, err = safeImageFilePath(baseDir, safeType, idx, ext)
		if err != nil {
			return err
		}
		tmpFile, err := os.CreateTemp(baseDir, ".img-*.tmp")
		if err != nil {
			return err
		}
		tmpPath := tmpFile.Name()
		if _, err := tmpFile.Write(data); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		if err := os.Chmod(tmpPath, 0o644); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		if err := os.Rename(tmpPath, filePath); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
	}

	width, height := 0, 0
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		width, height = cfg.Width, cfg.Height
	}
	sum := sha256.Sum256(data)
	tag := hex.EncodeToString(sum[:8])

	if err := h.repo.UpsertImage(ctx, &sqlite.ImageRecord{
		ItemID:     itemID,
		ImageType:  safeType,
		ImageIndex: idx,
		Path:       filePath,
		Tag:        tag,
		Width:      width,
		Height:     height,
	}); err != nil {
		return err
	}
	h.cleanupReplacedImageFile(prevPath, filePath)
	return nil
}

func normalizeAllowedImageType(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "primary":
		return "Primary", true
	case "backdrop":
		return "Backdrop", true
	case "logo":
		return "Logo", true
	case "thumb":
		return "Thumb", true
	case "banner":
		return "Banner", true
	case "art":
		return "Art", true
	case "disc":
		return "Disc", true
	default:
		return "", false
	}
}

func safeImageFilePath(baseDir, imageType string, idx int, ext string) (string, error) {
	filePath := filepath.Join(baseDir, strings.ToLower(imageType)+"_"+strconv.Itoa(idx)+ext)
	rel, err := filepath.Rel(baseDir, filePath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("image path escapes base directory")
	}
	return filePath, nil
}

func validatePublicHTTPURL(raw string, allowLocal bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return errors.New("valid http/https image url is required")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("valid http/https image url is required")
	}
	if allowLocal {
		return nil
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return errors.New("valid http/https image url is required")
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") {
		return errors.New("remote image url targets a blocked local host")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		unmapped := addr.WithZone("").Unmap()
		if err := netutil.ValidateIP(unmapped.AsSlice(), false); err != nil {
			return errors.New("remote image url targets a blocked private or local IP")
		}
	}
	return nil
}

func (h *Handler) validateRemoteImageURL(raw string) error {
	return validatePublicHTTPURL(raw, h.httpClient != nil)
}

func normalizeContentType(ct string) string {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		return mt
	}
	return ct
}

func lookupProviderID(ids map[string]string, key string) string {
	if len(ids) == 0 {
		return ""
	}
	if v := strings.TrimSpace(ids[key]); v != "" {
		return v
	}
	for k, v := range ids {
		if strings.EqualFold(k, key) {
			if tv := strings.TrimSpace(v); tv != "" {
				return tv
			}
		}
	}
	return ""
}

func ensureProviderName(names []string, target string) []string {
	for _, n := range names {
		if strings.EqualFold(n, target) {
			return names
		}
	}
	return append(names, target)
}

// handleEntityImage serves GET/HEAD /{Artists|Genres|MusicGenres|GameGenres|Persons|Studios}/{Name}/Images/{Type}[/{Index}].
func (h *Handler) handleEntityImage(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "Name")
		imageType := chi.URLParam(r, "Type")
		idx := 0
		if rawIdx := chi.URLParam(r, "Index"); rawIdx != "" {
			parsed, err := strconv.Atoi(rawIdx)
			if err != nil || parsed < 0 {
				httpx.Error(w, http.StatusBadRequest, "invalid image index")
				return
			}
			idx = parsed
		}

		r, authed, remoteDenied := h.resolveImageCaller(r)
		if remoteDenied {
			httpx.Error(w, http.StatusForbidden, "remote access is disabled")
			return
		}

		entityID := h.resolveEntityID(r.Context(), kind, name)
		if entityID == "" || h.imaging == nil {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		q := httpx.ParseQuery(r)
		if authed {
			if h.isNonAdminCaller(r) {
				allowed := h.allowedLibrariesForRequest(r, "")
				pol := h.userExtendedPolicyForRequest(r, "")
				switch kind {
				case "person":
					if !h.isPersonAccessibleByPolicy(r, entityID, allowed, pol) {
						httpx.Error(w, http.StatusNotFound, "image not found")
						return
					}
				case "artist":
					if h.repo != nil {
						if rec, recErr := h.repo.GetItemRecordByID(r.Context(), entityID); recErr == nil && rec != nil {
							if !h.canAccessItem(r, rec) {
								httpx.Error(w, http.StatusNotFound, "image not found")
								return
							}
							break
						} else if recErr != nil && !errors.Is(recErr, sqlite.ErrNotFound) {
							httpx.Error(w, http.StatusInternalServerError, "failed to serve image")
							return
						}
					}
					if !h.isTaxonomyAccessibleByPolicy(r, entityID, allowed, pol) {
						httpx.Error(w, http.StatusNotFound, "image not found")
						return
					}
				default:
					if !h.isTaxonomyAccessibleByPolicy(r, entityID, allowed, pol) {
						httpx.Error(w, http.StatusNotFound, "image not found")
						return
					}
				}
			}
		} else if h.repo != nil {
			reqTag := strings.TrimSpace(q.Get("tag"))
			if reqTag == "" {
				httpx.Error(w, http.StatusNotFound, "image not found")
				return
			}
			imgRec, imgErr := h.repo.GetImageByItemAndType(r.Context(), entityID, imageType, idx)
			if imgErr != nil || imgRec == nil || !constantTimeTagEqual(reqTag, imgRec.Tag) {
				httpx.Error(w, http.StatusNotFound, "image not found")
				return
			}
		}

		opts := imaging.Options{
			MaxWidth:   clampImageDim(q.Int("maxWidth", 0)),
			MaxHeight:  clampImageDim(q.Int("maxHeight", 0)),
			Width:      clampImageDim(q.Int("width", 0)),
			Height:     clampImageDim(q.Int("height", 0)),
			FillWidth:  clampImageDim(q.Int("fillWidth", 0)),
			FillHeight: clampImageDim(q.Int("fillHeight", 0)),
			Quality:    q.Int("quality", 0),
			Format:     q.Get("format"),
		}
		pw := &privateImageResponseWriter{ResponseWriter: w}
		if err := h.imaging.ServeHTTPWithOptions(pw, r, entityID, imageType, idx, opts); err != nil {
			if errors.Is(err, sqlite.ErrNotFound) || os.IsNotExist(err) {
				httpx.Error(w, http.StatusNotFound, "image not found")
				return
			}
			if errors.Is(err, os.ErrPermission) {
				imgPath := entityID
				if h.repo != nil {
					if rec, rErr := h.repo.GetImageByItemAndType(r.Context(), entityID, imageType, idx); rErr == nil && rec != nil && rec.Path != "" {
						imgPath = rec.Path
					}
				}
				logAndWritePermissionDenied(w, imgPath, err)
				return
			}
			slog.Error("failed to serve entity image", "entity_id", entityID, "image_type", imageType, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to serve image")
		}
	}
}

func (h *Handler) resolveEntityID(ctx context.Context, kind, name string) string {
	if h.store == nil || name == "" {
		return ""
	}
	var id string
	switch kind {
	case "person":
		if err := h.store.Reader.QueryRowContext(ctx, `SELECT id FROM people WHERE LOWER(name) = LOWER(?) LIMIT 1`, name).Scan(&id); err == nil {
			return id
		}
	case "artist":
		if err := h.store.Reader.QueryRowContext(ctx, `SELECT id FROM items WHERE LOWER(type) IN ('musicartist','artist') AND LOWER(name) = LOWER(?) LIMIT 1`, name).Scan(&id); err == nil {
			return id
		}
	}
	err := h.store.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE LOWER(kind) = LOWER(?) AND LOWER(name) = LOWER(?) LIMIT 1`, kind, name).Scan(&id)
	if err == nil {
		return id
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	return ""
}
