package compatmedia

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/playback"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

// --- Item Metadata Update & Editor ---

type itemUpdateRequest struct {
	Name              string               `json:"Name"`
	OriginalTitle     *string              `json:"OriginalTitle"`
	SortName          string               `json:"SortName"`
	Overview          *string              `json:"Overview"`
	Taglines          []string             `json:"Taglines"`
	OfficialRating    *string              `json:"OfficialRating"`
	CommunityRating   *float64             `json:"CommunityRating"`
	CriticRating      *float64             `json:"CriticRating"`
	ProductionYear    *int                 `json:"ProductionYear"`
	IndexNumber       *int                 `json:"IndexNumber"`
	ParentIndexNumber *int                 `json:"ParentIndexNumber"`
	PremiereDate      string               `json:"PremiereDate"`
	Status            *string              `json:"Status"`
	Genres            []string             `json:"Genres"`
	Tags              []string             `json:"Tags"`
	Studios           []dto.NameIdPair     `json:"Studios"`
	People            []dto.BaseItemPerson `json:"People"`
	Chapters          []dto.ChapterInfo    `json:"Chapters"`
	ProviderIds       map[string]string    `json:"ProviderIds"`
	LockData          *bool                `json:"LockData"`
	LockedFields      []string             `json:"LockedFields"`
}

func rawJSONKeyPresent(raw map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if v, ok := raw[key]; ok {
		return v, true
	}
	for k, v := range raw {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

func isNullOrEmptyJSON(val json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(val))
	return trimmed == "" || trimmed == "null" || trimmed == `""`
}

func (h *Handler) handleUpdateItem(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "ItemId"))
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
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	var req itemUpdateRequest
	var rawFields map[string]json.RawMessage
	if r.Body != nil {
		const maxItemUpdateBytes = 1 << 20
		bodyBytes, readErr := io.ReadAll(io.LimitReader(r.Body, maxItemUpdateBytes))
		if readErr == nil && len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &req)
			_ = json.Unmarshal(bodyBytes, &rawFields)
		}
	}

	if s := strings.TrimSpace(req.Name); s != "" {
		rec.Name = s
		if req.SortName == "" {
			rec.SortName = strings.ToLower(s)
		}
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "OriginalTitle"); ok && isNullOrEmptyJSON(rawVal) {
		rec.OriginalTitle = ""
	} else if req.OriginalTitle != nil {
		rec.OriginalTitle = *req.OriginalTitle
	}
	if req.SortName != "" {
		rec.SortName = req.SortName
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "Overview"); ok && isNullOrEmptyJSON(rawVal) {
		rec.Extra.Overview = ""
	} else if req.Overview != nil {
		rec.Extra.Overview = *req.Overview
	}
	if req.Taglines != nil {
		rec.Extra.Taglines = req.Taglines
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "OfficialRating"); ok {
		if isNullOrEmptyJSON(rawVal) {
			rec.OfficialRating = ""
		} else if req.OfficialRating != nil {
			rec.OfficialRating = strings.TrimSpace(*req.OfficialRating)
		}
	} else if req.OfficialRating != nil {
		rec.OfficialRating = strings.TrimSpace(*req.OfficialRating)
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "CommunityRating"); ok {
		if isNullOrEmptyJSON(rawVal) || (req.CommunityRating != nil && *req.CommunityRating <= 0) {
			rec.CommunityRating = nil
		} else if req.CommunityRating != nil {
			rec.CommunityRating = req.CommunityRating
		}
	} else if req.CommunityRating != nil {
		rec.CommunityRating = req.CommunityRating
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "CriticRating"); ok {
		if isNullOrEmptyJSON(rawVal) || (req.CriticRating != nil && *req.CriticRating <= 0) {
			rec.CriticRating = nil
		} else if req.CriticRating != nil {
			rec.CriticRating = req.CriticRating
		}
	} else if req.CriticRating != nil {
		rec.CriticRating = req.CriticRating
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "ProductionYear"); ok {
		if isNullOrEmptyJSON(rawVal) || (req.ProductionYear != nil && *req.ProductionYear <= 0) {
			rec.ProductionYear = nil
		} else if req.ProductionYear != nil {
			rec.ProductionYear = req.ProductionYear
		}
	} else if req.ProductionYear != nil {
		rec.ProductionYear = req.ProductionYear
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "IndexNumber"); ok && isNullOrEmptyJSON(rawVal) {
		rec.IndexNumber = nil
	} else if req.IndexNumber != nil {
		rec.IndexNumber = req.IndexNumber
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "ParentIndexNumber"); ok && isNullOrEmptyJSON(rawVal) {
		rec.ParentIndexNumber = nil
	} else if req.ParentIndexNumber != nil {
		rec.ParentIndexNumber = req.ParentIndexNumber
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "PremiereDate"); ok && isNullOrEmptyJSON(rawVal) {
		rec.PremiereDate = nil
	} else if req.PremiereDate != "" {
		if ts, err := parseEmbyDate(req.PremiereDate); err == nil {
			rec.PremiereDate = &ts
		}
	}
	if rawVal, ok := rawJSONKeyPresent(rawFields, "Status"); ok && isNullOrEmptyJSON(rawVal) {
		rec.Extra.Status = ""
	} else if req.Status != nil {
		rec.Extra.Status = strings.TrimSpace(*req.Status)
	}
	if req.Chapters != nil {
		chapters := make([]sqlite.ChapterRecord, 0, len(req.Chapters))
		for _, ch := range req.Chapters {
			chapters = append(chapters, sqlite.ChapterRecord{
				StartPositionTicks: ch.StartPositionTicks,
				Name:               strings.TrimSpace(ch.Name),
				MarkerType:         strings.TrimSpace(ch.MarkerType),
			})
		}
		rec.Extra.Chapters = chapters
	}
	if req.ProviderIds != nil {
		rec.Extra.ProviderIDs = req.ProviderIds
	}
	if req.LockData != nil {
		rec.Extra.LockData = *req.LockData
	}
	if req.LockedFields != nil {
		rec.Extra.LockedFields = req.LockedFields
	}
	rec.DateModified = time.Now().Unix()
	rec.Etag = guid.New()[:16]

	if err := h.repo.UpsertItem(r.Context(), rec); err != nil {
		slog.Error("failed to update item", "item_id", rec.ID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to update item")
		return
	}
	if req.Genres != nil {
		_ = h.repo.ReplaceItemTaxonomies(r.Context(), rec.ID, "genre", req.Genres)
	}
	if req.Tags != nil {
		_ = h.repo.ReplaceItemTaxonomies(r.Context(), rec.ID, "tag", req.Tags)
	}
	if req.Studios != nil {
		names := make([]string, 0, len(req.Studios))
		for _, st := range req.Studios {
			if st.Name != "" {
				names = append(names, st.Name)
			}
		}
		_ = h.repo.ReplaceItemTaxonomies(r.Context(), rec.ID, "studio", names)
	}
	if req.People != nil {
		peopleIn := make([]sqlite.PersonInput, 0, len(req.People))
		for idx, p := range req.People {
			name := strings.TrimSpace(p.Name)
			if name == "" {
				continue
			}
			pType := strings.TrimSpace(p.Type)
			if pType == "" {
				pType = "Actor"
			}
			peopleIn = append(peopleIn, sqlite.PersonInput{
				Name:      name,
				Role:      strings.TrimSpace(p.Role),
				Type:      pType,
				SortOrder: idx,
			})
		}
		_ = h.repo.ReplaceItemPeople(r.Context(), rec.ID, peopleIn)
	}
	var peopleNames []string
	if people, err := h.repo.GetPeopleByItemID(r.Context(), rec.ID); err == nil {
		peopleNames = make([]string, 0, len(people))
		for _, p := range people {
			if p.Name != "" {
				peopleNames = append(peopleNames, p.Name)
			}
		}
	}
	titleRaw := strings.TrimSpace(rec.Name + " " + rec.OriginalTitle)
	titleTokens := scanner.TokenizeForFTS(rec.Name, rec.OriginalTitle, rec.Extra.SeriesName)
	peopleTokens := scanner.TokenizeForFTS(peopleNames...)
	_ = h.repo.UpsertSearchFTS(r.Context(), rec.ID, titleRaw, titleTokens, "", "", peopleTokens)
	if h.scanner != nil {
		_ = h.scanner.SaveItemLocalNFO(r.Context(), rec.ID, true)
	}
	httpx.NoContent(w)
}

func (h *Handler) handleMetadataEditor(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "ItemId"))
	var externalIDs []map[string]any
	if rec, err := h.repo.GetItemRecordByID(r.Context(), itemID); err == nil {
		externalIDs = buildExternalIDInfos(rec)
	} else {
		externalIDs = []map[string]any{}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"ParentalRatingOptions": []map[string]any{
			{"Name": "G", "Value": 1},
			{"Name": "PG", "Value": 5},
			{"Name": "PG-13", "Value": 7},
			{"Name": "R", "Value": 9},
			{"Name": "NC-17", "Value": 10},
		},
		"Countries": []map[string]any{
			{"Name": "United States", "DisplayName": "United States", "TwoLetterISORegionName": "US", "ThreeLetterISORegionName": "USA"},
			{"Name": "China", "DisplayName": "China", "TwoLetterISORegionName": "CN", "ThreeLetterISORegionName": "CHN"},
			{"Name": "Japan", "DisplayName": "Japan", "TwoLetterISORegionName": "JP", "ThreeLetterISORegionName": "JPN"},
		},
		"Cultures": []map[string]any{
			{"Name": "English", "DisplayName": "English", "TwoLetterISOLanguageName": "en", "ThreeLetterISOLanguageName": "eng"},
			{"Name": "Chinese", "DisplayName": "Chinese", "TwoLetterISOLanguageName": "zh", "ThreeLetterISOLanguageName": "zho"},
			{"Name": "Japanese", "DisplayName": "Japanese", "TwoLetterISOLanguageName": "ja", "ThreeLetterISOLanguageName": "jpn"},
		},
		"ExternalIdInfos": externalIDs,
	})
}

func (h *Handler) handleItemRefresh(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	q := httpx.ParseQuery(r)
	metaMode := strings.TrimSpace(q.Get("MetadataRefreshMode"))
	imgMode := strings.TrimSpace(q.Get("ImageRefreshMode"))
	replaceMeta := strings.EqualFold(metaMode, "FullRefresh")
	if b := q.Bool("ReplaceAllMetadata"); b != nil && *b {
		replaceMeta = true
	}
	replaceImages := strings.EqualFold(imgMode, "FullRefresh")
	if b := q.Bool("ReplaceAllImages"); b != nil && *b {
		replaceImages = true
	}
	if r.Body != nil {
		var body struct {
			MetadataRefreshMode string `json:"MetadataRefreshMode"`
			ImageRefreshMode    string `json:"ImageRefreshMode"`
			ReplaceAllMetadata  *bool  `json:"ReplaceAllMetadata"`
			ReplaceAllImages    *bool  `json:"ReplaceAllImages"`
		}
		if err := httpx.DecodeJSONLimit(r, &body, 0); err == nil {
			if strings.EqualFold(strings.TrimSpace(body.MetadataRefreshMode), "FullRefresh") {
				replaceMeta = true
			}
			if strings.EqualFold(strings.TrimSpace(body.ImageRefreshMode), "FullRefresh") {
				replaceImages = true
			}
			if body.ReplaceAllMetadata != nil && *body.ReplaceAllMetadata {
				replaceMeta = true
			}
			if body.ReplaceAllImages != nil && *body.ReplaceAllImages {
				replaceImages = true
			}
		}
	}

	if h.scanner != nil {
		refreshCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		// In forced overwrite mode, temporarily clear whole-item LockData (e.g. from local NFO)
		// while preserving per-field manual LockedFields so non-locked fields & images refresh cleanly.
		var (
			wasLocked        bool
			origLockedFields []string
		)
		if (replaceMeta || replaceImages) && h.repo != nil {
			rec, err := h.repo.GetItemRecordByID(refreshCtx, itemID)
			if errors.Is(err, sqlite.ErrNotFound) {
				httpx.Error(w, http.StatusNotFound, "item not found")
				return
			}
			if err == nil && rec != nil && rec.Extra.LockData {
				wasLocked = true
				origLockedFields = append([]string(nil), rec.Extra.LockedFields...)
				rec.Extra.LockData = false
				if !replaceMeta {
					rec.Extra.LockedFields = mergeUniqueStrings(rec.Extra.LockedFields, allLockableMetadataFields)
				}
				_ = h.repo.UpsertItem(refreshCtx, rec)
			}
		}
		refreshErr := h.scanner.RefreshItem(refreshCtx, itemID, replaceMeta, replaceImages)
		if wasLocked && h.repo != nil {
			if cur, gErr := h.repo.GetItemRecordByID(refreshCtx, itemID); gErr == nil && cur != nil {
				cur.Extra.LockData = true
				if !replaceMeta {
					cur.Extra.LockedFields = origLockedFields
				}
				_ = h.repo.UpsertItem(refreshCtx, cur)
			}
		}
		if refreshErr != nil {
			if errors.Is(refreshErr, sqlite.ErrNotFound) {
				httpx.Error(w, http.StatusNotFound, "item not found")
				return
			}
			slog.Error("failed to refresh item", "item_id", itemID, "error", refreshErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to refresh item")
			return
		}
	}
	httpx.NoContent(w)
}

var allLockableMetadataFields = []string{
	"Name", "SortName", "OriginalTitle", "Overview", "Taglines",
	"ProductionYear", "PremiereDate", "CommunityRating", "OfficialRating",
	"ProviderIds", "Genres", "Studios", "Tags", "Cast", "People",
}

func mergeUniqueStrings(base, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]bool, len(base)+len(extra))
	for _, s := range append(append([]string(nil), base...), extra...) {
		k := strings.ToLower(strings.TrimSpace(s))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func isItemFieldLocked(extra *sqlite.ItemExtra, field string) bool {
	if extra == nil {
		return false
	}
	for _, f := range extra.LockedFields {
		if strings.EqualFold(strings.TrimSpace(f), field) {
			return true
		}
	}
	return false
}

func (h *Handler) handleMetadataReset(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	ids := q.List("ItemIds")
	if len(ids) == 0 {
		ids = q.List("Ids")
	}
	if r.Body != nil {
		var raw map[string]json.RawMessage
		if err := httpx.DecodeJSONLimit(r, &raw, 0); err == nil {
			for _, key := range []string{"ItemIds", "itemIds", "Ids", "ids"} {
				v, ok := raw[key]
				if !ok || len(v) == 0 {
					continue
				}
				var arr []string
				if err := json.Unmarshal(v, &arr); err == nil && len(arr) > 0 {
					ids = append(ids, arr...)
					break
				}
				var str string
				if err := json.Unmarshal(v, &str); err == nil && strings.TrimSpace(str) != "" {
					for _, p := range strings.Split(str, ",") {
						if p = strings.TrimSpace(p); p != "" {
							ids = append(ids, p)
						}
					}
					break
				}
			}
		}
	}
	seen := make(map[string]bool, len(ids))
	for _, rawID := range ids {
		id := guid.Normalize(rawID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if rec, err := h.repo.GetItemRecordByID(r.Context(), id); err == nil {
			rec.Extra.Overview = ""
			rec.Extra.Taglines = nil
			rec.Extra.LockedFields = nil
			rec.Extra.LockData = false
			rec.DateModified = time.Now().Unix()
			_ = h.repo.UpsertItem(r.Context(), rec)
		}
	}
	httpx.NoContent(w)
}

var errDeleteForbidden = errors.New("delete forbidden")

func (h *Handler) canDeleteItems(r *http.Request) (allowed bool, isAdmin bool) {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() || ac.IsAPIKey {
			return true, true
		}
		if h.userRepo != nil {
			u, err := h.userRepo.GetUserByID(r.Context(), guid.Normalize(ac.UserID()))
			if err != nil || u == nil {
				return false, false
			}
			if u.IsAdmin || u.Policy.IsAdministrator {
				return true, true
			}
			return u.Policy.EnableContentDeletion, false
		}
		if ac.User != nil {
			if ac.User.IsAdmin || ac.User.Policy.IsAdministrator {
				return true, true
			}
			return ac.User.Policy.EnableContentDeletion, false
		}
		return false, false
	}
	if h.auth.UserIDFromCtx != nil {
		uid := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if uid != "" {
			if h.userRepo != nil {
				u, err := h.userRepo.GetUserByID(r.Context(), uid)
				if err != nil || u == nil {
					return false, false
				}
				if u.IsAdmin || u.Policy.IsAdministrator {
					return true, true
				}
				return u.Policy.EnableContentDeletion, false
			}
			// Unit tests without UserRepo configured
			return true, true
		}
	}
	if h.userRepo != nil {
		return false, false
	}
	return true, true
}

func isVirtualNonDiskItemType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "boxset", "playlist", "person", "genre", "musicgenre", "gamegenre", "studio", "collectionfolder", "userview", "channel", "livetvchannel", "livetvprogram":
		return true
	default:
		return false
	}
}

