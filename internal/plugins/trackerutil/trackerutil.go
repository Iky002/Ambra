// Package trackerutil provides shared scrobble/watched-sync runtime primitives
// used by built-in media tracker plugins (Simkl, WeTrakr, etc.).
package trackerutil

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	DefaultTimeout             = 10 * time.Second
	DefaultPauseThrottleWindow = 60 * time.Second
	DefaultCompleteDedupWindow = 2 * time.Minute
	DefaultUserDataSettleDelay = 50 * time.Millisecond
	DefaultMinWriteInterval    = 1 * time.Second
	ScrobbleCompletionPct      = 80.0
	WorkerPoolSize             = 8
	WorkerQueueSize            = 512
)

// DeviceAuthInfo is returned when initiating an OAuth 2.0 Device Code flow.
type DeviceAuthInfo struct {
	DeviceCode              string
	UserCode                string
	VerificationURL         string
	VerificationURLComplete string
	ExpiresIn               int
	Interval                int
}

// DeviceTokenResult represents the outcome of polling a device authorization token endpoint.
type DeviceTokenResult struct {
	Status       string // "authorized", "pending", "slow_down", "expired", "denied"
	AccessToken  string
	RefreshToken string
	ExpiresIn    int
	Scope        string
}

// ProviderIDs holds normalized external identifiers extracted from an ItemRecord.
type ProviderIDs struct {
	Tmdb int
	Imdb string
	Tvdb int
}

func (id ProviderIDs) IsEmpty() bool {
	return id.Tmdb == 0 && id.Imdb == "" && id.Tvdb == 0
}

// NormalizeIMDbID ensures non-empty IMDb IDs use the canonical lowercase "tt..." prefix.
func NormalizeIMDbID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "tt") {
		if len(lower) > 2 && isAllDigits(lower[2:]) {
			return lower
		}
		return lower
	}
	if isAllDigits(lower) {
		return "tt" + lower
	}
	return s
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ExtractProviderIDs parses TMDB, IMDb, and TVDB identifiers from an item's provider map.
func ExtractProviderIDs(providerIDs map[string]string) ProviderIDs {
	var ids ProviderIDs
	for k, v := range providerIDs {
		val := strings.TrimSpace(v)
		if val == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "tmdb":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				ids.Tmdb = n
			}
		case "imdb":
			ids.Imdb = NormalizeIMDbID(val)
		case "tvdb":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				ids.Tvdb = n
			}
		}
	}
	return ids
}

// ItemWithSeries pairs a media item with its parent Series record (for episodes).
type ItemWithSeries struct {
	Item   *sqlite.ItemRecord
	Series *sqlite.ItemRecord
}

// ClampProgress constrains progress percentages to [0, 100].
func ClampProgress(p float64) float64 {
	if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// ComputeProgress calculates playback progress percentage from ticks.
func ComputeProgress(positionTicks, payloadRuntimeTicks int64, itemRuntimeTicks *int64) float64 {
	rt := payloadRuntimeTicks
	if rt <= 0 && itemRuntimeTicks != nil {
		rt = *itemRuntimeTicks
	}
	if rt <= 0 || positionTicks <= 0 {
		return 0
	}
	return ClampProgress((float64(positionTicks) / float64(rt)) * 100)
}

// UserItemKey creates a normalized map key for a (userID, itemID) pair.
func UserItemKey(userID, itemID string) string {
	return guid.Normalize(userID) + ":" + guid.Normalize(itemID)
}

// SanitizeHTTPSURL parses raw and returns the canonical URL only when it uses the
// https scheme with a non-empty host; otherwise it returns an empty string.
func SanitizeHTTPSURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	return u.String()
}

// TruncateBodyPreview returns a trimmed string capped at maxBytes for safe error reporting.
func TruncateBodyPreview(body []byte, maxBytes int) string {
	if maxBytes > 0 && len(body) > maxBytes {
		body = body[:maxBytes]
	}
	return strings.TrimSpace(string(body))
}

