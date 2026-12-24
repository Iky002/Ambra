package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/rankings"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins/arr"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	defaultListLimit  = 50
	maxListLimit      = 200
	maxTitleLen       = 300
	maxNoteLen        = 1000
	maxReasonLen      = 1000
	maxOverviewLen    = 4000
	maxExternalIDLen  = 64
	maxPosterURLLen   = 2048
	minValidMediaYear = 1888
	maxValidMediaYear = 2100
)

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

// Notifier delivers user-facing and admin-facing notifications for request lifecycle events.
type Notifier interface {
	NotifyUser(ctx context.Context, userID, title, body, url string) error
	NotifyAdmins(ctx context.Context, title, body, url string) error
}

// Handler serves Media Requests and Discovery endpoints.
type Handler struct {
	store       *sqlite.Store
	repo        *sqlite.LibraryRepo
	users       *sqlite.UserRepo
	arrPlugin   *arr.Plugin
	rankingsSvc *rankings.Service
	notifier    Notifier
	auth        AuthFuncs
	syncMu      sync.Mutex
	createMu    sync.Mutex
}

// New constructs a Media Requests & Discovery HTTP handler.
func New(
	store *sqlite.Store,
	repo *sqlite.LibraryRepo,
	users *sqlite.UserRepo,
	arrPlugin *arr.Plugin,
	rankingsSvc *rankings.Service,
	notifier Notifier,
) *Handler {
	return &Handler{
		store:       store,
		repo:        repo,
		users:       users,
		arrPlugin:   arrPlugin,
		rankingsSvc: rankingsSvc,
		notifier:    notifier,
	}
}

// RegisterRoutes registers all /Requests and /Discover endpoints on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, auth AuthFuncs) {
	h.auth = auth
	wrapAuth := auth.RequireAuth
	if wrapAuth == nil {
		wrapAuth = passthrough
	}
	wrapAdmin := auth.RequireAdmin
	if wrapAdmin == nil {
		wrapAdmin = wrapAuth
	}

	mux.Handle("GET /Requests", wrapAuth(http.HandlerFunc(h.handleListRequests)))
	mux.Handle("POST /Requests", wrapAuth(http.HandlerFunc(h.handleCreateRequest)))
	mux.Handle("DELETE /Requests/{Id}", wrapAuth(http.HandlerFunc(h.handleDeleteRequest)))

	mux.Handle("POST /Requests/{Id}/Approve", wrapAdmin(http.HandlerFunc(h.handleApproveRequest)))
	mux.Handle("POST /Requests/{Id}/Decline", wrapAdmin(http.HandlerFunc(h.handleDeclineRequest)))
	mux.Handle("POST /Requests/{Id}/Available", wrapAdmin(http.HandlerFunc(h.handleMarkAvailable)))
	mux.Handle("POST /Requests/SyncAvailable", wrapAdmin(http.HandlerFunc(h.handleSyncAvailable)))
	mux.Handle("POST /Requests/Arr/Test", wrapAdmin(http.HandlerFunc(h.handleTestArr)))

	mux.Handle("GET /Discover", wrapAuth(http.HandlerFunc(h.handleDiscover)))
}

func passthrough(next http.Handler) http.Handler { return next }

type callerInfo struct {
	userID   string
	username string
	isAdmin  bool
	policy   *dto.UserPolicy
}

func (h *Handler) resolveCaller(r *http.Request) (callerInfo, bool) {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		ci := callerInfo{
			userID:  guid.Normalize(ac.UserID()),
			isAdmin: ac.IsAdmin(),
		}
		if ac.User != nil {
			ci.username = ac.User.Name
			pol := ac.User.Policy
			ci.policy = &pol
		}
		if ci.userID == "" && ac.IsAPIKey {
			ci.userID = "apikey"
			ci.username = "API"
		}
		return ci, true
	}
	if h.auth.UserIDFromCtx != nil {
		uid := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if uid != "" {
			ci := callerInfo{userID: uid}
			if h.users != nil {
				if u, err := h.users.GetUserByID(r.Context(), uid); err == nil && u != nil {
					ci.username = u.Name
					ci.isAdmin = u.IsAdmin || u.Policy.IsAdministrator
					pol := u.Policy
					ci.policy = &pol
				}
			}
			return ci, true
		}
	}
	return callerInfo{}, false
}

func (h *Handler) resolveCallerPolicy(ctx context.Context, caller callerInfo) *dto.UserPolicy {
	if caller.isAdmin {
		return nil
	}
	if h.users != nil && caller.userID != "" {
		if u, err := h.users.GetUserByID(ctx, caller.userID); err == nil && u != nil {
			if u.IsAdmin || u.Policy.IsAdministrator {
				return nil
			}
			pol := u.Policy
			return &pol
		}
	}
	if caller.policy != nil {
		if caller.policy.IsAdministrator {
			return nil
		}
		pol := *caller.policy
		return &pol
	}
	return &dto.UserPolicy{EnableAllFolders: false}
}

