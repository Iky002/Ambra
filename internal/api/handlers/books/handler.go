package books

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	corebooks "github.com/ambra-media/ambra/internal/core/books"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const maxManifestCacheEntries = 512

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

// BookProgress represents per-user reading progress for a book item.
type BookProgress struct {
	Location  string  `json:"location"`
	PageIndex int     `json:"page_index"`
	Percent   float64 `json:"percent"`
	UpdatedAt int64   `json:"updated_at"`
}

// ManifestResponse is the JSON payload returned by GET /Books/{Id}/Manifest.
type ManifestResponse struct {
	ID        string                  `json:"id"`
	Title     string                  `json:"title"`
	Author    string                  `json:"author,omitempty"`
	Overview  string                  `json:"overview,omitempty"`
	Format    string                  `json:"format"`
	PageCount int                     `json:"page_count"`
	Chapters  []corebooks.ChapterInfo `json:"chapters"`
	Progress  *BookProgress           `json:"progress,omitempty"`
}

// PageHTMLResponse is the JSON payload returned by GET /Books/{Id}/Page/{Index} for EPUB books.
type PageHTMLResponse struct {
	Index int    `json:"index"`
	Title string `json:"title"`
	HTML  string `json:"html"`
}

type progressUpdateRequest struct {
	Location  string  `json:"location"`
	PageIndex int     `json:"page_index"`
	Percent   float64 `json:"percent"`
}

type cachedBookManifest struct {
	size  int64
	mtime int64
	meta  *corebooks.BookMetadata
}

type resolvedBook struct {
	rec      *sqlite.ItemRecord
	info     os.FileInfo
	bookPath string
	userID   string
	policy   *dto.UserPolicy
	isAdmin  bool
}

// Handler serves eBook, comic, and PDF reader endpoints.
type Handler struct {
	repo  *sqlite.LibraryRepo
	users *sqlite.UserRepo
	store *sqlite.Store
	auth  AuthFuncs

	manifestMu    sync.RWMutex
	manifestCache map[string]cachedBookManifest
}

// New constructs a Book Reader API handler.
func New(repo *sqlite.LibraryRepo, users *sqlite.UserRepo, store *sqlite.Store) *Handler {
	return &Handler{
		repo:          repo,
		users:         users,
		store:         store,
		manifestCache: make(map[string]cachedBookManifest),
	}
}

// RegisterRoutes mounts all /Books/* reader endpoints onto mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, auth AuthFuncs) {
	h.auth = auth
	wrapAuth := auth.RequireAuth
	if wrapAuth == nil {
		wrapAuth = passthrough
	}

	mux.Handle("GET /Books/{Id}/Manifest", wrapAuth(http.HandlerFunc(h.handleManifest)))
	mux.Handle("GET /Books/{Id}/Page/{Index}", wrapAuth(http.HandlerFunc(h.handlePage)))
	mux.Handle("GET /Books/{Id}/Resource/{Path...}", wrapAuth(http.HandlerFunc(h.handleResource)))
	mux.Handle("GET /Books/{Id}/File", wrapAuth(http.HandlerFunc(h.handleFile)))
	mux.Handle("POST /Books/{Id}/Progress", wrapAuth(http.HandlerFunc(h.handleProgress)))
}

// PurgeUser deletes all persisted book reading progress rows for userID.
func (h *Handler) PurgeUser(ctx context.Context, userID string) {
	if h.store == nil || h.store.Writer == nil || strings.TrimSpace(userID) == "" {
		return
	}
	uid := guid.Normalize(userID)
	_, _ = h.store.Writer.ExecContext(
		ctx,
		`DELETE FROM server_config WHERE key LIKE 'book_progress:' || ? || ':%'`,
		uid,
	)
}

func passthrough(next http.Handler) http.Handler {
	return next
}

func (h *Handler) callerInfo(r *http.Request) (userID string, policy *dto.UserPolicy, isAdmin bool) {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		uid := guid.Normalize(ac.UserID())
		if ac.IsAdmin() {
			return uid, nil, true
		}
		if h.users != nil && uid != "" {
			if u, err := h.users.GetUserByID(r.Context(), uid); err == nil && u != nil {
				if u.IsAdmin || u.Policy.IsAdministrator {
					return uid, nil, true
				}
				pol := u.Policy
				return uid, &pol, false
			}
		}
		if ac.User != nil {
			pol := ac.User.Policy
			return uid, &pol, false
		}
		return uid, nil, false
	}
	if h.auth.UserIDFromCtx != nil {
		uid := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if uid != "" && h.users != nil {
			if u, err := h.users.GetUserByID(r.Context(), uid); err == nil && u != nil {
				if u.IsAdmin || u.Policy.IsAdministrator {
					return uid, nil, true
				}
				pol := u.Policy
				return uid, &pol, false
			}
		}
		return uid, nil, false
	}
	return "", nil, false
}