// LookupItemAndSeries fetches an item and, if it is an Episode, its parent Series.
func LookupItemAndSeries(ctx context.Context, repo *sqlite.LibraryRepo, itemID string) (*sqlite.ItemRecord, *sqlite.ItemRecord) {
	item, err := repo.GetItemRecordByID(ctx, itemID)
	if err != nil || item == nil {
		return nil, nil
	}
	var series *sqlite.ItemRecord
	if strings.EqualFold(item.Type, "Episode") && item.SeriesID != "" {
		if s, sErr := repo.GetItemRecordByID(ctx, item.SeriesID); sErr == nil && s != nil {
			series = s
		}
	}
	return item, series
}

// LookupSeriesCached fetches a Series record with per-batch memoization.
func LookupSeriesCached(ctx context.Context, repo *sqlite.LibraryRepo, seriesID string, cache map[string]*sqlite.ItemRecord) *sqlite.ItemRecord {
	seriesID = strings.TrimSpace(seriesID)
	if seriesID == "" {
		return nil
	}
	if cached, ok := cache[seriesID]; ok {
		return cached
	}
	s, err := repo.GetItemRecordByID(ctx, seriesID)
	if err != nil || s == nil {
		return nil
	}
	cache[seriesID] = s
	return s
}

// ExpandContainerEpisodes expands a Series or Season container into its child episodes.
func ExpandContainerEpisodes(ctx context.Context, repo *sqlite.LibraryRepo, container *sqlite.ItemRecord, seriesCache map[string]*sqlite.ItemRecord) []ItemWithSeries {
	if repo == nil || container == nil {
		return nil
	}
	disableCount := false
	baseFilter := sqlite.ItemFilter{
		PlaylistViewerIsAdmin:  true,
		IncludeItemTypes:       []string{"Episode"},
		SortBy:                 []string{"ParentIndexNumber", "IndexNumber"},
		SortOrder:              "Ascending",
		EnableTotalRecordCount: &disableCount,
	}

	var (
		epDTOs         []dto.BaseItemDto
		parentSeries   *sqlite.ItemRecord
		fallbackSeason *int
	)

	switch strings.ToLower(strings.TrimSpace(container.Type)) {
	case "series":
		parentSeries = container
		seriesCache[container.ID] = container
		f := baseFilter
		f.SeriesID = container.ID
		epDTOs, _, _ = repo.QueryItems(ctx, f)
		if len(epDTOs) == 0 {
			f = baseFilter
			f.ParentID = container.ID
			f.Recursive = true
			epDTOs, _, _ = repo.QueryItems(ctx, f)
		}
		if len(epDTOs) == 0 {
			f = baseFilter
			f.ParentID = container.ID
			f.Recursive = false
			epDTOs, _, _ = repo.QueryItems(ctx, f)
		}
	case "season":
		fallbackSeason = container.IndexNumber
		if container.SeriesID != "" {
			parentSeries = LookupSeriesCached(ctx, repo, container.SeriesID, seriesCache)
		}
		if parentSeries == nil && container.ParentID != "" {
			if cand := LookupSeriesCached(ctx, repo, container.ParentID, seriesCache); cand != nil && strings.EqualFold(cand.Type, "Series") {
				parentSeries = cand
			}
		}
		f := baseFilter
		f.SeasonID = container.ID
		epDTOs, _, _ = repo.QueryItems(ctx, f)
		if len(epDTOs) == 0 {
			f = baseFilter
			f.ParentID = container.ID
			f.Recursive = false
			epDTOs, _, _ = repo.QueryItems(ctx, f)
		}
		if len(epDTOs) == 0 {
			f = baseFilter
			f.ParentID = container.ID
			f.Recursive = true
			epDTOs, _, _ = repo.QueryItems(ctx, f)
		}
	default:
		return nil
	}

	if len(epDTOs) == 0 {
		return nil
	}

	out := make([]ItemWithSeries, 0, len(epDTOs))
	for _, d := range epDTOs {
		seasonNum := d.ParentIndexNumber
		if seasonNum == nil {
			seasonNum = fallbackSeason
		}
		epSeriesID := strings.TrimSpace(d.SeriesId)
		series := parentSeries
		if series == nil && epSeriesID != "" {
			series = LookupSeriesCached(ctx, repo, epSeriesID, seriesCache)
		}
		if epSeriesID == "" && series != nil {
			epSeriesID = series.ID
		}
		epRec := &sqlite.ItemRecord{
			ID:                d.Id,
			Type:              "Episode",
			SeriesID:          epSeriesID,
			SeasonID:          d.SeasonId,
			Name:              d.Name,
			ParentIndexNumber: seasonNum,
			IndexNumber:       d.IndexNumber,
			Extra: sqlite.ItemExtra{
				SeriesName: d.SeriesName,
			},
		}
		out = append(out, ItemWithSeries{Item: epRec, Series: series})
	}
	return out
}

