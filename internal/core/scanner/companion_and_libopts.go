package scanner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func isExtraFieldLocked(extra *sqlite.ItemExtra, field string) bool {
	if extra == nil {
		return false
	}
	if extra.LockData {
		return true
	}
	for _, f := range extra.LockedFields {
		if strings.EqualFold(strings.TrimSpace(f), field) {
			return true
		}
	}
	return false
}

func (s *Scanner) isCustomMetadataImagePath(imgPath string) bool {
	clean := filepath.Clean(strings.TrimSpace(imgPath))
	if clean == "" {
		return false
	}
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	metaDir := filepath.Clean(s.imageStorageDir())
	if clean == metaDir || strings.HasPrefix(clean, metaDir+string(filepath.Separator)) {
		return true
	}
	slashed := filepath.ToSlash(clean)
	return strings.Contains(slashed, "/metadata/images/") || strings.Contains(slashed, "/metadata/custom/")
}

func (s *Scanner) upsertLocalImagesWithOption(ctx context.Context, itemID string, imgs []sqlite.ImageRecord, forceOverwriteCustom bool) (bool, error) {
	if len(imgs) == 0 || s.repo == nil {
		return false, nil
	}
	if existingRec, err := s.repo.GetItemRecordByID(ctx, itemID); err == nil && existingRec != nil && existingRec.Extra.LockData {
		return false, nil
	}

	changed := false
	for i := range imgs {
		img := imgs[i]
		img.ItemID = itemID
		if !forceOverwriteCustom {
			if curImg, err := s.repo.GetImageByItemAndType(ctx, itemID, img.ImageType, img.ImageIndex); err == nil && curImg != nil && curImg.Path != "" {
				if s.isCustomMetadataImagePath(curImg.Path) {
					continue
				}
				if filepath.Clean(curImg.Path) == filepath.Clean(img.Path) && curImg.Tag == img.Tag {
					continue
				}
			}
		}
		if err := s.repo.UpsertImage(ctx, &img); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// --- Per-Library Metadata Scraper Options ---

func normalizeFetcherAlias(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "themoviedb", "tmdb", "the movie db", "tmdb metadata provider", "ambra.builtin.tmdb":
		return "tmdb"
	case "thetvdb", "tvdb", "the tvdb", "thetvdb scraper", "ambra.builtin.tvdb":
		return "tvdb"
	case "douban", "豆瓣", "douban 豆瓣刮削器", "ambra.builtin.douban":
		return "douban"
	case "bangumi", "bgm", "番组计划", "bangumi 番组计划", "ambra.builtin.bangumi":
		return "bangumi"
	case "fanart", "fanart.tv", "ambra.builtin.fanart":
		return "fanart"
	case "omdb", "ambra.builtin.omdb":
		return "omdb"
	case "nfo", "local nfo", "localnfo", "kodi nfo", "ambra.builtin.nfo":
		return "nfo"
	default:
		return s
	}
}

func extractFetcherListFromAny(raw any) (enabled []string, disabled []string, order []string, present bool) {
	if raw == nil {
		return nil, nil, nil, false
	}
	switch v := rodSlice(raw).(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil, nil, true
	case []any:
		out := make([]string, 0, len(v))
		var dis []string
		var ord []string
		hasObj := false
		for _, elem := range v {
			switch item := elem.(type) {
			case string:
				if t := strings.TrimSpace(item); t != "" {
					out = append(out, t)
				}
			case map[string]any:
				hasObj = true
				name, _ := item["Name"].(string)
				if name == "" {
					name, _ = item["Id"].(string)
				}
				name = strings.TrimSpace(name)
				if name == "" {
					continue
				}
				ord = append(ord, name)
				isEnabled := true
				if b, ok := item["Enabled"].(bool); ok {
					isEnabled = b
				}
				if isEnabled {
					out = append(out, name)
				} else {
					dis = append(dis, name)
				}
			}
		}
		if hasObj {
			return out, dis, ord, true
		}
		return out, nil, nil, true
	}
	return nil, nil, nil, false
}

func rodSlice(v any) any { return v }

func extractStringSliceAny(raw any) []string {
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	}
	return nil
}

