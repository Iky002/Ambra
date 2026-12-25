package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type autoSubtitleOptions struct {
	DownloadMovieSubtitles         bool     `json:"DownloadMovieSubtitles"`
	DownloadEpisodeSubtitles       bool     `json:"DownloadEpisodeSubtitles"`
	DownloadLanguages              []string `json:"DownloadLanguages"`
	RequireHashMatch               bool     `json:"RequireHashMatch"`
	SkipIfEmbeddedSubtitlesPresent bool     `json:"SkipIfEmbeddedSubtitlesPresent"`
	SkipIfAudioTrackMatches        bool     `json:"SkipIfAudioTrackMatches"`
}

var autoAllowedSubFormats = map[string]bool{
	"srt": true,
	"ass": true,
	"ssa": true,
	"vtt": true,
	"sub": true,
}

const (
	maxAutoSubtitleItemsPerRun      = 100
	maxAutoSubtitleBytes            = 5 << 20
	autoSubtitleAttemptedKey        = "auto_subtitles:attempted"
	autoSubtitleAttemptCooldown     = 24 * time.Hour
	maxAutoSubtitleAttemptedEntries = 50000
)

func loadAutoSubtitleAttempted(ctx context.Context, userRepo *sqlite.UserRepo, nowUnix int64) (map[string]int64, bool) {
	out := make(map[string]int64)
	if userRepo == nil {
		return out, false
	}
	raw, err := userRepo.GetServerConfig(ctx, autoSubtitleAttemptedKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return out, false
	}
	var loaded map[string]int64
	if err := json.Unmarshal([]byte(raw), &loaded); err != nil {
		return out, false
	}
	cooldownSec := int64(autoSubtitleAttemptCooldown.Seconds())
	pruned := false
	for id, ts := range loaded {
		if strings.TrimSpace(id) == "" || ts <= 0 || nowUnix-ts >= cooldownSec {
			pruned = true
			continue
		}
		out[id] = ts
	}
	return out, pruned
}

func saveAutoSubtitleAttempted(userRepo *sqlite.UserRepo, attempted map[string]int64) {
	if userRepo == nil {
		return
	}
	if len(attempted) > maxAutoSubtitleAttemptedEntries {
		type kv struct {
			id string
			ts int64
		}
		entries := make([]kv, 0, len(attempted))
		for id, ts := range attempted {
			entries = append(entries, kv{id: id, ts: ts})
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].ts > entries[j].ts
		})
		trimmed := make(map[string]int64, maxAutoSubtitleAttemptedEntries)
		for _, e := range entries[:maxAutoSubtitleAttemptedEntries] {
			trimmed[e.id] = e.ts
		}
		attempted = trimmed
	}
	raw, err := json.Marshal(attempted)
	if err != nil {
		return
	}
	saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = userRepo.SetServerConfig(saveCtx, autoSubtitleAttemptedKey, string(raw))
}

