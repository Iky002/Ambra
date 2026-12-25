package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/playback"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/core/watcher"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const maxItemCountsScan = 10000

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

type Handler struct {
	repo     *sqlite.LibraryRepo
	userRepo *sqlite.UserRepo
	store    *sqlite.Store
	scanner  *scanner.Scanner
	watcher  *watcher.Watcher
	bus      *eventbus.Bus
	cfg      *config.Config
	auth     AuthFuncs
}

func New(repo *sqlite.LibraryRepo, sc *scanner.Scanner, cfg *config.Config) *Handler {
	return &Handler{
		repo:    repo,
		scanner: sc,
		cfg:     cfg,
	}
}

// SetUserRepo attaches a UserRepo for per-user library access control (Policy.EnableAllFolders / EnabledFolders).
func (h *Handler) SetUserRepo(userRepo *sqlite.UserRepo) {
	h.userRepo = userRepo
}

// SetStore attaches a sqlite.Store for direct user_item_data timestamp updates (e.g. DatePlayed).
func (h *Handler) SetStore(s *sqlite.Store) {
	h.store = s
}

// SetWatcher attaches a filesystem Watcher so library creation/deletion dynamically updates watches.
func (h *Handler) SetWatcher(w *watcher.Watcher) {
	h.watcher = w
}

// SetEventBus attaches an EventBus so manual played/favorite mutations publish EventUserDataChanged.
func (h *Handler) SetEventBus(bus *eventbus.Bus) {
	h.bus = bus
}

func (h *Handler) publishUserDataChanged(ctx context.Context, userID, itemID string, ud *dto.UserItemDataDto, changeReason string) {
	if h.bus == nil || ud == nil {
		return
	}
	uid := guid.Normalize(userID)
	iid := guid.Normalize(itemID)
	if uid == "" || iid == "" {
		return
	}
	h.bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       uid,
			ChangeReason: changeReason,
			UserDataList: []session.UserDataChangedEntry{
				{
					ItemId:                iid,
					PlaybackPositionTicks: ud.PlaybackPositionTicks,
					PlayCount:             ud.PlayCount,
					IsFavorite:            ud.IsFavorite,
					Played:                ud.Played,
					LastPlayedDate:        ud.LastPlayedDate,
				},
			},
		},
	})
}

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

	handleAuth := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, wrapAuth(fn))
	}
	handleAdmin := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, wrapAdmin(fn))
	}

	// Views & Items
	handleAuth("GET /Users/{UserId}/Views", h.handleUserViews)
	handleAuth("GET /Users/{UserId}/Items", h.handleQueryItems)
	handleAuth("GET /Items", h.handleQueryItems)
	handleAuth("GET /Users/{UserId}/Items/Latest", h.handleLatestItems)
	handleAuth("GET /Users/{UserId}/Items/Resume", h.handleResumeItems)
	handleAuth("GET /Users/{UserId}/Items/{Id}", h.handleGetItem)
	handleAuth("GET /Items/{Id}", h.handleGetItem)
	handleAuth("GET /Items/Counts", h.handleItemCounts)

	// TV Shows
	handleAuth("GET /Shows/{Id}/Seasons", h.handleShowSeasons)
	handleAuth("GET /Shows/{Id}/Episodes", h.handleShowEpisodes)
	handleAuth("GET /Shows/NextUp", h.handleNextUp)

	// Search & Taxonomies
	handleAuth("GET /Search/Hints", h.handleSearchHints)
	handleAuth("GET /Genres", h.handleTaxonomies("genre"))
	handleAuth("GET /Studios", h.handleTaxonomies("studio"))
	handleAuth("GET /Persons", h.handleTaxonomies("person"))
	handleAuth("GET /Years", h.handleTaxonomies("year"))

	// UserData
	handleAuth("POST /Users/{UserId}/PlayedItems/{Id}", h.handleMarkPlayed)
	handleAuth("DELETE /Users/{UserId}/PlayedItems/{Id}", h.handleMarkUnplayed)
	handleAuth("POST /Users/{UserId}/FavoriteItems/{Id}", h.handleMarkFavorite)
	handleAuth("DELETE /Users/{UserId}/FavoriteItems/{Id}", h.handleUnmarkFavorite)

	// VirtualFolders & Library Refresh
	handleAuth("GET /Library/VirtualFolders", h.handleListVirtualFolders)
	handleAdmin("POST /Library/VirtualFolders", h.handleCreateVirtualFolder)
	handleAdmin("DELETE /Library/VirtualFolders", h.handleDeleteVirtualFolder)
	handleAdmin("POST /Library/Refresh", h.handleRefreshLibrary)
	handleAdmin("POST /Library/Media/Updated", h.handleMediaUpdated)
	handleAdmin("GET /api/admin/scanner/progress", h.handleScannerProgress)
	handleAdmin("POST /api/admin/scanner/pause", h.handleScannerPause)
	handleAdmin("POST /api/admin/scanner/resume", h.handleScannerResume)
	handleAdmin("POST /api/admin/scanner/cancel", h.handleScannerCancel)
}

func (h *Handler) serverID() string {
	if h.cfg != nil {
		return h.cfg.Snapshot().ServerID
	}
	return ""
}

func (h *Handler) resolveUserID(r *http.Request, q httpx.Query) string {
	if uid := r.PathValue("UserId"); uid != "" {
		return guid.Normalize(uid)
	}
	if uid := q.Get("UserId"); uid != "" {
		return guid.Normalize(uid)
	}
	if h.auth.UserIDFromCtx != nil {
		return guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}
	return ""
}

// allowedLibrariesForRequest always evaluates library permissions against the authenticated
// caller from context (preventing spoofed UserId query/path bypasses). Only when no caller
// is in context (e.g. unit tests without auth middleware) does it fall back to fallbackUserID.
func (h *Handler) allowedLibrariesForRequest(r *http.Request, fallbackUserID string) []string {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() {
			return nil
		}
		if h.userRepo != nil {
			return h.allowedLibrariesForUser(r.Context(), guid.Normalize(ac.UserID()))
		}
		if ac.User != nil {
			if h.repo != nil {
				return h.repo.AllowedLibraryIDsForPolicy(r.Context(), ac.User.Policy)
			}
			if !ac.User.Policy.EnableAllFolders {
				allowed := make([]string, 0, len(ac.User.Policy.EnabledFolders))
				for _, fid := range ac.User.Policy.EnabledFolders {
					if norm := guid.Normalize(fid); norm != "" {
						allowed = append(allowed, norm)
					}
				}
				return allowed
			}
		}
		return nil
	}
	uid := ""
	if h.auth.UserIDFromCtx != nil {
		uid = guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}
	if uid == "" {
		uid = guid.Normalize(fallbackUserID)
	}
	return h.allowedLibrariesForUser(r.Context(), uid)
}

// allowedLibrariesForUser returns nil if the user has unrestricted access to all libraries,
// or a non-nil slice of normalized library IDs (possibly empty) if restricted.
func (h *Handler) allowedLibrariesForUser(ctx context.Context, userID string) []string {
	if h.userRepo == nil || userID == "" {
		return nil
	}
	u, err := h.userRepo.GetUserByID(ctx, userID)
	if err != nil || u == nil {
		return []string{}
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return nil
	}
	pol := u.Policy
	pol.IsAdministrator = false
	if h.repo != nil {
		return h.repo.AllowedLibraryIDsForPolicy(ctx, pol)
	}
	if pol.EnableAllFolders {
		return nil
	}
	allowed := make([]string, 0, len(pol.EnabledFolders))
	for _, fid := range pol.EnabledFolders {
		if norm := guid.Normalize(fid); norm != "" {
			allowed = append(allowed, norm)
		}
	}
	return allowed
}

func isLibraryAllowed(libID string, allowed []string) bool {
	if allowed == nil {
		return true
	}
	norm := guid.Normalize(libID)
	for _, id := range allowed {
		if id == norm {
			return true
		}
	}
	return false
}