func findTypeOptionMap(opts map[string]any, itemType string) map[string]any {
	rawList, ok := opts["TypeOptions"].([]any)
	if !ok || len(rawList) == 0 {
		return nil
	}
	matchType := func(target string) map[string]any {
		for _, entry := range rawList {
			m, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			t, _ := m["Type"].(string)
			if strings.EqualFold(strings.TrimSpace(t), target) {
				return m
			}
		}
		return nil
	}
	if m := matchType(itemType); m != nil {
		return m
	}
	if strings.EqualFold(itemType, "Season") || strings.EqualFold(itemType, "Episode") {
		return matchType("Series")
	}
	return nil
}

type libraryImageFetcherPolicy struct {
	hasExplicit bool
	enabled     map[string]bool
	disabled    map[string]bool
	order       []string
}

func (p libraryImageFetcherPolicy) configured() bool {
	return p.hasExplicit || len(p.disabled) > 0 || len(p.order) > 0
}

func (p libraryImageFetcherPolicy) allDisabled() bool {
	return p.hasExplicit && len(p.enabled) == 0
}

func manifestMatchesAliasSet(mf plugins.Manifest, set map[string]bool) bool {
	if len(set) == 0 {
		return false
	}
	for _, key := range []string{
		normalizeFetcherAlias(mf.ID),
		normalizeFetcherAlias(mf.Name),
		strings.ToLower(strings.TrimSpace(mf.ID)),
		strings.ToLower(strings.TrimSpace(mf.Name)),
	} {
		if key != "" && set[key] {
			return true
		}
	}
	return false
}

func (p libraryImageFetcherPolicy) allows(mf plugins.Manifest) bool {
	if !p.configured() {
		return true
	}
	if manifestMatchesAliasSet(mf, p.disabled) {
		return false
	}
	if p.hasExplicit {
		return manifestMatchesAliasSet(mf, p.enabled)
	}
	return true
}

func parseLibraryImageFetcherPolicy(lib *sqlite.LibraryRecord, itemType string) libraryImageFetcherPolicy {
	if lib == nil || strings.TrimSpace(lib.OptionsJSON) == "" {
		return libraryImageFetcherPolicy{}
	}
	opts := sqlite.ParseLibraryOptions(lib.OptionsJSON)
	var (
		explicitEnabled []string
		hasExplicit     bool
		disabledList    []string
		orderList       []string
	)
	if en, dis, ord, ok := extractFetcherListFromAny(opts["ImageFetchers"]); ok {
		explicitEnabled = en
		hasExplicit = true
		disabledList = append(disabledList, dis...)
		if len(ord) > 0 {
			orderList = ord
		} else if len(en) > 0 {
			orderList = en
		}
	}
	disabledList = append(disabledList, extractStringSliceAny(opts["DisabledImageFetchers"])...)
	if topOrder := extractStringSliceAny(opts["ImageFetcherOrder"]); len(topOrder) > 0 {
		orderList = topOrder
	}

	if typeMap := findTypeOptionMap(opts, itemType); typeMap != nil {
		if en, dis, ord, ok := extractFetcherListFromAny(typeMap["ImageFetchers"]); ok {
			explicitEnabled = en
			hasExplicit = true
			// Type-level explicit ImageFetchers override top-level disabled entries.
			disabledList = append([]string(nil), dis...)
			if len(ord) > 0 {
				orderList = ord
			} else if len(en) > 0 {
				orderList = en
			}
		}
		disabledList = append(disabledList, extractStringSliceAny(typeMap["DisabledImageFetchers"])...)
		if typeOrder := extractStringSliceAny(typeMap["ImageFetcherOrder"]); len(typeOrder) > 0 {
			orderList = typeOrder
		}
	}

	pol := libraryImageFetcherPolicy{
		hasExplicit: hasExplicit,
		order:       orderList,
	}
	if len(disabledList) > 0 {
		pol.disabled = make(map[string]bool, len(disabledList)*2)
		for _, d := range disabledList {
			if alias := normalizeFetcherAlias(d); alias != "" {
				pol.disabled[alias] = true
			}
			if low := strings.ToLower(strings.TrimSpace(d)); low != "" {
				pol.disabled[low] = true
			}
		}
	}
	if hasExplicit {
		pol.enabled = make(map[string]bool, len(explicitEnabled)*2)
		for _, e := range explicitEnabled {
			alias := normalizeFetcherAlias(e)
			low := strings.ToLower(strings.TrimSpace(e))
			if pol.disabled[alias] || pol.disabled[low] {
				continue
			}
			if alias != "" {
				pol.enabled[alias] = true
			}
			if low != "" {
				pol.enabled[low] = true
			}
		}
	}
	return pol
}

