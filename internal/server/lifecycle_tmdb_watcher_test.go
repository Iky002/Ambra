package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type spyTMDBPlugin struct {
	mu       sync.Mutex
	lastCfg  map[string]any
	cfgCalls int
}

func (s *spyTMDBPlugin) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:      "ambra.builtin.tmdb",
		Name:    "TMDB Spy",
		Version: "1.0.0",
		BuiltIn: true,
		Enabled: true,
		Kinds:   []plugins.Kind{plugins.KindMetadata},
	}
}

func (s *spyTMDBPlugin) Configure(cfg map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfgCalls++
	s.lastCfg = make(map[string]any, len(cfg))
	for k, v := range cfg {
		s.lastCfg[k] = v
	}
	return nil
}

func (s *spyTMDBPlugin) snapshot() (int, map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(s.lastCfg))
	for k, v := range s.lastCfg {
		cp[k] = v
	}
	return s.cfgCalls, cp
}

func TestStartupConfigurationSyncsTMDBPluginAndCountryCode(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Default(dataDir)
	srv, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer srv.Close()

	spy := &spyTMDBPlugin{}
	srv.Registry.Register(spy)

	req := httptest.NewRequest(http.MethodPost, "/Startup/Configuration", bytes.NewBufferString(`{
		"ServerName": "Studio Server",
		"UICulture": "ja-JP",
		"MetadataCountryCode": "JP",
		"PreferredMetadataLanguage": "ja-JP"
	}`))
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /Startup/Configuration expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	calls, gotCfg := spy.snapshot()
	if calls == 0 {
		t.Fatal("expected POST /Startup/Configuration to invoke live TMDB plugin Configure")
	}
	if gotCfg["language"] != "ja-JP" || gotCfg["country_code"] != "JP" {
		t.Fatalf("expected live TMDB plugin language=ja-JP country_code=JP, got %+v", gotCfg)
	}

	userRepo := sqlite.NewUserRepo(srv.Store)
	raw, err := userRepo.GetServerConfig(context.Background(), "plugin:ambra.builtin.tmdb")
	if err != nil {
		t.Fatalf("expected plugin:ambra.builtin.tmdb persisted, got err=%v", err)
	}
	var saved map[string]any
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatalf("unmarshal plugin:ambra.builtin.tmdb: %v", err)
	}
	if saved["language"] != "ja-JP" || saved["country_code"] != "JP" {
		t.Fatalf("expected persisted TMDB config language=ja-JP country_code=JP, got %+v", saved)
	}
}

func TestStartupWatcherRespectsEnableRealtimeMonitorAndBusDrainsOnClose(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Default(dataDir)

	watchedDir := t.TempDir()
	disabledDir := t.TempDir()

	// Pre-seed SQLite with two libraries (one with EnableRealtimeMonitor=false, one omitted/default true)
	// and a persisted MetadataCountryCode in system:config_extra.
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	ctx := context.Background()

	libEnabled, err := libRepo.CreateLibrary(ctx, "Watched", "movies", []string{watchedDir})
	if err != nil {
		t.Fatal(err)
	}
	libDisabled, err := libRepo.CreateLibrary(ctx, "Static", "movies", []string{disabledDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := libRepo.UpdateLibraryOptions(ctx, libDisabled.ID, map[string]any{"EnableRealtimeMonitor": false}); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "system:config_extra", `{"MetadataCountryCode":"de"}`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	if !isLibraryRealtimeMonitorEnabled("") || !isLibraryRealtimeMonitorEnabled(`{}`) || !isLibraryRealtimeMonitorEnabled(`{"EnableRealtimeMonitor":true}`) {
		t.Fatal("expected EnableRealtimeMonitor default/true to return true")
	}
	if isLibraryRealtimeMonitorEnabled(`{"EnableRealtimeMonitor":false}`) {
		t.Fatal("expected EnableRealtimeMonitor=false to return false")
	}
	_ = libEnabled
	_ = libDisabled

	srv, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if srv.Watcher == nil {
		t.Fatal("expected server Watcher to be initialized")
	}

	// Verify startup country_code helpers read system:config_extra and plugin config cleanly.
	srvUserRepo := sqlite.NewUserRepo(srv.Store)
	if cc := loadStartupMetadataCountryCode(ctx, srvUserRepo); cc != "DE" {
		t.Fatalf("expected startup MetadataCountryCode=DE, got %q", cc)
	}
	if cc := loadSavedTMDBCountryCode(ctx, srvUserRepo); cc != "" {
		t.Fatalf("expected empty saved TMDB country_code initially, got %q", cc)
	}
	if cc := loadStartupMetadataCountryCode(ctx, nil); cc != "" {
		t.Fatalf("expected empty country_code for nil repo, got %q", cc)
	}
	if cc := loadSavedTMDBCountryCode(ctx, nil); cc != "" {
		t.Fatalf("expected empty saved country_code for nil repo, got %q", cc)
	}

	// Register an in-flight eventbus handler and verify Server.Close cancels and drains it cleanly.
	started := make(chan struct{})
	cancelled := atomic.Bool{}
	srv.Bus.Subscribe(eventbus.EventLibraryChanged, func(hCtx context.Context, _ eventbus.Event) {
		close(started)
		<-hCtx.Done()
		cancelled.Store(true)
	})
	srv.Bus.Publish(ctx, eventbus.Event{Type: eventbus.EventLibraryChanged})
	<-started

	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	if !cancelled.Load() {
		t.Fatal("expected Server.Close to cancel and drain in-flight eventbus handler")
	}

	// Post-close publishes are ignored cleanly.
	postCalled := atomic.Bool{}
	srv.Bus.Subscribe(eventbus.EventTaskProgress, func(context.Context, eventbus.Event) {
		postCalled.Store(true)
	})
	srv.Bus.Publish(ctx, eventbus.Event{Type: eventbus.EventTaskProgress})
	time.Sleep(20 * time.Millisecond)
	if postCalled.Load() {
		t.Fatal("expected post-close eventbus publish to be dropped")
	}
}
