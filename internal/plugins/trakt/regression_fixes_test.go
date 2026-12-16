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