func (h *Handler) resolveBookItem(w http.ResponseWriter, r *http.Request) (*resolvedBook, bool) {
	if h.repo == nil {
		httpx.Error(w, http.StatusServiceUnavailable, "library repository unavailable")
		return nil, false
	}

	rawID := strings.TrimSpace(r.PathValue("Id"))
	if rawID == "" {
		httpx.Error(w, http.StatusBadRequest, "book id is required")
		return nil, false
	}
	itemID := guid.Normalize(rawID)

	userID, pol, isAdmin := h.callerInfo(r)
	if !isAdmin && h.users != nil && userID == "" {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return nil, false
	}

	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) || rec == nil {
		httpx.Error(w, http.StatusNotFound, "book not found")
		return nil, false
	}
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to load book")
		return nil, false
	}

	if !isAdmin {
		if pol == nil && h.users != nil && userID != "" {
			u, uErr := h.users.GetUserByID(r.Context(), userID)
			if uErr != nil || u == nil {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return nil, false
			}
			if !u.IsAdmin && !u.Policy.IsAdministrator {
				cp := u.Policy
				pol = &cp
			} else {
				isAdmin = true
			}
		}
		if !isAdmin && pol != nil {
			if rec.LibraryID != "" && !h.repo.CanUserAccessLibrary(r.Context(), *pol, rec.LibraryID) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return nil, false
			}
			blocked, polErr := h.repo.IsItemBlockedByPolicy(r.Context(), rec, *pol)
			if polErr != nil || blocked {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return nil, false
			}
		}
	}

	if !strings.EqualFold(rec.Type, "Book") {
		httpx.Error(w, http.StatusBadRequest, "item is not a book")
		return nil, false
	}

	bookPath := strings.TrimSpace(rec.Path)
	if bookPath == "" {
		httpx.Error(w, http.StatusNotFound, "book file not found")
		return nil, false
	}
	info, err := os.Stat(bookPath)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		httpx.Error(w, http.StatusNotFound, "book file not found on disk")
		return nil, false
	}

	resolvedPath, err := filepath.EvalSymlinks(bookPath)
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "book file not found on disk")
		return nil, false
	}
	if rec.LibraryID != "" {
		lib, libErr := h.repo.GetLibrary(r.Context(), rec.LibraryID)
		if libErr != nil || lib == nil || len(lib.Paths) == 0 || !isWithinLibraryPaths(resolvedPath, lib.Paths) {
			httpx.Error(w, http.StatusForbidden, "book path escapes library root")
			return nil, false
		}
	} else {
		libs, libErr := h.repo.ListLibraries(r.Context())
		if libErr != nil {
			httpx.Error(w, http.StatusForbidden, "book path escapes library root")
			return nil, false
		}
		contained := false
		allowed := false
		for _, lib := range libs {
			if len(lib.Paths) > 0 && isWithinLibraryPaths(resolvedPath, lib.Paths) {
				contained = true
				if isAdmin || pol == nil || h.repo.CanUserAccessLibrary(r.Context(), *pol, lib.ID) {
					allowed = true
					break
				}
			}
		}
		if !contained {
			httpx.Error(w, http.StatusForbidden, "book path escapes library root")
			return nil, false
		}
		if !allowed {
			httpx.Error(w, http.StatusForbidden, "access denied")
			return nil, false
		}
	}

	return &resolvedBook{
		rec:      rec,
		info:     info,
		bookPath: resolvedPath,
		userID:   userID,
		policy:   pol,
		isAdmin:  isAdmin,
	}, true
}