func isValidPosterURL(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > maxPosterURLLen {
		return false
	}
	if strings.ContainsAny(raw, "\r\n") {
		return false
	}
	if strings.HasPrefix(raw, "/") {
		return !strings.HasPrefix(raw, "//")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && strings.TrimSpace(u.Host) != ""
}

func (h *Handler) handleListRequests(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveCaller(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	q := httpx.ParseQuery(r)
	limit := q.Int("limit", defaultListLimit)
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	offset := q.Int("offset", 0)
	if offset < 0 {
		offset = 0
	}

	mine := false
	if b := q.Bool("mine"); b != nil {
		mine = *b
	}

	filterUserID := ""
	if !caller.isAdmin || mine {
		filterUserID = caller.userID
	}

	reqs, total, err := h.store.ListMediaRequests(r.Context(), sqlite.MediaRequestFilter{
		Status: strings.TrimSpace(q.Get("status")),
		UserID: filterUserID,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		slog.Error("requests: list failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to list requests")
		return
	}
	if reqs == nil {
		reqs = []sqlite.MediaRequest{}
	}
	summary, err := h.store.CountMediaRequestsByStatus(r.Context(), filterUserID)
	if err != nil {
		slog.Error("requests: count summary failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to count requests")
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"requests": reqs,
		"total":    total,
		"summary":  summary,
	})
}

type createRequestBody struct {
	MediaType     string `json:"media_type"`
	Title         string `json:"title"`
	OriginalTitle string `json:"original_title"`
	Year          int    `json:"year"`
	TMDBID        string `json:"tmdb_id"`
	TVDBID        string `json:"tvdb_id"`
	IMDbID        string `json:"imdb_id"`
	DoubanID      string `json:"douban_id"`
	PosterURL     string `json:"poster_url"`
	Overview      string `json:"overview"`
	Note          string `json:"note"`
}

func (h *Handler) handleCreateRequest(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveCaller(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body createRequestBody
	if err := httpx.DecodeJSONLimit(r, &body, 0); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	title := strings.TrimSpace(body.Title)
	if title == "" {
		httpx.Error(w, http.StatusBadRequest, "title is required")
		return
	}
	if len(title) > maxTitleLen {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("title must be at most %d characters", maxTitleLen))
		return
	}
	mediaType := strings.ToLower(strings.TrimSpace(body.MediaType))
	if mediaType != "movie" && mediaType != "tv" {
		httpx.Error(w, http.StatusBadRequest, "media_type must be movie or tv")
		return
	}

	origTitle := strings.TrimSpace(body.OriginalTitle)
	if len(origTitle) > maxTitleLen {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("original_title must be at most %d characters", maxTitleLen))
		return
	}
	if body.Year != 0 && (body.Year < minValidMediaYear || body.Year > maxValidMediaYear) {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("year must be 0 or between %d and %d", minValidMediaYear, maxValidMediaYear))
		return
	}
	tmdbID := strings.TrimSpace(body.TMDBID)
	tvdbID := strings.TrimSpace(body.TVDBID)
	imdbID := strings.TrimSpace(body.IMDbID)
	doubanID := strings.TrimSpace(body.DoubanID)
	if len(tmdbID) > maxExternalIDLen || len(tvdbID) > maxExternalIDLen || len(imdbID) > maxExternalIDLen || len(doubanID) > maxExternalIDLen {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("external IDs must be at most %d characters", maxExternalIDLen))
		return
	}
	posterURL := strings.TrimSpace(body.PosterURL)
	if !isValidPosterURL(posterURL) {
		httpx.Error(w, http.StatusBadRequest, "invalid poster_url")
		return
	}
	overview := strings.TrimSpace(body.Overview)
	if len(overview) > maxOverviewLen {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("overview must be at most %d characters", maxOverviewLen))
		return
	}
	note := strings.TrimSpace(body.Note)
	if len(note) > maxNoteLen {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("note must be at most %d characters", maxNoteLen))
		return
	}

	// Check if already in library (scoped to caller's allowed libraries & parental policy).
	idx, err := h.buildLibraryIndexForPolicy(r.Context(), h.resolveCallerPolicy(r.Context(), caller))
	if err != nil {
		slog.Error("requests: library index lookup failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to check library")
		return
	}
	if itemID := idx.match(mediaType, tmdbID, tvdbID, imdbID, doubanID, title, origTitle, body.Year); itemID != "" {
		httpx.JSON(w, http.StatusConflict, map[string]any{
			"error":   "already in library",
			"item_id": itemID,
		})
		return
	}

	now := time.Now().Unix()
	req := &sqlite.MediaRequest{
		ID:            guid.New(),
		UserID:        caller.userID,
		Username:      caller.username,
		MediaType:     mediaType,
		Title:         title,
		OriginalTitle: origTitle,
		Year:          body.Year,
		TMDBID:        tmdbID,
		TVDBID:        tvdbID,
		IMDbID:        imdbID,
		DoubanID:      doubanID,
		PosterURL:     posterURL,
		Overview:      overview,
		Note:          note,
		Status:        sqlite.RequestStatusPending,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	autoApprove := caller.isAdmin || (h.arrPlugin != nil && h.arrPlugin.IsEnabled() && h.arrPlugin.AutoApprove())
	if autoApprove {
		req.Status = sqlite.RequestStatusApproved
		if caller.isAdmin {
			req.ReviewedBy = nonEmpty(caller.username, caller.userID)
		} else {
			req.ReviewedBy = "auto"
		}
		req.ReviewedAt = now
	}

	// Serialize duplicate check + insert to prevent concurrent duplicate requests.
	h.createMu.Lock()
	dup, err := h.store.FindActiveDuplicateRequest(r.Context(), mediaType, tmdbID, tvdbID, imdbID, doubanID, title, body.Year)
	if err != nil {
		h.createMu.Unlock()
		slog.Error("requests: duplicate check failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to check duplicate request")
		return
	}
	if dup != nil {
		h.createMu.Unlock()
		resp := map[string]any{
			"error": "request already exists",
		}
		if caller.isAdmin || guid.Normalize(dup.UserID) == caller.userID {
			resp["request_id"] = dup.ID
		}
		httpx.JSON(w, http.StatusConflict, resp)
		return
	}

	// Persist request to DB BEFORE dispatching to external *arr services.
	if err := h.store.CreateMediaRequest(r.Context(), req); err != nil {
		h.createMu.Unlock()
		slog.Error("requests: create failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to create request")
		return
	}
	h.createMu.Unlock()

	if autoApprove {
		h.dispatchIfEnabled(r.Context(), req)
		if req.Status != sqlite.RequestStatusApproved || req.DispatchTarget != "" || req.DispatchError != "" {
			if err := h.store.UpdateMediaRequest(r.Context(), req); err != nil {
				slog.Error("requests: post-dispatch update failed", "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to update request after dispatch")
				return
			}
		}
	}

	if req.Status == sqlite.RequestStatusPending {
		h.notifyAdminsSafe(
			r.Context(),
			"New Media Request",
			fmt.Sprintf("%s requested %s (%s)", nonEmpty(caller.username, caller.userID), req.Title, req.MediaType),
			"/requests",
		)
	}

	httpx.JSON(w, http.StatusCreated, map[string]any{
		"request": req,
	})
}