// WriteThrottler enforces a minimum spacing between outgoing tracker API writes.
type WriteThrottler struct {
	mu          sync.Mutex
	lastWriteAt time.Time
	minInterval time.Duration
}

// NewWriteThrottler creates a write throttler with the given minimum interval.
func NewWriteThrottler(minInterval time.Duration) *WriteThrottler {
	if minInterval < 0 {
		minInterval = 0
	}
	return &WriteThrottler{minInterval: minInterval}
}

// SetInterval updates the minimum write interval.
func (t *WriteThrottler) SetInterval(d time.Duration) {
	t.mu.Lock()
	if d < 0 {
		d = 0
	}
	t.minInterval = d
	t.mu.Unlock()
}

// Wait blocks until the next write slot is available, or until ctx/stopCh cancels.
func (t *WriteThrottler) Wait(ctx context.Context, stopCh <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if stopCh != nil {
		select {
		case <-stopCh:
			return context.Canceled
		default:
		}
	}
	t.mu.Lock()
	interval := t.minInterval
	if interval <= 0 {
		t.mu.Unlock()
		return nil
	}
	now := time.Now()
	prev := t.lastWriteAt
	target := now
	if !prev.IsZero() {
		nextAllowed := prev.Add(interval)
		if nextAllowed.After(now) {
			target = nextAllowed
		}
	}
	wait := target.Sub(now)
	t.lastWriteAt = target
	t.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	revertSlot := func() {
		t.mu.Lock()
		if t.lastWriteAt.Equal(target) {
			t.lastWriteAt = prev
		}
		t.mu.Unlock()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	if stopCh != nil {
		select {
		case <-timer.C:
			return nil
		case <-stopCh:
			revertSlot()
			return context.Canceled
		case <-ctx.Done():
			revertSlot()
			return ctx.Err()
		}
	}
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		revertSlot()
		return ctx.Err()
	}
}

// PerUserLocker provides fine-grained per-user mutexes for serialized OAuth token refreshes.
type PerUserLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// Lock acquires the mutex for the given userID and returns an unlock function.
func (l *PerUserLocker) Lock(userID string) func() {
	key := guid.Normalize(userID)
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*sync.Mutex)
	}
	m, ok := l.locks[key]
	if !ok {
		m = &sync.Mutex{}
		l.locks[key] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}

type stopBarrier struct {
	ch   chan struct{}
	once sync.Once
}

func (b *stopBarrier) close() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		close(b.ch)
	})
}

// ScrobbleAction identifies a playback scrobble lifecycle verb.
type ScrobbleAction string

const (
	ScrobbleActionStart ScrobbleAction = "start"
	ScrobbleActionPause ScrobbleAction = "pause"
	ScrobbleActionStop  ScrobbleAction = "stop"
)

// Hooks defines the tracker-specific callbacks invoked by EventRuntime.
type Hooks struct {
	IsEnabled          func() bool
	UserCanScrobble    func(ctx context.Context, userID string) bool
	UserCanSyncWatched func(ctx context.Context, userID string) bool
	Scrobble           func(ctx context.Context, stopCh <-chan struct{}, userID string, action ScrobbleAction, item, series *sqlite.ItemRecord, progressPct float64) error
	SyncBatch          func(ctx context.Context, stopCh <-chan struct{}, userID string, watched bool, batch []ItemWithSeries) error
}

// EventRuntime manages EventBus subscriptions, worker pool, pause throttling,
// completion deduplication, and in-flight stop coordination for a tracker plugin.
type EventRuntime struct {
	stateMu             sync.Mutex
	pausedAt            map[string]time.Time
	completedAt         map[string]time.Time
	stopInFlight        map[string]*stopBarrier
	pauseThrottleWindow time.Duration
	completeDedupWindow time.Duration
	settleDelay         time.Duration
	nowFunc             func() time.Time
}

