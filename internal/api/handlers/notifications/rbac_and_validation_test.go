package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestNotificationsV0104AdminOnlyUserDataChangedAndMalformedRead(t *testing.T) {
	h, mux, _ := setupNotifTest(t)

	bus := eventbus.New()
	h.SubscribeEvents(bus)

	user1Auth := &middleware.AuthContext{
		User: &sqlite.UserRecord{ID: "user-1", Name: "Alice", IsAdmin: false},
	}
	adminAuth := &middleware.AuthContext{
		User: &sqlite.UserRecord{ID: "admin-1", Name: "Admin", IsAdmin: true},
	}

	// 1. Task failure notification is marked AdminOnly=true
	bus.Publish(context.Background(), eventbus.Event{
		Type: eventbus.EventTaskProgress,
		Payload: map[string]any{
			"Id":    "task-secret",
			"Name":  "Database Vacuum",
			"State": "Idle",
			"LastExecutionResult": map[string]any{
				"Status":       "Failed",
				"ErrorMessage": "internal sqlite error at /var/lib/ambra/ambra.db",
				"EndTimeUtc":   "2026-11-25T10:00:00Z",
			},
		},
	})

	// 2. EventUserDataChanged handles value, pointer, nil pointer, and map[string]any
	bus.Publish(context.Background(), eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId: "user-1",
			UserDataList: []session.UserDataChangedEntry{
				{ItemId: "movie-1", Played: true},
			},
		},
	})
	bus.Publish(context.Background(), eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: &session.UserDataChangedPayload{
			UserId: "user-1",
			UserDataList: []session.UserDataChangedEntry{
				{ItemId: "movie-2", IsFavorite: true},
			},
		},
	})
	bus.Publish(context.Background(), eventbus.Event{
		Type:    eventbus.EventUserDataChanged,
		Payload: (*session.UserDataChangedPayload)(nil),
	})
	bus.Publish(context.Background(), eventbus.Event{
		Type: eventbus.EventUserDataChanged,
		Payload: session.UserDataChangedPayload{
			UserId: "user-1",
			UserDataList: []session.UserDataChangedEntry{
				{ItemId: "movie-3"},
				{ItemId: "movie-4"},
			},
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.RLock()
		n := len(h.state.Items)
		h.mu.RUnlock()
		if n >= 4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Non-admin user-1 MUST see only the 3 UserDataChanged notifications, NOT the AdminOnly task failure!
	recListUser := doReqWithAuth(t, mux, user1Auth, http.MethodGet, "/Notifications/user-1", nil)
	if recListUser.Code != http.StatusOK {
		t.Fatalf("user-1 list status=%d", recListUser.Code)
	}
	var userList NotificationResult
	_ = json.Unmarshal(recListUser.Body.Bytes(), &userList)
	if userList.TotalRecordCount != 3 {
		t.Fatalf("expected 3 non-admin notifications for user-1, got %d (%+v)", userList.TotalRecordCount, userList.Notifications)
	}
	for _, n := range userList.Notifications {
		if n.AdminOnly {
			t.Fatalf("AdminOnly notification leaked to non-admin: %+v", n)
		}
	}

	recSumUser := doReqWithAuth(t, mux, user1Auth, http.MethodGet, "/Notifications/user-1/Summary", nil)
	var userSum NotificationsSummary
	_ = json.Unmarshal(recSumUser.Body.Bytes(), &userSum)
	if userSum.UnreadCount != 3 || userSum.MaxUnreadNotificationLevel != "Normal" {
		t.Fatalf("expected user-1 summary UnreadCount=3 Normal (excluding AdminOnly Error), got %+v", userSum)
	}

	// Admin CAN see the AdminOnly task failure notification in list and summary
	recListAdmin := doReqWithAuth(t, mux, adminAuth, http.MethodGet, "/Notifications/admin-1", nil)
	var adminList NotificationResult
	_ = json.Unmarshal(recListAdmin.Body.Bytes(), &adminList)
	if adminList.TotalRecordCount != 1 || !adminList.Notifications[0].AdminOnly {
		t.Fatalf("expected admin to see 1 AdminOnly notification, got %+v", adminList)
	}
	recSumAdmin := doReqWithAuth(t, mux, adminAuth, http.MethodGet, "/Notifications/admin-1/Summary", nil)
	var adminSum NotificationsSummary
	_ = json.Unmarshal(recSumAdmin.Body.Bytes(), &adminSum)
	if adminSum.UnreadCount != 1 || adminSum.MaxUnreadNotificationLevel != "Error" {
		t.Fatalf("expected admin summary UnreadCount=1 Error, got %+v", adminSum)
	}

	// 3. POST /Notifications/{UserId}/Read rejects invalid JSON with 400 and does NOT silently mark all read!
	for _, badBody := range []string{"{bad-json", `{"Ids": "not-an-array"}`} {
		req := doReqWithAuthRaw(t, mux, user1Auth, http.MethodPost, "/Notifications/user-1/Read", badBody)
		if req.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for malformed JSON %q, got %d", badBody, req.Code)
		}
	}
	// Verify all 3 notifications for user-1 are STILL unread!
	recSumAfterBad := doReqWithAuth(t, mux, user1Auth, http.MethodGet, "/Notifications/user-1/Summary", nil)
	userSum = NotificationsSummary{}
	_ = json.Unmarshal(recSumAfterBad.Body.Bytes(), &userSum)
	if userSum.UnreadCount != 3 {
		t.Fatalf("malformed JSON must not mark notifications read; got UnreadCount=%d", userSum.UnreadCount)
	}

	// Empty body DOES mark all visible notifications read (204)
	if r := doReqWithAuthRaw(t, mux, user1Auth, http.MethodPost, "/Notifications/user-1/Read", ""); r.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for empty body mark-all-read, got %d", r.Code)
	}
	recSumAfterAll := doReqWithAuth(t, mux, user1Auth, http.MethodGet, "/Notifications/user-1/Summary", nil)
	userSum = NotificationsSummary{}
	_ = json.Unmarshal(recSumAfterAll.Body.Bytes(), &userSum)
	if userSum.UnreadCount != 0 {
		t.Fatalf("expected 0 unread after empty-body Read, got %+v", userSum)
	}
}

