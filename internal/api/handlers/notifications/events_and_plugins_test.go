package notifications

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/plugins"
)

type stubNotifierPlugin struct {
	manifest plugins.Manifest
	panicOn  bool
	ch       chan plugins.NotificationPayload
}

func (s *stubNotifierPlugin) Manifest() plugins.Manifest          { return s.manifest }
func (s *stubNotifierPlugin) Configure(cfg map[string]any) error  { return nil }
func (s *stubNotifierPlugin) Notify(_ context.Context, p plugins.NotificationPayload) error {
	if s.panicOn {
		panic("boom from notifier plugin")
	}
	if s.ch != nil {
		s.ch <- p
	}
	return nil
}

func TestNotificationsSuppressPlaybackProgressHeartbeatFlood(t *testing.T) {
	h, _, _ := setupNotifTest(t)
	defer h.Close()
	ctx := context.Background()

	bus := eventbus.New()
	h.SubscribeEvents(bus)

	// Simulate 10 periodic 15-second playback progress heartbeats (Played==false && IsFavorite==false).
	for i := 1; i <= 10; i++ {
		bus.Publish(ctx, eventbus.Event{
			Type: eventbus.EventUserDataChanged,
			Payload: session.UserDataChangedPayload{
				UserId: "user-1",
				UserDataList: []session.UserDataChangedEntry{
					{
						ItemId:                "movie-1",
						PlaybackPositionTicks: int64(i) * 15 * 10_000_000,
						Played:                false,
						IsFavorite:            false,
					},
				},
			},
		})
	}
	time.Sleep(120 * time.Millisecond)

	h.mu.RLock()
	afterHeartbeats := len(h.state.Items)
	h.mu.RUnlock()
	if afterHeartbeats != 0 {
		t.Fatalf("expected 0 notifications for periodic playback progress heartbeats, got %d", afterHeartbeats)
	}

	// Meaningful Played and IsFavorite transitions must still be recorded.
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       "user-1",
			UserDataList: []session.UserDataChangedEntry{{ItemId: "movie-1", Played: true}},
		},
	})
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId:       "user-1",
			UserDataList: []session.UserDataChangedEntry{{ItemId: "movie-2", IsFavorite: true}},
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.RLock()
		n := len(h.state.Items)
		h.mu.RUnlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.mu.RLock()
	got := len(h.state.Items)
	h.mu.RUnlock()
	if got != 2 {
		t.Fatalf("expected 2 notifications for Played and IsFavorite transitions, got %d", got)
	}
}

