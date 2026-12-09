package tmdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	episodeGroupCacheTTL         = 5 * time.Minute
	episodeGroupNegativeCacheTTL = 60 * time.Second
	episodeGroupCacheMaxEntries  = 64
)

var episodeGroupIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// EpisodeGroupSummary represents a TMDB TV episode group listing entry.
type EpisodeGroupSummary struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	Type         int    `json:"type"`
	TypeName     string `json:"type_name"`
	EpisodeCount int    `json:"episode_count"`
	GroupCount   int    `json:"group_count"`
	Network      string `json:"network,omitempty"`
}

// EpisodeGroupDetail represents the full TMDB episode group hierarchy.
type EpisodeGroupDetail struct {
	ID          string               `json:"id"`
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Type        int                  `json:"type"`
	TypeName    string               `json:"type_name"`
	Groups      []EpisodeGroupSeason `json:"groups"`
}

// EpisodeGroupSeason represents a single season/arc bucket inside an episode group.
type EpisodeGroupSeason struct {
	ID       string                `json:"id"`
	Name     string                `json:"name"`
	Order    int                   `json:"order"`
	Locked   bool                  `json:"locked,omitempty"`
	Episodes []EpisodeGroupEpisode `json:"episodes"`
}

// EpisodeGroupEpisode represents a single episode inside an EpisodeGroupSeason.
type EpisodeGroupEpisode struct {
	ID            int     `json:"id"`
	Name          string  `json:"name"`
	Overview      string  `json:"overview,omitempty"`
	AirDate       string  `json:"air_date,omitempty"`
	VoteAverage   float64 `json:"vote_average,omitempty"`
	StillPath     string  `json:"still_path,omitempty"`
	Order         int     `json:"order"`
	SeasonNumber  int     `json:"season_number"`
	EpisodeNumber int     `json:"episode_number"`
}

type episodeGroupCacheEntry struct {
	detail    *EpisodeGroupDetail
	notFound  bool
	errMsg    string
	expiresAt time.Time
}

type egCall struct {
	done   chan struct{}
	detail *EpisodeGroupDetail
	err    error
}

type egProviderState struct {
	epoch    uint64
	inflight map[string]*egCall
}

var (
	egStatesMu sync.Mutex
	egStates   = make(map[*Provider]*egProviderState)
)

func (p *Provider) episodeGroupState() *egProviderState {
	egStatesMu.Lock()
	st, ok := egStates[p]
	if !ok {
		st = &egProviderState{
			inflight: make(map[string]*egCall),
		}
		egStates[p] = st
	}
	egStatesMu.Unlock()
	return st
}

func cloneEpisodeGroupDetail(src *EpisodeGroupDetail) *EpisodeGroupDetail {
	if src == nil {
		return nil
	}
	dst := *src
	if src.Groups != nil {
		dst.Groups = make([]EpisodeGroupSeason, len(src.Groups))
		for i := range src.Groups {
			dst.Groups[i] = src.Groups[i]
			if src.Groups[i].Episodes != nil {
				dst.Groups[i].Episodes = make([]EpisodeGroupEpisode, len(src.Groups[i].Episodes))
				copy(dst.Groups[i].Episodes, src.Groups[i].Episodes)
			}
		}
	}
	return &dst
}

func isEpisodeGroupNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "tmdb status 404")
}

// EpisodeGroupTypeName maps TMDB episode group numeric type to its display name.
func EpisodeGroupTypeName(t int) string {
	switch t {
	case 1:
		return "Original air date"
	case 2:
		return "Absolute"
	case 3:
		return "DVD"
	case 4:
		return "Digital"
	case 5:
		return "Story arc"
	case 6:
		return "Production"
	case 7:
		return "TV"
	default:
		return "Other"
	}
}

func (p *Provider) clearEpisodeGroupCache() {
	st := p.episodeGroupState()
	p.egCacheMu.Lock()
	p.egCache = nil
	st.epoch++
	st.inflight = make(map[string]*egCall)
	p.egCacheMu.Unlock()
}