func (h *Handler) handleDeleteRequest(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveCaller(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := guid.Normalize(r.PathValue("Id"))
	req, err := h.store.GetMediaRequest(r.Context(), id)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "request not found")
		return
	}
	if err != nil {
		slog.Error("requests: get before delete failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load request")
		return
	}

	if !caller.isAdmin {
		if guid.Normalize(req.UserID) != caller.userID || req.Status != sqlite.RequestStatusPending {
			httpx.Error(w, http.StatusForbidden, "forbidden")
			return
		}
		deleted, err := h.store.DeletePendingMediaRequest(r.Context(), req.ID, caller.userID)
		if err != nil {
			slog.Error("requests: atomic pending delete failed", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to delete request")
			return
		}
		if !deleted {
			httpx.Error(w, http.StatusConflict, "request is no longer pending")
			return
		}
		httpx.NoContent(w)
		return
	}

	if err := h.store.DeleteMediaRequest(r.Context(), req.ID); err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "request not found")
			return
		}
		slog.Error("requests: delete failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to delete request")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) handleApproveRequest(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveCaller(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := guid.Normalize(r.PathValue("Id"))
	req, err := h.store.GetMediaRequest(r.Context(), id)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "request not found")
		return
	}
	if err != nil {
		slog.Error("requests: get before approve failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load request")
		return
	}

	switch req.Status {
	case sqlite.RequestStatusPending, sqlite.RequestStatusFailed, sqlite.RequestStatusDeclined:
	default:
		httpx.Error(w, http.StatusConflict, fmt.Sprintf("cannot approve request in status %q", req.Status))
		return
	}

	req.Status = sqlite.RequestStatusApproved
	req.ReviewedBy = nonEmpty(caller.username, caller.userID, "admin")
	req.ReviewedAt = time.Now().Unix()
	req.DispatchError = ""

	updated, err := h.store.UpdateMediaRequestIfStatus(r.Context(), req, []string{
		sqlite.RequestStatusPending,
		sqlite.RequestStatusFailed,
		sqlite.RequestStatusDeclined,
	})
	if err != nil {
		slog.Error("requests: approve conditional update failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to update request")
		return
	}
	if !updated {
		httpx.Error(w, http.StatusConflict, "request status changed concurrently")
		return
	}

	h.dispatchIfEnabled(r.Context(), req)
	if req.Status != sqlite.RequestStatusApproved || req.DispatchTarget != "" || req.DispatchError != "" {
		if err := h.store.UpdateMediaRequest(r.Context(), req); err != nil {
			slog.Error("requests: approve post-dispatch update failed", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to update request")
			return
		}
	}

	msg := fmt.Sprintf("Your request for %s has been approved.", req.Title)
	if req.Status == sqlite.RequestStatusProcessing {
		msg = fmt.Sprintf("Your request for %s has been approved and sent to %s.", req.Title, req.DispatchTarget)
	} else if req.Status == sqlite.RequestStatusFailed {
		msg = fmt.Sprintf("Your request for %s was approved but dispatch failed: %s", req.Title, req.DispatchError)
	}
	h.notifyUserSafe(r.Context(), req.UserID, "Media Request Approved", msg, "/requests")

	httpx.JSON(w, http.StatusOK, map[string]any{
		"request": req,
	})
}

