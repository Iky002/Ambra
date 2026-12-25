package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/pkg/guid"
)

const (
	sqliteInChunkSize    = 400
	maxCountCacheEntries = 2048
	maxFTSQueryRunes     = 256
	maxFTSQueryTerms     = 32
)

var ErrNotFound = errors.New("not found")

// LibraryRecord represents a row in the libraries table.
type LibraryRecord struct {
	ID             string
	Name           string
	CollectionType string
	Paths          []string
	OptionsJSON    string
	CreatedAt      int64
	UpdatedAt      int64
}

// ParseLibraryOptions parses a library's options_json into a map and applies
// defaults (SaveLocalMetadata defaults to true when omitted).
func ParseLibraryOptions(raw string) map[string]any {
	opts := make(map[string]any)
	raw = strings.TrimSpace(raw)
	if raw != "" && raw != "{}" {
		_ = json.Unmarshal([]byte(raw), &opts)
	}
	if _, ok := opts["SaveLocalMetadata"]; !ok {
		opts["SaveLocalMetadata"] = true
	}
	return opts
}

// SaveLocalMetadataEnabled reports whether scraped NFO and artwork should be
// saved alongside media files for this library (defaults to true).
func (l *LibraryRecord) SaveLocalMetadataEnabled() bool {
	if l == nil {
		return true
	}
	opts := ParseLibraryOptions(l.OptionsJSON)
	if v, ok := opts["SaveLocalMetadata"].(bool); ok {
		return v
	}
	return true
}

// RealtimeMonitorEnabled reports whether filesystem realtime monitoring is
// enabled for this library (defaults to true when omitted).
func (l *LibraryRecord) RealtimeMonitorEnabled() bool {
	if l == nil {
		return true
	}
	opts := ParseLibraryOptions(l.OptionsJSON)
	if v, ok := opts["EnableRealtimeMonitor"].(bool); ok {
		return v
	}
	return true
}

// ChapterRecord represents a video chapter persisted inside ItemExtra.
type ChapterRecord struct {
	StartPositionTicks int64  `json:"start_position_ticks"`
	Name               string `json:"name,omitempty"`
	MarkerType         string `json:"marker_type,omitempty"`
}

// ItemExtra is stored as JSON in items.extra_json.
type ItemExtra struct {
	Overview                string            `json:"overview,omitempty"`
	Taglines                []string          `json:"taglines,omitempty"`
	ProviderIDs             map[string]string `json:"provider_ids,omitempty"`
	SeriesName              string            `json:"series_name,omitempty"`
	SeasonName              string            `json:"season_name,omitempty"`
	Album                   string            `json:"album,omitempty"`
	AlbumID                 string            `json:"album_id,omitempty"`
	AlbumArtist             string            `json:"album_artist,omitempty"`
	Artists                 []string          `json:"artists,omitempty"`
	PrimaryImageAspectRatio *float64          `json:"primary_image_aspect_ratio,omitempty"`
	CollectionType          string            `json:"collection_type,omitempty"`
	ExtraType               string            `json:"extra_type,omitempty"`
	Status                  string            `json:"status,omitempty"`
	Chapters                []ChapterRecord   `json:"chapters,omitempty"`
	LockedFields            []string          `json:"LockedFields,omitempty"`
	LockData                bool              `json:"LockData,omitempty"`
	PreventAutoMerge        bool              `json:"prevent_auto_merge,omitempty"`
}

// ItemRecord represents a row in the items table.
type ItemRecord struct {
	ID                string
	InternalID        *int64
	LibraryID         string
	ParentID          string
	SeriesID          string
	SeasonID          string
	Type              string
	MediaType         string
	IsFolder          bool
	IsStrm            bool
	Name              string
	OriginalTitle     string
	SortName          string
	IndexNumber       *int
	ParentIndexNumber *int
	ProductionYear    *int
	PremiereDate      *int64
	EndDate           *int64
	CommunityRating   *float64
	CriticRating      *float64
	OfficialRating    string
	RuntimeTicks      *int64
	Container         string
	Path              string
	FileSize          *int64
	FileMtime         *int64
	Etag              string
	Extra             ItemExtra
	DateCreated       int64
	DateModified      int64
}

// MediaSourceRecord represents a row in item_media_sources with its streams.
type MediaSourceRecord struct {
	ID                   string
	ItemID               string
	Name                 string
	Path                 string
	Protocol             string
	Container            string
	Size                 int64
	Bitrate              int
	RuntimeTicks         int64
	IsRemote             bool
	SupportsDirectPlay   bool
	SupportsDirectStream bool
	SupportsTranscoding  bool
	ExtraJSON            string
	Streams              []MediaStreamRecord
}

// MediaStreamRecord represents a row in item_media_streams.
type MediaStreamRecord struct {
	MediaSourceID      string
	ItemID             string
	StreamIndex        int
	StreamType         string
	Codec              string
	Language           string
	SubVariant         string
	DisplayTitle       string
	Title              string
	Width              int
	Height             int
	VideoRange         string
	VideoRangeType     string
	BitDepth           int
	Profile            string
	Level              *float64
	AverageFrameRate   *float64
	AspectRatio        string
	AudioLayout        string
	AudioSpatialFormat string
	Channels           int
	SampleRate         int
	Bitrate            int
	IsDefault          bool
	IsForced           bool
	IsExternal         bool
	Path               string
}

// ImageRecord represents a row in item_images.
type ImageRecord struct {
	ItemID     string
	ImageType  string
	ImageIndex int
	Path       string
	Tag        string
	Width      int
	Height     int
	Blurhash   string
}

// PersonInput represents a person credit to associate with an item.
type PersonInput struct {
	Name      string
	Role      string
	Type      string
	SortOrder int
}

// AncestorLink represents an entry in item_ancestors.
type AncestorLink struct {
	AncestorID string
	Depth      int
}

// UserItemDataRecord represents a row in user_item_data.
type UserItemDataRecord struct {
	UserID                string
	ItemID                string
	Played                bool
	PlayCount             int
	PlaybackPositionTicks int64
	IsFavorite            bool
	Likes                 *bool
	LastPlayedDate        *int64
	AudioStreamIndex      *int
	SubtitleStreamIndex   *int
}

// ItemFilter holds query parameters for QueryItems.
type ItemFilter struct {
	ServerID                  string
	UserID                    string
	PlaylistViewerUserID      string
	PlaylistViewerIsAdmin     bool
	PlaylistPublicOnly        bool
	ParentID                  string
	LibraryID                 string
	AllowedLibraryIDs         []string
	MaxParentalRating         *int
	BlockUnratedItems         []string
	BlockedTags               []string
	AllowedTags               []string
	SeriesID                  string
	SeasonID                  string
	Recursive                 bool
	GroupItemsIntoCollections bool
	IncludeItemTypes          []string
	ExcludeItemTypes          []string
	MediaTypes                []string
	MediaOrItemTypes          []string
	Containers                []string
	IDs                       []string
	ExcludeItemIDs            []string
	Genres                    []string
	GenreIDs                  []string
	Studios                   []string
	StudioIDs                 []string
	Tags                      []string
	ExcludeTags               []string
	OfficialRatings           []string
	VideoCodecs               []string
	AudioCodecs               []string
	SubtitleCodecs            []string
	VideoRanges               []string
	MinCommunityRating        *float64
	MinPremiereDate           *int64
	MinDateLastSaved          *int64
	MinDateCreated            *int64
	PersonIDs                 []string
	Persons                   []string
	Years                     []int
	MinYear                   int
	MaxYear                   int
	IsFolder                  *bool
	IsHD                      *bool
	Is4K                      *bool
	IsHDR                     *bool
	HasSubtitles              *bool
	IsPlayed                  *bool
	IsUnplayed                *bool
	IsFavorite                *bool
	IsLiked                   *bool
	IsResumable               *bool
	ExcludeHiddenResume       bool
	SearchTerm                string
	NameStartsWith            string
	NameStartsWithOrGreater   string
	NameLessThan              string
	SortBy                    []string
	SortOrder                 string
	StartIndex                int
	Limit                     int
	Fields                    []string
	EnableTotalRecordCount    *bool
}

// SearchHintFilter holds parameters for SearchHints.
type SearchHintFilter struct {
	UserID                string
	PlaylistViewerUserID  string
	PlaylistViewerIsAdmin bool
	ParentID              string
	AllowedLibraryIDs     []string
	MaxParentalRating     *int
	BlockUnratedItems     []string
	BlockedTags           []string
	AllowedTags           []string
	SearchTerm            string
	IncludeItemTypes      []string
	Limit                 int
}

// parentalRatingScores maps standard MPAA / TV / BBFC / FSK / HK / TW / JP / AU parental ratings
// to numeric scores matching /Localization/ParentalRatings.
var parentalRatingScores = map[string]int{
	"G":            1,
	"TV-Y":         1,
	"TV-G":         1,
	"U":            1,
	"0":            1,
	"0+":           1,
	"I":            1,
	"FSK-0":        1,
	"ALL":          1,
	"AL":           1,
	"APPROVED":     1,
	"PASSED":       1,
	"TV-Y7":        4,
	"TV-Y7-FV":     4,
	"6":            4,
	"6+":           4,
	"FSK-6":        4,
	"PG":           5,
	"TV-PG":        5,
	"IIA":          5,
	"PG-12":        7,
	"PG12":         7,
	"PG-13":        7,
	"PG13":         7,
	"12":           7,
	"12A":          7,
	"12+":          7,
	"13+":          7,
	"FSK-12":       7,
	"M":            7,
	"TV-14":        8,
	"14A":          8,
	"14+":          8,
	"15":           8,
	"15+":          8,
	"IIB":          8,
	"MA15+":        8,
	"MA-15+":       8,
	"R-15":         8,
	"R15":          8,
	"R15+":         8,
	"R":            9,
	"TV-MA":        9,
	"16":           9,
	"16+":          9,
	"17+":          9,
	"18":           9,
	"18+":          9,
	"18A":          9,
	"III":          9,
	"CAT-III":      9,
	"M18":          9,
	"FSK-16":       9,
	"FSK-18":       9,
	"R+":           9,
	"NR":           9,
	"UNRATED":      9,
	"NOT-RATED":    9,
	"NOT RATED":    9,
	"R18+":         9,
	"19":           10,
	"19+":          10,
	"R-18":         10,
	"R18":          10,
	"R-18+":        10,
	"R21":          10,
	"NC-17":        10,
	"NC17":         10,
	"AO":           10,
	"ADULT":        10,
	"EXPLICIT":     10,
	"X":            10,
	"XXX":          10,
}

// ParentalRatingScore maps a parental rating label (case-insensitive) to its numeric score.
func ParentalRatingScore(rating string) (int, bool) {
	key := strings.ToUpper(strings.TrimSpace(rating))
	if key == "" {
		return 0, false
	}
	if score, ok := parentalRatingScores[key]; ok {
		return score, true
	}
	// Strip optional country prefix such as "US:R", "JP:R18+", "DE:FSK 16".
	if idx := strings.IndexByte(key, ':'); idx > 0 && idx < len(key)-1 {
		key = strings.TrimSpace(key[idx+1:])
		if score, ok := parentalRatingScores[key]; ok {
			return score, true
		}
	}
	// Normalize whitespace/underscores to hyphens (e.g. "FSK 16" -> "FSK-16", "NC 17" -> "NC-17").
	norm := strings.NewReplacer(" ", "-", "_", "-").Replace(key)
	for strings.Contains(norm, "--") {
		norm = strings.ReplaceAll(norm, "--", "-")
	}
	if score, ok := parentalRatingScores[norm]; ok {
		return score, true
	}
	// Match US TV ratings with content descriptors (e.g. TV-MA-LSV, TV-14-DLV, TV-PG-V).
	switch {
	case strings.HasPrefix(norm, "TV-MA-"):
		return 9, true
	case strings.HasPrefix(norm, "TV-14-"):
		return 8, true
	case strings.HasPrefix(norm, "TV-PG-"):
		return 5, true
	case strings.HasPrefix(norm, "TV-Y7-"):
		return 4, true
	case strings.HasPrefix(norm, "TV-G-"), strings.HasPrefix(norm, "TV-Y-"):
		return 1, true
	}
	return 0, false
}

// ParseParentalRatingValue maps a parental rating label (case-insensitive) to its
// numeric rank. Truly empty ratings return 0 (controlled separately by BlockUnratedItems),
// whereas non-empty unrecognized rating labels return 100 (fail-closed).
func ParseParentalRatingValue(rating string) int {
	if strings.TrimSpace(rating) == "" {
		return 0
	}
	if score, ok := ParentalRatingScore(rating); ok {
		return score
	}
	return 100
}

// ExceedingParentalRatings returns a sorted slice of uppercase rating strings whose
// numeric score strictly exceeds maxScore.
func ExceedingParentalRatings(maxScore int) []string {
	var out []string
	for label, score := range parentalRatingScores {
		if score > maxScore {
			out = append(out, label)
		}
	}
	sort.Strings(out)
	return out
}

func normalizeBlockedTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

type parentalPolicy struct {
	MaxParentalRating *int
	BlockUnratedItems []string
	BlockedTags       []string
	AllowedTags       []string
}

func (p parentalPolicy) hasRestriction() bool {
	return p.MaxParentalRating != nil ||
		len(normalizeBlockedTags(p.BlockUnratedItems)) > 0 ||
		len(normalizeBlockedTags(p.BlockedTags)) > 0 ||
		len(normalizeBlockedTags(p.AllowedTags)) > 0
}

func policyFromFilter(f ItemFilter) parentalPolicy {
	return parentalPolicy{
		MaxParentalRating: f.MaxParentalRating,
		BlockUnratedItems: f.BlockUnratedItems,
		BlockedTags:       f.BlockedTags,
		AllowedTags:       f.AllowedTags,
	}
}

func policyFromSearchFilter(f SearchHintFilter) parentalPolicy {
	return parentalPolicy{
		MaxParentalRating: f.MaxParentalRating,
		BlockUnratedItems: f.BlockUnratedItems,
		BlockedTags:       f.BlockedTags,
		AllowedTags:       f.AllowedTags,
	}
}

func policyFromUserPolicy(p dto.UserPolicy) parentalPolicy {
	if p.IsAdministrator {
		return parentalPolicy{}
	}
	return parentalPolicy{
		MaxParentalRating: p.MaxParentalRating,
		BlockUnratedItems: p.BlockUnratedItems,
		BlockedTags:       p.BlockedTags,
		AllowedTags:       p.AllowedTags,
	}
}

func expandUnratedBlockedTypes(rawTypes []string) (blockAll bool, blockSeriesDescendants bool, blockTrailers bool, exactTypes []string) {
	norm := normalizeBlockedTags(rawTypes)
	if len(norm) == 0 {
		return false, false, false, nil
	}
	seen := make(map[string]struct{}, len(norm)+4)
	addExact := func(t string) {
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			exactTypes = append(exactTypes, t)
		}
	}
	for _, u := range norm {
		switch u {
		case "all", "true", "*":
			return true, true, true, nil
		case "series":
			blockSeriesDescendants = true
			addExact("series")
		case "trailer":
			blockTrailers = true
			addExact("trailer")
		case "music":
			addExact("music")
			addExact("audio")
			addExact("musicalbum")
			addExact("musicartist")
		default:
			addExact(u)
		}
	}
	return false, blockSeriesDescendants, blockTrailers, exactTypes
}

func appendBlockUnratedSQL(alias string, rawTypes []string) ([]string, []any) {
	blockAll, blockSeriesDesc, blockTrailers, exactTypes := expandUnratedBlockedTypes(rawTypes)
	if !blockAll && !blockSeriesDesc && !blockTrailers && len(exactTypes) == 0 {
		return nil, nil
	}
	extraRatedParentExpr := fmt.Sprintf(
		`(COALESCE(TRIM(%s.extra_type), '') != '' AND COALESCE(TRIM(%s.parent_id), '') != '' AND %s.parent_id != %s.library_id AND EXISTS (SELECT 1 FROM items pe WHERE pe.id = %s.parent_id AND COALESCE(TRIM(pe.official_rating), '') != ''))`,
		alias, alias, alias, alias, alias,
	)
	if blockAll {
		// An item is considered rated if it has a non-empty official_rating, if it is an Episode/Season
		// inheriting a non-empty official_rating from its parent Series, or if it is a child extra
		// inheriting a non-empty official_rating from its parent item.
		return []string{fmt.Sprintf(
			`(COALESCE(TRIM(%s.official_rating), '') != '' OR (LOWER(%s.type) IN ('episode', 'season') AND COALESCE(%s.series_id, '') != '' AND EXISTS (SELECT 1 FROM items ps WHERE ps.id = %s.series_id AND COALESCE(TRIM(ps.official_rating), '') != '')) OR %s)`,
			alias, alias, alias, alias, extraRatedParentExpr,
		)}, nil
	}

	var clauses []string
	var args []any
	if len(exactTypes) > 0 {
		ph := make([]string, len(exactTypes))
		for i, t := range exactTypes {
			ph[i] = "?"
			args = append(args, t)
		}
		clauses = append(clauses, fmt.Sprintf(
			`(LOWER(%s.type) NOT IN (%s) OR COALESCE(TRIM(%s.official_rating), '') != '' OR %s)`,
			alias, strings.Join(ph, ","), alias, extraRatedParentExpr,
		))
	}
	if blockTrailers {
		clauses = append(clauses, fmt.Sprintf(
			`(LOWER(COALESCE(%s.extra_type, '')) != 'trailer' OR COALESCE(TRIM(%s.official_rating), '') != '' OR %s)`,
			alias, alias, extraRatedParentExpr,
		))
	}
	if blockSeriesDesc {
		clauses = append(clauses, fmt.Sprintf(
			`(LOWER(%s.type) NOT IN ('episode', 'season') OR COALESCE(TRIM(%s.official_rating), '') != '' OR (COALESCE(%s.series_id, '') != '' AND EXISTS (SELECT 1 FROM items ps WHERE ps.id = %s.series_id AND COALESCE(TRIM(ps.official_rating), '') != '')))`,
			alias, alias, alias, alias,
		))
	}
	return clauses, args
}