func lookupProviderIDCI(ids map[string]string, keys ...string) string {
	if len(ids) == 0 {
		return ""
	}
	for _, want := range keys {
		for k, v := range ids {
			if strings.EqualFold(strings.TrimSpace(k), want) {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func cloneProviderIDsMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return make(map[string]string)
	}
	out := make(map[string]string, len(in)+2)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func runAutoDownloadSubtitles(
	ctx context.Context,
	store *sqlite.Store,
	libRepo *sqlite.LibraryRepo,
	userRepo *sqlite.UserRepo,
	registry *plugins.Registry,
	cfg *config.Config,
	reportProgress func(float64),
) error {
	if reportProgress != nil {
		reportProgress(5)
	}
	if store == nil || libRepo == nil || userRepo == nil || registry == nil {
		if reportProgress != nil {
			reportProgress(100)
		}
		return nil
	}
	providers := registry.SubtitleProviders()
	if len(providers) == 0 {
		if reportProgress != nil {
			reportProgress(100)
		}
		return nil
	}

	rawOpts, err := userRepo.GetServerConfig(ctx, "encoding_subtitle_options")
	if err != nil || strings.TrimSpace(rawOpts) == "" {
		if reportProgress != nil {
			reportProgress(100)
		}
		return nil
	}
	var opts autoSubtitleOptions
	if err := json.Unmarshal([]byte(rawOpts), &opts); err != nil {
		if reportProgress != nil {
			reportProgress(100)
		}
		return nil
	}
	var types []string
	if opts.DownloadMovieSubtitles {
		types = append(types, "Movie")
	}
	if opts.DownloadEpisodeSubtitles {
		types = append(types, "Episode")
	}
	if len(types) == 0 {
		if reportProgress != nil {
			reportProgress(100)
		}
		return nil
	}
	langs := opts.DownloadLanguages
	if len(langs) == 0 {
		langs = []string{"zh-CN"}
	}

	nowUnix := time.Now().UTC().Unix()
	cooldownSec := int64(autoSubtitleAttemptCooldown.Seconds())
	attemptedMap, attemptedDirty := loadAutoSubtitleAttempted(ctx, userRepo, nowUnix)
	defer func() {
		if attemptedDirty {
			saveAutoSubtitleAttempted(userRepo, attemptedMap)
		}
	}()

	const pageSize = maxAutoSubtitleItemsPerRun
	startIndex := 0
	attempted := 0
	scanned := 0
	seriesCache := make(map[string]*sqlite.ItemRecord)

	for attempted < maxAutoSubtitleItemsPerRun {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		items, totalCount, err := libRepo.QueryItems(ctx, sqlite.ItemFilter{
			IncludeItemTypes: types,
			StartIndex:       startIndex,
			Limit:            pageSize,
			Recursive:        true,
		})
		if err != nil {
			return err
		}
		if len(items) == 0 {
			break
		}

		for _, it := range items {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			scanned++
			if reportProgress != nil && totalCount > 0 {
				pct := 10 + 85*float64(scanned)/float64(totalCount)
				if pct > 95 {
					pct = 95
				}
				reportProgress(pct)
			}

			rec, rErr := libRepo.GetItemRecordByID(ctx, it.Id)
			if rErr != nil || rec == nil {
				continue
			}
			sources, _ := libRepo.GetMediaSourcesByItemID(ctx, rec.ID)
			var msID, mediaPath string
			var existingSubs []sqlite.MediaStreamRecord
			var audioStreams []sqlite.MediaStreamRecord
			hasEmbeddedSub := false
			if len(sources) > 0 {
				msID = sources[0].ID
				mediaPath = sources[0].Path
				for _, st := range sources[0].Streams {
					if strings.EqualFold(st.StreamType, "Subtitle") {
						existingSubs = append(existingSubs, st)
						if !st.IsExternal {
							hasEmbeddedSub = true
						}
					} else if strings.EqualFold(st.StreamType, "Audio") {
						audioStreams = append(audioStreams, st)
					}
				}
			} else {
				mediaPath = strings.TrimSpace(rec.Path)
			}
			if msID == "" && mediaPath == "" {
				continue
			}

			if opts.SkipIfEmbeddedSubtitlesPresent && hasEmbeddedSub {
				continue
			}

			var neededLangs []string
			for _, rawLang := range langs {
				lang := strings.TrimSpace(rawLang)
				if lang == "" || hasSubtitleForLang(existingSubs, lang) {
					continue
				}
				if opts.SkipIfAudioTrackMatches && hasAudioForLang(audioStreams, lang) {
					continue
				}
				coolKey := rec.ID + "|" + normalizeAutoLangGroup(lang)
				if lastAttempt, onCooldown := attemptedMap[coolKey]; onCooldown && nowUnix-lastAttempt < cooldownSec {
					continue
				}
				neededLangs = append(neededLangs, lang)
			}
			if len(neededLangs) == 0 {
				continue
			}

			attempted++

			queryTitle := rec.Name
			queryOrigTitle := rec.OriginalTitle
			queryProviderIDs := cloneProviderIDsMap(rec.Extra.ProviderIDs)
			var queryYear int
			if rec.ProductionYear != nil {
				queryYear = *rec.ProductionYear
			}

			if strings.EqualFold(rec.Type, "Episode") && strings.TrimSpace(rec.SeriesID) != "" {
				seriesRec, cached := seriesCache[rec.SeriesID]
				if !cached {
					loaded, _ := libRepo.GetItemRecordByID(ctx, rec.SeriesID)
					seriesCache[rec.SeriesID] = loaded
					seriesRec = loaded
				}
				if seriesRec != nil {
					if strings.TrimSpace(seriesRec.Name) != "" {
						queryTitle = seriesRec.Name
					}
					if strings.TrimSpace(seriesRec.OriginalTitle) != "" {
						queryOrigTitle = seriesRec.OriginalTitle
					}
					if queryYear == 0 && seriesRec.ProductionYear != nil {
						queryYear = *seriesRec.ProductionYear
					}
					if pTMDB := lookupProviderIDCI(seriesRec.Extra.ProviderIDs, "tmdb"); pTMDB != "" && lookupProviderIDCI(queryProviderIDs, "parent_tmdb") == "" {
						queryProviderIDs["parent_tmdb"] = pTMDB
					}
					if pIMDb := lookupProviderIDCI(seriesRec.Extra.ProviderIDs, "imdb"); pIMDb != "" && lookupProviderIDCI(queryProviderIDs, "parent_imdb") == "" {
						queryProviderIDs["parent_imdb"] = pIMDb
					}
				}
			}

			for _, lang := range neededLangs {
				if hasSubtitleForLang(existingSubs, lang) {
					continue
				}
				sq := plugins.SubtitleSearchQuery{
					ItemID:        rec.ID,
					ItemType:      rec.Type,
					Title:         queryTitle,
					OriginalTitle: queryOrigTitle,
					Year:          queryYear,
					Language:      lang,
					ProviderIDs:   queryProviderIDs,
					MediaPath:     mediaPath,
				}
				if rec.ParentIndexNumber != nil {
					sq.SeasonNumber = *rec.ParentIndexNumber
				}
				if rec.IndexNumber != nil {
					sq.EpisodeNumber = *rec.IndexNumber
				}

				downloaded := false
				for _, sp := range providers {
					hits, sErr := sp.SearchSubtitles(ctx, sq)
					if sErr != nil || len(hits) == 0 {
						continue
					}
					var chosen *plugins.RemoteSubtitleInfo
					for i := range hits {
						if opts.RequireHashMatch && !hits[i].IsHashMatch {
							continue
						}
						chosen = &hits[i]
						break
					}
					if chosen == nil {
						continue
					}
					dlRes, dErr := sp.DownloadSubtitle(ctx, chosen.ID)
					if dErr != nil || dlRes == nil || len(dlRes.Content) == 0 || len(dlRes.Content) > maxAutoSubtitleBytes {
						continue
					}
					format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(dlRes.Format)), ".")
					if format == "" {
						format = "srt"
					}
					if !autoAllowedSubFormats[format] {
						continue
					}
					subLang := sanitizeAutoSubLang(dlRes.Language)
					if subLang == "" || subLang == "und" {
						subLang = sanitizeAutoSubLang(lang)
					}
					if subLang == "" {
						subLang = "und"
					}
					resolvedMSID, saveErr := persistAutoDownloadedSubtitle(ctx, store, cfg, rec, msID, subLang, format, dlRes.Content)
					if saveErr != nil {
						slog.Warn("auto-subtitle: failed to persist subtitle", "item_id", rec.ID, "error", saveErr)
						continue
					}
					if resolvedMSID != "" {
						msID = resolvedMSID
					}
					downloaded = true
					break
				}
				if downloaded {
					existingSubs = append(existingSubs, sqlite.MediaStreamRecord{StreamType: "Subtitle", Language: lang})
				}
				if ctx.Err() == nil {
					attemptedMap[rec.ID+"|"+normalizeAutoLangGroup(lang)] = nowUnix
					attemptedDirty = true
				}
			}

			if attempted >= maxAutoSubtitleItemsPerRun {
				break
			}
		}

		startIndex += len(items)
		if len(items) < pageSize || (totalCount > 0 && startIndex >= totalCount) {
			break
		}
	}

	if reportProgress != nil {
		reportProgress(100)
	}
	return nil
}

func hasAudioForLang(audioStreams []sqlite.MediaStreamRecord, target string) bool {
	want := normalizeAutoLangGroup(target)
	if want == "" {
		return false
	}
	for _, a := range audioStreams {
		if normalizeAutoLangGroup(a.Language) == want {
			return true
		}
	}
	return false
}

func hasSubtitleForLang(subs []sqlite.MediaStreamRecord, target string) bool {
	want := normalizeAutoLangGroup(target)
	if want == "" {
		return false
	}
	for _, s := range subs {
		if normalizeAutoLangGroup(s.Language) == want {
			return true
		}
	}
	return false
}

func normalizeAutoLangGroup(lang string) string {
	l := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(lang, "_", "-")))
	if l == "" {
		return ""
	}
	if idx := strings.IndexByte(l, '-'); idx > 0 {
		l = l[:idx]
	}
	switch l {
	case "zh", "chi", "zho", "chs", "cht":
		return "zh"
	case "en", "eng":
		return "en"
	case "ja", "jpn":
		return "ja"
	case "ko", "kor":
		return "ko"
	case "fr", "fra", "fre":
		return "fr"
	case "de", "deu", "ger":
		return "de"
	case "es", "spa":
		return "es"
	case "pt", "por":
		return "pt"
	case "it", "ita":
		return "it"
	case "ru", "rus":
		return "ru"
	case "ar", "ara":
		return "ar"
	case "hi", "hin":
		return "hi"
	case "th", "tha":
		return "th"
	case "vi", "vie":
		return "vi"
	case "id", "ind":
		return "id"
	case "nl", "nld", "dut":
		return "nl"
	case "pl", "pol":
		return "pl"
	case "tr", "tur":
		return "tr"
	case "sv", "swe":
		return "sv"
	case "no", "nor", "nob", "nno", "nb", "nn":
		return "no"
	case "da", "dan":
		return "da"
	case "fi", "fin":
		return "fi"
	case "cs", "ces", "cze":
		return "cs"
	case "hu", "hun":
		return "hu"
	case "ro", "ron", "rum":
		return "ro"
	case "uk", "ukr":
		return "uk"
	case "el", "ell", "gre":
		return "el"
	case "he", "heb":
		return "he"
	case "ms", "msa", "may":
		return "ms"
	default:
		return l
	}
}