func (p *Provider) getCachedEpisodeGroupEntryLocked(key string, now time.Time) (episodeGroupCacheEntry, bool) {
	if p.egCache == nil {
		return episodeGroupCacheEntry{}, false
	}
	entry, ok := p.egCache[key]
	if !ok {
		return episodeGroupCacheEntry{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(p.egCache, key)
		return episodeGroupCacheEntry{}, false
	}
	return entry, true
}

func (p *Provider) putCachedEpisodeGroupEntryLocked(key string, entry episodeGroupCacheEntry, now time.Time) {
	if p.egCache == nil {
		p.egCache = make(map[string]episodeGroupCacheEntry)
	}
	if _, exists := p.egCache[key]; !exists && len(p.egCache) >= episodeGroupCacheMaxEntries {
		for k, v := range p.egCache {
			if !now.Before(v.expiresAt) {
				delete(p.egCache, k)
			}
		}
		if len(p.egCache) >= episodeGroupCacheMaxEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range p.egCache {
				if oldestKey == "" || v.expiresAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(p.egCache, oldestKey)
			}
		}
	}
	p.egCache[key] = entry
}

func (p *Provider) getCachedEpisodeGroupDetail(key string, now time.Time) (*EpisodeGroupDetail, bool) {
	p.egCacheMu.Lock()
	defer p.egCacheMu.Unlock()
	entry, ok := p.getCachedEpisodeGroupEntryLocked(key, now)
	if !ok || entry.notFound {
		return nil, false
	}
	return cloneEpisodeGroupDetail(entry.detail), true
}

func (p *Provider) putCachedEpisodeGroupDetail(key string, detail *EpisodeGroupDetail, now time.Time) {
	p.egCacheMu.Lock()
	defer p.egCacheMu.Unlock()
	p.putCachedEpisodeGroupEntryLocked(key, episodeGroupCacheEntry{
		detail:    cloneEpisodeGroupDetail(detail),
		expiresAt: now.Add(episodeGroupCacheTTL),
	}, now)
}

// FetchEpisodeGroups queries TMDB GET /tv/{tmdbID}/episode_groups.
func (p *Provider) FetchEpisodeGroups(ctx context.Context, tmdbID, lang string) ([]EpisodeGroupSummary, error) {
	tmdbID = strings.TrimSpace(tmdbID)
	snap := p.snapshot()
	if !snap.enabled || snap.apiKey == "" || tmdbID == "" {
		return nil, nil
	}
	if lang == "" {
		lang = snap.language
	}
	params := url.Values{}
	params.Set("language", lang)

	var resp struct {
		Results []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Description  string `json:"description"`
			Type         int    `json:"type"`
			EpisodeCount int    `json:"episode_count"`
			GroupCount   int    `json:"group_count"`
			Network      *struct {
				Name string `json:"name"`
			} `json:"network"`
		} `json:"results"`
	}
	endpoint := "/tv/" + url.PathEscape(tmdbID) + "/episode_groups"
	if err := p.getJSON(ctx, endpoint, params, &resp); err != nil {
		return nil, err
	}
	out := make([]EpisodeGroupSummary, 0, len(resp.Results))
	for _, r := range resp.Results {
		var netName string
		if r.Network != nil {
			netName = r.Network.Name
		}
		out = append(out, EpisodeGroupSummary{
			ID:           r.ID,
			Name:         r.Name,
			Description:  r.Description,
			Type:         r.Type,
			TypeName:     EpisodeGroupTypeName(r.Type),
			EpisodeCount: r.EpisodeCount,
			GroupCount:   r.GroupCount,
			Network:      netName,
		})
	}
	return out, nil
}

