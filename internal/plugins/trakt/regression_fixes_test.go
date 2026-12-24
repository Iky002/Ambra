package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestEventPlaybackStop_PlayedBelowThresholdDoesNotSuppressHistorySync(t *testing.T) {
	reqCh := make(chan capturedRequest, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqCh <- capturedRequest{Method: r.Method, Path: r.URL.Path, Headers: r.Header.Clone(), Body: body}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	repo := openTestLibraryRepo(t)
	ctx := context.Background()
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{"/media"})
	if err != nil {
		t.Fatal(err)
	}
	movie := &sqlite.ItemRecord{
		ID:           "mov-played-low-pct",
		LibraryID:    lib.ID,
		Type:         "Movie",
		MediaType:    "Video",
		Name:         "Arrival",
		RuntimeTicks: int64Ptr(10_000_000_000),
	}
	if err := repo.UpsertItem(ctx, movie); err != nil {
		t.Fatal(err)
	}

	bus := eventbus.New()
	p := New()
	p.SetHTTPClient(srv.Client())
	p.minWriteInterval = 0
	_ = configureTestPlugin(t, p, map[string]any{
		"enabled":           true,
		"client_id":         "cid",
		"access_token":      "tok",
		"base_url":          srv.URL,
		"user_id":           "u-1",
		"scrobble_playback": true,
		"sync_watched":      true,
	})
	unsub := p.SubscribeEvents(bus, repo)
	defer unsub()

	// Stop at 50% progress (< 80%) even though ev.Played is true.
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventPlaybackStop,
		Payload: session.PlaybackEventPayload{
			UserId:        "u-1",
			ItemId:        movie.ID,
			PositionTicks: 5_000_000_000,
			RuntimeTicks:  10_000_000_000,
			Played:        true,
		},
	})
	req1 := waitReq(t, reqCh)
	if req1.Path != "/scrobble/stop" {
		t.Fatalf("expected /scrobble/stop first, got %s", req1.Path)
	}

	// Subsequent EventUserDataChanged(Played=true) must still trigger /sync/history.
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId: "u-1",
			UserDataList: []session.UserDataChangedEntry{
				{ItemId: movie.ID, Played: true},
			},
		},
	})
	req2 := waitReq(t, reqCh)
	if req2.Path != "/sync/history" {
		t.Fatalf("expected /sync/history after sub-80%% stop, got %s", req2.Path)
	}
}

func TestBuildBatchSyncHistoryPayload_SkipsEpisodesMissingNumbers(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	series := &sqlite.ItemRecord{
		ID:   "ser-1",
		Type: "Series",
		Name: "Andor",
	}

	// 1. Only episodes missing season or episode number -> nil payload (no season:0/episode:0 or empty show).
	missingOnly := []itemWithSeries{
		{
			item:   &sqlite.ItemRecord{ID: "ep-no-season", Type: "Episode", SeriesID: series.ID, IndexNumber: intPtr(1)},
			series: series,
		},
		{
			item:   &sqlite.ItemRecord{ID: "ep-no-num", Type: "Episode", SeriesID: series.ID, ParentIndexNumber: intPtr(1)},
			series: series,
		},
		{
			item:   &sqlite.ItemRecord{ID: "ep-no-both", Type: "Episode", SeriesID: series.ID},
			series: series,
		},
	}
	if payload := buildBatchSyncHistoryPayload(missingOnly); payload != nil {
		t.Fatalf("expected nil payload when all episodes miss season/episode numbers, got %+v", payload)
	}

	// 2. Mix of invalid and valid episodes -> only valid episodes included.
	mixed := append(missingOnly,
		itemWithSeries{
			item:   &sqlite.ItemRecord{ID: "ep-valid", Type: "Episode", SeriesID: series.ID, ParentIndexNumber: intPtr(1), IndexNumber: intPtr(3)},
			series: series,
		},
		itemWithSeries{
			item:   &sqlite.ItemRecord{ID: "ep-special", Type: "Episode", SeriesID: series.ID, ParentIndexNumber: intPtr(0), IndexNumber: intPtr(1)},
			series: series,
		},
	)
	payload := buildBatchSyncHistoryPayload(mixed)
	if payload == nil || len(payload.Shows) != 1 {
		t.Fatalf("expected 1 show in payload, got %+v", payload)
	}
	if len(payload.Shows[0].Seasons) != 2 {
		t.Fatalf("expected 2 valid seasons, got %+v", payload.Shows[0].Seasons)
	}
	for _, s := range payload.Shows[0].Seasons {
		for _, ep := range s.Episodes {
			if ep.Number == 0 {
				t.Fatalf("unexpected episode 0 in season %d: %+v", s.Number, payload.Shows[0].Seasons)
			}
		}
	}
}