func appendParentalPolicySQL(alias string, p parentalPolicy) ([]string, []any) {
	var (
		clauses []string
		args    []any
	)
	if p.MaxParentalRating != nil {
		maxVal := *p.MaxParentalRating
		if maxVal < 0 {
			maxVal = 0
		}
		clauses = append(clauses, fmt.Sprintf(
			`(%s.parental_rating_value <= ? AND (COALESCE(%s.series_id, '') = '' OR NOT EXISTS (SELECT 1 FROM items ps WHERE ps.id = %s.series_id AND ps.parental_rating_value > ?)) AND (COALESCE(TRIM(%s.extra_type), '') = '' OR COALESCE(TRIM(%s.parent_id), '') = '' OR NOT EXISTS (SELECT 1 FROM items pe WHERE pe.id = %s.parent_id AND (pe.parental_rating_value > ? OR (COALESCE(pe.series_id, '') != '' AND EXISTS (SELECT 1 FROM items pes WHERE pes.id = pe.series_id AND pes.parental_rating_value > ?))))))`,
			alias, alias, alias, alias, alias, alias,
		))
		args = append(args, maxVal, maxVal, maxVal, maxVal)
	}
	if uClauses, uArgs := appendBlockUnratedSQL(alias, p.BlockUnratedItems); len(uClauses) > 0 {
		clauses = append(clauses, uClauses...)
		args = append(args, uArgs...)
	}
	if normTags := normalizeBlockedTags(p.BlockedTags); len(normTags) > 0 {
		ph := make([]string, len(normTags))
		for i, t := range normTags {
			ph[i] = "?"
			args = append(args, t)
		}
		clauses = append(clauses, fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies t ON t.id = it.taxonomy_id
			WHERE (
				it.item_id IN (%s.id, COALESCE(%s.series_id, ''))
				OR (
					COALESCE(TRIM(%s.extra_type), '') != ''
					AND COALESCE(TRIM(%s.parent_id), '') != ''
					AND (
						it.item_id = %s.parent_id
						OR EXISTS (SELECT 1 FROM items pe WHERE pe.id = %s.parent_id AND COALESCE(pe.series_id, '') != '' AND it.item_id = pe.series_id)
					)
				)
			)
			  AND lower(t.kind) = 'tag'
			  AND lower(t.name) IN (%s)
		)`, alias, alias, alias, alias, alias, alias, strings.Join(ph, ",")))
	}
	if normAllowed := normalizeBlockedTags(p.AllowedTags); len(normAllowed) > 0 {
		ph := make([]string, len(normAllowed))
		tagArgs := make([]any, len(normAllowed))
		for i, t := range normAllowed {
			ph[i] = "?"
			tagArgs[i] = t
		}
		inClause := strings.Join(ph, ",")
		args = append(args, tagArgs...)
		args = append(args, tagArgs...)
		clauses = append(clauses, fmt.Sprintf(`(EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies t ON t.id = it.taxonomy_id
			WHERE it.item_id IN (%s.id, COALESCE(%s.series_id, ''))
			  AND lower(t.kind) = 'tag'
			  AND lower(t.name) IN (%s)
		) AND (
			COALESCE(TRIM(%s.extra_type), '') = ''
			OR COALESCE(TRIM(%s.parent_id), '') = ''
			OR NOT EXISTS (SELECT 1 FROM items pe WHERE pe.id = %s.parent_id)
			OR EXISTS (
				SELECT 1 FROM item_taxonomies itp
				JOIN taxonomies tp ON tp.id = itp.taxonomy_id
				WHERE (
					itp.item_id = %s.parent_id
					OR EXISTS (SELECT 1 FROM items pe WHERE pe.id = %s.parent_id AND COALESCE(pe.series_id, '') != '' AND itp.item_id = pe.series_id)
				)
				  AND lower(tp.kind) = 'tag'
				  AND lower(tp.name) IN (%s)
			)
		))`, alias, alias, inClause, alias, alias, alias, alias, alias, inClause))
	}
	return clauses, args
}

func appendParentalFilterSQL(alias string, maxRating *int, blockedTags []string) ([]string, []any) {
	return appendParentalPolicySQL(alias, parentalPolicy{
		MaxParentalRating: maxRating,
		BlockedTags:       blockedTags,
	})
}

func buildBoxSetVisibleChildExistsSQL(containerAlias string, allowedLibraryIDs []string, p parentalPolicy) (string, []any) {
	conds := []string{
		fmt.Sprintf("ic_vis.container_id = %s.id", containerAlias),
		"child_vis.extra_type = ''",
	}
	var args []any
	if len(allowedLibraryIDs) > 0 {
		ph := make([]string, len(allowedLibraryIDs))
		for idx, lid := range allowedLibraryIDs {
			ph[idx] = "?"
			args = append(args, guid.Normalize(lid))
		}
		conds = append(conds, fmt.Sprintf("child_vis.library_id IN (%s)", strings.Join(ph, ",")))
	}
	if pClauses, pArgs := appendParentalPolicySQL("child_vis", p); len(pClauses) > 0 {
		conds = append(conds, pClauses...)
		args = append(args, pArgs...)
	}
	sqlExpr := `EXISTS (
		SELECT 1 FROM item_collections ic_vis
		JOIN items child_vis ON child_vis.id = ic_vis.item_id
		WHERE ` + strings.Join(conds, " AND ") + `
	)`
	return sqlExpr, args
}

// buildLibraryAndPolicyWhere constructs SQL WHERE predicates for AllowedLibraryIDs and
// parental controls, allowing BoxSets (library_id = 'collections') and Playlists
// (library_id = 'playlists') to participate as candidates while enforcing that restricted
// users only see BoxSets containing >= 1 permitted child item.
func buildLibraryAndPolicyWhere(alias string, allowedLibraryIDs []string, p parentalPolicy) ([]string, []any) {
	hasLibsSlice := allowedLibraryIDs != nil
	hasLibs := len(allowedLibraryIDs) > 0
	hasParental := p.hasRestriction()
	if !hasLibsSlice && !hasParental {
		return nil, nil
	}

	var where []string
	var args []any

	if hasLibsSlice {
		if !hasLibs {
			where = append(where, fmt.Sprintf(`%s.library_id = 'playlists'`, alias))
		} else {
			ph := make([]string, len(allowedLibraryIDs))
			for idx, lid := range allowedLibraryIDs {
				ph[idx] = "?"
				args = append(args, guid.Normalize(lid))
			}
			visSQL, visArgs := buildBoxSetVisibleChildExistsSQL(alias, allowedLibraryIDs, p)
			where = append(where, fmt.Sprintf(
				`(%s.library_id IN (%s) OR (%s.library_id = 'collections' AND %s) OR %s.library_id = 'playlists')`,
				alias, strings.Join(ph, ","), alias, visSQL, alias,
			))
			args = append(args, visArgs...)
		}
	}

	if hasParental {
		normalClauses, normalArgs := appendParentalPolicySQL(alias, p)
		normalSQL := "1=1"
		if len(normalClauses) > 0 {
			normalSQL = strings.Join(normalClauses, " AND ")
		}

		// For BoxSet itself: enforce MaxParentalRating, BlockedTags, and explicit "BoxSet" in BlockUnratedItems,
		// while delegating child-level rating/unrated/AllowedTags visibility to the child EXISTS subquery.
		boxSelfPolicy := parentalPolicy{
			MaxParentalRating: p.MaxParentalRating,
			BlockedTags:       p.BlockedTags,
		}
		for _, u := range normalizeBlockedTags(p.BlockUnratedItems) {
			if u == "boxset" {
				boxSelfPolicy.BlockUnratedItems = []string{"boxset"}
				break
			}
		}
		selfClauses, selfArgs := appendParentalPolicySQL(alias, boxSelfPolicy)
		visSQL, visArgs := buildBoxSetVisibleChildExistsSQL(alias, allowedLibraryIDs, p)
		boxParts := append(selfClauses, visSQL)
		boxSQL := strings.Join(boxParts, " AND ")

		// For Playlist itself: enforce MaxParentalRating, BlockedTags, and explicit "Playlist" in BlockUnratedItems,
		// so unrated/untagged playlist containers are not falsely blocked by BlockUnratedItems=["All"] or AllowedTags.
		playlistSelfPolicy := parentalPolicy{
			MaxParentalRating: p.MaxParentalRating,
			BlockedTags:       p.BlockedTags,
		}
		for _, u := range normalizeBlockedTags(p.BlockUnratedItems) {
			if u == "playlist" {
				playlistSelfPolicy.BlockUnratedItems = []string{"playlist"}
				break
			}
		}
		plSelfClauses, plSelfArgs := appendParentalPolicySQL(alias, playlistSelfPolicy)
		plSelfSQL := "1=1"
		if len(plSelfClauses) > 0 {
			plSelfSQL = strings.Join(plSelfClauses, " AND ")
		}

		where = append(where, fmt.Sprintf(
			`((NOT (LOWER(%s.type) = 'boxset' AND %s.library_id = 'collections') AND LOWER(%s.type) != 'playlist' AND (%s)) OR (LOWER(%s.type) = 'boxset' AND %s.library_id = 'collections' AND (%s)) OR (LOWER(%s.type) = 'playlist' AND (%s)))`,
			alias, alias, alias, normalSQL, alias, alias, boxSQL, alias, plSelfSQL,
		))
		args = append(args, normalArgs...)
		args = append(args, selfArgs...)
		args = append(args, visArgs...)
		args = append(args, plSelfArgs...)
	}

	return where, args
}

// BuildLibraryAndPolicyWhere builds SQL WHERE predicates and bind arguments enforcing
// library RBAC (including LiveTV exclusion) and parental policy rules on table alias.
// The third return value is true when the user has zero allowed non-virtual libraries
// (e.g. non-nil empty AllowedLibraryIDs), allowing callers querying non-playlist/non-boxset
// types like Episodes to short-circuit cleanly.
func (r *LibraryRepo) BuildLibraryAndPolicyWhere(
	ctx context.Context,
	alias string,
	allowedLibraryIDs []string,
	policy dto.UserPolicy,
) ([]string, []any, bool) {
	effectiveAllowed := r.excludeLiveTvFromAllowedLibraries(ctx, allowedLibraryIDs, policy)
	noLibraries := effectiveAllowed != nil && len(effectiveAllowed) == 0
	conds, args := buildLibraryAndPolicyWhere(alias, effectiveAllowed, policyFromUserPolicy(policy))
	return conds, args, noLibraries
}

// HasAccessibleTaxonomyItem reports whether at least one item linked to taxonomyID
// is accessible under the given library RBAC, parental policy, and playlist visibility rules.
func (r *LibraryRepo) HasAccessibleTaxonomyItem(
	ctx context.Context,
	taxonomyID string,
	allowedLibraryIDs []string,
	policy dto.UserPolicy,
	viewerUserID string,
	viewerIsAdmin bool,
	publicOnly bool,
) (bool, error) {
	return r.hasAccessibleLinkedItem(ctx,
		`item_taxonomies link ON link.item_id = i.id`,
		`link.taxonomy_id = ?`,
		taxonomyID,
		allowedLibraryIDs, policy, viewerUserID, viewerIsAdmin, publicOnly,
	)
}

// HasAccessiblePersonItem reports whether at least one item linked to personID
// is accessible under the given library RBAC, parental policy, and playlist visibility rules.
func (r *LibraryRepo) HasAccessiblePersonItem(
	ctx context.Context,
	personID string,
	allowedLibraryIDs []string,
	policy dto.UserPolicy,
	viewerUserID string,
	viewerIsAdmin bool,
	publicOnly bool,
) (bool, error) {
	return r.hasAccessibleLinkedItem(ctx,
		`item_people link ON link.item_id = i.id`,
		`link.person_id = ?`,
		personID,
		allowedLibraryIDs, policy, viewerUserID, viewerIsAdmin, publicOnly,
	)
}

func (r *LibraryRepo) hasAccessibleLinkedItem(
	ctx context.Context,
	joinClause, linkWhere, linkID string,
	allowedLibraryIDs []string,
	policy dto.UserPolicy,
	viewerUserID string,
	viewerIsAdmin bool,
	publicOnly bool,
) (bool, error) {
	effectiveAllowed := r.excludeLiveTvFromAllowedLibraries(ctx, allowedLibraryIDs, policy)
	conds := []string{linkWhere, `COALESCE(TRIM(i.extra_type), '') = ''`}
	args := []any{linkID}

	polConds, polArgs := buildLibraryAndPolicyWhere("i", effectiveAllowed, policyFromUserPolicy(policy))
	conds = append(conds, polConds...)
	args = append(args, polArgs...)

	if plClause, plArgs := appendPlaylistVisibilitySQL("i", viewerUserID, viewerIsAdmin || policy.IsAdministrator, publicOnly); plClause != "" {
		conds = append(conds, plClause)
		args = append(args, plArgs...)
	}

	var exists int
	query := `SELECT EXISTS (
		SELECT 1
		FROM items i
		JOIN ` + joinClause + `
		WHERE ` + strings.Join(conds, " AND ") + `
	)`
	if err := r.store.Reader.QueryRowContext(ctx, query, args...).Scan(&exists); err != nil {
		return false, err
	}
	return exists != 0, nil
}

// GetItemExtraJSONBatch batch-loads items.extra_json for the given item IDs in chunked IN queries.
func (r *LibraryRepo) GetItemExtraJSONBatch(ctx context.Context, itemIDs []string) (map[string]string, error) {
	out := make(map[string]string)
	if len(itemIDs) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(itemIDs))
	unique := make([]string, 0, len(itemIDs))
	for _, raw := range itemIDs {
		if id := guid.Normalize(raw); id != "" {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				unique = append(unique, id)
			}
		}
	}
	if len(unique) == 0 {
		return out, nil
	}

	const batchSize = 500
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		batch := unique[start:end]
		ph := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			ph[i] = "?"
			args[i] = id
		}
		rows, err := r.store.Reader.QueryContext(ctx,
			`SELECT id, COALESCE(extra_json, '') FROM items WHERE id IN (`+strings.Join(ph, ",")+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, extraRaw string
			if scanErr := rows.Scan(&id, &extraRaw); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			out[guid.Normalize(id)] = extraRaw
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// GetPlaylistVisibilityBatch batch-loads IsPublic flags from server_config for the given playlist IDs.
func (r *LibraryRepo) GetPlaylistVisibilityBatch(ctx context.Context, playlistIDs []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(playlistIDs) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(playlistIDs))
	unique := make([]string, 0, len(playlistIDs))
	for _, raw := range playlistIDs {
		if id := guid.Normalize(raw); id != "" {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				unique = append(unique, id)
			}
		}
	}
	if len(unique) == 0 {
		return out, nil
	}

	const batchSize = 500
	const keyPrefix = "item_visibility_"
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		batch := unique[start:end]
		ph := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			ph[i] = "?"
			args[i] = keyPrefix + id
		}
		rows, err := r.store.Reader.QueryContext(ctx,
			`SELECT key, value_json FROM server_config WHERE key IN (`+strings.Join(ph, ",")+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key, raw string
			if scanErr := rows.Scan(&key, &raw); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			normID := strings.TrimPrefix(key, keyPrefix)
			var vis struct {
				IsPublic bool `json:"IsPublic"`
			}
			if json.Unmarshal([]byte(raw), &vis) == nil {
				out[normID] = vis.IsPublic
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// CanUserAccessLibrary reports whether a user with policy is permitted to access libraryID.
// Administrators have unrestricted access. Non-administrators require policy.EnableLiveTvAccess
// for any library with CollectionType == "livetv", even when policy.EnableAllFolders == true.
func (r *LibraryRepo) CanUserAccessLibrary(ctx context.Context, policy dto.UserPolicy, libraryID string) bool {
	normID := guid.Normalize(libraryID)
	if normID == "" {
		return false
	}
	if policy.IsAdministrator {
		return true
	}
	if strings.EqualFold(normID, "collections") || strings.EqualFold(normID, "playlists") {
		return true
	}
	lib, err := r.GetLibrary(ctx, normID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return false
	}
	if lib != nil && strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") && !policy.EnableLiveTvAccess {
		return false
	}
	if policy.EnableAllFolders {
		return true
	}
	for _, fid := range policy.EnabledFolders {
		if guid.Normalize(fid) == normID {
			return true
		}
	}
	return false
}

// AllowedLibraryIDsForPolicy resolves the allowed library ID slice for policy.
// Returns nil when the user has unrestricted access to all libraries. When !policy.IsAdministrator
// and !policy.EnableLiveTvAccess and at least one "livetv" library exists, returns an explicit
// non-nil slice excluding all "livetv" libraries even when policy.EnableAllFolders == true.
func (r *LibraryRepo) AllowedLibraryIDsForPolicy(ctx context.Context, policy dto.UserPolicy) []string {
	if policy.IsAdministrator {
		return nil
	}
	var liveTvSet map[string]bool
	var nonLiveTvIDs []string
	if !policy.EnableLiveTvAccess {
		libs, err := r.ListLibraries(ctx)
		if err != nil {
			return []string{}
		}
		nonLiveTvIDs = make([]string, 0, len(libs))
		for _, lib := range libs {
			norm := guid.Normalize(lib.ID)
			if strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") {
				if liveTvSet == nil {
					liveTvSet = make(map[string]bool)
				}
				liveTvSet[norm] = true
			} else if norm != "" {
				nonLiveTvIDs = append(nonLiveTvIDs, norm)
			}
		}
	}

	if policy.EnableAllFolders {
		if len(liveTvSet) == 0 {
			return nil
		}
		return nonLiveTvIDs
	}

	seen := make(map[string]bool, len(policy.EnabledFolders))
	allowed := make([]string, 0, len(policy.EnabledFolders))
	for _, fid := range policy.EnabledFolders {
		norm := guid.Normalize(fid)
		if norm == "" || seen[norm] {
			continue
		}
		if liveTvSet[norm] {
			continue
		}
		seen[norm] = true
		allowed = append(allowed, norm)
	}
	return allowed
}

func (r *LibraryRepo) excludeLiveTvFromAllowedLibraries(ctx context.Context, allowedLibraryIDs []string, policy dto.UserPolicy) []string {
	if policy.IsAdministrator || policy.EnableLiveTvAccess {
		return allowedLibraryIDs
	}
	libs, err := r.ListLibraries(ctx)
	if err != nil {
		return []string{}
	}
	var liveTvSet map[string]bool
	nonLiveTv := make([]string, 0, len(libs))
	for _, lib := range libs {
		norm := guid.Normalize(lib.ID)
		if strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") {
			if liveTvSet == nil {
				liveTvSet = make(map[string]bool)
			}
			liveTvSet[norm] = true
		} else if norm != "" {
			nonLiveTv = append(nonLiveTv, norm)
		}
	}
	if len(liveTvSet) == 0 {
		return allowedLibraryIDs
	}
	if allowedLibraryIDs == nil {
		return nonLiveTv
	}
	filtered := make([]string, 0, len(allowedLibraryIDs))
	for _, lid := range allowedLibraryIDs {
		norm := guid.Normalize(lid)
		if norm != "" && !liveTvSet[norm] {
			filtered = append(filtered, lid)
		}
	}
	return filtered
}

// IsItemBlockedByParentalPolicy reports whether rec is blocked by maxRating or blockedTags.
func (r *LibraryRepo) IsItemBlockedByParentalPolicy(ctx context.Context, rec *ItemRecord, maxRating *int, blockedTags []string) (bool, error) {
	return r.IsItemBlockedByPolicy(ctx, rec, dto.UserPolicy{
		EnableAllFolders:   true,
		EnableLiveTvAccess: true,
		MaxParentalRating:  maxRating,
		BlockedTags:        blockedTags,
	})
}

// IsItemBlockedByPolicy reports whether rec is blocked by the user's parental, tag, and LiveTV policy
// (EnableLiveTvAccess, MaxParentalRating, BlockUnratedItems, BlockedTags, AllowedTags, and BoxSet child visibility).
func (r *LibraryRepo) IsItemBlockedByPolicy(ctx context.Context, rec *ItemRecord, policy dto.UserPolicy) (bool, error) {
	return r.isItemBlockedByPolicyDepth(ctx, rec, policy, 0)
}

func (r *LibraryRepo) isItemBlockedByPolicyDepth(ctx context.Context, rec *ItemRecord, policy dto.UserPolicy, depth int) (bool, error) {
	if rec == nil || policy.IsAdministrator {
		return false, nil
	}

	if strings.TrimSpace(rec.Extra.ExtraType) != "" &&
		depth < 4 &&
		strings.TrimSpace(rec.ParentID) != "" &&
		guid.Normalize(rec.ParentID) != guid.Normalize(rec.ID) {
		parentRec, err := r.GetItemRecordByID(ctx, rec.ParentID)
		if err == nil && parentRec != nil {
			parentBlocked, pErr := r.isItemBlockedByPolicyDepth(ctx, parentRec, policy, depth+1)
			if pErr != nil {
				return false, pErr
			}
			if parentBlocked {
				return true, nil
			}
		}
	}

	if !policy.EnableLiveTvAccess && rec.LibraryID != "" && rec.LibraryID != "collections" && rec.LibraryID != "playlists" {
		if lib, err := r.GetLibrary(ctx, rec.LibraryID); err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		} else if lib != nil && strings.EqualFold(strings.TrimSpace(lib.CollectionType), "livetv") {
			return true, nil
		}
	}

	p := policyFromUserPolicy(policy)
	var allowedLibs []string
	if !policy.EnableAllFolders {
		allowedLibs = r.AllowedLibraryIDsForPolicy(ctx, policy)
	} else if !policy.EnableLiveTvAccess {
		allowedLibs = r.excludeLiveTvFromAllowedLibraries(ctx, nil, policy)
	}

	if strings.EqualFold(rec.Type, "BoxSet") {
		if p.MaxParentalRating != nil {
			maxVal := *p.MaxParentalRating
			if maxVal < 0 {
				maxVal = 0
			}
			if ParseParentalRatingValue(rec.OfficialRating) > maxVal {
				return true, nil
			}
		}
		for _, u := range normalizeBlockedTags(p.BlockUnratedItems) {
			if u == "boxset" && strings.TrimSpace(rec.OfficialRating) == "" {
				return true, nil
			}
		}
		if normTags := normalizeBlockedTags(p.BlockedTags); len(normTags) > 0 {
			if hit, err := r.itemMatchesTagSet(ctx, rec, normTags); err != nil || hit {
				return hit, err
			}
		}
		if allowedLibs != nil || p.hasRestriction() {
			if allowedLibs != nil && len(allowedLibs) == 0 {
				return true, nil
			}
			// Create dummy alias check via item_collections
			conds := []string{"ic_vis.container_id = ?", "child_vis.extra_type = ''"}
			args := []any{guid.Normalize(rec.ID)}
			if len(allowedLibs) > 0 {
				ph := make([]string, len(allowedLibs))
				for idx, lid := range allowedLibs {
					ph[idx] = "?"
					args = append(args, guid.Normalize(lid))
				}
				conds = append(conds, fmt.Sprintf("child_vis.library_id IN (%s)", strings.Join(ph, ",")))
			}
			if pClauses, pArgs := appendParentalPolicySQL("child_vis", p); len(pClauses) > 0 {
				conds = append(conds, pClauses...)
				args = append(args, pArgs...)
			}
			var hasVisibleChild int
			err := r.store.Reader.QueryRowContext(ctx,
				`SELECT EXISTS (
					SELECT 1 FROM item_collections ic_vis
					JOIN items child_vis ON child_vis.id = ic_vis.item_id
					WHERE `+strings.Join(conds, " AND ")+`
				)`, args...,
			).Scan(&hasVisibleChild)
			if err != nil {
				return false, err
			}
			if hasVisibleChild == 0 {
				return true, nil
			}
		}
		return false, nil
	}

	if strings.EqualFold(rec.Type, "Playlist") {
		if p.MaxParentalRating != nil {
			maxVal := *p.MaxParentalRating
			if maxVal < 0 {
				maxVal = 0
			}
			if ParseParentalRatingValue(rec.OfficialRating) > maxVal {
				return true, nil
			}
		}
		for _, u := range normalizeBlockedTags(p.BlockUnratedItems) {
			if u == "playlist" && strings.TrimSpace(rec.OfficialRating) == "" {
				return true, nil
			}
		}
		if normTags := normalizeBlockedTags(p.BlockedTags); len(normTags) > 0 {
			if hit, err := r.itemMatchesTagSet(ctx, rec, normTags); err != nil || hit {
				return hit, err
			}
		}
		return false, nil
	}

	if allowedLibs != nil && rec.LibraryID != "" && rec.LibraryID != "playlists" {
		normLib := guid.Normalize(rec.LibraryID)
		permitted := false
		for _, lid := range allowedLibs {
			if guid.Normalize(lid) == normLib {
				permitted = true
				break
			}
		}
		if !permitted {
			return true, nil
		}
	}

	if p.MaxParentalRating != nil {
		maxVal := *p.MaxParentalRating
		if maxVal < 0 {
			maxVal = 0
		}
		if ParseParentalRatingValue(rec.OfficialRating) > maxVal {
			return true, nil
		}
		if sid := guid.Normalize(rec.SeriesID); sid != "" {
			var seriesScore int
			if err := r.store.Reader.QueryRowContext(ctx, `SELECT parental_rating_value FROM items WHERE id = ?`, sid).Scan(&seriesScore); err == nil && seriesScore > maxVal {
				return true, nil
			}
		}
	}

	if len(p.BlockUnratedItems) > 0 {
		blocked, err := r.isItemBlockedAsUnrated(ctx, rec, p.BlockUnratedItems)
		if err != nil || blocked {
			return blocked, err
		}
	}

	if normTags := normalizeBlockedTags(p.BlockedTags); len(normTags) > 0 {
		if hit, err := r.itemMatchesTagSet(ctx, rec, normTags); err != nil || hit {
			return hit, err
		}
	}

	if normAllowed := normalizeBlockedTags(p.AllowedTags); len(normAllowed) > 0 {
		hit, err := r.itemMatchesTagSet(ctx, rec, normAllowed)
		if err != nil {
			return false, err
		}
		if !hit {
			return true, nil
		}
	}

	return false, nil
}

func (r *LibraryRepo) isItemBlockedAsUnrated(ctx context.Context, rec *ItemRecord, rawTypes []string) (bool, error) {
	if strings.TrimSpace(rec.OfficialRating) != "" {
		return false, nil
	}
	if strings.TrimSpace(rec.Extra.ExtraType) != "" {
		if pid := guid.Normalize(rec.ParentID); pid != "" && pid != guid.Normalize(rec.ID) {
			var pr sql.NullString
			err := r.store.Reader.QueryRowContext(ctx, `SELECT official_rating FROM items WHERE id = ?`, pid).Scan(&pr)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
			if strings.TrimSpace(pr.String) != "" {
				return false, nil
			}
		}
	}
	blockAll, blockSeriesDesc, blockTrailers, exactTypes := expandUnratedBlockedTypes(rawTypes)
	itemType := strings.ToLower(strings.TrimSpace(rec.Type))

	seriesHasRating := func() (bool, error) {
		sid := guid.Normalize(rec.SeriesID)
		if sid == "" {
			return false, nil
		}
		var sr sql.NullString
		err := r.store.Reader.QueryRowContext(ctx, `SELECT official_rating FROM items WHERE id = ?`, sid).Scan(&sr)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return strings.TrimSpace(sr.String) != "", nil
	}

	if blockAll {
		if itemType == "episode" || itemType == "season" {
			rated, err := seriesHasRating()
			if err != nil {
				return false, err
			}
			return !rated, nil
		}
		return true, nil
	}
	for _, t := range exactTypes {
		if itemType == t {
			return true, nil
		}
	}
	if blockTrailers && strings.EqualFold(rec.Extra.ExtraType, "trailer") {
		return true, nil
	}
	if blockSeriesDesc && (itemType == "episode" || itemType == "season") {
		rated, err := seriesHasRating()
		if err != nil {
			return false, err
		}
		if !rated {
			return true, nil
		}
	}
	return false, nil
}

func (r *LibraryRepo) itemMatchesTagSet(ctx context.Context, rec *ItemRecord, normTags []string) (bool, error) {
	itemIDs := []string{guid.Normalize(rec.ID), guid.Normalize(rec.SeriesID)}
	idPh := make([]string, len(itemIDs))
	args := make([]any, 0, len(itemIDs)+len(normTags))
	for i, id := range itemIDs {
		idPh[i] = "?"
		args = append(args, id)
	}
	ph := make([]string, len(normTags))
	for i, t := range normTags {
		ph[i] = "?"
		args = append(args, t)
	}
	var matched int
	err := r.store.Reader.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies t ON t.id = it.taxonomy_id
			WHERE it.item_id IN (%s)
			  AND lower(t.kind) = 'tag'
			  AND lower(t.name) IN (%s)
		)`, strings.Join(idPh, ","), strings.Join(ph, ",")), args...,
	).Scan(&matched)
	if err != nil {
		return false, err
	}
	return matched == 1, nil
}

func (r *LibraryRepo) loadRestrictedUserPolicy(ctx context.Context, userID string) (parentalPolicy, []string, bool) {
	uid := guid.Normalize(userID)
	if uid == "" {
		return parentalPolicy{}, nil, false
	}
	failClosed := func() (parentalPolicy, []string, bool) {
		zero := 0
		return parentalPolicy{MaxParentalRating: &zero}, []string{}, true
	}
	var isAdmin int
	var policyRaw string
	err := r.store.Reader.QueryRowContext(ctx, `SELECT is_admin, COALESCE(policy_json, '{}') FROM users WHERE id = ? OR id = ?`, uid, strings.TrimSpace(userID)).Scan(&isAdmin, &policyRaw)
	if err != nil {
		return failClosed()
	}
	if isAdmin == 1 {
		return parentalPolicy{}, nil, false
	}
	pol := DefaultUserPolicy(false)
	if trimmedRaw := strings.TrimSpace(policyRaw); trimmedRaw != "" && trimmedRaw != "{}" {
		if err := json.Unmarshal([]byte(trimmedRaw), &pol); err != nil {
			return failClosed()
		}
	}
	if pol.IsAdministrator {
		return parentalPolicy{}, nil, false
	}
	if pol.EnabledFolders == nil {
		pol.EnabledFolders = []string{}
	}
	p := policyFromUserPolicy(pol)
	var allowedLibs []string
	if !pol.EnableAllFolders {
		allowedLibs = r.AllowedLibraryIDsForPolicy(ctx, pol)
	} else if !pol.EnableLiveTvAccess {
		allowedLibs = r.excludeLiveTvFromAllowedLibraries(ctx, nil, pol)
	}
	return p, allowedLibs, p.hasRestriction() || allowedLibs != nil
}

// ItemCounts holds aggregate item counts by type.
type ItemCounts struct {
	MovieCount      int `json:"MovieCount"`
	SeriesCount     int `json:"SeriesCount"`
	EpisodeCount    int `json:"EpisodeCount"`
	ArtistCount     int `json:"ArtistCount"`
	ProgramCount    int `json:"ProgramCount"`
	TrailerCount    int `json:"TrailerCount"`
	SongCount       int `json:"SongCount"`
	AlbumCount      int `json:"AlbumCount"`
	MusicVideoCount int `json:"MusicVideoCount"`
	BoxSetCount     int `json:"BoxSetCount"`
	BookCount       int `json:"BookCount"`
	ItemCount       int `json:"ItemCount"`
}

// LibraryRepo implements media library, item, search and user-data persistence.
type LibraryRepo struct {
	store            *Store
	countMu          sync.RWMutex
	countEpoch       uint64
	countCache       map[string]int
	cachedItemCounts *ItemCounts
}

func NewLibraryRepo(store *Store) *LibraryRepo {
	return &LibraryRepo{
		store:      store,
		countCache: make(map[string]int),
	}
}

// InvalidateCountCache clears cached COUNT(*) and GetItemCounts results.
func (r *LibraryRepo) InvalidateCountCache() {
	r.countMu.Lock()
	r.countEpoch++
	r.countCache = make(map[string]int)
	r.cachedItemCounts = nil
	r.countMu.Unlock()
}

// --- Library CRUD ---