func isRealPathStrictlyInsideLibraryRoots(realTarget string, realRoots []string) bool {
	if realTarget == "" || len(realRoots) == 0 {
		return false
	}
	cleanTarget := filepath.Clean(realTarget)
	for _, root := range realRoots {
		cleanRoot := filepath.Clean(root)
		if cleanRoot == "" || cleanRoot == "." || cleanTarget == cleanRoot {
			continue
		}
		rel, err := filepath.Rel(cleanRoot, cleanTarget)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func resolveLibraryRealRoots(lib *sqlite.LibraryRecord) []string {
	if lib == nil {
		return nil
	}
	var out []string
	for _, p := range lib.Paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if realRoot, err := filepath.EvalSymlinks(filepath.Clean(trimmed)); err == nil && realRoot != "" {
			out = append(out, filepath.Clean(realRoot))
		} else {
			out = append(out, filepath.Clean(trimmed))
		}
	}
	return out
}

func isControlledSidecarFilename(candidateName, mediaStem string) bool {
	if mediaStem == "" || candidateName == "" {
		return false
	}
	lowerName := strings.ToLower(candidateName)
	lowerStem := strings.ToLower(mediaStem)
	if !strings.HasPrefix(lowerName, lowerStem) {
		return false
	}
	rest := lowerName[len(lowerStem):]
	ext := strings.ToLower(filepath.Ext(lowerName))

	// Exact same stem: <stem>.nfo, <stem>.srt, <stem>.lrc, <stem>.bif, <stem>.jpg, etc.
	if rest == ext {
		switch ext {
		case ".nfo", ".srt", ".ass", ".ssa", ".vtt", ".sub", ".idx", ".sup", ".lrc", ".bif",
			".jpg", ".jpeg", ".png", ".webp", ".tbn":
			return true
		}
		return false
	}

	// Dot-qualified subtitle/lyrics sidecars: <stem>.<lang/flags>.<sub_ext>
	if strings.HasPrefix(rest, ".") {
		switch ext {
		case ".srt", ".ass", ".ssa", ".vtt", ".sub", ".idx", ".sup", ".lrc":
			return true
		}
		return false
	}

	// Hyphen-qualified artwork or BIF sidecars: <stem>-poster.jpg, <stem>-fanart.png, <stem>-320-10.bif
	if strings.HasPrefix(rest, "-") {
		if ext == ".bif" {
			return true
		}
		switch ext {
		case ".jpg", ".jpeg", ".png", ".webp", ".tbn":
			suffixNoExt := strings.TrimSuffix(rest[1:], ext)
			switch suffixNoExt {
			case "poster", "fanart", "backdrop", "logo", "clearlogo", "thumb", "landscape", "banner", "disc", "clearart", "folder":
				return true
			}
		}
	}
	return false
}

func (h *Handler) collectDescendantRecords(ctx context.Context, rootRec *sqlite.ItemRecord) []*sqlite.ItemRecord {
	if rootRec == nil {
		return nil
	}
	records := []*sqlite.ItemRecord{rootRec}
	if h.store == nil || h.repo == nil {
		return records
	}
	seen := map[string]bool{guid.Normalize(rootRec.ID): true}
	rows, err := h.store.Reader.QueryContext(ctx,
		`SELECT descendant_id FROM item_ancestors WHERE ancestor_id = ?`, guid.Normalize(rootRec.ID))
	if err == nil {
		var ids []string
		for rows.Next() {
			var did string
			if err := rows.Scan(&did); err == nil && !seen[guid.Normalize(did)] {
				seen[guid.Normalize(did)] = true
				ids = append(ids, did)
			}
		}
		rows.Close()
		for _, did := range ids {
			if childRec, cErr := h.repo.GetItemRecordByID(ctx, did); cErr == nil && childRec != nil {
				records = append(records, childRec)
			}
		}
	}
	return records
}

func (h *Handler) collectItemPhysicalDeletePaths(ctx context.Context, rootRec *sqlite.ItemRecord) []string {
	if rootRec == nil || h.repo == nil || isVirtualNonDiskItemType(rootRec.Type) {
		return nil
	}
	targets := h.collectDescendantRecords(ctx, rootRec)
	libRootsCache := make(map[string][]string)
	getRoots := func(libID string) []string {
		norm := guid.Normalize(libID)
		if norm == "" {
			return nil
		}
		if roots, ok := libRootsCache[norm]; ok {
			return roots
		}
		lib, err := h.repo.GetLibrary(ctx, norm)
		if err != nil || lib == nil {
			libRootsCache[norm] = nil
			return nil
		}
		roots := resolveLibraryRealRoots(lib)
		libRootsCache[norm] = roots
		return roots
	}

	seen := make(map[string]bool)
	var out []string
	addVerifiedExistingFile := func(candidatePath string, realRoots []string) (string, bool) {
		trimmed := strings.TrimSpace(candidatePath)
		if trimmed == "" || isHTTPURL(trimmed) || len(realRoots) == 0 {
			return "", false
		}
		lfi, err := os.Lstat(trimmed)
		if err != nil || lfi.IsDir() {
			return "", false
		}
		// Never delete symlinks whose target escapes library roots; resolve via EvalSymlinks.
		realFile, err := filepath.EvalSymlinks(trimmed)
		if err != nil || realFile == "" {
			return "", false
		}
		rfi, err := os.Stat(realFile)
		if err != nil || rfi.IsDir() {
			return "", false
		}
		if !isRealPathStrictlyInsideLibraryRoots(realFile, realRoots) {
			slog.Warn("skipping physical file deletion outside library root", "path", trimmed, "real_path", realFile)
			return "", false
		}
		// If the candidate itself was a symlink inside the library pointing to another valid file inside the library,
		// also verify the symlink's parent directory is inside the library.
		if lfi.Mode()&os.ModeSymlink != 0 {
			parentReal, pErr := filepath.EvalSymlinks(filepath.Dir(trimmed))
			if pErr != nil || (!isRealPathStrictlyInsideLibraryRoots(filepath.Join(parentReal, filepath.Base(trimmed)), realRoots)) {
				return "", false
			}
			cleanLink := filepath.Clean(trimmed)
			if !seen[cleanLink] {
				seen[cleanLink] = true
				out = append(out, cleanLink)
			}
			return "", false
		}
		cleanReal := filepath.Clean(realFile)
		if !seen[cleanReal] {
			seen[cleanReal] = true
			out = append(out, cleanReal)
		}
		return cleanReal, true
	}

	for _, rec := range targets {
		if rec == nil || isVirtualNonDiskItemType(rec.Type) {
			continue
		}
		realRoots := getRoots(rec.LibraryID)
		if len(realRoots) == 0 {
			continue
		}

		var mediaCandidates []string
		if !rec.IsFolder && strings.TrimSpace(rec.Path) != "" {
			mediaCandidates = append(mediaCandidates, rec.Path)
		}
		if sources, err := h.repo.GetMediaSourcesByItemID(ctx, rec.ID); err == nil {
			for _, src := range sources {
				if strings.TrimSpace(src.Path) != "" {
					mediaCandidates = append(mediaCandidates, src.Path)
				}
				for _, st := range src.Streams {
					if st.IsExternal && strings.TrimSpace(st.Path) != "" {
						addVerifiedExistingFile(st.Path, realRoots)
					}
				}
			}
		}

		for _, mp := range mediaCandidates {
			realMedia, ok := addVerifiedExistingFile(mp, realRoots)
			if !ok || realMedia == "" {
				continue
			}
			mediaDir := filepath.Dir(realMedia)
			mediaBase := filepath.Base(realMedia)
			mediaStem := strings.TrimSuffix(mediaBase, filepath.Ext(mediaBase))
			if mediaStem == "" {
				continue
			}
			entries, err := os.ReadDir(mediaDir)
			if err != nil {
				continue
			}
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				if isControlledSidecarFilename(ent.Name(), mediaStem) {
					addVerifiedExistingFile(filepath.Join(mediaDir, ent.Name()), realRoots)
				}
			}
		}
	}
	return out
}

func (h *Handler) deleteSingleItemWithDiskCleanup(ctx context.Context, r *http.Request, itemID string, isAdmin bool) error {
	normID := guid.Normalize(itemID)
	if normID == "" {
		return sqlite.ErrNotFound
	}
	rec, err := h.repo.GetItemRecordByID(ctx, normID)
	if err != nil {
		return err
	}
	if !isAdmin {
		if !h.canAccessItem(r, rec) {
			return errDeleteForbidden
		}
		callerID, _ := h.callerIdentity(r)
		if strings.EqualFold(rec.Type, "Playlist") {
			if callerID == "" || guid.Normalize(rec.ParentID) != callerID {
				return errDeleteForbidden
			}
		} else if isVirtualNonDiskItemType(rec.Type) || rec.LibraryID == "" {
			return errDeleteForbidden
		} else {
			for _, desc := range h.collectDescendantRecords(ctx, rec) {
				if !h.canAccessItem(r, desc) {
					return errDeleteForbidden
				}
			}
		}
	}

	pathsToDelete := h.collectItemPhysicalDeletePaths(ctx, rec)
	for _, p := range pathsToDelete {
		if rmErr := os.Remove(p); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Warn("failed to remove media file during item deletion", "item_id", normID, "path", p, "error", rmErr)
		}
	}

	var ownImgPaths []string
	if h.store != nil && h.store.Reader != nil {
		if rows, qErr := h.store.Reader.QueryContext(ctx, `SELECT DISTINCT path FROM item_images WHERE item_id = ?`, normID); qErr == nil {
			for rows.Next() {
				var p string
				if rows.Scan(&p) == nil && strings.TrimSpace(p) != "" {
					ownImgPaths = append(ownImgPaths, strings.TrimSpace(p))
				}
			}
			_ = rows.Close()
		}
	}

	// Clean managed metadata images directory if present under DataDir/metadata/images/<itemID>,
	// preserving any files still referenced by split-version sibling items.
	var managedRoot string
	if dataDir := h.configDataDir(); dataDir != "" {
		managedRoot = filepath.Clean(filepath.Join(dataDir, "metadata", "images"))
		itemImgDir := filepath.Clean(filepath.Join(managedRoot, normID))
		if rel, relErr := filepath.Rel(managedRoot, itemImgDir); relErr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			sharedCount := 0
			if h.store != nil && h.store.Reader != nil {
				likePattern := escapeSQLiteLikePattern(itemImgDir+string(filepath.Separator)) + "%"
				_ = h.store.Reader.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM item_images WHERE item_id != ? AND path LIKE ? ESCAPE '\'`,
					normID, likePattern,
				).Scan(&sharedCount)
			}
			if sharedCount == 0 {
				_ = os.RemoveAll(itemImgDir)
			} else {
				h.removeUnsharedManagedImagesInDir(ctx, normID, itemImgDir)
			}
		}
	}

	delErr := h.repo.DeleteItem(ctx, normID)
	if delErr == nil && managedRoot != "" {
		for _, p := range ownImgPaths {
			cleanImg := filepath.Clean(p)
			if rel, relErr := filepath.Rel(managedRoot, cleanImg); relErr == nil &&
				rel != "." && rel != ".." &&
				!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
				!filepath.IsAbs(rel) &&
				!h.isManagedImageStillReferenced(ctx, p, cleanImg) {
				_ = os.Remove(cleanImg)
				if parentDir := filepath.Dir(cleanImg); parentDir != managedRoot {
					_ = os.Remove(parentDir)
				}
			}
		}
	}
	return delErr
}

func escapeSQLiteLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (h *Handler) removeUnsharedManagedImagesInDir(ctx context.Context, deletingItemID, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		full := filepath.Clean(filepath.Join(dir, ent.Name()))
		if ent.IsDir() {
			h.removeUnsharedManagedImagesInDir(ctx, deletingItemID, full)
			_ = os.Remove(full)
			continue
		}
		var cnt int
		if h.store != nil && h.store.Reader != nil {
			if qErr := h.store.Reader.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM item_images WHERE item_id != ? AND path = ?`,
				deletingItemID, full,
			).Scan(&cnt); qErr == nil && cnt > 0 {
				continue
			}
		}
		_ = os.Remove(full)
	}
	_ = os.Remove(dir)
}

// --- Delete & DeleteInfo ---

func (h *Handler) handleDeleteItem(w http.ResponseWriter, r *http.Request) {
	canDel, isAdmin := h.canDeleteItems(r)
	if !canDel {
		httpx.Error(w, http.StatusForbidden, "content deletion is disabled")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	err := h.deleteSingleItemWithDiskCleanup(r.Context(), r, itemID, isAdmin)
	if errors.Is(err, errDeleteForbidden) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("failed to delete item", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to delete item")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) handleDeleteItemsBatch(w http.ResponseWriter, r *http.Request) {
	canDel, isAdmin := h.canDeleteItems(r)
	if !canDel {
		httpx.Error(w, http.StatusForbidden, "content deletion is disabled")
		return
	}
	q := httpx.ParseQuery(r)
	ids := q.List("Ids")
	if len(ids) == 0 && r.Body != nil {
		var body struct {
			Ids []string `json:"Ids"`
		}
		_ = httpx.DecodeJSONLimit(r, &body, 0)
		ids = body.Ids
	}
	for _, id := range ids {
		if err := h.deleteSingleItemWithDiskCleanup(r.Context(), r, id, isAdmin); errors.Is(err, errDeleteForbidden) {
			httpx.Error(w, http.StatusForbidden, "access denied")
			return
		}
	}
	httpx.NoContent(w)
}

func (h *Handler) handleItemDeleteInfo(w http.ResponseWriter, r *http.Request) {
	canDel, isAdmin := h.canDeleteItems(r)
	if !canDel {
		httpx.Error(w, http.StatusForbidden, "content deletion is disabled")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	paths := []string{}
	if rec, err := h.repo.GetItemRecordByID(r.Context(), itemID); err == nil && rec != nil {
		if !isAdmin {
			callerID, _ := h.callerIdentity(r)
			if strings.EqualFold(rec.Type, "Playlist") {
				if callerID == "" || guid.Normalize(rec.ParentID) != callerID {
					httpx.Error(w, http.StatusForbidden, "access denied")
					return
				}
			} else if isVirtualNonDiskItemType(rec.Type) || rec.LibraryID == "" {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			} else {
				for _, desc := range h.collectDescendantRecords(r.Context(), rec) {
					if !h.canAccessItem(r, desc) {
						httpx.Error(w, http.StatusForbidden, "access denied")
						return
					}
				}
			}
		}
		collected := h.collectItemPhysicalDeletePaths(r.Context(), rec)
		if len(collected) > 0 {
			paths = collected
		} else if !isVirtualNonDiskItemType(rec.Type) && strings.TrimSpace(rec.Path) != "" && h.isPathWithinLibraryRoots(r.Context(), rec.Path) {
			paths = append(paths, rec.Path)
		}
	}
	if !isAdmin {
		for i, p := range paths {
			paths[i] = filepath.Base(p)
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"Paths": paths,
	})
}

// --- Tags & Sharing/Access ---

func (h *Handler) handleItemTags(add bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		itemID := guid.Normalize(chi.URLParam(r, "Id"))
		if _, err := h.repo.GetItemRecordByID(r.Context(), itemID); errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		var body struct {
			Tags []struct {
				Name string `json:"Name"`
			} `json:"Tags"`
		}
		if r.Body != nil {
			_ = httpx.DecodeJSONLimit(r, &body, 0)
		}
		existing := h.getItemTagNames(r, itemID)
		tagSet := make(map[string]bool, len(existing))
		for _, t := range existing {
			tagSet[t] = true
		}
		for _, t := range body.Tags {
			name := strings.TrimSpace(t.Name)
			if name == "" {
				continue
			}
			if add {
				tagSet[name] = true
			} else {
				delete(tagSet, name)
			}
		}
		updated := make([]string, 0, len(tagSet))
		for t := range tagSet {
			updated = append(updated, t)
		}
		_ = h.repo.ReplaceItemTaxonomies(r.Context(), itemID, "tag", updated)
		httpx.NoContent(w)
	}
}

func (h *Handler) getItemTagNames(r *http.Request, itemID string) []string {
	if h.store == nil {
		return nil
	}
	rows, err := h.store.Reader.QueryContext(r.Context(), `
		SELECT t.name FROM item_taxonomies it
		JOIN taxonomies t ON t.id = it.taxonomy_id
		WHERE it.item_id = ? AND t.kind = 'tag'`, itemID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			out = append(out, name)
		}
	}
	return out
}

func (h *Handler) handleItemVisibility(isPublic bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		itemID := guid.Normalize(chi.URLParam(r, "Id"))
		rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		if err != nil {
			slog.Error("internal error in compatmedia item handler", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		callerID, isAdmin := h.callerIdentity(r)
		if callerID != "" || isAdmin {
			if !isAdmin {
				if strings.EqualFold(rec.Type, "Playlist") {
					ownerID := guid.Normalize(rec.ParentID)
					if ownerID == "" || ownerID != callerID {
						httpx.Error(w, http.StatusForbidden, "forbidden")
						return
					}
				} else {
					httpx.Error(w, http.StatusForbidden, "forbidden")
					return
				}
			}
		}
		_ = h.setConfigJSON(r.Context(), "item_visibility_"+itemID, map[string]any{"IsPublic": isPublic})
		httpx.NoContent(w)
	}
}

func extractNormalizedIDs(body map[string]any, q httpx.Query) []string {
	seen := make(map[string]struct{})
	var out []string
	addID := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			norm := guid.Normalize(strings.TrimSpace(part))
			if norm == "" {
				continue
			}
			if _, exists := seen[norm]; !exists {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	for _, key := range []string{"ItemIds", "Ids", "ItemId", "Id"} {
		if v := q.Get(key); v != "" {
			addID(v)
		}
	}
	for _, key := range []string{"ItemIds", "Ids", "ItemId", "Id"} {
		raw, ok := body[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			addID(v)
		case []any:
			for _, elem := range v {
				if s, ok := elem.(string); ok {
					addID(s)
				}
			}
		case []string:
			for _, s := range v {
				addID(s)
			}
		}
	}
	return out
}

func (h *Handler) handleItemsAccess(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	var body map[string]any
	if r.Body != nil {
		_ = httpx.DecodeJSONLimit(r, &body, 0)
	}
	itemIDs := extractNormalizedIDs(body, q)
	now := time.Now().UTC().Format(time.RFC3339)

	if len(itemIDs) > 0 {
		for _, itemID := range itemIDs {
			rec := map[string]any{}
			_, _ = h.getConfigJSON(r.Context(), "item_access:"+itemID, &rec)
			for k, v := range body {
				if k == "ItemIds" || k == "Ids" {
					continue
				}
				rec[k] = v
			}
			rec["ItemId"] = itemID
			rec["UpdatedAt"] = now
			_ = h.setConfigJSON(r.Context(), "item_access:"+itemID, rec)

			if pub, ok := body["Public"].(bool); ok {
				_ = h.setConfigJSON(r.Context(), "item_visibility_"+itemID, map[string]any{"IsPublic": pub})
			} else if pub, ok := body["IsPublic"].(bool); ok {
				_ = h.setConfigJSON(r.Context(), "item_visibility_"+itemID, map[string]any{"IsPublic": pub})
			}
		}
	} else if len(body) > 0 {
		rec := map[string]any{}
		for k, v := range body {
			rec[k] = v
		}
		rec["UpdatedAt"] = now
		_ = h.setConfigJSON(r.Context(), "items_access_default", rec)
	}
	httpx.NoContent(w)
}

const maxSharedLeaveBatchSize = 100

func rawUsersContainsUser(rawUsers []any, targetUserID string) bool {
	for _, u := range rawUsers {
		switch uv := u.(type) {
		case string:
			if guid.Normalize(uv) == targetUserID {
				return true
			}
		case map[string]any:
			uid, _ := uv["UserId"].(string)
			if uid == "" {
				uid, _ = uv["Id"].(string)
			}
			if guid.Normalize(uid) == targetUserID {
				return true
			}
		}
	}
	return false
}

func (h *Handler) handleSharedLeave(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	var body map[string]any
	if r.Body != nil {
		_ = httpx.DecodeJSONLimit(r, &body, 0)
	}
	callerID, _ := h.callerIdentity(r)
	if callerID == "" {
		callerID = guid.Normalize(strings.TrimSpace(q.Get("UserId")))
	}
	itemIDs := extractNormalizedIDs(body, q)
	if len(itemIDs) > maxSharedLeaveBatchSize {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("too many item ids (max %d)", maxSharedLeaveBatchSize))
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)

	if callerID != "" && len(itemIDs) > 0 {
		for _, itemID := range itemIDs {
			rec := map[string]any{}
			hasAccessRec, _ := h.getConfigJSON(r.Context(), "item_access:"+itemID, &rec)
			rawUsers, _ := rec["Users"].([]any)
			listedInAccess := hasAccessRec && rawUsersContainsUser(rawUsers, callerID)

			if h.repo != nil {
				itemRec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
				if err != nil || itemRec == nil {
					if !listedInAccess {
						continue
					}
				} else if !h.canAccessItemID(r, itemID) && !listedInAccess {
					continue
				}
			} else if !listedInAccess {
				continue
			}

			if rawUsers != nil {
				filtered := make([]any, 0, len(rawUsers))
				for _, u := range rawUsers {
					switch uv := u.(type) {
					case string:
						if guid.Normalize(uv) == callerID {
							continue
						}
					case map[string]any:
						uid, _ := uv["UserId"].(string)
						if uid == "" {
							uid, _ = uv["Id"].(string)
						}
						if guid.Normalize(uid) == callerID {
							continue
						}
					}
					filtered = append(filtered, u)
				}
				rec["Users"] = filtered
			}
			leftUsers := make([]string, 0, 1)
			alreadyLeft := false
			if rawLeft, ok := rec["LeftUserIds"].([]any); ok {
				for _, u := range rawLeft {
					if s, ok := u.(string); ok {
						norm := guid.Normalize(s)
						if norm == callerID {
							alreadyLeft = true
						}
						if norm != "" {
							leftUsers = append(leftUsers, norm)
						}
					}
				}
			}
			if !alreadyLeft {
				leftUsers = append(leftUsers, callerID)
			}
			rec["ItemId"] = itemID
			rec["LeftUserIds"] = leftUsers
			rec["UpdatedAt"] = now
			_ = h.setConfigJSON(r.Context(), "item_access:"+itemID, rec)
		}
	}
	httpx.NoContent(w)
}

// --- RemoteSearch ---

type remoteSearchQuery struct {
	SearchInfo struct {
		Name              string            `json:"Name"`
		Year              int               `json:"Year"`
		ProviderIds       map[string]string `json:"ProviderIds"`
		IndexNumber       *int              `json:"IndexNumber"`
		ParentIndexNumber *int              `json:"ParentIndexNumber"`
		SeriesProviderIds map[string]string `json:"SeriesProviderIds"`
	} `json:"SearchInfo"`
	ItemId                   string `json:"ItemId"`
	SearchProviderName       string `json:"SearchProviderName"`
	IncludeDisabledProviders bool   `json:"IncludeDisabledProviders"`
}

type remoteSearchResult struct {
	Name               string            `json:"Name"`
	ProductionYear     *int              `json:"ProductionYear,omitempty"`
	PremiereDate       string            `json:"PremiereDate,omitempty"`
	ImageUrl           string            `json:"ImageUrl,omitempty"`
	SearchProviderName string            `json:"SearchProviderName"`
	Overview           string            `json:"Overview,omitempty"`
	ProviderIds        map[string]string `json:"ProviderIds,omitempty"`
}

type candidateSearcher interface {
	SearchCandidates(ctx context.Context, itemType, query string, year int, lang string) ([]plugins.MetadataResult, error)
}

func (h *Handler) handleRemoteSearch(itemType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req remoteSearchQuery
		if r.Body != nil {
			_ = httpx.DecodeJSONLimit(r, &req, 0)
		}

		title := strings.TrimSpace(req.SearchInfo.Name)
		year := req.SearchInfo.Year
		var seasonNum, episodeNum int
		var hasSeasonNum, hasEpisodeNum bool
		if strings.EqualFold(itemType, "Season") && req.SearchInfo.IndexNumber != nil {
			seasonNum = *req.SearchInfo.IndexNumber
			hasSeasonNum = true
		} else if strings.EqualFold(itemType, "Episode") {
			if req.SearchInfo.ParentIndexNumber != nil {
				seasonNum = *req.SearchInfo.ParentIndexNumber
				hasSeasonNum = true
			}
			if req.SearchInfo.IndexNumber != nil {
				episodeNum = *req.SearchInfo.IndexNumber
				hasEpisodeNum = true
			}
		}

		providerIDs := make(map[string]string)
		mergeProviderIDs := func(src map[string]string, overwrite bool) {
			for k, v := range src {
				if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
					continue
				}
				if !overwrite {
					exists := false
					for ek := range providerIDs {
						if strings.EqualFold(ek, k) {
							exists = true
							break
						}
					}
					if exists {
						continue
					}
				}
				providerIDs[k] = v
			}
		}
		mergeProviderIDs(req.SearchInfo.SeriesProviderIds, true)
		mergeProviderIDs(req.SearchInfo.ProviderIds, true)

		isSeasonOrEpisode := strings.EqualFold(itemType, "Season") || strings.EqualFold(itemType, "Episode")
		if isSeasonOrEpisode && strings.TrimSpace(req.ItemId) != "" && h.repo != nil {
			if rec, err := h.repo.GetItemRecordByID(r.Context(), guid.Normalize(req.ItemId)); err == nil && rec != nil {
				if title == "" {
					title = strings.TrimSpace(rec.Name)
				}
				if strings.EqualFold(itemType, "Season") && !hasSeasonNum && rec.IndexNumber != nil {
					seasonNum = *rec.IndexNumber
					hasSeasonNum = true
				}
				if strings.EqualFold(itemType, "Episode") {
					if !hasSeasonNum && rec.ParentIndexNumber != nil {
						seasonNum = *rec.ParentIndexNumber
						hasSeasonNum = true
					}
					if !hasEpisodeNum && rec.IndexNumber != nil {
						episodeNum = *rec.IndexNumber
						hasEpisodeNum = true
					}
				}
				mergeProviderIDs(rec.Extra.ProviderIDs, false)
				// Always walk up to parent Series to fill in missing ProviderIDs keys without overwriting explicitly supplied ones.
				if rec.ParentID != "" {
					parentID := rec.ParentID
					for depth := 0; depth < 2 && parentID != ""; depth++ {
						parentRec, pErr := h.repo.GetItemRecordByID(r.Context(), parentID)
						if pErr != nil || parentRec == nil {
							break
						}
						if strings.EqualFold(parentRec.Type, "Series") {
							mergeProviderIDs(parentRec.Extra.ProviderIDs, false)
							if title == "" {
								title = strings.TrimSpace(parentRec.Name)
							}
							break
						}
						parentID = parentRec.ParentID
					}
				}
			}
		}

		results := make([]remoteSearchResult, 0)
		if h.registry != nil && (title != "" || len(providerIDs) > 0) {
			lang := "zh-CN"
			if h.cfg != nil {
				if cfgLang := h.cfg.Snapshot().TMDBLanguage; cfgLang != "" {
					lang = cfgLang
				}
			}
			mq := plugins.MediaQuery{
				ItemType:      itemType,
				Title:         title,
				Year:          year,
				SeasonNumber:  seasonNum,
				EpisodeNumber: episodeNum,
				ProviderIDs:   providerIDs,
				Language:      lang,
			}
			for _, p := range h.registry.MetadataProviders() {
				manifest := p.Manifest()
				if req.SearchProviderName != "" &&
					!strings.EqualFold(req.SearchProviderName, manifest.Name) &&
					!(strings.EqualFold(req.SearchProviderName, "TheMovieDb") && strings.Contains(strings.ToLower(manifest.ID), "tmdb")) {
					continue
				}
				if cs, ok := p.(candidateSearcher); ok && !isSeasonOrEpisode && title != "" && len(providerIDs) == 0 {
					candidates, err := cs.SearchCandidates(r.Context(), itemType, title, year, lang)
					if err == nil && len(candidates) > 0 {
						for _, c := range candidates {
							if len(results) >= 10 {
								break
							}
							var yr *int
							if c.Year > 0 {
								y := c.Year
								yr = &y
							}
							results = append(results, remoteSearchResult{
								Name:               nonEmpty(c.Name, title),
								ProductionYear:     yr,
								PremiereDate:       c.PremiereDate,
								ImageUrl:           c.PosterURL,
								SearchProviderName: manifest.Name,
								Overview:           c.Overview,
								ProviderIds:        c.ProviderIDs,
							})
						}
						continue
					}
				}
				meta, err := p.FetchMetadata(r.Context(), mq)
				if err != nil || meta == nil {
					continue
				}
				var yr *int
				if meta.Year > 0 {
					y := meta.Year
					yr = &y
				}
				results = append(results, remoteSearchResult{
					Name:               nonEmpty(meta.Name, title),
					ProductionYear:     yr,
					PremiereDate:       meta.PremiereDate,
					ImageUrl:           meta.PosterURL,
					SearchProviderName: manifest.Name,
					Overview:           meta.Overview,
					ProviderIds:        meta.ProviderIDs,
				})
			}
		}
		httpx.JSON(w, http.StatusOK, results)
	}
}

func (h *Handler) handleRemoteSearchApply(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	q := httpx.ParseQuery(r)
	replaceAllImages := true
	if b := q.Bool("ReplaceAllImages"); b != nil {
		replaceAllImages = *b
	}

	var res remoteSearchResult
	if r.Body != nil {
		_ = httpx.DecodeJSONLimit(r, &res, 0)
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}

	wasLocked := rec.Extra.LockData
	origLockedFields := append([]string(nil), rec.Extra.LockedFields...)
	allMetaLocked := wasLocked && len(origLockedFields) == 0

	if !allMetaLocked {
		if res.Name != "" && !isItemFieldLocked(&rec.Extra, "Name") {
			rec.Name = res.Name
			if !isItemFieldLocked(&rec.Extra, "SortName") {
				rec.SortName = strings.ToLower(res.Name)
			}
		}
		if res.Overview != "" && !isItemFieldLocked(&rec.Extra, "Overview") {
			rec.Extra.Overview = res.Overview
		}
		if res.ProductionYear != nil && !isItemFieldLocked(&rec.Extra, "ProductionYear") {
			rec.ProductionYear = res.ProductionYear
		}
		if len(res.ProviderIds) > 0 && !isItemFieldLocked(&rec.Extra, "ProviderIds") {
			rec.Extra.ProviderIDs = res.ProviderIds
		}
	}
	if wasLocked && h.scanner != nil && (!allMetaLocked || replaceAllImages) {
		rec.Extra.LockData = false
		if allMetaLocked {
			rec.Extra.LockedFields = mergeUniqueStrings(rec.Extra.LockedFields, allLockableMetadataFields)
		}
	}
	rec.DateModified = time.Now().Unix()
	rec.Etag = guid.New()[:16]
	if err := h.repo.UpsertItem(r.Context(), rec); err != nil {
		slog.Error("failed to update item", "item_id", rec.ID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to update item")
		return
	}

	if h.scanner != nil {
		refreshCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		if !allMetaLocked || replaceAllImages {
			_ = h.scanner.RefreshItem(refreshCtx, itemID, !allMetaLocked, replaceAllImages)
		}
		if wasLocked {
			if cur, gErr := h.repo.GetItemRecordByID(refreshCtx, itemID); gErr == nil && cur != nil {
				cur.Extra.LockData = true
				if allMetaLocked {
					cur.Extra.LockedFields = origLockedFields
				}
				_ = h.repo.UpsertItem(refreshCtx, cur)
			}
		}
	}
	httpx.NoContent(w)
}

// --- Item Relations & Details ---

func (h *Handler) handleExternalIDInfos(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if err != nil {
		httpx.JSON(w, http.StatusOK, []map[string]any{})
		return
	}
	httpx.JSON(w, http.StatusOK, buildExternalIDInfos(rec))
}

func buildExternalIDInfos(rec *sqlite.ItemRecord) []map[string]any {
	out := []map[string]any{
		{"Name": "TheMovieDb", "Key": "Tmdb", "UrlFormatString": "https://www.themoviedb.org/movie/{0}"},
		{"Name": "IMDb", "Key": "Imdb", "UrlFormatString": "https://www.imdb.com/title/{0}"},
	}
	if rec != nil && strings.EqualFold(rec.Type, "Series") {
		out[0]["UrlFormatString"] = "https://www.themoviedb.org/tv/{0}"
		out = append(out, map[string]any{
			"Name":            "TheTVDB",
			"Key":             "Tvdb",
			"UrlFormatString": "https://thetvdb.com/?tab=series&id={0}",
		})
	}
	return out
}

func (h *Handler) handleItemAncestors(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	userID := h.resolveUserID(r, q)

	ancestors := make([]dto.BaseItemDto, 0)
	if h.store != nil {
		rows, err := h.store.Reader.QueryContext(r.Context(),
			`SELECT ancestor_id FROM item_ancestors WHERE descendant_id = ? ORDER BY depth ASC`, itemID)
		if err == nil {
			var ids []string
			for rows.Next() {
				var aid string
				if err := rows.Scan(&aid); err == nil && aid != itemID {
					ids = append(ids, aid)
				}
			}
			rows.Close()
			allowedLibs := h.allowedLibrariesForRequest(r, userID)
			userPol := h.userExtendedPolicyForRequest(r, userID)
			for _, aid := range ids {
				if rec, err := h.repo.GetItemRecordByID(r.Context(), aid); err == nil && rec != nil {
					if !h.canAccessItem(r, rec) {
						continue
					}
					if it, err := h.repo.GetItemByID(r.Context(), h.serverID(), userID, aid); err == nil && it != nil {
						ancestors = append(ancestors, *it)
					}
				} else if lib, err := h.repo.GetLibrary(r.Context(), aid); err == nil && lib != nil {
					if !isLibraryAllowed(lib.ID, allowedLibs) {
						continue
					}
					if !userPol.IsAdministrator && !h.repo.CanUserAccessLibrary(r.Context(), userPol, lib.ID) {
						continue
					}
					ancestors = append(ancestors, dto.BaseItemDto{
						Id:                lib.ID,
						Name:              lib.Name,
						ServerId:          h.serverID(),
						Type:              "CollectionFolder",
						CollectionType:    lib.CollectionType,
						IsFolder:          true,
						ImageTags:         map[string]string{},
						BackdropImageTags: []string{},
					})
				}
			}
		}
	}
	h.sanitizeItemsPathsForCaller(r, ancestors)
	httpx.JSON(w, http.StatusOK, ancestors)
}

func matchesBlockUnratedItemType(itemType, mediaType string, blockUnrated []string) bool {
	if strings.EqualFold(itemType, "CollectionFolder") ||
		strings.EqualFold(itemType, "Folder") ||
		strings.EqualFold(itemType, "UserView") ||
		strings.EqualFold(itemType, "Person") ||
		strings.EqualFold(itemType, "Genre") ||
		strings.EqualFold(itemType, "MusicGenre") ||
		strings.EqualFold(itemType, "GameGenre") ||
		strings.EqualFold(itemType, "Studio") {
		return false
	}
	for _, b := range blockUnrated {
		t := strings.TrimSpace(b)
		if t == "" {
			continue
		}
		if t == "*" || strings.EqualFold(t, "All") || strings.EqualFold(t, itemType) || (mediaType != "" && strings.EqualFold(t, mediaType)) {
			return true
		}
		if strings.EqualFold(t, "Series") && (strings.EqualFold(itemType, "Season") || strings.EqualFold(itemType, "Episode")) {
			return true
		}
		if strings.EqualFold(t, "Music") && (strings.EqualFold(itemType, "Audio") || strings.EqualFold(itemType, "MusicAlbum") || strings.EqualFold(itemType, "MusicArtist") || strings.EqualFold(mediaType, "Audio")) {
			return true
		}
	}
	return false
}

func (h *Handler) isItemBlockedByExtendedPolicy(ctx context.Context, item *sqlite.ItemRecord, pol dto.UserPolicy) bool {
	if item == nil || h.repo == nil || pol.IsAdministrator {
		return false
	}
	if len(pol.BlockUnratedItems) > 0 && matchesBlockUnratedItemType(item.Type, item.MediaType, pol.BlockUnratedItems) {
		rating := strings.TrimSpace(item.OfficialRating)
		if rating == "" && item.SeriesID != "" {
			if sRec, err := h.repo.GetItemRecordByID(ctx, item.SeriesID); err == nil && sRec != nil {
				rating = strings.TrimSpace(sRec.OfficialRating)
			}
		}
		if rating == "" {
			return true
		}
	}
	if len(pol.AllowedTags) > 0 {
		allowSet := make(map[string]bool, len(pol.AllowedTags))
		for _, t := range pol.AllowedTags {
			if s := strings.ToLower(strings.TrimSpace(t)); s != "" {
				allowSet[s] = true
			}
		}
		if len(allowSet) > 0 {
			matched := false
			checkIDs := []string{item.ID}
			if item.SeriesID != "" {
				checkIDs = append(checkIDs, item.SeriesID)
			}
			for _, cid := range checkIDs {
				_, _, tags, err := h.repo.GetTaxonomiesByItemID(ctx, cid)
				if err == nil {
					for _, tg := range tags {
						if allowSet[strings.ToLower(strings.TrimSpace(tg))] {
							matched = true
							break
						}
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				return true
			}
		}
	}
	return false
}

func (h *Handler) filterItemsByPolicy(ctx context.Context, items []dto.BaseItemDto, pol dto.UserPolicy) []dto.BaseItemDto {
	if h.repo == nil || pol.IsAdministrator || len(items) == 0 {
		return items
	}
	filtered := make([]dto.BaseItemDto, 0, len(items))
	for _, it := range items {
		rec, err := h.repo.GetItemRecordByID(ctx, it.Id)
		if err != nil || rec == nil {
			continue
		}
		if blocked, bErr := h.repo.IsItemBlockedByPolicy(ctx, rec, pol); bErr != nil || blocked {
			continue
		}
		filtered = append(filtered, it)
	}
	return filtered
}

func (h *Handler) canAccessItem(r *http.Request, item *sqlite.ItemRecord) bool {
	if item == nil {
		return true
	}
	if strings.EqualFold(item.Type, "Playlist") {
		if !h.canViewPlaylist(r, item.ID, item.ParentID) {
			return false
		}
	} else if !strings.EqualFold(item.Type, "BoxSet") && !strings.EqualFold(item.LibraryID, "collections") {
		allowed := h.allowedLibrariesForRequest(r, "")
		if !isLibraryAllowed(item.LibraryID, allowed) {
			return false
		}
	}
	if h.repo != nil {
		pol := h.userExtendedPolicyForRequest(r, "")
		if !pol.IsAdministrator {
			if blocked, err := h.repo.IsItemBlockedByPolicy(r.Context(), item, pol); err != nil || blocked {
				return false
			}
		}
	}
	return true
}

func (h *Handler) canAccessItemID(r *http.Request, itemID string) bool {
	if h.repo == nil || itemID == "" {
		return true
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return true
	}
	if err != nil || rec == nil {
		return false
	}
	return h.canAccessItem(r, rec)
}

func (h *Handler) canAccessItemOrEntityID(r *http.Request, itemID string) bool {
	if h.repo == nil || itemID == "" {
		return true
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if err == nil && rec != nil {
		return h.canAccessItem(r, rec)
	}
	if !errors.Is(err, sqlite.ErrNotFound) {
		return false
	}
	if !h.isNonAdminCaller(r) {
		return true
	}
	allowed := h.allowedLibrariesForRequest(r, "")
	pol := h.userExtendedPolicyForRequest(r, "")
	if lib, lErr := h.repo.GetLibrary(r.Context(), itemID); lErr == nil && lib != nil {
		return isLibraryAllowed(lib.ID, allowed)
	} else if lErr != nil && !errors.Is(lErr, sqlite.ErrNotFound) {
		return false
	}
	if h.store != nil {
		var exists int
		pErr := h.store.Reader.QueryRowContext(r.Context(), `SELECT 1 FROM people WHERE id = ? LIMIT 1`, itemID).Scan(&exists)
		if pErr == nil {
			return h.isPersonAccessibleByPolicy(r, itemID, allowed, pol)
		}
		if !errors.Is(pErr, sql.ErrNoRows) {
			return false
		}
		tErr := h.store.Reader.QueryRowContext(r.Context(), `SELECT 1 FROM taxonomies WHERE id = ? LIMIT 1`, itemID).Scan(&exists)
		if tErr == nil {
			return h.isTaxonomyAccessibleByPolicy(r, itemID, allowed, pol)
		}
		if !errors.Is(tErr, sql.ErrNoRows) {
			return false
		}
	}
	return true
}

func (h *Handler) callerIdentity(r *http.Request) (userID string, isAdmin bool) {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		return guid.Normalize(ac.UserID()), ac.IsAdmin()
	}
	if h.auth.UserIDFromCtx != nil {
		uid := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if uid != "" {
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), uid); err == nil && u != nil {
					return uid, u.IsAdmin || u.Policy.IsAdministrator
				}
			}
			return uid, false
		}
	}
	return "", false
}

func logAndWritePermissionDenied(w http.ResponseWriter, path string, err error) {
	slog.Error("permission denied reading media file",
		"path", path,
		"uid", os.Geteuid(),
		"gid", os.Getegid(),
		"error", err,
	)
	httpx.Error(w, http.StatusForbidden, "permission denied reading media file")
}

func sanitizeContentDispositionFilename(name string) string {
	name = strings.ReplaceAll(name, "\r", "")
	name = strings.ReplaceAll(name, "\n", "")
	name = strings.ReplaceAll(name, "\\", "\\\\")
	name = strings.ReplaceAll(name, `"`, `\"`)
	if name == "" {
		return "file"
	}
	return name
}

func (h *Handler) handleItemFile(w http.ResponseWriter, r *http.Request) {
	if !h.canDownloadContent(r) {
		httpx.Error(w, http.StatusForbidden, "content downloading is disabled")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) || (err == nil && rec.Path == "") {
		httpx.Error(w, http.StatusNotFound, "item file not found")
		return
	}
	if err != nil {
		slog.Error("failed to load item for file download", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}
	if !h.canAccessItem(r, rec) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if rec.IsFolder {
		httpx.Error(w, http.StatusBadRequest, "cannot download folder")
		return
	}
	if rec.IsStrm || strings.EqualFold(filepath.Ext(rec.Path), ".strm") {
		httpx.Error(w, http.StatusForbidden, "downloading .strm files is not allowed")
		return
	}
	realPath, err := filepath.EvalSymlinks(rec.Path)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, rec.Path, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "file not found on disk")
			return
		}
		httpx.Error(w, http.StatusNotFound, "file not found on disk")
		return
	}
	if strings.EqualFold(filepath.Ext(realPath), ".strm") {
		httpx.Error(w, http.StatusForbidden, "downloading .strm files is not allowed")
		return
	}
	if hasPaths, lErr := h.hasConfiguredLibraryPaths(r.Context()); lErr != nil || (hasPaths && !h.isPathWithinLibraryRoots(r.Context(), realPath)) {
		httpx.Error(w, http.StatusForbidden, "file path outside configured library roots")
		return
	}
	fi, err := os.Lstat(realPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, realPath, err)
			return
		}
		httpx.Error(w, http.StatusNotFound, "file not found on disk")
		return
	}
	if fi.IsDir() {
		httpx.Error(w, http.StatusBadRequest, "cannot download directory")
		return
	}
	if !fi.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "cannot download non-regular file")
		return
	}
	f, err := os.Open(realPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, realPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "file not found on disk")
			return
		}
		slog.Error("failed to open item file", "path", realPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to open item file")
		return
	}
	defer f.Close()
	fStat, err := f.Stat()
	if err != nil {
		slog.Error("failed to stat open item file", "path", realPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to open item file")
		return
	}
	if fStat.IsDir() {
		httpx.Error(w, http.StatusBadRequest, "cannot download directory")
		return
	}
	if !fStat.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "cannot download non-regular file")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, sanitizeContentDispositionFilename(filepath.Base(rec.Path))))
	http.ServeContent(w, r, fStat.Name(), fStat.ModTime(), f)
}

