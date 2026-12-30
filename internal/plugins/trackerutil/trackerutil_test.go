package trackerutil

import (
	"context"
	"math"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestProviderIDsAndProgressHelpers(t *testing.T) {
	if got := NormalizeIMDbID("  1375666 "); got != "tt1375666" {
		t.Fatalf("NormalizeIMDbID numeric: got %q", got)
	}
	if got := NormalizeIMDbID("TT1375666"); got != "tt1375666" {
		t.Fatalf("NormalizeIMDbID uppercase: got %q", got)
	}
	if got := NormalizeIMDbID("ttabc"); got != "ttabc" {
		t.Fatalf("NormalizeIMDbID non-numeric tt: got %q", got)
	}
	if got := NormalizeIMDbID("custom"); got != "custom" {
		t.Fatalf("NormalizeIMDbID custom: got %q", got)
	}
	if got := NormalizeIMDbID("   "); got != "" {
		t.Fatalf("NormalizeIMDbID blank: got %q", got)
	}

	ids := ExtractProviderIDs(map[string]string{
		"Tmdb": "27205",
		"IMDb": "1375666",
		"tvdb": "81189",
		"bad":  "",
	})
	if ids.IsEmpty() || ids.Tmdb != 27205 || ids.Imdb != "tt1375666" || ids.Tvdb != 81189 {
		t.Fatalf("ExtractProviderIDs unexpected: %+v", ids)
	}
	empty := ExtractProviderIDs(map[string]string{"tmdb": "0", "tvdb": "-1"})
	if !empty.IsEmpty() {
		t.Fatalf("expected empty IDs, got %+v", empty)
	}

	if ClampProgress(math.NaN()) != 0 || ClampProgress(-5) != 0 || ClampProgress(150) != 100 || ClampProgress(42.5) != 42.5 {
		t.Fatal("ClampProgress failed")
	}
	rt := int64(1000)
	if p := ComputeProgress(250, 0, &rt); p != 25 {
		t.Fatalf("ComputeProgress fallback runtime: got %v", p)
	}
	if p := ComputeProgress(0, 1000, nil); p != 0 {
		t.Fatalf("ComputeProgress zero pos: got %v", p)
	}
	if k := UserItemKey(" UserA ", " ItemB "); k != "usera:itemb" {
		t.Fatalf("UserItemKey unexpected: %q", k)
	}
	if UserItemKey("660E8400-E29B-41D4-A716-446655440000", "AA-BB") != UserItemKey("660e8400e29b41d4a716446655440000", "aabb") {
		t.Fatal("UserItemKey must normalize dashed and undashed UUIDs identically")
	}
	if SanitizeHTTPSURL("https://simkl.com/pin?code=ABC") != "https://simkl.com/pin?code=ABC" {
		t.Fatal("SanitizeHTTPSURL rejected valid https URL")
	}
	for _, bad := range []string{"", "http://simkl.com/pin", "javascript:alert(1)", "https:///nohost", "://broken"} {
		if got := SanitizeHTTPSURL(bad); got != "" {
			t.Fatalf("SanitizeHTTPSURL(%q) = %q, want empty", bad, got)
		}
	}
	if got := TruncateBodyPreview([]byte("  abcdef  "), 4); got != "ab" {
		t.Fatalf("TruncateBodyPreview unexpected: %q", got)
	}
}

func TestWriteThrottlerAndPerUserLocker(t *testing.T) {
	wt := NewWriteThrottler(-1)
	if err := wt.Wait(context.Background(), nil); err != nil {
		t.Fatalf("Wait 0 interval: %v", err)
	}
	wt.SetInterval(40 * time.Millisecond)
	if err := wt.Wait(context.Background(), nil); err != nil {
		t.Fatalf("first Wait: %v", err)
	}
	// Context cancellation reverts slot cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := wt.Wait(ctx, nil); err == nil {
		t.Fatal("expected context deadline exceeded")
	}
	// stopCh cancellation returns context.Canceled.
	stopCh := make(chan struct{})
	go func() {
		time.Sleep(5 * time.Millisecond)
		close(stopCh)
	}()
	if err := wt.Wait(context.Background(), stopCh); err != context.Canceled {
		t.Fatalf("expected context.Canceled on stopCh, got %v", err)
	}
	// Already closed stopCh returns immediately.
	if err := wt.Wait(context.Background(), stopCh); err != context.Canceled {
		t.Fatalf("expected context.Canceled for closed stopCh, got %v", err)
	}
	// Already canceled context returns immediately.
	cCtx, cCancel := context.WithCancel(context.Background())
	cCancel()
	if err := wt.Wait(cCtx, nil); err == nil {
		t.Fatal("expected canceled error")
	}
	// Wait succeeds once interval elapses.
	wt.SetInterval(10 * time.Millisecond)
	if err := wt.Wait(context.Background(), nil); err != nil {
		t.Fatalf("Wait after short interval: %v", err)
	}
	wt.SetInterval(-5)

	// PerUserLocker serializes concurrent access for same user.
	var locker PerUserLocker
	var active atomic.Int32
	var maxActive atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := locker.Lock(" Alice ")
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			active.Add(-1)
			unlock()
		}()
	}
	wg.Wait()
	if maxActive.Load() != 1 {
		t.Fatalf("PerUserLocker did not serialize user: maxActive=%d", maxActive.Load())
	}
}