func (s *Scanner) imageProvidersForLibrary(lib *sqlite.LibraryRecord, itemType string) []plugins.ImageProvider {
	if s.registry == nil {
		return nil
	}
	all := s.registry.ImageProviders()
	pol := parseLibraryImageFetcherPolicy(lib, itemType)
	if !pol.configured() {
		return all
	}
	out := make([]plugins.ImageProvider, 0, len(all))
	for _, p := range all {
		if pol.allows(p.Manifest()) {
			out = append(out, p)
		}
	}
	if len(pol.order) > 0 && len(out) > 1 {
		ranks := make(map[string]int, len(pol.order)*2)
		for idx, item := range pol.order {
			if alias := normalizeFetcherAlias(item); alias != "" {
				if _, exists := ranks[alias]; !exists {
					ranks[alias] = idx
				}
			}
			if low := strings.ToLower(strings.TrimSpace(item)); low != "" {
				if _, exists := ranks[low]; !exists {
					ranks[low] = idx
				}
			}
		}
		lookupRank := func(mf plugins.Manifest) (int, bool) {
			for _, k := range []string{
				normalizeFetcherAlias(mf.ID),
				normalizeFetcherAlias(mf.Name),
				strings.ToLower(strings.TrimSpace(mf.ID)),
				strings.ToLower(strings.TrimSpace(mf.Name)),
			} {
				if r, ok := ranks[k]; ok {
					return r, true
				}
			}
			return 0, false
		}
		for i := 1; i < len(out); i++ {
			for j := i; j > 0; j-- {
				ri, oki := lookupRank(out[j].Manifest())
				rj, okj := lookupRank(out[j-1].Manifest())
				less := false
				if oki && okj {
					less = ri < rj
				} else if oki != okj {
					less = oki
				}
				if !less {
					break
				}
				out[j], out[j-1] = out[j-1], out[j]
			}
		}
	}
	return out
}

func (s *Scanner) metadataProvidersForLibrary(lib *sqlite.LibraryRecord, itemType string) []plugins.MetadataProvider {
	if s.registry == nil {
		return nil
	}
	if lib == nil || strings.TrimSpace(lib.OptionsJSON) == "" {
		return s.registry.MetadataProviders()
	}

	opts := sqlite.ParseLibraryOptions(lib.OptionsJSON)
	var (
		explicitEnabled []string
		hasExplicit     bool
		disabledList    []string
		orderList       []string
	)

	// Top-level options
	if en, dis, ord, ok := extractFetcherListFromAny(opts["MetadataFetchers"]); ok {
		explicitEnabled = en
		hasExplicit = true
		disabledList = append(disabledList, dis...)
		if len(ord) > 0 {
			orderList = ord
		}
	}
	disabledList = append(disabledList, extractStringSliceAny(opts["DisabledMetadataFetchers"])...)
	disabledList = append(disabledList, extractStringSliceAny(opts["DisabledLocalMetadataReaders"])...)
	if topOrder := extractStringSliceAny(opts["MetadataFetcherOrder"]); len(topOrder) > 0 {
		orderList = topOrder
	}

	// Per-ItemType TypeOptions override when present
	if typeMap := findTypeOptionMap(opts, itemType); typeMap != nil {
		if en, dis, ord, ok := extractFetcherListFromAny(typeMap["MetadataFetchers"]); ok {
			explicitEnabled = en
			hasExplicit = true
			disabledList = append(disabledList, dis...)
			if len(ord) > 0 {
				orderList = ord
			}
		}
		disabledList = append(disabledList, extractStringSliceAny(typeMap["DisabledMetadataFetchers"])...)
		if typeOrder := extractStringSliceAny(typeMap["MetadataFetcherOrder"]); len(typeOrder) > 0 {
			orderList = typeOrder
		}
	}

	if !hasExplicit && len(disabledList) == 0 && len(orderList) == 0 {
		return s.registry.MetadataProviders()
	}

	disabledAliases := make(map[string]bool, len(disabledList))
	for _, d := range disabledList {
		alias := normalizeFetcherAlias(d)
		if alias != "" {
			disabledAliases[alias] = true
		}
		disabledAliases[strings.ToLower(strings.TrimSpace(d))] = true
	}

	var filterEnabled []string
	if hasExplicit {
		filterEnabled = make([]string, 0, len(explicitEnabled)+1)
		hasNFO := false
		for _, e := range explicitEnabled {
			alias := normalizeFetcherAlias(e)
			if disabledAliases[alias] || disabledAliases[strings.ToLower(strings.TrimSpace(e))] {
				continue
			}
			if alias == "nfo" {
				hasNFO = true
			}
			filterEnabled = append(filterEnabled, e)
		}
		// Keep local NFO reader active unless explicitly disabled.
		if !hasNFO && !disabledAliases["nfo"] && !disabledAliases["ambra.builtin.nfo"] {
			filterEnabled = append(filterEnabled, "ambra.builtin.nfo")
		}
	} else if len(disabledAliases) > 0 {
		all := s.registry.MetadataProviders()
		filterEnabled = make([]string, 0, len(all))
		for _, p := range all {
			m := p.Manifest()
			idAlias := normalizeFetcherAlias(m.ID)
			nameAlias := normalizeFetcherAlias(m.Name)
			if disabledAliases[idAlias] || disabledAliases[nameAlias] ||
				disabledAliases[strings.ToLower(m.ID)] || disabledAliases[strings.ToLower(m.Name)] {
				continue
			}
			filterEnabled = append(filterEnabled, m.ID)
		}
	}

	return s.registry.MetadataProvidersWithFilter(filterEnabled, orderList)
}