func (h *Handler) handleSimilar(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	seedID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, seedID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	pol := h.userExtendedPolicyForRequest(r, userID)
	limit := clampCompatLimit(q.Int("Limit", 12), 12, 200)
	needsPostFilter := !pol.IsAdministrator && (len(pol.BlockUnratedItems) > 0 || len(pol.AllowedTags) > 0 || !pol.EnableLiveTvAccess)
	fetchLimit := limit
	if needsPostFilter {
		fetchLimit = min(max(limit*4, 100), 1000)
	}
	items, total, err := h.repo.GetSimilarItemsWithPolicy(
		r.Context(),
		h.serverID(),
		userID,
		seedID,
		fetchLimit,
		q.List("Fields"),
		allowed,
		pol.MaxParentalRating,
		pol.BlockedTags,
	)
	if err != nil {
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if needsPostFilter {
		items = h.filterItemsByPolicy(r.Context(), items, pol)
		total = len(items)
		if len(items) > limit {
			items = items[:limit]
		}
	}
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleItemInstantMix(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	seedID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, seedID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	userID := h.resolveUserID(r, q)
	allowed := h.allowedLibrariesForRequest(r, userID)
	pol := h.userExtendedPolicyForRequest(r, userID)
	limit := clampCompatLimit(q.Int("Limit", 50), 50, 300)
	needsPostFilter := !pol.IsAdministrator && (len(pol.BlockUnratedItems) > 0 || len(pol.AllowedTags) > 0 || !pol.EnableLiveTvAccess)
	fetchLimit := limit
	if needsPostFilter {
		fetchLimit = min(max(limit*4, 200), 1000)
	}
	items, total, err := h.repo.GetInstantMixWithPolicy(
		r.Context(),
		h.serverID(),
		userID,
		seedID,
		fetchLimit,
		q.List("Fields"),
		allowed,
		pol.MaxParentalRating,
		pol.BlockedTags,
	)
	if err != nil {
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if needsPostFilter {
		items = h.filterItemsByPolicy(r.Context(), items, pol)
		total = len(items)
		if len(items) > limit {
			items = items[:limit]
		}
	}
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            items,
		TotalRecordCount: total,
	})
}

func (h *Handler) handleEmptyQueryResult(w http.ResponseWriter, _ *http.Request) {
	httpx.JSON(w, http.StatusOK, dto.QueryResult[dto.BaseItemDto]{
		Items:            []dto.BaseItemDto{},
		TotalRecordCount: 0,
	})
}

var specialFeatureExtraTypes = []string{
	"Clip", "Featurette", "BehindTheScenes", "DeletedScene", "Interview", "Scene", "Short", "Extra",
}

func (h *Handler) filterExtrasByParentalPolicy(ctx context.Context, items []dto.BaseItemDto, maxRating *int, blockedTags []string) []dto.BaseItemDto {
	if h.repo == nil || (maxRating == nil && len(blockedTags) == 0) || len(items) == 0 {
		return items
	}
	pol := sqlite.DefaultUserPolicy(false)
	pol.MaxParentalRating = maxRating
	pol.BlockedTags = blockedTags
	return h.filterItemsByPolicy(ctx, items, pol)
}

func (h *Handler) handleLocalTrailers(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if h.repo == nil || itemID == "" {
		httpx.JSON(w, http.StatusOK, []dto.BaseItemDto{})
		return
	}
	userID := h.resolveUserID(r, q)
	items, err := h.repo.GetItemExtras(r.Context(), h.serverID(), userID, itemID, []string{"Trailer"})
	if err != nil {
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	pol := h.userExtendedPolicyForRequest(r, userID)
	items = h.filterItemsByPolicy(r.Context(), items, pol)
	if items == nil {
		items = []dto.BaseItemDto{}
	}
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, items)
}

func (h *Handler) handleSpecialFeatures(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if h.repo == nil || itemID == "" {
		httpx.JSON(w, http.StatusOK, []dto.BaseItemDto{})
		return
	}
	userID := h.resolveUserID(r, q)
	items, err := h.repo.GetItemExtras(r.Context(), h.serverID(), userID, itemID, specialFeatureExtraTypes)
	if err != nil {
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	pol := h.userExtendedPolicyForRequest(r, userID)
	items = h.filterItemsByPolicy(r.Context(), items, pol)
	if items == nil {
		items = []dto.BaseItemDto{}
	}
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, items)
}

func (h *Handler) handleThemeSongs(w http.ResponseWriter, r *http.Request) {
	h.serveThemeMediaByTypes(w, r, []string{"ThemeSong"})
}

func (h *Handler) handleThemeVideos(w http.ResponseWriter, r *http.Request) {
	h.serveThemeMediaByTypes(w, r, []string{"ThemeVideo"})
}

func (h *Handler) serveThemeMediaByTypes(w http.ResponseWriter, r *http.Request, extraTypes []string) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	ownerID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, ownerID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	items := []dto.BaseItemDto{}
	if h.repo != nil && ownerID != "" {
		userID := h.resolveUserID(r, q)
		var err error
		items, err = h.repo.GetItemExtras(r.Context(), h.serverID(), userID, ownerID, extraTypes)
		if err != nil {
			slog.Error("internal error in compatmedia item handler", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		pol := h.userExtendedPolicyForRequest(r, userID)
		items = h.filterItemsByPolicy(r.Context(), items, pol)
		if items == nil {
			items = []dto.BaseItemDto{}
		}
	}
	h.sanitizeItemsPathsForCaller(r, items)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"Items":            items,
		"TotalRecordCount": len(items),
		"OwnerId":          ownerID,
	})
}