func (r *LibraryRepo) CreateLibrary(ctx context.Context, name, collectionType string, paths []string) (*LibraryRecord, error) {
	if collectionType == "" {
		collectionType = "movies"
	}
	if paths == nil {
		paths = []string{}
	}
	now := time.Now().Unix()
	rec := &LibraryRecord{
		ID:             guid.New(),
		Name:           name,
		CollectionType: collectionType,
		Paths:          paths,
		OptionsJSON:    `{"SaveLocalMetadata":true}`,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	pathsRaw, err := json.Marshal(rec.Paths)
	if err != nil {
		return nil, err
	}
	_, err = r.store.Writer.ExecContext(ctx,
		`INSERT INTO libraries (id, name, collection_type, paths_json, options_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.Name, rec.CollectionType, string(pathsRaw), rec.OptionsJSON, rec.CreatedAt, rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (r *LibraryRepo) ListLibraries(ctx context.Context) ([]LibraryRecord, error) {
	rows, err := r.store.Reader.QueryContext(ctx,
		`SELECT id, name, collection_type, paths_json, options_json, created_at, updated_at
		 FROM libraries ORDER BY created_at ASC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LibraryRecord
	for rows.Next() {
		var rec LibraryRecord
		var pathsRaw string
		if err := rows.Scan(&rec.ID, &rec.Name, &rec.CollectionType, &pathsRaw, &rec.OptionsJSON, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(pathsRaw), &rec.Paths)
		if rec.Paths == nil {
			rec.Paths = []string{}
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *LibraryRepo) GetLibrary(ctx context.Context, id string) (*LibraryRecord, error) {
	id = guid.Normalize(id)
	var rec LibraryRecord
	var pathsRaw string
	err := r.store.Reader.QueryRowContext(ctx,
		`SELECT id, name, collection_type, paths_json, options_json, created_at, updated_at
		 FROM libraries WHERE id = ?`, id,
	).Scan(&rec.ID, &rec.Name, &rec.CollectionType, &pathsRaw, &rec.OptionsJSON, &rec.CreatedAt, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(pathsRaw), &rec.Paths)
	if rec.Paths == nil {
		rec.Paths = []string{}
	}
	return &rec, nil
}

// UpdateLibraryOptions merges opts into the library's existing options_json and persists it.
func (r *LibraryRepo) UpdateLibraryOptions(ctx context.Context, id string, opts map[string]any) (*LibraryRecord, error) {
	lib, err := r.GetLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	merged := ParseLibraryOptions(lib.OptionsJSON)
	for k, v := range opts {
		merged[k] = v
	}
	if _, ok := merged["SaveLocalMetadata"]; !ok {
		merged["SaveLocalMetadata"] = true
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	if _, err := r.store.Writer.ExecContext(ctx,
		`UPDATE libraries SET options_json = ?, updated_at = ? WHERE id = ?`,
		string(raw), now, lib.ID,
	); err != nil {
		return nil, err
	}
	lib.OptionsJSON = string(raw)
	lib.UpdatedAt = now
	return lib, nil
}

func (r *LibraryRepo) DeleteLibrary(ctx context.Context, id string) error {
	id = guid.Normalize(id)
	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM item_search_fts WHERE item_id IN (SELECT id FROM items WHERE library_id = ?)`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM item_images WHERE item_id IN (SELECT id FROM items WHERE library_id = ?)`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM item_ancestors WHERE ancestor_id = ? OR descendant_id IN (SELECT id FROM items WHERE library_id = ?)`, id, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE library_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM libraries WHERE id = ?`, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.InvalidateCountCache()
	return nil
}

func (r *LibraryRepo) DeleteLibraryByName(ctx context.Context, name string) error {
	var id string
	err := r.store.Reader.QueryRowContext(ctx, `SELECT id FROM libraries WHERE name = ? LIMIT 1`, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return r.DeleteLibrary(ctx, id)
}

func (r *LibraryRepo) AddLibraryPath(ctx context.Context, id, path string) (*LibraryRecord, error) {
	lib, err := r.GetLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, p := range lib.Paths {
		if p == path {
			return lib, nil
		}
	}
	lib.Paths = append(lib.Paths, path)
	lib.UpdatedAt = time.Now().Unix()
	pathsRaw, err := json.Marshal(lib.Paths)
	if err != nil {
		return nil, err
	}
	_, err = r.store.Writer.ExecContext(ctx,
		`UPDATE libraries SET paths_json = ?, updated_at = ? WHERE id = ?`,
		string(pathsRaw), lib.UpdatedAt, lib.ID,
	)
	if err != nil {
		return nil, err
	}
	return lib, nil
}

// --- Item & Relation Writes ---

// BatchItemInput bundles an item record with its ancestor chain and optional FTS5 payload
// for single-transaction batch ingestion via UpsertItemsBatch.
type BatchItemInput struct {
	Item           *ItemRecord
	AncestorIDs    []string
	FTSTitleRaw    string
	FTSTitleTokens string
	FTSPinyinFull  string
	FTSPinyinInit  string
	FTSPeopleNames string
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func computeItemDerivedFields(item *ItemRecord) (sortKey, extraType string, parentalRatingValue int) {
	sortKey = PinyinSortKey(firstNonEmpty(item.SortName, item.Name))
	extraType = strings.ToLower(strings.TrimSpace(item.Extra.ExtraType))
	parentalRatingValue = ParseParentalRatingValue(item.OfficialRating)
	return sortKey, extraType, parentalRatingValue
}

func prepareItemForUpsert(item *ItemRecord, now int64) (extraRaw []byte, sortKey, extraType string, parentalRatingValue int, err error) {
	if item.ID == "" {
		item.ID = guid.New()
	} else {
		item.ID = guid.Normalize(item.ID)
	}
	if item.DateCreated == 0 {
		item.DateCreated = now
	}
	if item.DateModified == 0 {
		item.DateModified = now
	}
	if item.SortName == "" {
		item.SortName = strings.ToLower(item.Name)
	}
	if item.Etag == "" {
		item.Etag = guid.New()[:16]
	}
	extraRaw, err = json.Marshal(item.Extra)
	if err != nil {
		return nil, "", "", 0, err
	}
	sortKey, extraType, parentalRatingValue = computeItemDerivedFields(item)
	return extraRaw, sortKey, extraType, parentalRatingValue, nil
}

const upsertItemSQL = `
	INSERT INTO items (
		id, internal_id, library_id, parent_id, series_id, season_id,
		type, media_type, is_folder, is_strm,
		name, original_title, sort_name,
		index_number, parent_index_number, production_year,
		premiere_date, end_date, community_rating, critic_rating, official_rating,
		runtime_ticks, container, path, file_size, file_mtime,
		etag, extra_json, date_created, date_modified,
		sort_key, extra_type, parental_rating_value
	) VALUES (
		?, ?, ?, ?, ?, ?,
		?, ?, ?, ?,
		?, ?, ?,
		?, ?, ?,
		?, ?, ?, ?, ?,
		?, ?, ?, ?, ?,
		?, ?, ?, ?,
		?, ?, ?
	)
	ON CONFLICT(id) DO UPDATE SET
		library_id = excluded.library_id,
		parent_id = excluded.parent_id,
		series_id = excluded.series_id,
		season_id = excluded.season_id,
		type = excluded.type,
		media_type = excluded.media_type,
		is_folder = excluded.is_folder,
		is_strm = excluded.is_strm,
		name = excluded.name,
		original_title = excluded.original_title,
		sort_name = excluded.sort_name,
		index_number = excluded.index_number,
		parent_index_number = excluded.parent_index_number,
		production_year = excluded.production_year,
		premiere_date = excluded.premiere_date,
		end_date = excluded.end_date,
		community_rating = excluded.community_rating,
		critic_rating = excluded.critic_rating,
		official_rating = excluded.official_rating,
		runtime_ticks = excluded.runtime_ticks,
		container = excluded.container,
		path = excluded.path,
		file_size = excluded.file_size,
		file_mtime = excluded.file_mtime,
		etag = excluded.etag,
		extra_json = excluded.extra_json,
		date_modified = excluded.date_modified,
		sort_key = excluded.sort_key,
		extra_type = excluded.extra_type,
		parental_rating_value = excluded.parental_rating_value
`

func (r *LibraryRepo) UpsertItem(ctx context.Context, item *ItemRecord) error {
	extraRaw, sortKey, extraType, parentalRatingValue, err := prepareItemForUpsert(item, time.Now().Unix())
	if err != nil {
		return err
	}
	_, err = r.store.Writer.ExecContext(ctx, upsertItemSQL,
		item.ID, item.InternalID, item.LibraryID, nullStr(item.ParentID), nullStr(item.SeriesID), nullStr(item.SeasonID),
		item.Type, nullStr(item.MediaType), boolToInt(item.IsFolder), boolToInt(item.IsStrm),
		item.Name, nullStr(item.OriginalTitle), item.SortName,
		item.IndexNumber, item.ParentIndexNumber, item.ProductionYear,
		item.PremiereDate, item.EndDate, item.CommunityRating, item.CriticRating, nullStr(item.OfficialRating),
		item.RuntimeTicks, nullStr(item.Container), nullStr(item.Path), item.FileSize, item.FileMtime,
		item.Etag, string(extraRaw), item.DateCreated, item.DateModified,
		sortKey, extraType, parentalRatingValue,
	)
	if err != nil {
		return err
	}
	r.InvalidateCountCache()
	return nil
}

// UpsertItemsBatch upserts items, their ancestor links, and optional FTS5 rows in a single transaction.
func (r *LibraryRepo) UpsertItemsBatch(ctx context.Context, batch []BatchItemInput) error {
	if len(batch) == 0 {
		return nil
	}
	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	selItemRowIDStmt, err := tx.PrepareContext(ctx, `SELECT rowid FROM items WHERE id = ?`)
	if err != nil {
		return err
	}
	defer selItemRowIDStmt.Close()

	itemStmt, err := tx.PrepareContext(ctx, upsertItemSQL)
	if err != nil {
		return err
	}
	defer itemStmt.Close()

	delAncStmt, err := tx.PrepareContext(ctx, `DELETE FROM item_ancestors WHERE descendant_id = ?`)
	if err != nil {
		return err
	}
	defer delAncStmt.Close()

	insAncStmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO item_ancestors (ancestor_id, descendant_id, depth) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insAncStmt.Close()

	selFTSByRowIDStmt, err := tx.PrepareContext(ctx, `SELECT item_id, title_raw, title_tokens, pinyin_full, pinyin_initials, people_names FROM item_search_fts WHERE rowid = ?`)
	if err != nil {
		return err
	}
	defer selFTSByRowIDStmt.Close()

	delFTSByRowIDStmt, err := tx.PrepareContext(ctx, `DELETE FROM item_search_fts WHERE rowid = ?`)
	if err != nil {
		return err
	}
	defer delFTSByRowIDStmt.Close()

	insFTSWithRowIDStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO item_search_fts (rowid, item_id, title_raw, title_tokens, pinyin_full, pinyin_initials, people_names)
		VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insFTSWithRowIDStmt.Close()

	selFTSByItemStmt, err := tx.PrepareContext(ctx, `SELECT title_raw, title_tokens, pinyin_full, pinyin_initials, people_names FROM item_search_fts WHERE item_id = ? LIMIT 1`)
	if err != nil {
		return err
	}
	defer selFTSByItemStmt.Close()

	delFTSByItemStmt, err := tx.PrepareContext(ctx, `DELETE FROM item_search_fts WHERE item_id = ?`)
	if err != nil {
		return err
	}
	defer delFTSByItemStmt.Close()

	insFTSAutoStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO item_search_fts (item_id, title_raw, title_tokens, pinyin_full, pinyin_initials, people_names)
		VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insFTSAutoStmt.Close()

	now := time.Now().Unix()
	for _, entry := range batch {
		if entry.Item == nil {
			continue
		}
		item := entry.Item
		extraRaw, sortKey, extraType, parentalRatingValue, err := prepareItemForUpsert(item, now)
		if err != nil {
			return err
		}

		var itemRowID int64
		existedBefore := selItemRowIDStmt.QueryRowContext(ctx, item.ID).Scan(&itemRowID) == nil

		res, err := itemStmt.ExecContext(ctx,
			item.ID, item.InternalID, item.LibraryID, nullStr(item.ParentID), nullStr(item.SeriesID), nullStr(item.SeasonID),
			item.Type, nullStr(item.MediaType), boolToInt(item.IsFolder), boolToInt(item.IsStrm),
			item.Name, nullStr(item.OriginalTitle), item.SortName,
			item.IndexNumber, item.ParentIndexNumber, item.ProductionYear,
			item.PremiereDate, item.EndDate, item.CommunityRating, item.CriticRating, nullStr(item.OfficialRating),
			item.RuntimeTicks, nullStr(item.Container), nullStr(item.Path), item.FileSize, item.FileMtime,
			item.Etag, string(extraRaw), item.DateCreated, item.DateModified,
			sortKey, extraType, parentalRatingValue,
		)
		if err != nil {
			return err
		}
		if !existedBefore {
			if rid, err := res.LastInsertId(); err == nil && rid > 0 {
				itemRowID = rid
			} else {
				_ = selItemRowIDStmt.QueryRowContext(ctx, item.ID).Scan(&itemRowID)
			}
		}

		// Replace item_ancestors: self (depth 0), parent, library, and any explicit AncestorIDs.
		if existedBefore {
			if _, err := delAncStmt.ExecContext(ctx, item.ID); err != nil {
				return err
			}
		}
		seenAnc := make(map[string]struct{}, 3+len(entry.AncestorIDs))
		depth := 0
		addAnc := func(rawID string) error {
			aid := guid.Normalize(rawID)
			if aid == "" {
				return nil
			}
			if _, ok := seenAnc[aid]; ok {
				return nil
			}
			seenAnc[aid] = struct{}{}
			_, err := insAncStmt.ExecContext(ctx, aid, item.ID, depth)
			depth++
			return err
		}
		if err := addAnc(item.ID); err != nil {
			return err
		}
		if err := addAnc(item.ParentID); err != nil {
			return err
		}
		if err := addAnc(item.LibraryID); err != nil {
			return err
		}
		for _, aid := range entry.AncestorIDs {
			if err := addAnc(aid); err != nil {
				return err
			}
		}

		// Upsert FTS5 with O(log N) rowid-pinned dirty-check when FTSTitleRaw is provided.
		if strings.TrimSpace(entry.FTSTitleRaw) != "" {
			titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames := normalizeFTSFields(
				entry.FTSTitleRaw, entry.FTSTitleTokens, entry.FTSPinyinFull, entry.FTSPinyinInit, entry.FTSPeopleNames,
			)
			var curItemID, curRaw, curTokens, curPinyinFull, curPinyinInit, curPeople string
			rowErr := selFTSByRowIDStmt.QueryRowContext(ctx, itemRowID).Scan(
				&curItemID, &curRaw, &curTokens, &curPinyinFull, &curPinyinInit, &curPeople,
			)
			switch {
			case rowErr == nil && curItemID == item.ID:
				if curRaw == titleRaw &&
					curTokens == titleTokens &&
					curPinyinFull == pinyinFull &&
					curPinyinInit == pinyinInitials &&
					curPeople == peopleNames {
					continue
				}
				if _, err := delFTSByRowIDStmt.ExecContext(ctx, itemRowID); err != nil {
					return err
				}
				if _, err := insFTSWithRowIDStmt.ExecContext(ctx, itemRowID, item.ID, titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames); err != nil {
					return err
				}
			case errors.Is(rowErr, sql.ErrNoRows) && itemRowID > 0:
				if existedBefore {
					if err := selFTSByItemStmt.QueryRowContext(ctx, item.ID).Scan(&curRaw, &curTokens, &curPinyinFull, &curPinyinInit, &curPeople); err == nil {
						if curRaw == titleRaw &&
							curTokens == titleTokens &&
							curPinyinFull == pinyinFull &&
							curPinyinInit == pinyinInitials &&
							curPeople == peopleNames {
							continue
						}
						if _, err := delFTSByItemStmt.ExecContext(ctx, item.ID); err != nil {
							return err
						}
					}
				}
				if _, err := insFTSWithRowIDStmt.ExecContext(ctx, itemRowID, item.ID, titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames); err != nil {
					return err
				}
			default:
				// Legacy rowid collision fallback.
				if err := selFTSByItemStmt.QueryRowContext(ctx, item.ID).Scan(&curRaw, &curTokens, &curPinyinFull, &curPinyinInit, &curPeople); err == nil {
					if curRaw == titleRaw &&
						curTokens == titleTokens &&
						curPinyinFull == pinyinFull &&
						curPinyinInit == pinyinInitials &&
						curPeople == peopleNames {
						continue
					}
				}
				if _, err := delFTSByItemStmt.ExecContext(ctx, item.ID); err != nil {
					return err
				}
				if _, err := insFTSAutoStmt.ExecContext(ctx, item.ID, titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames); err != nil {
					return err
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	r.InvalidateCountCache()
	return nil
}

// FindItemByPath looks up an existing item by library_id and path (for incremental scanning).
func (r *LibraryRepo) FindItemByPath(ctx context.Context, libraryID, path string) (*ItemRecord, error) {
	row := r.store.Reader.QueryRowContext(ctx,
		`SELECT id, library_id, parent_id, series_id, season_id, type, media_type, is_folder, is_strm,
		        name, original_title, sort_name, index_number, parent_index_number, production_year,
		        premiere_date, end_date, community_rating, critic_rating, official_rating,
		        runtime_ticks, container, path, file_size, file_mtime, etag, extra_json, date_created, date_modified
		 FROM items WHERE library_id = ? AND path = ? LIMIT 1`,
		guid.Normalize(libraryID), path,
	)
	rec, err := scanItemRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return rec, err
}

func (r *LibraryRepo) ReplaceItemAncestors(ctx context.Context, itemID string, ancestors []AncestorLink) error {
	itemID = guid.Normalize(itemID)
	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM item_ancestors WHERE descendant_id = ?`, itemID); err != nil {
		return err
	}
	for _, a := range ancestors {
		if a.AncestorID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO item_ancestors (ancestor_id, descendant_id, depth) VALUES (?, ?, ?)`,
			guid.Normalize(a.AncestorID), itemID, a.Depth,
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.InvalidateCountCache()
	return nil
}

func (r *LibraryRepo) ReplaceMediaSourcesAndStreams(ctx context.Context, itemID string, sources []MediaSourceRecord) error {
	itemID = guid.Normalize(itemID)
	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM item_media_streams WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM item_media_sources WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	for _, src := range sources {
		srcID := src.ID
		if srcID == "" {
			srcID = guid.New()
		}
		proto := src.Protocol
		if proto == "" {
			proto = "File"
		}
		extra := mergeStreamMetaIntoExtraJSON(src.ExtraJSON, src.Streams)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO item_media_sources (
				id, item_id, name, path, protocol, container, size, bitrate, runtime_ticks,
				is_remote, supports_direct_play, supports_direct_stream, supports_transcoding, extra_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			srcID, itemID, src.Name, src.Path, proto, nullStr(src.Container), src.Size, src.Bitrate, src.RuntimeTicks,
			boolToInt(src.IsRemote), boolToInt(src.SupportsDirectPlay), boolToInt(src.SupportsDirectStream), boolToInt(src.SupportsTranscoding), extra,
		); err != nil {
			return err
		}
		for _, st := range src.Streams {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO item_media_streams (
					media_source_id, item_id, stream_index, stream_type, codec, language, sub_variant,
					display_title, title, width, height, video_range, audio_layout, channels,
					sample_rate, bitrate, is_default, is_forced, is_external, path
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				srcID, itemID, st.StreamIndex, st.StreamType, nullStr(st.Codec), nullStr(st.Language), nullStr(st.SubVariant),
				nullStr(st.DisplayTitle), nullStr(st.Title), st.Width, st.Height, nullStr(st.VideoRange), nullStr(st.AudioLayout), st.Channels,
				st.SampleRate, st.Bitrate, boolToInt(st.IsDefault), boolToInt(st.IsForced), boolToInt(st.IsExternal), nullStr(st.Path),
			); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (r *LibraryRepo) ReplaceItemImages(ctx context.Context, itemID string, images []ImageRecord) error {
	itemID = guid.Normalize(itemID)
	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM item_images WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	for _, img := range images {
		tag := img.Tag
		if tag == "" {
			tag = guid.New()[:16]
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO item_images (item_id, image_type, image_index, path, tag, width, height, blurhash)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			itemID, img.ImageType, img.ImageIndex, img.Path, tag, img.Width, img.Height, nullStr(img.Blurhash),
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *LibraryRepo) UpsertImage(ctx context.Context, img *ImageRecord) error {
	if img == nil {
		return nil
	}
	itemID := guid.Normalize(img.ItemID)
	tag := img.Tag
	if tag == "" {
		tag = guid.New()[:16]
	}
	_, err := r.store.Writer.ExecContext(ctx, `
		INSERT OR REPLACE INTO item_images (item_id, image_type, image_index, path, tag, width, height, blurhash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		itemID, img.ImageType, img.ImageIndex, img.Path, tag, img.Width, img.Height, nullStr(img.Blurhash),
	)
	return err
}

func (r *LibraryRepo) ReplaceItemTaxonomies(ctx context.Context, itemID string, kind string, names []string) error {
	itemID = guid.Normalize(itemID)
	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM item_taxonomies
		WHERE item_id = ? AND taxonomy_id IN (SELECT id FROM taxonomies WHERE kind = ?)`,
		itemID, kind,
	); err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(names))
	for _, rawName := range names {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}

		var taxID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE kind = ? AND name = ?`, kind, name).Scan(&taxID)
		if errors.Is(err, sql.ErrNoRows) {
			taxID = guid.New()
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO taxonomies (id, kind, name, sort_name) VALUES (?, ?, ?, ?)`,
				taxID, kind, name, strings.ToLower(name),
			); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO item_taxonomies (item_id, taxonomy_id) VALUES (?, ?)`,
			itemID, taxID,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *LibraryRepo) ReplaceItemPeople(ctx context.Context, itemID string, people []PersonInput) error {
	itemID = guid.Normalize(itemID)
	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM item_people WHERE item_id = ?`, itemID); err != nil {
		return err
	}

	for i, p := range people {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		pType := p.Type
		if pType == "" {
			pType = "Actor"
		}
		var personID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM people WHERE name = ?`, name).Scan(&personID)
		if errors.Is(err, sql.ErrNoRows) {
			personID = guid.New()
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO people (id, name, sort_name, extra_json) VALUES (?, ?, ?, '{}')`,
				personID, name, strings.ToLower(name),
			); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		sortOrder := p.SortOrder
		if sortOrder == 0 {
			sortOrder = i
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO item_people (item_id, person_id, role, person_type, sort_order) VALUES (?, ?, ?, ?, ?)`,
			itemID, personID, nullStr(p.Role), pType, sortOrder,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func normalizeFTSFields(titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames string) (string, string, string, string, string) {
	titleRaw = TradToSimp(titleRaw)
	peopleRaw := TradToSimp(peopleNames)
	if strings.TrimSpace(titleTokens) == "" && strings.TrimSpace(titleRaw) != "" {
		titleTokens = tokenizeForFTSSQLite(titleRaw)
	} else {
		titleTokens = TradToSimp(titleTokens)
	}
	if strings.TrimSpace(pinyinFull) == "" || strings.TrimSpace(pinyinInitials) == "" {
		autoFull, autoInitials := ToPinyin(strings.TrimSpace(titleRaw + " " + peopleRaw))
		if strings.TrimSpace(pinyinFull) == "" {
			pinyinFull = autoFull
		}
		if strings.TrimSpace(pinyinInitials) == "" {
			pinyinInitials = autoInitials
		}
	}
	if strings.TrimSpace(peopleRaw) != "" {
		peopleNames = tokenizeForFTSSQLite(peopleRaw)
	} else {
		peopleNames = ""
	}
	return titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames
}

func (r *LibraryRepo) UpsertSearchFTS(ctx context.Context, itemID, titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames string) error {
	itemID = guid.Normalize(itemID)
	titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames = normalizeFTSFields(
		titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames,
	)

	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Fast O(log N) path via items.rowid when the item exists in items.
	var itemRowID int64
	hasItemRowID := tx.QueryRowContext(ctx, `SELECT rowid FROM items WHERE id = ?`, itemID).Scan(&itemRowID) == nil

	var (
		curItemID, curRaw, curTokens, curPinyinFull, curPinyinInit, curPeople string
		pinnedHit                                                              bool
		rowIDFree                                                              bool
	)
	if hasItemRowID && itemRowID > 0 {
		err := tx.QueryRowContext(ctx,
			`SELECT item_id, title_raw, title_tokens, pinyin_full, pinyin_initials, people_names
			 FROM item_search_fts WHERE rowid = ?`, itemRowID,
		).Scan(&curItemID, &curRaw, &curTokens, &curPinyinFull, &curPinyinInit, &curPeople)
		if err == nil && curItemID == itemID {
			if curRaw == titleRaw &&
				curTokens == titleTokens &&
				curPinyinFull == pinyinFull &&
				curPinyinInit == pinyinInitials &&
				curPeople == peopleNames {
				return nil
			}
			pinnedHit = true
		} else if errors.Is(err, sql.ErrNoRows) {
			rowIDFree = true
		}
	}

	if !pinnedHit {
		if err := tx.QueryRowContext(ctx,
			`SELECT title_raw, title_tokens, pinyin_full, pinyin_initials, people_names
			 FROM item_search_fts WHERE item_id = ? LIMIT 1`, itemID,
		).Scan(&curRaw, &curTokens, &curPinyinFull, &curPinyinInit, &curPeople); err == nil {
			if curRaw == titleRaw &&
				curTokens == titleTokens &&
				curPinyinFull == pinyinFull &&
				curPinyinInit == pinyinInitials &&
				curPeople == peopleNames {
				return nil
			}
		}
	}

	if pinnedHit {
		if _, err := tx.ExecContext(ctx, `DELETE FROM item_search_fts WHERE rowid = ?`, itemRowID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO item_search_fts (rowid, item_id, title_raw, title_tokens, pinyin_full, pinyin_initials, people_names)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			itemRowID, itemID, titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames,
		); err != nil {
			return err
		}
		return tx.Commit()
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM item_search_fts WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	if rowIDFree && itemRowID > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO item_search_fts (rowid, item_id, title_raw, title_tokens, pinyin_full, pinyin_initials, people_names)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			itemRowID, itemID, titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO item_search_fts (item_id, title_raw, title_tokens, pinyin_full, pinyin_initials, people_names)
			VALUES (?, ?, ?, ?, ?, ?)`,
			itemID, titleRaw, titleTokens, pinyinFull, pinyinInitials, peopleNames,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- FTS5 Query Builder ---

// BuildFTSQuery converts a user search string into an FTS5 MATCH query supporting
// multi-term out-of-order Chinese/English fuzzy search with Traditional-to-Simplified
// normalization.
func BuildFTSQuery(term string) string {
	term = strings.TrimSpace(TradToSimp(term))
	if term == "" {
		return ""
	}
	if r := []rune(term); len(r) > maxFTSQueryRunes {
		term = string(r[:maxFTSQueryRunes])
	}
	// Split on whitespace, control characters, and punctuation into logical tokens
	var rawTokens []string
	var cur strings.Builder
	for _, r := range term {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			if cur.Len() > 0 {
				rawTokens = append(rawTokens, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		rawTokens = append(rawTokens, cur.String())
	}

	var exprs []string
	seen := make(map[string]struct{})
	addTerm := func(t string) {
		if len(exprs) >= maxFTSQueryTerms {
			return
		}
		t = strings.ReplaceAll(t, `"`, "")
		if t == "" {
			return
		}
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		exprs = append(exprs, fmt.Sprintf(`"%s"*`, t))
	}

	for _, tok := range rawTokens {
		// Separate contiguous CJK runs from ASCII/Latin runs
		runes := []rune(tok)
		i := 0
		for i < len(runes) {
			if isCJK(runes[i]) {
				j := i
				for j < len(runes) && isCJK(runes[j]) {
					j++
				}
				cjk := runes[i:j]
				if len(cjk) <= 2 {
					addTerm(string(cjk))
				} else {
					// Break into overlapping 2-grams so any length substring matches title_tokens bigrams
					for k := 0; k < len(cjk)-1; k++ {
						addTerm(string(cjk[k : k+2]))
					}
				}
				i = j
			} else {
				j := i
				for j < len(runes) && !isCJK(runes[j]) {
					j++
				}
				addTerm(strings.ToLower(string(runes[i:j])))
				i = j
			}
		}
	}
	if len(exprs) == 0 {
		return ""
	}
	return strings.Join(exprs, " AND ")
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

// --- Core Queries ---

// prefixUpperBound returns the smallest string strictly greater than every string
// having the given prefix, enabling B-Tree range scans (sort_key >= prefix AND sort_key < upper).
func prefixUpperBound(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}

const sqliteMaxInlineIDPlaceholders = 500

func appendSafeIDSetSQL(col string, rawIDs []string, negate bool) (string, []any) {
	if len(rawIDs) == 0 {
		return "", nil
	}
	seen := make(map[string]struct{}, len(rawIDs))
	normIDs := make([]string, 0, len(rawIDs))
	for _, raw := range rawIDs {
		if norm := guid.Normalize(raw); norm != "" {
			if _, dup := seen[norm]; !dup {
				seen[norm] = struct{}{}
				normIDs = append(normIDs, norm)
			}
		}
	}
	if len(normIDs) == 0 {
		return "", nil
	}
	op := "IN"
	if negate {
		op = "NOT IN"
	}
	if len(normIDs) <= sqliteMaxInlineIDPlaceholders {
		ph := make([]string, len(normIDs))
		args := make([]any, len(normIDs))
		for i, id := range normIDs {
			ph[i] = "?"
			args[i] = id
		}
		return fmt.Sprintf(`%s %s (%s)`, col, op, strings.Join(ph, ",")), args
	}
	rawJSON, _ := json.Marshal(normIDs)
	return fmt.Sprintf(`%s %s (SELECT value FROM json_each(?))`, col, op), []any{string(rawJSON)}
}

func appendSafeStringSetSQL(colExpr string, values []string, negate bool, lowerCol bool) (string, []any) {
	if len(values) == 0 {
		return "", nil
	}
	seen := make(map[string]struct{}, len(values))
	dedup := make([]string, 0, len(values))
	for _, v := range values {
		if lowerCol {
			v = strings.ToLower(strings.TrimSpace(v))
		}
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			dedup = append(dedup, v)
		}
	}
	if len(dedup) == 0 {
		return "", nil
	}
	expr := colExpr
	if lowerCol {
		expr = fmt.Sprintf("lower(%s)", colExpr)
	}
	op := "IN"
	if negate {
		op = "NOT IN"
	}
	if len(dedup) <= sqliteMaxInlineIDPlaceholders {
		ph := make([]string, len(dedup))
		args := make([]any, len(dedup))
		for i, v := range dedup {
			ph[i] = "?"
			args[i] = v
		}
		return fmt.Sprintf(`%s %s (%s)`, expr, op, strings.Join(ph, ",")), args
	}
	rawJSON, _ := json.Marshal(dedup)
	return fmt.Sprintf(`%s %s (SELECT value FROM json_each(?))`, expr, op), []any{string(rawJSON)}
}

func appendSafeIntSetSQL(colExpr string, values []int, negate bool) (string, []any) {
	if len(values) == 0 {
		return "", nil
	}
	seen := make(map[int]struct{}, len(values))
	dedup := make([]int, 0, len(values))
	for _, v := range values {
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			dedup = append(dedup, v)
		}
	}
	if len(dedup) == 0 {
		return "", nil
	}
	op := "IN"
	if negate {
		op = "NOT IN"
	}
	if len(dedup) <= sqliteMaxInlineIDPlaceholders {
		ph := make([]string, len(dedup))
		args := make([]any, len(dedup))
		for i, v := range dedup {
			ph[i] = "?"
			args[i] = v
		}
		return fmt.Sprintf(`%s %s (%s)`, colExpr, op, strings.Join(ph, ",")), args
	}
	rawJSON, _ := json.Marshal(dedup)
	return fmt.Sprintf(`%s %s (SELECT value FROM json_each(?))`, colExpr, op), []any{string(rawJSON)}
}

func appendPlaylistVisibilitySQL(alias, viewerUserID string, viewerIsAdmin, publicOnly bool) (string, []any) {
	if viewerIsAdmin {
		return "", nil
	}
	normViewer := guid.Normalize(viewerUserID)
	if normViewer == "" {
		if !publicOnly {
			return "", nil
		}
		clause := fmt.Sprintf(`(
			LOWER(%s.type) != 'playlist'
			OR COALESCE(TRIM(%s.parent_id), '') = ''
			OR EXISTS (
				SELECT 1 FROM server_config sc
				WHERE sc.key = 'item_visibility_' || LOWER(REPLACE(%s.id, '-', ''))
				  AND CASE WHEN json_valid(sc.value_json) = 1 THEN json_extract(sc.value_json, '$.IsPublic') ELSE 0 END = 1
			)
		)`, alias, alias, alias)
		return clause, nil
	}
	clause := fmt.Sprintf(`(
		LOWER(%s.type) != 'playlist'
		OR COALESCE(TRIM(%s.parent_id), '') = ''
		OR LOWER(REPLACE(TRIM(COALESCE(%s.parent_id, '')), '-', '')) = ?
		OR EXISTS (
			SELECT 1 FROM server_config sc
			WHERE sc.key = 'item_visibility_' || LOWER(REPLACE(%s.id, '-', ''))
			  AND CASE WHEN json_valid(sc.value_json) = 1 THEN json_extract(sc.value_json, '$.IsPublic') ELSE 0 END = 1
		)
	)`, alias, alias, alias, alias)
	return clause, []any{normViewer}
}

// CanUserViewPlaylist reports whether the specified user may view rec when rec is a Playlist.
// Non-playlist items return true (other library/policy checks govern them).
func (r *LibraryRepo) CanUserViewPlaylist(ctx context.Context, userID string, isAdmin bool, rec *ItemRecord) bool {
	if rec == nil {
		return false
	}
	if !strings.EqualFold(rec.Type, "Playlist") {
		return true
	}
	if isAdmin {
		return true
	}
	ownerID := guid.Normalize(strings.TrimSpace(rec.ParentID))
	if ownerID == "" {
		return true
	}
	normUser := guid.Normalize(strings.TrimSpace(userID))
	if normUser != "" && strings.EqualFold(ownerID, normUser) {
		return true
	}
	normID := guid.Normalize(rec.ID)
	if normID != "" && r != nil && r.store != nil && r.store.Reader != nil {
		var raw string
		if err := r.store.Reader.QueryRowContext(ctx,
			`SELECT value_json FROM server_config WHERE key = ?`,
			"item_visibility_"+normID,
		).Scan(&raw); err == nil && raw != "" {
			var vis struct {
				IsPublic bool `json:"IsPublic"`
			}
			if json.Unmarshal([]byte(raw), &vis) == nil && vis.IsPublic {
				return true
			}
		}
	}
	return false
}

func sqlIsHDRStreamExpr(streamAlias string) string {
	return fmt.Sprintf(`(UPPER(TRIM(COALESCE(%s.video_range, ''))) != 'SDR' AND (
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%HDR%%' OR
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%HLG%%' OR
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%DOVI%%' OR
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%DOLBY%%' OR
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%PQ%%' OR
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%BT2020%%' OR
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%SMPTEST2084%%' OR
		UPPER(COALESCE(%s.video_range, '')) LIKE '%%ARIB%%'
	))`, streamAlias, streamAlias, streamAlias, streamAlias, streamAlias, streamAlias, streamAlias, streamAlias, streamAlias)
}

func appendVideoRangesSQL(itemAlias string, rawRanges []string) (string, []any) {
	if len(rawRanges) == 0 {
		return "", nil
	}
	const maxVideoRangeClauses = 32
	var orParts []string
	var args []any
	seen := make(map[string]struct{}, min(len(rawRanges), maxVideoRangeClauses))
	for _, raw := range rawRanges {
		if len(orParts) >= maxVideoRangeClauses {
			break
		}
		tk := strings.ToUpper(strings.TrimSpace(raw))
		if tk == "" {
			continue
		}
		switch tk {
		case "DOLBYVISION":
			tk = "DOVI"
		case "HDR10PLUS":
			tk = "HDR10+"
		}
		if _, dup := seen[tk]; dup {
			continue
		}
		seen[tk] = struct{}{}
		switch tk {
		case "SDR":
			orParts = append(orParts, `(COALESCE(TRIM(ms.video_range), '') = '' OR UPPER(TRIM(ms.video_range)) = 'SDR')`)
		case "HDR":
			orParts = append(orParts, sqlIsHDRStreamExpr("ms"))
		case "DOVI":
			orParts = append(orParts, `(UPPER(COALESCE(ms.video_range, '')) LIKE '%DOVI%' OR UPPER(COALESCE(ms.video_range, '')) LIKE '%DOLBY%')`)
		case "HDR10+":
			orParts = append(orParts, `(UPPER(COALESCE(ms.video_range, '')) LIKE '%HDR10+%' OR UPPER(COALESCE(ms.video_range, '')) LIKE '%HDR10PLUS%')`)
		default:
			escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(tk)
			orParts = append(orParts, `(COALESCE(TRIM(ms.video_range), '') != '' AND UPPER(TRIM(ms.video_range)) LIKE ? ESCAPE '\')`)
			args = append(args, "%"+escaped+"%")
		}
	}
	if len(orParts) == 0 {
		return "", nil
	}
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM item_media_streams ms
		WHERE ms.item_id = %s.id AND lower(ms.stream_type) = 'video'
		  AND (%s)
	)`, itemAlias, strings.Join(orParts, " OR ")), args
}

func expandStreamCodecAliases(rawCodecs []string, streamKind string) []string {
	if len(rawCodecs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawCodecs)*2)
	var out []string
	add := func(c string) {
		if c == "" {
			return
		}
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	for _, raw := range rawCodecs {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" {
			continue
		}
		switch streamKind {
		case "video":
			switch c {
			case "h265", "x265", "hevc":
				add("hevc")
				add("h265")
				add("x265")
			case "avc", "x264", "h264":
				add("h264")
				add("avc")
				add("x264")
			default:
				add(c)
			}
		case "audio":
			switch c {
			case "eac3", "ddp":
				add("eac3")
				add("ddp")
			case "ac3", "dd":
				add("ac3")
				add("dd")
			default:
				add(c)
			}
		case "subtitle":
			switch c {
			case "srt", "subrip":
				add("srt")
				add("subrip")
			case "pgs", "pgssub", "hdmv_pgs_subtitle":
				add("pgs")
				add("pgssub")
				add("hdmv_pgs_subtitle")
			case "vtt", "webvtt":
				add("vtt")
				add("webvtt")
			case "vobsub", "dvd_subtitle":
				add("vobsub")
				add("dvd_subtitle")
			default:
				add(c)
			}
		default:
			add(c)
		}
	}
	return out
}

// queryItemsCountCacheKey returns a cache key when f is a simple, cacheable COUNT(*) query
// (no search term, no user-specific played/favorite/resumable filters, no dynamic taxonomies,
// people, ratings, parental policy, or name prefix filters).
func queryItemsCountCacheKey(f ItemFilter) (string, bool) {
	if strings.TrimSpace(f.SearchTerm) != "" ||
		strings.TrimSpace(f.NameStartsWith) != "" ||
		strings.TrimSpace(f.NameStartsWithOrGreater) != "" ||
		strings.TrimSpace(f.NameLessThan) != "" ||
		(!f.PlaylistViewerIsAdmin && (strings.TrimSpace(f.PlaylistViewerUserID) != "" || f.PlaylistPublicOnly || strings.TrimSpace(f.UserID) != "")) ||
		(f.AllowedLibraryIDs != nil && len(f.AllowedLibraryIDs) == 0) ||
		f.GroupItemsIntoCollections ||
		f.MaxParentalRating != nil ||
		len(f.BlockUnratedItems) > 0 ||
		len(f.BlockedTags) > 0 ||
		len(f.AllowedTags) > 0 ||
		f.SeriesID != "" ||
		f.SeasonID != "" ||
		len(f.MediaTypes) > 0 ||
		len(f.MediaOrItemTypes) > 0 ||
		len(f.Containers) > 0 ||
		len(f.IDs) > 0 ||
		len(f.ExcludeItemIDs) > 0 ||
		len(f.Genres) > 0 ||
		len(f.GenreIDs) > 0 ||
		len(f.Studios) > 0 ||
		len(f.StudioIDs) > 0 ||
		len(f.Tags) > 0 ||
		len(f.ExcludeTags) > 0 ||
		len(f.OfficialRatings) > 0 ||
		len(f.VideoCodecs) > 0 ||
		len(f.AudioCodecs) > 0 ||
		len(f.SubtitleCodecs) > 0 ||
		len(f.VideoRanges) > 0 ||
		f.MinCommunityRating != nil ||
		f.MinPremiereDate != nil ||
		f.MinDateLastSaved != nil ||
		f.MinDateCreated != nil ||
		len(f.PersonIDs) > 0 ||
		len(f.Persons) > 0 ||
		len(f.Years) > 0 ||
		f.MinYear > 0 ||
		f.MaxYear > 0 ||
		f.IsFolder != nil ||
		f.IsHD != nil ||
		f.Is4K != nil ||
		f.IsHDR != nil ||
		f.HasSubtitles != nil ||
		f.IsPlayed != nil ||
		f.IsUnplayed != nil ||
		f.IsFavorite != nil ||
		f.IsLiked != nil ||
		f.IsResumable != nil ||
		f.ExcludeHiddenResume {
		return "", false
	}

	var b strings.Builder
	b.WriteString("lib=")
	b.WriteString(guid.Normalize(f.LibraryID))
	b.WriteString("|parent=")
	b.WriteString(guid.Normalize(f.ParentID))
	if f.Recursive {
		b.WriteString("|rec=1")
	} else {
		b.WriteString("|rec=0")
	}
	if len(f.AllowedLibraryIDs) > 0 {
		allowed := make([]string, len(f.AllowedLibraryIDs))
		for i, lid := range f.AllowedLibraryIDs {
			allowed[i] = guid.Normalize(lid)
		}
		sort.Strings(allowed)
		b.WriteString("|allow=")
		b.WriteString(strings.Join(allowed, ","))
	}
	if len(f.IncludeItemTypes) > 0 {
		inc := append([]string(nil), f.IncludeItemTypes...)
		sort.Strings(inc)
		b.WriteString("|inc=")
		b.WriteString(strings.Join(inc, ","))
	}
	if len(f.ExcludeItemTypes) > 0 {
		exc := append([]string(nil), f.ExcludeItemTypes...)
		sort.Strings(exc)
		b.WriteString("|exc=")
		b.WriteString(strings.Join(exc, ","))
	}
	return b.String(), true
}

func hasCollectionGroupingNarrowingFilter(f ItemFilter) bool {
	if f.IsFolder != nil && !*f.IsFolder {
		return true
	}
	for _, exc := range f.ExcludeItemTypes {
		if strings.EqualFold(strings.TrimSpace(exc), "BoxSet") {
			return true
		}
	}
	return strings.TrimSpace(f.SearchTerm) != "" ||
		f.IsFavorite != nil ||
		f.IsPlayed != nil ||
		f.IsUnplayed != nil ||
		f.IsResumable != nil ||
		f.IsLiked != nil ||
		len(f.Genres) > 0 ||
		len(f.GenreIDs) > 0 ||
		len(f.Studios) > 0 ||
		len(f.StudioIDs) > 0 ||
		len(f.Tags) > 0 ||
		len(f.OfficialRatings) > 0 ||
		f.MinCommunityRating != nil ||
		f.MinPremiereDate != nil ||
		f.MinDateLastSaved != nil ||
		f.MinDateCreated != nil ||
		len(f.MediaOrItemTypes) > 0 ||
		len(f.Containers) > 0 ||
		len(f.PersonIDs) > 0 ||
		len(f.Persons) > 0 ||
		len(f.Years) > 0 ||
		f.MinYear > 0 ||
		f.MaxYear > 0 ||
		len(f.VideoCodecs) > 0 ||
		len(f.AudioCodecs) > 0 ||
		len(f.SubtitleCodecs) > 0 ||
		len(f.VideoRanges) > 0 ||
		f.IsHD != nil ||
		f.Is4K != nil ||
		f.IsHDR != nil ||
		f.HasSubtitles != nil ||
		strings.TrimSpace(f.SeriesID) != "" ||
		strings.TrimSpace(f.SeasonID) != "" ||
		len(f.IDs) > 0
}

func (r *LibraryRepo) buildItemQuerySQL(ctx context.Context, f ItemFilter) (fromClause, whereClause string, args []any, ftsActive bool, userID string, pFilter parentalPolicy) {
	var (
		joins []string
		where []string
	)

	groupIntoCollections := f.GroupItemsIntoCollections && !hasCollectionGroupingNarrowingFilter(f)

	// Exclude local extras (trailers, special features, theme songs/videos) from normal library/poster-wall queries.
	where = append(where, `i.extra_type = ''`)

	userID = guid.Normalize(f.UserID)
	if userID != "" {
		joins = append(joins, `LEFT JOIN user_item_data u ON u.item_id = i.id AND u.user_id = ?`)
		args = append(args, userID)
	}

	plViewerID := f.PlaylistViewerUserID
	plViewerIsAdmin := f.PlaylistViewerIsAdmin
	if !plViewerIsAdmin && guid.Normalize(plViewerID) == "" && !f.PlaylistPublicOnly && userID != "" {
		var isAdmin int
		var polRaw string
		err := r.store.Reader.QueryRowContext(ctx,
			`SELECT is_admin, COALESCE(policy_json, '{}') FROM users WHERE id = ? OR id = ? LIMIT 1`,
			userID, strings.TrimSpace(f.UserID),
		).Scan(&isAdmin, &polRaw)
		if err == nil {
			var p dto.UserPolicy
			_ = json.Unmarshal([]byte(polRaw), &p)
			if isAdmin == 1 || p.IsAdministrator {
				plViewerIsAdmin = true
			} else {
				plViewerID = userID
			}
		} else if errors.Is(err, sql.ErrNoRows) {
			plViewerID = userID
		}
	}
	if plClause, plArgs := appendPlaylistVisibilitySQL("i", plViewerID, plViewerIsAdmin, f.PlaylistPublicOnly); plClause != "" {
		where = append(where, plClause)
		args = append(args, plArgs...)
	}

	ftsActive = false
	if ftsExpr := BuildFTSQuery(f.SearchTerm); ftsExpr != "" {
		ftsActive = true
		joins = append(joins, `INNER JOIN item_search_fts fts ON fts.item_id = i.id`)
		where = append(where, `item_search_fts MATCH ?`)
		args = append(args, ftsExpr)
	}
	if prefix := strings.TrimSpace(f.NameStartsWith); prefix != "" {
		key := PinyinSortKey(prefix)
		if key == "" {
			key = strings.ToLower(prefix)
		}
		if upper, ok := prefixUpperBound(key); ok {
			where = append(where, `i.sort_key >= ? AND i.sort_key < ?`)
			args = append(args, key, upper)
		} else {
			where = append(where, `i.sort_key >= ?`)
			args = append(args, key)
		}
	}
	if gte := strings.TrimSpace(f.NameStartsWithOrGreater); gte != "" {
		key := PinyinSortKey(gte)
		if key == "" {
			key = strings.ToLower(gte)
		}
		where = append(where, `i.sort_key >= ?`)
		args = append(args, key)
	}
	if lt := strings.TrimSpace(f.NameLessThan); lt != "" {
		key := PinyinSortKey(lt)
		if key == "" {
			key = strings.ToLower(lt)
		}
		where = append(where, `i.sort_key < ?`)
		args = append(args, key)
	}

	pFilter = policyFromFilter(f)
	if f.LibraryID != "" {
		lid := guid.Normalize(f.LibraryID)
		if groupIntoCollections {
			childConds := []string{
				"ic_lib.container_id = i.id",
				"ch_lib.extra_type = ''",
				"ch_lib.library_id = ?",
			}
			childArgs := []any{lid}
			if f.AllowedLibraryIDs != nil && len(f.AllowedLibraryIDs) == 0 {
				childConds = append(childConds, "1=0")
			} else if len(f.AllowedLibraryIDs) > 0 {
				if alClause, alArgs := appendSafeIDSetSQL("ch_lib.library_id", f.AllowedLibraryIDs, false); alClause != "" {
					childConds = append(childConds, alClause)
					childArgs = append(childArgs, alArgs...)
				}
			}
			if pClauses, pArgs := appendParentalPolicySQL("ch_lib", pFilter); len(pClauses) > 0 {
				childConds = append(childConds, pClauses...)
				childArgs = append(childArgs, pArgs...)
			}
			where = append(where, `(i.library_id = ? OR (LOWER(i.type) = 'boxset' AND i.library_id = 'collections' AND EXISTS (
				SELECT 1 FROM item_collections ic_lib
				JOIN items ch_lib ON ch_lib.id = ic_lib.item_id
				WHERE `+strings.Join(childConds, " AND ")+`
			)))`)
			args = append(args, lid)
			args = append(args, childArgs...)
		} else {
			where = append(where, `i.library_id = ?`)
			args = append(args, lid)
		}
	}
	if lpClauses, lpArgs := buildLibraryAndPolicyWhere("i", f.AllowedLibraryIDs, pFilter); len(lpClauses) > 0 {
		where = append(where, lpClauses...)
		args = append(args, lpArgs...)
	}
	if f.SeriesID != "" {
		where = append(where, `i.series_id = ?`)
		args = append(args, guid.Normalize(f.SeriesID))
	}
	if f.SeasonID != "" {
		where = append(where, `i.season_id = ?`)
		args = append(args, guid.Normalize(f.SeasonID))
	}
	if f.ParentID != "" {
		pid := guid.Normalize(f.ParentID)
		if groupIntoCollections {
			childConds := []string{
				"ic_p.container_id = i.id",
				"ch_p.extra_type = ''",
			}
			var childArgs []any
			if f.AllowedLibraryIDs != nil && len(f.AllowedLibraryIDs) == 0 {
				childConds = append(childConds, "1=0")
			} else if len(f.AllowedLibraryIDs) > 0 {
				if alClause, alArgs := appendSafeIDSetSQL("ch_p.library_id", f.AllowedLibraryIDs, false); alClause != "" {
					childConds = append(childConds, alClause)
					childArgs = append(childArgs, alArgs...)
				}
			}
			if pClauses, pArgs := appendParentalPolicySQL("ch_p", pFilter); len(pClauses) > 0 {
				childConds = append(childConds, pClauses...)
				childArgs = append(childArgs, pArgs...)
			}
			if f.Recursive {
				childConds = append(childConds, `(ch_p.library_id = ? OR ch_p.parent_id = ? OR EXISTS (
					SELECT 1 FROM item_ancestors anc_p WHERE anc_p.descendant_id = ch_p.id AND anc_p.ancestor_id = ? AND anc_p.depth > 0
				))`)
				childArgs = append(childArgs, pid, pid, pid)
				where = append(where, `(
					EXISTS (SELECT 1 FROM item_ancestors anc WHERE anc.descendant_id = i.id AND anc.ancestor_id = ? AND anc.depth > 0)
					OR (LOWER(i.type) = 'boxset' AND i.library_id = 'collections' AND EXISTS (
						SELECT 1 FROM item_collections ic_p
						JOIN items ch_p ON ch_p.id = ic_p.item_id
						WHERE `+strings.Join(childConds, " AND ")+`
					))
				)`)
				args = append(args, pid)
				args = append(args, childArgs...)
			} else {
				childConds = append(childConds, `(ch_p.parent_id = ? OR ch_p.library_id = ?)`)
				childArgs = append(childArgs, pid, pid)
				where = append(where, `(
					i.parent_id = ?
					OR (LOWER(i.type) = 'boxset' AND i.library_id = 'collections' AND EXISTS (
						SELECT 1 FROM item_collections ic_p
						JOIN items ch_p ON ch_p.id = ic_p.item_id
						WHERE `+strings.Join(childConds, " AND ")+`
					))
				)`)
				args = append(args, pid)
				args = append(args, childArgs...)
			}
		} else if f.Recursive {
			joins = append(joins, `INNER JOIN item_ancestors anc ON anc.descendant_id = i.id`)
			where = append(where, `anc.ancestor_id = ? AND anc.depth > 0`)
			args = append(args, pid)
		} else {
			where = append(where, `i.parent_id = ?`)
			args = append(args, pid)
		}
	}

	includeTypes := f.IncludeItemTypes
	if groupIntoCollections && len(includeTypes) > 0 {
		hasBoxSet := false
		for _, t := range includeTypes {
			if strings.EqualFold(strings.TrimSpace(t), "BoxSet") {
				hasBoxSet = true
				break
			}
		}
		if !hasBoxSet {
			includeTypes = append(append([]string(nil), includeTypes...), "BoxSet")
		}
	}

	if incClause, incArgs := appendSafeStringSetSQL("i.type", includeTypes, false, false); incClause != "" {
		where = append(where, incClause)
		args = append(args, incArgs...)
	}
	if excClause, excArgs := appendSafeStringSetSQL("i.type", f.ExcludeItemTypes, true, false); excClause != "" {
		where = append(where, excClause)
		args = append(args, excArgs...)
	}
	if groupIntoCollections {
		boxSelfPolicy := parentalPolicy{
			MaxParentalRating: pFilter.MaxParentalRating,
			BlockedTags:       pFilter.BlockedTags,
		}
		for _, u := range normalizeBlockedTags(pFilter.BlockUnratedItems) {
			if u == "boxset" {
				boxSelfPolicy.BlockUnratedItems = []string{"boxset"}
				break
			}
		}
		bsSelfConds, bsSelfArgs := appendParentalPolicySQL("bs_grp", boxSelfPolicy)
		bsSelfSQL := ""
		if len(bsSelfConds) > 0 {
			bsSelfSQL = " AND " + strings.Join(bsSelfConds, " AND ")
		}
		where = append(where, `(LOWER(i.type) = 'boxset' OR NOT EXISTS (
			SELECT 1 FROM item_collections ic_grp
			JOIN items bs_grp ON bs_grp.id = ic_grp.container_id
			WHERE ic_grp.item_id = i.id
			  AND LOWER(bs_grp.type) = 'boxset'
			  AND bs_grp.extra_type = ''`+bsSelfSQL+`
		))`)
		args = append(args, bsSelfArgs...)

		// Ensure BoxSets returned via GroupItemsIntoCollections contain >= 1 visible child (matching original IncludeItemTypes if specified).
		visChildConds := []string{"ic_gvis.container_id = i.id", "ch_gvis.extra_type = ''"}
		var visChildArgs []any
		if f.AllowedLibraryIDs != nil && len(f.AllowedLibraryIDs) == 0 {
			visChildConds = append(visChildConds, "1=0")
		} else if alClause, alArgs := appendSafeIDSetSQL("ch_gvis.library_id", f.AllowedLibraryIDs, false); alClause != "" {
			visChildConds = append(visChildConds, alClause)
			visChildArgs = append(visChildArgs, alArgs...)
		}
		if len(f.IncludeItemTypes) > 0 {
			hasNonBoxSet := false
			var origTypes []string
			for _, t := range f.IncludeItemTypes {
				if !strings.EqualFold(strings.TrimSpace(t), "BoxSet") {
					hasNonBoxSet = true
					origTypes = append(origTypes, t)
				}
			}
			if hasNonBoxSet {
				if tClause, tArgs := appendSafeStringSetSQL("ch_gvis.type", origTypes, false, false); tClause != "" {
					visChildConds = append(visChildConds, tClause)
					visChildArgs = append(visChildArgs, tArgs...)
				}
			}
		}
		if pClauses, pArgs := appendParentalPolicySQL("ch_gvis", pFilter); len(pClauses) > 0 {
			visChildConds = append(visChildConds, pClauses...)
			visChildArgs = append(visChildArgs, pArgs...)
		}
		where = append(where, `(LOWER(i.type) != 'boxset' OR EXISTS (
			SELECT 1 FROM item_collections ic_gvis
			JOIN items ch_gvis ON ch_gvis.id = ic_gvis.item_id
			WHERE `+strings.Join(visChildConds, " AND ")+`
		))`)
		args = append(args, visChildArgs...)
	}

	if f.IsFolder != nil {
		if *f.IsFolder {
			where = append(where, `i.is_folder = 1`)
		} else {
			where = append(where, `i.is_folder = 0`)
		}
	}
	if normMediaTypes := normalizeBlockedTags(f.MediaTypes); len(normMediaTypes) > 0 {
		if mtClause, mtArgs := appendSafeStringSetSQL(`lower(trim(COALESCE(i.media_type, '')))`, normMediaTypes, false, false); mtClause != "" {
			where = append(where, mtClause)
			args = append(args, mtArgs...)
		}
	}
	if normMixed := normalizeBlockedTags(f.MediaOrItemTypes); len(normMixed) > 0 {
		mtClause, mtArgs := appendSafeStringSetSQL(`lower(trim(COALESCE(i.media_type, '')))`, normMixed, false, false)
		tpClause, tpArgs := appendSafeStringSetSQL(`lower(trim(COALESCE(i.type, '')))`, normMixed, false, false)
		if mtClause != "" && tpClause != "" {
			where = append(where, fmt.Sprintf(`(%s OR %s)`, mtClause, tpClause))
			args = append(args, mtArgs...)
			args = append(args, tpArgs...)
		}
	}
	if len(f.Containers) > 0 {
		var normContainers []string
		seenC := make(map[string]struct{}, len(f.Containers))
		for _, raw := range f.Containers {
			c := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), ".")
			if c != "" {
				if _, dup := seenC[c]; !dup {
					seenC[c] = struct{}{}
					normContainers = append(normContainers, c)
				}
			}
		}
		if len(normContainers) > 0 {
			itemCClause, itemCArgs := appendSafeStringSetSQL(`lower(trim(trim(COALESCE(i.container, '')), '.'))`, normContainers, false, false)
			msCClause, msCArgs := appendSafeStringSetSQL(`lower(trim(trim(COALESCE(ms_cnt.container, '')), '.'))`, normContainers, false, false)
			where = append(where, fmt.Sprintf(`(
				%s
				OR EXISTS (
					SELECT 1 FROM item_media_sources ms_cnt
					WHERE ms_cnt.item_id = i.id AND %s
				)
			)`, itemCClause, msCClause))
			args = append(args, itemCArgs...)
			args = append(args, msCArgs...)
		}
	}

	if idClause, idArgs := appendSafeIDSetSQL("i.id", f.IDs, false); idClause != "" {
		where = append(where, idClause)
		args = append(args, idArgs...)
	}
	if exClause, exArgs := appendSafeIDSetSQL("i.id", f.ExcludeItemIDs, true); exClause != "" {
		where = append(where, exClause)
		args = append(args, exArgs...)
	}
	if yrClause, yrArgs := appendSafeIntSetSQL("i.production_year", f.Years, false); yrClause != "" {
		where = append(where, yrClause)
		args = append(args, yrArgs...)
	}
	if f.MinYear > 0 {
		where = append(where, `i.production_year IS NOT NULL AND i.production_year >= ?`)
		args = append(args, f.MinYear)
	}
	if f.MaxYear > 0 {
		where = append(where, `i.production_year IS NOT NULL AND i.production_year <= ?`)
		args = append(args, f.MaxYear)
	}
	if len(f.OfficialRatings) > 0 {
		normRatings := make([]string, 0, len(f.OfficialRatings))
		for _, or := range f.OfficialRatings {
			if trimmed := strings.ToUpper(strings.TrimSpace(or)); trimmed != "" {
				normRatings = append(normRatings, trimmed)
			}
		}
		if orClause, orArgs := appendSafeStringSetSQL(`upper(trim(COALESCE(i.official_rating, '')))`, normRatings, false, false); orClause != "" {
			where = append(where, orClause)
			args = append(args, orArgs...)
		}
	}
	if f.MinCommunityRating != nil {
		where = append(where, `i.community_rating IS NOT NULL AND i.community_rating >= ?`)
		args = append(args, *f.MinCommunityRating)
	}
	if f.MinPremiereDate != nil {
		where = append(where, `i.premiere_date IS NOT NULL AND i.premiere_date >= ?`)
		args = append(args, *f.MinPremiereDate)
	}
	if f.MinDateLastSaved != nil {
		where = append(where, `i.date_modified >= ?`)
		args = append(args, *f.MinDateLastSaved)
	}
	if f.MinDateCreated != nil {
		where = append(where, `i.date_created >= ?`)
		args = append(args, *f.MinDateCreated)
	}

	if gClause, gArgs := appendSafeStringSetSQL("tx.name", f.Genres, false, false); gClause != "" {
		where = append(where, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies tx ON tx.id = it.taxonomy_id
			WHERE it.item_id = i.id AND tx.kind = 'genre' AND %s
		)`, gClause))
		args = append(args, gArgs...)
	}
	if gidClause, gidArgs := appendSafeIDSetSQL("tx.id", f.GenreIDs, false); gidClause != "" {
		where = append(where, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies tx ON tx.id = it.taxonomy_id
			WHERE it.item_id = i.id AND tx.kind = 'genre' AND %s
		)`, gidClause))
		args = append(args, gidArgs...)
	}
	if sClause, sArgs := appendSafeStringSetSQL("tx.name", f.Studios, false, false); sClause != "" {
		where = append(where, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies tx ON tx.id = it.taxonomy_id
			WHERE it.item_id = i.id AND tx.kind = 'studio' AND %s
		)`, sClause))
		args = append(args, sArgs...)
	}
	if sidClause, sidArgs := appendSafeIDSetSQL("tx.id", f.StudioIDs, false); sidClause != "" {
		where = append(where, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies tx ON tx.id = it.taxonomy_id
			WHERE it.item_id = i.id AND tx.kind = 'studio' AND %s
		)`, sidClause))
		args = append(args, sidArgs...)
	}
	if f.IsHD != nil {
		if *f.IsHD {
			where = append(where, `EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
				  AND (COALESCE(ms.height, 0) >= 720 OR COALESCE(ms.width, 0) >= 1280)
			)`)
		} else {
			where = append(where, `NOT EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
				  AND (COALESCE(ms.height, 0) >= 720 OR COALESCE(ms.width, 0) >= 1280)
			)`)
		}
	}
	if f.Is4K != nil {
		if *f.Is4K {
			where = append(where, `EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
				  AND (COALESCE(ms.width, 0) >= 3800 OR COALESCE(ms.height, 0) >= 2100)
			)`)
		} else {
			where = append(where, `NOT EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
				  AND (COALESCE(ms.width, 0) >= 3800 OR COALESCE(ms.height, 0) >= 2100)
			)`)
		}
	}
	if f.IsHDR != nil {
		hdrExpr := sqlIsHDRStreamExpr("ms")
		if *f.IsHDR {
			where = append(where, `EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
				  AND `+hdrExpr+`
			)`)
		} else {
			where = append(where, `EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
			) AND NOT EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
				  AND `+hdrExpr+`
			)`)
		}
	}
	if normCodecs := expandStreamCodecAliases(f.VideoCodecs, "video"); len(normCodecs) > 0 {
		if vcClause, vcArgs := appendSafeStringSetSQL(`lower(trim(COALESCE(ms.codec, '')))`, normCodecs, false, false); vcClause != "" {
			where = append(where, fmt.Sprintf(`EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'video'
				  AND %s
			)`, vcClause))
			args = append(args, vcArgs...)
		}
	}
	if normAudio := expandStreamCodecAliases(f.AudioCodecs, "audio"); len(normAudio) > 0 {
		if acClause, acArgs := appendSafeStringSetSQL(`lower(trim(COALESCE(ms.codec, '')))`, normAudio, false, false); acClause != "" {
			where = append(where, fmt.Sprintf(`EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'audio'
				  AND %s
			)`, acClause))
			args = append(args, acArgs...)
		}
	}
	if normSubs := expandStreamCodecAliases(f.SubtitleCodecs, "subtitle"); len(normSubs) > 0 {
		if scClause, scArgs := appendSafeStringSetSQL(`lower(trim(COALESCE(ms.codec, '')))`, normSubs, false, false); scClause != "" {
			where = append(where, fmt.Sprintf(`EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'subtitle'
				  AND %s
			)`, scClause))
			args = append(args, scArgs...)
		}
	}
	if vrClause, vrArgs := appendVideoRangesSQL("i", f.VideoRanges); vrClause != "" {
		where = append(where, vrClause)
		args = append(args, vrArgs...)
	}
	if f.HasSubtitles != nil {
		if *f.HasSubtitles {
			where = append(where, `EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'subtitle'
			)`)
		} else {
			where = append(where, `NOT EXISTS (
				SELECT 1 FROM item_media_streams ms
				WHERE ms.item_id = i.id AND lower(ms.stream_type) = 'subtitle'
			)`)
		}
	}
	if tClause, tArgs := appendSafeStringSetSQL("tx.name", f.Tags, false, true); tClause != "" {
		where = append(where, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM item_taxonomies it
			JOIN taxonomies tx ON tx.id = it.taxonomy_id
			WHERE it.item_id = i.id AND lower(tx.kind) = 'tag' AND %s
		)`, tClause))
		args = append(args, tArgs...)
	}
	if normExTags := normalizeBlockedTags(f.ExcludeTags); len(normExTags) > 0 {
		if etClause, etArgs := appendSafeStringSetSQL("lower(tx.name)", normExTags, false, false); etClause != "" {
			where = append(where, fmt.Sprintf(`NOT EXISTS (
				SELECT 1 FROM item_taxonomies it
				JOIN taxonomies tx ON tx.id = it.taxonomy_id
				WHERE it.item_id IN (i.id, COALESCE(i.series_id, ''))
				  AND lower(tx.kind) = 'tag'
				  AND %s
			)`, etClause))
			args = append(args, etArgs...)
		}
	}
	if pidClause, pidArgs := appendSafeIDSetSQL("ip.person_id", f.PersonIDs, false); pidClause != "" {
		where = append(where, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM item_people ip WHERE ip.item_id = i.id AND %s
		)`, pidClause))
		args = append(args, pidArgs...)
	}
	if pnClause, pnArgs := appendSafeStringSetSQL("p.name", f.Persons, false, false); pnClause != "" {
		where = append(where, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM item_people ip
			JOIN people p ON p.id = ip.person_id
			WHERE ip.item_id = i.id AND %s
		)`, pnClause))
		args = append(args, pnArgs...)
	}

	if userID != "" {
		if f.IsPlayed != nil {
			if *f.IsPlayed {
				where = append(where, `COALESCE(u.played, 0) = 1`)
			} else {
				where = append(where, `COALESCE(u.played, 0) = 0`)
			}
		}
		if f.IsUnplayed != nil {
			if *f.IsUnplayed {
				where = append(where, `COALESCE(u.played, 0) = 0`)
			} else {
				where = append(where, `COALESCE(u.played, 0) = 1`)
			}
		}
		if f.IsFavorite != nil {
			if *f.IsFavorite {
				where = append(where, `COALESCE(u.is_favorite, 0) = 1`)
			} else {
				where = append(where, `COALESCE(u.is_favorite, 0) = 0`)
			}
		}
		if f.IsLiked != nil {
			if *f.IsLiked {
				where = append(where, `u.likes = 1`)
			} else {
				where = append(where, `u.likes = 0`)
			}
		}
		if f.IsResumable != nil {
			if *f.IsResumable {
				where = append(where, `COALESCE(u.playback_position_ticks, 0) > 0`)
			} else {
				where = append(where, `COALESCE(u.playback_position_ticks, 0) = 0`)
			}
		}
		if f.ExcludeHiddenResume {
			where = append(where, `NOT EXISTS (SELECT 1 FROM server_config sc WHERE sc.key = 'user_hide_resume:' || ? || ':' || i.id)`)
			args = append(args, userID)
		}
	} else if (f.IsPlayed != nil && *f.IsPlayed) ||
		(f.IsFavorite != nil && *f.IsFavorite) ||
		(f.IsResumable != nil && *f.IsResumable) ||
		f.IsLiked != nil {
		where = append(where, `1 = 0`)
	}

	fromClause = `FROM items i`
	if len(joins) > 0 {
		fromClause += " " + strings.Join(joins, " ")
	}
	if len(where) > 0 {
		whereClause = " WHERE " + strings.Join(where, " AND ")
	}
	return fromClause, whereClause, args, ftsActive, userID, pFilter
}