func (s *Scanner) hasLibraryOnlineMetadataProviders(lib *sqlite.LibraryRecord, itemType string) bool {
	for _, p := range s.metadataProvidersForLibrary(lib, itemType) {
		if !isLocalMetadataProvider(p) {
			return true
		}
	}
	return false
}

func (s *Scanner) fetchLibraryMetadataFiltered(ctx context.Context, lib *sqlite.LibraryRecord, q plugins.MediaQuery, localOnly bool) *plugins.MetadataResult {
	providers := s.metadataProvidersForLibrary(lib, q.ItemType)
	if len(providers) == 0 {
		return nil
	}
	var imgPol libraryImageFetcherPolicy
	if !localOnly {
		imgPol = parseLibraryImageFetcherPolicy(lib, q.ItemType)
	}
	q.ProviderIDs = cloneStringMap(q.ProviderIDs)
	var merged *plugins.MetadataResult
	for _, p := range providers {
		if localOnly != isLocalMetadataProvider(p) {
			continue
		}
		res, err := p.FetchMetadata(ctx, q)
		if err != nil || res == nil {
			continue
		}
		if !localOnly && imgPol.configured() && !imgPol.allows(p.Manifest()) {
			cpRes := *res
			cpRes.PosterURL = ""
			cpRes.BackdropURL = ""
			cpRes.LogoURL = ""
			res = &cpRes
		}
		if merged == nil {
			cp := *res
			cp.ProviderIDs = cloneStringMap(res.ProviderIDs)
			if cp.ProviderIDs == nil {
				cp.ProviderIDs = make(map[string]string)
			}
			merged = &cp
			if len(merged.ProviderIDs) > 0 {
				if q.ProviderIDs == nil {
					q.ProviderIDs = make(map[string]string, len(merged.ProviderIDs))
				}
				for k, v := range merged.ProviderIDs {
					q.ProviderIDs[k] = v
				}
			}
			continue
		}
		mergeMetadata(merged, res)
	}
	if !localOnly && merged != nil && imgPol.configured() && !imgPol.allDisabled() &&
		(merged.PosterURL == "" || merged.BackdropURL == "" || merged.LogoURL == "") {
		for _, ip := range s.imageProvidersForLibrary(lib, q.ItemType) {
			hits, err := ip.FetchImages(ctx, q)
			if err != nil || len(hits) == 0 {
				continue
			}
			for _, hit := range hits {
				u := strings.TrimSpace(hit.URL)
				if u == "" {
					continue
				}
				switch strings.ToLower(strings.TrimSpace(hit.Type)) {
				case "primary":
					if merged.PosterURL == "" {
						merged.PosterURL = u
					}
				case "backdrop":
					if merged.BackdropURL == "" {
						merged.BackdropURL = u
					}
				case "logo":
					if merged.LogoURL == "" {
						merged.LogoURL = u
					}
				}
			}
			if merged.PosterURL != "" && merged.BackdropURL != "" && merged.LogoURL != "" {
				break
			}
		}
	}
	return merged
}