func (h *Handler) handleAllThemeMedia(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	if targetUID := q.Get("UserId"); targetUID != "" && !h.canAccessUserData(r, targetUID) {
		httpx.Error(w, http.StatusForbidden, "forbidden")
		return
	}
	ownerID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, ownerID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	themeSongs := []dto.BaseItemDto{}
	themeVideos := []dto.BaseItemDto{}
	if h.repo != nil && ownerID != "" {
		userID := h.resolveUserID(r, q)
		allThemes, err := h.repo.GetItemExtras(r.Context(), h.serverID(), userID, ownerID, []string{"ThemeSong", "ThemeVideo"})
		if err != nil {
			slog.Error("internal error in compatmedia item handler", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
		pol := h.userExtendedPolicyForRequest(r, userID)
		allThemes = h.filterItemsByPolicy(r.Context(), allThemes, pol)
		h.sanitizeItemsPathsForCaller(r, allThemes)
		for _, it := range allThemes {
			if strings.EqualFold(it.ExtraType, "ThemeSong") {
				themeSongs = append(themeSongs, it)
			} else if strings.EqualFold(it.ExtraType, "ThemeVideo") {
				themeVideos = append(themeVideos, it)
			}
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"ThemeVideosResult": map[string]any{
			"Items":            themeVideos,
			"TotalRecordCount": len(themeVideos),
			"OwnerId":          ownerID,
		},
		"ThemeSongsResult": map[string]any{
			"Items":            themeSongs,
			"TotalRecordCount": len(themeSongs),
			"OwnerId":          ownerID,
		},
		"SoundtrackSongsResult": map[string]any{
			"Items":            []dto.BaseItemDto{},
			"TotalRecordCount": 0,
			"OwnerId":          ownerID,
		},
	})
}

func (h *Handler) buildThumbnailSetPayload(r *http.Request) (map[string]any, bool) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if itemID != "" && !h.canAccessItemID(r, itemID) {
		return nil, false
	}
	q := httpx.ParseQuery(r)
	mediaSourceID := guid.Normalize(q.Get("MediaSourceId"))
	width := transcode.ParseBIFWidthParam(q.Get("Width"))
	thumbs := []map[string]any{}
	aspectRatio := 1.777

	if h.repo != nil && itemID != "" {
		if sources, err := h.repo.GetMediaSourcesByItemID(r.Context(), itemID); err == nil && len(sources) > 0 {
			var selected *sqlite.MediaSourceRecord
			if mediaSourceID != "" {
				for i := range sources {
					if guid.Normalize(sources[i].ID) == mediaSourceID {
						selected = &sources[i]
						break
					}
				}
			}
			if selected == nil {
				selected = &sources[0]
			}
			for _, st := range selected.Streams {
				if strings.EqualFold(st.StreamType, "Video") && st.Width > 0 && st.Height > 0 {
					aspectRatio = float64(st.Width) / float64(st.Height)
					break
				}
			}
		}
	}

	if h.extractor != nil && itemID != "" {
		mediaPath := h.resolveMediaSourcePath(r.Context(), itemID, mediaSourceID)
		if bifPath := h.extractor.FindExistingBIF(mediaPath, itemID, width); bifPath != "" {
			if meta, err := transcode.ReadBIFMetadata(bifPath); err == nil && len(meta.FrameTimestampsMs) > 0 {
				thumbs = make([]map[string]any, 0, len(meta.FrameTimestampsMs))
				for _, ms := range meta.FrameTimestampsMs {
					thumbs = append(thumbs, map[string]any{
						"PositionTicks": int64(ms) * 10_000,
						"ImageTag":      fmt.Sprintf("bif-%d", width),
					})
				}
			}
		}
	}
	return map[string]any{
		"AspectRatio": aspectRatio,
		"Thumbnails":  thumbs,
	}, true
}

func (h *Handler) handleItemThumbnails(w http.ResponseWriter, r *http.Request) {
	payload, ok := h.buildThumbnailSetPayload(r)
	if !ok {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	httpx.JSON(w, http.StatusOK, payload)
}

func (h *Handler) handleItemThumbnailSet(w http.ResponseWriter, r *http.Request) {
	payload, ok := h.buildThumbnailSetPayload(r)
	if !ok {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	httpx.JSON(w, http.StatusOK, payload)
}

// --- Subtitles, Videos & Audio HLS ---

const maxSubtitleUploadBytes = 5 * 1024 * 1024 // 5MB

var allowedSubtitleFormats = map[string]bool{
	"srt": true,
	"ass": true,
	"ssa": true,
	"vtt": true,
	"sub": true,
}

func sanitizeSubtitleLang(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "und"
	}
	return b.String()
}

func resolvePathForContainment(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	// If the target or intermediate directory does not exist yet, walk up to the nearest existing ancestor.
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			break
		}
		tail = append(tail, base)
		if resolvedDir, err := filepath.EvalSymlinks(parent); err == nil {
			out := filepath.Clean(resolvedDir)
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return out
		}
		cur = parent
	}
	return clean
}