// userParentalPolicyForRequest resolves parental control restrictions (MaxParentalRating, BlockedTags)
// for the authenticated caller, exempting administrators and API keys.
func (h *Handler) userParentalPolicyForRequest(r *http.Request, fallbackUserID string) (*int, []string) {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
		if ac.IsAPIKey || ac.IsAdmin() {
			return nil, nil
		}
	}
	uid := ""
	if h.auth.UserIDFromCtx != nil {
		uid = guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}
	if uid == "" {
		if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
			uid = guid.Normalize(ac.UserID())
		}
	}
	if uid == "" {
		uid = guid.Normalize(fallbackUserID)
	}
	if h.userRepo == nil || uid == "" {
		return nil, nil
	}
	u, err := h.userRepo.GetUserByID(r.Context(), uid)
	if err != nil || u == nil {
		zero := 0
		return &zero, nil
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return nil, nil
	}
	return u.Policy.MaxParentalRating, u.Policy.BlockedTags
}

func (h *Handler) isNonAdminCaller(r *http.Request) bool {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		return !ac.IsAdmin()
	}
	if h.auth.UserIDFromCtx != nil {
		callerID := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if callerID != "" {
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), callerID); err == nil && u != nil && (u.IsAdmin || u.Policy.IsAdministrator) {
					return false
				}
			}
			return true
		}
	}
	return false
}

func (h *Handler) isPlaylistPublic(ctx context.Context, playlistID string) bool {
	normID := guid.Normalize(playlistID)
	if normID == "" {
		return false
	}
	key := "item_visibility_" + normID
	var raw string
	if h.userRepo != nil {
		if val, err := h.userRepo.GetServerConfig(ctx, key); err == nil && val != "" {
			raw = val
		}
	}
	if raw == "" && h.store != nil {
		if err := h.store.Reader.QueryRowContext(ctx, `SELECT value_json FROM server_config WHERE key = ?`, key).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false
			}
			return false
		}
	}
	if raw == "" {
		return false
	}
	var vis struct {
		IsPublic bool `json:"IsPublic"`
	}
	if err := json.Unmarshal([]byte(raw), &vis); err != nil {
		return false
	}
	return vis.IsPublic
}

func (h *Handler) hydratePlaylistVisibility(ctx context.Context, item *dto.BaseItemDto) {
	if item == nil || !strings.EqualFold(item.Type, "Playlist") {
		return
	}
	pub := h.isPlaylistPublic(ctx, item.Id)
	item.IsPublic = &pub
}

func (h *Handler) hydratePlaylistVisibilitySlice(ctx context.Context, items []dto.BaseItemDto) {
	if len(items) == 0 {
		return
	}
	var idxs []int
	var ids []string
	for i := range items {
		if strings.EqualFold(items[i].Type, "Playlist") {
			idxs = append(idxs, i)
			if items[i].Id != "" {
				ids = append(ids, items[i].Id)
			}
		}
	}
	if len(idxs) == 0 {
		return
	}
	if h.repo != nil && len(ids) > 0 {
		if visMap, err := h.repo.GetPlaylistVisibilityBatch(ctx, ids); err == nil {
			for _, idx := range idxs {
				pub := visMap[guid.Normalize(items[idx].Id)]
				items[idx].IsPublic = &pub
			}
			return
		}
	}
	for _, idx := range idxs {
		h.hydratePlaylistVisibility(ctx, &items[idx])
	}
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
	if item.ProviderIds != nil {
		applyPhotoEXIFFromProviderIDs(item, item.ProviderIds)
		return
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
	if len(items) == 0 {
		return
	}
	var needIdxs []int
	var needIDs []string
	for i := range items {
		if !strings.EqualFold(items[i].Type, "Photo") {
			continue
		}
		if items[i].ProviderIds != nil {
			applyPhotoEXIFFromProviderIDs(&items[i], items[i].ProviderIds)
			continue
		}
		if items[i].Id != "" {
			needIdxs = append(needIdxs, i)
			needIDs = append(needIDs, items[i].Id)
		}
	}
	if len(needIdxs) == 0 || h.repo == nil {
		return
	}
	extraMap, err := h.repo.GetItemExtraJSONBatch(ctx, needIDs)
	if err != nil {
		for _, idx := range needIdxs {
			h.hydratePhotoEXIF(ctx, &items[idx])
		}
		return
	}
	for _, idx := range needIdxs {
		raw, ok := extraMap[guid.Normalize(items[idx].Id)]
		if !ok || raw == "" {
			continue
		}
		var extra sqlite.ItemExtra
		if json.Unmarshal([]byte(raw), &extra) == nil && len(extra.ProviderIDs) > 0 {
			applyPhotoEXIFFromProviderIDs(&items[idx], extra.ProviderIDs)
		}
	}
}

func (h *Handler) canViewPlaylist(r *http.Request, playlistID, parentID string) bool {
	ownerID := guid.Normalize(parentID)
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() {
			return true
		}
		if ownerID == "" || h.isPlaylistPublic(r.Context(), playlistID) {
			return true
		}
		callerID := guid.Normalize(ac.UserID())
		return callerID != "" && callerID == ownerID
	}
	if h.auth.UserIDFromCtx != nil {
		callerID := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if callerID != "" {
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), callerID); err == nil && u != nil && (u.IsAdmin || u.Policy.IsAdministrator) {
					return true
				}
			}
			if ownerID == "" || h.isPlaylistPublic(r.Context(), playlistID) {
				return true
			}
			return callerID == ownerID
		}
	}
	// Unit tests without auth context
	return true
}

func queryIncludesPlaylists(includeTypes, excludeTypes []string) bool {
	for _, ex := range excludeTypes {
		if strings.EqualFold(strings.TrimSpace(ex), "Playlist") {
			return false
		}
	}
	if len(includeTypes) == 0 {
		return true
	}
	for _, inc := range includeTypes {
		if strings.EqualFold(strings.TrimSpace(inc), "Playlist") {
			return true
		}
	}
	return false
}

func appendPlaylistsLibrary(allowed []string) []string {
	if allowed == nil {
		return nil
	}
	out := make([]string, len(allowed), len(allowed)+1)
	copy(out, allowed)
	for _, id := range out {
		if id == "playlists" {
			return out
		}
	}
	return append(out, "playlists")
}

func (h *Handler) hiddenPrivatePlaylistIDs(r *http.Request) []string {
	if !h.isNonAdminCaller(r) {
		return nil
	}
	store := h.store
	if store == nil && h.userRepo != nil {
		store = h.userRepo.Store()
	}
	if store == nil {
		return nil
	}
	rows, err := store.Reader.QueryContext(r.Context(), `SELECT id, COALESCE(parent_id, '') FROM items WHERE LOWER(type) = 'playlist'`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var hidden []string
	for rows.Next() {
		var id, parentID string
		if err := rows.Scan(&id, &parentID); err != nil {
			continue
		}
		if !h.canViewPlaylist(r, id, parentID) {
			hidden = append(hidden, id)
		}
	}
	return hidden
}

func (h *Handler) sanitizeItemPathsForCaller(r *http.Request, item *dto.BaseItemDto) {
	if h.isNonAdminCaller(r) {
		dto.SanitizeItemPaths(item)
	}
}

func (h *Handler) sanitizeItemsPathsForCaller(r *http.Request, items []dto.BaseItemDto) {
	if h.isNonAdminCaller(r) {
		dto.SanitizeItemPathsSlice(items)
	}
}

func (h *Handler) userConfigForRequest(r *http.Request, userID string) dto.UserConfiguration {
	normUID := guid.Normalize(userID)
	if h.userRepo != nil && normUID != "" {
		if u, err := h.userRepo.GetUserByID(r.Context(), normUID); err == nil && u != nil {
			return u.Config
		}
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.User != nil {
		if normUID == "" || guid.Normalize(ac.User.ID) == normUID {
			return ac.User.Config
		}
	}
	return dto.UserConfiguration{}
}

func (h *Handler) handleUserViews(w http.ResponseWriter, r *http.Request) {
	if !h.canAccessUserData(r, r.PathValue("UserId")) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	q := httpx.ParseQuery(r)
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	pol := h.userExtendedPolicyForRequest(r, userID)
	userCfg := h.userConfigForRequest(r, userID)

	includeHidden := false
	if b := q.Bool("IncludeHidden"); b != nil {
		includeHidden = *b
	}
	var excludedViews map[string]bool
	if !includeHidden && len(userCfg.MyMediaExcludes) > 0 {
		excludedViews = make(map[string]bool, len(userCfg.MyMediaExcludes))
		for _, id := range userCfg.MyMediaExcludes {
			if norm := guid.Normalize(id); norm != "" {
				excludedViews[norm] = true
			}
		}
	}

	libs, err := h.repo.ListLibraries(r.Context())
	if err != nil {
		slog.Error("failed to list libraries", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to list libraries")
		return
	}
	items := make([]dto.BaseItemDto, 0, len(libs))
	for _, lib := range libs {
		if !isLibraryAllowed(lib.ID, allowed) {
			continue
		}
		if !userPol.IsAdministrator && strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") && !userPol.EnableLiveTvAccess {
			continue
		}
		if excludedViews != nil && excludedViews[guid.Normalize(lib.ID)] {
			continue
		}
		items = append(items, h.libraryToViewDto(r.Context(), lib, pol))
	}
	if len(userCfg.OrderedViews) > 0 && len(items) > 1 {
		orderRank := make(map[string]int, len(userCfg.OrderedViews))
		for idx, id := range userCfg.OrderedViews {
			if norm := guid.Normalize(id); norm != "" {
				if _, exists := orderRank[norm]; !exists {
					orderRank[norm] = idx
				}
			}
		}
		if len(orderRank) > 0 {
			sort.SliceStable(items, func(i, j int) bool {
				ri, oki := orderRank[guid.Normalize(items[i].Id)]
				rj, okj := orderRank[guid.Normalize(items[j].Id)]
				if oki && okj {
					return ri < rj
				}
				return oki && !okj
			})
		}
	}
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: len(items),
	})
}