func (h *Handler) handleDeclineRequest(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveCaller(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := guid.Normalize(r.PathValue("Id"))
	req, err := h.store.GetMediaRequest(r.Context(), id)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "request not found")
		return
	}
	if err != nil {
		slog.Error("requests: get before decline failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load request")
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = httpx.DecodeJSONLimit(r, &body, 0)
	}
	reason := strings.TrimSpace(body.Reason)
	if len(reason) > maxReasonLen {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("reason must be at most %d characters", maxReasonLen))
		return
	}

	switch req.Status {
	case sqlite.RequestStatusPending, sqlite.RequestStatusApproved, sqlite.RequestStatusFailed:
	default:
		httpx.Error(w, http.StatusConflict, fmt.Sprintf("cannot decline request in status %q", req.Status))
		return
	}

	req.Status = sqlite.RequestStatusDeclined
	req.ReviewedBy = nonEmpty(caller.username, caller.userID, "admin")
	req.ReviewedAt = time.Now().Unix()
	if reason != "" {
		req.DispatchError = reason
	}

	updated, err := h.store.UpdateMediaRequestIfStatus(r.Context(), req, []string{
		sqlite.RequestStatusPending,
		sqlite.RequestStatusApproved,
		sqlite.RequestStatusFailed,
	})
	if err != nil {
		slog.Error("requests: decline update failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to update request")
		return
	}
	if !updated {
		httpx.Error(w, http.StatusConflict, "request status changed concurrently")
		return
	}

	msg := fmt.Sprintf("Your request for %s was declined.", req.Title)
	if reason != "" {
		msg = fmt.Sprintf("Your request for %s was declined: %s", req.Title, reason)
	}
	h.notifyUserSafe(r.Context(), req.UserID, "Media Request Declined", msg, "/requests")

	httpx.JSON(w, http.StatusOK, map[string]any{
		"request": req,
	})
}

func (h *Handler) handleMarkAvailable(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveCaller(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := guid.Normalize(r.PathValue("Id"))
	req, err := h.store.GetMediaRequest(r.Context(), id)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "request not found")
		return
	}
	if err != nil {
		slog.Error("requests: get before mark available failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load request")
		return
	}

	if req.Status == sqlite.RequestStatusAvailable || req.Status == sqlite.RequestStatusDeclined {
		httpx.Error(w, http.StatusConflict, fmt.Sprintf("cannot mark request available from status %q", req.Status))
		return
	}

	var body struct {
		ItemID string `json:"item_id"`
	}
	if r.Body != nil {
		_ = httpx.DecodeJSONLimit(r, &body, 0)
	}

	req.Status = sqlite.RequestStatusAvailable
	req.ReviewedBy = nonEmpty(caller.username, caller.userID, "admin")
	req.ReviewedAt = time.Now().Unix()
	req.DispatchError = ""
	if itemID := guid.Normalize(body.ItemID); itemID != "" {
		req.AvailableItemID = itemID
	}

	updated, err := h.store.UpdateMediaRequestIfStatus(r.Context(), req, []string{
		sqlite.RequestStatusPending,
		sqlite.RequestStatusApproved,
		sqlite.RequestStatusProcessing,
		sqlite.RequestStatusFailed,
	})
	if err != nil {
		slog.Error("requests: mark available update failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to update request")
		return
	}
	if !updated {
		httpx.Error(w, http.StatusConflict, "request status changed concurrently")
		return
	}

	targetURL := "/requests"
	if req.AvailableItemID != "" {
		targetURL = "/item/" + req.AvailableItemID
	}
	h.notifyUserSafe(
		r.Context(),
		req.UserID,
		"Media Request Available",
		fmt.Sprintf("%s is now available in the library.", req.Title),
		targetURL,
	)

	httpx.JSON(w, http.StatusOK, map[string]any{
		"request": req,
	})
}

func (h *Handler) handleSyncAvailable(w http.ResponseWriter, r *http.Request) {
	updated, err := h.SyncAvailable(r.Context())
	if err != nil {
		slog.Error("requests: sync available failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to sync available requests")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"updated": updated,
	})
}