func (h *Handler) isPathWithinItemSubtitleCache(itemID, targetPath string) bool {
	itemID = guid.Normalize(itemID)
	if itemID == "" {
		return false
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	if cleanTarget == "" || cleanTarget == "." {
		return false
	}
	if lfi, err := os.Lstat(cleanTarget); err == nil && lfi.Mode()&os.ModeSymlink != 0 {
		if _, sErr := filepath.EvalSymlinks(cleanTarget); sErr != nil {
			return false
		}
	}
	cacheDir := filepath.Join(os.TempDir(), "ambra-subtitles", itemID)
	if h.cfg != nil && strings.TrimSpace(h.cfg.SubtitleCacheDir()) != "" {
		cacheDir = filepath.Join(h.cfg.SubtitleCacheDir(), "downloaded", itemID)
	}
	root := resolvePathForContainment(cacheDir)
	target := resolvePathForContainment(cleanTarget)
	if root == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (h *Handler) hasConfiguredLibraryPaths(ctx context.Context) (bool, error) {
	if h.repo == nil {
		return false, nil
	}
	libs, err := h.repo.ListLibraries(ctx)
	if err != nil {
		return false, err
	}
	for _, lib := range libs {
		for _, rootPath := range lib.Paths {
			if strings.TrimSpace(rootPath) != "" {
				return true, nil
			}
		}
	}
	return false, nil
}

func (h *Handler) isPathWithinLibraryRoots(ctx context.Context, targetPath string) bool {
	if h.repo == nil {
		return false
	}
	target := resolvePathForContainment(targetPath)
	if target == "" {
		return false
	}
	libs, err := h.repo.ListLibraries(ctx)
	if err != nil {
		return false
	}
	for _, lib := range libs {
		for _, rootPath := range lib.Paths {
			root := resolvePathForContainment(rootPath)
			if root == "" {
				continue
			}
			rel, err := filepath.Rel(root, target)
			if err != nil {
				continue
			}
			if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				return true
			}
		}
	}
	return false
}

func (h *Handler) handleUploadSubtitle(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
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
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if !h.canAccessItem(r, rec) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	var req struct {
		Language string `json:"Language"`
		Format   string `json:"Format"`
		IsForced bool   `json:"IsForced"`
		Data     string `json:"Data"`
	}
	if r.Body == nil {
		httpx.Error(w, http.StatusBadRequest, "request body is required")
		return
	}
	// Limit JSON payload (~8MB accommodates 5MB base64-encoded subtitle + JSON envelope)
	if err := httpx.DecodeJSONLimit(r, &req, 8*1024*1024); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid json body")
		return
	}

	format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(req.Format)), ".")
	if !allowedSubtitleFormats[format] {
		httpx.Error(w, http.StatusBadRequest, "unsupported subtitle format")
		return
	}

	rawData := strings.TrimSpace(req.Data)
	if rawData == "" {
		httpx.Error(w, http.StatusBadRequest, "subtitle data is required")
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(rawData)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(rawData)
	}
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid base64 subtitle data")
		return
	}
	if len(decoded) == 0 {
		httpx.Error(w, http.StatusBadRequest, "subtitle data is empty")
		return
	}
	if len(decoded) > maxSubtitleUploadBytes {
		httpx.Error(w, http.StatusRequestEntityTooLarge, "subtitle exceeds 5MB limit")
		return
	}

	q := httpx.ParseQuery(r)
	requestedMSID := guid.Normalize(q.Get("MediaSourceId"))
	var (
		mediaSourceID  string
		mediaPath      string
		needsMinimalMS bool
	)
	if requestedMSID != "" && h.store != nil {
		var p sql.NullString
		msErr := h.store.Reader.QueryRowContext(r.Context(),
			`SELECT id, path FROM item_media_sources WHERE item_id = ? AND id = ? LIMIT 1`,
			itemID, requestedMSID,
		).Scan(&mediaSourceID, &p)
		if errors.Is(msErr, sql.ErrNoRows) {
			if requestedMSID == itemID {
				type existingMS struct {
					id   string
					path string
				}
				msRows, qErr := h.store.Reader.QueryContext(r.Context(),
					`SELECT id, COALESCE(path, '') FROM item_media_sources WHERE item_id = ? ORDER BY rowid ASC LIMIT 2`,
					itemID,
				)
				if qErr != nil {
					slog.Error("failed to list media sources for subtitle upload", "item_id", itemID, "error", qErr)
					httpx.Error(w, http.StatusInternalServerError, "failed to load media source")
					return
				}
				var existing []existingMS
				for msRows.Next() {
					var em existingMS
					if scanErr := msRows.Scan(&em.id, &em.path); scanErr != nil {
						_ = msRows.Close()
						slog.Error("failed to scan media source for subtitle upload", "item_id", itemID, "error", scanErr)
						httpx.Error(w, http.StatusInternalServerError, "failed to load media source")
						return
					}
					existing = append(existing, em)
				}
				if err := msRows.Err(); err != nil {
					_ = msRows.Close()
					slog.Error("failed to iterate media sources for subtitle upload", "item_id", itemID, "error", err)
					httpx.Error(w, http.StatusInternalServerError, "failed to load media source")
					return
				}
				_ = msRows.Close()

				switch len(existing) {
				case 1:
					mediaSourceID = existing[0].id
					mediaPath = strings.TrimSpace(existing[0].path)
					if mediaPath == "" {
						mediaPath = strings.TrimSpace(rec.Path)
					}
				case 0:
					if strings.TrimSpace(rec.Path) == "" {
						httpx.Error(w, http.StatusNotFound, "media source not found")
						return
					}
					mediaSourceID = itemID
					mediaPath = rec.Path
					needsMinimalMS = true
				default:
					httpx.Error(w, http.StatusBadRequest, "specify a valid MediaSourceId for multi-version item")
					return
				}
			} else {
				httpx.Error(w, http.StatusNotFound, "media source not found")
				return
			}
		} else if msErr != nil {
			slog.Error("failed to look up media source for subtitle upload", "item_id", itemID, "media_source_id", requestedMSID, "error", msErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to load media source")
			return
		} else {
			mediaPath = strings.TrimSpace(p.String)
		}
	} else {
		mediaPath = h.resolveMediaSourcePath(r.Context(), itemID, requestedMSID)
	}
	if strings.TrimSpace(mediaPath) == "" {
		httpx.Error(w, http.StatusBadRequest, "item has no media file path")
		return
	}

	lang := sanitizeSubtitleLang(req.Language)
	videoDir := filepath.Dir(mediaPath)
	videoBase := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	destPath := filepath.Join(videoDir, fmt.Sprintf("%s.%s.%s", videoBase, lang, format))

	if !h.isPathWithinLibraryRoots(r.Context(), destPath) {
		httpx.Error(w, http.StatusForbidden, "target subtitle path is outside configured library roots")
		return
	}

	_, preStatErr := os.Lstat(destPath)
	existedBefore := !errors.Is(preStatErr, os.ErrNotExist)
	cleanupNewFile := func() {
		if !existedBefore {
			_ = os.Remove(destPath)
		}
	}

	tmpPath := destPath + ".tmp." + guid.New()[:8]
	if err := os.WriteFile(tmpPath, decoded, 0o644); err != nil {
		slog.Error("failed to write uploaded subtitle", "path", tmpPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle file")
		return
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		slog.Error("failed to rename uploaded subtitle", "path", destPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle file")
		return
	}

	if h.store != nil {
		if mediaSourceID == "" {
			_ = h.store.Reader.QueryRowContext(r.Context(),
				`SELECT id FROM item_media_sources WHERE item_id = ? ORDER BY rowid ASC LIMIT 1`,
				itemID,
			).Scan(&mediaSourceID)
		}
		if mediaSourceID == "" {
			mediaSourceID = itemID
			needsMinimalMS = true
		}

		cls := scanner.ClassifySubtitle(filepath.Base(destPath), format)
		streamLang := lang
		if cls.Language != "" && cls.Language != "und" {
			streamLang = cls.Language
		}
		isForcedInt := 0
		if req.IsForced || cls.IsForced {
			isForcedInt = 1
		}

		tx, txErr := h.store.Writer.BeginTx(r.Context(), nil)
		if txErr != nil {
			cleanupNewFile()
			slog.Error("failed to begin subtitle metadata transaction", "item_id", itemID, "error", txErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle metadata")
			return
		}
		defer func() { _ = tx.Rollback() }()

		if needsMinimalMS {
			if err := ensureMinimalMediaSourceTx(r.Context(), tx, itemID, mediaPath); err != nil {
				cleanupNewFile()
				slog.Error("failed to ensure minimal media source for subtitle upload", "item_id", itemID, "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle metadata")
				return
			}
		}

		var existingIdx int
		qErr := tx.QueryRowContext(r.Context(), `
			SELECT stream_index FROM item_media_streams
			WHERE media_source_id = ? AND path = ? AND LOWER(stream_type) = 'subtitle' AND is_external = 1
			LIMIT 1`,
			mediaSourceID, destPath,
		).Scan(&existingIdx)

		if qErr == nil {
			if _, err := tx.ExecContext(r.Context(), `
				UPDATE item_media_streams
				SET codec = ?, language = ?, sub_variant = ?, display_title = ?, title = ?, is_forced = ?
				WHERE media_source_id = ? AND stream_index = ? AND path = ?`,
				format, streamLang, cls.SubVariant, cls.DisplayTitle, filepath.Base(destPath), isForcedInt,
				mediaSourceID, existingIdx, destPath,
			); err != nil {
				cleanupNewFile()
				slog.Error("failed to update subtitle stream record", "item_id", itemID, "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle metadata")
				return
			}
		} else if errors.Is(qErr, sql.ErrNoRows) {
			var maxIdx int
			if err := tx.QueryRowContext(r.Context(),
				`SELECT COALESCE(MAX(stream_index), -1) FROM item_media_streams WHERE item_id = ?`,
				itemID,
			).Scan(&maxIdx); err != nil {
				cleanupNewFile()
				slog.Error("failed to query max subtitle stream index", "item_id", itemID, "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle metadata")
				return
			}
			nextIdx := maxIdx + 1

			if _, err := tx.ExecContext(r.Context(), `
				INSERT INTO item_media_streams (
					media_source_id, item_id, stream_index, stream_type, codec, language, sub_variant,
					display_title, title, width, height, video_range, audio_layout, channels,
					sample_rate, bitrate, is_default, is_forced, is_external, path
				) VALUES (?, ?, ?, 'Subtitle', ?, ?, ?, ?, ?, 0, 0, NULL, NULL, 0, 0, 0, 0, ?, 1, ?)`,
				mediaSourceID, itemID, nextIdx, format, streamLang, cls.SubVariant,
				cls.DisplayTitle, filepath.Base(destPath), isForcedInt, destPath,
			); err != nil {
				cleanupNewFile()
				slog.Error("failed to insert subtitle stream record", "item_id", itemID, "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle metadata")
				return
			}
		} else {
			cleanupNewFile()
			slog.Error("failed to query existing subtitle stream", "item_id", itemID, "error", qErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to load subtitle metadata")
			return
		}
		if err := tx.Commit(); err != nil {
			cleanupNewFile()
			slog.Error("failed to commit subtitle stream record", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle metadata")
			return
		}
	}

	httpx.NoContent(w)
}

var errInvalidMediaSource = errors.New("invalid media source")

func unescapeCompatPathParam(raw string) string {
	if u, err := url.PathUnescape(raw); err == nil {
		return strings.TrimSpace(u)
	}
	return strings.TrimSpace(raw)
}

func ensureMinimalMediaSourceTx(ctx context.Context, tx *sql.Tx, itemID, mediaPath string) error {
	cleanPath := strings.TrimSpace(mediaPath)
	name := itemID
	protocol := "File"
	isRemote := 0
	if cleanPath != "" {
		if isHTTPURL(cleanPath) {
			protocol = "Http"
			isRemote = 1
		} else if base := filepath.Base(cleanPath); base != "" && base != "." && base != string(filepath.Separator) {
			name = base
		}
	}
	_, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO item_media_sources (id, item_id, name, path, protocol, is_remote)
		VALUES (?, ?, ?, ?, ?, ?)`,
		itemID, itemID, name, cleanPath, protocol, isRemote,
	)
	return err
}

func (h *Handler) handleDeleteSubtitle(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	idx, err := strconv.Atoi(chi.URLParam(r, "Index"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid subtitle index")
		return
	}
	if h.store == nil {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}

	q := httpx.ParseQuery(r)
	mediaSourceID := guid.Normalize(q.Get("MediaSourceId"))
	if mediaSourceID != "" {
		var msOwner string
		msErr := h.store.Reader.QueryRowContext(r.Context(),
			`SELECT item_id FROM item_media_sources WHERE id = ? AND item_id = ? LIMIT 1`,
			mediaSourceID, itemID,
		).Scan(&msOwner)
		if errors.Is(msErr, sql.ErrNoRows) {
			httpx.Error(w, http.StatusBadRequest, "invalid media source for item")
			return
		}
		if msErr != nil {
			slog.Error("internal error in compatmedia item handler", "error", msErr)
			httpx.Error(w, http.StatusInternalServerError, "internal server error")
			return
		}
	}

	var (
		matchedMSID string
		subPath     sql.NullString
		isExternal  int
	)
	err = h.store.Reader.QueryRowContext(r.Context(), `
		SELECT media_source_id, path, is_external FROM item_media_streams
		WHERE item_id = ? AND stream_index = ? AND LOWER(stream_type) = 'subtitle'
		  AND (? = '' OR media_source_id = ?)
		ORDER BY rowid ASC
		LIMIT 1`, itemID, idx, mediaSourceID, mediaSourceID,
	).Scan(&matchedMSID, &subPath, &isExternal)
	if errors.Is(err, sql.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}
	if err != nil {
		slog.Error("internal error in compatmedia item handler", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal server error")
		return
	}
	if isExternal == 0 {
		httpx.Error(w, http.StatusBadRequest, "cannot delete embedded subtitle stream")
		return
	}

	cleanPath := strings.TrimSpace(subPath.String)
	if cleanPath != "" {
		if !h.isPathWithinLibraryRoots(r.Context(), cleanPath) && !h.isPathWithinItemSubtitleCache(itemID, cleanPath) {
			httpx.Error(w, http.StatusForbidden, "subtitle path outside configured library roots")
			return
		}
		if err := os.Remove(cleanPath); err != nil && !os.IsNotExist(err) {
			slog.Error("failed to delete subtitle file", "path", cleanPath, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to delete subtitle file")
			return
		}
	}

	if _, err := h.store.Writer.ExecContext(r.Context(), `
		DELETE FROM item_media_streams
		WHERE item_id = ? AND media_source_id = ? AND stream_index = ? AND LOWER(stream_type) = 'subtitle' AND is_external = 1`,
		itemID, matchedMSID, idx,
	); err != nil {
		slog.Error("failed to delete subtitle stream record", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to delete subtitle metadata")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) saveSubtitleBytesAndRegisterStream(
	ctx context.Context,
	itemID string,
	requestedMSID string,
	mediaSourceID string,
	mediaPath string,
	lang string,
	format string,
	isForced bool,
	data []byte,
	allowCacheFallback bool,
) error {
	if requestedMSID != "" && h.store != nil {
		var msPath sql.NullString
		msErr := h.store.Reader.QueryRowContext(ctx,
			`SELECT path FROM item_media_sources WHERE id = ? AND item_id = ? LIMIT 1`,
			requestedMSID, itemID,
		).Scan(&msPath)
		if errors.Is(msErr, sql.ErrNoRows) {
			if requestedMSID == itemID {
				var existingCount int
				if cErr := h.store.Reader.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM item_media_sources WHERE item_id = ?`,
					itemID,
				).Scan(&existingCount); cErr != nil {
					return cErr
				}
				if existingCount > 0 {
					return errInvalidMediaSource
				}
			} else {
				return errInvalidMediaSource
			}
		} else if msErr != nil {
			return msErr
		} else {
			if mediaSourceID == "" {
				mediaSourceID = requestedMSID
			}
			if strings.TrimSpace(msPath.String) != "" {
				mediaPath = strings.TrimSpace(msPath.String)
			}
		}
	}

	lang = sanitizeSubtitleLang(lang)
	format = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(format)), ".")
	if !allowedSubtitleFormats[format] {
		format = "srt"
	}
	forcedSuffix := ""
	if isForced {
		forcedSuffix = ".forced"
	}

	var destPath string
	if strings.TrimSpace(mediaPath) != "" && !isHTTPURL(mediaPath) && !strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		videoDir := filepath.Dir(mediaPath)
		videoBase := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
		candidate := filepath.Join(videoDir, fmt.Sprintf("%s.%s%s.%s", videoBase, lang, forcedSuffix, format))
		if h.isPathWithinLibraryRoots(ctx, candidate) {
			destPath = candidate
		} else if !allowCacheFallback {
			return errDeleteForbidden
		}
	}
	if destPath == "" {
		if !allowCacheFallback {
			return errDeleteForbidden
		}
		cacheDir := filepath.Join(os.TempDir(), "ambra-subtitles", itemID)
		if h.cfg != nil && strings.TrimSpace(h.cfg.SubtitleCacheDir()) != "" {
			cacheDir = filepath.Join(h.cfg.SubtitleCacheDir(), "downloaded", itemID)
		}
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return err
		}
		destPath = filepath.Join(cacheDir, fmt.Sprintf("%s.%s%s.%s", itemID, lang, forcedSuffix, format))
	}

	tmpPath := destPath + ".tmp." + guid.New()[:8]
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	if h.store == nil {
		return nil
	}
	if mediaSourceID == "" {
		_ = h.store.Reader.QueryRowContext(ctx,
			`SELECT id FROM item_media_sources WHERE item_id = ? ORDER BY rowid ASC LIMIT 1`,
			itemID,
		).Scan(&mediaSourceID)
	}
	needsMinimalMS := false
	if mediaSourceID == "" {
		mediaSourceID = itemID
		needsMinimalMS = true
	}

	cls := scanner.ClassifySubtitle(filepath.Base(destPath), format)
	streamLang := lang
	if cls.Language != "" && cls.Language != "und" {
		streamLang = cls.Language
	}
	isForcedInt := 0
	if isForced || cls.IsForced {
		isForcedInt = 1
	}

	tx, txErr := h.store.Writer.BeginTx(ctx, nil)
	if txErr != nil {
		return txErr
	}
	defer func() { _ = tx.Rollback() }()

	if needsMinimalMS || mediaSourceID == itemID {
		if err := ensureMinimalMediaSourceTx(ctx, tx, itemID, mediaPath); err != nil {
			return err
		}
	}

	var existingIdx int
	qErr := tx.QueryRowContext(ctx, `
		SELECT stream_index FROM item_media_streams
		WHERE media_source_id = ? AND path = ? AND LOWER(stream_type) = 'subtitle' AND is_external = 1
		LIMIT 1`,
		mediaSourceID, destPath,
	).Scan(&existingIdx)

	if qErr == nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE item_media_streams
			SET codec = ?, language = ?, sub_variant = ?, display_title = ?, title = ?, is_forced = ?
			WHERE media_source_id = ? AND stream_index = ? AND path = ?`,
			format, streamLang, cls.SubVariant, cls.DisplayTitle, filepath.Base(destPath), isForcedInt,
			mediaSourceID, existingIdx, destPath,
		); err != nil {
			return err
		}
	} else if errors.Is(qErr, sql.ErrNoRows) {
		var maxIdx int
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(stream_index), -1) FROM item_media_streams WHERE item_id = ?`,
			itemID,
		).Scan(&maxIdx); err != nil {
			return err
		}
		nextIdx := maxIdx + 1
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO item_media_streams (
				media_source_id, item_id, stream_index, stream_type, codec, language, sub_variant,
				display_title, title, width, height, video_range, audio_layout, channels,
				sample_rate, bitrate, is_default, is_forced, is_external, path
			) VALUES (?, ?, ?, 'Subtitle', ?, ?, ?, ?, ?, 0, 0, NULL, NULL, 0, 0, 0, 0, ?, 1, ?)`,
			mediaSourceID, itemID, nextIdx, format, streamLang, cls.SubVariant,
			cls.DisplayTitle, filepath.Base(destPath), isForcedInt, destPath,
		); err != nil {
			return err
		}
	} else {
		return qErr
	}
	return tx.Commit()
}

func (h *Handler) handleRemoteSearchSubtitles(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(unescapeCompatPathParam(chi.URLParam(r, "Id")))
	language := unescapeCompatPathParam(chi.URLParam(r, "Language"))
	if h.repo != nil && itemID != "" {
		rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.JSON(w, http.StatusOK, []plugins.RemoteSubtitleInfo{})
			return
		}
		if err != nil {
			slog.Error("failed to load item for remote subtitle search", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to load item")
			return
		}
		if !h.canAccessItem(r, rec) {
			httpx.Error(w, http.StatusForbidden, "access denied")
			return
		}
		if h.registry == nil {
			httpx.JSON(w, http.StatusOK, []plugins.RemoteSubtitleInfo{})
			return
		}
		providers := h.registry.SubtitleProviders()
		if len(providers) == 0 {
			httpx.JSON(w, http.StatusOK, []plugins.RemoteSubtitleInfo{})
			return
		}
		rawPath := strings.TrimSpace(h.resolveMediaSourcePath(r.Context(), rec.ID, ""))
		safeMediaPath := ""
		if rawPath != "" && !isHTTPURL(rawPath) && !strings.EqualFold(filepath.Ext(rawPath), ".strm") {
			if realPath, evalErr := filepath.EvalSymlinks(rawPath); evalErr == nil {
				realPath = filepath.Clean(realPath)
				if h.isPathWithinLibraryRoots(r.Context(), realPath) {
					if fi, stErr := os.Stat(realPath); stErr == nil && fi.Mode().IsRegular() {
						safeMediaPath = realPath
					}
				}
			}
		}
		sq := plugins.SubtitleSearchQuery{
			ItemID:        rec.ID,
			ItemType:      rec.Type,
			Title:         rec.Name,
			OriginalTitle: rec.OriginalTitle,
			Language:      language,
			ProviderIDs:   rec.Extra.ProviderIDs,
			MediaPath:     safeMediaPath,
		}
		if rec.ProductionYear != nil {
			sq.Year = *rec.ProductionYear
		}
		if rec.ParentIndexNumber != nil {
			sq.SeasonNumber = *rec.ParentIndexNumber
		}
		if rec.IndexNumber != nil {
			sq.EpisodeNumber = *rec.IndexNumber
		}
		out := make([]plugins.RemoteSubtitleInfo, 0)
		for _, sp := range providers {
			mf := sp.Manifest()
			hits, sErr := sp.SearchSubtitles(r.Context(), sq)
			if sErr != nil {
				slog.Warn("subtitle provider search failed", "provider", mf.ID, "item_id", itemID, "error", sErr)
				continue
			}
			for _, hit := range hits {
				if hit.ProviderName == "" {
					hit.ProviderName = mf.Name
				}
				if hit.ID != "" && mf.ID != "" && !strings.HasPrefix(strings.ToLower(hit.ID), strings.ToLower(mf.ID)+":") {
					hit.ID = mf.ID + ":" + hit.ID
				}
				out = append(out, hit)
			}
		}
		httpx.JSON(w, http.StatusOK, out)
		return
	}
	httpx.JSON(w, http.StatusOK, []plugins.RemoteSubtitleInfo{})
}

func (h *Handler) downloadSubtitleFromRegistry(ctx context.Context, subtitleID string) (*plugins.SubtitleDownloadResult, error) {
	if h.registry == nil {
		return nil, sqlite.ErrNotFound
	}
	providers := h.registry.SubtitleProviders()
	if len(providers) == 0 {
		return nil, sqlite.ErrNotFound
	}
	subtitleID = strings.TrimSpace(subtitleID)
	if idx := strings.IndexByte(subtitleID, ':'); idx > 0 {
		provPrefix := subtitleID[:idx]
		rawSubID := subtitleID[idx+1:]
		for _, sp := range providers {
			mf := sp.Manifest()
			if strings.EqualFold(mf.ID, provPrefix) || strings.EqualFold(mf.Name, provPrefix) {
				res, err := sp.DownloadSubtitle(ctx, rawSubID)
				if err == nil && res != nil {
					return res, nil
				}
				if err != nil {
					return nil, err
				}
				return nil, sqlite.ErrNotFound
			}
		}
		isKnownPrefix := strings.HasPrefix(strings.ToLower(provPrefix), "ambra.builtin.")
		if !isKnownPrefix {
			for _, mf := range h.registry.List() {
				if strings.EqualFold(mf.ID, provPrefix) || strings.EqualFold(mf.Name, provPrefix) {
					isKnownPrefix = true
					break
				}
			}
		}
		if isKnownPrefix {
			return nil, sqlite.ErrNotFound
		}
	}
	var lastErr error
	for _, sp := range providers {
		res, err := sp.DownloadSubtitle(ctx, subtitleID)
		if err == nil && res != nil {
			return res, nil
		}
		if err != nil && !errors.Is(err, sqlite.ErrNotFound) {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, sqlite.ErrNotFound
}

func (h *Handler) handleDownloadRemoteSubtitle(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(unescapeCompatPathParam(chi.URLParam(r, "Id")))
	subtitleID := unescapeCompatPathParam(chi.URLParam(r, "SubtitleId"))
	if h.registry == nil || len(h.registry.SubtitleProviders()) == 0 {
		httpx.NoContent(w)
		return
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("failed to load item for subtitle download", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load item")
		return
	}
	if !h.canAccessItem(r, rec) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	dlRes, err := h.downloadSubtitleFromRegistry(r.Context(), subtitleID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "subtitle not found")
		return
	}
	if err != nil || dlRes == nil {
		slog.Error("failed to download remote subtitle", "item_id", itemID, "subtitle_id", subtitleID, "error", err)
		httpx.Error(w, http.StatusBadGateway, "failed to download subtitle")
		return
	}
	if len(dlRes.Content) == 0 {
		httpx.Error(w, http.StatusBadGateway, "downloaded subtitle is empty")
		return
	}
	if len(dlRes.Content) > maxSubtitleUploadBytes {
		httpx.Error(w, http.StatusRequestEntityTooLarge, "subtitle exceeds 5MB limit")
		return
	}
	format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(dlRes.Format)), ".")
	if format == "" {
		format = "srt"
	}
	if !allowedSubtitleFormats[format] {
		httpx.Error(w, http.StatusBadRequest, "unsupported subtitle format")
		return
	}

	q := httpx.ParseQuery(r)
	reqMSID := guid.Normalize(q.Get("MediaSourceId"))
	isForced := false
	if b := q.Bool("IsForced"); b != nil && *b {
		isForced = true
	}
	mediaPath := h.resolveMediaSourcePath(r.Context(), itemID, reqMSID)
	if err := h.saveSubtitleBytesAndRegisterStream(r.Context(), itemID, reqMSID, "", mediaPath, dlRes.Language, format, isForced, dlRes.Content, true); err != nil {
		if errors.Is(err, errInvalidMediaSource) {
			httpx.Error(w, http.StatusBadRequest, "invalid media source for item")
			return
		}
		if errors.Is(err, errDeleteForbidden) {
			httpx.Error(w, http.StatusForbidden, "target subtitle path is outside configured library roots")
			return
		}
		slog.Error("failed to persist downloaded subtitle", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to save subtitle")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) handleProviderSubtitleDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	subID := unescapeCompatPathParam(chi.URLParam(r, "Id"))
	if subID != "" && h.registry != nil && len(h.registry.SubtitleProviders()) > 0 {
		if dlRes, err := h.downloadSubtitleFromRegistry(r.Context(), subID); err == nil && dlRes != nil && len(dlRes.Content) > 0 && len(dlRes.Content) <= maxSubtitleUploadBytes {
			format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(dlRes.Format)), ".")
			if format == "" {
				format = "srt"
			}
			if !allowedSubtitleFormats[format] {
				httpx.Error(w, http.StatusBadRequest, "unsupported subtitle format")
				return
			}
			w.Header().Set("Content-Type", subtitleContentType(format))
			w.Header().Set("Cache-Control", "private, max-age=3600")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(dlRes.Content)
			return
		}
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("WEBVTT\n\n"))
}

func (h *Handler) validateLocalMediaForExtraction(ctx context.Context, w http.ResponseWriter, mediaPath string, emptyArrayOnNotFound bool) (string, bool) {
	if isHTTPURL(mediaPath) {
		return mediaPath, true
	}
	writeNotFound := func(msg string) {
		if emptyArrayOnNotFound {
			httpx.JSON(w, http.StatusOK, []videoAttachmentDTO{})
			return
		}
		httpx.Error(w, http.StatusNotFound, msg)
	}
	isInputStrm := strings.EqualFold(filepath.Ext(mediaPath), ".strm")
	realMedia, err := filepath.EvalSymlinks(mediaPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return "", false
		}
		writeNotFound("media file not found")
		return "", false
	}
	isRealStrm := strings.EqualFold(filepath.Ext(realMedia), ".strm")
	if !isInputStrm && isRealStrm {
		httpx.Error(w, http.StatusForbidden, "downloading .strm files is not allowed")
		return "", false
	}
	if isInputStrm && !isRealStrm {
		httpx.Error(w, http.StatusForbidden, "invalid .strm target")
		return "", false
	}
	if hasPaths, lErr := h.hasConfiguredLibraryPaths(ctx); lErr != nil || (hasPaths && !h.isPathWithinLibraryRoots(ctx, realMedia)) {
		httpx.Error(w, http.StatusForbidden, "media path outside configured library roots")
		return "", false
	}
	fi, err := os.Lstat(realMedia)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, realMedia, err)
			return "", false
		}
		writeNotFound("media file not found")
		return "", false
	}
	if !fi.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "invalid media file")
		return "", false
	}
	return realMedia, true
}

func (h *Handler) handleSubtitleStream(w http.ResponseWriter, r *http.Request) {
	pol := h.userExtendedPolicyForRequest(r, "")
	if !pol.IsAdministrator && !pol.EnableMediaPlayback {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	mediaSourceID := guid.Normalize(chi.URLParam(r, "MediaSourceId"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	idx, err := strconv.Atoi(chi.URLParam(r, "Index"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid subtitle index")
		return
	}
	streamFile := strings.ToLower(chi.URLParam(r, "StreamFile"))
	if !strings.HasPrefix(streamFile, "stream.") {
		httpx.Error(w, http.StatusNotFound, "invalid subtitle stream path")
		return
	}
	format := strings.TrimPrefix(streamFile, "stream.")

	q := httpx.ParseQuery(r)
	var startTicks int64
	if rawTicks := chi.URLParam(r, "StartPositionTicks"); rawTicks != "" {
		startTicks, _ = strconv.ParseInt(rawTicks, 10, 64)
	} else {
		startTicks = q.Int64("StartPositionTicks", 0)
	}
	addVttTimeMap := false
	if b := q.Bool("addVttTimeMap"); b != nil {
		addVttTimeMap = *b
	} else if b := q.Bool("AddVttTimeMap"); b != nil {
		addVttTimeMap = *b
	}

	if h.store == nil {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}
	var (
		p          sql.NullString
		isExternal int
		codec      sql.NullString
		rowMSID    sql.NullString
	)
	err = h.store.Reader.QueryRowContext(r.Context(), `
		SELECT path, is_external, codec, media_source_id FROM item_media_streams
		WHERE item_id = ? AND stream_index = ? AND LOWER(stream_type) = 'subtitle'
		  AND (? = '' OR media_source_id = ?)
		LIMIT 1`, itemID, idx, mediaSourceID, mediaSourceID).Scan(&p, &isExternal, &codec, &rowMSID)
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}

	subPath := strings.TrimSpace(p.String)
	effectiveMSID := mediaSourceID
	if effectiveMSID == "" && rowMSID.Valid {
		effectiveMSID = rowMSID.String
	}

	extracted := false
	if isExternal == 0 && subPath == "" {
		if h.extractor == nil {
			httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
			return
		}
		mediaPath := h.resolveMediaSourcePath(r.Context(), itemID, effectiveMSID)
		if mediaPath == "" {
			httpx.Error(w, http.StatusNotFound, "media file not found for subtitle extraction")
			return
		}
		var ok bool
		mediaPath, ok = h.validateLocalMediaForExtraction(r.Context(), w, mediaPath, false)
		if !ok {
			return
		}
		var extractHeaders map[string]string
		mediaPath, extractHeaders, err = h.resolveExtractionMediaTarget(r.Context(), mediaPath)
		if err != nil {
			slog.Error("failed to resolve strm for subtitle extraction", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusBadGateway, "failed to resolve strm stream")
			return
		}
		extractExt := format
		if extractExt == "" {
			extractExt = codec.String
		}
		allowLoopback := h.isAllowedStrmLoopback(mediaPath)
		extractedPath, err := h.extractor.ExtractSubtitleWithOptions(r.Context(), mediaPath, extractHeaders, allowLoopback, itemID, effectiveMSID, idx, extractExt)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				logAndWritePermissionDenied(w, mediaPath, err)
				return
			}
			slog.Error("failed to extract subtitle", "item_id", itemID, "path", mediaPath, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to extract subtitle")
			return
		}
		subPath = extractedPath
		extracted = true
	}
	if subPath == "" {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}

	if !extracted {
		if strings.EqualFold(filepath.Ext(subPath), ".strm") {
			httpx.Error(w, http.StatusForbidden, "downloading .strm files is not allowed")
			return
		}
		realSub, err := filepath.EvalSymlinks(subPath)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				logAndWritePermissionDenied(w, subPath, err)
				return
			}
			httpx.Error(w, http.StatusNotFound, "subtitle file missing")
			return
		}
		if strings.EqualFold(filepath.Ext(realSub), ".strm") {
			httpx.Error(w, http.StatusForbidden, "downloading .strm files is not allowed")
			return
		}
		if !h.isPathWithinItemSubtitleCache(itemID, realSub) {
			if hasPaths, lErr := h.hasConfiguredLibraryPaths(r.Context()); lErr != nil || (hasPaths && !h.isPathWithinLibraryRoots(r.Context(), realSub)) {
				httpx.Error(w, http.StatusForbidden, "subtitle path outside configured library roots")
				return
			}
		}
		fi, err := os.Lstat(realSub)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				logAndWritePermissionDenied(w, realSub, err)
				return
			}
			httpx.Error(w, http.StatusNotFound, "subtitle file missing")
			return
		}
		if !fi.Mode().IsRegular() {
			httpx.Error(w, http.StatusForbidden, "invalid subtitle file")
			return
		}
		subPath = realSub
	}

	ct, data, err := playback.ServeSubtitleWithVTTTimeMap(subPath, format, startTicks, addVttTimeMap)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, subPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "subtitle file missing")
			return
		}
		slog.Error("failed to serve subtitle", "path", subPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to serve subtitle")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func subtitleContentType(format string) string {
	switch strings.ToLower(format) {
	case "vtt", "webvtt":
		return "text/vtt; charset=utf-8"
	case "srt", "subrip":
		return "application/x-subrip; charset=utf-8"
	case "ass", "ssa":
		return "text/x-ssa; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}

type videoAttachmentDTO struct {
	Index    int    `json:"Index"`
	FileName string `json:"FileName"`
	MimeType string `json:"MimeType"`
	Url      string `json:"Url"`
}

func fontContentType(filePath string) string {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".ttc":
		return "font/collection"
	default:
		return "application/octet-stream"
	}
}

func (h *Handler) resolveMediaSourcePath(ctx context.Context, itemID, mediaSourceID string) string {
	if h.store != nil {
		var p sql.NullString
		err := h.store.Reader.QueryRowContext(ctx, `
			SELECT path FROM item_media_sources
			WHERE item_id = ? AND (? = '' OR id = ?)
			ORDER BY rowid ASC LIMIT 1`, itemID, mediaSourceID, mediaSourceID).Scan(&p)
		if err == nil && p.Valid && strings.TrimSpace(p.String) != "" {
			return p.String
		}
	}
	if h.repo != nil {
		if rec, err := h.repo.GetItemRecordByID(ctx, itemID); err == nil && rec != nil && strings.TrimSpace(rec.Path) != "" {
			return rec.Path
		}
	}
	return ""
}

func isHTTPURL(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func readFirstLineStrmURL(strmPath string) (string, error) {
	realStrm, err := filepath.EvalSymlinks(strmPath)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(realStrm)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("strm path must be a regular file")
	}
	f, err := os.Open(realStrm)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimPrefix(sc.Text(), "\uFEFF")
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			candidate := strings.ReplaceAll(line, " ", "%20")
			if !isHTTPURL(candidate) {
				return "", errors.New("strm target must be an http/https url")
			}
			if _, parseErr := url.Parse(candidate); parseErr != nil {
				return "", parseErr
			}
			return candidate, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", errors.New("empty strm file")
}

func (h *Handler) resolveExtractionMediaPath(ctx context.Context, mediaPath string) (string, error) {
	u, _, err := h.resolveExtractionMediaTarget(ctx, mediaPath)
	return u, err
}

func (h *Handler) resolveExtractionMediaTarget(ctx context.Context, mediaPath string) (string, map[string]string, error) {
	if strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		var (
			resolved string
			headers  map[string]string
			err      error
		)
		if h.streamResolverWithHeaders != nil {
			res, rErr := h.streamResolverWithHeaders(ctx, mediaPath)
			if rErr != nil {
				return "", nil, rErr
			}
			if res != nil {
				resolved = res.URL
				headers = res.Headers
			}
		} else if h.streamResolver != nil {
			resolved, err = h.streamResolver(ctx, mediaPath)
		} else {
			resolved, err = readFirstLineStrmURL(mediaPath)
		}
		if err != nil {
			return "", nil, err
		}
		resolved = strings.TrimSpace(resolved)
		if !isHTTPURL(resolved) {
			return "", nil, errors.New("invalid strm target url")
		}
		if err := netutil.ValidateRemoteURL(resolved, true); err != nil {
			return "", nil, err
		}
		return resolved, headers, nil
	}
	if isHTTPURL(mediaPath) {
		if err := netutil.ValidateRemoteURL(mediaPath, true); err != nil {
			return "", nil, err
		}
	}
	return mediaPath, nil, nil
}

func (h *Handler) handleListVideoAttachments(w http.ResponseWriter, r *http.Request) {
	pol := h.userExtendedPolicyForRequest(r, "")
	if !pol.IsAdministrator && !pol.EnableMediaPlayback {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	mediaSourceID := guid.Normalize(chi.URLParam(r, "MediaSourceId"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	mediaPath := h.resolveMediaSourcePath(r.Context(), itemID, mediaSourceID)
	if mediaPath == "" || h.extractor == nil {
		httpx.JSON(w, http.StatusOK, []videoAttachmentDTO{})
		return
	}
	var ok bool
	mediaPath, ok = h.validateLocalMediaForExtraction(r.Context(), w, mediaPath, true)
	if !ok {
		return
	}
	mediaPath, extractHeaders, err := h.resolveExtractionMediaTarget(r.Context(), mediaPath)
	if err != nil {
		slog.Error("failed to resolve strm for attachment listing", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusBadGateway, "failed to resolve strm stream")
		return
	}
	allowLoopback := h.isAllowedStrmLoopback(mediaPath)
	fonts, err := h.extractor.ExtractFontsWithOptions(r.Context(), mediaPath, extractHeaders, allowLoopback, itemID, mediaSourceID)
	if err != nil || len(fonts) == 0 {
		httpx.JSON(w, http.StatusOK, []videoAttachmentDTO{})
		return
	}
	out := make([]videoAttachmentDTO, 0, len(fonts))
	for i, fontPath := range fonts {
		name := filepath.Base(fontPath)
		out = append(out, videoAttachmentDTO{
			Index:    i,
			FileName: name,
			MimeType: fontContentType(name),
			Url:      fmt.Sprintf("/Videos/%s/%s/Attachments/%d", itemID, mediaSourceID, i),
		})
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) handleVideoAttachmentStream(w http.ResponseWriter, r *http.Request) {
	pol := h.userExtendedPolicyForRequest(r, "")
	if !pol.IsAdministrator && !pol.EnableMediaPlayback {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	mediaSourceID := guid.Normalize(chi.URLParam(r, "MediaSourceId"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	idx, err := strconv.Atoi(chi.URLParam(r, "Index"))
	if err != nil || idx < 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid attachment index")
		return
	}
	mediaPath := h.resolveMediaSourcePath(r.Context(), itemID, mediaSourceID)
	if mediaPath == "" || h.extractor == nil {
		httpx.Error(w, http.StatusNotFound, "attachment stream not found")
		return
	}
	var ok bool
	mediaPath, ok = h.validateLocalMediaForExtraction(r.Context(), w, mediaPath, false)
	if !ok {
		return
	}
	var extractHeaders map[string]string
	mediaPath, extractHeaders, err = h.resolveExtractionMediaTarget(r.Context(), mediaPath)
	if err != nil {
		slog.Error("failed to resolve strm for attachment stream", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusBadGateway, "failed to resolve strm stream")
		return
	}
	allowLoopback := h.isAllowedStrmLoopback(mediaPath)
	fonts, err := h.extractor.ExtractFontsWithOptions(r.Context(), mediaPath, extractHeaders, allowLoopback, itemID, mediaSourceID)
	if err != nil || idx >= len(fonts) {
		httpx.Error(w, http.StatusNotFound, "attachment stream not found")
		return
	}
	fontPath := fonts[idx]
	lfi, err := os.Lstat(fontPath)
	if err != nil || !lfi.Mode().IsRegular() {
		httpx.Error(w, http.StatusNotFound, "attachment file not found")
		return
	}
	f, err := os.Open(fontPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, fontPath, err)
			return
		}
		httpx.Error(w, http.StatusNotFound, "attachment file not found")
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		httpx.Error(w, http.StatusNotFound, "attachment file not found")
		return
	}
	etag := fmt.Sprintf(`"%x-%x"`, stat.ModTime().UnixNano(), stat.Size())

	w.Header().Set("Content-Type", fontContentType(fontPath))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("ETag", etag)
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
}

func (h *Handler) handleDeleteAlternateSources(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if _, err := h.repo.SplitItemVersions(r.Context(), itemID); err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		slog.Error("failed to split item versions", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to split item versions")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) handleMergeVersions(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	ids := q.List("Ids")
	if len(ids) < 2 {
		httpx.Error(w, http.StatusBadRequest, "at least two item ids are required")
		return
	}
	if _, _, err := h.repo.MergeItemVersions(r.Context(), ids); err != nil {
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "item not found")
			return
		}
		lowerMsg := strings.ToLower(err.Error())
		if strings.Contains(lowerMsg, "at least 2") ||
			strings.Contains(lowerMsg, "cannot merge") {
			httpx.Error(w, http.StatusBadRequest, "invalid items for version merge")
			return
		}
		slog.Error("failed to merge item versions", "ids", ids, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to merge item versions")
		return
	}
	httpx.NoContent(w)
}

func (h *Handler) resolveDeviceID(r *http.Request, q httpx.Query) string {
	queryDev := strings.TrimSpace(q.Get("DeviceId"))
	_, isAdmin := h.callerIdentity(r)
	if isAdmin && queryDev != "" {
		return queryDev
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
		if boundDev := strings.TrimSpace(ac.Client.DeviceID); boundDev != "" {
			return boundDev
		}
	}
	return queryDev
}

func scopePlaySessionID(playSessionID, callerUserID string, isAdmin bool) string {
	playSessionID = strings.TrimSpace(playSessionID)
	if playSessionID == "" || isAdmin || callerUserID == "" {
		return playSessionID
	}
	prefix := callerUserID + ":"
	if strings.HasPrefix(playSessionID, prefix) {
		return playSessionID
	}
	return prefix + playSessionID
}

func (h *Handler) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	callerUserID, isAdmin := h.callerIdentity(r)
	rawPlaySessionID := strings.TrimSpace(q.Get("PlaySessionId"))
	rawDeviceID := strings.TrimSpace(q.Get("DeviceId"))
	deviceID := ""
	if rawPlaySessionID == "" || rawDeviceID != "" {
		deviceID = h.resolveDeviceID(r, q)
	}
	playSessionID := scopePlaySessionID(rawPlaySessionID, callerUserID, isAdmin)
	if h.transcodeMgr != nil {
		h.transcodeMgr.StopSessionsScoped(callerUserID, playSessionID, deviceID, isAdmin)
		if isAdmin && rawPlaySessionID != "" {
			suffix := ":" + rawPlaySessionID
			for _, snap := range h.transcodeMgr.ActiveSessions() {
				if strings.HasSuffix(snap.PlaySessionID, suffix) {
					h.transcodeMgr.StopSessionsScoped(callerUserID, snap.PlaySessionID, "", true)
				}
			}
		}
	}
	httpx.NoContent(w)
}

func parseCompatHLSSegmentName(raw string) (segIdx int, ext string, isInit bool, ok bool) {
	name := strings.TrimSpace(raw)
	if strings.EqualFold(name, "init.mp4") {
		return 0, "m4s", true, true
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return 0, "", false, false
	}
	base := name[:dot]
	ext = strings.ToLower(name[dot+1:])
	switch ext {
	case "ts", "m4s", "mp4", "aac":
	default:
		return 0, "", false, false
	}
	base = strings.TrimPrefix(base, "seg_")
	base = strings.TrimPrefix(base, "segment")
	idx, err := strconv.Atoi(base)
	if err != nil || idx < 0 {
		return 0, "", false, false
	}
	if ext == "aac" {
		ext = "ts"
	}
	return idx, ext, false, true
}

func sanitizeCompatVideoCodec(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "none":
		return "none"
	case "h264", "avc":
		return "h264"
	case "hevc", "h265":
		return "hevc"
	case "av1":
		return "av1"
	case "vp9":
		return "vp9"
	case "copy":
		return "copy"
	default:
		return "h264"
	}
}

func sanitizeCompatAudioCodec(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "aac", "mp3", "opus", "flac", "ac3", "eac3", "vorbis", "copy":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "aac"
	}
}

func isCompatRemoteClientRequest(r *http.Request, cfg *config.Config) bool {
	if netutil.IsLocalOrLANRequest(r) {
		return false
	}
	if cfg != nil {
		subnets := cfg.Snapshot().LocalNetworkSubnets
		if len(subnets) > 0 {
			if ip, err := netip.ParseAddr(netutil.ClientIP(r)); err == nil {
				ip = ip.Unmap()
				for _, raw := range subnets {
					s := strings.TrimSpace(raw)
					if pfx, pErr := netip.ParsePrefix(s); pErr == nil && pfx.Contains(ip) {
						return false
					}
					if a, aErr := netip.ParseAddr(s); aErr == nil && a.Unmap() == ip {
						return false
					}
				}
			}
		}
	}
	return true
}

func (h *Handler) serveCompatDynamicHLSSegment(w http.ResponseWriter, r *http.Request, audioOnly bool, notFoundMsg string) {
	pol := h.userExtendedPolicyForRequest(r, "")
	if !pol.IsAdministrator && !pol.EnableMediaPlayback {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
		return
	}

	itemID := guid.Normalize(chi.URLParam(r, "Id"))
	if !h.canAccessItemID(r, itemID) {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) || err != nil || rec == nil {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}
	if h.transcodeMgr == nil {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}
	q := httpx.ParseQuery(r)
	mediaSourceID := guid.Normalize(q.Get("MediaSourceId"))
	rawMediaPath := h.resolveMediaSourcePath(r.Context(), itemID, mediaSourceID)
	if strings.TrimSpace(rawMediaPath) == "" {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}
	validatedPath, ok := h.validateLocalMediaForExtraction(r.Context(), w, rawMediaPath, false)
	if !ok {
		return
	}
	inputPath, inputHeaders, rErr := h.resolveExtractionMediaTarget(r.Context(), validatedPath)
	if rErr != nil || strings.TrimSpace(inputPath) == "" {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}

	segIdx, segExt, isInit, ok := parseCompatHLSSegmentName(chi.URLParam(r, "Segment"))
	if !ok {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}

	vCodec := sanitizeCompatVideoCodec(q.Get("VideoCodec"))
	rawAudioCodec := strings.TrimSpace(q.Get("AudioCodec"))
	aCodec := sanitizeCompatAudioCodec(nonEmpty(rawAudioCodec, "aac"))
	isAudioTarget := audioOnly ||
		strings.EqualFold(vCodec, "none") ||
		strings.EqualFold(rec.Type, "Audio") ||
		strings.EqualFold(rec.Type, "AudioBook") ||
		strings.EqualFold(rec.MediaType, "Audio")
	if !pol.IsAdministrator {
		if isAudioTarget && !pol.EnableAudioPlaybackTranscoding {
			httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
			return
		}
		if !isAudioTarget {
			if vCodec == "copy" {
				if !pol.EnablePlaybackRemuxing && !pol.EnableVideoPlaybackTranscoding {
					httpx.Error(w, http.StatusForbidden, "playback remuxing is disabled for this user")
					return
				}
			} else if !pol.EnableVideoPlaybackTranscoding {
				httpx.Error(w, http.StatusForbidden, "video playback transcoding is disabled for this user")
				return
			}
			if !pol.EnableAudioPlaybackTranscoding {
				if rawAudioCodec == "" {
					aCodec = "copy"
				} else if aCodec != "copy" {
					httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
					return
				}
			}
		}
	}

	effectiveAudioOnly := audioOnly || vCodec == "none"

	ct := "video/mp2t"
	if isInit || segExt == "mp4" || segExt == "m4s" {
		if effectiveAudioOnly {
			ct = "audio/mp4"
		} else {
			ct = "video/mp4"
		}
	} else if effectiveAudioOnly {
		ct = "audio/mp2t"
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.WriteHeader(http.StatusOK)
		return
	}

	vBitrate := min(max(0, q.Int("VideoBitrate", 0)), transcode.MaxVideoBitrate)
	aBitrate := min(max(32_000, q.Int("AudioBitrate", 192_000)), transcode.MaxAudioBitrate)
	aChannels := min(max(1, q.Int("TranscodingMaxAudioChannels", q.Int("AudioChannels", 2))), transcode.MaxAudioChannels)
	maxW := min(max(0, q.Int("MaxWidth", 0)), transcode.MaxVideoDimension)
	maxH := min(max(0, q.Int("MaxHeight", 0)), transcode.MaxVideoDimension)
	segDur := min(max(1, q.Int("SegmentLength", transcode.DefaultSegmentDuration)), transcode.MaxSegmentDuration)
	startTicks := max(int64(0), q.Int64("StartTimeTicks", 0))

	remoteLimit := 0
	if h.cfg != nil {
		remoteLimit = h.cfg.Snapshot().RemoteClientBitrateLimit
	}
	if !pol.IsAdministrator && pol.RemoteClientBitrateLimit > 0 {
		if remoteLimit <= 0 || pol.RemoteClientBitrateLimit < remoteLimit {
			remoteLimit = pol.RemoteClientBitrateLimit
		}
	}
	if remoteLimit > 0 && isCompatRemoteClientRequest(r, h.cfg) {
		limit := min(remoteLimit, transcode.MaxVideoBitrate)
		if effectiveAudioOnly {
			if aBitrate > limit {
				aBitrate = max(32_000, min(limit, transcode.MaxAudioBitrate))
				if aBitrate > limit {
					aBitrate = limit
				}
			}
		} else {
			if aBitrate >= limit {
				aBitrate = max(32_000, min(limit/4, 192_000))
				if aBitrate > limit {
					aBitrate = limit
				}
			}
			maxAllowedV := max(64_000, limit-aBitrate)
			if maxAllowedV > limit {
				maxAllowedV = limit
			}
			if vBitrate <= 0 || vBitrate > maxAllowedV {
				vBitrate = maxAllowedV
			}
		}
	}

	callerID, isAdmin := h.callerIdentity(r)
	playlistID := strings.TrimSpace(chi.URLParam(r, "PlaylistId"))
	rawPS := nonEmpty(q.Get("PlaySessionId"), playlistID)
	params := transcode.SessionParams{
		PlaySessionID:    scopePlaySessionID(rawPS, callerID, isAdmin),
		DeviceID:         h.resolveDeviceID(r, q),
		UserID:           callerID,
		ItemID:           itemID,
		MediaSourceID:    nonEmpty(mediaSourceID, itemID),
		InputPath:        inputPath,
		InputHeaders:     inputHeaders,
		VideoCodec:       vCodec,
		AudioCodec:       aCodec,
		VideoBitrate:     vBitrate,
		AudioBitrate:     aBitrate,
		AudioChannels:    aChannels,
		MaxWidth:         maxW,
		MaxHeight:        maxH,
		SegmentDuration:  segDur,
		SegmentContainer: segExt,
		AudioOnly:        effectiveAudioOnly,
		StartTimeTicks:   startTicks,
	}
	if effectiveAudioOnly {
		params.VideoCodec = "none"
	}

	globalStreamLimit := 0
	if h.cfg != nil {
		globalStreamLimit = h.cfg.Snapshot().SimultaneousStreamLimit
	}
	userStreamLimit := 0
	if !pol.IsAdministrator && !isAdmin && pol.SimultaneousStreamLimit > 0 {
		userStreamLimit = pol.SimultaneousStreamLimit
		if globalStreamLimit > 0 && userStreamLimit > globalStreamLimit {
			userStreamLimit = globalStreamLimit
		}
	}
	if globalStreamLimit > 0 || userStreamLimit > 0 {
		releaseSlot, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser(
			transcode.SessionKey(params),
			callerID,
			globalStreamLimit,
			userStreamLimit,
		)
		if !allowed {
			httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
			return
		}
		defer releaseSlot()
	}

	var segPath string
	if isInit {
		segPath, err = h.transcodeMgr.GetInitSegment(r.Context(), params)
	} else {
		segPath, err = h.transcodeMgr.GetSegment(r.Context(), params, segIdx)
	}
	if err != nil {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}
	f, err := os.Open(segPath)
	if err != nil {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		httpx.Error(w, http.StatusNotFound, notFoundMsg)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

func (h *Handler) handleVideoHlsSegment(w http.ResponseWriter, r *http.Request) {
	h.serveCompatDynamicHLSSegment(w, r, false, "hls segment not available")
}

func (h *Handler) handleAudioHlsSegment(w http.ResponseWriter, r *http.Request) {
	h.serveCompatDynamicHLSSegment(w, r, true, "audio hls segment not available")
}

func parseEmbyDate(raw string) (int64, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Unix(), nil
		}
	}
	return 0, fmt.Errorf("unsupported date format: %s", raw)
}