func (h *Handler) libraryToViewDto(ctx context.Context, lib sqlite.LibraryRecord, pol extendedParentalPolicy) dto.BaseItemDto {
	imageTags := map[string]string{}
	if img, err := h.repo.GetImageByItemAndType(ctx, lib.ID, "Primary", 0); err == nil && img != nil && img.Tag != "" {
		imageTags["Primary"] = img.Tag
	}
	if imageTags["Primary"] == "" {
		if children, _, err := h.repo.QueryItems(ctx, sqlite.ItemFilter{
			LibraryID:         lib.ID,
			MaxParentalRating: pol.maxRating,
			BlockUnratedItems: pol.blockUnratedItems,
			BlockedTags:       pol.blockedTags,
			AllowedTags:       pol.allowedTags,
			IncludeItemTypes:  []string{"Movie", "Series", "MusicAlbum", "Video"},
			Recursive:         true,
			Limit:             24,
		}); err == nil {
			for _, it := range children {
				if len(it.BackdropImageTags) > 0 && it.BackdropImageTags[0] != "" {
					imageTags["Primary"] = it.BackdropImageTags[0]
					break
				}
			}
			if imageTags["Primary"] == "" {
				for _, it := range children {
					if tag := it.ImageTags["Primary"]; tag != "" {
						imageTags["Primary"] = tag
						break
					}
				}
			}
		}
	}
	return dto.BaseItemDto{
		Id:                lib.ID,
		Name:              lib.Name,
		ServerId:          h.serverID(),
		Type:              "CollectionFolder",
		CollectionType:    lib.CollectionType,
		IsFolder:          true,
		ImageTags:         imageTags,
		BackdropImageTags: []string{},
	}
}

func (h *Handler) handleQueryItems(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	targetUID := r.PathValue("UserId")
	if targetUID == "" {
		targetUID = q.Get("UserId")
	}
	if targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	userID := h.resolveUserID(r, q)

	rec := false
	if b := q.Bool("Recursive"); b != nil {
		rec = *b
	}
	groupIntoCollections := false
	if b := q.Bool("GroupItemsIntoCollections"); b != nil {
		groupIntoCollections = *b
	}

	var years []int
	for _, ys := range q.List("Years") {
		if y, err := strconv.Atoi(ys); err == nil {
			years = append(years, y)
		}
	}

	isPlayed := q.Bool("IsPlayed")
	isUnplayed := q.Bool("IsUnplayed")
	isFav := q.Bool("IsFavorite")
	isLiked := q.Bool("IsLiked")
	isResumable := q.Bool("IsResumable")
	isFolder := q.Bool("IsFolder")
	for _, flt := range q.List("Filters") {
		t := true
		f := false
		switch strings.ToLower(strings.TrimSpace(flt)) {
		case "isplayed":
			isPlayed = &t
		case "isunplayed":
			isUnplayed = &t
		case "isfavorite":
			isFav = &t
		case "likes", "islikes", "isliked":
			isLiked = &t
		case "dislikes", "isdislikes", "isdisliked":
			isLiked = &f
		case "isresumable":
			isResumable = &t
		case "isfolder":
			isFolder = &t
		case "isnotfolder":
			isFolder = &f
		}
	}

	var minCommunityRating *float64
	if rawMin := strings.TrimSpace(q.Get("MinCommunityRating")); rawMin != "" {
		if v, err := strconv.ParseFloat(rawMin, 64); err == nil {
			minCommunityRating = &v
		}
	}

	minDateLastSaved := parseQueryTimestamp(q.Get("MinDateLastSaved"))
	if forUser := parseQueryTimestamp(q.Get("MinDateLastSavedForUser")); forUser != nil {
		if minDateLastSaved == nil || *forUser > *minDateLastSaved {
			minDateLastSaved = forUser
		}
	}

	splitMulti := func(vals []string) []string {
		if len(vals) == 0 {
			return nil
		}
		var out []string
		for _, v := range vals {
			for _, part := range strings.Split(v, "|") {
				if p := strings.TrimSpace(part); p != "" {
					out = append(out, p)
				}
			}
		}
		return out
	}

	userPol := h.userPolicyForRequest(r, userID)
	isHDR, videoRanges, videoCodecs := parseVideoRangeAndHDRQuery(q, splitMulti)
	includeTypes := q.List("IncludeItemTypes")
	excludeTypes := q.List("ExcludeItemTypes")
	allowedLibs := h.allowedLibrariesForRequest(r, userID)
	excludeItemIDs := splitMulti(q.List("ExcludeItemIds"))
	mayReturnPlaylists := queryIncludesPlaylists(includeTypes, excludeTypes)
	if mayReturnPlaylists && allowedLibs != nil {
		allowedLibs = appendPlaylistsLibrary(allowedLibs)
	}
	viewerUID, viewerIsAdmin := h.playlistViewerForRequest(r)

	var maxRating *int
	var blockUnrated, blockedTags, allowedTags []string
	if !userPol.IsAdministrator {
		maxRating = userPol.MaxParentalRating
		blockUnrated = userPol.BlockUnratedItems
		blockedTags = userPol.BlockedTags
		allowedTags = userPol.AllowedTags
	}

	reqStart := max(0, q.Int("StartIndex", 0))
	reqLimit := clampQueryLimit(q.Int("Limit", 0), 0, maxQueryItemsLimit)

	containers := append(splitMulti(q.List("Containers")), splitMulti(q.List("Container"))...)
	audioCodecs := append(splitMulti(q.List("AudioCodecs")), splitMulti(q.List("AudioCodec"))...)
	subtitleCodecs := append(splitMulti(q.List("SubtitleCodecs")), splitMulti(q.List("SubtitleCodec"))...)

	filter := sqlite.ItemFilter{
		ServerID:                  h.serverID(),
		UserID:                    userID,
		PlaylistViewerUserID:      viewerUID,
		PlaylistViewerIsAdmin:     viewerIsAdmin,
		PlaylistPublicOnly:        !viewerIsAdmin && viewerUID == "",
		ParentID:                  q.Get("ParentId"),
		AllowedLibraryIDs:         allowedLibs,
		MaxParentalRating:         maxRating,
		BlockUnratedItems:         blockUnrated,
		BlockedTags:               blockedTags,
		AllowedTags:               allowedTags,
		Recursive:                 rec,
		GroupItemsIntoCollections: groupIntoCollections,
		IncludeItemTypes:          includeTypes,
		ExcludeItemTypes:          excludeTypes,
		MediaTypes:                splitMulti(q.List("MediaTypes")),
		Containers:                containers,
		IDs:                       splitMulti(q.List("Ids")),
		ExcludeItemIDs:            excludeItemIDs,
		Genres:                    splitMulti(q.List("Genres")),
		GenreIDs:                  splitMulti(q.List("GenreIds")),
		Studios:                   splitMulti(q.List("Studios")),
		StudioIDs:                 splitMulti(q.List("StudioIds")),
		Tags:                      splitMulti(q.List("Tags")),
		ExcludeTags:               splitMulti(q.List("ExcludeTags")),
		OfficialRatings:           splitMulti(q.List("OfficialRatings")),
		VideoCodecs:               videoCodecs,
		AudioCodecs:               audioCodecs,
		SubtitleCodecs:            subtitleCodecs,
		VideoRanges:               videoRanges,
		MinCommunityRating:        minCommunityRating,
		MinDateLastSaved:          minDateLastSaved,
		PersonIDs:                 q.List("PersonIds"),
		Persons:                   q.List("Person"),
		Years:                     years,
		IsFolder:                  isFolder,
		IsHD:                      q.Bool("IsHD"),
		Is4K:                      q.Bool("Is4K"),
		IsHDR:                     isHDR,
		HasSubtitles:              q.Bool("HasSubtitles"),
		IsPlayed:                  isPlayed,
		IsUnplayed:                isUnplayed,
		IsFavorite:                isFav,
		IsLiked:                   isLiked,
		IsResumable:               isResumable,
		SearchTerm:                q.Get("SearchTerm"),
		NameStartsWith:            q.Get("NameStartsWith"),
		NameStartsWithOrGreater:   q.Get("NameStartsWithOrGreater"),
		NameLessThan:              q.Get("NameLessThan"),
		SortBy:                    q.List("SortBy"),
		SortOrder:                 q.Get("SortOrder"),
		StartIndex:                reqStart,
		Limit:                     reqLimit,
		Fields:                    q.List("Fields"),
		EnableTotalRecordCount:    q.Bool("EnableTotalRecordCount"),
	}

	items, total, err := h.repo.QueryItems(r.Context(), filter)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	h.hydratePlaylistVisibilitySlice(r.Context(), items)
	h.hydratePhotoEXIFSlice(r.Context(), items)
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleLatestItems(w http.ResponseWriter, r *http.Request) {
	if !h.canAccessUserData(r, r.PathValue("UserId")) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	q := httpx.ParseQuery(r)
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	userCfg := h.userConfigForRequest(r, userID)
	parentID := strings.TrimSpace(q.Get("ParentId"))

	if parentID == "" && len(userCfg.LatestItemsExcludes) > 0 {
		excludeSet := make(map[string]bool, len(userCfg.LatestItemsExcludes))
		for _, id := range userCfg.LatestItemsExcludes {
			if norm := guid.Normalize(id); norm != "" {
				excludeSet[norm] = true
			}
		}
		if len(excludeSet) > 0 {
			if allowed == nil {
				libs, lErr := h.repo.ListLibraries(r.Context())
				if lErr != nil {
					slog.Error("internal error in library handler", "error", lErr)
					httpx.Error(w, http.StatusInternalServerError, "internal server error")
					return
				}
				filtered := make([]string, 0, len(libs))
				for _, lib := range libs {
					norm := guid.Normalize(lib.ID)
					if norm != "" && !excludeSet[norm] {
						filtered = append(filtered, norm)
					}
				}
				allowed = filtered
			} else {
				filtered := make([]string, 0, len(allowed))
				for _, id := range allowed {
					norm := guid.Normalize(id)
					if norm != "" && !excludeSet[norm] {
						filtered = append(filtered, norm)
					}
				}
				allowed = filtered
			}
		}
	}

	hidePlayed := userCfg.HidePlayedInLatest
	if isPlayedParam := q.Bool("IsPlayed"); isPlayedParam != nil {
		hidePlayed = !*isPlayedParam
	}

	reqLimit := clampQueryLimit(q.Int("Limit", 16), 16, maxQueryItemsLimit)
	items, err := h.repo.GetLatestItemsWithOptions(
		r.Context(),
		h.serverID(),
		userID,
		parentID,
		q.List("IncludeItemTypes"),
		reqLimit,
		q.List("Fields"),
		allowed,
		userPol,
		hidePlayed,
	)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	// Emby /Items/Latest returns a bare JSON array
	h.hydratePlaylistVisibilitySlice(r.Context(), items)
	h.hydratePhotoEXIFSlice(r.Context(), items)
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, items)
}