func TestNotificationsPlaybackStartStopSubscription(t *testing.T) {
	h, _, _ := setupNotifTest(t)
	defer h.Close()
	ctx := context.Background()

	bus := eventbus.New()
	h.SubscribeEvents(bus)

	// Empty UserId must be ignored
	bus.Publish(ctx, eventbus.Event{
		Type:    eventbus.EventPlaybackStart,
		Payload: session.PlaybackEventPayload{UserId: "", ItemId: "m0"},
	})
	// Valid PlaybackStart & PlaybackStop
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventPlaybackStart,
		Payload: session.PlaybackEventPayload{
			UserId:   "user-1",
			UserName: "Alice",
			ItemId:   "movie-42",
		},
	})
	bus.Publish(ctx, eventbus.Event{
		Type: eventbus.EventPlaybackStop,
		Payload: &session.PlaybackEventPayload{
			UserId:   "user-1",
			UserName: "Alice",
			ItemId:   "movie-42",
			Played:   true,
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.RLock()
		n := len(h.state.Items)
		h.mu.RUnlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.mu.RLock()
	items := append([]Notification(nil), h.state.Items...)
	h.mu.RUnlock()
	if len(items) != 2 {
		t.Fatalf("expected 2 playback notifications, got %d (%+v)", len(items), items)
	}
	var sawStart, sawStop bool
	for _, it := range items {
		if it.UserId != "user1" || it.AdminOnly {
			t.Fatalf("expected user-scoped notification for user1, got %+v", it)
		}
		if it.Name == "Playback Started" && strings.Contains(it.Description, "movie-42") {
			sawStart = true
		}
		if it.Name == "Playback Stopped" && strings.Contains(it.Description, "completed") {
			sawStop = true
		}
	}
	if !sawStart || !sawStop {
		t.Fatalf("expected both Playback Started and Playback Stopped notifications, got %+v", items)
	}
}

func TestNotificationsUpdateEventAliasNormalization(t *testing.T) {
	h, _, st := setupNotifTest(t)
	defer h.Close()
	ctx := context.Background()

	if !matchesConfiguredEvents([]string{"SystemUpdateAvailable"}, "ApplicationUpdateAvailable", "New Version") {
		t.Fatal("expected SystemUpdateAvailable subscription to match ApplicationUpdateAvailable event")
	}
	if !matchesConfiguredEvents([]string{"ApplicationUpdateAvailable"}, "SystemUpdateAvailable", "New Version") {
		t.Fatal("expected ApplicationUpdateAvailable subscription to match SystemUpdateAvailable event")
	}

	gotEvents := make(chan string, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		ev, _ := body["Event"].(string)
		gotEvents <- r.Header.Get("X-Ambra-Notification") + "|" + ev
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	h.SetHTTPClient(receiver.Client())

	svcState := fmt.Sprintf(`{"notification_services":[{"Id":"svc-upd","Name":"UpdateHook","Enabled":true,"Events":["SystemUpdateAvailable"],"Options":{"Url":%q}}]}`, receiver.URL)
	if _, err := st.Writer.ExecContext(ctx, `INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES('compatext:state', ?, 1)`, svcState); err != nil {
		t.Fatal(err)
	}

	if err := h.NotifyAdmin(ctx, "Update v1.0", "Release notes", "https://example.com/release", "ApplicationUpdateAvailable"); err != nil {
		t.Fatalf("NotifyAdmin: %v", err)
	}

	select {
	case got := <-gotEvents:
		if got != "SystemUpdateAvailable|SystemUpdateAvailable" {
			t.Fatalf("expected normalized SystemUpdateAvailable event, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for normalized update webhook delivery")
	}
}

func TestNotificationsPluginNotifierAsyncDispatchAndPanicSafety(t *testing.T) {
	h, _, _ := setupNotifTest(t)
	defer h.Close()
	ctx := context.Background()

	reg := plugins.NewRegistry()
	enabledCh := make(chan plugins.NotificationPayload, 4)
	disabledCh := make(chan plugins.NotificationPayload, 4)

	reg.Register(&stubNotifierPlugin{
		manifest: plugins.Manifest{
			ID:       "test.notifier.panic",
			Name:     "Panicking Notifier",
			Enabled:  true,
			Priority: 1,
			Kinds:    []plugins.Kind{plugins.KindNotifier},
		},
		panicOn: true,
	})
	reg.Register(&stubNotifierPlugin{
		manifest: plugins.Manifest{
			ID:       "test.notifier.ok",
			Name:     "Enabled Notifier",
			Enabled:  true,
			Priority: 2,
			Kinds:    []plugins.Kind{plugins.KindNotifier},
		},
		ch: enabledCh,
	})
	reg.Register(&stubNotifierPlugin{
		manifest: plugins.Manifest{
			ID:       "test.notifier.disabled",
			Name:     "Disabled Notifier",
			Enabled:  false,
			Priority: 3,
			Kinds:    []plugins.Kind{plugins.KindNotifier},
		},
		ch: disabledCh,
	})

	h.SetPluginRegistry(reg)

	if err := h.NotifyAdmin(ctx, "Server Update", "v0.19.8 available", "/web/#/dashboard", "ApplicationUpdateAvailable"); err != nil {
		t.Fatalf("NotifyAdmin: %v", err)
	}

	select {
	case got := <-enabledCh:
		if got.Event != "SystemUpdateAvailable" || got.Title != "Server Update" || got.Message != "v0.19.8 available" {
			t.Fatalf("unexpected plugin notification payload: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for enabled Notifier plugin delivery")
	}

	select {
	case got := <-disabledCh:
		t.Fatalf("disabled Notifier plugin should not receive notifications, got %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

type mutatingNotifierPlugin struct {
	manifest plugins.Manifest
	tag      string
	entered  chan struct{}
	release  <-chan struct{}
	done     chan map[string]any
}

func (m *mutatingNotifierPlugin) Manifest() plugins.Manifest         { return m.manifest }
func (m *mutatingNotifierPlugin) Configure(cfg map[string]any) error { return nil }
func (m *mutatingNotifierPlugin) Notify(_ context.Context, p plugins.NotificationPayload) error {
	m.entered <- struct{}{}
	<-m.release
	for i := 0; i < 64; i++ {
		p.Data[fmt.Sprintf("%s-%d", m.tag, i)] = m.tag
		p.Data["mutated_by"] = m.tag
		_ = p.Data["id"]
	}
	m.done <- p.Data
	return nil
}

func TestNotificationsPluginNotifierIsolatedPayloadDataRace(t *testing.T) {
	h, _, _ := setupNotifTest(t)
	defer h.Close()
	ctx := context.Background()

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	doneA := make(chan map[string]any, 1)
	doneB := make(chan map[string]any, 1)

	reg := plugins.NewRegistry()
	reg.Register(&mutatingNotifierPlugin{
		manifest: plugins.Manifest{
			ID:       "test.notifier.mutate.a",
			Name:     "Mutator A",
			Enabled:  true,
			Priority: 1,
			Kinds:    []plugins.Kind{plugins.KindNotifier},
		},
		tag:     "A",
		entered: entered,
		release: release,
		done:    doneA,
	})
	reg.Register(&mutatingNotifierPlugin{
		manifest: plugins.Manifest{
			ID:       "test.notifier.mutate.b",
			Name:     "Mutator B",
			Enabled:  true,
			Priority: 2,
			Kinds:    []plugins.Kind{plugins.KindNotifier},
		},
		tag:     "B",
		entered: entered,
		release: release,
		done:    doneB,
	})
	h.SetPluginRegistry(reg)

	if err := h.NotifyAdmin(ctx, "Concurrent Test", "Isolated data map", "", "LibraryChanged"); err != nil {
		t.Fatalf("NotifyAdmin: %v", err)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for both notifiers to start concurrently")
		}
	}
	close(release)

	var mapA, mapB map[string]any
	select {
	case mapA = <-doneA:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notifier A")
	}
	select {
	case mapB = <-doneB:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notifier B")
	}

	if mapA["mutated_by"] != "A" {
		t.Fatalf("expected notifier A map to remain isolated, got mutated_by=%v", mapA["mutated_by"])
	}
	if _, leaked := mapA["B-0"]; leaked {
		t.Fatalf("notifier B mutation leaked into notifier A payload.Data")
	}
	if mapB["mutated_by"] != "B" {
		t.Fatalf("expected notifier B map to remain isolated, got mutated_by=%v", mapB["mutated_by"])
	}
	if _, leaked := mapB["A-0"]; leaked {
		t.Fatalf("notifier A mutation leaked into notifier B payload.Data")
	}
}