func doReqWithAuthRaw(t *testing.T, mux *http.ServeMux, ac *middleware.AuthContext, method, target, rawBody string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if rawBody == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, bytes.NewBufferString(rawBody))
	}
	req.Header.Set("Content-Type", "application/json")
	if ac != nil {
		req = req.WithContext(middleware.WithAuthContext(req.Context(), ac))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestSendTestNotificationForServiceSkipsGlobalAndOtherServices(t *testing.T) {
	h, _, st := setupNotifTest(t)
	defer h.Close()

	var globalHits, userOwnHits, userOtherHits int
	hitCh := make(chan string, 4)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCh <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	h.SetHTTPClient(receiver.Client())

	cfgPayload, err := json.Marshal(map[string]any{
		"notification_services": []map[string]any{
			{
				"Id":      "svc-global-admin",
				"Name":    "Global Admin Webhook",
				"UserId":  "",
				"Enabled": true,
				"Events":  []string{"*"},
				"Options": map[string]string{"Url": receiver.URL + "/global"},
			},
			{
				"Id":      "svc-user-own",
				"Name":    "Alice Own Webhook",
				"UserId":  "user-alice",
				"Enabled": true,
				"Events":  []string{"*"},
				"Options": map[string]string{"Url": receiver.URL + "/own"},
			},
			{
				"Id":      "svc-user-second",
				"Name":    "Alice Second Webhook",
				"UserId":  "user-alice",
				"Enabled": true,
				"Events":  []string{"*"},
				"Options": map[string]string{"Url": receiver.URL + "/second"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Writer.ExecContext(context.Background(),
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		compatExtStateConfigKey, string(cfgPayload), time.Now().UTC().Unix(),
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.SendTestNotificationForService(context.Background(), "user-alice", "svc-user-own", "Test", "Body"); err != nil {
		t.Fatalf("SendTestNotificationForService: %v", err)
	}

	// Wait for the targeted own service dispatch, then verify no other service was called.
	select {
	case p := <-hitCh:
		switch p {
		case "/own":
			userOwnHits++
		case "/global":
			globalHits++
		case "/second":
			userOtherHits++
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for own user notification webhook delivery")
	}

	// Drain briefly to ensure no extra dispatches to global or other services occur.
	select {
	case p := <-hitCh:
		t.Fatalf("unexpected extra webhook dispatch to %q", p)
	case <-time.After(150 * time.Millisecond):
	}

	if userOwnHits != 1 || globalHits != 0 || userOtherHits != 0 {
		t.Fatalf("expected own=1 global=0 other=0, got own=%d global=%d other=%d", userOwnHits, globalHits, userOtherHits)
	}

	// Even without targetServiceID, a user-scoped SendTestNotification must NEVER dispatch to global admin services.
	if err := h.SendTestNotification(context.Background(), "user-alice", "Test2", "Body2"); err != nil {
		t.Fatalf("SendTestNotification: %v", err)
	}
	seen := map[string]int{}
	for i := 0; i < 2; i++ {
		select {
		case p := <-hitCh:
			seen[p]++
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for user webhooks (got %v)", seen)
		}
	}
	select {
	case p := <-hitCh:
		t.Fatalf("unexpected extra webhook dispatch (likely global admin service): %q", p)
	case <-time.After(150 * time.Millisecond):
	}
	if seen["/global"] != 0 || seen["/own"] != 1 || seen["/second"] != 1 {
		t.Fatalf("expected only user webhooks (/own=1,/second=1) and /global=0, got %v", seen)
	}
}

func TestSendTestNotificationWithScopeBypassesEventsAndScopesGlobalVsTargeted(t *testing.T) {
	h, _, st := setupNotifTest(t)
	defer h.Close()

	hitCh := make(chan string, 8)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCh <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	h.SetHTTPClient(receiver.Client())

	cfgPayload, err := json.Marshal(map[string]any{
		"notification_services": []map[string]any{
			{
				"Id":      "svc-global-default-events",
				"Name":    "Global Default Events",
				"UserId":  "",
				"Enabled": true,
				"Events":  []string{"LibraryChanged", "PlaybackStart", "PlaybackStop", "TaskFailed"},
				"Options": map[string]string{"Url": receiver.URL + "/global-default"},
			},
			{
				"Id":      "svc-alice-default-events",
				"Name":    "Alice Default Events",
				"UserId":  "user-alice",
				"Enabled": true,
				"Events":  []string{"LibraryChanged", "TaskFailed"},
				"Options": map[string]string{"Url": receiver.URL + "/alice-default"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Writer.ExecContext(context.Background(),
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		compatExtStateConfigKey, string(cfgPayload), time.Now().UTC().Unix(),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Logged-in admin (callerID="admin-user", callerIsAdmin=true) with targetID="" dispatches ONLY to global services,
	// bypassing the explicit Events filter that lacks "NotificationTest".
	if err := h.SendTestNotificationWithScope(context.Background(), "admin-user", "", true, "Admin Test", "Global"); err != nil {
		t.Fatalf("SendTestNotificationWithScope admin global: %v", err)
	}
	select {
	case got := <-hitCh:
		if got != "/global-default" {
			t.Fatalf("expected /global-default for admin global test, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for global service test webhook")
	}
	select {
	case extra := <-hitCh:
		t.Fatalf("unexpected extra webhook during admin global test: %q", extra)
	case <-time.After(150 * time.Millisecond):
	}

	// 2. Admin targeting a specific user-owned service ID delivers ONLY to that service (bypassing Events filter).
	if err := h.SendTestNotificationWithScope(context.Background(), "admin-user", "svc-alice-default-events", true, "Admin Targeted", "Alice"); err != nil {
		t.Fatalf("SendTestNotificationWithScope admin targeted: %v", err)
	}
	select {
	case got := <-hitCh:
		if got != "/alice-default" {
			t.Fatalf("expected /alice-default for admin targeted test, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for admin-targeted user service test webhook")
	}
	select {
	case extra := <-hitCh:
		t.Fatalf("unexpected extra webhook during admin targeted test: %q", extra)
	case <-time.After(150 * time.Millisecond):
	}
}