// --- Companion External Subtitles, Local Artwork & NFO Incremental Rescan ---

func sameSubtitleStreams(a, b []sqlite.MediaStreamRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Path != b[i].Path ||
			a[i].Codec != b[i].Codec ||
			a[i].Language != b[i].Language ||
			a[i].SubVariant != b[i].SubVariant ||
			a[i].IsForced != b[i].IsForced ||
			a[i].IsDefault != b[i].IsDefault ||
			a[i].StreamIndex != b[i].StreamIndex {
			return false
		}
	}
	return true
}

func (s *Scanner) isCachedSubtitlePath(p string) bool {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" {
		return false
	}
	if s != nil && s.cfg != nil {
		if cacheRoot := strings.TrimSpace(s.cfg.SubtitleCacheDir()); cacheRoot != "" {
			cleanRoot := filepath.Clean(cacheRoot)
			if clean == cleanRoot || strings.HasPrefix(clean, cleanRoot+string(filepath.Separator)) {
				return true
			}
		}
	}
	tmpRoot := filepath.Clean(filepath.Join(os.TempDir(), "ambra-subtitles"))
	return clean == tmpRoot || strings.HasPrefix(clean, tmpRoot+string(filepath.Separator))
}

func (s *Scanner) discoverDownloadedSubtitles(itemID, mediaSourceID string, startIndex int, seen map[string]struct{}) []sqlite.MediaStreamRecord {
	if s == nil || s.cfg == nil || strings.TrimSpace(itemID) == "" {
		return nil
	}
	cacheRoot := strings.TrimSpace(s.cfg.SubtitleCacheDir())
	if cacheRoot == "" {
		return nil
	}
	dlDir := filepath.Join(cacheRoot, "downloaded", itemID)
	entries, err := os.ReadDir(dlDir)
	if err != nil {
		return nil
	}
	var out []sqlite.MediaStreamRecord
	idx := startIndex
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		codec, ok := SubtitleCodecForExt(name)
		if !ok {
			continue
		}
		fullPath := filepath.Clean(filepath.Join(dlDir, name))
		if seen != nil {
			if _, exists := seen[fullPath]; exists {
				continue
			}
			seen[fullPath] = struct{}{}
		}
		cls := ClassifySubtitle(name, codec)
		out = append(out, sqlite.MediaStreamRecord{
			MediaSourceID: mediaSourceID,
			ItemID:        itemID,
			StreamIndex:   idx,
			StreamType:    "Subtitle",
			Codec:         codec,
			Language:      cls.Language,
			SubVariant:    cls.SubVariant,
			DisplayTitle:  cls.DisplayTitle,
			Title:         name,
			IsForced:      cls.IsForced,
			IsDefault:     cls.IsDefault,
			IsExternal:    true,
			Path:          fullPath,
		})
		idx++
	}
	return out
}

