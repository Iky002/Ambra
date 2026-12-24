package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	maxSmartPlaylistsPerUser      = 200
	defaultSmartPlaylistLimit     = 50
	maxSmartPlaylistLimit         = 500
	smartPlaylistPostFetchCap     = 2000
	maxSmartPlaylistNameRunes        = 200
	maxSmartPlaylistDescriptionRunes = 500
	maxSmartPlaylistListItems        = 50
	maxSmartPlaylistListItemRunes    = 100
	maxSmartPlaylistBodyBytes        = 32 << 10 // 32 KiB
)

// SmartPlaylistRule defines dynamic filter and sort criteria for a smart playlist.
type SmartPlaylistRule struct {
	MediaTypes      []string `json:"MediaTypes,omitempty"`
	Genres          []string `json:"Genres,omitempty"`
	MinRating       float64  `json:"MinRating,omitempty"`
	YearFrom        int      `json:"YearFrom,omitempty"`
	YearTo          int      `json:"YearTo,omitempty"`
	UnplayedOnly    bool     `json:"UnplayedOnly,omitempty"`
	FavoritesOnly   bool     `json:"FavoritesOnly,omitempty"`
	AddedWithinDays int      `json:"AddedWithinDays,omitempty"`
	SortBy          string   `json:"SortBy,omitempty"`
	SortOrder       string   `json:"SortOrder,omitempty"`
	Limit           int      `json:"Limit,omitempty"`
}

// SmartPlaylist represents a persisted per-user dynamic rule-based playlist.
type SmartPlaylist struct {
	ID          string            `json:"Id"`
	Name        string            `json:"Name"`
	Description string            `json:"Description,omitempty"`
	UserID      string            `json:"UserId"`
	Rule        SmartPlaylistRule `json:"Rule"`
	ItemCount   int               `json:"ItemCount"`
	CreatedAt   int64             `json:"CreatedAt"`
	UpdatedAt   int64             `json:"UpdatedAt"`
}

func smartPlaylistsConfigKey(userID string) string {
	return "smart_playlists:" + guid.Normalize(userID)
}

