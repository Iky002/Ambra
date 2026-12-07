package compatmedia

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	maxMissingGapsPerSeason     = 200
	maxMissingGapsPerCollection = 200
	maxEpisodesForMissingScan   = 5000
)

func (h *Handler) handleShowsMissing(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	pol := h.userExtendedPolicyForRequest(r, userID)
	startIndex := max(0, q.Int("StartIndex", 0))
	limit := clampCompatLimit(q.Int("Limit", 50), 50, 500)

	episodes, _, err := h.repo.QueryItems(r.Context(), sqlite.ItemFilter{
		ServerID:          h.serverID(),
		UserID:            userID,
		ParentID:          q.Get("ParentId"),
		SeriesID:          q.Get("SeriesId"),
		AllowedLibraryIDs: allowed,
		MaxParentalRating: pol.MaxParentalRating,
		BlockedTags:       pol.BlockedTags,
		BlockUnratedItems: pol.BlockUnratedItems,
		AllowedTags:       pol.AllowedTags,
		Recursive:         true,
		IncludeItemTypes:  []string{"Episode"},
		Limit:             maxEpisodesForMissingScan,
	})
	if err != nil {
		slog.Error("compatmedia: failed to query episodes for missing scan", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	type seasonKey struct {
		seriesID  string
		seasonNum int
	}
	type seasonGroup struct {
		seriesID   string
		seriesName string
		seasonID   string
		seasonNum  int
		maxIndex   int
		present    map[int]bool
	}

	groups := make(map[seasonKey]*seasonGroup)
	for _, ep := range episodes {
		if ep.SeriesId == "" || ep.ParentIndexNumber == nil || *ep.ParentIndexNumber <= 0 {
			continue
		}
		if ep.IndexNumber == nil || *ep.IndexNumber <= 0 {
			continue
		}
		key := seasonKey{seriesID: ep.SeriesId, seasonNum: *ep.ParentIndexNumber}
		g, ok := groups[key]
		if !ok {
			g = &seasonGroup{
				seriesID:   ep.SeriesId,
				seriesName: ep.SeriesName,
				seasonID:   ep.SeasonId,
				seasonNum:  *ep.ParentIndexNumber,
				present:    make(map[int]bool),
			}
			groups[key] = g
		}
		if g.seriesName == "" && ep.SeriesName != "" {
			g.seriesName = ep.SeriesName
		}
		if g.seasonID == "" && ep.SeasonId != "" {
			g.seasonID = ep.SeasonId
		}
		idx := *ep.IndexNumber
		g.present[idx] = true
		if idx > g.maxIndex {
			g.maxIndex = idx
		}
	}

	ordered := make([]*seasonGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].seriesName != ordered[j].seriesName {
			return ordered[i].seriesName < ordered[j].seriesName
		}
		if ordered[i].seriesID != ordered[j].seriesID {
			return ordered[i].seriesID < ordered[j].seriesID
		}
		return ordered[i].seasonNum < ordered[j].seasonNum
	})

	serverID := h.serverID()
	missing := make([]dto.BaseItemDto, 0)
	for _, g := range ordered {
		gapsInSeason := 0
		for n := 1; n < g.maxIndex; n++ {
			if g.present[n] {
				continue
			}
			seasonCopy := g.seasonNum
			epCopy := n
			missing = append(missing, dto.BaseItemDto{
				Id:                fmt.Sprintf("missing-%s-s%02de%02d", g.seriesID, g.seasonNum, n),
				ServerId:          serverID,
				Name:              fmt.Sprintf("Episode %d", n),
				Type:              "Episode",
				MediaType:         "Video",
				LocationType:      "Virtual",
				SeriesId:          g.seriesID,
				SeriesName:        g.seriesName,
				SeasonId:          g.seasonID,
				ParentIndexNumber: &seasonCopy,
				IndexNumber:       &epCopy,
			})
			gapsInSeason++
			if gapsInSeason >= maxMissingGapsPerSeason {
				break
			}
		}
	}

	total := len(missing)
	if startIndex > len(missing) {
		missing = []dto.BaseItemDto{}
	} else if startIndex > 0 {
		missing = missing[startIndex:]
	}
	if len(missing) > limit {
		missing = missing[:limit]
	}

	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            missing,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleCollectionMissing(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	containerID := guid.Normalize(chi.URLParam(r, "Id"))
	containerRec, err := h.repo.GetItemRecordByID(r.Context(), containerID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "collection not found")
		return
	}
	if err != nil {
		slog.Error("compatmedia: failed to load collection for missing scan", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if !strings.EqualFold(containerRec.Type, "BoxSet") {
		httpx.Error(w, http.StatusNotFound, "collection not found")
		return
	}

	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	pol := h.userExtendedPolicyForRequest(r, userID)
	if allowed != nil && containerRec.LibraryID != "" && !isLibraryAllowed(containerRec.LibraryID, allowed) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if hasPolicyItemRestriction(pol) {
		blocked, bErr := h.repo.IsItemBlockedByPolicy(r.Context(), containerRec, pol)
		if bErr != nil {
			slog.Error("compatmedia: failed to verify collection parental policy", "container_id", containerID, "error", bErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to verify item access")
			return
		}
		if blocked {
			httpx.Error(w, http.StatusForbidden, "access denied")
			return
		}
	}

	serverID := h.serverID()
	missing := make([]dto.BaseItemDto, 0)

	// 1. Check for orphaned item_collections entries referencing deleted/missing items.
	if h.store != nil && h.store.Reader != nil {
		rows, qErr := h.store.Reader.QueryContext(r.Context(), `
			SELECT ic.item_id, ic.position
			FROM item_collections ic
			LEFT JOIN items i ON i.id = ic.item_id
			WHERE ic.container_id = ? AND i.id IS NULL
			ORDER BY ic.position ASC`,
			containerID,
		)
		if qErr == nil {
			for rows.Next() {
				var missingID string
				var pos int
				if scanErr := rows.Scan(&missingID, &pos); scanErr == nil {
					idxNum := pos + 1
					missing = append(missing, dto.BaseItemDto{
						Id:           missingID,
						ServerId:     serverID,
						ParentId:     containerID,
						Name:         fmt.Sprintf("%s - Missing Item %d", containerRec.Name, idxNum),
						Type:         "Movie",
						LocationType: "Virtual",
						IndexNumber:  &idxNum,
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 2. Check for IndexNumber sequence gaps among accessible child items.
	children, _, err := h.repo.GetContainerItemsWithUserPolicy(
		r.Context(),
		serverID,
		userID,
		containerID,
		0,
		0,
		nil,
		allowed,
		pol,
	)
	if err != nil && !errors.Is(err, sqlite.ErrNotFound) {
		slog.Error("compatmedia: failed to load collection children for missing scan", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	present := make(map[int]bool)
	maxIndex := 0
	childType := "Movie"
	for _, ch := range children {
		if ch.Type != "" && childType == "Movie" {
			childType = ch.Type
		}
		if ch.IndexNumber != nil && *ch.IndexNumber > 0 {
			idx := *ch.IndexNumber
			present[idx] = true
			if idx > maxIndex {
				maxIndex = idx
			}
		}
	}

	if maxIndex > 1 {
		gaps := 0
		for n := 1; n < maxIndex; n++ {
			if present[n] {
				continue
			}
			nCopy := n
			missing = append(missing, dto.BaseItemDto{
				Id:           fmt.Sprintf("missing-%s-%d", containerID, n),
				ServerId:     serverID,
				ParentId:     containerID,
				Name:         fmt.Sprintf("%s - Part %d", containerRec.Name, n),
				Type:         childType,
				LocationType: "Virtual",
				IndexNumber:  &nCopy,
			})
			gaps++
			if gaps >= maxMissingGapsPerCollection {
				break
			}
		}
	}

	startIndex := max(0, q.Int("StartIndex", 0))
	limit := q.Int("Limit", 0)
	total := len(missing)
	if startIndex > len(missing) {
		missing = []dto.BaseItemDto{}
	} else if startIndex > 0 {
		missing = missing[startIndex:]
	}
	if limit > 0 && len(missing) > limit {
		missing = missing[:limit]
	}

	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            missing,
		TotalRecordCount: total,
	})
}