func (s *Scanner) rescanItemExternalSubtitles(ctx context.Context, lib *sqlite.LibraryRecord, rec *sqlite.ItemRecord) (bool, error) {
	if s.repo == nil || rec == nil {
		return false, nil
	}
	if strings.EqualFold(rec.MediaType, "Audio") || strings.EqualFold(rec.Type, "Audio") ||
		strings.EqualFold(rec.MediaType, "Book") || strings.EqualFold(rec.Type, "Book") ||
		strings.EqualFold(rec.MediaType, "Photo") || strings.EqualFold(rec.Type, "Photo") ||
		rec.IsFolder {
		return false, nil
	}
	sources, err := s.repo.GetMediaSourcesByItemID(ctx, rec.ID)
	if err != nil || len(sources) == 0 {
		return false, err
	}

	policy := s.currentSymlinkPolicy()
	changed := false
	for _, src := range sources {
		if strings.TrimSpace(src.Path) == "" {
			continue
		}
		var libRoot string
		if lib != nil {
			libRoot = findContainingRoot(lib.Paths, src.Path)
		}
		if libRoot == "" {
			libRoot = filepath.Dir(src.Path)
		}

		var embedded []sqlite.MediaStreamRecord
		var oldExternal []sqlite.MediaStreamRecord
		nextIdx := 0
		for _, st := range src.Streams {
			if st.IsExternal {
				oldExternal = append(oldExternal, st)
				continue
			}
			embedded = append(embedded, st)
			if st.StreamIndex >= nextIdx {
				nextIdx = st.StreamIndex + 1
			}
		}

		newExternal := discoverExternalSubtitlesWithPolicy(libRoot, src.Path, src.ID, rec.ID, nextIdx, policy)
		seen := make(map[string]struct{}, len(newExternal)+len(oldExternal))
		for _, st := range newExternal {
			if st.Path != "" {
				seen[filepath.Clean(st.Path)] = struct{}{}
			}
			if st.StreamIndex >= nextIdx {
				nextIdx = st.StreamIndex + 1
			}
		}
		// Preserve existing auto-downloaded / cached external subtitles under SubtitleCacheDir.
		for _, st := range oldExternal {
			if !s.isCachedSubtitlePath(st.Path) {
				continue
			}
			cleanPath := filepath.Clean(st.Path)
			if _, exists := seen[cleanPath]; exists {
				continue
			}
			info, statErr := os.Stat(cleanPath)
			if statErr != nil || info.IsDir() {
				continue
			}
			seen[cleanPath] = struct{}{}
			preserved := st
			preserved.MediaSourceID = src.ID
			preserved.ItemID = rec.ID
			preserved.StreamIndex = nextIdx
			preserved.IsExternal = true
			preserved.Path = cleanPath
			newExternal = append(newExternal, preserved)
			nextIdx++
		}
		// Also discover any downloaded subtitles in <SubtitleCacheDir>/downloaded/<itemID>/.
		if dlSubs := s.discoverDownloadedSubtitles(rec.ID, src.ID, nextIdx, seen); len(dlSubs) > 0 {
			newExternal = append(newExternal, dlSubs...)
		}

		if sameSubtitleStreams(oldExternal, newExternal) {
			continue
		}

		src.Streams = append(embedded, newExternal...)
		if err := s.repo.UpsertMediaSourceAndStreams(ctx, rec.ID, src); err != nil {
			return changed, err
		}
		changed = true
	}

	if changed {
		rec.DateModified = time.Now().Unix()
		rec.Etag = guid.New()[:16]
		_ = s.repo.UpsertItem(ctx, rec)
	}
	return changed, nil
}

func (s *Scanner) rescanItemLocalImages(ctx context.Context, lib *sqlite.LibraryRecord, rec *sqlite.ItemRecord, forceOverwriteCustom bool) (bool, error) {
	if s.repo == nil || rec == nil || rec.Extra.LockData || strings.TrimSpace(rec.Path) == "" {
		return false, nil
	}
	policy := s.currentSymlinkPolicy()
	itemPath := filepath.Clean(strings.TrimSpace(rec.Path))
	var libRoot string
	if lib != nil {
		libRoot = findContainingRoot(lib.Paths, itemPath)
	}

	var imgs []sqlite.ImageRecord
	switch strings.ToLower(strings.TrimSpace(rec.Type)) {
	case "movie":
		dir := filepath.Dir(itemPath)
		if rec.IsFolder || isExistingDirPath(itemPath) {
			dir = itemPath
		}
		if libRoot == "" {
			libRoot = dir
		}
		imgs = discoverLocalImagesWithPolicy(libRoot, rec.ID, itemPath, dir, false, policy)

	case "series":
		dir := itemPath
		if !isExistingDirPath(dir) {
			dir = filepath.Dir(itemPath)
		}
		if libRoot == "" {
			libRoot = dir
		}
		imgs = discoverLocalImagesWithPolicy(libRoot, rec.ID, "", dir, false, policy)

	case "season":
		seasonDir := itemPath
		if idx := strings.IndexByte(seasonDir, '#'); idx > 0 {
			seasonDir = seasonDir[:idx]
		}
		seriesDir := s.resolveSeriesDir(ctx, rec)
		if libRoot == "" {
			libRoot = seriesDir
		}
		seasonNum := 1
		if rec.IndexNumber != nil {
			seasonNum = *rec.IndexNumber
		}
		imgs = discoverSeasonImagesWithPolicy(libRoot, rec.ID, seasonNum, seasonDir, seriesDir, policy)

	case "episode":
		dir := filepath.Dir(itemPath)
		if libRoot == "" {
			libRoot = dir
		}
		imgs = discoverLocalImagesWithPolicy(libRoot, rec.ID, itemPath, dir, true, policy)

	case "musicartist":
		if isExistingDirPath(itemPath) {
			if libRoot == "" {
				libRoot = itemPath
			}
			imgs = discoverMusicDirImagesWithPolicy(libRoot, rec.ID, itemPath, []string{"artist", "folder", "poster", "cover"}, policy)
		}

	case "musicalbum":
		if isExistingDirPath(itemPath) {
			if libRoot == "" {
				libRoot = itemPath
			}
			imgs = discoverMusicDirImagesWithPolicy(libRoot, rec.ID, itemPath, []string{"cover", "folder", "front", "album", "poster"}, policy)
		}
	}

	if len(imgs) == 0 {
		return false, nil
	}
	changed, err := s.upsertLocalImagesWithOption(ctx, rec.ID, imgs, forceOverwriteCustom)
	if changed {
		rec.DateModified = time.Now().Unix()
		rec.Etag = guid.New()[:16]
		_ = s.repo.UpsertItem(ctx, rec)
	}
	return changed, err
}