// SyncAvailable matches pending/approved/processing media requests against items currently in the library,
// marks matched requests as available with their item ID, and notifies each requester.
func (h *Handler) SyncAvailable(ctx context.Context) (int, error) {
	if h.store == nil {
		return 0, nil
	}
	h.syncMu.Lock()
	defer h.syncMu.Unlock()

	activeStatuses := []string{
		sqlite.RequestStatusPending,
		sqlite.RequestStatusApproved,
		sqlite.RequestStatusProcessing,
	}
	active, _, err := h.store.ListMediaRequests(ctx, sqlite.MediaRequestFilter{
		Statuses: activeStatuses,
	})
	if err != nil {
		return 0, err
	}
	if len(active) == 0 {
		return 0, nil
	}

	idx, err := h.buildLibraryIndex(ctx)
	if err != nil {
		return 0, err
	}

	policyCache := make(map[string]*dto.UserPolicy)
	resolveUserPolicy := func(rawUserID string) *dto.UserPolicy {
		if h.users == nil || h.repo == nil {
			return nil
		}
		trimmed := strings.TrimSpace(rawUserID)
		if trimmed == "" || strings.EqualFold(trimmed, "apikey") {
			return nil
		}
		uid := guid.Normalize(trimmed)
		if uid == "" {
			return nil
		}
		if pol, cached := policyCache[uid]; cached {
			return pol
		}
		u, uErr := h.users.GetUserByID(ctx, uid)
		if uErr == nil && u != nil {
			if u.IsAdmin || u.Policy.IsAdministrator {
				policyCache[uid] = nil
				return nil
			}
			pol := u.Policy
			policyCache[uid] = &pol
			return &pol
		}
		// Unknown or deleted requester: fail closed to no library access.
		closed := &dto.UserPolicy{EnableAllFolders: false}
		policyCache[uid] = closed
		return closed
	}

	updated := 0
	for i := range active {
		req := active[i]
		itemID := idx.match(req.MediaType, req.TMDBID, req.TVDBID, req.IMDbID, req.DoubanID, req.Title, req.OriginalTitle, req.Year)
		if itemID == "" {
			continue
		}
		if pol := resolveUserPolicy(req.UserID); pol != nil && h.repo != nil {
			itemRec := idx.itemsByID[itemID]
			if itemRec == nil {
				continue
			}
			if itemRec.LibraryID != "" && !h.repo.CanUserAccessLibrary(ctx, *pol, itemRec.LibraryID) {
				continue
			}
			blocked, bErr := h.repo.IsItemBlockedByPolicy(ctx, itemRec, *pol)
			if bErr != nil || blocked {
				continue
			}
		}
		req.Status = sqlite.RequestStatusAvailable
		req.AvailableItemID = itemID
		req.DispatchError = ""
		ok, err := h.store.UpdateMediaRequestIfStatus(ctx, &req, activeStatuses)
		if err != nil {
			return updated, err
		}
		if !ok {
			continue
		}
		updated++
		h.notifyUserSafe(
			ctx,
			req.UserID,
			"Media Request Available",
			fmt.Sprintf("%s is now available in the library.", req.Title),
			"/item/"+itemID,
		)
	}
	return updated, nil
}

func (h *Handler) handleTestArr(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
	}
	if err := httpx.DecodeJSONLimit(r, &body, 0); err != nil {
		httpx.JSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": "invalid request body",
		})
		return
	}
	target := strings.ToLower(strings.TrimSpace(body.Target))
	if target != "sonarr" && target != "radarr" && target != "qbittorrent" {
		httpx.JSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": "target must be sonarr, radarr, or qbittorrent",
		})
		return
	}
	if h.arrPlugin == nil {
		httpx.JSON(w, http.StatusBadGateway, map[string]any{
			"ok":    false,
			"error": "arr plugin is not initialized",
		})
		return
	}
	version, err := h.arrPlugin.TestConnection(r.Context(), target)
	if err != nil {
		httpx.JSON(w, http.StatusBadGateway, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": version,
	})
}

// DiscoverEntry represents a ranking/trending item annotated with library and request state.
type DiscoverEntry struct {
	Rank          int     `json:"rank"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title,omitempty"`
	Year          int     `json:"year,omitempty"`
	Rating        float64 `json:"rating,omitempty"`
	MediaType     string  `json:"media_type"`
	Overview      string  `json:"overview,omitempty"`
	TMDBID        string  `json:"tmdb_id,omitempty"`
	IMDbID        string  `json:"imdb_id,omitempty"`
	DoubanID      string  `json:"douban_id,omitempty"`
	Source        string  `json:"source"`
	InLibrary     bool    `json:"in_library"`
	LibraryItemID string  `json:"library_item_id,omitempty"`
	RequestStatus string  `json:"request_status,omitempty"`
	RequestID     string  `json:"request_id,omitempty"`
}