func sanitizeAutoSubLang(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, "_", "-")))
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	return strings.Trim(b.String(), "-")
}

func persistAutoDownloadedSubtitle(
	ctx context.Context,
	store *sqlite.Store,
	cfg *config.Config,
	rec *sqlite.ItemRecord,
	mediaSourceID, lang, format string,
	content []byte,
) (string, error) {
	if rec == nil || strings.TrimSpace(rec.ID) == "" {
		return "", fmt.Errorf("missing item record for auto-downloaded subtitle")
	}
	itemID := rec.ID
	if mediaSourceID == "" {
		_ = store.Reader.QueryRowContext(ctx,
			`SELECT id FROM item_media_sources WHERE item_id = ? ORDER BY rowid ASC LIMIT 1`,
			itemID,
		).Scan(&mediaSourceID)
	}
	needCreateMediaSource := false
	var msName, msPath, msContainer string
	if mediaSourceID == "" {
		msPath = strings.TrimSpace(rec.Path)
		if msPath == "" {
			return "", nil
		}
		mediaSourceID = itemID
		msName = strings.TrimSpace(rec.Name)
		if msName == "" {
			msName = strings.TrimSuffix(filepath.Base(msPath), filepath.Ext(msPath))
		}
		msContainer = strings.TrimSpace(rec.Container)
		if msContainer == "" {
			msContainer = strings.TrimPrefix(strings.ToLower(filepath.Ext(msPath)), ".")
		}
		needCreateMediaSource = true
	}

	cacheDir := filepath.Join(os.TempDir(), "ambra-subtitles", itemID)
	if cfg != nil && strings.TrimSpace(cfg.SubtitleCacheDir()) != "" {
		cacheDir = filepath.Join(cfg.SubtitleCacheDir(), "downloaded", itemID)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	destPath := filepath.Join(cacheDir, fmt.Sprintf("%s.%s.%s", itemID, lang, format))
	tmpPath := destPath + ".tmp." + guid.New()[:8]
	if err := os.WriteFile(tmpPath, content, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}

	cls := scanner.ClassifySubtitle(filepath.Base(destPath), format)
	streamLang := lang
	if cls.Language != "" && cls.Language != "und" {
		streamLang = cls.Language
	}
	tx, err := store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if needCreateMediaSource {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO item_media_sources (id, item_id, name, path, protocol, container)
			VALUES (?, ?, ?, ?, 'File', ?)`, mediaSourceID, itemID, msName, msPath, msContainer); err != nil {
			return "", err
		}
	}

	var existingRowID int64
	scanErr := tx.QueryRowContext(ctx,
		`SELECT rowid FROM item_media_streams WHERE item_id = ? AND path = ? ORDER BY rowid ASC LIMIT 1`,
		itemID, destPath,
	).Scan(&existingRowID)
	if scanErr == nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE item_media_streams
			SET media_source_id = ?, stream_type = 'Subtitle', codec = ?, language = ?, sub_variant = ?,
			    display_title = ?, title = ?, is_external = 1
			WHERE rowid = ?`,
			mediaSourceID, format, streamLang, cls.SubVariant,
			cls.DisplayTitle, filepath.Base(destPath), existingRowID,
		); err != nil {
			return "", err
		}
	} else if errors.Is(scanErr, sql.ErrNoRows) {
		var maxIdx int
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(stream_index), -1) FROM item_media_streams WHERE item_id = ?`,
			itemID,
		).Scan(&maxIdx); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO item_media_streams (
				media_source_id, item_id, stream_index, stream_type, codec, language, sub_variant,
				display_title, title, width, height, video_range, audio_layout, channels,
				sample_rate, bitrate, is_default, is_forced, is_external, path
			) VALUES (?, ?, ?, 'Subtitle', ?, ?, ?, ?, ?, 0, 0, NULL, NULL, 0, 0, 0, 0, 0, 1, ?)`,
			mediaSourceID, itemID, maxIdx+1, format, streamLang, cls.SubVariant,
			cls.DisplayTitle, filepath.Base(destPath), destPath,
		); err != nil {
			return "", err
		}
	} else {
		return "", scanErr
	}

	if err := tx.Commit(); err != nil {
		return "", err
	}
	return mediaSourceID, nil
}