func (r *LibraryRepo) countItemsFromBuiltQuery(ctx context.Context, f ItemFilter, fromClause, whereClause string, args []any) (int, error) {
	cacheKey, cacheable := queryItemsCountCacheKey(f)
	var epoch uint64
	if cacheable {
		r.countMu.RLock()
		epoch = r.countEpoch
		if v, ok := r.countCache[cacheKey]; ok {
			r.countMu.RUnlock()
			return v, nil
		}
		r.countMu.RUnlock()
	}
	var total int
	countSQL := `SELECT COUNT(*) ` + fromClause + whereClause
	if err := r.store.Reader.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count items: %w", err)
	}
	if cacheable {
		r.countMu.Lock()
		if r.countEpoch == epoch {
			if r.countCache == nil {
				r.countCache = make(map[string]int)
			}
			if _, exists := r.countCache[cacheKey]; !exists && len(r.countCache) >= maxCountCacheEntries {
				r.countCache = make(map[string]int)
			}
			r.countCache[cacheKey] = total
		}
		r.countMu.Unlock()
	}
	return total, nil
}

// CountItems returns the exact number of items matching f using a lightweight SQL COUNT(*) query without hydrating rows.
func (r *LibraryRepo) CountItems(ctx context.Context, f ItemFilter) (int, error) {
	fromClause, whereClause, args, _, _, _ := r.buildItemQuerySQL(ctx, f)
	return r.countItemsFromBuiltQuery(ctx, f, fromClause, whereClause, args)
}