func (h *Handler) handleDiscover(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveCaller(r)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	q := httpx.ParseQuery(r)
	source := strings.ToLower(strings.TrimSpace(q.Get("source")))
	if source == "" {
		source = "all"
	}
	switch source {
	case "all", "tmdb", "douban", "douban_movie", "douban_tv":
	default:
		httpx.Error(w, http.StatusBadRequest, "invalid source: must be all, tmdb, douban, douban_movie, or douban_tv")
		return
	}

	mediaTypeFilter := strings.ToLower(strings.TrimSpace(q.Get("media_type")))
	if mediaTypeFilter == "" {
		mediaTypeFilter = "all"
	}
	if mediaTypeFilter != "all" && mediaTypeFilter != "movie" && mediaTypeFilter != "tv" {
		httpx.Error(w, http.StatusBadRequest, "invalid media_type: must be all, movie, or tv")
		return
	}
	queryStr := strings.ToLower(strings.TrimSpace(q.Get("q")))

	rawEntries := make([]DiscoverEntry, 0)
	if h.rankingsSvc != nil {
		trending := h.rankingsSvc.Trending(r.Context())
		appendSnap := func(snap rankings.ChartSnapshot, srcName, defaultMT string) {
			for _, e := range snap.Entries {
				mt := normalizeMediaType(e.MediaType, defaultMT)
				rawEntries = append(rawEntries, DiscoverEntry{
					Rank:          e.Rank,
					Title:         e.Title,
					OriginalTitle: e.OriginalTitle,
					Year:          e.Year,
					Rating:        e.Rating,
					MediaType:     mt,
					Overview:      e.Overview,
					TMDBID:        e.TMDBID,
					IMDbID:        e.IMDbID,
					DoubanID:      e.DoubanID,
					Source:        srcName,
				})
			}
		}
		switch source {
		case "tmdb":
			appendSnap(trending.TMDB, "tmdb", "movie")
		case "douban":
			appendSnap(trending.DoubanMovie, "douban_movie", "movie")
			appendSnap(trending.DoubanTV, "douban_tv", "tv")
		case "douban_movie":
			appendSnap(trending.DoubanMovie, "douban_movie", "movie")
		case "douban_tv":
			appendSnap(trending.DoubanTV, "douban_tv", "tv")
		case "all":
			appendSnap(trending.TMDB, "tmdb", "movie")
			appendSnap(trending.DoubanMovie, "douban_movie", "movie")
			appendSnap(trending.DoubanTV, "douban_tv", "tv")
		}
	}

	libIdx, err := h.buildLibraryIndexForPolicy(r.Context(), h.resolveCallerPolicy(r.Context(), caller))
	if err != nil {
		slog.Error("discover: library index failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to inspect library")
		return
	}
	reqUserID := ""
	if !caller.isAdmin {
		reqUserID = caller.userID
	}
	reqIdx, err := h.buildRequestsIndex(r.Context(), reqUserID)
	if err != nil {
		slog.Error("discover: requests index failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to inspect requests")
		return
	}

	seen := make(map[string]bool, len(rawEntries))
	entries := make([]DiscoverEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		if mediaTypeFilter != "all" && entry.MediaType != mediaTypeFilter {
			continue
		}
		if queryStr != "" {
			if !strings.Contains(strings.ToLower(entry.Title), queryStr) &&
				!strings.Contains(strings.ToLower(entry.OriginalTitle), queryStr) &&
				!strings.Contains(strings.ToLower(entry.Overview), queryStr) {
				continue
			}
		}
		dedupKey := discoverDedupKey(entry)
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		if itemID := libIdx.match(entry.MediaType, entry.TMDBID, "", entry.IMDbID, entry.DoubanID, entry.Title, entry.OriginalTitle, entry.Year); itemID != "" {
			entry.InLibrary = true
			entry.LibraryItemID = itemID
		}
		if matchedReq := reqIdx.match(entry.MediaType, entry.TMDBID, entry.IMDbID, entry.DoubanID, entry.Title, entry.OriginalTitle, entry.Year); matchedReq != nil {
			entry.RequestStatus = matchedReq.Status
			entry.RequestID = matchedReq.ID
		}
		entries = append(entries, entry)
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"entries": entries,
		"source":  source,
		"total":   len(entries),
	})
}

func (h *Handler) dispatchIfEnabled(ctx context.Context, req *sqlite.MediaRequest) {
	if h.arrPlugin == nil || !h.arrPlugin.IsEnabled() {
		return
	}
	switch req.MediaType {
	case "movie":
		if !h.arrPlugin.HasRadarr() {
			return
		}
		tmdbInt, _ := strconv.Atoi(strings.TrimSpace(req.TMDBID))
		req.DispatchTarget = "radarr"
		if err := h.arrPlugin.PushMovieToRadarr(ctx, req.Title, tmdbInt, req.Year); err != nil {
			req.Status = sqlite.RequestStatusFailed
			req.DispatchError = err.Error()
		} else {
			req.Status = sqlite.RequestStatusProcessing
			req.DispatchError = ""
		}
	case "tv":
		if !h.arrPlugin.HasSonarr() {
			return
		}
		tvdbInt, _ := strconv.Atoi(strings.TrimSpace(req.TVDBID))
		tmdbInt, _ := strconv.Atoi(strings.TrimSpace(req.TMDBID))
		req.DispatchTarget = "sonarr"
		if err := h.arrPlugin.PushSeriesToSonarr(ctx, req.Title, tvdbInt, tmdbInt, req.Year); err != nil {
			req.Status = sqlite.RequestStatusFailed
			req.DispatchError = err.Error()
		} else {
			req.Status = sqlite.RequestStatusProcessing
			req.DispatchError = ""
		}
	}
}

func (h *Handler) notifyUserSafe(ctx context.Context, userID, title, body, url string) {
	if h.notifier == nil || strings.TrimSpace(userID) == "" {
		return
	}
	if err := h.notifier.NotifyUser(ctx, userID, title, body, url); err != nil {
		slog.Warn("requests: failed to notify user", "user_id", userID, "error", err)
	}
}

func (h *Handler) notifyAdminsSafe(ctx context.Context, title, body, url string) {
	if h.notifier == nil {
		return
	}
	if err := h.notifier.NotifyAdmins(ctx, title, body, url); err != nil {
		slog.Warn("requests: failed to notify admins", "error", err)
	}
}

// --- In-memory matching indexes ---

type libraryIndex struct {
	byTMDB          map[string]string
	byTVDB          map[string]string
	byIMDb          map[string]string
	byDouban        map[string]string
	byTitleYear     map[string]string
	byTitleYearZero map[string]string
	byTitleNoYr     map[string]string
	itemsByID       map[string]*sqlite.ItemRecord
}

func (h *Handler) buildLibraryIndex(ctx context.Context) (*libraryIndex, error) {
	return h.buildLibraryIndexForPolicy(ctx, nil)
}

