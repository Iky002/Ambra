package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/scheduler"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestLateTaskTriggersPersistAcrossRestartAndActivityEventsPublish(t *testing.T) {
	t.Setenv("AMBRA_ADMIN_PASS", "admin12345")
	tmp := t.TempDir()

	// 1. Boot first server and set a custom trigger on a late-registered task ("auto-download-subtitles").
	cfg1 := config.Default(tmp)
	srv1, err := New(context.Background(), cfg1)
	if err != nil {
		t.Fatalf("server.New #1: %v", err)
	}
	customTicks := int64(3 * 3600 * 10_000_000)
	if err := srv1.Scheduler.SetTriggers("auto-download-subtitles", []scheduler.TaskTriggerInfo{
		{Type: "IntervalTrigger", IntervalTicks: &customTicks},
	}); err != nil {
		t.Fatalf("SetTriggers(auto-download-subtitles): %v", err)
	}
	if err := srv1.Close(); err != nil {
		t.Fatalf("srv1.Close: %v", err)
	}

	// 2. Boot second server against the same DB -> late-registered task trigger MUST be restored!
	cfg2 := config.Default(tmp)
	srv2, err := New(context.Background(), cfg2)
	if err != nil {
		t.Fatalf("server.New #2: %v", err)
	}
	defer func() { _ = srv2.Close() }()

	task, ok := srv2.Scheduler.Get("auto-download-subtitles")
	if !ok {
		t.Fatal("expected auto-download-subtitles task registered")
	}
	if len(task.Triggers) != 1 || task.Triggers[0].IntervalTicks == nil || *task.Triggers[0].IntervalTicks != customTicks {
		t.Fatalf("expected persisted custom trigger %d restored after restart, got %+v", customTicks, task.Triggers)
	}

	// 3. ActivityLog creation publishes EventActivityLogCreated on srv2.Bus.
	var received atomic.Int32
	srv2.Bus.Subscribe(eventbus.EventActivityLogCreated, func(_ context.Context, e eventbus.Event) {
		if e.Payload != nil {
			received.Add(1)
		}
	})

	userRepo := sqlite.NewUserRepo(srv2.Store)
	if err := userRepo.CreateActivityLog(context.Background(), &sqlite.ActivityLogRecord{
		Name:     "Test Activity",
		Type:     "System",
		Severity: "Info",
	}); err != nil {
		t.Fatalf("CreateActivityLog: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for received.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if received.Load() == 0 {
		t.Fatal("expected EventActivityLogCreated to be published to EventBus")
	}

	// 4. GET /emby/BackupRestore/Backups/{Name}/Download routes cleanly (404 not 405 for missing backup).
	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader([]byte(`{"Username":"admin","Pw":"admin12345"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv2.Handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	var authRes struct {
		AccessToken string `json:"AccessToken"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &authRes); err != nil {
		t.Fatal(err)
	}
	dlReq := httptest.NewRequest(http.MethodGet, "/emby/BackupRestore/Backups/default.zip/Download", nil)
	dlReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	dlRec := httptest.NewRecorder()
	srv2.Handler.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (routed to handleDownloadBackup) for missing backup, got %d %s", dlRec.Code, dlRec.Body.String())
	}

	// 5. Compat POST /emby/Users/{Id}/Delete invokes purgeUserArtifacts and prunes OIDC bindings.
	tempUser, err := srv2.Auth.CreateUser(context.Background(), "oidc-temp-user", "TempPass123!", false)
	if err != nil {
		t.Fatalf("CreateUser temp: %v", err)
	}
	keepUser, err := srv2.Auth.CreateUser(context.Background(), "oidc-keep-user", "KeepPass123!", false)
	if err != nil {
		t.Fatalf("CreateUser keep: %v", err)
	}
	seedBindings, err := json.Marshal(map[string]string{
		"sub-temp": tempUser.ID,
		"sub-keep": keepUser.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(context.Background(), auth.OIDCBindingsKey, string(seedBindings)); err != nil {
		t.Fatalf("seed OIDC bindings: %v", err)
	}
	delReq := httptest.NewRequest(http.MethodPost, "/emby/Users/"+tempUser.ID+"/Delete", nil)
	delReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	delRec := httptest.NewRecorder()
	srv2.Handler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("compat POST /emby/Users/%s/Delete expected 204, got %d %s", tempUser.ID, delRec.Code, delRec.Body.String())
	}
	rawBindings, err := userRepo.GetServerConfig(context.Background(), auth.OIDCBindingsKey)
	if err != nil {
		t.Fatalf("GetServerConfig OIDC bindings: %v", err)
	}
	var afterBindings map[string]string
	if err := json.Unmarshal([]byte(rawBindings), &afterBindings); err != nil {
		t.Fatalf("unmarshal OIDC bindings: %v", err)
	}
	if _, stillPresent := afterBindings["sub-temp"]; stillPresent {
		t.Fatalf("expected OIDC binding for deleted compat user to be pruned, got %+v", afterBindings)
	}
	if afterBindings["sub-keep"] != keepUser.ID {
		t.Fatalf("expected OIDC binding for other user to remain intact, got %+v", afterBindings)
	}
}

func TestSystemEventTriggerWiredToEventBus(t *testing.T) {
	t.Setenv("AMBRA_ADMIN_PASS", "admin12345")
	tmp := t.TempDir()

	srv, err := New(context.Background(), config.Default(tmp))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	events := []eventbus.EventType{
		eventbus.EventLibraryChanged,
		eventbus.EventPlaybackStart,
		eventbus.EventPlaybackStop,
		eventbus.EventUserDataChanged,
	}
	counters := make(map[eventbus.EventType]*atomic.Int32, len(events))
	for _, ev := range events {
		c := &atomic.Int32{}
		counters[ev] = c
		evName := string(ev)
		srv.Scheduler.Register(scheduler.TaskDefinition{
			ID:       "test-sysevent-" + evName,
			Key:      "TestSysEvent" + evName,
			Name:     "Test System Event " + evName,
			Category: "Maintenance",
			Triggers: []scheduler.TaskTriggerInfo{
				{Type: "SystemEventTrigger", SystemEvent: evName},
			},
			Run: func(_ context.Context, reportProgress func(float64)) error {
				c.Add(1)
				reportProgress(100)
				return nil
			},
		})
	}

	for _, ev := range events {
		srv.Bus.Publish(context.Background(), eventbus.Event{Type: ev, Payload: map[string]any{"test": true}})
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		allFired := true
		for _, ev := range events {
			if counters[ev].Load() == 0 {
				allFired = false
				break
			}
		}
		if allFired {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, ev := range events {
		if got := counters[ev].Load(); got != 1 {
			t.Fatalf("expected SystemEventTrigger task for %s to run once, got %d", ev, got)
		}
	}
}