func (s *Scanner) findItemsInOrMatchingDir(ctx context.Context, libraryID, dir string) []*sqlite.ItemRecord {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if s.repo == nil || cleanDir == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []*sqlite.ItemRecord
	add := func(rec *sqlite.ItemRecord) {
		if rec == nil || rec.ID == "" {
			return
		}
		if _, ok := seen[rec.ID]; ok {
			return
		}
		seen[rec.ID] = struct{}{}
		out = append(out, rec)
	}

	if rec, err := s.repo.FindItemByPath(ctx, libraryID, cleanDir); err == nil && rec != nil {
		add(rec)
		// If cleanDir is a Series folder, also include its Seasons so season{NN}-poster.* or season.nfo updates apply.
		if strings.EqualFold(rec.Type, "Series") {
			if seasons, _, sErr := s.repo.QueryItems(ctx, sqlite.ItemFilter{
				LibraryID:        libraryID,
				SeriesID:         rec.ID,
				IncludeItemTypes: []string{"Season"},
			}); sErr == nil {
				for _, sd := range seasons {
					if sRec, gErr := s.repo.GetItemRecordByID(ctx, sd.Id); gErr == nil {
						add(sRec)
					}
				}
			}
		}
	}

	if dirItems, err := s.repo.FindItemsInDirectory(ctx, libraryID, cleanDir); err == nil {
		for _, rec := range dirItems {
			if rec == nil {
				continue
			}
			add(rec)
			if rec.SeasonID != "" {
				if _, ok := seen[rec.SeasonID]; !ok {
					if seaRec, sErr := s.repo.GetItemRecordByID(ctx, rec.SeasonID); sErr == nil {
						add(seaRec)
					}
				}
			}
			if rec.SeriesID != "" {
				if _, ok := seen[rec.SeriesID]; !ok {
					if serRec, sErr := s.repo.GetItemRecordByID(ctx, rec.SeriesID); sErr == nil {
						add(serRec)
					}
				}
			}
			if rec.ParentID != "" && rec.ParentID != libraryID {
				if _, ok := seen[rec.ParentID]; !ok {
					if parRec, pErr := s.repo.GetItemRecordByID(ctx, rec.ParentID); pErr == nil {
						add(parRec)
					}
				}
			}
		}
	}
	return out
}

func isCompanionSidecarFile(path string) (isSub, isImg, isNFO bool) {
	if _, ok := SubtitleCodecForExt(path); ok {
		return true, false, false
	}
	if IsImageFile(path) {
		return false, true, false
	}
	if strings.EqualFold(filepath.Ext(path), ".nfo") {
		return false, false, true
	}
	return false, false, false
}