func (h *Handler) buildLibraryIndexForPolicy(ctx context.Context, policy *dto.UserPolicy) (*libraryIndex, error) {
	idx := &libraryIndex{
		byTMDB:          make(map[string]string),
		byTVDB:          make(map[string]string),
		byIMDb:          make(map[string]string),
		byDouban:        make(map[string]string),
		byTitleYear:     make(map[string]string),
		byTitleYearZero: make(map[string]string),
		byTitleNoYr:     make(map[string]string),
		itemsByID:       make(map[string]*sqlite.ItemRecord),
	}
	if h.store == nil || h.store.Reader == nil {
		return idx, nil
	}
	rows, err := h.store.Reader.QueryContext(ctx, `
		SELECT id, COALESCE(library_id, ''), COALESCE(parent_id, ''), type, name, COALESCE(original_title, ''),
		       COALESCE(production_year, 0), COALESCE(official_rating, ''), COALESCE(extra_json, '')
		FROM items
		WHERE type IN ('Movie', 'Series') AND extra_type = ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	enforcePolicy := policy != nil && !policy.IsAdministrator && h.repo != nil
	var allowedLibSet map[string]bool
	var liveTVLibSet map[string]bool
	needsItemPolicy := false
	if enforcePolicy {
		if !policy.EnableAllFolders {
			allowedLibs := h.repo.AllowedLibraryIDsForPolicy(ctx, *policy)
			allowedLibSet = make(map[string]bool, len(allowedLibs))
			for _, lid := range allowedLibs {
				if norm := guid.Normalize(lid); norm != "" {
					allowedLibSet[norm] = true
				}
			}
		}
		if !policy.EnableLiveTvAccess {
			libs, lErr := h.repo.ListLibraries(ctx)
			if lErr != nil {
				return nil, lErr
			}
			for _, lib := range libs {
				if strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") {
					if liveTVLibSet == nil {
						liveTVLibSet = make(map[string]bool)
					}
					liveTVLibSet[guid.Normalize(lib.ID)] = true
				}
			}
		}
		needsItemPolicy = policy.MaxParentalRating != nil ||
			len(policy.BlockedTags) > 0 ||
			len(policy.BlockUnratedItems) > 0 ||
			len(policy.AllowedTags) > 0
	}

	for rows.Next() {
		var id, libID, parentID, itemType, name, origTitle, officialRating, extraJSON string
		var year int
		if err := rows.Scan(&id, &libID, &parentID, &itemType, &name, &origTitle, &year, &officialRating, &extraJSON); err != nil {
			return nil, err
		}
		if enforcePolicy && libID != "" {
			normLibID := guid.Normalize(libID)
			if allowedLibSet != nil && !allowedLibSet[normLibID] {
				continue
			}
			if liveTVLibSet != nil && liveTVLibSet[normLibID] {
				continue
			}
		}
		var extra sqlite.ItemExtra
		if extraJSON != "" {
			_ = json.Unmarshal([]byte(extraJSON), &extra)
		}
		rec := &sqlite.ItemRecord{
			ID:             id,
			LibraryID:      libID,
			ParentID:       parentID,
			Type:           itemType,
			Name:           name,
			OriginalTitle:  origTitle,
			OfficialRating: officialRating,
			Extra:          extra,
		}
		if enforcePolicy && needsItemPolicy {
			blocked, bErr := h.repo.IsItemBlockedByPolicy(ctx, rec, *policy)
			if bErr != nil {
				return nil, bErr
			}
			if blocked {
				continue
			}
		}
		idx.itemsByID[id] = rec

		mt := "movie"
		if strings.EqualFold(itemType, "Series") {
			mt = "tv"
		}
		for pk, pv := range extra.ProviderIDs {
			val := strings.TrimSpace(pv)
			if val == "" {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(pk)) {
			case "tmdb", "themoviedb":
				idx.byTMDB[mt+":"+val] = id
			case "tvdb", "thetvdb":
				idx.byTVDB[mt+":"+val] = id
			case "imdb":
				idx.byIMDb[mt+":"+strings.ToLower(val)] = id
			case "douban":
				idx.byDouban[mt+":"+val] = id
			}
		}
		for _, t := range []string{name, origTitle} {
			norm := normalizeTitle(t)
			if norm == "" {
				continue
			}
			if year > 0 {
				idx.byTitleYear[fmt.Sprintf("%s:%s:%d", mt, norm, year)] = id
			} else if _, exists := idx.byTitleYearZero[mt+":"+norm]; !exists {
				idx.byTitleYearZero[mt+":"+norm] = id
			}
			if _, exists := idx.byTitleNoYr[mt+":"+norm]; !exists {
				idx.byTitleNoYr[mt+":"+norm] = id
			}
		}
	}
	return idx, rows.Err()
}

func (idx *libraryIndex) match(mediaType, tmdbID, tvdbID, imdbID, doubanID, title, origTitle string, year int) string {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if tmdbID != "" {
		if id, ok := idx.byTMDB[mt+":"+strings.TrimSpace(tmdbID)]; ok {
			return id
		}
	}
	if tvdbID != "" {
		if id, ok := idx.byTVDB[mt+":"+strings.TrimSpace(tvdbID)]; ok {
			return id
		}
	}
	if imdbID != "" {
		if id, ok := idx.byIMDb[mt+":"+strings.ToLower(strings.TrimSpace(imdbID))]; ok {
			return id
		}
	}
	if doubanID != "" {
		if id, ok := idx.byDouban[mt+":"+strings.TrimSpace(doubanID)]; ok {
			return id
		}
	}
	for _, t := range []string{title, origTitle} {
		norm := normalizeTitle(t)
		if norm == "" {
			continue
		}
		if year > 0 {
			if id, ok := idx.byTitleYear[fmt.Sprintf("%s:%s:%d", mt, norm, year)]; ok {
				return id
			}
			if id, ok := idx.byTitleYearZero[mt+":"+norm]; ok {
				return id
			}
		} else {
			if id, ok := idx.byTitleNoYr[mt+":"+norm]; ok {
				return id
			}
		}
	}
	return ""
}

type requestsIndex struct {
	byTMDB          map[string]*sqlite.MediaRequest
	byIMDb          map[string]*sqlite.MediaRequest
	byDouban        map[string]*sqlite.MediaRequest
	byTitleYear     map[string]*sqlite.MediaRequest
	byTitleYearZero map[string]*sqlite.MediaRequest
	byTitleNoYr     map[string]*sqlite.MediaRequest
}

func (h *Handler) buildRequestsIndex(ctx context.Context, userID string) (*requestsIndex, error) {
	idx := &requestsIndex{
		byTMDB:          make(map[string]*sqlite.MediaRequest),
		byIMDb:          make(map[string]*sqlite.MediaRequest),
		byDouban:        make(map[string]*sqlite.MediaRequest),
		byTitleYear:     make(map[string]*sqlite.MediaRequest),
		byTitleYearZero: make(map[string]*sqlite.MediaRequest),
		byTitleNoYr:     make(map[string]*sqlite.MediaRequest),
	}
	if h.store == nil {
		return idx, nil
	}
	all, _, err := h.store.ListMediaRequests(ctx, sqlite.MediaRequestFilter{UserID: userID})
	if err != nil {
		return nil, err
	}
	for i := range all {
		req := all[i]
		mt := req.MediaType
		if req.TMDBID != "" {
			if _, exists := idx.byTMDB[mt+":"+req.TMDBID]; !exists {
				idx.byTMDB[mt+":"+req.TMDBID] = &req
			}
		}
		if req.IMDbID != "" {
			k := mt + ":" + strings.ToLower(req.IMDbID)
			if _, exists := idx.byIMDb[k]; !exists {
				idx.byIMDb[k] = &req
			}
		}
		if req.DoubanID != "" {
			if _, exists := idx.byDouban[mt+":"+req.DoubanID]; !exists {
				idx.byDouban[mt+":"+req.DoubanID] = &req
			}
		}
		for _, t := range []string{req.Title, req.OriginalTitle} {
			norm := normalizeTitle(t)
			if norm == "" {
				continue
			}
			if req.Year > 0 {
				k := fmt.Sprintf("%s:%s:%d", mt, norm, req.Year)
				if _, exists := idx.byTitleYear[k]; !exists {
					idx.byTitleYear[k] = &req
				}
			} else if _, exists := idx.byTitleYearZero[mt+":"+norm]; !exists {
				idx.byTitleYearZero[mt+":"+norm] = &req
			}
			if _, exists := idx.byTitleNoYr[mt+":"+norm]; !exists {
				idx.byTitleNoYr[mt+":"+norm] = &req
			}
		}
	}
	return idx, nil
}

func (idx *requestsIndex) match(mediaType, tmdbID, imdbID, doubanID, title, origTitle string, year int) *sqlite.MediaRequest {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if tmdbID != "" {
		if r, ok := idx.byTMDB[mt+":"+strings.TrimSpace(tmdbID)]; ok {
			return r
		}
	}
	if imdbID != "" {
		if r, ok := idx.byIMDb[mt+":"+strings.ToLower(strings.TrimSpace(imdbID))]; ok {
			return r
		}
	}
	if doubanID != "" {
		if r, ok := idx.byDouban[mt+":"+strings.TrimSpace(doubanID)]; ok {
			return r
		}
	}
	for _, t := range []string{title, origTitle} {
		norm := normalizeTitle(t)
		if norm == "" {
			continue
		}
		if year > 0 {
			if r, ok := idx.byTitleYear[fmt.Sprintf("%s:%s:%d", mt, norm, year)]; ok {
				return r
			}
			if r, ok := idx.byTitleYearZero[mt+":"+norm]; ok {
				return r
			}
		} else {
			if r, ok := idx.byTitleNoYr[mt+":"+norm]; ok {
				return r
			}
		}
	}
	return nil
}

func normalizeMediaType(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movie", "film":
		return "movie"
	case "tv", "series", "show":
		return "tv"
	default:
		if fallback != "" {
			return fallback
		}
		return "movie"
	}
}

func discoverDedupKey(e DiscoverEntry) string {
	if e.TMDBID != "" {
		return e.MediaType + ":tmdb:" + e.TMDBID
	}
	if e.DoubanID != "" {
		return e.MediaType + ":douban:" + e.DoubanID
	}
	if e.IMDbID != "" {
		return e.MediaType + ":imdb:" + strings.ToLower(e.IMDbID)
	}
	return fmt.Sprintf("%s:title:%s:%d", e.MediaType, normalizeTitle(e.Title), e.Year)
}

func normalizeTitle(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