func (h *Handler) handleResumeItems(w http.ResponseWriter, r *http.Request) {
	if !h.canAccessUserData(r, r.PathValue("UserId")) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	q := httpx.ParseQuery(r)
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	reqStart := max(0, q.Int("StartIndex", 0))
	reqLimit := clampQueryLimit(q.Int("Limit", 20), 20, maxQueryItemsLimit)
	mediaTypes := parsePipeOrCommaList(q.List("MediaTypes"))

	queryStart := reqStart
	queryLimit := reqLimit
	if len(mediaTypes) > 0 {
		queryStart = 0
		queryLimit = maxQueryItemsLimit
	}
	items, total, err := h.repo.GetResumeItemsWithUserPolicy(
		r.Context(),
		h.serverID(),
		userID,
		q.Get("ParentId"),
		q.List("IncludeItemTypes"),
		queryStart,
		queryLimit,
		q.List("Fields"),
		allowed,
		userPol,
	)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if len(mediaTypes) > 0 {
		filtered := filterItemsByMediaTypes(items, mediaTypes)
		total = len(filtered)
		if reqStart >= len(filtered) {
			items = []dto.BaseItemDto{}
		} else {
			end := min(len(filtered), reqStart+reqLimit)
			items = filtered[reqStart:end]
		}
	}
	h.hydratePlaylistVisibilitySlice(r.Context(), items)
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleGetItem(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	targetUID := r.PathValue("UserId")
	if targetUID == "" {
		targetUID = q.Get("UserId")
	}
	if targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	userID := h.resolveUserID(r, q)
	itemID := r.PathValue("Id")
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	pol := h.userExtendedPolicyForRequest(r, userID)
	item, err := h.repo.GetItemByID(r.Context(), h.serverID(), userID, itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		if lib, libErr := h.repo.GetLibrary(r.Context(), itemID); libErr == nil && lib != nil {
			if !isLibraryAllowed(lib.ID, allowed) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
			if !userPol.IsAdministrator && strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") && !userPol.EnableLiveTvAccess {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
			httpx.JSON(w, http.StatusOK, h.libraryToViewDto(r.Context(), *lib, pol))
			return
		}
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	rec, recErr := h.repo.GetItemRecordByID(r.Context(), itemID)
	if recErr != nil && !errors.Is(recErr, sqlite.ErrNotFound) {
		slog.Error("failed to load item record", "item_id", itemID, "error", recErr)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}
	if recErr == nil && rec != nil {
		if strings.EqualFold(rec.Type, "Playlist") {
			if !h.canViewPlaylist(r, rec.ID, rec.ParentID) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
		} else if allowed != nil && rec.LibraryID != "" && rec.LibraryID != "collections" && !isLibraryAllowed(rec.LibraryID, allowed) {
			httpx.Error(w, http.StatusForbidden, "access denied")
			return
		}
		if !userPol.IsAdministrator {
			if blocked, blockErr := h.repo.IsItemBlockedByPolicy(r.Context(), rec, userPol); blockErr != nil {
				slog.Error("failed to check parental policy", "item_id", rec.ID, "error", blockErr)
				httpx.Error(w, http.StatusInternalServerError, "failed to verify item access")
				return
			} else if blocked {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
		}
	}
	if item != nil && len(item.MediaSources) > 0 {
		var userCfg *dto.UserConfiguration
		var userData *sqlite.UserItemDataRecord
		if h.userRepo != nil && userID != "" {
			if u, uErr := h.userRepo.GetUserByID(r.Context(), userID); uErr == nil && u != nil {
				cfgCopy := u.Config
				userCfg = &cfgCopy
			}
			if ud, udErr := h.userRepo.GetUserItemData(r.Context(), userID, item.Id); udErr == nil && ud != nil {
				userData = ud
			}
		}
		serverDefaultLang := ""
		if h.cfg != nil {
			serverDefaultLang = h.cfg.Snapshot().TMDBLanguage
		}
		for i := range item.MediaSources {
			playback.ApplyTrackSelection(&item.MediaSources[i], userCfg, userData, serverDefaultLang)
		}
	}
	h.hydratePlaylistVisibility(r.Context(), item)
	h.hydratePhotoEXIF(r.Context(), item)
	h.sanitizeItemPathsForCaller(r, item)
	httpx.JSON(w, http.StatusOK, item)
}

func (h *Handler) handleItemCounts(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	viewerUID, viewerIsAdmin := h.playlistViewerForRequest(r)
	isFav := q.Bool("IsFavorite")
	isLiked := q.Bool("IsLiked")

	if isFav == nil && isLiked == nil {
		counts, err := h.repo.GetItemCountsForUser(r.Context(), viewerUID, viewerIsAdmin, allowed, userPol)
		if err != nil {
			slog.Error("internal error in library handler", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		httpx.JSON(w, http.StatusOK, counts)
		return
	}

	var maxRating *int
	var blockUnrated, blockedTags, allowedTags []string
	if !userPol.IsAdministrator {
		maxRating = userPol.MaxParentalRating
		blockUnrated = userPol.BlockUnratedItems
		blockedTags = userPol.BlockedTags
		allowedTags = userPol.AllowedTags
	}

	disableTotal := false
	items, _, err := h.repo.QueryItems(r.Context(), sqlite.ItemFilter{
		ServerID:               h.serverID(),
		UserID:                 userID,
		PlaylistViewerUserID:   viewerUID,
		PlaylistViewerIsAdmin:  viewerIsAdmin,
		PlaylistPublicOnly:     !viewerIsAdmin && viewerUID == "",
		AllowedLibraryIDs:      allowed,
		MaxParentalRating:      maxRating,
		BlockUnratedItems:      blockUnrated,
		BlockedTags:            blockedTags,
		AllowedTags:            allowedTags,
		IsFavorite:             isFav,
		IsLiked:                isLiked,
		Recursive:              true,
		Limit:                  maxItemCountsScan,
		EnableTotalRecordCount: &disableTotal,
	})
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	c := &sqlite.ItemCounts{}
	for _, it := range items {
		if it.ExtraType != "" {
			continue
		}
		c.ItemCount++
		switch it.Type {
		case "Movie":
			c.MovieCount++
		case "Series":
			c.SeriesCount++
		case "Episode":
			c.EpisodeCount++
		case "MusicArtist":
			c.ArtistCount++
		case "Audio":
			c.SongCount++
		case "MusicAlbum":
			c.AlbumCount++
		case "MusicVideo":
			c.MusicVideoCount++
		case "BoxSet":
			c.BoxSetCount++
		case "Book":
			c.BookCount++
		case "Trailer":
			c.TrailerCount++
		case "Program":
			c.ProgramCount++
		}
	}
	httpx.JSON(w, http.StatusOK, c)
}

func (h *Handler) handleShowSeasons(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	seriesID := r.PathValue("Id")
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	if allowed != nil || !userPol.IsAdministrator {
		if rec, recErr := h.repo.GetItemRecordByID(r.Context(), seriesID); recErr == nil && rec != nil {
			if allowed != nil && rec.LibraryID != "" && !isLibraryAllowed(rec.LibraryID, allowed) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
			if !userPol.IsAdministrator {
				if blocked, blockErr := h.repo.IsItemBlockedByPolicy(r.Context(), rec, userPol); blockErr != nil {
					slog.Error("failed to check parental policy", "item_id", rec.ID, "error", blockErr)
					httpx.Error(w, http.StatusInternalServerError, "failed to verify item access")
					return
				} else if blocked {
					httpx.Error(w, http.StatusForbidden, "access denied")
					return
				}
			}
		}
	}
	startIndex := max(0, q.Int("StartIndex", 0))
	rawLimit := q.Int("Limit", 0)
	limit := clampQueryLimit(rawLimit, 0, maxQueryItemsLimit)
	isSpecial := q.Bool("IsSpecialSeason")
	fetchStart, fetchLimit := startIndex, limit
	if isSpecial != nil {
		fetchStart, fetchLimit = 0, maxQueryItemsLimit
	}

	var maxRating *int
	var blockUnrated, blockedTags, allowedTags []string
	if !userPol.IsAdministrator {
		maxRating = userPol.MaxParentalRating
		blockUnrated = userPol.BlockUnratedItems
		blockedTags = userPol.BlockedTags
		allowedTags = userPol.AllowedTags
	}

	items, total, err := h.repo.QueryItems(r.Context(), sqlite.ItemFilter{
		ServerID:          h.serverID(),
		UserID:            userID,
		SeriesID:          seriesID,
		AllowedLibraryIDs: allowed,
		MaxParentalRating: maxRating,
		BlockUnratedItems: blockUnrated,
		BlockedTags:       blockedTags,
		AllowedTags:       allowedTags,
		IncludeItemTypes:  []string{"Season"},
		SortBy:            []string{"IndexNumber"},
		SortOrder:         "Ascending",
		StartIndex:        fetchStart,
		Limit:             fetchLimit,
		Fields:            q.List("Fields"),
	})
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if isSpecial != nil {
		filtered := make([]dto.BaseItemDto, 0, len(items))
		for _, it := range items {
			special := it.IndexNumber != nil && *it.IndexNumber == 0
			if special == *isSpecial {
				filtered = append(filtered, it)
			}
		}
		items = filtered
		total = len(items)
		if startIndex > len(items) {
			items = []dto.BaseItemDto{}
		} else if startIndex > 0 {
			items = items[startIndex:]
		}
		if rawLimit > 0 && len(items) > limit {
			items = items[:limit]
		}
	}
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleShowEpisodes(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	seriesID := r.PathValue("Id")
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	if allowed != nil || !userPol.IsAdministrator {
		if rec, recErr := h.repo.GetItemRecordByID(r.Context(), seriesID); recErr == nil && rec != nil {
			if allowed != nil && rec.LibraryID != "" && !isLibraryAllowed(rec.LibraryID, allowed) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
			if !userPol.IsAdministrator {
				if blocked, blockErr := h.repo.IsItemBlockedByPolicy(r.Context(), rec, userPol); blockErr != nil {
					slog.Error("failed to check parental policy", "item_id", rec.ID, "error", blockErr)
					httpx.Error(w, http.StatusInternalServerError, "failed to verify item access")
					return
				} else if blocked {
					httpx.Error(w, http.StatusForbidden, "access denied")
					return
				}
			}
		}
	}

	sortBy := q.List("SortBy")
	if len(sortBy) == 0 {
		sortBy = []string{"IndexNumber"}
	}
	sortOrder := strings.TrimSpace(q.Get("SortOrder"))
	if sortOrder == "" {
		sortOrder = "Ascending"
	}

	var seasonFilter *int
	if rawSeason := strings.TrimSpace(q.Get("Season")); rawSeason != "" {
		if n, convErr := strconv.Atoi(rawSeason); convErr == nil {
			seasonFilter = &n
		}
	}
	adjacentTo := guid.Normalize(q.Get("AdjacentTo"))
	startItemID := guid.Normalize(q.Get("StartItemId"))
	startIndex := max(0, q.Int("StartIndex", 0))
	rawLimit := q.Int("Limit", 0)
	limit := clampQueryLimit(rawLimit, 0, maxQueryItemsLimit)
	needPostFilter := seasonFilter != nil || adjacentTo != "" || startItemID != ""

	fetchStart, fetchLimit := startIndex, limit
	if needPostFilter {
		fetchStart, fetchLimit = 0, maxQueryItemsLimit
	}

	var maxRating *int
	var blockUnrated, blockedTags, allowedTags []string
	if !userPol.IsAdministrator {
		maxRating = userPol.MaxParentalRating
		blockUnrated = userPol.BlockUnratedItems
		blockedTags = userPol.BlockedTags
		allowedTags = userPol.AllowedTags
	}

	items, total, err := h.repo.QueryItems(r.Context(), sqlite.ItemFilter{
		ServerID:          h.serverID(),
		UserID:            userID,
		SeriesID:          seriesID,
		SeasonID:          q.Get("SeasonId"),
		AllowedLibraryIDs: allowed,
		MaxParentalRating: maxRating,
		BlockUnratedItems: blockUnrated,
		BlockedTags:       blockedTags,
		AllowedTags:       allowedTags,
		IncludeItemTypes:  []string{"Episode"},
		SortBy:            sortBy,
		SortOrder:         sortOrder,
		StartIndex:        fetchStart,
		Limit:             fetchLimit,
		Fields:            q.List("Fields"),
	})
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	if needPostFilter {
		if seasonFilter != nil {
			filtered := make([]dto.BaseItemDto, 0, len(items))
			for _, it := range items {
				if it.ParentIndexNumber != nil && *it.ParentIndexNumber == *seasonFilter {
					filtered = append(filtered, it)
				}
			}
			items = filtered
		}
		if adjacentTo != "" {
			idx := -1
			for i, it := range items {
				if guid.Normalize(it.Id) == adjacentTo {
					idx = i
					break
				}
			}
			if idx == -1 {
				items = []dto.BaseItemDto{}
			} else {
				lo := idx - 1
				if lo < 0 {
					lo = 0
				}
				hi := idx + 2
				if hi > len(items) {
					hi = len(items)
				}
				items = items[lo:hi]
			}
		} else if startItemID != "" {
			idx := -1
			for i, it := range items {
				if guid.Normalize(it.Id) == startItemID {
					idx = i
					break
				}
			}
			if idx == -1 {
				items = []dto.BaseItemDto{}
			} else {
				items = items[idx:]
			}
		}
		total = len(items)
		if startIndex > len(items) {
			items = []dto.BaseItemDto{}
		} else if startIndex > 0 {
			items = items[startIndex:]
		}
		if rawLimit > 0 && len(items) > limit {
			items = items[:limit]
		}
	}

	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleNextUp(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	userID := h.resolveUserID(r, q)
	userPol := h.userPolicyForRequest(r, userID)
	reqStart := max(0, q.Int("StartIndex", 0))
	reqLimit := clampQueryLimit(q.Int("Limit", 20), 20, maxQueryItemsLimit)
	allowed := h.allowedLibrariesForRequest(r, userID)
	seriesID := strings.TrimSpace(q.Get("SeriesId"))

	if parentID := guid.Normalize(q.Get("ParentId")); parentID != "" {
		if lib, libErr := h.repo.GetLibrary(r.Context(), parentID); libErr == nil && lib != nil {
			if allowed != nil && !isLibraryAllowed(parentID, allowed) {
				httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{}, TotalRecordCount: 0})
				return
			}
			allowed = []string{parentID}
		} else if rec, recErr := h.repo.GetItemRecordByID(r.Context(), parentID); recErr == nil && rec != nil {
			if allowed != nil && rec.LibraryID != "" && !isLibraryAllowed(rec.LibraryID, allowed) {
				httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{}, TotalRecordCount: 0})
				return
			}
			switch {
			case strings.EqualFold(rec.Type, "Series"):
				if seriesID == "" {
					seriesID = rec.ID
				} else if guid.Normalize(seriesID) != guid.Normalize(rec.ID) {
					httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{}, TotalRecordCount: 0})
					return
				}
			case strings.EqualFold(rec.Type, "Season") && rec.SeriesID != "":
				if seriesID == "" {
					seriesID = rec.SeriesID
				} else if guid.Normalize(seriesID) != guid.Normalize(rec.SeriesID) {
					httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{}, TotalRecordCount: 0})
					return
				}
			case rec.LibraryID != "":
				allowed = []string{rec.LibraryID}
			default:
				httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{}, TotalRecordCount: 0})
				return
			}
		} else {
			httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{}, TotalRecordCount: 0})
			return
		}
	}

	fetchLimit := reqLimit
	if reqStart > 0 {
		fetchLimit = min(reqStart+reqLimit, maxQueryItemsLimit)
	}
	items, total, err := h.repo.GetNextUpEpisodesWithUserPolicy(
		r.Context(),
		h.serverID(),
		userID,
		seriesID,
		fetchLimit,
		q.List("Fields"),
		allowed,
		userPol,
	)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if reqStart > 0 {
		if reqStart >= len(items) {
			items = []dto.BaseItemDto{}
		} else {
			end := min(len(items), reqStart+reqLimit)
			items = items[reqStart:end]
		}
	}
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func parseQueryTimestamp(raw string) *int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.9999999",
		"2006-01-02T15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			v := t.Unix()
			return &v
		}
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 0 {
		return &v
	}
	return nil
}