func TestParseEventsAndFirstHelpers(t *testing.T) {
	p1, ok := ParsePlaybackEvent(session.PlaybackEventPayload{UserId: "u1", ItemId: "i1", PositionTicks: 10, RuntimeTicks: 100, IsPaused: true, Played: true})
	if !ok || p1.UserID != "u1" || !p1.IsPaused || !p1.Played {
		t.Fatalf("ParsePlaybackEvent struct: %+v %v", p1, ok)
	}
	p2, ok := ParsePlaybackEvent(&session.PlaybackEventPayload{UserId: "u2", ItemId: "i2"})
	if !ok || p2.UserID != "u2" {
		t.Fatalf("ParsePlaybackEvent ptr: %+v %v", p2, ok)
	}
	if _, ok := ParsePlaybackEvent((*session.PlaybackEventPayload)(nil)); ok {
		t.Fatal("expected false for nil ptr")
	}
	if _, ok := ParsePlaybackEvent(nil); ok {
		t.Fatal("expected false for nil")
	}
	p3, ok := ParsePlaybackEvent(map[string]any{"UserID": "u3", "ItemID": "i3", "PositionTicks": int64(5), "RunTimeTicks": float64(50), "paused": true, "Played": true})
	if !ok || p3.UserID != "u3" || p3.PositionTicks != 5 || p3.RuntimeTicks != 50 {
		t.Fatalf("ParsePlaybackEvent map: %+v %v", p3, ok)
	}
	type customPlayback struct {
		UserId string `json:"user_id"`
		ItemId string `json:"item_id"`
	}
	p4, ok := ParsePlaybackEvent(customPlayback{UserId: "u4", ItemId: "i4"})
	if !ok || p4.UserID != "u4" {
		t.Fatalf("ParsePlaybackEvent json fallback: %+v %v", p4, ok)
	}

	u1 := ParseUserDataChangedEvent(session.UserDataChangedPayload{
		UserId: "u1", ChangeReason: "TogglePlayed",
		UserDataList: []session.UserDataChangedEntry{{ItemId: "i1", Played: true, PlaybackPositionTicks: 10}},
	})
	if len(u1) != 1 || u1[0].ItemID != "i1" || !u1[0].Played {
		t.Fatalf("ParseUserDataChangedEvent struct: %+v", u1)
	}
	u2 := ParseUserDataChangedEvent(&session.UserDataChangedPayload{
		UserId: "u2", UserDataList: []session.UserDataChangedEntry{{ItemId: "i2", Played: false}},
	})
	if len(u2) != 1 || u2[0].UserID != "u2" {
		t.Fatalf("ParseUserDataChangedEvent ptr: %+v", u2)
	}
	if u := ParseUserDataChangedEvent((*session.UserDataChangedPayload)(nil)); u != nil {
		t.Fatalf("expected nil for nil ptr, got %+v", u)
	}
	if u := ParseUserDataChangedEvent(nil); u != nil {
		t.Fatalf("expected nil for nil, got %+v", u)
	}
	u3 := ParseUserDataChangedEvent(map[string]any{
		"user_id": "u3", "change_reason": "TogglePlayed",
		"user_data_list": []any{
			map[string]any{"item_id": "i3", "played": true, "playback_position_ticks": 12},
			"not-a-map",
		},
	})
	if len(u3) != 1 || u3[0].ItemID != "i3" {
		t.Fatalf("ParseUserDataChangedEvent list map: %+v", u3)
	}
	u4 := ParseUserDataChangedEvent(map[string]any{"UserId": "u4", "ItemId": "i4", "Played": true})
	if len(u4) != 1 || u4[0].ItemID != "i4" {
		t.Fatalf("ParseUserDataChangedEvent single map: %+v", u4)
	}
	type customUD struct {
		UserId string `json:"user_id"`
		ItemId string `json:"item_id"`
		Played bool   `json:"played"`
	}
	u5 := ParseUserDataChangedEvent(customUD{UserId: "u5", ItemId: "i5", Played: true})
	if len(u5) != 1 || u5[0].ItemID != "i5" {
		t.Fatalf("ParseUserDataChangedEvent json fallback: %+v", u5)
	}

	if v, ok := FirstInt(map[string]any{"a": int64(7)}, "a"); !ok || v != 7 {
		t.Fatalf("FirstInt int64: %v %v", v, ok)
	}
	if v, ok := FirstInt(map[string]any{"a": float64(8)}, "a"); !ok || v != 8 {
		t.Fatalf("FirstInt float64: %v %v", v, ok)
	}
	if v, ok := FirstInt(map[string]any{"a": 9}, "a"); !ok || v != 9 {
		t.Fatalf("FirstInt int: %v %v", v, ok)
	}
	if v, ok := FirstInt64(map[string]any{"a": 9}, "a"); !ok || v != 9 {
		t.Fatalf("FirstInt64 int: %v %v", v, ok)
	}
}