func TestThrottleWrite_CanceledContextRevertsSlot(t *testing.T) {
	p := New()
	p.minWriteInterval = 250 * time.Millisecond

	// First write acquires slot immediately.
	if err := p.throttleWrite(context.Background(), nil); err != nil {
		t.Fatalf("first throttleWrite failed: %v", err)
	}
	p.writeRateMu.Lock()
	firstSlot := p.lastWriteAt
	p.writeRateMu.Unlock()

	// Pre-canceled context must not advance lastWriteAt.
	preCanceled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	if err := p.throttleWrite(preCanceled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-canceled ctx, got %v", err)
	}
	p.writeRateMu.Lock()
	afterPre := p.lastWriteAt
	p.writeRateMu.Unlock()
	if !afterPre.Equal(firstSlot) {
		t.Fatalf("expected lastWriteAt unchanged after pre-canceled ctx: got %v want %v", afterPre, firstSlot)
	}

	// Waiting caller whose context cancels mid-wait must revert its reserved slot.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelWait()
	if err := p.throttleWrite(waitCtx, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	p.writeRateMu.Lock()
	afterCancel := p.lastWriteAt
	p.writeRateMu.Unlock()
	if !afterCancel.Equal(firstSlot) {
		t.Fatalf("expected lastWriteAt reverted to %v after canceled wait, got %v", firstSlot, afterCancel)
	}
}

func TestEventUserDataChanged_ExpandsSeriesAndSeasonToEpisodes(t *testing.T) {
	reqCh := make(chan capturedRequest, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqCh <- capturedRequest{Method: r.Method, Path: r.URL.Path, Headers: r.Header.Clone(), Body: body}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	repo := openTestLibraryRepo(t)
	ctx := context.Background()
	lib, err := repo.CreateLibrary(ctx, "TV Shows", "tvshows", []string{"/tv"})
	if err != nil {
		t.Fatal(err)
	}

	intPtr := func(v int) *int { return &v }
	series := &sqlite.ItemRecord{
		ID:             "seriesexp1",
		LibraryID:      lib.ID,
		ParentID:       lib.ID,
		Type:           "Series",
		Name:           "Severance",
		ProductionYear: intPtr(2022),
		Extra:          sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "95396"}},
	}
	if err := repo.UpsertItem(ctx, series); err != nil {
		t.Fatal(err)
	}
	season1 := &sqlite.ItemRecord{
		ID:          "seasonexp1",
		LibraryID:   lib.ID,
		ParentID:    series.ID,
		SeriesID:    series.ID,
		Type:        "Season",
		Name:        "Season 1",
		IndexNumber: intPtr(1),
	}
	season2 := &sqlite.ItemRecord{
		ID:          "seasonexp2",
		LibraryID:   lib.ID,
		ParentID:    series.ID,
		SeriesID:    series.ID,
		Type:        "Season",
		Name:        "Season 2",
		IndexNumber: intPtr(2),
	}
	for _, s := range []*sqlite.ItemRecord{season1, season2} {
		if err := repo.UpsertItem(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	eps := []*sqlite.ItemRecord{
		{
			ID: "eps1e1", LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, SeasonID: season1.ID,
			Type: "Episode", MediaType: "Video", Name: "S1E1", ParentIndexNumber: intPtr(1), IndexNumber: intPtr(1),
		},
		{
			ID: "eps1e2", LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, SeasonID: season1.ID,
			Type: "Episode", MediaType: "Video", Name: "S1E2", ParentIndexNumber: intPtr(1), IndexNumber: intPtr(2),
		},
		{
			ID: "eps2e1", LibraryID: lib.ID, ParentID: season2.ID, SeriesID: series.ID, SeasonID: season2.ID,
			Type: "Episode", MediaType: "Video", Name: "S2E1", ParentIndexNumber: intPtr(2), IndexNumber: intPtr(1),
		},
	}
	for _, rec := range eps {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	bus := eventbus.New()
	p := New()
	p.SetHTTPClient(srv.Client())
	p.minWriteInterval = 0
	_ = configureTestPlugin(t, p, map[string]any{
		"enabled":           true,
		"client_id":         "cid",
		"access_token":      "tok",
		"base_url":          srv.URL,
		"user_id":           "u-1",
		"scrobble_playback": true,
		"sync_watched":      true,
	})
	unsub := p.SubscribeEvents(bus, repo)
	defer unsub()

	extractShowSeasons := func(body map[string]any) map[int][]int {
		out := map[int][]int{}
		shows, _ := body["shows"].([]any)
		if len(shows) != 1 {
			t.Fatalf("expected 1 show in payload, got %+v", body)
		}
		showMap := shows[0].(map[string]any)
		seasons, _ := showMap["seasons"].([]any)
		for _, rawS := range seasons {
			sm := rawS.(map[string]any)
			sNum := int(sm["number"].(float64))
			for _, rawEp := range sm["episodes"].([]any) {
				epNum := int(rawEp.(map[string]any)["number"].(float64))
				out[sNum] = append(out[sNum], epNum)
			}
		}
		return out
	}

	// 1. Mark entire Series played -> expands all 3 episodes across seasons 1 & 2 to /sync/history.
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       "u-1",
			ChangeReason: "TogglePlayed",
			UserDataList: []session.UserDataChangedEntry{{ItemId: series.ID, Played: true}},
		},
	})
	req1 := waitReq(t, reqCh)
	if req1.Path != "/sync/history" {
		t.Fatalf("expected /sync/history for series played, got %s", req1.Path)
	}
	got1 := extractShowSeasons(req1.Body)
	if len(got1[1]) != 2 || len(got1[2]) != 1 {
		t.Fatalf("expected S1:[1,2] and S2:[1], got %+v", got1)
	}

	// 2. Mark Season 1 unplayed -> expands only Season 1's 2 episodes to /sync/history/remove.
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       "u-1",
			ChangeReason: "TogglePlayed",
			UserDataList: []session.UserDataChangedEntry{{ItemId: season1.ID, Played: false}},
		},
	})
	req2 := waitReq(t, reqCh)
	if req2.Path != "/sync/history/remove" {
		t.Fatalf("expected /sync/history/remove for season unplayed, got %s", req2.Path)
	}
	got2 := extractShowSeasons(req2.Body)
	if len(got2) != 1 || len(got2[1]) != 2 {
		t.Fatalf("expected only S1:[1,2] removed, got %+v", got2)
	}

	// 3. Mark Season 2 played -> expands only Season 2's 1 episode to /sync/history.
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       "u-1",
			ChangeReason: "TogglePlayed",
			UserDataList: []session.UserDataChangedEntry{{ItemId: season2.ID, Played: true}},
		},
	})
	req3 := waitReq(t, reqCh)
	if req3.Path != "/sync/history" {
		t.Fatalf("expected /sync/history for season 2 played, got %s", req3.Path)
	}
	got3 := extractShowSeasons(req3.Body)
	if len(got3) != 1 || len(got3[2]) != 1 || got3[2][0] != 1 {
		t.Fatalf("expected only S2:[1] synced, got %+v", got3)
	}

	// 4. Mark entire Series unplayed -> expands all 3 episodes to /sync/history/remove.
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       "u-1",
			ChangeReason: "TogglePlayed",
			UserDataList: []session.UserDataChangedEntry{{ItemId: series.ID, Played: false}},
		},
	})
	req4 := waitReq(t, reqCh)
	if req4.Path != "/sync/history/remove" {
		t.Fatalf("expected /sync/history/remove for series unplayed, got %s", req4.Path)
	}
	got4 := extractShowSeasons(req4.Body)
	if len(got4[1]) != 2 || len(got4[2]) != 1 {
		t.Fatalf("expected all 3 episodes removed for series, got %+v", got4)
	}
}

