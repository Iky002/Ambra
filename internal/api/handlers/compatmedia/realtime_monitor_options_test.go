package compatmedia

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/watcher"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestVirtualFolderOptionsTogglesRealtimeMonitorWatcher(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cfg, err := config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	repo := sqlite.NewLibraryRepo(store)
	ctx := context.Background()

	var events atomic.Int32
	w, err := watcher.New(func(_ context.Context, _ string, _ []string) {
		events.Add(1)
	}, watcher.WithDebounce(20*time.Millisecond))
	if err != nil {
		t.Fatalf("watcher.New: %v", err)
	}
	if err := w.Start(ctx); err != nil {
		t.Fatalf("watcher.Start: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	h := New(repo, nil, nil, nil, store, cfg)
	h.SetWatcher(w)
	router := h.BuildRouter(AuthFuncs{
		UserIDFromCtx: func(context.Context) string { return "admin" },
	})

	dir1 := filepath.Join(tmpDir, "lib1")
	dir2 := filepath.Join(tmpDir, "lib2")
	_ = os.MkdirAll(dir1, 0o755)
	_ = os.MkdirAll(dir2, 0o755)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{dir1})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WatchLibrary(lib.ID, lib.Paths); err != nil {
		t.Fatal(err)
	}

	// 1. Toggle EnableRealtimeMonitor=false -> dynamically UnwatchLibrary.
	bodyDisable, _ := json.Marshal(map[string]any{
		"Id": lib.ID,
		"LibraryOptions": map[string]any{
			"EnableRealtimeMonitor": false,
		},
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Library/VirtualFolders/LibraryOptions", strings.NewReader(string(bodyDisable))))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("disable realtime monitor status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Adding a path & renaming while EnableRealtimeMonitor=false must NOT resume watching.
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Library/VirtualFolders/Paths", strings.NewReader(`{"Id":"`+lib.ID+`","Path":"`+dir2+`"}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("add path while monitor disabled status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Library/VirtualFolders/Name?id="+lib.ID+"&newName=Movies2", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("rename while monitor disabled status=%d", rec.Code)
	}

	_ = os.WriteFile(filepath.Join(dir1, "disabled1.mkv"), []byte("a"), 0o644)
	_ = os.WriteFile(filepath.Join(dir2, "disabled2.mkv"), []byte("b"), 0o644)
	time.Sleep(80 * time.Millisecond)
	if events.Load() != 0 {
		t.Fatalf("expected 0 watcher events while EnableRealtimeMonitor=false, got %d", events.Load())
	}

	// 3. Toggle EnableRealtimeMonitor=true -> dynamically WatchLibrary on all library paths.
	bodyEnable, _ := json.Marshal(map[string]any{
		"Id": lib.ID,
		"LibraryOptions": map[string]any{
			"EnableRealtimeMonitor": true,
		},
	})
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Library/VirtualFolders/LibraryOptions", strings.NewReader(string(bodyEnable))))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("enable realtime monitor status=%d body=%s", rec.Code, rec.Body.String())
	}

	_ = os.WriteFile(filepath.Join(dir2, "enabled.mkv"), []byte("c"), 0o644)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && events.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if events.Load() == 0 {
		t.Fatal("expected watcher event after re-enabling EnableRealtimeMonitor=true")
	}
}