func normalizeStringListBounded(in []string, fieldName string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxSmartPlaylistListItems {
		return nil, fmt.Errorf("%s exceeds maximum of %d items", fieldName, maxSmartPlaylistListItems)
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if utf8.RuneCountInString(trimmed) > maxSmartPlaylistListItemRunes {
			return nil, fmt.Errorf("%s entry exceeds maximum length of %d characters", fieldName, maxSmartPlaylistListItemRunes)
		}
		key := strings.ToLower(trimmed)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeSmartPlaylistRule(rule SmartPlaylistRule) (SmartPlaylistRule, error) {
	out := rule
	var err error
	out.MediaTypes, err = normalizeStringListBounded(rule.MediaTypes, "MediaTypes")
	if err != nil {
		return out, err
	}
	out.Genres, err = normalizeStringListBounded(rule.Genres, "Genres")
	if err != nil {
		return out, err
	}

	if out.MinRating < 0 {
		out.MinRating = 0
	} else if out.MinRating > 10 {
		out.MinRating = 10
	}
	if out.YearFrom < 0 {
		out.YearFrom = 0
	}
	if out.YearTo < 0 {
		out.YearTo = 0
	}
	if out.YearFrom > 0 && out.YearTo > 0 && out.YearFrom > out.YearTo {
		return out, errors.New("YearFrom cannot be greater than YearTo")
	}
	if out.AddedWithinDays < 0 {
		out.AddedWithinDays = 0
	}

	switch strings.ToLower(strings.TrimSpace(out.SortBy)) {
	case "", "datecreated":
		out.SortBy = "DateCreated"
	case "communityrating":
		out.SortBy = "CommunityRating"
	case "premieredate":
		out.SortBy = "PremiereDate"
	case "sortname", "name":
		out.SortBy = "SortName"
	case "random":
		out.SortBy = "Random"
	default:
		return out, errors.New("unsupported SortBy value")
	}

	switch strings.ToLower(strings.TrimSpace(out.SortOrder)) {
	case "", "descending", "desc":
		out.SortOrder = "Descending"
	case "ascending", "asc":
		out.SortOrder = "Ascending"
	default:
		return out, errors.New("unsupported SortOrder value")
	}

	if out.Limit <= 0 {
		out.Limit = defaultSmartPlaylistLimit
	} else if out.Limit > maxSmartPlaylistLimit {
		out.Limit = maxSmartPlaylistLimit
	}
	return out, nil
}

func (h *Handler) loadSmartPlaylists(ctx context.Context, userID string) ([]SmartPlaylist, error) {
	if h.store == nil {
		return nil, errors.New("store not configured")
	}
	var raw string
	err := h.store.Reader.QueryRowContext(ctx,
		`SELECT value_json FROM server_config WHERE key = ?`,
		smartPlaylistsConfigKey(userID),
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []SmartPlaylist{}, nil
	}
	if err != nil {
		return nil, err
	}
	var playlists []SmartPlaylist
	if err := json.Unmarshal([]byte(raw), &playlists); err != nil {
		return []SmartPlaylist{}, nil
	}
	if playlists == nil {
		return []SmartPlaylist{}, nil
	}
	return playlists, nil
}

func (h *Handler) saveSmartPlaylists(ctx context.Context, userID string, playlists []SmartPlaylist) error {
	if h.store == nil {
		return errors.New("store not configured")
	}
	if playlists == nil {
		playlists = []SmartPlaylist{}
	}
	payload, err := json.Marshal(playlists)
	if err != nil {
		return err
	}
	_, err = h.store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		smartPlaylistsConfigKey(userID),
		string(payload),
		time.Now().Unix(),
	)
	return err
}

func (h *Handler) countSmartPlaylistItems(ctx context.Context, userID string, rawRule SmartPlaylistRule, allowed []string, userPol dto.UserPolicy) int {
	if h.repo == nil {
		return 0
	}
	rule, err := normalizeSmartPlaylistRule(rawRule)
	if err != nil {
		return 0
	}

	var maxRating *int
	var blockUnrated, blockedTags, allowedTags []string
	if !userPol.IsAdministrator {
		maxRating = userPol.MaxParentalRating
		blockUnrated = userPol.BlockUnratedItems
		blockedTags = userPol.BlockedTags
		allowedTags = userPol.AllowedTags
	}

	isFolder := false
	filter := sqlite.ItemFilter{
		ServerID:          h.serverID(),
		UserID:            userID,
		AllowedLibraryIDs: allowed,
		MaxParentalRating: maxRating,
		BlockUnratedItems: blockUnrated,
		BlockedTags:       blockedTags,
		AllowedTags:       allowedTags,
		Recursive:         true,
		IsFolder:          &isFolder,
		ExcludeItemTypes:  []string{"Playlist", "BoxSet", "Folder", "CollectionFolder"},
		Genres:            rule.Genres,
		SortBy:            []string{rule.SortBy},
		SortOrder:         rule.SortOrder,
	}

	mediaTypes, itemTypes, postFilterMedia := classifySmartPlaylistMediaTypes(rule.MediaTypes)
	filter.MediaTypes = mediaTypes
	filter.IncludeItemTypes = itemTypes

	if rule.MinRating > 0 {
		mr := rule.MinRating
		filter.MinCommunityRating = &mr
	}
	if rule.UnplayedOnly {
		t := true
		filter.IsUnplayed = &t
	}
	if rule.FavoritesOnly {
		t := true
		filter.IsFavorite = &t
	}

	needsPostFilter := postFilterMedia || rule.YearFrom > 0 || rule.YearTo > 0 || rule.AddedWithinDays > 0
	if needsPostFilter {
		filter.Fields = []string{"DateCreated"}
		filter.StartIndex = 0
		filter.Limit = smartPlaylistPostFetchCap
	} else {
		filter.StartIndex = 0
		filter.Limit = 1
	}

	items, total, err := h.repo.QueryItems(ctx, filter)
	if err != nil {
		return 0
	}
	if !needsPostFilter {
		if total > rule.Limit {
			return rule.Limit
		}
		return total
	}

	var cutoff time.Time
	if rule.AddedWithinDays > 0 {
		cutoff = time.Now().UTC().AddDate(0, 0, -rule.AddedWithinDays)
	}
	count := 0
	for _, item := range items {
		if postFilterMedia && !itemMatchesMediaTypes(item, rule.MediaTypes) {
			continue
		}
		if rule.YearFrom > 0 && (item.ProductionYear == nil || *item.ProductionYear < rule.YearFrom) {
			continue
		}
		if rule.YearTo > 0 && (item.ProductionYear == nil || *item.ProductionYear > rule.YearTo) {
			continue
		}
		if rule.AddedWithinDays > 0 && (item.DateCreated == nil || item.DateCreated.Before(cutoff)) {
			continue
		}
		count++
		if count >= rule.Limit {
			break
		}
	}
	return count
}

func (h *Handler) handleListSmartPlaylists(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	playlists, err := h.loadSmartPlaylists(r.Context(), userID)
	if err != nil {
		slog.Error("failed to load smart playlists", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if len(playlists) > 0 {
		allowed := h.allowedLibrariesForRequest(r, userID)
		userPol := h.userPolicyForRequest(r, userID)
		for i := range playlists {
			playlists[i].ItemCount = h.countSmartPlaylistItems(r.Context(), userID, playlists[i].Rule, allowed, userPol)
		}
	}
	httpx.JSON(w, http.StatusOK, dto.QueryResult[SmartPlaylist]{
		Items:            playlists,
		TotalRecordCount: len(playlists),
	})
}

func (h *Handler) handleUpsertSmartPlaylist(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	var body struct {
		ID          string            `json:"Id"`
		Name        string            `json:"Name"`
		Description string            `json:"Description"`
		Rule        SmartPlaylistRule `json:"Rule"`
	}
	if r.Body == nil || httpx.DecodeJSONLimit(r, &body, maxSmartPlaylistBodyBytes) != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		httpx.Error(w, http.StatusBadRequest, "smart playlist name is required")
		return
	}
	if utf8.RuneCountInString(name) > maxSmartPlaylistNameRunes {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("smart playlist name exceeds maximum length of %d characters", maxSmartPlaylistNameRunes))
		return
	}
	description := strings.TrimSpace(body.Description)
	if utf8.RuneCountInString(description) > maxSmartPlaylistDescriptionRunes {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("smart playlist description exceeds maximum length of %d characters", maxSmartPlaylistDescriptionRunes))
		return
	}
	normRule, err := normalizeSmartPlaylistRule(body.Rule)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}

	h.smartPlaylistMu.Lock()
	defer h.smartPlaylistMu.Unlock()

	playlists, err := h.loadSmartPlaylists(r.Context(), userID)
	if err != nil {
		slog.Error("failed to load smart playlists", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	now := time.Now().Unix()
	targetID := guid.Normalize(body.ID)
	if targetID != "" {
		for i := range playlists {
			if guid.Normalize(playlists[i].ID) == targetID {
				playlists[i].Name = name
				playlists[i].Description = description
				playlists[i].Rule = normRule
				playlists[i].UpdatedAt = now
				playlists[i].ItemCount = 0
				if err := h.saveSmartPlaylists(r.Context(), userID, playlists); err != nil {
					slog.Error("failed to save smart playlists", "user_id", userID, "error", err)
					httpx.Error(w, http.StatusInternalServerError, "internal server error")
					return
				}
				resp := playlists[i]
				allowed := h.allowedLibrariesForRequest(r, userID)
				userPol := h.userPolicyForRequest(r, userID)
				resp.ItemCount = h.countSmartPlaylistItems(r.Context(), userID, resp.Rule, allowed, userPol)
				httpx.JSON(w, http.StatusOK, resp)
				return
			}
		}
	}

	if len(playlists) >= maxSmartPlaylistsPerUser {
		httpx.Error(w, http.StatusBadRequest, "smart playlist limit reached")
		return
	}

	if targetID == "" {
		targetID = guid.New()
	}
	created := SmartPlaylist{
		ID:          targetID,
		Name:        name,
		Description: description,
		UserID:      userID,
		Rule:        normRule,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	playlists = append(playlists, created)
	if err := h.saveSmartPlaylists(r.Context(), userID, playlists); err != nil {
		slog.Error("failed to save smart playlists", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	created.ItemCount = h.countSmartPlaylistItems(r.Context(), userID, created.Rule, allowed, userPol)
	httpx.JSON(w, http.StatusOK, created)
}

func (h *Handler) handleDeleteSmartPlaylist(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	targetID := guid.Normalize(r.PathValue("Id"))
	if targetID == "" {
		httpx.Error(w, http.StatusBadRequest, "smart playlist id is required")
		return
	}

	h.smartPlaylistMu.Lock()
	defer h.smartPlaylistMu.Unlock()

	playlists, err := h.loadSmartPlaylists(r.Context(), userID)
	if err != nil {
		slog.Error("failed to load smart playlists", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	updated := make([]SmartPlaylist, 0, len(playlists))
	found := false
	for _, pl := range playlists {
		if guid.Normalize(pl.ID) == targetID {
			found = true
			continue
		}
		updated = append(updated, pl)
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "smart playlist not found")
		return
	}
	if err := h.saveSmartPlaylists(r.Context(), userID, updated); err != nil {
		slog.Error("failed to save smart playlists", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	httpx.NoContent(w)
}

func classifySmartPlaylistMediaTypes(vals []string) (mediaTypes []string, itemTypes []string, postFilter bool) {
	if len(vals) == 0 {
		return nil, nil, false
	}
	allMedia := true
	allItem := true
	for _, v := range vals {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "video", "book":
			allItem = false
		case "audio", "photo":
			// valid as both MediaType and Type
		default:
			allMedia = false
		}
	}
	if allMedia {
		return vals, nil, false
	}
	if allItem {
		return nil, vals, false
	}
	return nil, nil, true
}

func itemMatchesMediaTypes(item dto.BaseItemDto, vals []string) bool {
	if len(vals) == 0 {
		return true
	}
	for _, v := range vals {
		if strings.EqualFold(item.MediaType, v) || strings.EqualFold(item.Type, v) {
			return true
		}
	}
	return false
}

func (h *Handler) handleGetSmartPlaylistItems(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.resolveWatchlistUserID(w, r)
	if !ok {
		return
	}
	targetID := guid.Normalize(r.PathValue("Id"))
	if targetID == "" {
		httpx.Error(w, http.StatusBadRequest, "smart playlist id is required")
		return
	}

	playlists, err := h.loadSmartPlaylists(r.Context(), userID)
	if err != nil {
		slog.Error("failed to load smart playlists", "user_id", userID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	var found *SmartPlaylist
	for i := range playlists {
		if guid.Normalize(playlists[i].ID) == targetID {
			found = &playlists[i]
			break
		}
	}
	if found == nil {
		httpx.Error(w, http.StatusNotFound, "smart playlist not found")
		return
	}

	rule, rErr := normalizeSmartPlaylistRule(found.Rule)
	if rErr != nil {
		httpx.Error(w, http.StatusBadRequest, rErr.Error())
		return
	}

	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)

	var maxRating *int
	var blockUnrated, blockedTags, allowedTags []string
	if !userPol.IsAdministrator {
		maxRating = userPol.MaxParentalRating
		blockUnrated = userPol.BlockUnratedItems
		blockedTags = userPol.BlockedTags
		allowedTags = userPol.AllowedTags
	}

	isFolder := false
	filter := sqlite.ItemFilter{
		ServerID:          h.serverID(),
		UserID:            userID,
		AllowedLibraryIDs: allowed,
		MaxParentalRating: maxRating,
		BlockUnratedItems: blockUnrated,
		BlockedTags:       blockedTags,
		AllowedTags:       allowedTags,
		Recursive:         true,
		IsFolder:          &isFolder,
		ExcludeItemTypes:  []string{"Playlist", "BoxSet", "Folder", "CollectionFolder"},
		Genres:            rule.Genres,
		SortBy:            []string{rule.SortBy},
		SortOrder:         rule.SortOrder,
		Fields:            []string{"Overview", "Genres", "ProviderIds", "DateCreated"},
	}

	mediaTypes, itemTypes, postFilterMedia := classifySmartPlaylistMediaTypes(rule.MediaTypes)
	filter.MediaTypes = mediaTypes
	filter.IncludeItemTypes = itemTypes

	if rule.MinRating > 0 {
		mr := rule.MinRating
		filter.MinCommunityRating = &mr
	}
	if rule.UnplayedOnly {
		t := true
		filter.IsUnplayed = &t
	}
	if rule.FavoritesOnly {
		t := true
		filter.IsFavorite = &t
	}

	needsPostFilter := postFilterMedia || rule.YearFrom > 0 || rule.YearTo > 0 || rule.AddedWithinDays > 0
	q := httpx.ParseQuery(r)
	startIndex := max(0, q.Int("StartIndex", 0))
	reqLimit := q.Int("Limit", rule.Limit)
	if reqLimit <= 0 || reqLimit > rule.Limit {
		reqLimit = rule.Limit
	}

	overRuleLimit := false
	if needsPostFilter {
		filter.StartIndex = 0
		filter.Limit = smartPlaylistPostFetchCap
	} else if startIndex >= rule.Limit {
		overRuleLimit = true
		filter.StartIndex = 0
		filter.Limit = 1
	} else {
		filter.StartIndex = startIndex
		filter.Limit = min(reqLimit, rule.Limit-startIndex)
	}

	items, total, err := h.repo.QueryItems(r.Context(), filter)
	if err != nil {
		slog.Error("failed to evaluate smart playlist", "playlist_id", targetID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	if needsPostFilter {
		var cutoff time.Time
		if rule.AddedWithinDays > 0 {
			cutoff = time.Now().UTC().AddDate(0, 0, -rule.AddedWithinDays)
		}
		filtered := make([]dto.BaseItemDto, 0, min(len(items), rule.Limit))
		for _, item := range items {
			if postFilterMedia && !itemMatchesMediaTypes(item, rule.MediaTypes) {
				continue
			}
			if rule.YearFrom > 0 {
				if item.ProductionYear == nil || *item.ProductionYear < rule.YearFrom {
					continue
				}
			}
			if rule.YearTo > 0 {
				if item.ProductionYear == nil || *item.ProductionYear > rule.YearTo {
					continue
				}
			}
			if rule.AddedWithinDays > 0 {
				if item.DateCreated == nil || item.DateCreated.Before(cutoff) {
					continue
				}
			}
			filtered = append(filtered, item)
			if len(filtered) >= rule.Limit {
				break
			}
		}
		total = len(filtered)
		if startIndex >= total {
			items = []dto.BaseItemDto{}
		} else {
			end := min(total, startIndex+reqLimit)
			items = filtered[startIndex:end]
		}
	} else {
		if total > rule.Limit {
			total = rule.Limit
		}
		if overRuleLimit {
			items = []dto.BaseItemDto{}
		}
	}

	h.hydratePhotoEXIFSlice(r.Context(), items)
	if h.isNonAdminCaller(r) {
		dto.SanitizeItemPathsSlice(items)
	}

	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func applyPhotoEXIFFromProviderIDs(item *dto.BaseItemDto, providerIDs map[string]string) {
	if item == nil || len(providerIDs) == 0 {
		return
	}
	if raw, ok := providerIDs["exif_orientation"]; ok && raw != "" {
		if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v >= 1 && v <= 8 {
			item.Orientation = v
		}
	}
	if rawLat, okLat := providerIDs["exif_lat"]; okLat && rawLat != "" {
		if lat, err := strconv.ParseFloat(strings.TrimSpace(rawLat), 64); err == nil && lat >= -90 && lat <= 90 {
			item.Latitude = &lat
		}
	}
	if rawLon, okLon := providerIDs["exif_lon"]; okLon && rawLon != "" {
		if lon, err := strconv.ParseFloat(strings.TrimSpace(rawLon), 64); err == nil && lon >= -180 && lon <= 180 {
			item.Longitude = &lon
		}
	}
}

func (h *Handler) hydratePhotoEXIF(ctx context.Context, item *dto.BaseItemDto) {
	if item == nil || !strings.EqualFold(item.Type, "Photo") {
		return
	}
	if len(item.ProviderIds) > 0 {
		applyPhotoEXIFFromProviderIDs(item, item.ProviderIds)
		if item.Orientation > 0 || item.Latitude != nil || item.Longitude != nil {
			return
		}
	}
	if h.repo == nil || item.Id == "" {
		return
	}
	rec, err := h.repo.GetItemRecordByID(ctx, item.Id)
	if err != nil || rec == nil || len(rec.Extra.ProviderIDs) == 0 {
		return
	}
	applyPhotoEXIFFromProviderIDs(item, rec.Extra.ProviderIDs)
}

func (h *Handler) hydratePhotoEXIFSlice(ctx context.Context, items []dto.BaseItemDto) {
	for i := range items {
		h.hydratePhotoEXIF(ctx, &items[i])
	}
}