// FetchEpisodeGroupDetail queries TMDB GET /tv/episode_group/{groupID} with a 5-minute TTL cache,
// 60-second negative caching on 404, singleflight request coalescing, and deep-cloned responses.
func (p *Provider) FetchEpisodeGroupDetail(ctx context.Context, groupID, lang string) (*EpisodeGroupDetail, error) {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return nil, nil
	}
	if !episodeGroupIDRe.MatchString(groupID) {
		return nil, fmt.Errorf("invalid episode group id %q", groupID)
	}
	snap := p.snapshot()
	if !snap.enabled || snap.apiKey == "" {
		return nil, nil
	}
	if lang == "" {
		lang = snap.language
	}

	cacheKey := groupID + "|" + lang
	st := p.episodeGroupState()

	p.egCacheMu.Lock()
	now := time.Now()
	if entry, ok := p.getCachedEpisodeGroupEntryLocked(cacheKey, now); ok {
		p.egCacheMu.Unlock()
		if entry.notFound {
			return nil, errors.New(entry.errMsg)
		}
		return cloneEpisodeGroupDetail(entry.detail), nil
	}
	if call, ok := st.inflight[cacheKey]; ok {
		p.egCacheMu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			return cloneEpisodeGroupDetail(call.detail), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	startEpoch := st.epoch
	call := &egCall{done: make(chan struct{})}
	st.inflight[cacheKey] = call
	p.egCacheMu.Unlock()

	var (
		result   *EpisodeGroupDetail
		fetchErr error
	)
	defer func() {
		p.egCacheMu.Lock()
		if st.epoch == startEpoch {
			now := time.Now()
			if fetchErr == nil && result != nil {
				p.putCachedEpisodeGroupEntryLocked(cacheKey, episodeGroupCacheEntry{
					detail:    cloneEpisodeGroupDetail(result),
					expiresAt: now.Add(episodeGroupCacheTTL),
				}, now)
			} else if isEpisodeGroupNotFoundError(fetchErr) {
				p.putCachedEpisodeGroupEntryLocked(cacheKey, episodeGroupCacheEntry{
					notFound:  true,
					errMsg:    fetchErr.Error(),
					expiresAt: now.Add(episodeGroupNegativeCacheTTL),
				}, now)
			}
		}
		if st.inflight[cacheKey] == call {
			delete(st.inflight, cacheKey)
		}
		call.detail = result
		call.err = fetchErr
		close(call.done)
		p.egCacheMu.Unlock()
	}()

	params := url.Values{}
	params.Set("language", lang)

	var detail EpisodeGroupDetail
	endpoint := "/tv/episode_group/" + url.PathEscape(groupID)
	if err := p.getJSON(ctx, endpoint, params, &detail); err != nil {
		fetchErr = err
		return nil, err
	}
	detail.TypeName = EpisodeGroupTypeName(detail.Type)
	result = &detail
	return cloneEpisodeGroupDetail(result), nil
}

func matchEpisodeGroupSeason(detail *EpisodeGroupDetail, seasonNumber int) *EpisodeGroupSeason {
	if detail == nil || len(detail.Groups) == 0 {
		return nil
	}
	allZero := true
	for i := range detail.Groups {
		if detail.Groups[i].Order != 0 {
			allZero = false
		}
		if detail.Groups[i].Order == seasonNumber {
			return &detail.Groups[i]
		}
	}
	if allZero && seasonNumber >= 1 && seasonNumber <= len(detail.Groups) {
		return &detail.Groups[seasonNumber-1]
	}
	return nil
}

func matchEpisodeGroupEpisode(g *EpisodeGroupSeason, episodeNumber int) *EpisodeGroupEpisode {
	if g == nil || len(g.Episodes) == 0 || episodeNumber <= 0 {
		return nil
	}
	allZero := true
	for i := range g.Episodes {
		if g.Episodes[i].Order != 0 {
			allZero = false
		}
		if g.Episodes[i].Order+1 == episodeNumber {
			return &g.Episodes[i]
		}
	}
	if allZero && episodeNumber >= 1 && episodeNumber <= len(g.Episodes) {
		return &g.Episodes[episodeNumber-1]
	}
	return nil
}

func (p *Provider) fetchSeasonFromEpisodeGroup(ctx context.Context, groupID string, seasonNumber int, lang string) *plugins.MetadataResult {
	detail, err := p.FetchEpisodeGroupDetail(ctx, groupID, lang)
	if err != nil || detail == nil {
		return nil
	}
	g := matchEpisodeGroupSeason(detail, seasonNumber)
	if g == nil || strings.TrimSpace(g.Name) == "" {
		return nil
	}
	var firstAirDate string
	for _, ep := range g.Episodes {
		if d := strings.TrimSpace(ep.AirDate); d != "" {
			firstAirDate = d
			break
		}
	}
	res := &plugins.MetadataResult{
		Name:         g.Name,
		PremiereDate: firstAirDate,
	}
	if len(firstAirDate) >= 4 {
		if y, err := strconv.Atoi(firstAirDate[:4]); err == nil {
			res.Year = y
		}
	}
	return res
}

func (p *Provider) fetchEpisodeFromEpisodeGroup(ctx context.Context, groupID string, seasonNumber, episodeNumber int, lang, imageBaseURL string) *plugins.MetadataResult {
	detail, err := p.FetchEpisodeGroupDetail(ctx, groupID, lang)
	if err != nil || detail == nil {
		return nil
	}
	g := matchEpisodeGroupSeason(detail, seasonNumber)
	ep := matchEpisodeGroupEpisode(g, episodeNumber)
	if ep == nil {
		return nil
	}
	res := &plugins.MetadataResult{
		Name:            ep.Name,
		Overview:        ep.Overview,
		PremiereDate:    ep.AirDate,
		CommunityRating: ep.VoteAverage,
	}
	if ep.StillPath != "" {
		res.PosterURL = imageBaseURL + ep.StillPath
	}
	return res
}