func parsePipeOrCommaList(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	var out []string
	for _, v := range vals {
		for _, part := range strings.Split(v, "|") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func filterItemsByMediaTypes(items []dto.BaseItemDto, mediaTypes []string) []dto.BaseItemDto {
	if len(mediaTypes) == 0 {
		return items
	}
	allowed := make(map[string]struct{}, len(mediaTypes))
	for _, mt := range mediaTypes {
		if k := strings.ToLower(strings.TrimSpace(mt)); k != "" {
			allowed[k] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return items
	}
	out := make([]dto.BaseItemDto, 0, len(items))
	for _, it := range items {
		mt := strings.ToLower(strings.TrimSpace(itemEffectiveMediaType(it)))
		if _, ok := allowed[mt]; ok {
			out = append(out, it)
		}
	}
	return out
}

func itemEffectiveMediaType(it dto.BaseItemDto) string {
	if mt := strings.TrimSpace(it.MediaType); mt != "" {
		return mt
	}
	switch strings.ToLower(strings.TrimSpace(it.Type)) {
	case "movie", "episode", "video", "musicvideo", "trailer":
		return "Video"
	case "audio", "audiobook":
		return "Audio"
	case "photo":
		return "Photo"
	case "book":
		return "Book"
	default:
		return ""
	}
}

func (h *Handler) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	userID := h.resolveUserID(r, q)
	userPol := h.userPolicyForRequest(r, userID)
	includeTypes := q.List("IncludeItemTypes")
	allowedLibs := h.allowedLibrariesForRequest(r, userID)
	mayReturnPlaylists := queryIncludesPlaylists(includeTypes, nil)
	if allowedLibs != nil && mayReturnPlaylists {
		allowedLibs = appendPlaylistsLibrary(allowedLibs)
	}
	reqLimit := clampQueryLimit(q.Int("Limit", 24), 24, 200)
	viewerUID, viewerIsAdmin := h.playlistViewerForRequest(r)

	var maxRating *int
	var blockUnrated, blockedTags, allowedTags []string
	if !userPol.IsAdministrator {
		maxRating = userPol.MaxParentalRating
		blockUnrated = userPol.BlockUnratedItems
		blockedTags = userPol.BlockedTags
		allowedTags = userPol.AllowedTags
	}

	hints, total, err := h.repo.SearchHints(r.Context(), sqlite.SearchHintFilter{
		UserID:                userID,
		PlaylistViewerUserID:  viewerUID,
		PlaylistViewerIsAdmin: viewerIsAdmin,
		ParentID:              q.Get("ParentId"),
		AllowedLibraryIDs:     allowedLibs,
		MaxParentalRating:     maxRating,
		BlockUnratedItems:     blockUnrated,
		BlockedTags:           blockedTags,
		AllowedTags:           allowedTags,
		SearchTerm:            q.Get("SearchTerm"),
		IncludeItemTypes:      includeTypes,
		Limit:                 reqLimit,
	})
	if err != nil {
		slog.Error("failed to search hints", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to search hints")
		return
	}
	httpx.JSON(w, http.StatusOK, dto.SearchHintResult{
		SearchHints:      hints,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleTaxonomies(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := httpx.ParseQuery(r)
		if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
			httpx.Error(w, http.StatusForbidden, "forbidden")
			return
		}
		userID := h.resolveUserID(r, q)
		allowed := h.allowedLibrariesForRequest(r, userID)
		userPol := h.userPolicyForRequest(r, userID)
		viewerUID, viewerIsAdmin := h.playlistViewerForRequest(r)
		startIndex := max(0, q.Int("StartIndex", 0))
		limit := clampQueryLimit(q.Int("Limit", 200), 200, maxQueryItemsLimit)

		items, total, err := h.repo.QueryTaxonomiesForUser(r.Context(), sqlite.TaxonomyQuery{
			ServerID:          h.serverID(),
			Kind:              kind,
			ParentID:          q.Get("ParentId"),
			SearchTerm:        strings.TrimSpace(q.Get("SearchTerm")),
			NameStartsWith:    strings.TrimSpace(q.Get("NameStartsWith")),
			SortBy:            q.List("SortBy"),
			SortOrder:         strings.TrimSpace(q.Get("SortOrder")),
			StartIndex:        startIndex,
			Limit:             limit,
			AllowedLibraryIDs: allowed,
			Policy:            userPol,
			ViewerUserID:      viewerUID,
			ViewerIsAdmin:     viewerIsAdmin,
		})
		if err != nil {
			slog.Error("internal error in library handler", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
			Items:            items,
			TotalRecordCount: total,
		})
	}
}

func (h *Handler) canAccessUserData(r *http.Request, targetUserID string) bool {
	targetID := guid.Normalize(targetUserID)
	if targetID == "" {
		return true
	}
	return h.canModifyUser(r, targetID)
}

func (h *Handler) canModifyUser(r *http.Request, targetUserID string) bool {
	targetID := guid.Normalize(targetUserID)
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		return ac.IsAdmin() || (targetID != "" && guid.Normalize(ac.UserID()) == targetID)
	}
	if h.auth.UserIDFromCtx != nil {
		callerID := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if callerID != "" {
			if callerID == targetID {
				return true
			}
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), callerID); err == nil && u != nil {
					return u.IsAdmin || u.Policy.IsAdministrator
				}
			}
			return false
		}
	}
	// Unit tests without auth middleware or UserIDFromCtx
	return true
}