func (r *LibraryRepo) QueryItems(ctx context.Context, f ItemFilter) ([]dto.BaseItemDto, int, error) {
	fromClause, whereClause, args, ftsActive, userID, pFilter := r.buildItemQuerySQL(ctx, f)

	total := 0
	countEnabled := f.EnableTotalRecordCount == nil || *f.EnableTotalRecordCount
	if countEnabled {
		var err error
		total, err = r.countItemsFromBuiltQuery(ctx, f, fromClause, whereClause, args)
		if err != nil {
			return nil, 0, err
		}
	}

	orderClause := buildOrderBy(f.SortBy, f.SortOrder, ftsActive, userID != "")

	selectCols := `
		i.id, i.library_id, i.parent_id, i.series_id, i.season_id,
		i.type, i.media_type, i.is_folder, i.is_strm,
		i.name, i.original_title, i.sort_name,
		i.index_number, i.parent_index_number, i.production_year,
		i.premiere_date, i.end_date, i.community_rating, i.critic_rating, i.official_rating,
		i.runtime_ticks, i.container, i.path, i.file_size, i.file_mtime,
		i.etag, i.extra_json, i.date_created, i.date_modified`
	if userID != "" {
		selectCols += `, COALESCE(u.played, 0), COALESCE(u.play_count, 0), COALESCE(u.playback_position_ticks, 0), COALESCE(u.is_favorite, 0), u.likes, u.last_played_date`
	}

	querySQL := `SELECT ` + selectCols + ` ` + fromClause + whereClause + ` ` + orderClause
	queryArgs := append([]any(nil), args...)
	if f.Limit > 0 {
		querySQL += ` LIMIT ? OFFSET ?`
		queryArgs = append(queryArgs, f.Limit, max(0, f.StartIndex))
	} else if f.StartIndex > 0 {
		querySQL += ` LIMIT -1 OFFSET ?`
		queryArgs = append(queryArgs, f.StartIndex)
	}

	rows, err := r.store.Reader.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query items: %w", err)
	}
	defer rows.Close()

	var recs []ItemRecord
	var userDataList []*dto.UserItemDataDto
	for rows.Next() {
		rec, ud, err := scanItemRow(rows, userID != "")
		if err != nil {
			return nil, 0, err
		}
		recs = append(recs, rec)
		userDataList = append(userDataList, ud)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if !countEnabled {
		total = len(recs)
	}
	dtos, err := r.hydrateDTOsWithPolicy(ctx, recs, userDataList, f.ServerID, userID, f.Fields, false, pFilter, f.AllowedLibraryIDs)
	if err != nil {
		return nil, 0, err
	}
	return dtos, total, nil
}

func (r *LibraryRepo) GetItemByID(ctx context.Context, serverID, userID, itemID string) (*dto.BaseItemDto, error) {
	itemID = guid.Normalize(itemID)
	userID = guid.Normalize(userID)

	var (
		querySQL string
		args     []any
	)
	if userID != "" {
		querySQL = `
			SELECT i.id, i.library_id, i.parent_id, i.series_id, i.season_id,
			       i.type, i.media_type, i.is_folder, i.is_strm,
			       i.name, i.original_title, i.sort_name,
			       i.index_number, i.parent_index_number, i.production_year,
			       i.premiere_date, i.end_date, i.community_rating, i.critic_rating, i.official_rating,
			       i.runtime_ticks, i.container, i.path, i.file_size, i.file_mtime,
			       i.etag, i.extra_json, i.date_created, i.date_modified,
			       COALESCE(u.played, 0), COALESCE(u.play_count, 0), COALESCE(u.playback_position_ticks, 0), COALESCE(u.is_favorite, 0), u.likes, u.last_played_date
			FROM items i
			LEFT JOIN user_item_data u ON u.item_id = i.id AND u.user_id = ?
			WHERE i.id = ?`
		args = []any{userID, itemID}
	} else {
		querySQL = `
			SELECT i.id, i.library_id, i.parent_id, i.series_id, i.season_id,
			       i.type, i.media_type, i.is_folder, i.is_strm,
			       i.name, i.original_title, i.sort_name,
			       i.index_number, i.parent_index_number, i.production_year,
			       i.premiere_date, i.end_date, i.community_rating, i.critic_rating, i.official_rating,
			       i.runtime_ticks, i.container, i.path, i.file_size, i.file_mtime,
			       i.etag, i.extra_json, i.date_created, i.date_modified
			FROM items i
			WHERE i.id = ?`
		args = []any{itemID}
	}

	rows, err := r.store.Reader.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	if !rows.Next() {
		return nil, ErrNotFound
	}
	rec, ud, err := scanItemRow(rows, userID != "")
	if err != nil {
		return nil, err
	}
	var userPol parentalPolicy
	var allowedLibs []string
	if userID != "" {
		userPol, allowedLibs, _ = r.loadRestrictedUserPolicy(ctx, userID)
	}
	dtos, err := r.hydrateDTOsWithPolicy(ctx, []ItemRecord{rec}, []*dto.UserItemDataDto{ud}, serverID, userID, nil, true, userPol, allowedLibs)
	if err != nil {
		return nil, err
	}
	return &dtos[0], nil
}

// GetItemRecordByID returns the raw ItemRecord for internal services (playback/scanner).
func (r *LibraryRepo) GetItemRecordByID(ctx context.Context, itemID string) (*ItemRecord, error) {
	itemID = guid.Normalize(itemID)
	row := r.store.Reader.QueryRowContext(ctx,
		`SELECT id, library_id, parent_id, series_id, season_id, type, media_type, is_folder, is_strm,
		        name, original_title, sort_name, index_number, parent_index_number, production_year,
		        premiere_date, end_date, community_rating, critic_rating, official_rating,
		        runtime_ticks, container, path, file_size, file_mtime, etag, extra_json, date_created, date_modified
		 FROM items WHERE id = ?`, itemID)
	rec, err := scanItemRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return rec, err
}

func (r *LibraryRepo) syntheticUserPolicyForLegacyCall(ctx context.Context, userID string, allowedLibraryIDs []string, maxParentalRating *int, blockedTags []string) (dto.UserPolicy, []string) {
	pol := dto.UserPolicy{
		EnableAllFolders:   allowedLibraryIDs == nil,
		EnabledFolders:     allowedLibraryIDs,
		EnableLiveTvAccess: true,
		MaxParentalRating:  maxParentalRating,
		BlockedTags:        blockedTags,
	}
	if uid := guid.Normalize(userID); uid != "" {
		if uPol, _, ok := r.loadRestrictedUserPolicy(ctx, uid); ok {
			if len(uPol.BlockUnratedItems) > 0 {
				pol.BlockUnratedItems = uPol.BlockUnratedItems
			}
			if len(uPol.AllowedTags) > 0 {
				pol.AllowedTags = uPol.AllowedTags
			}
		}
	}
	return pol, allowedLibraryIDs
}

func (r *LibraryRepo) GetLatestItems(ctx context.Context, serverID, userID, parentID string, includeTypes []string, limit int, fields []string) ([]dto.BaseItemDto, error) {
	return r.GetLatestItemsWithPolicy(ctx, serverID, userID, parentID, includeTypes, limit, fields, nil, nil, nil)
}

func (r *LibraryRepo) GetLatestItemsWithAllowedLibraries(ctx context.Context, serverID, userID, parentID string, includeTypes []string, limit int, fields []string, allowedLibraryIDs []string) ([]dto.BaseItemDto, error) {
	return r.GetLatestItemsWithPolicy(ctx, serverID, userID, parentID, includeTypes, limit, fields, allowedLibraryIDs, nil, nil)
}

func (r *LibraryRepo) GetLatestItemsWithPolicy(ctx context.Context, serverID, userID, parentID string, includeTypes []string, limit int, fields []string, allowedLibraryIDs []string, maxParentalRating *int, blockedTags []string) ([]dto.BaseItemDto, error) {
	pol, libs := r.syntheticUserPolicyForLegacyCall(ctx, userID, allowedLibraryIDs, maxParentalRating, blockedTags)
	return r.GetLatestItemsWithUserPolicy(ctx, serverID, userID, parentID, includeTypes, limit, fields, libs, pol)
}

func (r *LibraryRepo) GetLatestItemsWithUserPolicy(ctx context.Context, serverID, userID, parentID string, includeTypes []string, limit int, fields []string, allowedLibraryIDs []string, policy dto.UserPolicy) ([]dto.BaseItemDto, error) {
	return r.GetLatestItemsWithOptions(ctx, serverID, userID, parentID, includeTypes, limit, fields, allowedLibraryIDs, policy, false)
}

func (r *LibraryRepo) GetLatestItemsWithOptions(ctx context.Context, serverID, userID, parentID string, includeTypes []string, limit int, fields []string, allowedLibraryIDs []string, policy dto.UserPolicy, hidePlayed bool) ([]dto.BaseItemDto, error) {
	allowedLibraryIDs = r.excludeLiveTvFromAllowedLibraries(ctx, allowedLibraryIDs, policy)
	if allowedLibraryIDs != nil && len(allowedLibraryIDs) == 0 {
		return []dto.BaseItemDto{}, nil
	}
	if limit <= 0 {
		limit = 16
	}
	if len(includeTypes) == 0 {
		includeTypes = []string{"Movie", "Series"}
	}
	pPol := policyFromUserPolicy(policy)
	normViewer := guid.Normalize(userID)
	viewerIsAdmin := policy.IsAdministrator
	if !viewerIsAdmin && normViewer != "" {
		var isAdmin int
		if err := r.store.Reader.QueryRowContext(ctx, `SELECT is_admin FROM users WHERE id = ? OR id = ?`, normViewer, strings.TrimSpace(userID)).Scan(&isAdmin); err == nil && isAdmin == 1 {
			viewerIsAdmin = true
		}
	}
	playlistPublicOnly := !viewerIsAdmin && normViewer == ""
	disableCount := false
	filter := ItemFilter{
		ServerID:               serverID,
		UserID:                 userID,
		PlaylistViewerUserID:   normViewer,
		PlaylistViewerIsAdmin:  viewerIsAdmin,
		PlaylistPublicOnly:     playlistPublicOnly,
		AllowedLibraryIDs:      allowedLibraryIDs,
		MaxParentalRating:      pPol.MaxParentalRating,
		BlockUnratedItems:      pPol.BlockUnratedItems,
		BlockedTags:            pPol.BlockedTags,
		AllowedTags:            pPol.AllowedTags,
		IncludeItemTypes:       includeTypes,
		SortBy:                 []string{"DateCreated"},
		SortOrder:              "Descending",
		Limit:                  limit,
		Fields:                 fields,
		EnableTotalRecordCount: &disableCount,
	}
	if hidePlayed {
		unplayed := true
		filter.IsUnplayed = &unplayed
	}
	if pid := guid.Normalize(parentID); pid != "" {
		var isLib int
		if err := r.store.Reader.QueryRowContext(ctx, `SELECT 1 FROM libraries WHERE id = ? LIMIT 1`, pid).Scan(&isLib); err == nil && isLib == 1 {
			filter.LibraryID = pid
		} else {
			filter.ParentID = pid
			filter.Recursive = true
		}
	}
	items, _, err := r.QueryItems(ctx, filter)
	return items, err
}

func (r *LibraryRepo) GetResumeItems(ctx context.Context, serverID, userID, parentID string, includeTypes []string, startIndex, limit int, fields []string) ([]dto.BaseItemDto, int, error) {
	return r.GetResumeItemsWithPolicy(ctx, serverID, userID, parentID, includeTypes, startIndex, limit, fields, nil, nil, nil)
}

func (r *LibraryRepo) GetResumeItemsWithAllowedLibraries(ctx context.Context, serverID, userID, parentID string, includeTypes []string, startIndex, limit int, fields []string, allowedLibraryIDs []string) ([]dto.BaseItemDto, int, error) {
	return r.GetResumeItemsWithPolicy(ctx, serverID, userID, parentID, includeTypes, startIndex, limit, fields, allowedLibraryIDs, nil, nil)
}

func (r *LibraryRepo) GetResumeItemsWithPolicy(ctx context.Context, serverID, userID, parentID string, includeTypes []string, startIndex, limit int, fields []string, allowedLibraryIDs []string, maxParentalRating *int, blockedTags []string) ([]dto.BaseItemDto, int, error) {
	pol, libs := r.syntheticUserPolicyForLegacyCall(ctx, userID, allowedLibraryIDs, maxParentalRating, blockedTags)
	return r.GetResumeItemsWithUserPolicy(ctx, serverID, userID, parentID, includeTypes, startIndex, limit, fields, libs, pol)
}

func (r *LibraryRepo) GetResumeItemsWithUserPolicy(ctx context.Context, serverID, userID, parentID string, includeTypes []string, startIndex, limit int, fields []string, allowedLibraryIDs []string, policy dto.UserPolicy) ([]dto.BaseItemDto, int, error) {
	allowedLibraryIDs = r.excludeLiveTvFromAllowedLibraries(ctx, allowedLibraryIDs, policy)
	if limit <= 0 {
		limit = 20
	}
	pPol := policyFromUserPolicy(policy)
	normViewer := guid.Normalize(userID)
	viewerIsAdmin := policy.IsAdministrator
	if !viewerIsAdmin && normViewer != "" {
		var isAdmin int
		if err := r.store.Reader.QueryRowContext(ctx, `SELECT is_admin FROM users WHERE id = ? OR id = ?`, normViewer, strings.TrimSpace(userID)).Scan(&isAdmin); err == nil && isAdmin == 1 {
			viewerIsAdmin = true
		}
	}
	playlistPublicOnly := !viewerIsAdmin && normViewer == ""
	isResumable := true
	return r.QueryItems(ctx, ItemFilter{
		ServerID:              serverID,
		UserID:                userID,
		PlaylistViewerUserID:  normViewer,
		PlaylistViewerIsAdmin: viewerIsAdmin,
		PlaylistPublicOnly:    playlistPublicOnly,
		ParentID:              parentID,
		AllowedLibraryIDs:     allowedLibraryIDs,
		MaxParentalRating:     pPol.MaxParentalRating,
		BlockUnratedItems:     pPol.BlockUnratedItems,
		BlockedTags:           pPol.BlockedTags,
		AllowedTags:           pPol.AllowedTags,
		Recursive:             parentID != "",
		IncludeItemTypes:      includeTypes,
		IsResumable:           &isResumable,
		ExcludeHiddenResume:   true,
		SortBy:                []string{"DatePlayed"},
		SortOrder:             "Descending",
		StartIndex:            startIndex,
		Limit:                 limit,
		Fields:                fields,
	})
}

func (r *LibraryRepo) GetNextUpEpisodes(ctx context.Context, serverID, userID, seriesID string, limit int, fields []string) ([]dto.BaseItemDto, int, error) {
	return r.GetNextUpEpisodesWithPolicy(ctx, serverID, userID, seriesID, limit, fields, nil, nil, nil)
}

func (r *LibraryRepo) GetNextUpEpisodesWithAllowedLibraries(ctx context.Context, serverID, userID, seriesID string, limit int, fields []string, allowedLibraryIDs []string) ([]dto.BaseItemDto, int, error) {
	return r.GetNextUpEpisodesWithPolicy(ctx, serverID, userID, seriesID, limit, fields, allowedLibraryIDs, nil, nil)
}

func (r *LibraryRepo) GetNextUpEpisodesWithPolicy(ctx context.Context, serverID, userID, seriesID string, limit int, fields []string, allowedLibraryIDs []string, maxParentalRating *int, blockedTags []string) ([]dto.BaseItemDto, int, error) {
	pol, libs := r.syntheticUserPolicyForLegacyCall(ctx, userID, allowedLibraryIDs, maxParentalRating, blockedTags)
	return r.GetNextUpEpisodesWithUserPolicy(ctx, serverID, userID, seriesID, limit, fields, libs, pol)
}