func TestEventRuntimePlaybackAndSeasonSeriesSync(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	libRepo := sqlite.NewLibraryRepo(store)
	lib, err := libRepo.CreateLibrary(ctx, "TV", "tvshows", []string{"/tv"})
	if err != nil {
		t.Fatal(err)
	}
	rt := int64(10000)
	s1, e1, e2 := 1, 1, 2
	seriesID := guid.New()
	seasonID := guid.New()
	ep1ID := guid.New()
	ep2ID := guid.New()
	movieID := guid.New()

	for _, rec := range []*sqlite.ItemRecord{
		{ID: seriesID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", IsFolder: true, Name: "Dark", Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "70523"}}},
		{ID: seasonID, LibraryID: lib.ID, ParentID: seriesID, SeriesID: seriesID, Type: "Season", IsFolder: true, Name: "Season 1", IndexNumber: &s1},
		{ID: ep1ID, LibraryID: lib.ID, ParentID: seasonID, SeriesID: seriesID, SeasonID: seasonID, Type: "Episode", MediaType: "Video", Name: "Ep1", ParentIndexNumber: &s1, IndexNumber: &e1, RuntimeTicks: &rt},
		{ID: ep2ID, LibraryID: lib.ID, ParentID: seasonID, SeriesID: seriesID, SeasonID: seasonID, Type: "Episode", MediaType: "Video", Name: "Ep2", ParentIndexNumber: &s1, IndexNumber: &e2, RuntimeTicks: &rt},
		{ID: movieID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Inception", RuntimeTicks: &rt},
	} {
		if err := libRepo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	bus := eventbus.New()
	runtime := NewEventRuntime()
	runtime.SetWindows(50*time.Millisecond, 5*time.Minute, 10*time.Millisecond)

	var mu sync.Mutex
	var scrobbles []string
	var syncs []string
	scrobbleCh := make(chan string, 10)
	syncCh := make(chan string, 10)

	stop := runtime.Subscribe(bus, libRepo, Hooks{
		IsEnabled:          func() bool { return true },
		UserCanScrobble:    func(context.Context, string) bool { return true },
		UserCanSyncWatched: func(context.Context, string) bool { return true },
		Scrobble: func(_ context.Context, _ <-chan struct{}, userID string, action ScrobbleAction, item, _ *sqlite.ItemRecord, pct float64) error {
			mu.Lock()
			entry := userID + ":" + string(action) + ":" + item.ID
			scrobbles = append(scrobbles, entry)
			mu.Unlock()
			scrobbleCh <- entry
			return nil
		},
		SyncBatch: func(_ context.Context, _ <-chan struct{}, userID string, watched bool, batch []ItemWithSeries) error {
			tag := "unwatched"
			if watched {
				tag = "watched"
			}
			mu.Lock()
			entry := userID + ":" + tag + ":" + string(rune('0'+len(batch)))
			syncs = append(syncs, entry)
			mu.Unlock()
			syncCh <- entry
			return nil
		},
	})
	defer stop()

	// Start -> Pause (throttled on 2nd) -> Stop at 90% (marks completed) -> duplicate UserDataChanged skipped.
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackStart, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: movieID, PositionTicks: 1000, RuntimeTicks: rt}})
	<-scrobbleCh

	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackProgress, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: movieID, PositionTicks: 2000, RuntimeTicks: rt, IsPaused: true}})
	<-scrobbleCh
	// Second pause immediately is throttled.
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackProgress, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: movieID, PositionTicks: 2100, RuntimeTicks: rt, IsPaused: true}})
	// Unpaused clears throttle.
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackProgress, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: movieID, PositionTicks: 2200, RuntimeTicks: rt, IsPaused: false}})

	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventPlaybackStop, Payload: session.PlaybackEventPayload{UserId: "u1", ItemId: movieID, PositionTicks: 9000, RuntimeTicks: rt, Played: true}})
	<-scrobbleCh

	// Duplicate watched event after >= 80% stop must be deduped.
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventUserDataChanged, Payload: session.UserDataChangedPayload{
		UserId: "u1", ChangeReason: "PlaybackStopped",
		UserDataList: []session.UserDataChangedEntry{{ItemId: movieID, Played: true}},
	}})

	// Marking Season watched expands to 2 episodes in one batch.
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventUserDataChanged, Payload: session.UserDataChangedPayload{
		UserId: "u1", ChangeReason: "TogglePlayed",
		UserDataList: []session.UserDataChangedEntry{{ItemId: seasonID, Played: true}},
	}})
	select {
	case got := <-syncCh:
		if got != "u1:watched:2" {
			t.Fatalf("expected u1:watched:2 for season expansion, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for season sync")
	}

	// Marking Series unwatched expands to 2 episodes in one batch.
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventUserDataChanged, Payload: session.UserDataChangedPayload{
		UserId: "u1", ChangeReason: "TogglePlayed",
		UserDataList: []session.UserDataChangedEntry{{ItemId: seriesID, Played: false}},
	}})
	select {
	case got := <-syncCh:
		if got != "u1:unwatched:2" {
			t.Fatalf("expected u1:unwatched:2 for series expansion, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for series unwatched sync")
	}

	// Favorite toggle is ignored.
	bus.Publish(ctx, eventbus.Event{Type: eventbus.EventUserDataChanged, Payload: session.UserDataChangedPayload{
		UserId: "u1", ChangeReason: "ToggleFavorite",
		UserDataList: []session.UserDataChangedEntry{{ItemId: movieID, Played: true}},
	}})
	select {
	case unexpected := <-syncCh:
		t.Fatalf("unexpected sync on favorite toggle: %q", unexpected)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestTrackerUtilAdditionalBranches(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "runtime_extra.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	libRepo := sqlite.NewLibraryRepo(store)
	lib, err := libRepo.CreateLibrary(ctx, "TV", "tvshows", []string{"/tv"})
	if err != nil {
		t.Fatal(err)
	}

	s2, e1 := 2, 1
	serID := guid.New()
	seaID := guid.New()
	epID := guid.New()
	// Episode linked via ParentID=seaID (without SeasonID/SeriesID set) to exercise ParentID fallback queries.
	for _, rec := range []*sqlite.ItemRecord{
		{ID: serID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", IsFolder: true, Name: "FallbackShow"},
		{ID: seaID, LibraryID: lib.ID, ParentID: serID, Type: "Season", IsFolder: true, Name: "Season 2", IndexNumber: &s2},
		{ID: epID, LibraryID: lib.ID, ParentID: seaID, Type: "Episode", MediaType: "Video", Name: "Ep1", IndexNumber: &e1},
	} {
		if err := libRepo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	cache := make(map[string]*sqlite.ItemRecord)
	if LookupSeriesCached(ctx, libRepo, "  ", cache) != nil {
		t.Fatal("expected nil for empty seriesID")
	}
	if LookupSeriesCached(ctx, libRepo, "nonexistent", cache) != nil {
		t.Fatal("expected nil for missing seriesID")
	}
	if s := LookupSeriesCached(ctx, libRepo, serID, cache); s == nil || s.ID != serID {
		t.Fatalf("expected series lookup hit, got %+v", s)
	}
	// Second call hits memoization cache.
	if s := LookupSeriesCached(ctx, libRepo, serID, cache); s == nil || s.ID != serID {
		t.Fatalf("expected series cache hit, got %+v", s)
	}
	if item, _ := LookupItemAndSeries(ctx, libRepo, "missing"); item != nil {
		t.Fatal("expected nil for missing item")
	}

	// ExpandContainerEpisodes edge & fallback branches.
	if ExpandContainerEpisodes(ctx, nil, nil, cache) != nil {
		t.Fatal("expected nil for nil repo/container")
	}
	if ExpandContainerEpisodes(ctx, libRepo, &sqlite.ItemRecord{ID: "x", Type: "Movie"}, cache) != nil {
		t.Fatal("expected nil for Movie container")
	}
	seaRec, _ := libRepo.GetItemRecordByID(ctx, seaID)
	eps := ExpandContainerEpisodes(ctx, libRepo, seaRec, make(map[string]*sqlite.ItemRecord))
	if len(eps) != 1 || eps[0].Series == nil || eps[0].Series.ID != serID || eps[0].Item.ParentIndexNumber == nil || *eps[0].Item.ParentIndexNumber != 2 {
		t.Fatalf("unexpected season fallback expansion: %+v", eps)
	}

	// EventRuntime clock override, completion dedup expiration, and stop barrier coordination.
	rt := NewEventRuntime()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	curTime := base
	rt.SetNowFunc(func() time.Time { return curTime })
	rt.SetWindows(10*time.Second, 30*time.Second, 0)

	rt.markScrobbleCompleted("u1", "i1")
	if !rt.wasRecentlyScrobbleCompleted("u1", "i1") {
		t.Fatal("expected recently completed")
	}
	curTime = base.Add(31 * time.Second)
	if rt.wasRecentlyScrobbleCompleted("u1", "i1") {
		t.Fatal("expected completion dedup to expire")
	}

	// Stop barrier wait + closeAllInFlightStops.
	finish1 := rt.beginInFlightStop("u1", "i1")
	_ = rt.beginInFlightStop("u1", "i1") // replaces and closes prev
	finish1()
	doneWait := make(chan struct{})
	go func() {
		rt.waitInFlightStop(context.Background(), "u1", "i1")
		close(doneWait)
	}()
	time.Sleep(10 * time.Millisecond)
	rt.closeAllInFlightStops()
	<-doneWait

	// Nil bus Subscribe returns no-op stop func.
	stopNoop := rt.Subscribe(nil, libRepo, Hooks{})
	stopNoop()
}