func (h *Handler) canAccessItem(r *http.Request, fallbackUserID, itemID string) (bool, error) {
	if h.repo == nil {
		return true, nil
	}
	allowed := h.allowedLibrariesForRequest(r, fallbackUserID)
	userPol := h.userPolicyForRequest(r, fallbackUserID)
	nonAdmin := h.isNonAdminCaller(r)
	if !nonAdmin && allowed == nil && userPol.IsAdministrator {
		return true, nil
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if rec == nil {
		return true, nil
	}
	if strings.EqualFold(rec.Type, "Playlist") {
		if !h.canViewPlaylist(r, rec.ID, rec.ParentID) {
			return false, nil
		}
	} else if allowed != nil && rec.LibraryID != "" && rec.LibraryID != "collections" && !isLibraryAllowed(rec.LibraryID, allowed) {
		return false, nil
	}
	if !userPol.IsAdministrator {
		blocked, bErr := h.repo.IsItemBlockedByPolicy(r.Context(), rec, userPol)
		if bErr != nil {
			return false, bErr
		}
		if blocked {
			return false, nil
		}
	}
	return true, nil
}

func parseDatePlayed(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		"20060102150405",
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func (h *Handler) handleMarkPlayed(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("UserId")
	itemID := r.PathValue("Id")
	if !h.canModifyUser(r, userID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	allowed, err := h.canAccessItem(r, userID, itemID)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if !allowed {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	userPol := h.userPolicyForRequest(r, userID)
	q := httpx.ParseQuery(r)
	var (
		playedAt    time.Time
		hasDatePlay bool
	)
	if rawDate := q.Get("DatePlayed"); rawDate != "" {
		playedAt, hasDatePlay = parseDatePlayed(rawDate)
	}
	var ud *dto.UserItemDataDto
	if hasDatePlay {
		ud, err = h.repo.MarkPlayedAtWithPolicy(r.Context(), userID, itemID, playedAt, userPol)
	} else {
		ud, err = h.repo.MarkPlayedWithPolicy(r.Context(), userID, itemID, userPol)
	}
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	h.publishUserDataChanged(r.Context(), userID, itemID, ud, "TogglePlayed")
	httpx.JSON(w, http.StatusOK, ud)
}

func (h *Handler) handleMarkUnplayed(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("UserId")
	itemID := r.PathValue("Id")
	if !h.canModifyUser(r, userID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	allowed, err := h.canAccessItem(r, userID, itemID)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if !allowed {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	userPol := h.userPolicyForRequest(r, userID)
	ud, err := h.repo.MarkUnplayedWithPolicy(r.Context(), userID, itemID, userPol)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	h.publishUserDataChanged(r.Context(), userID, itemID, ud, "TogglePlayed")
	httpx.JSON(w, http.StatusOK, ud)
}

func (h *Handler) handleMarkFavorite(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("UserId")
	itemID := r.PathValue("Id")
	if !h.canModifyUser(r, userID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	allowed, err := h.canAccessItem(r, userID, itemID)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if !allowed {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	ud, err := h.repo.MarkFavorite(r.Context(), userID, itemID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	h.publishUserDataChanged(r.Context(), userID, itemID, ud, "ToggleFavorite")
	httpx.JSON(w, http.StatusOK, ud)
}

func (h *Handler) handleUnmarkFavorite(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("UserId")
	itemID := r.PathValue("Id")
	if !h.canModifyUser(r, userID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	allowed, err := h.canAccessItem(r, userID, itemID)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if !allowed {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	ud, err := h.repo.UnmarkFavorite(r.Context(), userID, itemID)
	if err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	h.publishUserDataChanged(r.Context(), userID, itemID, ud, "ToggleFavorite")
	httpx.JSON(w, http.StatusOK, ud)
}

type virtualFolderDTO struct {
	Name           string         `json:"Name"`
	Locations      []string       `json:"Locations"`
	CollectionType string         `json:"CollectionType"`
	ItemId         string         `json:"ItemId"`
	LibraryOptions map[string]any `json:"LibraryOptions,omitempty"`
}

func (h *Handler) handleListVirtualFolders(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	userPol := h.userPolicyForRequest(r, userID)
	libs, err := h.repo.ListLibraries(r.Context())
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	nonAdmin := h.isNonAdminCaller(r)
	out := make([]virtualFolderDTO, 0, len(libs))
	for _, lib := range libs {
		if !isLibraryAllowed(lib.ID, allowed) {
			continue
		}
		if !userPol.IsAdministrator && strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") && !userPol.EnableLiveTvAccess {
			continue
		}
		locs := lib.Paths
		opts := sqlite.ParseLibraryOptions(lib.OptionsJSON)
		if nonAdmin {
			locs = []string{}
			if opts != nil {
				delete(opts, "PathInfos")
			}
		}
		out = append(out, virtualFolderDTO{
			Name:           lib.Name,
			Locations:      locs,
			CollectionType: lib.CollectionType,
			ItemId:         lib.ID,
			LibraryOptions: opts,
		})
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) handleCreateVirtualFolder(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	var body struct {
		Name           string         `json:"Name"`
		CollectionType string         `json:"CollectionType"`
		Paths          []string       `json:"Paths"`
		LibraryOptions map[string]any `json:"LibraryOptions"`
	}
	_ = httpx.DecodeJSONLimit(r, &body, 0)

	name := strings.TrimSpace(q.Get("name"))
	if name == "" {
		name = strings.TrimSpace(body.Name)
	}
	if name == "" {
		httpx.Error(w, http.StatusBadRequest, "library name is required")
		return
	}
	colType := strings.TrimSpace(q.Get("collectionType"))
	if colType == "" {
		colType = strings.TrimSpace(body.CollectionType)
	}
	paths := q.List("paths")
	if len(paths) == 0 {
		paths = body.Paths
	}
	if len(paths) == 0 && body.LibraryOptions != nil {
		if rawInfos, ok := body.LibraryOptions["PathInfos"].([]any); ok {
			for _, entry := range rawInfos {
				if m, ok := entry.(map[string]any); ok {
					if p, ok := m["Path"].(string); ok {
						if trimmed := strings.TrimSpace(p); trimmed != "" {
							paths = append(paths, trimmed)
						}
					}
				}
			}
		}
	}

	dataDir := ""
	if h.cfg != nil {
		dataDir = h.cfg.Snapshot().DataDir
	}
	validatedPaths := make([]string, 0, len(paths))
	for _, rawP := range paths {
		cleanP, vErr := sqlite.ValidateLibraryMountPath(rawP, dataDir)
		if vErr != nil {
			httpx.Error(w, http.StatusBadRequest, vErr.Error())
			return
		}
		validatedPaths = append(validatedPaths, cleanP)
	}

	lib, err := h.repo.CreateLibrary(r.Context(), name, colType, validatedPaths)
	if err != nil {
		slog.Error("internal error in library handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if len(body.LibraryOptions) > 0 {
		optsToSave := make(map[string]any, len(body.LibraryOptions))
		for k, v := range body.LibraryOptions {
			if k == "PathInfos" {
				continue
			}
			optsToSave[k] = v
		}
		if len(optsToSave) > 0 {
			if updated, optErr := h.repo.UpdateLibraryOptions(r.Context(), lib.ID, optsToSave); optErr == nil && updated != nil {
				lib = updated
			}
		}
	}
	if h.watcher != nil && lib.RealtimeMonitorEnabled() {
		_ = h.watcher.WatchLibrary(lib.ID, lib.Paths)
	}
	if h.scanner != nil && q.Bool("refreshLibrary") != nil && *q.Bool("refreshLibrary") {
		h.scanner.ScanLibraryAsync(lib.ID)
	}
	httpx.JSON(w, http.StatusOK, virtualFolderDTO{
		Name:           lib.Name,
		Locations:      lib.Paths,
		CollectionType: lib.CollectionType,
		ItemId:         lib.ID,
		LibraryOptions: sqlite.ParseLibraryOptions(lib.OptionsJSON),
	})
}

func (h *Handler) handleDeleteVirtualFolder(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if id := q.Get("id"); id != "" {
		if err := h.repo.DeleteLibrary(r.Context(), id); err != nil {
			slog.Error("failed to delete library", "library_id", id, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to delete library")
			return
		}
		if h.watcher != nil {
			_ = h.watcher.UnwatchLibrary(guid.Normalize(id))
		}
		httpx.NoContent(w)
		return
	}
	if name := q.Get("name"); name != "" {
		var watchID string
		if h.watcher != nil {
			if libs, err := h.repo.ListLibraries(r.Context()); err == nil {
				for _, lib := range libs {
					if lib.Name == name {
						watchID = lib.ID
						break
					}
				}
			}
		}
		if err := h.repo.DeleteLibraryByName(r.Context(), name); err != nil && !errors.Is(err, sqlite.ErrNotFound) {
			slog.Error("failed to delete library by name", "name", name, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to delete library")
			return
		}
		if h.watcher != nil && watchID != "" {
			_ = h.watcher.UnwatchLibrary(watchID)
		}
		httpx.NoContent(w)
		return
	}
	httpx.Error(w, http.StatusBadRequest, "id or name is required")
}

func (h *Handler) handleRefreshLibrary(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if h.scanner != nil {
		h.scanner.ScanLibraryAsync(q.Get("ParentId"))
	}
	httpx.NoContent(w)
}

func pathWithinRoot(targetPath, rootPath string) bool {
	targetClean := filepath.Clean(strings.TrimSpace(targetPath))
	rootClean := filepath.Clean(strings.TrimSpace(rootPath))
	if targetClean == "" || rootClean == "" {
		return false
	}
	if targetClean == rootClean {
		return true
	}
	sep := string(filepath.Separator)
	prefix := rootClean
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}
	return strings.HasPrefix(targetClean, prefix)
}

func (h *Handler) handleMediaUpdated(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Updates []struct {
			Path       string `json:"Path"`
			UpdateType string `json:"UpdateType"`
		} `json:"Updates"`
	}
	if r.Body != nil {
		_ = httpx.DecodeJSONLimit(r, &body, 0)
	}
	if h.scanner == nil {
		httpx.NoContent(w)
		return
	}

	var updatePaths []string
	for _, u := range body.Updates {
		if p := strings.TrimSpace(u.Path); p != "" {
			updatePaths = append(updatePaths, filepath.Clean(p))
		}
	}
	if len(updatePaths) == 0 {
		h.scanner.ScanLibraryAsync("")
		httpx.NoContent(w)
		return
	}

	if h.repo != nil {
		const maxMediaUpdatedPathsPerLib = 256
		if libs, err := h.repo.ListLibraries(r.Context()); err == nil {
			type scanTarget struct {
				libID string
				path  string
			}
			seen := make(map[scanTarget]bool)
			validPathsByLib := make(map[string][]string)
			libOrder := make([]string, 0, len(libs))
			libAdded := make(map[string]bool)

			for _, updPath := range updatePaths {
				resolvedUpd, symErr := filepath.EvalSymlinks(updPath)
				if symErr == nil {
					resolvedUpd = filepath.Clean(resolvedUpd)
				} else if !os.IsNotExist(symErr) {
					continue
				}
				for _, lib := range libs {
					for _, root := range lib.Paths {
						cleanRoot := filepath.Clean(root)
						resolvedRoot := cleanRoot
						if symR, symRErr := filepath.EvalSymlinks(root); symRErr == nil {
							resolvedRoot = filepath.Clean(symR)
						}
						within := false
						targetPath := updPath
						if symErr == nil {
							within = pathWithinRoot(resolvedUpd, resolvedRoot)
							if within && !pathWithinRoot(updPath, cleanRoot) {
								if rel, relErr := filepath.Rel(resolvedRoot, resolvedUpd); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
									targetPath = filepath.Clean(filepath.Join(cleanRoot, rel))
								}
							}
						} else {
							within = pathWithinRoot(updPath, cleanRoot)
							if within {
								if symParent, pErr := filepath.EvalSymlinks(filepath.Dir(updPath)); pErr == nil {
									within = pathWithinRoot(filepath.Clean(symParent), resolvedRoot)
								}
							}
						}
						if within {
							t := scanTarget{libID: lib.ID, path: targetPath}
							if !seen[t] {
								seen[t] = true
								if !libAdded[lib.ID] {
									libAdded[lib.ID] = true
									libOrder = append(libOrder, lib.ID)
								}
								validPathsByLib[lib.ID] = append(validPathsByLib[lib.ID], targetPath)
							}
							break
						}
					}
				}
			}

			for _, libID := range libOrder {
				paths := validPathsByLib[libID]
				if len(paths) > maxMediaUpdatedPathsPerLib {
					h.scanner.ScanLibraryAsync(libID)
					continue
				}
				for _, p := range paths {
					h.scanner.ScanPathAsync(libID, p)
				}
			}
		}
	}
	httpx.NoContent(w)
}

func (h *Handler) writeScannerProgress(w http.ResponseWriter) {
	if h.scanner == nil {
		httpx.JSON(w, http.StatusOK, scanner.ScanProgressSnapshot{
			Running:   false,
			Phase:     "idle",
			UpdatedAt: time.Now(),
		})
		return
	}
	httpx.JSON(w, http.StatusOK, h.scanner.Progress())
}

func (h *Handler) handleScannerProgress(w http.ResponseWriter, r *http.Request) {
	h.writeScannerProgress(w)
}

func (h *Handler) handleScannerPause(w http.ResponseWriter, r *http.Request) {
	if h.scanner != nil {
		h.scanner.Pause()
	}
	h.writeScannerProgress(w)
}

func (h *Handler) handleScannerResume(w http.ResponseWriter, r *http.Request) {
	if h.scanner != nil {
		h.scanner.Resume()
	}
	h.writeScannerProgress(w)
}

func (h *Handler) handleScannerCancel(w http.ResponseWriter, r *http.Request) {
	if h.scanner != nil {
		h.scanner.CancelAll()
	}
	h.writeScannerProgress(w)
}

func passthrough(next http.Handler) http.Handler { return next }
