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

	if allowed != nil && len(allowed) == 0 {
		httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
			Items:            []dto.BaseItemDto{},
			TotalRecordCount: 0,
		})
		return
	}
	if h.store == nil || h.store.Reader == nil {
		httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
			Items:            []dto.BaseItemDto{},
			TotalRecordCount: 0,
		})
		return
	}

	conds := []string{
		"i.type = 'Episode'",
		"i.extra_type = ''",
		"i.series_id != ''",
		"i.parent_index_number > 0",
		"i.index_number > 0",
	}
	var args []any

	if parentID := guid.Normalize(q.Get("ParentId")); parentID != "" {
		conds = append(conds, "(i.library_id = ? OR i.series_id = ? OR i.season_id = ? OR i.parent_id = ?)")
		args = append(args, parentID, parentID, parentID, parentID)
	}
	if seriesID := guid.Normalize(q.Get("SeriesId")); seriesID != "" {
		conds = append(conds, "i.series_id = ?")
		args = append(args, seriesID)
	}
	if h.repo != nil {
		polConds, polArgs, noLibraries := h.repo.BuildLibraryAndPolicyWhere(r.Context(), "i", allowed, pol)
		if noLibraries {
			httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
				Items:            []dto.BaseItemDto{},
				TotalRecordCount: 0,
			})
			return
		}
		conds = append(conds, polConds...)
		args = append(args, polArgs...)
	} else if len(allowed) > 0 {
		ph := make([]string, len(allowed))
		for i, lid := range allowed {
			ph[i] = "?"
			args = append(args, guid.Normalize(lid))
		}
		conds = append(conds, fmt.Sprintf("i.library_id IN (%s)", strings.Join(ph, ",")))
	}

	query := `
		SELECT
			COALESCE(i.series_id, ''),
			COALESCE(NULLIF(json_extract(i.extra_json, '$.series_name'), ''), s.name, ''),
			COALESCE(i.season_id, ''),
			i.parent_index_number,
			i.index_number
		FROM items i
		LEFT JOIN items s ON s.id = i.series_id
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY i.series_id ASC, i.parent_index_number ASC, i.index_number ASC`

	rows, err := h.store.Reader.QueryContext(r.Context(), query, args...)
	if err != nil {
		slog.Error("compatmedia: failed to query episodes for missing scan", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	defer rows.Close()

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
	for rows.Next() {
		var (
			seriesID, seriesName, seasonID string
			seasonNum, epNum               int
		)
		if scanErr := rows.Scan(
			&seriesID, &seriesName, &seasonID,
			&seasonNum, &epNum,
		); scanErr != nil {
			slog.Error("compatmedia: failed to scan episode for missing scan", "error", scanErr)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}

		key := seasonKey{seriesID: seriesID, seasonNum: seasonNum}
		g, ok := groups[key]
		if !ok {
			g = &seasonGroup{
				seriesID:   seriesID,
				seriesName: seriesName,
				seasonID:   seasonID,
				seasonNum:  seasonNum,
				present:    make(map[int]bool),
			}
			groups[key] = g
		}
		if g.seriesName == "" && seriesName != "" {
			g.seriesName = seriesName
		}
		if g.seasonID == "" && seasonID != "" {
			g.seasonID = seasonID
		}
		g.present[epNum] = true
		if epNum > g.maxIndex {
			g.maxIndex = epNum
		}
	}
	if err := rows.Err(); err != nil {
		slog.Error("compatmedia: episode missing scan rows error", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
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

	// Also mark all existing (unfiltered) episode index numbers in each visible
	// (series_id, season_num) group as present so policy-hidden episodes are NOT
	// falsely reported as missing.
	for _, g := range ordered {
		if g.maxIndex <= 1 {
			continue
		}
		idxRows, idxErr := h.store.Reader.QueryContext(r.Context(), `
			SELECT DISTINCT index_number
			FROM items
			WHERE type = 'Episode'
			  AND extra_type = ''
			  AND series_id = ?
			  AND parent_index_number = ?
			  AND index_number > 0
			  AND index_number < ?`,
			g.seriesID, g.seasonNum, g.maxIndex,
		)
		if idxErr != nil {
			slog.Warn("compatmedia: failed to query unfiltered season episode index numbers",
				"series_id", g.seriesID, "season_num", g.seasonNum, "error", idxErr)
			continue
		}
		for idxRows.Next() {
			var epNum int
			if scanErr := idxRows.Scan(&epNum); scanErr == nil && epNum > 0 {
				g.present[epNum] = true
			}
		}
		_ = idxRows.Close()
	}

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
	if allowed != nil && containerRec.LibraryID != "" && !strings.EqualFold(containerRec.LibraryID, "collections") && !isLibraryAllowed(containerRec.LibraryID, allowed) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if !pol.IsAdministrator && (hasPolicyItemRestriction(pol) || allowed != nil) {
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
		if qErr != nil {
			slog.Warn("compatmedia: failed to query orphaned collection items", "container_id", containerID, "error", qErr)
		} else {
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

	// Also mark all existing (unfiltered) IndexNumbers in the collection as present
	// so policy-hidden items are NOT falsely reported as missing "Part N".
	if maxIndex > 1 && h.store != nil && h.store.Reader != nil {
		idxRows, idxErr := h.store.Reader.QueryContext(r.Context(), `
			SELECT DISTINCT i.index_number
			FROM item_collections ic
			JOIN items i ON i.id = ic.item_id
			WHERE ic.container_id = ?
			  AND i.extra_type = ''
			  AND i.index_number IS NOT NULL
			  AND i.index_number > 0`,
			containerID,
		)
		if idxErr != nil {
			slog.Warn("compatmedia: failed to query unfiltered collection index numbers", "container_id", containerID, "error", idxErr)
		} else {
			for idxRows.Next() {
				var idxNum int
				if scanErr := idxRows.Scan(&idxNum); scanErr == nil && idxNum > 0 {
					present[idxNum] = true
				}
			}
			_ = idxRows.Close()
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
