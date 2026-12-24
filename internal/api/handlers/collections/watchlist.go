package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const maxWatchlistPerUser = 5000

type watchlistMutationResult struct {
	InWatchlist bool `json:"InWatchlist"`
	Count       int  `json:"Count"`
}

func watchlistConfigKey(userID string) string {
	return "watchlist:" + guid.Normalize(userID)
}

func (h *Handler) loadWatchlistIDs(ctx context.Context, userID string) ([]string, error) {
	if h.store == nil {
		return nil, errors.New("store not configured")
	}
	var raw string
	err := h.store.Reader.QueryRowContext(ctx,
		`SELECT value_json FROM server_config WHERE key = ?`,
		watchlistConfigKey(userID),
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return []string{}, nil
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		norm := guid.Normalize(id)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}

func (h *Handler) saveWatchlistIDs(ctx context.Context, userID string, ids []string) error {
	if h.store == nil {
		return errors.New("store not configured")
	}
	if ids == nil {
		ids = []string{}
	}
	payload, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = h.store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		watchlistConfigKey(userID),
		string(payload),
		time.Now().Unix(),
	)
	return err
}

func (h *Handler) resolveWatchlistUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return "", false
	}
	userID := h.resolveUserID(r, q)
	if userID == "" {
		httpx.Error(w, http.StatusUnauthorized, "user authentication required")
		return "", false
	}
	return userID, true
}

func (h *Handler) isItemAccessibleWithPolicy(r *http.Request, rec *sqlite.ItemRecord, allowed []string, userPol dto.UserPolicy) (bool, error) {
	if rec == nil {
		return false, nil
	}
	if strings.EqualFold(rec.Type, "Playlist") && !h.canViewPlaylist(r, rec.ID, rec.ParentID) {
		return false, nil
	}
	if allowed != nil && rec.LibraryID != "" && rec.LibraryID != "collections" && !isLibraryAllowed(rec.LibraryID, allowed) {
		return false, nil
	}
	if !userPol.IsAdministrator {
		blocked, err := h.repo.IsItemBlockedByPolicy(r.Context(), rec, userPol)
		if err != nil {
			return false, err
		}
		if blocked {
			return false, nil
		}
	}
	return true, nil
}

func (h *Handler) isItemAccessibleForUser(r *http.Request, userID string, rec *sqlite.ItemRecord) (bool, error) {
	if rec == nil {
		return false, nil
	}
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	return h.isItemAccessibleWithPolicy(r, rec, allowed, userPol)
}

func (h *Handler) handleGetWatchlist(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	ids, err := h.loadWatchlistIDs(r.Context(), userID)
	if err != nil {
		slog.Error("failed to load watchlist", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	q := httpx.ParseQuery(r)
	startIndex := max(0, q.Int("StartIndex", 0))
	limit := clampCollectionsLimit(q.Int("Limit", 0), maxCollectionsQueryLimit, maxCollectionsQueryLimit)

	// Hoist policy & allowed libraries lookup ONCE outside the per-item loop.
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	isNonAdmin := h.isNonAdminCaller(r)

	page := make([]dto.BaseItemDto, 0, min(limit, len(ids)))
	total := 0
	for _, id := range ids {
		rec, rErr := h.repo.GetItemRecordByID(r.Context(), id)
		if rErr != nil || rec == nil {
			continue
		}
		canView, aErr := h.isItemAccessibleWithPolicy(r, rec, allowed, userPol)
		if aErr != nil || !canView {
			continue
		}
		idx := total
		total++
		if idx < startIndex || len(page) >= limit {
			continue
		}
		itemDTO, dErr := h.repo.GetItemByID(r.Context(), h.serverID(), userID, rec.ID)
		if dErr != nil || itemDTO == nil {
			total--
			continue
		}
		h.hydratePlaylistVisibility(r.Context(), itemDTO)
		if isNonAdmin {
			dto.SanitizeItemPaths(itemDTO)
		}
		page = append(page, *itemDTO)
	}

	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            page,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleAddWatchlistItem(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	itemID := guid.Normalize(r.PathValue("ItemId"))
	if itemID == "" {
		httpx.Error(w, http.StatusBadRequest, "item id is required")
		return
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("failed to load watchlist item", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	canView, err := h.isItemAccessibleForUser(r, userID, rec)
	if err != nil {
		slog.Error("failed to check watchlist item access", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if !canView {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	h.watchlistMu.Lock()
	defer h.watchlistMu.Unlock()

	ids, err := h.loadWatchlistIDs(r.Context(), userID)
	if err != nil {
		slog.Error("failed to load watchlist", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	normID := guid.Normalize(rec.ID)
	exists := false
	for _, existing := range ids {
		if existing == normID {
			exists = true
			break
		}
	}
	if !exists {
		if len(ids) >= maxWatchlistPerUser {
			httpx.Error(w, http.StatusBadRequest, "watchlist item limit reached")
			return
		}
		ids = append(ids, normID)
		if err := h.saveWatchlistIDs(r.Context(), userID, ids); err != nil {
			slog.Error("failed to save watchlist", "user_id", userID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
	}

	httpx.JSON(w, http.StatusOK, watchlistMutationResult{
		InWatchlist: true,
		Count:       len(ids),
	})
}

func (h *Handler) handleRemoveWatchlistItem(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	itemID := guid.Normalize(r.PathValue("ItemId"))
	if itemID == "" {
		httpx.Error(w, http.StatusBadRequest, "item id is required")
		return
	}

	h.watchlistMu.Lock()
	defer h.watchlistMu.Unlock()

	ids, err := h.loadWatchlistIDs(r.Context(), userID)
	if err != nil {
		slog.Error("failed to load watchlist", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	updated := make([]string, 0, len(ids))
	removed := false
	for _, existing := range ids {
		if existing == itemID {
			removed = true
			continue
		}
		updated = append(updated, existing)
	}
	if removed {
		if err := h.saveWatchlistIDs(r.Context(), userID, updated); err != nil {
			slog.Error("failed to save watchlist", "user_id", userID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
	}

	httpx.JSON(w, http.StatusOK, watchlistMutationResult{
		InWatchlist: false,
		Count:       len(updated),
	})
}