func TestSyncUnwatchedAndShowGroupingKeyBranches(t *testing.T) {
	var hitPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"deleted":{"movies":1}}`))
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	p.minWriteInterval = 0
	_ = configureTestPlugin(t, p, map[string]any{
		"enabled":      true,
		"client_id":    "cid",
		"access_token": "tok",
		"base_url":     srv.URL,
		"user_id":      "u-1",
		"sync_watched": true,
	})

	movie := &sqlite.ItemRecord{
		ID:    "m-unwatch",
		Type:  "Movie",
		Name:  "Inception",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"tmdb": "27205"}},
	}
	if err := p.SyncUnwatched(context.Background(), "u-1", movie, nil); err != nil {
		t.Fatalf("SyncUnwatched failed: %v", err)
	}
	if hitPath != "/sync/history/remove" {
		t.Fatalf("expected /sync/history/remove, got %q", hitPath)
	}

	// Cover showGroupingKey fallback branches (seriesID, item.SeriesID, tmdb, tvdb, imdb, title+year)
	if got := showGroupingKey(&sqlite.ItemRecord{SeriesID: "s-item"}, nil, traktShow{}); got != "id:s-item" {
		t.Fatalf("unexpected key: %s", got)
	}
	if got := showGroupingKey(nil, nil, traktShow{IDs: &traktIDs{Tmdb: 42}}); got != "tmdb:42" {
		t.Fatalf("unexpected key: %s", got)
	}
	if got := showGroupingKey(nil, nil, traktShow{IDs: &traktIDs{Tvdb: 99}}); got != "tvdb:99" {
		t.Fatalf("unexpected key: %s", got)
	}
	if got := showGroupingKey(nil, nil, traktShow{IDs: &traktIDs{Imdb: "TT12345"}}); got != "imdb:tt12345" {
		t.Fatalf("unexpected key: %s", got)
	}
	if got := showGroupingKey(nil, nil, traktShow{Title: "Demo Show", Year: 2024}); got != "title:demo show:2024" {
		t.Fatalf("unexpected key: %s", got)
	}
}