func (r *LibraryRepo) GetNextUpEpisodesWithUserPolicy(ctx context.Context, serverID, userID, seriesID string, limit int, fields []string, allowedLibraryIDs []string, policy dto.UserPolicy) ([]dto.BaseItemDto, int, error) {
	allowedLibraryIDs = r.excludeLiveTvFromAllowedLibraries(ctx, allowedLibraryIDs, policy)
	if allowedLibraryIDs != nil && len(allowedLibraryIDs) == 0 {
		return []dto.BaseItemDto{}, 0, nil
	}
	if limit <= 0 {
		limit = 20
	}
	userID = guid.Normalize(userID)
	seriesID = guid.Normalize(seriesID)

	// Deduplicate per series BEFORE applying LIMIT, picking the earliest unplayed episode
	// per series and prioritizing series the user has already started watching.
	args := []any{userID, userID}
	var extraCond strings.Builder
	if seriesID != "" {
		extraCond.WriteString(" AND i.series_id = ?")
		args = append(args, seriesID)
	}
	if len(allowedLibraryIDs) > 0 {
		ph := make([]string, len(allowedLibraryIDs))
		for idx, lid := range allowedLibraryIDs {
			ph[idx] = "?"
			args = append(args, guid.Normalize(lid))
		}
		extraCond.WriteString(" AND i.library_id IN (" + strings.Join(ph, ",") + ")")
	}
	pPolicy := policyFromUserPolicy(policy)
	if pClauses, pArgs := appendParentalPolicySQL("i", pPolicy); len(pClauses) > 0 {
		for _, cl := range pClauses {
			extraCond.WriteString(" AND " + cl)
		}
		args = append(args, pArgs...)
	}
	args = append(args, limit)

	querySQL := `
		WITH series_activity AS (
			SELECT e.series_id,
			       MAX(COALESCE(ue.last_played_date, 0)) AS last_played
			FROM items e
			INNER JOIN user_item_data ue ON ue.item_id = e.id AND ue.user_id = ?
			WHERE e.type = 'Episode'
			  AND e.extra_type = ''
			  AND COALESCE(e.series_id, '') != ''
			  AND (COALESCE(ue.played, 0) = 1 OR COALESCE(ue.playback_position_ticks, 0) > 0)
			GROUP BY e.series_id
		),
		ranked AS (
			SELECT i.id, i.library_id, i.parent_id, i.series_id, i.season_id,
			       i.type, i.media_type, i.is_folder, i.is_strm,
			       i.name, i.original_title, i.sort_name,
			       i.index_number, i.parent_index_number, i.production_year,
			       i.premiere_date, i.end_date, i.community_rating, i.critic_rating, i.official_rating,
			       i.runtime_ticks, i.container, i.path, i.file_size, i.file_mtime,
			       i.etag, i.extra_json, i.date_created, i.date_modified,
			       COALESCE(u.played, 0) AS u_played,
			       COALESCE(u.play_count, 0) AS u_play_count,
			       COALESCE(u.playback_position_ticks, 0) AS u_pos,
			       COALESCE(u.is_favorite, 0) AS u_fav,
			       u.likes AS u_likes,
			       u.last_played_date AS u_last_played,
			       CASE WHEN sa.series_id IS NOT NULL THEN 1 ELSE 0 END AS is_started,
			       COALESCE(sa.last_played, 0) AS series_last_played,
			       ROW_NUMBER() OVER (
			           PARTITION BY CASE WHEN COALESCE(i.series_id, '') != '' THEN i.series_id ELSE i.id END
			           ORDER BY COALESCE(i.parent_index_number, 0) ASC, COALESCE(i.index_number, 0) ASC, i.id ASC
			       ) AS rn
			FROM items i
			LEFT JOIN user_item_data u ON u.item_id = i.id AND u.user_id = ?
			LEFT JOIN series_activity sa ON sa.series_id = i.series_id
			WHERE i.type = 'Episode' AND i.extra_type = '' AND COALESCE(i.parent_index_number, 0) > 0 AND COALESCE(u.played, 0) = 0` + extraCond.String() + `
		)
		SELECT id, library_id, parent_id, series_id, season_id,
		       type, media_type, is_folder, is_strm,
		       name, original_title, sort_name,
		       index_number, parent_index_number, production_year,
		       premiere_date, end_date, community_rating, critic_rating, official_rating,
		       runtime_ticks, container, path, file_size, file_mtime,
		       etag, extra_json, date_created, date_modified,
		       u_played, u_play_count, u_pos, u_fav, u_likes, u_last_played,
		       COUNT(*) OVER () AS total_count
		FROM ranked
		WHERE rn = 1
		ORDER BY is_started DESC, series_last_played DESC, date_created DESC, series_id ASC
		LIMIT ?`

	rows, err := r.store.Reader.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var recs []ItemRecord
	var uds []*dto.UserItemDataDto
	totalCount := 0
	for rows.Next() {
		rec, ud, rowTotal, err := scanItemRowWithTotal(rows)
		if err != nil {
			return nil, 0, err
		}
		totalCount = rowTotal
		recs = append(recs, rec)
		uds = append(uds, ud)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	dtos, err := r.hydrateDTOsWithPolicy(ctx, recs, uds, serverID, userID, fields, false, pPolicy, allowedLibraryIDs)
	if err != nil {
		return nil, 0, err
	}
	return dtos, totalCount, nil
}

func (r *LibraryRepo) SearchHints(ctx context.Context, f SearchHintFilter) ([]dto.SearchHint, int, error) {
	if f.AllowedLibraryIDs != nil && len(f.AllowedLibraryIDs) == 0 {
		return []dto.SearchHint{}, 0, nil
	}
	ftsExpr := BuildFTSQuery(f.SearchTerm)
	if ftsExpr == "" {
		return []dto.SearchHint{}, 0, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 24
	}

	var (
		joins []string
		where []string
		args  []any
	)

	// Exclude local extras (trailers, special features, theme songs/videos) from normal library/poster-wall queries.
	where = append(where, `i.extra_type = ''`)
	publicOnly := !f.PlaylistViewerIsAdmin && guid.Normalize(f.PlaylistViewerUserID) == ""
	if plClause, plArgs := appendPlaylistVisibilitySQL("i", f.PlaylistViewerUserID, f.PlaylistViewerIsAdmin, publicOnly); plClause != "" {
		where = append(where, plClause)
		args = append(args, plArgs...)
	}
	joins = append(joins, `INNER JOIN item_search_fts fts ON fts.item_id = i.id`)
	where = append(where, `item_search_fts MATCH ?`)
	args = append(args, ftsExpr)

	if f.ParentID != "" {
		joins = append(joins, `INNER JOIN item_ancestors anc ON anc.descendant_id = i.id`)
		where = append(where, `anc.ancestor_id = ? AND anc.depth > 0`)
		args = append(args, guid.Normalize(f.ParentID))
	}
	if lpClauses, lpArgs := buildLibraryAndPolicyWhere("i", f.AllowedLibraryIDs, policyFromSearchFilter(f)); len(lpClauses) > 0 {
		where = append(where, lpClauses...)
		args = append(args, lpArgs...)
	}
	if incClause, incArgs := appendSafeStringSetSQL("i.type", f.IncludeItemTypes, false, false); incClause != "" {
		where = append(where, incClause)
		args = append(args, incArgs...)
	}

	querySQL := `
		SELECT i.id, i.name, i.production_year, i.type, i.media_type, i.runtime_ticks,
		       i.series_id, i.index_number, i.parent_index_number, i.extra_json
		FROM items i ` + strings.Join(joins, " ") + `
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY bm25(item_search_fts, 0, 10.0, 5.0, 3.0, 2.0, 1.0) ASC
		LIMIT ?`
	args = append(args, limit)

	rows, err := r.store.Reader.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("search hints: %w", err)
	}
	defer rows.Close()

	var hints []dto.SearchHint
	var ids []string
	for rows.Next() {
		var (
			h         dto.SearchHint
			mediaType sql.NullString
			seriesID  sql.NullString
			extraRaw  string
		)
		if err := rows.Scan(&h.Id, &h.Name, &h.ProductionYear, &h.Type, &mediaType, &h.RunTimeTicks,
			&seriesID, &h.IndexNumber, &h.ParentIndexNumber, &extraRaw); err != nil {
			return nil, 0, err
		}
		h.ItemId = h.Id
		h.MatchedTerm = f.SearchTerm
		h.MediaType = mediaType.String
		h.SeriesId = seriesID.String
		var extra ItemExtra
		_ = json.Unmarshal([]byte(extraRaw), &extra)
		h.Series = extra.SeriesName
		hints = append(hints, h)
		ids = append(ids, h.Id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	// Hydrate Primary & Backdrop image tags
	if len(ids) > 0 {
		imgMap, err := r.loadImageTagsBatch(ctx, ids)
		if err == nil {
			for i := range hints {
				if m, ok := imgMap[hints[i].Id]; ok {
					hints[i].PrimaryImageTag = m.primary
					if len(m.backdrops) > 0 {
						hints[i].BackdropImageTag = m.backdrops[0]
						hints[i].BackdropImageItemId = hints[i].Id
					}
				}
			}
		}
	}
	if hints == nil {
		hints = []dto.SearchHint{}
	}
	return hints, len(hints), nil
}

// ListTaxonomies lists Genres, Studios, Persons, or Years as BaseItemDto.
func (r *LibraryRepo) ListTaxonomies(ctx context.Context, serverID, kind, parentID string, startIndex, limit int) ([]dto.BaseItemDto, int, error) {
	return r.ListTaxonomiesWithAllowedLibraries(ctx, serverID, kind, parentID, startIndex, limit, nil)
}

// ListTaxonomiesWithAllowedLibraries lists Genres, Studios, Persons, or Years scoped to allowedLibraryIDs.
// When allowedLibraryIDs is nil, all libraries are included; when non-nil and empty, an empty result is returned.
func (r *LibraryRepo) ListTaxonomiesWithAllowedLibraries(ctx context.Context, serverID, kind, parentID string, startIndex, limit int, allowedLibraryIDs []string) ([]dto.BaseItemDto, int, error) {
	return r.ListTaxonomiesWithPolicy(ctx, serverID, kind, parentID, startIndex, limit, allowedLibraryIDs, nil, nil)
}

// ListTaxonomiesWithPolicy lists Genres, Studios, Persons, or Years scoped to allowedLibraryIDs and parental policy.
func (r *LibraryRepo) ListTaxonomiesWithPolicy(ctx context.Context, serverID, kind, parentID string, startIndex, limit int, allowedLibraryIDs []string, maxParentalRating *int, blockedTags []string) ([]dto.BaseItemDto, int, error) {
	return r.ListTaxonomiesWithUserPolicy(ctx, serverID, kind, parentID, startIndex, limit, allowedLibraryIDs, dto.UserPolicy{
		IsAdministrator:    allowedLibraryIDs == nil && maxParentalRating == nil && len(blockedTags) == 0,
		EnableAllFolders:   allowedLibraryIDs == nil,
		EnabledFolders:     allowedLibraryIDs,
		EnableLiveTvAccess: true,
		MaxParentalRating:  maxParentalRating,
		BlockedTags:        blockedTags,
	})
}

// ListTaxonomiesWithUserPolicy lists Genres, Studios, Persons, or Years scoped to allowedLibraryIDs and the full user policy.
func (r *LibraryRepo) ListTaxonomiesWithUserPolicy(ctx context.Context, serverID, kind, parentID string, startIndex, limit int, allowedLibraryIDs []string, policy dto.UserPolicy) ([]dto.BaseItemDto, int, error) {
	return r.ListTaxonomiesForUser(ctx, serverID, kind, parentID, startIndex, limit, allowedLibraryIDs, policy, "", policy.IsAdministrator)
}

// TaxonomyQuery configures SQL-side filtering, sorting, and pagination for Genres, Studios, Persons, Tags, and Years.
type TaxonomyQuery struct {
	ServerID          string
	Kind              string
	ParentID          string
	SearchTerm        string
	NameStartsWith    string
	SortBy            []string
	SortOrder         string
	StartIndex        int
	Limit             int
	AllowedLibraryIDs []string
	Policy            dto.UserPolicy
	ViewerUserID      string
	ViewerIsAdmin     bool
}

func escapeTaxonomyLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func taxonomyOrderBySQL(col string, defaultOrder string, sortBy []string, sortOrder string) string {
	primarySort := ""
	if len(sortBy) > 0 {
		primarySort = strings.ToLower(strings.TrimSpace(sortBy[0]))
	}
	if primarySort == "random" {
		return "RANDOM()"
	}
	trimmedOrder := strings.TrimSpace(sortOrder)
	if primarySort == "" && trimmedOrder == "" {
		return defaultOrder
	}
	if strings.EqualFold(trimmedOrder, "Descending") {
		return col + " DESC"
	}
	return col + " ASC"
}

// ListTaxonomiesForUser lists Genres, Studios, Persons, or Years scoped to allowedLibraryIDs,
// the full user policy, and playlist visibility for non-admin callers.
func (r *LibraryRepo) ListTaxonomiesForUser(ctx context.Context, serverID, kind, parentID string, startIndex, limit int, allowedLibraryIDs []string, policy dto.UserPolicy, viewerUserID string, viewerIsAdmin bool) ([]dto.BaseItemDto, int, error) {
	return r.QueryTaxonomiesForUser(ctx, TaxonomyQuery{
		ServerID:          serverID,
		Kind:              kind,
		ParentID:          parentID,
		StartIndex:        startIndex,
		Limit:             limit,
		AllowedLibraryIDs: allowedLibraryIDs,
		Policy:            policy,
		ViewerUserID:      viewerUserID,
		ViewerIsAdmin:     viewerIsAdmin,
	})
}

// QueryTaxonomiesForUser lists Genres, Studios, Persons, or Years with SQL-level SearchTerm,
// NameStartsWith, SortBy, SortOrder, pagination, and exact TotalRecordCount.
func (r *LibraryRepo) QueryTaxonomiesForUser(ctx context.Context, q TaxonomyQuery) ([]dto.BaseItemDto, int, error) {
	allowedLibraryIDs := r.excludeLiveTvFromAllowedLibraries(ctx, q.AllowedLibraryIDs, q.Policy)
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	startIndex := max(0, q.StartIndex)
	if allowedLibraryIDs != nil && len(allowedLibraryIDs) == 0 {
		return []dto.BaseItemDto{}, 0, nil
	}
	parentID := guid.Normalize(q.ParentID)
	pPolicy := policyFromUserPolicy(q.Policy)
	hasParental := pPolicy.hasRestriction()
	publicOnly := !q.ViewerIsAdmin && guid.Normalize(q.ViewerUserID) == ""
	plClause, plArgs := appendPlaylistVisibilitySQL("i", q.ViewerUserID, q.ViewerIsAdmin, publicOnly)
	searchTerm := strings.ToLower(strings.TrimSpace(q.SearchTerm))
	nameStartsWith := strings.ToLower(strings.TrimSpace(q.NameStartsWith))

	libInClause := func(col string) (string, []any) {
		if len(allowedLibraryIDs) == 0 {
			return "", nil
		}
		ph := make([]string, len(allowedLibraryIDs))
		vals := make([]any, len(allowedLibraryIDs))
		for i, id := range allowedLibraryIDs {
			ph[i] = "?"
			vals[i] = guid.Normalize(id)
		}
		return "(" + col + " IN (" + strings.Join(ph, ",") + ") OR " + col + " = 'playlists')", vals
	}

	switch strings.ToLower(q.Kind) {
	case "year", "years":
		var (
			args       []any
			parentJoin string
			extraWhere strings.Builder
		)
		if parentID != "" {
			parentJoin = `INNER JOIN item_ancestors anc ON anc.descendant_id = i.id AND anc.ancestor_id = ? AND anc.depth > 0`
			args = append(args, parentID)
		}
		if plClause != "" {
			extraWhere.WriteString(" AND " + plClause)
			args = append(args, plArgs...)
		}
		if clause, vals := libInClause("i.library_id"); clause != "" {
			extraWhere.WriteString(" AND " + clause)
			args = append(args, vals...)
		}
		if pClauses, pArgs := appendParentalPolicySQL("i", pPolicy); len(pClauses) > 0 {
			for _, cl := range pClauses {
				extraWhere.WriteString(" AND " + cl)
			}
			args = append(args, pArgs...)
		}
		if searchTerm != "" {
			extraWhere.WriteString(` AND LOWER(CAST(i.production_year AS TEXT)) LIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeTaxonomyLike(searchTerm)+"%")
		}
		if nameStartsWith != "" {
			extraWhere.WriteString(` AND LOWER(CAST(i.production_year AS TEXT)) LIKE ? ESCAPE '\'`)
			args = append(args, escapeTaxonomyLike(nameStartsWith)+"%")
		}

		baseFrom := `FROM items i ` + parentJoin + ` WHERE i.production_year IS NOT NULL AND i.extra_type = ''` + extraWhere.String()
		var total int
		if err := r.store.Reader.QueryRowContext(ctx, `SELECT COUNT(DISTINCT i.production_year) `+baseFrom, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
		orderBy := taxonomyOrderBySQL("i.production_year", "i.production_year DESC", q.SortBy, q.SortOrder)
		pageArgs := append(append([]any(nil), args...), limit, startIndex)
		rows, err := r.store.Reader.QueryContext(ctx,
			`SELECT DISTINCT i.production_year `+baseFrom+` ORDER BY `+orderBy+` LIMIT ? OFFSET ?`, pageArgs...)
		if err != nil {
			return nil, 0, err
		}
		defer rows.Close()
		out := make([]dto.BaseItemDto, 0)
		for rows.Next() {
			var y int
			if err := rows.Scan(&y); err != nil {
				return nil, 0, err
			}
			yStr := fmt.Sprintf("%d", y)
			out = append(out, dto.BaseItemDto{
				Id:                yStr,
				Name:              yStr,
				ServerId:          q.ServerID,
				Type:              "Year",
				ImageTags:         map[string]string{},
				BackdropImageTags: []string{},
			})
		}
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		return out, total, nil

	case "person", "persons":
		var (
			outerConds []string
			args       []any
			joins      = []string{"JOIN items i ON i.id = ip.item_id"}
			conds      = []string{"ip.person_id = p.id", "i.extra_type = ''"}
		)
		if searchTerm != "" {
			outerConds = append(outerConds, `LOWER(p.name) LIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeTaxonomyLike(searchTerm)+"%")
		}
		if nameStartsWith != "" {
			outerConds = append(outerConds, `LOWER(p.name) LIKE ? ESCAPE '\'`)
			args = append(args, escapeTaxonomyLike(nameStartsWith)+"%")
		}
		if parentID != "" {
			joins = append(joins, "JOIN item_ancestors anc ON anc.descendant_id = ip.item_id")
			conds = append(conds, "anc.ancestor_id = ? AND anc.depth > 0")
			args = append(args, parentID)
		}
		if plClause != "" {
			conds = append(conds, plClause)
			args = append(args, plArgs...)
		}
		if clause, vals := libInClause("i.library_id"); clause != "" {
			conds = append(conds, clause)
			args = append(args, vals...)
		}
		if hasParental {
			if pClauses, pArgs := appendParentalPolicySQL("i", pPolicy); len(pClauses) > 0 {
				conds = append(conds, pClauses...)
				args = append(args, pArgs...)
			}
		}
		outerConds = append(outerConds, `EXISTS (SELECT 1 FROM item_people ip `+strings.Join(joins, " ")+` WHERE `+strings.Join(conds, " AND ")+`)`)
		where := `WHERE ` + strings.Join(outerConds, " AND ")
		var total int
		if err := r.store.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM people p `+where, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
		orderBy := taxonomyOrderBySQL("LOWER(p.name)", "p.sort_name ASC", q.SortBy, q.SortOrder)
		pageArgs := append(append([]any(nil), args...), limit, startIndex)
		rows, err := r.store.Reader.QueryContext(ctx,
			`SELECT p.id, p.name, p.sort_name, COALESCE(img.tag, '')
			 FROM people p
			 LEFT JOIN item_images img ON img.item_id = p.id AND LOWER(img.image_type) = 'primary' AND img.image_index = 0
			 `+where+` ORDER BY `+orderBy+` LIMIT ? OFFSET ?`, pageArgs...)
		if err != nil {
			return nil, 0, err
		}
		defer rows.Close()
		var out []dto.BaseItemDto
		for rows.Next() {
			var id, name, sortName, primaryTag string
			if err := rows.Scan(&id, &name, &sortName, &primaryTag); err != nil {
				return nil, 0, err
			}
			imageTags := map[string]string{}
			if primaryTag != "" {
				imageTags["Primary"] = primaryTag
			}
			out = append(out, dto.BaseItemDto{
				Id:                id,
				Name:              name,
				SortName:          sortName,
				ServerId:          q.ServerID,
				Type:              "Person",
				ImageTags:         imageTags,
				BackdropImageTags: []string{},
			})
		}
		if out == nil {
			out = []dto.BaseItemDto{}
		}
		return out, total, rows.Err()

	default:
		// genre / studio / tag
		taxKind := strings.ToLower(strings.TrimSuffix(q.Kind, "s"))
		dtoType := "Genre"
		switch taxKind {
		case "studio":
			dtoType = "Studio"
		case "tag":
			dtoType = "Tag"
		}
		var (
			outerConds = []string{"t.kind = ?"}
			args       = []any{taxKind}
			joins      = []string{"JOIN items i ON i.id = it.item_id"}
			conds      = []string{"it.taxonomy_id = t.id", "i.extra_type = ''"}
		)
		if searchTerm != "" {
			outerConds = append(outerConds, `LOWER(t.name) LIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeTaxonomyLike(searchTerm)+"%")
		}
		if nameStartsWith != "" {
			outerConds = append(outerConds, `LOWER(t.name) LIKE ? ESCAPE '\'`)
			args = append(args, escapeTaxonomyLike(nameStartsWith)+"%")
		}
		if parentID != "" {
			joins = append(joins, "JOIN item_ancestors anc ON anc.descendant_id = it.item_id")
			conds = append(conds, "anc.ancestor_id = ? AND anc.depth > 0")
			args = append(args, parentID)
		}
		if plClause != "" {
			conds = append(conds, plClause)
			args = append(args, plArgs...)
		}
		if clause, vals := libInClause("i.library_id"); clause != "" {
			conds = append(conds, clause)
			args = append(args, vals...)
		}
		if hasParental {
			if pClauses, pArgs := appendParentalPolicySQL("i", pPolicy); len(pClauses) > 0 {
				conds = append(conds, pClauses...)
				args = append(args, pArgs...)
			}
		}
		outerConds = append(outerConds, `EXISTS (SELECT 1 FROM item_taxonomies it `+strings.Join(joins, " ")+` WHERE `+strings.Join(conds, " AND ")+`)`)
		where := `WHERE ` + strings.Join(outerConds, " AND ")
		var total int
		if err := r.store.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM taxonomies t `+where, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
		orderBy := taxonomyOrderBySQL("LOWER(t.name)", "t.sort_name ASC", q.SortBy, q.SortOrder)
		pageArgs := append(append([]any(nil), args...), limit, startIndex)
		rows, err := r.store.Reader.QueryContext(ctx,
			`SELECT t.id, t.name, t.sort_name FROM taxonomies t `+where+` ORDER BY `+orderBy+` LIMIT ? OFFSET ?`, pageArgs...)
		if err != nil {
			return nil, 0, err
		}
		defer rows.Close()
		var out []dto.BaseItemDto
		for rows.Next() {
			var id, name, sortName string
			if err := rows.Scan(&id, &name, &sortName); err != nil {
				return nil, 0, err
			}
			out = append(out, dto.BaseItemDto{
				Id:                id,
				Name:              name,
				SortName:          sortName,
				ServerId:          q.ServerID,
				Type:              dtoType,
				ImageTags:         map[string]string{},
				BackdropImageTags: []string{},
			})
		}
		if out == nil {
			out = []dto.BaseItemDto{}
		}
		return out, total, rows.Err()
	}
}

func (r *LibraryRepo) GetItemCounts(ctx context.Context) (*ItemCounts, error) {
	return r.GetItemCountsFiltered(ctx, nil, nil)
}

// GetItemCountsWithAllowedLibraries counts items grouped by type, optionally restricted to allowedLibraryIDs.
func (r *LibraryRepo) GetItemCountsWithAllowedLibraries(ctx context.Context, allowedLibraryIDs []string) (*ItemCounts, error) {
	return r.GetItemCountsFiltered(ctx, allowedLibraryIDs, nil)
}

// GetItemCountsFiltered counts items grouped by type and trailers, optionally restricted to
// allowedLibraryIDs and maxParentalRating.
func (r *LibraryRepo) GetItemCountsFiltered(ctx context.Context, allowedLibraryIDs []string, maxParentalRating *int) (*ItemCounts, error) {
	return r.GetItemCountsWithPolicy(ctx, allowedLibraryIDs, dto.UserPolicy{
		IsAdministrator:    allowedLibraryIDs == nil && maxParentalRating == nil,
		EnableAllFolders:   allowedLibraryIDs == nil,
		EnableLiveTvAccess: true,
		MaxParentalRating:  maxParentalRating,
	})
}

// GetItemCountsWithPolicy counts items grouped by type and trailers while enforcing
// allowedLibraryIDs and the full user parental policy (EnableLiveTvAccess, MaxParentalRating,
// BlockUnratedItems, BlockedTags, AllowedTags, and BoxSet child visibility).
func (r *LibraryRepo) GetItemCountsWithPolicy(ctx context.Context, allowedLibraryIDs []string, policy dto.UserPolicy) (*ItemCounts, error) {
	return r.GetItemCountsForUser(ctx, "", policy.IsAdministrator, allowedLibraryIDs, policy)
}

// GetItemCountsForUser counts items grouped by type and trailers while enforcing
// playlist visibility for non-admin callers, allowedLibraryIDs, and the full user parental policy.
func (r *LibraryRepo) GetItemCountsForUser(ctx context.Context, userID string, isAdmin bool, allowedLibraryIDs []string, policy dto.UserPolicy) (*ItemCounts, error) {
	allowedLibraryIDs = r.excludeLiveTvFromAllowedLibraries(ctx, allowedLibraryIDs, policy)
	if allowedLibraryIDs != nil && len(allowedLibraryIDs) == 0 {
		return &ItemCounts{}, nil
	}
	pPolicy := policyFromUserPolicy(policy)
	publicOnly := !isAdmin && guid.Normalize(userID) == ""
	plClause, plArgs := appendPlaylistVisibilitySQL("i", userID, isAdmin, publicOnly)
	unfiltered := isAdmin && allowedLibraryIDs == nil && !pPolicy.hasRestriction() && plClause == ""
	var epoch uint64
	if unfiltered {
		r.countMu.RLock()
		epoch = r.countEpoch
		if r.cachedItemCounts != nil {
			cp := *r.cachedItemCounts
			r.countMu.RUnlock()
			return &cp, nil
		}
		r.countMu.RUnlock()
	}

	filterClauses, filterArgs := buildLibraryAndPolicyWhere("i", allowedLibraryIDs, pPolicy)
	if plClause != "" {
		filterClauses = append(filterClauses, plClause)
		filterArgs = append(filterArgs, plArgs...)
	}
	filterSuffix := ""
	if len(filterClauses) > 0 {
		filterSuffix = ` AND ` + strings.Join(filterClauses, " AND ")
	}

	query := `SELECT i.type, COUNT(*) FROM items i WHERE i.extra_type = ''` + filterSuffix + ` GROUP BY i.type`
	rows, err := r.store.Reader.QueryContext(ctx, query, filterArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	c := &ItemCounts{}
	for rows.Next() {
		var t string
		var cnt int
		if err := rows.Scan(&t, &cnt); err != nil {
			return nil, err
		}
		c.ItemCount += cnt
		switch t {
		case "Movie":
			c.MovieCount = cnt
		case "Series":
			c.SeriesCount = cnt
		case "Episode":
			c.EpisodeCount = cnt
		case "MusicArtist":
			c.ArtistCount = cnt
		case "Audio":
			c.SongCount = cnt
		case "MusicAlbum":
			c.AlbumCount = cnt
		case "MusicVideo":
			c.MusicVideoCount = cnt
		case "BoxSet":
			c.BoxSetCount = cnt
		case "Book":
			c.BookCount = cnt
		case "Trailer":
			c.TrailerCount += cnt
		case "Program":
			c.ProgramCount = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var extraTrailers int
	trailerQuery := `SELECT COUNT(*) FROM items i WHERE LOWER(i.extra_type) = 'trailer'` + filterSuffix
	trailerArgs := filterArgs
	if allowedLibraryIDs != nil || pPolicy.hasRestriction() {
		parentClauses, parentArgs := buildLibraryAndPolicyWhere("p", allowedLibraryIDs, pPolicy)
		if len(parentClauses) > 0 {
			trailerQuery = `SELECT COUNT(*) FROM items i LEFT JOIN items p ON p.id = i.parent_id WHERE LOWER(i.extra_type) = 'trailer'` + filterSuffix +
				` AND (COALESCE(TRIM(i.parent_id), '') = '' OR i.parent_id = i.library_id OR (p.id IS NOT NULL AND ` + strings.Join(parentClauses, " AND ") + `))`
			trailerArgs = make([]any, 0, len(filterArgs)+len(parentArgs))
			trailerArgs = append(trailerArgs, filterArgs...)
			trailerArgs = append(trailerArgs, parentArgs...)
		}
	}
	if err := r.store.Reader.QueryRowContext(ctx, trailerQuery, trailerArgs...).Scan(&extraTrailers); err != nil {
		return nil, err
	}
	c.TrailerCount += extraTrailers

	if unfiltered {
		r.countMu.Lock()
		if r.countEpoch == epoch {
			cp := *c
			r.cachedItemCounts = &cp
		}
		r.countMu.Unlock()
	}
	return c, nil
}

// --- User Item Data ---

func (r *LibraryRepo) GetUserItemData(ctx context.Context, userID, itemID string) (*dto.UserItemDataDto, error) {
	userID = guid.Normalize(userID)
	itemID = guid.Normalize(itemID)
	var (
		played, fav int
		playCount   int
		pos         int64
		likes       sql.NullInt64
		lastPlayed  sql.NullInt64
	)
	err := r.store.Reader.QueryRowContext(ctx, `
		SELECT played, play_count, playback_position_ticks, is_favorite, likes, last_played_date
		FROM user_item_data WHERE user_id = ? AND item_id = ?`,
		userID, itemID,
	).Scan(&played, &playCount, &pos, &fav, &likes, &lastPlayed)
	if errors.Is(err, sql.ErrNoRows) {
		return &dto.UserItemDataDto{Key: itemID}, nil
	}
	if err != nil {
		return nil, err
	}
	ud := &dto.UserItemDataDto{
		PlaybackPositionTicks: pos,
		PlayCount:             playCount,
		IsFavorite:            fav == 1,
		Played:                played == 1,
		Key:                   itemID,
	}
	if likes.Valid {
		liked := likes.Int64 != 0
		ud.Likes = &liked
	}
	if lastPlayed.Valid && lastPlayed.Int64 > 0 {
		t := time.Unix(lastPlayed.Int64, 0).UTC()
		ud.LastPlayedDate = &t
	}
	return ud, nil
}

func (r *LibraryRepo) collectCascadeItemIDs(ctx context.Context, tx *sql.Tx, itemID string) ([]string, error) {
	seen := map[string]struct{}{itemID: {}}
	ids := []string{itemID}
	queue := []string{itemID}

	for len(queue) > 0 {
		curID := queue[0]
		queue = queue[1:]

		var itemType string
		err := tx.QueryRowContext(ctx, `SELECT type FROM items WHERE id = ?`, curID).Scan(&itemType)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}

		var rows *sql.Rows
		switch strings.ToLower(itemType) {
		case "series":
			rows, err = tx.QueryContext(ctx,
				`SELECT id FROM items WHERE (series_id = ? OR parent_id = ?) AND extra_type = ''`,
				curID, curID,
			)
		case "season":
			rows, err = tx.QueryContext(ctx,
				`SELECT id FROM items WHERE (season_id = ? OR parent_id = ?) AND extra_type = ''`,
				curID, curID,
			)
		case "musicalbum":
			rows, err = tx.QueryContext(ctx,
				`SELECT id FROM items WHERE parent_id = ? AND extra_type = ''`,
				curID,
			)
		case "boxset":
			rows, err = tx.QueryContext(ctx,
				`SELECT item_id FROM item_collections WHERE container_id = ?
				 UNION
				 SELECT id FROM items WHERE parent_id = ? AND extra_type = ''`,
				curID, curID,
			)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}

		var children []string
		for rows.Next() {
			var childID string
			if err := rows.Scan(&childID); err != nil {
				rows.Close()
				return nil, err
			}
			if childID != "" {
				children = append(children, childID)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		for _, childID := range children {
			if _, ok := seen[childID]; !ok {
				seen[childID] = struct{}{}
				ids = append(ids, childID)
				queue = append(queue, childID)
			}
		}
	}
	return ids, nil
}

func (r *LibraryRepo) filterCascadeIDsByPolicy(ctx context.Context, targetIDs []string, policy dto.UserPolicy) ([]string, error) {
	if policy.IsAdministrator || len(targetIDs) == 0 {
		return targetIDs, nil
	}
	filtered := make([]string, 0, len(targetIDs))
	for _, tid := range targetIDs {
		rec, err := r.GetItemRecordByID(ctx, tid)
		if errors.Is(err, ErrNotFound) || rec == nil {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !r.CanUserAccessLibrary(ctx, policy, rec.LibraryID) {
			continue
		}
		blocked, err := r.IsItemBlockedByPolicy(ctx, rec, policy)
		if err != nil {
			return nil, err
		}
		if !blocked {
			filtered = append(filtered, tid)
		}
	}
	return filtered, nil
}

func (r *LibraryRepo) MarkPlayed(ctx context.Context, userID, itemID string) (*dto.UserItemDataDto, error) {
	return r.MarkPlayedWithPolicy(ctx, userID, itemID, dto.UserPolicy{IsAdministrator: true})
}

func (r *LibraryRepo) MarkPlayedWithPolicy(ctx context.Context, userID, itemID string, policy dto.UserPolicy) (*dto.UserItemDataDto, error) {
	return r.MarkPlayedAtWithPolicy(ctx, userID, itemID, time.Now().UTC(), policy)
}

func (r *LibraryRepo) MarkPlayedAtWithPolicy(ctx context.Context, userID, itemID string, playedAt time.Time, policy dto.UserPolicy) (*dto.UserItemDataDto, error) {
	userID = guid.Normalize(userID)
	itemID = guid.Normalize(itemID)
	now := playedAt.UTC().Unix()
	if playedAt.IsZero() {
		now = time.Now().Unix()
	}

	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM items WHERE id = ?`, itemID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	targetIDs, err := r.collectCascadeItemIDs(ctx, tx, itemID)
	if err != nil {
		return nil, err
	}
	if !policy.IsAdministrator {
		_ = tx.Rollback()
		targetIDs, err = r.filterCascadeIDsByPolicy(ctx, targetIDs, policy)
		if err != nil {
			return nil, err
		}
		tx, err = r.store.Writer.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO user_item_data (user_id, item_id, played, play_count, playback_position_ticks, last_played_date)
		VALUES (?, ?, 1, 1, 0, ?)
		ON CONFLICT(user_id, item_id) DO UPDATE SET
			played = 1,
			play_count = CASE WHEN user_item_data.played = 1 THEN user_item_data.play_count ELSE user_item_data.play_count + 1 END,
			playback_position_ticks = 0,
			last_played_date = excluded.last_played_date`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	for _, tid := range targetIDs {
		if _, err := stmt.ExecContext(ctx, userID, tid, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.GetUserItemData(ctx, userID, itemID)
}

func (r *LibraryRepo) MarkUnplayed(ctx context.Context, userID, itemID string) (*dto.UserItemDataDto, error) {
	return r.MarkUnplayedWithPolicy(ctx, userID, itemID, dto.UserPolicy{IsAdministrator: true})
}

func (r *LibraryRepo) MarkUnplayedWithPolicy(ctx context.Context, userID, itemID string, policy dto.UserPolicy) (*dto.UserItemDataDto, error) {
	userID = guid.Normalize(userID)
	itemID = guid.Normalize(itemID)

	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM items WHERE id = ?`, itemID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	targetIDs, err := r.collectCascadeItemIDs(ctx, tx, itemID)
	if err != nil {
		return nil, err
	}
	if !policy.IsAdministrator {
		_ = tx.Rollback()
		targetIDs, err = r.filterCascadeIDsByPolicy(ctx, targetIDs, policy)
		if err != nil {
			return nil, err
		}
		tx, err = r.store.Writer.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
	}

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO user_item_data (user_id, item_id, played, play_count, playback_position_ticks)
		VALUES (?, ?, 0, 0, 0)
		ON CONFLICT(user_id, item_id) DO UPDATE SET
			played = 0,
			playback_position_ticks = 0`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	for _, tid := range targetIDs {
		if _, err := stmt.ExecContext(ctx, userID, tid); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.GetUserItemData(ctx, userID, itemID)
}

func (r *LibraryRepo) MarkFavorite(ctx context.Context, userID, itemID string) (*dto.UserItemDataDto, error) {
	userID = guid.Normalize(userID)
	itemID = guid.Normalize(itemID)

	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM items WHERE id = ?`, itemID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_item_data (user_id, item_id, is_favorite)
		VALUES (?, ?, 1)
		ON CONFLICT(user_id, item_id) DO UPDATE SET is_favorite = 1`,
		userID, itemID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.GetUserItemData(ctx, userID, itemID)
}

func (r *LibraryRepo) UnmarkFavorite(ctx context.Context, userID, itemID string) (*dto.UserItemDataDto, error) {
	userID = guid.Normalize(userID)
	itemID = guid.Normalize(itemID)

	tx, err := r.store.Writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM items WHERE id = ?`, itemID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_item_data (user_id, item_id, is_favorite)
		VALUES (?, ?, 0)
		ON CONFLICT(user_id, item_id) DO UPDATE SET is_favorite = 0`,
		userID, itemID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.GetUserItemData(ctx, userID, itemID)
}

// --- MediaSources & Images ---

func (r *LibraryRepo) GetMediaSourcesByItemID(ctx context.Context, itemID string) ([]MediaSourceRecord, error) {
	itemID = guid.Normalize(itemID)
	rows, err := r.store.Reader.QueryContext(ctx, `
		SELECT id, item_id, name, path, protocol, container, COALESCE(size,0), COALESCE(bitrate,0),
		       COALESCE(runtime_ticks,0), is_remote, supports_direct_play, supports_direct_stream,
		       supports_transcoding, extra_json
		FROM item_media_sources WHERE item_id = ?`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sources []MediaSourceRecord
	srcIndex := make(map[string]int)
	for rows.Next() {
		var (
			s          MediaSourceRecord
			container  sql.NullString
			isRem, dp, ds, tc int
		)
		if err := rows.Scan(&s.ID, &s.ItemID, &s.Name, &s.Path, &s.Protocol, &container,
			&s.Size, &s.Bitrate, &s.RuntimeTicks, &isRem, &dp, &ds, &tc, &s.ExtraJSON); err != nil {
			return nil, err
		}
		s.Container = container.String
		s.IsRemote = isRem == 1
		s.SupportsDirectPlay = dp == 1
		s.SupportsDirectStream = ds == 1
		s.SupportsTranscoding = tc == 1
		srcIndex[s.ID] = len(sources)
		sources = append(sources, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return sources, nil
	}

	sRows, err := r.store.Reader.QueryContext(ctx, `
		SELECT media_source_id, item_id, stream_index, stream_type, codec, language, sub_variant,
		       display_title, title, COALESCE(width,0), COALESCE(height,0), video_range, audio_layout,
		       COALESCE(channels,0), COALESCE(sample_rate,0), COALESCE(bitrate,0),
		       is_default, is_forced, is_external, path
		FROM item_media_streams WHERE item_id = ? ORDER BY stream_index ASC`, itemID)
	if err != nil {
		return nil, err
	}
	defer sRows.Close()

	for sRows.Next() {
		var (
			st                                                                  MediaStreamRecord
			codec, lang, subVar, dispTitle, title, vRange, aLayout, path        sql.NullString
			isDef, isForced, isExt                                              int
		)
		if err := sRows.Scan(&st.MediaSourceID, &st.ItemID, &st.StreamIndex, &st.StreamType,
			&codec, &lang, &subVar, &dispTitle, &title, &st.Width, &st.Height, &vRange, &aLayout,
			&st.Channels, &st.SampleRate, &st.Bitrate, &isDef, &isForced, &isExt, &path); err != nil {
			return nil, err
		}
		st.Codec = codec.String
		st.Language = lang.String
		st.SubVariant = subVar.String
		st.DisplayTitle = dispTitle.String
		st.Title = title.String
		st.VideoRange = vRange.String
		st.AudioLayout = aLayout.String
		st.IsDefault = isDef == 1
		st.IsForced = isForced == 1
		st.IsExternal = isExt == 1
		st.Path = path.String

		if idx, ok := srcIndex[st.MediaSourceID]; ok {
			sources[idx].Streams = append(sources[idx].Streams, st)
		}
	}
	if err := sRows.Err(); err != nil {
		return nil, err
	}
	for i := range sources {
		applyStreamMetaFromExtraJSON(sources[i].ExtraJSON, sources[i].Streams)
	}
	return sources, nil
}

func (r *LibraryRepo) GetImageByItemAndType(ctx context.Context, itemID, imageType string, index int) (*ImageRecord, error) {
	itemID = guid.Normalize(itemID)
	var (
		rec      ImageRecord
		w, h     sql.NullInt64
		blurhash sql.NullString
	)
	err := r.store.Reader.QueryRowContext(ctx, `
		SELECT item_id, image_type, image_index, path, tag, width, height, blurhash
		FROM item_images
		WHERE item_id = ? AND lower(image_type) = lower(?) AND image_index = ?`,
		itemID, imageType, index,
	).Scan(&rec.ItemID, &rec.ImageType, &rec.ImageIndex, &rec.Path, &rec.Tag, &w, &h, &blurhash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Width = int(w.Int64)
	rec.Height = int(h.Int64)
	rec.Blurhash = blurhash.String
	return &rec, nil
}

// --- Local Extras ---

// GetItemExtras returns child extra items (trailers, special features, theme songs/videos)
// belonging to parentID, optionally filtered by extraTypes (case-insensitive).
func (r *LibraryRepo) GetItemExtras(ctx context.Context, serverID, userID, parentID string, extraTypes []string) ([]dto.BaseItemDto, error) {
	parentID = guid.Normalize(parentID)
	userID = guid.Normalize(userID)
	if parentID == "" {
		return []dto.BaseItemDto{}, nil
	}

	var (
		joins string
		args  []any
	)
	selectCols := `
		i.id, i.library_id, i.parent_id, i.series_id, i.season_id,
		i.type, i.media_type, i.is_folder, i.is_strm,
		i.name, i.original_title, i.sort_name,
		i.index_number, i.parent_index_number, i.production_year,
		i.premiere_date, i.end_date, i.community_rating, i.critic_rating, i.official_rating,
		i.runtime_ticks, i.container, i.path, i.file_size, i.file_mtime,
		i.etag, i.extra_json, i.date_created, i.date_modified`
	if userID != "" {
		joins = `LEFT JOIN user_item_data u ON u.item_id = i.id AND u.user_id = ?`
		selectCols += `, COALESCE(u.played, 0), COALESCE(u.play_count, 0), COALESCE(u.playback_position_ticks, 0), COALESCE(u.is_favorite, 0), u.likes, u.last_played_date`
		args = append(args, userID)
	}

	where := []string{
		`i.parent_id = ?`,
		`i.extra_type != ''`,
	}
	args = append(args, parentID)

	if len(extraTypes) > 0 {
		ph := make([]string, len(extraTypes))
		for idx, et := range extraTypes {
			ph[idx] = "?"
			args = append(args, strings.ToLower(strings.TrimSpace(et)))
		}
		where = append(where, `i.extra_type IN (`+strings.Join(ph, ",")+`)`)
	}

	querySQL := `SELECT ` + selectCols + ` FROM items i ` + joins + ` WHERE ` + strings.Join(where, " AND ") + ` ORDER BY i.sort_name ASC`
	rows, err := r.store.Reader.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("get item extras: %w", err)
	}
	defer rows.Close()

	var recs []ItemRecord
	var uds []*dto.UserItemDataDto
	for rows.Next() {
		rec, ud, err := scanItemRow(rows, userID != "")
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
		uds = append(uds, ud)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return []dto.BaseItemDto{}, nil
	}
	return r.hydrateDTOs(ctx, recs, uds, serverID, userID, []string{"MediaSources", "MediaStreams", "Path"}, true)
}

// --- Hydration & Internal Helpers ---

func chunkStrings(items []string, size int) [][]string {
	if size <= 0 || len(items) == 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}

type imageTagsSummary struct {
	primary   string
	allTags   map[string]string
	backdrops []string
	chapters  map[int]string
}

func (r *LibraryRepo) loadImageTagsBatch(ctx context.Context, itemIDs []string) (map[string]*imageTagsSummary, error) {
	out := make(map[string]*imageTagsSummary, len(itemIDs))
	if len(itemIDs) == 0 {
		return out, nil
	}
	for _, chunk := range chunkStrings(itemIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			ph[i] = "?"
			args[i] = id
		}
		rows, err := r.store.Reader.QueryContext(ctx,
			`SELECT item_id, image_type, image_index, tag FROM item_images WHERE item_id IN (`+strings.Join(ph, ",")+`) ORDER BY image_index ASC`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var itemID, imgType, tag string
			var idx int
			if err := rows.Scan(&itemID, &imgType, &idx, &tag); err != nil {
				rows.Close()
				return nil, err
			}
			sum := out[itemID]
			if sum == nil {
				sum = &imageTagsSummary{allTags: make(map[string]string)}
				out[itemID] = sum
			}
			if strings.EqualFold(imgType, "Backdrop") {
				sum.backdrops = append(sum.backdrops, tag)
			} else if strings.EqualFold(imgType, "Chapter") {
				if sum.chapters == nil {
					sum.chapters = make(map[int]string)
				}
				sum.chapters[idx] = tag
			} else {
				if idx == 0 {
					sum.allTags[imgType] = tag
				}
				if strings.EqualFold(imgType, "Primary") && idx == 0 {
					sum.primary = tag
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

type extraCounts struct {
	trailers int
	specials int
}

func (r *LibraryRepo) loadExtrasCountsBatch(ctx context.Context, parentIDs []string) (map[string]*extraCounts, error) {
	out := make(map[string]*extraCounts)
	for _, chunk := range chunkStrings(parentIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			ph[i] = "?"
			args[i] = id
		}
		rows, err := r.store.Reader.QueryContext(ctx, `
			SELECT parent_id, extra_type, COUNT(*)
			FROM items
			WHERE parent_id IN (`+strings.Join(ph, ",")+`)
			  AND extra_type != ''
			GROUP BY parent_id, extra_type`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pid, et string
			var cnt int
			if err := rows.Scan(&pid, &et, &cnt); err != nil {
				rows.Close()
				return nil, err
			}
			ec := out[pid]
			if ec == nil {
				ec = &extraCounts{}
				out[pid] = ec
			}
			switch strings.ToLower(strings.TrimSpace(et)) {
			case "trailer":
				ec.trailers += cnt
			case "themesong", "themevideo":
				// Theme media are counted separately from trailers/special features.
			default:
				ec.specials += cnt
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func (r *LibraryRepo) loadExtrasCountsBatchWithPolicy(
	ctx context.Context,
	parentIDs []string,
	p parentalPolicy,
	allowedLibraryIDs []string,
) (map[string]*extraCounts, error) {
	if allowedLibraryIDs == nil && !p.hasRestriction() {
		return r.loadExtrasCountsBatch(ctx, parentIDs)
	}
	out := make(map[string]*extraCounts)
	if len(parentIDs) == 0 || (allowedLibraryIDs != nil && len(allowedLibraryIDs) == 0) {
		return out, nil
	}

	childClauses, childArgs := buildLibraryAndPolicyWhere("i", allowedLibraryIDs, p)
	parentClauses, parentArgs := buildLibraryAndPolicyWhere("p", allowedLibraryIDs, p)

	var conds []string
	var policyArgs []any
	if len(childClauses) > 0 {
		conds = append(conds, childClauses...)
		policyArgs = append(policyArgs, childArgs...)
	}
	if len(parentClauses) > 0 {
		conds = append(conds, `(p.id IS NOT NULL AND `+strings.Join(parentClauses, " AND ")+`)`)
		policyArgs = append(policyArgs, parentArgs...)
	}
	extraSuffix := ""
	if len(conds) > 0 {
		extraSuffix = " AND " + strings.Join(conds, " AND ")
	}

	for _, chunk := range chunkStrings(parentIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+len(policyArgs))
		for i, id := range chunk {
			ph[i] = "?"
			args = append(args, id)
		}
		args = append(args, policyArgs...)
		rows, err := r.store.Reader.QueryContext(ctx, `
			SELECT i.parent_id, i.extra_type, COUNT(*)
			FROM items i
			LEFT JOIN items p ON p.id = i.parent_id
			WHERE i.parent_id IN (`+strings.Join(ph, ",")+`)
			  AND i.extra_type != ''`+extraSuffix+`
			GROUP BY i.parent_id, i.extra_type`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pid, et string
			var cnt int
			if err := rows.Scan(&pid, &et, &cnt); err != nil {
				rows.Close()
				return nil, err
			}
			ec := out[pid]
			if ec == nil {
				ec = &extraCounts{}
				out[pid] = ec
			}
			switch strings.ToLower(strings.TrimSpace(et)) {
			case "trailer":
				ec.trailers += cnt
			case "themesong", "themevideo":
				// Theme media are counted separately from trailers/special features.
			default:
				ec.specials += cnt
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

type containerPlayStats struct {
	childCount     int
	recursiveCount int
	unplayedCount  int
}

func (r *LibraryRepo) loadSeriesSeasonStatsBatch(ctx context.Context, userID string, seriesIDs, seasonIDs []string) (map[string]*containerPlayStats, error) {
	return r.loadSeriesSeasonStatsBatchWithPolicy(ctx, userID, seriesIDs, seasonIDs, parentalPolicy{}, nil)
}

func (r *LibraryRepo) loadSeriesSeasonStatsBatchWithPolicy(
	ctx context.Context,
	userID string,
	seriesIDs, seasonIDs []string,
	p parentalPolicy,
	allowedLibraryIDs []string,
) (map[string]*containerPlayStats, error) {
	out := make(map[string]*containerPlayStats, len(seriesIDs)+len(seasonIDs))
	if allowedLibraryIDs != nil && len(allowedLibraryIDs) == 0 {
		for _, id := range seriesIDs {
			out[id] = &containerPlayStats{}
		}
		for _, id := range seasonIDs {
			out[id] = &containerPlayStats{}
		}
		return out, nil
	}

	var extraConds []string
	var extraArgs []any
	if len(allowedLibraryIDs) > 0 {
		ph := make([]string, len(allowedLibraryIDs))
		for idx, lid := range allowedLibraryIDs {
			ph[idx] = "?"
			extraArgs = append(extraArgs, guid.Normalize(lid))
		}
		extraConds = append(extraConds, `i.library_id IN (`+strings.Join(ph, ",")+`)`)
	}
	if pClauses, pArgs := appendParentalPolicySQL("i", p); len(pClauses) > 0 {
		extraConds = append(extraConds, pClauses...)
		extraArgs = append(extraArgs, pArgs...)
	}
	extraSuffix := ""
	if len(extraConds) > 0 {
		extraSuffix = " AND " + strings.Join(extraConds, " AND ")
	}

	for _, chunk := range chunkStrings(seriesIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+len(extraArgs))
		for i, id := range chunk {
			ph[i] = "?"
			args = append(args, id)
			out[id] = &containerPlayStats{}
		}
		inClause := strings.Join(ph, ",")

		// Direct season count per series (respecting library and parental policy)
		seasonQueryArgs := append([]any(nil), args...)
		seasonQueryArgs = append(seasonQueryArgs, extraArgs...)
		sRows, err := r.store.Reader.QueryContext(ctx,
			`SELECT i.series_id, COUNT(*) FROM items i WHERE i.type = 'Season' AND i.extra_type = '' AND i.series_id IN (`+inClause+`)`+extraSuffix+` GROUP BY i.series_id`,
			seasonQueryArgs...,
		)
		if err != nil {
			return nil, err
		}
		for sRows.Next() {
			var sid string
			var cnt int
			if err := sRows.Scan(&sid, &cnt); err != nil {
				sRows.Close()
				return nil, err
			}
			if st := out[sid]; st != nil {
				st.childCount = cnt
			}
		}
		if err := sRows.Err(); err != nil {
			sRows.Close()
			return nil, err
		}
		sRows.Close()

		// Episode total & unplayed count per series (respecting library and parental policy)
		epArgs := make([]any, 0, 1+len(chunk)+len(extraArgs))
		epArgs = append(epArgs, userID)
		epArgs = append(epArgs, args...)
		epArgs = append(epArgs, extraArgs...)
		epRows, err := r.store.Reader.QueryContext(ctx,
			`SELECT i.series_id, COUNT(*), SUM(CASE WHEN COALESCE(u.played, 0) = 0 THEN 1 ELSE 0 END)
			 FROM items i
			 LEFT JOIN user_item_data u ON u.item_id = i.id AND u.user_id = ?
			 WHERE i.type = 'Episode' AND i.extra_type = '' AND i.series_id IN (`+inClause+`)`+extraSuffix+`
			 GROUP BY i.series_id`,
			epArgs...,
		)
		if err != nil {
			return nil, err
		}
		for epRows.Next() {
			var sid string
			var total, unplayed int
			if err := epRows.Scan(&sid, &total, &unplayed); err != nil {
				epRows.Close()
				return nil, err
			}
			if st := out[sid]; st != nil {
				st.recursiveCount = total
				st.unplayedCount = unplayed
			}
		}
		if err := epRows.Err(); err != nil {
			epRows.Close()
			return nil, err
		}
		epRows.Close()
	}

	for _, chunk := range chunkStrings(seasonIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		epArgs := make([]any, 0, 1+len(chunk)+len(extraArgs))
		epArgs = append(epArgs, userID)
		for i, id := range chunk {
			ph[i] = "?"
			epArgs = append(epArgs, id)
			out[id] = &containerPlayStats{}
		}
		epArgs = append(epArgs, extraArgs...)
		inClause := strings.Join(ph, ",")

		epRows, err := r.store.Reader.QueryContext(ctx,
			`SELECT i.season_id, COUNT(*), SUM(CASE WHEN COALESCE(u.played, 0) = 0 THEN 1 ELSE 0 END)
			 FROM items i
			 LEFT JOIN user_item_data u ON u.item_id = i.id AND u.user_id = ?
			 WHERE i.type = 'Episode' AND i.extra_type = '' AND i.season_id IN (`+inClause+`)`+extraSuffix+`
			 GROUP BY i.season_id`,
			epArgs...,
		)
		if err != nil {
			return nil, err
		}
		for epRows.Next() {
			var sid string
			var total, unplayed int
			if err := epRows.Scan(&sid, &total, &unplayed); err != nil {
				epRows.Close()
				return nil, err
			}
			if st := out[sid]; st != nil {
				st.childCount = total
				st.recursiveCount = total
				st.unplayedCount = unplayed
			}
		}
		if err := epRows.Err(); err != nil {
			epRows.Close()
			return nil, err
		}
		epRows.Close()
	}

	return out, nil
}

func (r *LibraryRepo) hydrateDTOs(ctx context.Context, recs []ItemRecord, uds []*dto.UserItemDataDto, serverID, userID string, fields []string, fullDetail bool) ([]dto.BaseItemDto, error) {
	return r.hydrateDTOsWithPolicy(ctx, recs, uds, serverID, userID, fields, fullDetail, parentalPolicy{}, nil)
}

func (r *LibraryRepo) hydrateDTOsWithPolicy(
	ctx context.Context,
	recs []ItemRecord,
	uds []*dto.UserItemDataDto,
	serverID, userID string,
	fields []string,
	fullDetail bool,
	p parentalPolicy,
	allowedLibraryIDs []string,
) ([]dto.BaseItemDto, error) {
	if len(recs) == 0 {
		return []dto.BaseItemDto{}, nil
	}
	fieldSet := make(map[string]bool, len(fields))
	for _, f := range fields {
		fieldSet[strings.ToLower(strings.TrimSpace(f))] = true
	}
	wantOverview := fullDetail || fieldSet["overview"]
	wantPath := fullDetail || fieldSet["path"]
	wantProviderIDs := fullDetail || fieldSet["providerids"]
	wantGenres := fullDetail || fieldSet["genres"]
	wantStudios := fullDetail || fieldSet["studios"]
	wantPeople := fullDetail || fieldSet["people"]
	wantMediaSources := fullDetail || fieldSet["mediasources"] || fieldSet["mediastreams"]

	ids := make([]string, len(recs))
	imgIDSet := make(map[string]struct{}, len(recs)*2)
	imgIDs := make([]string, 0, len(recs)*2)
	var seriesIDs, seasonIDs []string

	for i, rec := range recs {
		ids[i] = rec.ID
		if _, ok := imgIDSet[rec.ID]; !ok {
			imgIDSet[rec.ID] = struct{}{}
			imgIDs = append(imgIDs, rec.ID)
		}
		switch strings.ToLower(rec.Type) {
		case "series":
			seriesIDs = append(seriesIDs, rec.ID)
		case "season":
			seasonIDs = append(seasonIDs, rec.ID)
			parentRef := rec.SeriesID
			if parentRef == "" {
				parentRef = rec.ParentID
			}
			if parentRef != "" {
				if _, ok := imgIDSet[parentRef]; !ok {
					imgIDSet[parentRef] = struct{}{}
					imgIDs = append(imgIDs, parentRef)
				}
			}
		case "episode":
			if rec.SeriesID != "" {
				if _, ok := imgIDSet[rec.SeriesID]; !ok {
					imgIDSet[rec.SeriesID] = struct{}{}
					imgIDs = append(imgIDs, rec.SeriesID)
				}
			}
		}
	}

	imgMap, err := r.loadImageTagsBatch(ctx, imgIDs)
	if err != nil {
		return nil, err
	}

	genresMap, studiosMap, tagsMap, err := r.loadTaxonomiesBatch(ctx, ids)
	if err != nil {
		return nil, err
	}

	var statsMap map[string]*containerPlayStats
	if len(seriesIDs) > 0 || len(seasonIDs) > 0 {
		statsMap, err = r.loadSeriesSeasonStatsBatchWithPolicy(ctx, userID, seriesIDs, seasonIDs, p, allowedLibraryIDs)
		if err != nil {
			return nil, err
		}
	}

	var peopleMap map[string][]dto.BaseItemPerson
	if wantPeople {
		peopleMap, err = r.loadPeopleBatch(ctx, ids)
		if err != nil {
			return nil, err
		}
	}

	var extrasMap map[string]*extraCounts
	if fullDetail {
		extrasMap, err = r.loadExtrasCountsBatchWithPolicy(ctx, ids, p, allowedLibraryIDs)
		if err != nil {
			return nil, err
		}
	}

	var mediaSourcesMap map[string][]MediaSourceRecord
	if wantMediaSources {
		mediaSourcesMap, err = r.loadMediaSourcesBatch(ctx, ids)
		if err != nil {
			return nil, err
		}
	}

	var userCanDownload, userCanDelete bool
	if uid := guid.Normalize(userID); uid != "" {
		var isAdmin int
		var polRaw string
		if err := r.store.Reader.QueryRowContext(ctx,
			`SELECT is_admin, COALESCE(policy_json, '{}') FROM users WHERE id = ? OR id = ? LIMIT 1`,
			uid, strings.TrimSpace(userID),
		).Scan(&isAdmin, &polRaw); err == nil {
			var up dto.UserPolicy
			_ = json.Unmarshal([]byte(polRaw), &up)
			if isAdmin == 1 || up.IsAdministrator {
				userCanDownload = true
				userCanDelete = true
			} else {
				userCanDownload = up.EnableContentDownloading
				userCanDelete = up.EnableContentDeletion
			}
		}
	}

	dtos := make([]dto.BaseItemDto, len(recs))
	for i, rec := range recs {
		created := time.Unix(rec.DateCreated, 0).UTC()
		d := dto.BaseItemDto{
			Name:                    rec.Name,
			OriginalTitle:           rec.OriginalTitle,
			ServerId:                serverID,
			Id:                      rec.ID,
			Etag:                    rec.Etag,
			DateCreated:             &created,
			Container:               rec.Container,
			SortName:                rec.SortName,
			OfficialRating:          rec.OfficialRating,
			CommunityRating:         rec.CommunityRating,
			CriticRating:            rec.CriticRating,
			RunTimeTicks:            rec.RuntimeTicks,
			ProductionYear:          rec.ProductionYear,
			IndexNumber:             rec.IndexNumber,
			ParentIndexNumber:       rec.ParentIndexNumber,
			IsFolder:                rec.IsFolder,
			ParentId:                rec.ParentID,
			Type:                    rec.Type,
			MediaType:               rec.MediaType,
			ExtraType:               rec.Extra.ExtraType,
			Status:                  rec.Extra.Status,
			CanDownload:             userCanDownload && !rec.IsFolder && rec.Path != "",
			CanDelete:               userCanDelete,
			CollectionType:          rec.Extra.CollectionType,
			SeriesId:                rec.SeriesID,
			SeriesName:              rec.Extra.SeriesName,
			SeasonId:                rec.SeasonID,
			SeasonName:              rec.Extra.SeasonName,
			Album:                   rec.Extra.Album,
			AlbumId:                 rec.Extra.AlbumID,
			AlbumArtist:             rec.Extra.AlbumArtist,
			Artists:                 rec.Extra.Artists,
			PrimaryImageAspectRatio: rec.Extra.PrimaryImageAspectRatio,
			UserData:                uds[i],
			ImageTags:               map[string]string{},
			BackdropImageTags:       []string{},
			LocationType:            "FileSystem",
		}
		if len(rec.Extra.Artists) > 0 {
			artistItems := make([]dto.NameIdPair, 0, len(rec.Extra.Artists))
			for _, a := range rec.Extra.Artists {
				if name := strings.TrimSpace(a); name != "" {
					artistItems = append(artistItems, dto.NameIdPair{
						Name: name,
						Id:   deterministicArtistID(name),
					})
				}
			}
			if len(artistItems) > 0 {
				d.ArtistItems = artistItems
			}
		}
		if aa := strings.TrimSpace(rec.Extra.AlbumArtist); aa != "" {
			d.AlbumArtists = []dto.NameIdPair{{
				Name: aa,
				Id:   deterministicArtistID(aa),
			}}
		}
		if ec, ok := extrasMap[rec.ID]; ok && ec != nil {
			d.LocalTrailerCount = ec.trailers
			d.SpecialFeatureCount = ec.specials
		}
		if rec.PremiereDate != nil && *rec.PremiereDate > 0 {
			pt := time.Unix(*rec.PremiereDate, 0).UTC()
			d.PremiereDate = &pt
		}
		if wantOverview {
			d.Overview = rec.Extra.Overview
			d.Taglines = rec.Extra.Taglines
		}
		if wantPath {
			d.Path = rec.Path
		}
		if wantProviderIDs && len(rec.Extra.ProviderIDs) > 0 {
			d.ProviderIds = rec.Extra.ProviderIDs
		}
		if len(rec.Extra.Chapters) > 0 {
			chapters := make([]dto.ChapterInfo, len(rec.Extra.Chapters))
			var chapterTags map[int]string
			if img, ok := imgMap[rec.ID]; ok && img != nil {
				chapterTags = img.chapters
			}
			for idx, ch := range rec.Extra.Chapters {
				chapters[idx] = dto.ChapterInfo{
					StartPositionTicks: ch.StartPositionTicks,
					Name:               ch.Name,
					ImageTag:           chapterTags[idx],
					MarkerType:         ch.MarkerType,
				}
			}
			d.Chapters = chapters
		}
		if img, ok := imgMap[rec.ID]; ok {
			d.ImageTags = img.allTags
			if len(img.backdrops) > 0 {
				d.BackdropImageTags = img.backdrops
			}
		}
		if strings.EqualFold(rec.Type, "Season") || strings.EqualFold(rec.Type, "Episode") {
			parentRef := rec.SeriesID
			if parentRef == "" && strings.EqualFold(rec.Type, "Season") {
				parentRef = rec.ParentID
			}
			if parentRef != "" {
				if pImg, ok := imgMap[parentRef]; ok {
					if pImg.primary != "" {
						d.SeriesPrimaryImageTag = pImg.primary
					}
					if len(pImg.backdrops) > 0 {
						d.ParentBackdropItemId = parentRef
						d.ParentBackdropImageTags = pImg.backdrops
					}
				}
			}
		}
		if st, ok := statsMap[rec.ID]; ok && st != nil {
			cc := st.childCount
			rc := st.recursiveCount
			d.ChildCount = &cc
			d.RecursiveItemCount = &rc
			if userID != "" {
				if d.UserData == nil {
					d.UserData = &dto.UserItemDataDto{Key: rec.ID}
				}
				unplayed := st.unplayedCount
				d.UserData.UnplayedItemCount = &unplayed
				if st.recursiveCount > 0 {
					pct := float64(st.recursiveCount-st.unplayedCount) * 100.0 / float64(st.recursiveCount)
					d.UserData.PlayedPercentage = &pct
				}
			}
		}
		if ts := tagsMap[rec.ID]; len(ts) > 0 {
			d.Tags = ts
		}
		if wantGenres {
			if gs := genresMap[rec.ID]; len(gs) > 0 {
				d.GenreItems = gs
				d.Genres = make([]string, len(gs))
				for idx, g := range gs {
					d.Genres[idx] = g.Name
				}
			}
		}
		if wantStudios {
			if ss := studiosMap[rec.ID]; len(ss) > 0 {
				d.Studios = ss
			}
		}
		if wantPeople {
			if ps := peopleMap[rec.ID]; len(ps) > 0 {
				d.People = ps
			}
		}
		if wantMediaSources {
			if srcs := mediaSourcesMap[rec.ID]; len(srcs) > 0 {
				d.MediaSources = MediaSourceRecordsToDTO(srcs)
				if len(d.MediaSources) > 0 && len(d.MediaSources[0].MediaStreams) > 0 {
					d.MediaStreams = d.MediaSources[0].MediaStreams
				}
			}
		}
		dtos[i] = d
	}
	return dtos, nil
}

func (r *LibraryRepo) loadMediaSourcesBatch(ctx context.Context, itemIDs []string) (map[string][]MediaSourceRecord, error) {
	out := make(map[string][]MediaSourceRecord)
	if len(itemIDs) == 0 {
		return out, nil
	}
	type srcRef struct {
		itemID string
		idx    int
	}
	for _, chunk := range chunkStrings(itemIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			ph[i] = "?"
			args[i] = id
		}
		inClause := strings.Join(ph, ",")

		rows, err := r.store.Reader.QueryContext(ctx, `
			SELECT id, item_id, name, path, protocol, container, COALESCE(size,0), COALESCE(bitrate,0),
			       COALESCE(runtime_ticks,0), is_remote, supports_direct_play, supports_direct_stream,
			       supports_transcoding, extra_json
			FROM item_media_sources
			WHERE item_id IN (`+inClause+`)
			ORDER BY rowid ASC`, args...)
		if err != nil {
			return nil, err
		}

		srcIndex := make(map[string]srcRef)
		for rows.Next() {
			var (
				s                MediaSourceRecord
				container        sql.NullString
				isRem, dp, ds, tc int
			)
			if err := rows.Scan(&s.ID, &s.ItemID, &s.Name, &s.Path, &s.Protocol, &container,
				&s.Size, &s.Bitrate, &s.RuntimeTicks, &isRem, &dp, &ds, &tc, &s.ExtraJSON); err != nil {
				rows.Close()
				return nil, err
			}
			s.Container = container.String
			s.IsRemote = isRem == 1
			s.SupportsDirectPlay = dp == 1
			s.SupportsDirectStream = ds == 1
			s.SupportsTranscoding = tc == 1
			list := out[s.ItemID]
			srcIndex[s.ID] = srcRef{itemID: s.ItemID, idx: len(list)}
			out[s.ItemID] = append(list, s)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		if len(srcIndex) == 0 {
			continue
		}

		sRows, err := r.store.Reader.QueryContext(ctx, `
			SELECT media_source_id, item_id, stream_index, stream_type, codec, language, sub_variant,
			       display_title, title, COALESCE(width,0), COALESCE(height,0), video_range, audio_layout,
			       COALESCE(channels,0), COALESCE(sample_rate,0), COALESCE(bitrate,0),
			       is_default, is_forced, is_external, path
			FROM item_media_streams
			WHERE item_id IN (`+inClause+`)
			ORDER BY stream_index ASC`, args...)
		if err != nil {
			return nil, err
		}
		for sRows.Next() {
			var (
				st                                                           MediaStreamRecord
				codec, lang, subVar, dispTitle, title, vRange, aLayout, path sql.NullString
				isDef, isForced, isExt                                       int
			)
			if err := sRows.Scan(&st.MediaSourceID, &st.ItemID, &st.StreamIndex, &st.StreamType,
				&codec, &lang, &subVar, &dispTitle, &title, &st.Width, &st.Height, &vRange, &aLayout,
				&st.Channels, &st.SampleRate, &st.Bitrate, &isDef, &isForced, &isExt, &path); err != nil {
				sRows.Close()
				return nil, err
			}
			st.Codec = codec.String
			st.Language = lang.String
			st.SubVariant = subVar.String
			st.DisplayTitle = dispTitle.String
			st.Title = title.String
			st.VideoRange = vRange.String
			st.AudioLayout = aLayout.String
			st.IsDefault = isDef == 1
			st.IsForced = isForced == 1
			st.IsExternal = isExt == 1
			st.Path = path.String

			if ref, ok := srcIndex[st.MediaSourceID]; ok {
				out[ref.itemID][ref.idx].Streams = append(out[ref.itemID][ref.idx].Streams, st)
			}
		}
		if err := sRows.Err(); err != nil {
			sRows.Close()
			return nil, err
		}
		sRows.Close()
	}
	for itemID := range out {
		for i := range out[itemID] {
			applyStreamMetaFromExtraJSON(out[itemID][i].ExtraJSON, out[itemID][i].Streams)
		}
	}
	return out, nil
}

func (r *LibraryRepo) loadTaxonomiesBatch(ctx context.Context, itemIDs []string) (map[string][]dto.NameIdPair, map[string][]dto.NameIdPair, map[string][]string, error) {
	genres := make(map[string][]dto.NameIdPair)
	studios := make(map[string][]dto.NameIdPair)
	tags := make(map[string][]string)
	if len(itemIDs) == 0 {
		return genres, studios, tags, nil
	}
	for _, chunk := range chunkStrings(itemIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			ph[i] = "?"
			args[i] = id
		}
		rows, err := r.store.Reader.QueryContext(ctx, `
			SELECT it.item_id, t.kind, t.id, t.name
			FROM item_taxonomies it
			JOIN taxonomies t ON t.id = it.taxonomy_id
			WHERE it.item_id IN (`+strings.Join(ph, ",")+`)
			ORDER BY t.sort_name ASC`, args...)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var itemID, kind, id, name string
			if err := rows.Scan(&itemID, &kind, &id, &name); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			pair := dto.NameIdPair{Id: id, Name: name}
			switch strings.ToLower(kind) {
			case "genre":
				genres[itemID] = append(genres[itemID], pair)
			case "studio":
				studios[itemID] = append(studios[itemID], pair)
			case "tag":
				tags[itemID] = append(tags[itemID], name)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		rows.Close()
	}
	return genres, studios, tags, nil
}

// GetTaxonomiesByItemID returns persisted genre, studio, and tag names for itemID.
func (r *LibraryRepo) GetTaxonomiesByItemID(ctx context.Context, itemID string) (genres, studios, tags []string, err error) {
	itemID = guid.Normalize(itemID)
	rows, err := r.store.Reader.QueryContext(ctx, `
		SELECT t.kind, t.name
		FROM item_taxonomies it
		JOIN taxonomies t ON t.id = it.taxonomy_id
		WHERE it.item_id = ?
		ORDER BY t.sort_name ASC`, itemID)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return nil, nil, nil, err
		}
		switch strings.ToLower(kind) {
		case "genre":
			genres = append(genres, name)
		case "studio":
			studios = append(studios, name)
		case "tag":
			tags = append(tags, name)
		}
	}
	return genres, studios, tags, rows.Err()
}

// GetPeopleByItemID returns all people associated with itemID (including PrimaryImageTag if present).
func (r *LibraryRepo) GetPeopleByItemID(ctx context.Context, itemID string) ([]dto.BaseItemPerson, error) {
	itemID = guid.Normalize(itemID)
	m, err := r.loadPeopleBatch(ctx, []string{itemID})
	if err != nil {
		return nil, err
	}
	return m[itemID], nil
}

func (r *LibraryRepo) loadPeopleBatch(ctx context.Context, itemIDs []string) (map[string][]dto.BaseItemPerson, error) {
	out := make(map[string][]dto.BaseItemPerson)
	if len(itemIDs) == 0 {
		return out, nil
	}
	for _, chunk := range chunkStrings(itemIDs, sqliteInChunkSize) {
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			ph[i] = "?"
			args[i] = id
		}
		rows, err := r.store.Reader.QueryContext(ctx, `
			SELECT ip.item_id, p.id, p.name, ip.role, ip.person_type, COALESCE(img.tag, '')
			FROM item_people ip
			JOIN people p ON p.id = ip.person_id
			LEFT JOIN item_images img ON img.item_id = p.id AND LOWER(img.image_type) = 'primary' AND img.image_index = 0
			WHERE ip.item_id IN (`+strings.Join(ph, ",")+`)
			ORDER BY ip.sort_order ASC`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var itemID, id, name, pType, primaryTag string
			var role sql.NullString
			if err := rows.Scan(&itemID, &id, &name, &role, &pType, &primaryTag); err != nil {
				rows.Close()
				return nil, err
			}
			out[itemID] = append(out[itemID], dto.BaseItemPerson{
				Id:              id,
				Name:            name,
				Role:            role.String,
				Type:            pType,
				PrimaryImageTag: primaryTag,
			})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func deterministicArtistID(name string) string {
	sum := sha256.Sum256([]byte("musicartist:" + strings.ToLower(strings.TrimSpace(name))))
	return hex.EncodeToString(sum[:16])
}

type streamTechMeta struct {
	VideoRangeType     string   `json:"video_range_type,omitempty"`
	BitDepth           int      `json:"bit_depth,omitempty"`
	Profile            string   `json:"profile,omitempty"`
	Level              *float64 `json:"level,omitempty"`
	AverageFrameRate   *float64 `json:"avg_fps,omitempty"`
	AspectRatio        string   `json:"aspect_ratio,omitempty"`
	AudioSpatialFormat string   `json:"spatial_format,omitempty"`
}

func (m streamTechMeta) isEmpty() bool {
	return m.VideoRangeType == "" &&
		m.BitDepth == 0 &&
		m.Profile == "" &&
		m.Level == nil &&
		m.AverageFrameRate == nil &&
		m.AspectRatio == "" &&
		m.AudioSpatialFormat == ""
}

func mergeStreamMetaIntoExtraJSON(existingJSON string, streams []MediaStreamRecord) string {
	metaMap := make(map[string]streamTechMeta)
	for _, st := range streams {
		m := streamTechMeta{
			VideoRangeType:     st.VideoRangeType,
			BitDepth:           st.BitDepth,
			Profile:            st.Profile,
			Level:              st.Level,
			AverageFrameRate:   st.AverageFrameRate,
			AspectRatio:        st.AspectRatio,
			AudioSpatialFormat: st.AudioSpatialFormat,
		}
		if !m.isEmpty() {
			metaMap[strconv.Itoa(st.StreamIndex)] = m
		}
	}
	base := strings.TrimSpace(existingJSON)
	if base == "" {
		base = "{}"
	}
	if len(metaMap) == 0 {
		return base
	}
	obj := make(map[string]any)
	_ = json.Unmarshal([]byte(base), &obj)
	obj["stream_meta"] = metaMap
	encoded, err := json.Marshal(obj)
	if err != nil {
		return base
	}
	return string(encoded)
}

func applyStreamMetaFromExtraJSON(extraJSON string, streams []MediaStreamRecord) {
	if len(streams) == 0 || strings.TrimSpace(extraJSON) == "" || extraJSON == "{}" {
		return
	}
	var env struct {
		StreamMeta map[string]streamTechMeta `json:"stream_meta"`
	}
	if err := json.Unmarshal([]byte(extraJSON), &env); err != nil || len(env.StreamMeta) == 0 {
		return
	}
	for i := range streams {
		m, ok := env.StreamMeta[strconv.Itoa(streams[i].StreamIndex)]
		if !ok {
			continue
		}
		if streams[i].VideoRangeType == "" {
			streams[i].VideoRangeType = m.VideoRangeType
		}
		if streams[i].BitDepth == 0 {
			streams[i].BitDepth = m.BitDepth
		}
		if streams[i].Profile == "" {
			streams[i].Profile = m.Profile
		}
		if streams[i].Level == nil && m.Level != nil {
			v := *m.Level
			streams[i].Level = &v
		}
		if streams[i].AverageFrameRate == nil && m.AverageFrameRate != nil {
			v := *m.AverageFrameRate
			streams[i].AverageFrameRate = &v
		}
		if streams[i].AspectRatio == "" {
			streams[i].AspectRatio = m.AspectRatio
		}
		if streams[i].AudioSpatialFormat == "" {
			streams[i].AudioSpatialFormat = m.AudioSpatialFormat
		}
	}
}

func inferVideoRangeType(videoRange string) string {
	switch strings.ToLower(strings.TrimSpace(videoRange)) {
	case "dolbyvision", "dovi":
		return "DOVI"
	case "doviwithhdr10":
		return "DOVIWithHDR10"
	case "hdr10plus", "hdr10+":
		return "HDR10Plus"
	case "hdr10":
		return "HDR10"
	case "hlg":
		return "HLG"
	case "sdr":
		return "SDR"
	default:
		return strings.TrimSpace(videoRange)
	}
}

// MediaSourceRecordsToDTO converts MediaSourceRecord slices into Emby DTOs
// and populates base DefaultAudioStreamIndex (first IsDefault audio -> else first audio)
// and DefaultSubtitleStreamIndex (first IsDefault subtitle).
func MediaSourceRecordsToDTO(srcs []MediaSourceRecord) []dto.MediaSourceInfo {
	out := make([]dto.MediaSourceInfo, len(srcs))
	for i, s := range srcs {
		streams := make([]dto.MediaStream, len(s.Streams))
		var defaultAudioIdx, firstAudioIdx, defaultSubIdx *int
		for j, st := range s.Streams {
			videoRangeType := st.VideoRangeType
			if videoRangeType == "" && strings.EqualFold(st.StreamType, "Video") && st.VideoRange != "" {
				videoRangeType = inferVideoRangeType(st.VideoRange)
			}
			spatialFmt := st.AudioSpatialFormat
			if spatialFmt == "" && strings.EqualFold(st.StreamType, "Audio") && strings.Contains(strings.ToLower(st.AudioLayout), "atmos") {
				spatialFmt = "DolbyAtmos"
			}
			streams[j] = dto.MediaStream{
				Codec:              st.Codec,
				Language:           st.Language,
				Title:              st.Title,
				DisplayTitle:       st.DisplayTitle,
				BitRate:            st.Bitrate,
				BitDepth:           st.BitDepth,
				Channels:           st.Channels,
				ChannelLayout:      st.AudioLayout,
				AudioSpatialFormat: spatialFmt,
				SampleRate:         st.SampleRate,
				Height:             st.Height,
				Width:              st.Width,
				AspectRatio:        st.AspectRatio,
				AverageFrameRate:   st.AverageFrameRate,
				Profile:            st.Profile,
				Level:              st.Level,
				VideoRange:         st.VideoRange,
				VideoRangeType:     videoRangeType,
				IsDefault:          st.IsDefault,
				IsForced:           st.IsForced,
				IsExternal:         st.IsExternal,
				Type:               st.StreamType,
				Index:              st.StreamIndex,
				Path:               st.Path,
				SubVariant:         st.SubVariant,
			}
			switch {
			case strings.EqualFold(st.StreamType, "Audio"):
				idx := st.StreamIndex
				if firstAudioIdx == nil {
					firstAudioIdx = &idx
				}
				if st.IsDefault && defaultAudioIdx == nil {
					defaultAudioIdx = &idx
				}
			case strings.EqualFold(st.StreamType, "Subtitle"):
				if st.IsDefault && defaultSubIdx == nil {
					idx := st.StreamIndex
					defaultSubIdx = &idx
				}
			}
		}
		if defaultAudioIdx == nil {
			defaultAudioIdx = firstAudioIdx
		}
		out[i] = dto.MediaSourceInfo{
			Protocol:                   s.Protocol,
			Id:                         s.ID,
			Path:                       s.Path,
			Type:                       "Default",
			Container:                  s.Container,
			Size:                       s.Size,
			Name:                       s.Name,
			IsRemote:                   s.IsRemote,
			RunTimeTicks:               s.RuntimeTicks,
			Bitrate:                    s.Bitrate,
			SupportsTranscoding:        s.SupportsTranscoding,
			SupportsDirectStream:       s.SupportsDirectStream,
			SupportsDirectPlay:         s.SupportsDirectPlay,
			MediaStreams:               streams,
			DefaultAudioStreamIndex:    defaultAudioIdx,
			DefaultSubtitleStreamIndex: defaultSubIdx,
		}
	}
	return out
}

func buildOrderBy(sortBy []string, sortOrder string, ftsActive, hasUser bool) string {
	dir := "ASC"
	if strings.EqualFold(sortOrder, "Descending") || strings.EqualFold(sortOrder, "DESC") {
		dir = "DESC"
	}
	if len(sortBy) == 0 {
		if ftsActive {
			return `ORDER BY bm25(item_search_fts, 0, 10.0, 5.0, 3.0, 2.0, 1.0) ASC`
		}
		return `ORDER BY i.sort_key ` + dir
	}
	const maxOrderByTerms = 16
	var parts []string
	seen := make(map[string]struct{}, min(len(sortBy)*2, maxOrderByTerms))
	addTerm := func(term string) bool {
		if len(parts) >= maxOrderByTerms {
			return false
		}
		if _, dup := seen[term]; !dup {
			seen[term] = struct{}{}
			parts = append(parts, term)
		}
		return len(parts) < maxOrderByTerms
	}
	for _, s := range sortBy {
		if len(parts) >= maxOrderByTerms {
			break
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "sortname", "name":
			addTerm("i.sort_key " + dir)
		case "datecreated":
			addTerm("i.date_created " + dir)
		case "premieredate", "productionyear":
			if addTerm("COALESCE(i.premiere_date, 0) " + dir) {
				addTerm("COALESCE(i.production_year, 0) " + dir)
			}
		case "communityrating":
			addTerm("COALESCE(i.community_rating, 0) " + dir)
		case "criticrating":
			addTerm("COALESCE(i.critic_rating, 0) " + dir)
		case "officialrating":
			if addTerm("i.parental_rating_value " + dir) {
				addTerm("lower(COALESCE(i.official_rating, '')) " + dir)
			}
		case "playcount":
			if hasUser {
				addTerm("COALESCE(u.play_count, 0) " + dir)
			} else {
				addTerm("i.sort_key " + dir)
			}
		case "runtime":
			addTerm("COALESCE(i.runtime_ticks, 0) " + dir)
		case "indexnumber":
			if addTerm("COALESCE(i.parent_index_number, 0) " + dir) {
				addTerm("COALESCE(i.index_number, 0) " + dir)
			}
		case "dateplayed":
			if hasUser {
				addTerm("COALESCE(u.last_played_date, 0) " + dir)
			} else {
				addTerm("i.date_modified " + dir)
			}
		case "random":
			addTerm("RANDOM()")
		}
	}
	if len(parts) == 0 {
		return `ORDER BY i.sort_key ` + dir
	}
	return "ORDER BY " + strings.Join(parts, ", ")
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanItemRecord(row rowScanner) (*ItemRecord, error) {
	var (
		rec                                                          ItemRecord
		parentID, seriesID, seasonID, mediaType, origTitle, offRate  sql.NullString
		container, path                                              sql.NullString
		isFolder, isStrm                                             int
		extraRaw                                                     string
	)
	err := row.Scan(
		&rec.ID, &rec.LibraryID, &parentID, &seriesID, &seasonID,
		&rec.Type, &mediaType, &isFolder, &isStrm,
		&rec.Name, &origTitle, &rec.SortName,
		&rec.IndexNumber, &rec.ParentIndexNumber, &rec.ProductionYear,
		&rec.PremiereDate, &rec.EndDate, &rec.CommunityRating, &rec.CriticRating, &offRate,
		&rec.RuntimeTicks, &container, &path, &rec.FileSize, &rec.FileMtime,
		&rec.Etag, &extraRaw, &rec.DateCreated, &rec.DateModified,
	)
	if err != nil {
		return nil, err
	}
	rec.ParentID = parentID.String
	rec.SeriesID = seriesID.String
	rec.SeasonID = seasonID.String
	rec.MediaType = mediaType.String
	rec.OriginalTitle = origTitle.String
	rec.OfficialRating = offRate.String
	rec.Container = container.String
	rec.Path = path.String
	rec.IsFolder = isFolder == 1
	rec.IsStrm = isStrm == 1
	_ = json.Unmarshal([]byte(extraRaw), &rec.Extra)
	return &rec, nil
}

func scanItemRow(rows *sql.Rows, hasUser bool) (ItemRecord, *dto.UserItemDataDto, error) {
	var (
		rec                                                         ItemRecord
		parentID, seriesID, seasonID, mediaType, origTitle, offRate sql.NullString
		container, path                                             sql.NullString
		isFolder, isStrm                                            int
		extraRaw                                                    string
	)
	if !hasUser {
		err := rows.Scan(
			&rec.ID, &rec.LibraryID, &parentID, &seriesID, &seasonID,
			&rec.Type, &mediaType, &isFolder, &isStrm,
			&rec.Name, &origTitle, &rec.SortName,
			&rec.IndexNumber, &rec.ParentIndexNumber, &rec.ProductionYear,
			&rec.PremiereDate, &rec.EndDate, &rec.CommunityRating, &rec.CriticRating, &offRate,
			&rec.RuntimeTicks, &container, &path, &rec.FileSize, &rec.FileMtime,
			&rec.Etag, &extraRaw, &rec.DateCreated, &rec.DateModified,
		)
		if err != nil {
			return rec, nil, err
		}
	} else {
		var (
			played, playCount, fav int
			pos                    int64
			likes                  sql.NullInt64
			lastPlayed             sql.NullInt64
		)
		err := rows.Scan(
			&rec.ID, &rec.LibraryID, &parentID, &seriesID, &seasonID,
			&rec.Type, &mediaType, &isFolder, &isStrm,
			&rec.Name, &origTitle, &rec.SortName,
			&rec.IndexNumber, &rec.ParentIndexNumber, &rec.ProductionYear,
			&rec.PremiereDate, &rec.EndDate, &rec.CommunityRating, &rec.CriticRating, &offRate,
			&rec.RuntimeTicks, &container, &path, &rec.FileSize, &rec.FileMtime,
			&rec.Etag, &extraRaw, &rec.DateCreated, &rec.DateModified,
			&played, &playCount, &pos, &fav, &likes, &lastPlayed,
		)
		if err != nil {
			return rec, nil, err
		}
		ud := &dto.UserItemDataDto{
			PlaybackPositionTicks: pos,
			PlayCount:             playCount,
			IsFavorite:            fav == 1,
			Played:                played == 1,
			Key:                   rec.ID,
		}
		if likes.Valid {
			liked := likes.Int64 != 0
			ud.Likes = &liked
		}
		if lastPlayed.Valid && lastPlayed.Int64 > 0 {
			t := time.Unix(lastPlayed.Int64, 0).UTC()
			ud.LastPlayedDate = &t
		}
		rec.ParentID = parentID.String
		rec.SeriesID = seriesID.String
		rec.SeasonID = seasonID.String
		rec.MediaType = mediaType.String
		rec.OriginalTitle = origTitle.String
		rec.OfficialRating = offRate.String
		rec.Container = container.String
		rec.Path = path.String
		rec.IsFolder = isFolder == 1
		rec.IsStrm = isStrm == 1
		_ = json.Unmarshal([]byte(extraRaw), &rec.Extra)
		return rec, ud, nil
	}

	rec.ParentID = parentID.String
	rec.SeriesID = seriesID.String
	rec.SeasonID = seasonID.String
	rec.MediaType = mediaType.String
	rec.OriginalTitle = origTitle.String
	rec.OfficialRating = offRate.String
	rec.Container = container.String
	rec.Path = path.String
	rec.IsFolder = isFolder == 1
	rec.IsStrm = isStrm == 1
	_ = json.Unmarshal([]byte(extraRaw), &rec.Extra)
	return rec, nil, nil
}

func scanItemRowWithTotal(rows *sql.Rows) (ItemRecord, *dto.UserItemDataDto, int, error) {
	var (
		rec                                                         ItemRecord
		parentID, seriesID, seasonID, mediaType, origTitle, offRate sql.NullString
		container, path                                             sql.NullString
		isFolder, isStrm                                            int
		extraRaw                                                    string
		played, playCount, fav                                      int
		pos                                                         int64
		likes                                                       sql.NullInt64
		lastPlayed                                                  sql.NullInt64
		totalCount                                                  int
	)
	err := rows.Scan(
		&rec.ID, &rec.LibraryID, &parentID, &seriesID, &seasonID,
		&rec.Type, &mediaType, &isFolder, &isStrm,
		&rec.Name, &origTitle, &rec.SortName,
		&rec.IndexNumber, &rec.ParentIndexNumber, &rec.ProductionYear,
		&rec.PremiereDate, &rec.EndDate, &rec.CommunityRating, &rec.CriticRating, &offRate,
		&rec.RuntimeTicks, &container, &path, &rec.FileSize, &rec.FileMtime,
		&rec.Etag, &extraRaw, &rec.DateCreated, &rec.DateModified,
		&played, &playCount, &pos, &fav, &likes, &lastPlayed,
		&totalCount,
	)
	if err != nil {
		return rec, nil, 0, err
	}
	ud := &dto.UserItemDataDto{
		PlaybackPositionTicks: pos,
		PlayCount:             playCount,
		IsFavorite:            fav == 1,
		Played:                played == 1,
		Key:                   rec.ID,
	}
	if likes.Valid {
		liked := likes.Int64 != 0
		ud.Likes = &liked
	}
	if lastPlayed.Valid && lastPlayed.Int64 > 0 {
		t := time.Unix(lastPlayed.Int64, 0).UTC()
		ud.LastPlayedDate = &t
	}
	rec.ParentID = parentID.String
	rec.SeriesID = seriesID.String
	rec.SeasonID = seasonID.String
	rec.MediaType = mediaType.String
	rec.OriginalTitle = origTitle.String
	rec.OfficialRating = offRate.String
	rec.Container = container.String
	rec.Path = path.String
	rec.IsFolder = isFolder == 1
	rec.IsStrm = isStrm == 1
	_ = json.Unmarshal([]byte(extraRaw), &rec.Extra)
	return rec, ud, totalCount, nil
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ChapterExtractionCandidate holds the minimal item info needed by the scheduled chapter extraction task.
type ChapterExtractionCandidate struct {
	ItemID    string
	MediaPath string
	Chapters  []ChapterRecord
}

// BIFCandidate holds the minimal item info needed by the scheduled BIF generation task.
type BIFCandidate struct {
	ItemID    string
	MediaPath string
}

// ListChapterExtractionCandidates returns all video items that have persisted chapters.
// Local non-remote, non-.strm media sources are prioritized ahead of remote/STRM sources.
func (r *LibraryRepo) ListChapterExtractionCandidates(ctx context.Context) ([]ChapterExtractionCandidate, error) {
	rows, err := r.store.Reader.QueryContext(ctx, `
		SELECT i.id,
		       COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), ''),
		       COALESCE(i.extra_json, '{}')
		FROM items i
		LEFT JOIN item_media_sources ms ON ms.item_id = i.id
		WHERE LOWER(COALESCE(i.media_type, '')) = 'video'
		  AND i.extra_json LIKE '%"chapters"%'
		ORDER BY i.id ASC,
		         CASE WHEN COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '') = '' THEN 1 ELSE 0 END ASC,
		         CASE WHEN COALESCE(ms.is_remote, i.is_strm, 0) != 0
		                   OR LOWER(COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '')) LIKE '%.strm'
		                   OR LOWER(COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '')) LIKE 'http://%'
		                   OR LOWER(COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '')) LIKE 'https://%'
		              THEN 1 ELSE 0 END ASC,
		         ms.rowid ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	seen := make(map[string]struct{})
	var out []ChapterExtractionCandidate
	for rows.Next() {
		var id, mediaPath, extraRaw string
		if err := rows.Scan(&id, &mediaPath, &extraRaw); err != nil {
			return nil, err
		}
		mediaPath = strings.TrimSpace(mediaPath)
		if mediaPath == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		var extra ItemExtra
		if extraRaw != "" && extraRaw != "{}" {
			_ = json.Unmarshal([]byte(extraRaw), &extra)
		}
		if len(extra.Chapters) == 0 {
			continue
		}
		out = append(out, ChapterExtractionCandidate{
			ItemID:    id,
			MediaPath: mediaPath,
			Chapters:  extra.Chapters,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListBIFCandidates returns all video items eligible for scheduled BIF preview generation.
// Local non-remote, non-.strm media sources are prioritized ahead of remote/STRM sources.
func (r *LibraryRepo) ListBIFCandidates(ctx context.Context) ([]BIFCandidate, error) {
	rows, err := r.store.Reader.QueryContext(ctx, `
		SELECT i.id,
		       COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '')
		FROM items i
		LEFT JOIN item_media_sources ms ON ms.item_id = i.id
		WHERE LOWER(COALESCE(i.media_type, '')) = 'video'
		  AND i.type IN ('Movie', 'Episode', 'Video', 'MusicVideo', 'Trailer')
		ORDER BY i.id ASC,
		         CASE WHEN COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '') = '' THEN 1 ELSE 0 END ASC,
		         CASE WHEN COALESCE(ms.is_remote, i.is_strm, 0) != 0
		                   OR LOWER(COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '')) LIKE '%.strm'
		                   OR LOWER(COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '')) LIKE 'http://%'
		                   OR LOWER(COALESCE(NULLIF(TRIM(ms.path), ''), TRIM(COALESCE(i.path, '')), '')) LIKE 'https://%'
		              THEN 1 ELSE 0 END ASC,
		         ms.rowid ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	seen := make(map[string]struct{})
	var out []BIFCandidate
	for rows.Next() {
		var id, mediaPath string
		if err := rows.Scan(&id, &mediaPath); err != nil {
			return nil, err
		}
		mediaPath = strings.TrimSpace(mediaPath)
		if mediaPath == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, BIFCandidate{
			ItemID:    id,
			MediaPath: mediaPath,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func paginateSlice[T any](items []T, start, limit int) []T {
	if start < 0 {
		start = 0
	}
	if start >= len(items) {
		return []T{}
	}
	end := len(items)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	return items[start:end]
}