// NewEventRuntime creates a new EventRuntime with sensible defaults.
func NewEventRuntime() *EventRuntime {
	return &EventRuntime{
		pausedAt:            make(map[string]time.Time),
		completedAt:         make(map[string]time.Time),
		stopInFlight:        make(map[string]*stopBarrier),
		pauseThrottleWindow: DefaultPauseThrottleWindow,
		completeDedupWindow: DefaultCompleteDedupWindow,
		settleDelay:         DefaultUserDataSettleDelay,
		nowFunc:             time.Now,
	}
}

// SetNowFunc overrides the clock (useful in tests).
func (r *EventRuntime) SetNowFunc(fn func() time.Time) {
	r.stateMu.Lock()
	r.nowFunc = fn
	r.stateMu.Unlock()
}

// SetWindows overrides throttle/dedup/settle windows (useful in tests).
func (r *EventRuntime) SetWindows(pauseThrottle, completeDedup, settle time.Duration) {
	r.stateMu.Lock()
	if pauseThrottle > 0 {
		r.pauseThrottleWindow = pauseThrottle
	}
	if completeDedup > 0 {
		r.completeDedupWindow = completeDedup
	}
	if settle >= 0 {
		r.settleDelay = settle
	}
	r.stateMu.Unlock()
}

func (r *EventRuntime) now() time.Time {
	r.stateMu.Lock()
	fn := r.nowFunc
	r.stateMu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (r *EventRuntime) clearPaused(userID, itemID string) {
	r.stateMu.Lock()
	delete(r.pausedAt, UserItemKey(userID, itemID))
	r.stateMu.Unlock()
}

func (r *EventRuntime) allowPauseScrobble(userID, itemID string) bool {
	key := UserItemKey(userID, itemID)
	now := r.now()
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	win := r.pauseThrottleWindow
	if win <= 0 {
		win = DefaultPauseThrottleWindow
	}
	if r.pausedAt == nil {
		r.pausedAt = make(map[string]time.Time)
	}
	if last, ok := r.pausedAt[key]; ok && now.Sub(last) < win {
		return false
	}
	if len(r.pausedAt) > 1024 {
		for k, ts := range r.pausedAt {
			if now.Sub(ts) >= win {
				delete(r.pausedAt, k)
			}
		}
	}
	r.pausedAt[key] = now
	return true
}

func (r *EventRuntime) markScrobbleCompleted(userID, itemID string) {
	key := UserItemKey(userID, itemID)
	now := r.now()
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	win := r.completeDedupWindow
	if win <= 0 {
		win = DefaultCompleteDedupWindow
	}
	if r.completedAt == nil {
		r.completedAt = make(map[string]time.Time)
	}
	if len(r.completedAt) > 1024 {
		for k, ts := range r.completedAt {
			if now.Sub(ts) >= win {
				delete(r.completedAt, k)
			}
		}
	}
	r.completedAt[key] = now
}

func (r *EventRuntime) wasRecentlyScrobbleCompleted(userID, itemID string) bool {
	key := UserItemKey(userID, itemID)
	now := r.now()
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	win := r.completeDedupWindow
	if win <= 0 {
		win = DefaultCompleteDedupWindow
	}
	if ts, ok := r.completedAt[key]; ok {
		if now.Sub(ts) < win {
			return true
		}
		delete(r.completedAt, key)
	}
	return false
}

func (r *EventRuntime) clearScrobbleCompleted(userID, itemID string) {
	key := UserItemKey(userID, itemID)
	r.stateMu.Lock()
	delete(r.completedAt, key)
	r.stateMu.Unlock()
}

func (r *EventRuntime) beginInFlightStop(userID, itemID string) func() {
	key := UserItemKey(userID, itemID)
	b := &stopBarrier{ch: make(chan struct{})}
	r.stateMu.Lock()
	if r.stopInFlight == nil {
		r.stopInFlight = make(map[string]*stopBarrier)
	}
	prev := r.stopInFlight[key]
	r.stopInFlight[key] = b
	r.stateMu.Unlock()
	if prev != nil {
		prev.close()
	}
	return func() {
		r.stateMu.Lock()
		if r.stopInFlight[key] == b {
			delete(r.stopInFlight, key)
		}
		r.stateMu.Unlock()
		b.close()
	}
}

func (r *EventRuntime) closeAllInFlightStops() {
	r.stateMu.Lock()
	barriers := make([]*stopBarrier, 0, len(r.stopInFlight))
	for k, b := range r.stopInFlight {
		barriers = append(barriers, b)
		delete(r.stopInFlight, k)
	}
	r.stateMu.Unlock()
	for _, b := range barriers {
		b.close()
	}
}

func (r *EventRuntime) waitInFlightStop(ctx context.Context, userID, itemID string) {
	key := UserItemKey(userID, itemID)
	r.stateMu.Lock()
	b := r.stopInFlight[key]
	r.stateMu.Unlock()
	if b == nil {
		return
	}
	select {
	case <-b.ch:
	case <-ctx.Done():
	}
}

// Subscribe attaches playback and watched-history listeners to bus and returns a stop function.
func (r *EventRuntime) Subscribe(bus *eventbus.Bus, repo *sqlite.LibraryRepo, hooks Hooks) func() {
	if bus == nil {
		return func() {}
	}
	var unsubscribed atomic.Bool
	runCtx, runCancel := context.WithCancel(context.Background())
	stopCh := make(chan struct{})
	jobs := make(chan func(), WorkerQueueSize)
	var stopOnce sync.Once

	for i := 0; i < WorkerPoolSize; i++ {
		go func() {
			for {
				select {
				case <-stopCh:
					return
				case fn := <-jobs:
					if fn != nil {
						fn()
					}
				}
			}
		}()
	}

	enqueue := func(fn func()) bool {
		if unsubscribed.Load() {
			return false
		}
		select {
		case jobs <- fn:
			return true
		default:
			return false
		}
	}

	isReady := func() bool {
		if unsubscribed.Load() || repo == nil || hooks.IsEnabled == nil {
			return false
		}
		return hooks.IsEnabled()
	}

	bus.Subscribe(eventbus.EventPlaybackStart, func(_ context.Context, e eventbus.Event) {
		if !isReady() {
			return
		}
		ev, ok := ParsePlaybackEvent(e.Payload)
		if !ok || ev.ItemID == "" || ev.UserID == "" {
			return
		}
		enqueue(func() {
			ctx, cancel := context.WithTimeout(runCtx, DefaultTimeout+5*time.Second)
			defer cancel()
			if hooks.UserCanScrobble != nil && !hooks.UserCanScrobble(ctx, ev.UserID) {
				return
			}
			r.clearPaused(ev.UserID, ev.ItemID)
			item, series := LookupItemAndSeries(ctx, repo, ev.ItemID)
			if item == nil {
				return
			}
			pct := ComputeProgress(ev.PositionTicks, ev.RuntimeTicks, item.RuntimeTicks)
			if hooks.Scrobble != nil {
				_ = hooks.Scrobble(ctx, stopCh, ev.UserID, ScrobbleActionStart, item, series, pct)
			}
		})
	})

	bus.Subscribe(eventbus.EventPlaybackProgress, func(_ context.Context, e eventbus.Event) {
		if !isReady() {
			return
		}
		ev, ok := ParsePlaybackEvent(e.Payload)
		if !ok || ev.ItemID == "" || ev.UserID == "" {
			return
		}
		if !ev.IsPaused {
			r.clearPaused(ev.UserID, ev.ItemID)
			return
		}
		enqueue(func() {
			ctx, cancel := context.WithTimeout(runCtx, DefaultTimeout+5*time.Second)
			defer cancel()
			if hooks.UserCanScrobble != nil && !hooks.UserCanScrobble(ctx, ev.UserID) {
				return
			}
			if !r.allowPauseScrobble(ev.UserID, ev.ItemID) {
				return
			}
			item, series := LookupItemAndSeries(ctx, repo, ev.ItemID)
			if item == nil {
				return
			}
			pct := ComputeProgress(ev.PositionTicks, ev.RuntimeTicks, item.RuntimeTicks)
			if hooks.Scrobble != nil {
				_ = hooks.Scrobble(ctx, stopCh, ev.UserID, ScrobbleActionPause, item, series, pct)
			}
		})
	})

	bus.Subscribe(eventbus.EventPlaybackStop, func(_ context.Context, e eventbus.Event) {
		if !isReady() {
			return
		}
		ev, ok := ParsePlaybackEvent(e.Payload)
		if !ok || ev.ItemID == "" || ev.UserID == "" {
			return
		}
		finishStop := r.beginInFlightStop(ev.UserID, ev.ItemID)
		if !enqueue(func() {
			defer finishStop()
			ctx, cancel := context.WithTimeout(runCtx, DefaultTimeout+5*time.Second)
			defer cancel()
			if hooks.UserCanScrobble != nil && !hooks.UserCanScrobble(ctx, ev.UserID) {
				return
			}
			r.clearPaused(ev.UserID, ev.ItemID)
			item, series := LookupItemAndSeries(ctx, repo, ev.ItemID)
			if item == nil {
				return
			}
			var pct float64
			if ev.Played && ev.PositionTicks == 0 {
				pct = 100
			} else {
				pct = ComputeProgress(ev.PositionTicks, ev.RuntimeTicks, item.RuntimeTicks)
			}
			if hooks.Scrobble != nil {
				if err := hooks.Scrobble(ctx, stopCh, ev.UserID, ScrobbleActionStop, item, series, pct); err == nil {
					if pct >= ScrobbleCompletionPct {
						r.markScrobbleCompleted(ev.UserID, ev.ItemID)
					}
				}
			}
		}) {
			finishStop()
		}
	})

	bus.Subscribe(eventbus.EventUserDataChanged, func(_ context.Context, e eventbus.Event) {
		if !isReady() {
			return
		}
		entries := ParseUserDataChangedEvent(e.Payload)
		if len(entries) == 0 {
			return
		}
		type batchKey struct {
			userID  string
			watched bool
		}
		type batchGroup struct {
			userID  string
			watched bool
			seen    map[string]struct{}
			itemIDs []string
		}
		var groups []*batchGroup
		groupIndex := make(map[batchKey]int)

		for _, entry := range entries {
			if !entry.HasPlayed || entry.ItemID == "" || entry.UserID == "" {
				continue
			}
			reason := strings.ToLower(strings.TrimSpace(entry.ChangeReason))
			if reason == "togglefavorite" || reason == "updateuserdata" || reason == "playbackprogress" {
				continue
			}
			if !entry.Played && entry.PositionTicks > 0 {
				continue
			}
			watched := entry.Played
			if watched {
				if r.wasRecentlyScrobbleCompleted(entry.UserID, entry.ItemID) {
					continue
				}
			} else {
				explicitUnplayed := reason == "toggleplayed" || reason == ""
				if !explicitUnplayed {
					continue
				}
			}
			normUser := guid.Normalize(entry.UserID)
			bk := batchKey{userID: normUser, watched: watched}
			idx, exists := groupIndex[bk]
			if !exists {
				idx = len(groups)
				groupIndex[bk] = idx
				groups = append(groups, &batchGroup{
					userID:  normUser,
					watched: watched,
					seen:    make(map[string]struct{}),
				})
			}
			g := groups[idx]
			normItem := guid.Normalize(entry.ItemID)
			if _, dup := g.seen[normItem]; !dup {
				g.seen[normItem] = struct{}{}
				g.itemIDs = append(g.itemIDs, entry.ItemID)
			}
		}

		for _, g := range groups {
			userID := g.userID
			watched := g.watched
			itemIDs := g.itemIDs
			enqueue(func() {
				ctx, cancel := context.WithTimeout(runCtx, DefaultTimeout+15*time.Second)
				defer cancel()
				r.stateMu.Lock()
				settle := r.settleDelay
				r.stateMu.Unlock()
				if watched && settle > 0 {
					timer := time.NewTimer(settle)
					select {
					case <-timer.C:
					case <-stopCh:
						timer.Stop()
						return
					case <-ctx.Done():
						timer.Stop()
						return
					}
				}

				var activeIDs []string
				for _, id := range itemIDs {
					r.waitInFlightStop(ctx, userID, id)
					if unsubscribed.Load() {
						return
					}
					if watched {
						if !r.wasRecentlyScrobbleCompleted(userID, id) {
							activeIDs = append(activeIDs, id)
						}
					} else {
						r.clearScrobbleCompleted(userID, id)
						activeIDs = append(activeIDs, id)
					}
				}
				if len(activeIDs) == 0 {
					return
				}
				if hooks.UserCanSyncWatched != nil && !hooks.UserCanSyncWatched(ctx, userID) {
					return
				}

				seriesCache := make(map[string]*sqlite.ItemRecord)
				pairs := make([]ItemWithSeries, 0, len(activeIDs))
				for _, id := range activeIDs {
					item, err := repo.GetItemRecordByID(ctx, id)
					if err != nil || item == nil {
						continue
					}
					switch strings.ToLower(strings.TrimSpace(item.Type)) {
					case "series", "season":
						for _, epPair := range ExpandContainerEpisodes(ctx, repo, item, seriesCache) {
							if epPair.Item == nil {
								continue
							}
							if watched {
								if r.wasRecentlyScrobbleCompleted(userID, epPair.Item.ID) {
									continue
								}
							} else {
								r.clearScrobbleCompleted(userID, epPair.Item.ID)
							}
							pairs = append(pairs, epPair)
						}
					case "episode":
						var series *sqlite.ItemRecord
						if item.SeriesID != "" {
							series = LookupSeriesCached(ctx, repo, item.SeriesID, seriesCache)
						}
						pairs = append(pairs, ItemWithSeries{Item: item, Series: series})
					default:
						pairs = append(pairs, ItemWithSeries{Item: item})
					}
				}
				if len(pairs) == 0 || hooks.SyncBatch == nil {
					return
				}
				_ = hooks.SyncBatch(ctx, stopCh, userID, watched, pairs)
			})
		}
	})

	return func() {
		unsubscribed.Store(true)
		stopOnce.Do(func() {
			runCancel()
			close(stopCh)
		})
		r.closeAllInFlightStops()
	}
}

// PlaybackEventData holds parsed playback event fields.
type PlaybackEventData struct {
	UserID        string
	ItemID        string
	PositionTicks int64
	RuntimeTicks  int64
	IsPaused      bool
	Played        bool
}

// ParsePlaybackEvent parses a playback EventBus payload.
func ParsePlaybackEvent(payload any) (PlaybackEventData, bool) {
	switch v := payload.(type) {
	case session.PlaybackEventPayload:
		return extractPlaybackStruct(v), true
	case *session.PlaybackEventPayload:
		if v == nil {
			return PlaybackEventData{}, false
		}
		return extractPlaybackStruct(*v), true
	case map[string]any:
		return parsePlaybackMap(v), true
	default:
		if payload == nil {
			return PlaybackEventData{}, false
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return PlaybackEventData{}, false
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return PlaybackEventData{}, false
		}
		return parsePlaybackMap(m), true
	}
}

func extractPlaybackStruct(v session.PlaybackEventPayload) PlaybackEventData {
	return PlaybackEventData{
		UserID:        strings.TrimSpace(v.UserId),
		ItemID:        strings.TrimSpace(v.ItemId),
		PositionTicks: v.PositionTicks,
		RuntimeTicks:  v.RuntimeTicks,
		IsPaused:      v.IsPaused,
		Played:        v.Played,
	}
}

func parsePlaybackMap(m map[string]any) PlaybackEventData {
	var out PlaybackEventData
	if s, ok := FirstString(m, "user_id", "UserId", "UserID"); ok {
		out.UserID = strings.TrimSpace(s)
	}
	if s, ok := FirstString(m, "item_id", "ItemId", "ItemID"); ok {
		out.ItemID = strings.TrimSpace(s)
	}
	if n, ok := FirstInt64(m, "position_ticks", "PositionTicks"); ok {
		out.PositionTicks = n
	}
	if n, ok := FirstInt64(m, "runtime_ticks", "RuntimeTicks", "RunTimeTicks"); ok {
		out.RuntimeTicks = n
	}
	if b, ok := FirstBool(m, "is_paused", "IsPaused", "paused"); ok {
		out.IsPaused = b
	}
	if b, ok := FirstBool(m, "played", "Played"); ok {
		out.Played = b
	}
	return out
}

// UserDataEventEntry holds a single parsed user-data change entry.
type UserDataEventEntry struct {
	UserID        string
	ItemID        string
	Played        bool
	HasPlayed     bool
	PositionTicks int64
	ChangeReason  string
}

// ParseUserDataChangedEvent parses an EventUserDataChanged payload.
func ParseUserDataChangedEvent(payload any) []UserDataEventEntry {
	switch v := payload.(type) {
	case session.UserDataChangedPayload:
		return extractUserDataStruct(v)
	case *session.UserDataChangedPayload:
		if v == nil {
			return nil
		}
		return extractUserDataStruct(*v)
	case map[string]any:
		return parseUserDataMap(v)
	default:
		if payload == nil {
			return nil
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil
		}
		return parseUserDataMap(m)
	}
}

func extractUserDataStruct(v session.UserDataChangedPayload) []UserDataEventEntry {
	uid := strings.TrimSpace(v.UserId)
	reason := strings.TrimSpace(v.ChangeReason)
	out := make([]UserDataEventEntry, 0, len(v.UserDataList))
	for _, entry := range v.UserDataList {
		out = append(out, UserDataEventEntry{
			UserID:        uid,
			ItemID:        strings.TrimSpace(entry.ItemId),
			Played:        entry.Played,
			HasPlayed:     true,
			PositionTicks: entry.PlaybackPositionTicks,
			ChangeReason:  reason,
		})
	}
	return out
}

func parseUserDataMap(m map[string]any) []UserDataEventEntry {
	uid, _ := FirstString(m, "user_id", "UserId", "UserID")
	uid = strings.TrimSpace(uid)
	reason, _ := FirstString(m, "change_reason", "ChangeReason")
	reason = strings.TrimSpace(reason)
	if listRaw, ok := m["UserDataList"]; ok {
		return parseUserDataList(listRaw, uid, reason)
	}
	if listRaw, ok := m["user_data_list"]; ok {
		return parseUserDataList(listRaw, uid, reason)
	}
	itemID, _ := FirstString(m, "item_id", "ItemId", "ItemID")
	played, hasPlayed := FirstBool(m, "played", "Played")
	posTicks, _ := FirstInt64(m, "playback_position_ticks", "PlaybackPositionTicks")
	if strings.TrimSpace(itemID) == "" {
		return nil
	}
	return []UserDataEventEntry{{
		UserID:        uid,
		ItemID:        strings.TrimSpace(itemID),
		Played:        played,
		HasPlayed:     hasPlayed,
		PositionTicks: posTicks,
		ChangeReason:  reason,
	}}
}

func parseUserDataList(raw any, userID, defaultReason string) []UserDataEventEntry {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]UserDataEventEntry, 0, len(items))
	for _, it := range items {
		em, ok := it.(map[string]any)
		if !ok {
			continue
		}
		euid := userID
		if u, hasU := FirstString(em, "user_id", "UserId", "UserID"); hasU && strings.TrimSpace(u) != "" {
			euid = strings.TrimSpace(u)
		}
		ereason := defaultReason
		if r, hasR := FirstString(em, "change_reason", "ChangeReason"); hasR && strings.TrimSpace(r) != "" {
			ereason = strings.TrimSpace(r)
		}
		itemID, _ := FirstString(em, "item_id", "ItemId", "ItemID")
		played, hasPlayed := FirstBool(em, "played", "Played")
		posTicks, _ := FirstInt64(em, "playback_position_ticks", "PlaybackPositionTicks")
		if strings.TrimSpace(itemID) != "" {
			out = append(out, UserDataEventEntry{
				UserID:        euid,
				ItemID:        strings.TrimSpace(itemID),
				Played:        played,
				HasPlayed:     hasPlayed,
				PositionTicks: posTicks,
				ChangeReason:  ereason,
			})
		}
	}
	return out
}

// FirstString returns the first string value matched by keys.
func FirstString(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			return v, true
		}
	}
	return "", false
}

// FirstBool returns the first bool value matched by keys.
func FirstBool(m map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if v, ok := m[k].(bool); ok {
			return v, true
		}
	}
	return false, false
}

// FirstInt returns the first integer value matched by keys.
func FirstInt(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case int:
			return v, true
		case int64:
			return int(v), true
		case float64:
			return int(v), true
		}
	}
	return 0, false
}

// FirstInt64 returns the first int64 value matched by keys.
func FirstInt64(m map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case int64:
			return v, true
		case int:
			return int64(v), true
		case float64:
			return int64(v), true
		}
	}
	return 0, false
}