func (s *Scanner) handleCompanionFileChange(ctx context.Context, lib *sqlite.LibraryRecord, cleanTarget string, deleted bool) (bool, error) {
	isSub, isImg, isNFO := isCompanionSidecarFile(cleanTarget)
	if !isSub && !isImg && !isNFO {
		return false, nil
	}
	dir := filepath.Dir(cleanTarget)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false, nil
	}

	candidates := s.findItemsInOrMatchingDir(ctx, lib.ID, dir)
	if len(candidates) == 0 {
		return false, nil
	}

	updatedAny := false
	if isSub {
		for _, rec := range candidates {
			if strings.EqualFold(rec.Type, "Movie") || strings.EqualFold(rec.Type, "Episode") {
				if changed, err := s.rescanItemExternalSubtitles(ctx, lib, rec); err == nil && changed {
					updatedAny = true
				}
			}
		}
		return updatedAny, nil
	}

	if deleted {
		return false, nil
	}

	if isImg {
		for _, rec := range candidates {
			if changed, err := s.rescanItemLocalImages(ctx, lib, rec, false); err == nil && changed {
				updatedAny = true
			}
		}
		return updatedAny, nil
	}

	if isNFO {
		baseLower := strings.ToLower(filepath.Base(cleanTarget))
		stemLower := strings.TrimSuffix(baseLower, filepath.Ext(baseLower))
		movieCountInDir := 0
		for _, rec := range candidates {
			if strings.EqualFold(rec.Type, "Movie") {
				movieCountInDir++
			}
		}

		for _, rec := range candidates {
			if rec.Extra.LockData {
				continue
			}
			itemTypeLower := strings.ToLower(rec.Type)
			matched := false
			switch baseLower {
			case "tvshow.nfo":
				matched = itemTypeLower == "series" && filepath.Clean(rec.Path) == filepath.Clean(dir)
			case "season.nfo":
				matched = itemTypeLower == "season" && strings.HasPrefix(filepath.Clean(rec.Path), filepath.Clean(dir))
			case "artist.nfo":
				matched = itemTypeLower == "musicartist" && filepath.Clean(rec.Path) == filepath.Clean(dir)
			case "album.nfo":
				matched = itemTypeLower == "musicalbum" && filepath.Clean(rec.Path) == filepath.Clean(dir)
			case "movie.nfo":
				matched = itemTypeLower == "movie" && (movieCountInDir == 1 || filepath.Clean(rec.Path) == filepath.Clean(dir))
			default:
				if itemTypeLower == "movie" || itemTypeLower == "episode" {
					recStem := strings.ToLower(strings.TrimSuffix(filepath.Base(rec.Path), filepath.Ext(rec.Path)))
					if recStem == stemLower {
						matched = true
					} else if srcs, sErr := s.repo.GetMediaSourcesByItemID(ctx, rec.ID); sErr == nil {
						for _, src := range srcs {
							sStem := strings.ToLower(strings.TrimSuffix(filepath.Base(src.Path), filepath.Ext(src.Path)))
							if sStem == stemLower {
								matched = true
								break
							}
						}
					}
				}
			}
			if !matched {
				continue
			}

			q := plugins.MediaQuery{
				ItemType:      rec.Type,
				Title:         rec.Name,
				OriginalTitle: rec.OriginalTitle,
				Path:          rec.Path,
				ProviderIDs:   cloneStringMap(rec.Extra.ProviderIDs),
				Language:      s.language(),
			}
			if rec.IndexNumber != nil {
				if itemTypeLower == "season" {
					q.SeasonNumber = *rec.IndexNumber
				} else if itemTypeLower == "episode" {
					q.EpisodeNumber = *rec.IndexNumber
				}
			}
			if itemTypeLower == "episode" && rec.ParentIndexNumber != nil {
				q.SeasonNumber = *rec.ParentIndexNumber
			}

			nfoMeta := s.fetchLibraryMetadataFiltered(ctx, lib, q, true)
			if nfoMeta == nil {
				continue
			}
			applyRefreshMetadataToItem(rec, nfoMeta, false)
			rec.DateModified = time.Now().Unix()
			rec.Etag = guid.New()[:16]
			if err := s.repo.UpsertItem(ctx, rec); err == nil {
				relMeta := filterLockedRelations(rec, nfoMeta)
				s.persistMetaRelationsAndFTS(ctx, rec, relMeta)
				if itemTypeLower == "movie" && nfoMeta.Collection != nil {
					s.ensureAutoBoxSet(ctx, rec, nfoMeta.Collection)
				}
				updatedAny = true
			}
		}
	}

	return updatedAny, nil
}
