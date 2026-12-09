package compatmedia

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins/tmdb"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

var episodeGroupIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

const asyncRefreshThreshold = 40

type episodeGroupFetcher interface {
	FetchEpisodeGroups(ctx context.Context, tmdbID, lang string) ([]tmdb.EpisodeGroupSummary, error)
}

func (h *Handler) handleGetEpisodeGroups(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("failed to load item for episode groups", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}
	if !strings.EqualFold(rec.Type, "Series") {
		httpx.Error(w, http.StatusBadRequest, "episode groups are only supported for Series items")
		return
	}

	tmdbID := lookupProviderID(rec.Extra.ProviderIDs, "tmdb")
	currentGroupID := lookupProviderID(rec.Extra.ProviderIDs, "tmdbepisodegroup")
	if tmdbID == "" {
		httpx.JSON(w, http.StatusOK, map[string]any{
			"tmdb_id":          "",
			"current_group_id": currentGroupID,
			"groups":           []tmdb.EpisodeGroupSummary{},
		})
		return
	}

	q := httpx.ParseQuery(r)
	lang := strings.TrimSpace(q.Get("Language"))
	if lang == "" {
		lang = strings.TrimSpace(q.Get("lang"))
	}

	var groups []tmdb.EpisodeGroupSummary
	if h.registry != nil {
		for _, p := range h.registry.MetadataProviders() {
			f, ok := p.(episodeGroupFetcher)
			if !ok {
				continue
			}
			res, fErr := f.FetchEpisodeGroups(r.Context(), tmdbID, lang)
			if fErr != nil {
				slog.Error("failed to fetch TMDB episode groups", "item_id", itemID, "tmdb_id", tmdbID, "error", fErr)
				httpx.Error(w, http.StatusBadGateway, "failed to fetch episode groups from TMDB")
				return
			}
			groups = res
			break
		}
	}
	if groups == nil {
		groups = []tmdb.EpisodeGroupSummary{}
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"tmdb_id":          tmdbID,
		"current_group_id": currentGroupID,
		"groups":           groups,
	})
}

func (h *Handler) handleSetEpisodeGroup(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))

	var req struct {
		GroupID         string `json:"group_id"`
		RefreshChildren bool   `json:"refresh_children"`
	}
	if err := httpx.DecodeJSONLimit(r, &req, 0); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	groupID := strings.TrimSpace(req.GroupID)
	if groupID != "" && !episodeGroupIDRe.MatchString(groupID) {
		httpx.Error(w, http.StatusBadRequest, "invalid episode group id")
		return
	}

	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("failed to load item for setting episode group", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}
	if !strings.EqualFold(rec.Type, "Series") {
		httpx.Error(w, http.StatusBadRequest, "episode groups are only supported for Series items")
		return
	}

	if groupID != "" {
		tmdbID := lookupProviderID(rec.Extra.ProviderIDs, "tmdb")
		if tmdbID == "" {
			httpx.Error(w, http.StatusBadRequest, "series has no TMDB ID")
			return
		}
		if h.registry != nil {
			for _, p := range h.registry.MetadataProviders() {
				if !p.Manifest().Enabled {
					continue
				}
				f, ok := p.(episodeGroupFetcher)
				if !ok {
					continue
				}
				groups, fErr := f.FetchEpisodeGroups(r.Context(), tmdbID, "")
				if fErr != nil {
					slog.Error("failed to verify TMDB episode group", "item_id", itemID, "tmdb_id", tmdbID, "group_id", groupID, "error", fErr)
					httpx.Error(w, http.StatusBadGateway, "failed to verify episode group with TMDB")
					return
				}
				if groups != nil {
					found := false
					for _, g := range groups {
						if g.ID == groupID {
							found = true
							break
						}
					}
					if !found {
						httpx.Error(w, http.StatusBadRequest, "episode group does not belong to this series")
						return
					}
				}
				break
			}
		}
	}

	if rec.Extra.ProviderIDs == nil && groupID != "" {
		rec.Extra.ProviderIDs = make(map[string]string)
	}
	for k := range rec.Extra.ProviderIDs {
		if strings.EqualFold(k, "tmdbepisodegroup") {
			delete(rec.Extra.ProviderIDs, k)
		}
	}
	if groupID != "" {
		rec.Extra.ProviderIDs["TmdbEpisodeGroup"] = groupID
	}
	rec.DateModified = time.Now().Unix()
	rec.Etag = guid.New()[:16]
	if err := h.repo.UpsertItem(r.Context(), rec); err != nil {
		slog.Error("failed to save series episode group", "item_id", rec.ID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to update series")
		return
	}

	refreshedCount := 0
	totalCount := 0
	timedOut := false
	if req.RefreshChildren && h.scanner != nil {
		refreshCtx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()

		var seasonIDs []string
		var episodeIDs []string
		seen := make(map[string]struct{})
		collect := func(items []dto.BaseItemDto) {
			for _, it := range items {
				nid := guid.Normalize(it.Id)
				if nid == "" {
					continue
				}
				if _, dup := seen[nid]; dup {
					continue
				}
				seen[nid] = struct{}{}
				if strings.EqualFold(it.Type, "Season") {
					seasonIDs = append(seasonIDs, nid)
				} else if strings.EqualFold(it.Type, "Episode") {
					episodeIDs = append(episodeIDs, nid)
				}
			}
		}

		if children, _, qErr := h.repo.QueryItems(refreshCtx, sqlite.ItemFilter{
			SeriesID:         rec.ID,
			IncludeItemTypes: []string{"Season", "Episode"},
			Recursive:        true,
		}); qErr == nil {
			collect(children)
		}
		if directSeasons, _, qErr := h.repo.QueryItems(refreshCtx, sqlite.ItemFilter{
			ParentID:         rec.ID,
			IncludeItemTypes: []string{"Season"},
		}); qErr == nil {
			collect(directSeasons)
		}

		allIDs := append(seasonIDs, episodeIDs...)
		unlocked := make([]string, 0, len(allIDs))
		for _, childID := range allIDs {
			child, gErr := h.repo.GetItemRecordByID(refreshCtx, childID)
			if gErr != nil || child == nil || child.Extra.LockData {
				continue
			}
			unlocked = append(unlocked, childID)
		}
		totalCount = len(unlocked)

		opts := scanner.RefreshOptions{
			ReplaceMetadata: true,
			ReplaceImages:   true,
		}
		if len(unlocked) > asyncRefreshThreshold {
			if runCtx, done, ok := h.startEpisodeGroupRefresh(rec.ID, 10*time.Minute); ok {
				go func(ctx context.Context, ids []string) {
					defer done()
					for _, childID := range ids {
						if ctx.Err() != nil {
							break
						}
						_ = h.scanner.RefreshItemWithOptions(ctx, childID, opts)
					}
				}(runCtx, unlocked)
			}

			httpx.JSON(w, http.StatusOK, map[string]any{
				"series_id":       rec.ID,
				"group_id":        groupID,
				"refreshed_count": 0,
				"total_count":     len(unlocked),
				"async":           true,
			})
			return
		}

		for _, childID := range unlocked {
			if refreshCtx.Err() != nil {
				timedOut = true
				break
			}
			if rErr := h.scanner.RefreshItemWithOptions(refreshCtx, childID, opts); rErr == nil {
				refreshedCount++
			} else if refreshCtx.Err() != nil {
				timedOut = true
				break
			}
		}
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"series_id":       rec.ID,
		"group_id":        groupID,
		"refreshed_count": refreshedCount,
		"total_count":     totalCount,
		"timed_out":       timedOut,
	})
}