func isWithinLibraryPaths(resolvedBookPath string, libPaths []string) bool {
	cleanBook := filepath.Clean(resolvedBookPath)
	for _, root := range libPaths {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			resolvedRoot = filepath.Clean(root)
		}
		rel, err := filepath.Rel(resolvedRoot, cleanBook)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func (h *Handler) inspectCachedManifest(itemID, bookPath string, info os.FileInfo) (*corebooks.BookMetadata, error) {
	size := info.Size()
	mtime := info.ModTime().UnixNano()

	h.manifestMu.RLock()
	if entry, ok := h.manifestCache[itemID]; ok && entry.size == size && entry.mtime == mtime && entry.meta != nil {
		h.manifestMu.RUnlock()
		return entry.meta, nil
	}
	h.manifestMu.RUnlock()

	meta, err := corebooks.InspectWithOptions(bookPath, corebooks.InspectOptions{IncludeCover: false})
	if err != nil {
		return nil, err
	}

	h.manifestMu.Lock()
	if h.manifestCache == nil {
		h.manifestCache = make(map[string]cachedBookManifest)
	}
	if len(h.manifestCache) >= maxManifestCacheEntries {
		clear(h.manifestCache)
	}
	h.manifestCache[itemID] = cachedBookManifest{
		size:  size,
		mtime: mtime,
		meta:  meta,
	}
	h.manifestMu.Unlock()

	return meta, nil
}

func (h *Handler) handleManifest(w http.ResponseWriter, r *http.Request) {
	rb, ok := h.resolveBookItem(w, r)
	if !ok {
		return
	}
	rec := rb.rec

	meta, err := h.inspectCachedManifest(rec.ID, rb.bookPath, rb.info)
	if err != nil {
		writeBookError(w, err)
		return
	}

	title := strings.TrimSpace(rec.Name)
	if title == "" {
		title = meta.Title
	}
	author := meta.Author
	if author == "" && len(rec.Extra.Artists) > 0 {
		author = strings.Join(rec.Extra.Artists, ", ")
	}
	overview := strings.TrimSpace(rec.Extra.Overview)
	if overview == "" {
		overview = meta.Overview
	}
	chapters := meta.Chapters
	if chapters == nil {
		chapters = []corebooks.ChapterInfo{}
	}

	var prog *BookProgress
	if rb.userID != "" {
		prog = h.loadProgress(r.Context(), rb.userID, rec.ID)
	}

	httpx.JSON(w, http.StatusOK, ManifestResponse{
		ID:        rec.ID,
		Title:     title,
		Author:    author,
		Overview:  overview,
		Format:    meta.Format,
		PageCount: meta.PageCount,
		Chapters:  chapters,
		Progress:  prog,
	})
}

func (h *Handler) handlePage(w http.ResponseWriter, r *http.Request) {
	rb, ok := h.resolveBookItem(w, r)
	if !ok {
		return
	}
	rec := rb.rec

	idxStr := strings.TrimSpace(r.PathValue("Index"))
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid page index")
		return
	}

	format := detectBookFormat(rec)
	switch format {
	case "cbz":
		data, ct, err := corebooks.ReadPage(rb.bookPath, idx)
		if err != nil {
			writeBookError(w, err)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case "epub":
		prefix := fmt.Sprintf("/Books/%s/Resource/", rec.ID)
		title, sanitizedHTML, err := corebooks.ReadChapterHTML(rb.bookPath, idx, prefix)
		if err != nil {
			writeBookError(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, PageHTMLResponse{
			Index: idx,
			Title: title,
			HTML:  sanitizedHTML,
		})

	case "pdf":
		httpx.Error(w, http.StatusBadRequest, "pdf pages must be loaded via /Books/{Id}/File")

	default:
		httpx.Error(w, http.StatusBadRequest, "unsupported book format")
	}
}

func (h *Handler) handleResource(w http.ResponseWriter, r *http.Request) {
	rb, ok := h.resolveBookItem(w, r)
	if !ok {
		return
	}
	rec := rb.rec

	if detectBookFormat(rec) != "epub" {
		httpx.Error(w, http.StatusBadRequest, "embedded resources are only supported for epub books")
		return
	}

	relPath := r.PathValue("Path")
	if strings.Contains(r.URL.RawPath, "..") || strings.Contains(strings.ToLower(r.URL.RawPath), "%2e%2e") {
		httpx.Error(w, http.StatusBadRequest, "invalid resource path")
		return
	}
	if !corebooks.IsAllowedResourceExt(path.Ext(relPath)) {
		httpx.Error(w, http.StatusForbidden, "resource media type is not allowed")
		return
	}

	data, ct, err := corebooks.ReadResource(rb.bookPath, relPath)
	if err != nil {
		writeBookError(w, err)
		return
	}

	if !corebooks.IsAllowedResourceContentType(ct) {
		httpx.Error(w, http.StatusForbidden, "resource media type is not allowed")
		return
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *Handler) handleFile(w http.ResponseWriter, r *http.Request) {
	rb, ok := h.resolveBookItem(w, r)
	if !ok {
		return
	}
	rec := rb.rec

	format := detectBookFormat(rec)
	downloadParam := strings.TrimSpace(r.URL.Query().Get("download"))
	downloadRequested := downloadParam == "1" || strings.EqualFold(downloadParam, "true")

	if !rb.isAdmin && (format == "epub" || format == "cbz" || downloadRequested) {
		if rb.policy == nil || !rb.policy.EnableContentDownloading {
			httpx.Error(w, http.StatusForbidden, "content downloading is disabled")
			return
		}
	}

	f, err := os.Open(rb.bookPath)
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "book file not found")
		return
	}
	defer f.Close()

	ct := contentTypeForBookFormat(format)
	filename := sanitizeDispositionFilename(filepath.Base(rec.Path))
	dispType := "inline"
	if downloadRequested {
		dispType = "attachment"
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	if format == "pdf" && !downloadRequested {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'self'")
	} else {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(dispType, map[string]string{"filename": filename}))
	http.ServeContent(w, r, filename, rb.info.ModTime(), f)
}

func (h *Handler) handleProgress(w http.ResponseWriter, r *http.Request) {
	rb, ok := h.resolveBookItem(w, r)
	if !ok {
		return
	}
	rec := rb.rec
	userID := rb.userID
	if userID == "" {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}

	var req progressUpdateRequest
	if err := httpx.DecodeJSONLimit(r, &req, 0); err != nil {
		if errors.Is(err, httpx.ErrBodyTooLarge) {
			httpx.Error(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		httpx.Error(w, http.StatusBadRequest, "invalid progress payload")
		return
	}

	if req.PageIndex < 0 || math.IsNaN(req.Percent) || math.IsInf(req.Percent, 0) {
		httpx.Error(w, http.StatusBadRequest, "invalid progress values")
		return
	}
	pct := req.Percent
	if pct > 1 && pct <= 100 {
		pct = pct / 100.0
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 1 {
		pct = 1
	}

	prog := BookProgress{
		Location:  strings.TrimSpace(req.Location),
		PageIndex: req.PageIndex,
		Percent:   pct,
		UpdatedAt: time.Now().Unix(),
	}

	if err := h.saveProgress(r.Context(), userID, rec.ID, prog); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to save progress")
		return
	}

	if h.users != nil {
		markPlayed := prog.Percent >= 0.98
		var posTicks int64
		if !markPlayed && prog.Percent > 0 {
			posTicks = int64(math.Round(prog.Percent * 10000))
			if posTicks <= 0 {
				posTicks = 1
			}
		}
		_, _ = h.users.UpsertPlaybackProgress(r.Context(), userID, rec.ID, posTicks, markPlayed, nil, nil)
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"progress": prog,
	})
}

func progressConfigKey(userID, itemID string) string {
	return fmt.Sprintf("book_progress:%s:%s", guid.Normalize(userID), guid.Normalize(itemID))
}

func (h *Handler) loadProgress(ctx context.Context, userID, itemID string) *BookProgress {
	if h.store == nil || h.store.Reader == nil || userID == "" || itemID == "" {
		return nil
	}
	var raw string
	err := h.store.Reader.QueryRowContext(
		ctx,
		`SELECT value_json FROM server_config WHERE key = ?`,
		progressConfigKey(userID, itemID),
	).Scan(&raw)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return nil
	}
	var prog BookProgress
	if err := json.Unmarshal([]byte(raw), &prog); err != nil {
		return nil
	}
	return &prog
}

func (h *Handler) saveProgress(ctx context.Context, userID, itemID string, prog BookProgress) error {
	if h.store == nil || h.store.Writer == nil {
		return errors.New("store unavailable")
	}
	raw, err := json.Marshal(prog)
	if err != nil {
		return err
	}
	_, err = h.store.Writer.ExecContext(ctx, `
		INSERT INTO server_config (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value_json = excluded.value_json,
			updated_at = excluded.updated_at`,
		progressConfigKey(userID, itemID), string(raw), prog.UpdatedAt,
	)
	return err
}

func detectBookFormat(rec *sqlite.ItemRecord) string {
	if f := corebooks.DetectFormat(rec.Path); f != "" {
		return f
	}
	return strings.ToLower(strings.TrimSpace(rec.Container))
}

func contentTypeForBookFormat(format string) string {
	switch format {
	case "pdf":
		return "application/pdf"
	case "epub":
		return "application/epub+zip"
	case "cbz":
		return "application/vnd.comicbook+zip"
	default:
		return "application/octet-stream"
	}
}

func sanitizeDispositionFilename(name string) string {
	name = strings.ReplaceAll(name, "\r", "")
	name = strings.ReplaceAll(name, "\n", "")
	name = strings.ReplaceAll(name, `"`, "'")
	if strings.TrimSpace(name) == "" {
		return "book"
	}
	return name
}

func writeBookError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, corebooks.ErrChapterOutOfRange),
		errors.Is(err, corebooks.ErrPageOutOfRange),
		errors.Is(err, corebooks.ErrResourceNotFound):
		httpx.Error(w, http.StatusNotFound, err.Error())
	case errors.Is(err, corebooks.ErrInvalidPath),
		errors.Is(err, corebooks.ErrUnsupportedFormat),
		errors.Is(err, corebooks.ErrInvalidBook):
		httpx.Error(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, corebooks.ErrResourceTooLarge):
		httpx.Error(w, http.StatusRequestEntityTooLarge, err.Error())
	default:
		httpx.Error(w, http.StatusInternalServerError, "failed to read book")
	}
}
