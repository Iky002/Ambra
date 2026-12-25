package sync

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSyncJobCancellationAndWorkerGuard(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "sync_cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	libRepo := sqlite.NewLibraryRepo(store)
	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// Create staged cache files inside <DataDir>/cache/sync/job-cancel
	jobID := "job-cancel"
	cacheDir := filepath.Join(cfg.DataDir, "cache", "sync", jobID)
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stagedConverting := filepath.Join(cacheDir, "ji-conv.mp4")
	stagedReady := filepath.Join(cacheDir, "ji-ready.mp4")
	stagedSynced := filepath.Join(cacheDir, "ji-synced.mp4")
	for _, p := range []string{stagedConverting, stagedReady, stagedSynced} {
		if err := os.WriteFile(p, []byte("staged"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var cancelCalled atomic.Bool
	h.registerActiveCancel("ji-conv", func() { cancelCalled.Store(true) })

	h.mu.Lock()
	h.state.Jobs = []SyncJob{{
		Id:      jobID,
		Name:    "Cancel Test Job",
		Quality: "medium",
		Status:  "Converting",
	}}
	h.state.JobItems = []SyncJobItem{
		{Id: "ji-conv", JobId: jobID, ItemId: "i1", Status: "Converting", OutputPath: stagedConverting, Transcoded: true, Progress: 50},
		{Id: "ji-queued", JobId: jobID, ItemId: "i2", Status: "Queued"},
		{Id: "ji-ready", JobId: jobID, ItemId: "i3", Status: "ReadyToTransfer", OutputPath: stagedReady, Transcoded: true, Progress: 100},
		{Id: "ji-synced", JobId: jobID, ItemId: "i4", Status: "Synced", OutputPath: stagedSynced, Transcoded: true, Progress: 100},
	}
	h.mu.Unlock()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/Sync/Jobs/"+jobID, bytes.NewReader([]byte(`{"Status":"Cancelled"}`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /Sync/Jobs/{Id} Cancelled got %d: %s", rec.Code, rec.Body.String())
	}

	if !cancelCalled.Load() {
		t.Fatal("expected active Converting transcode cancel func to be called")
	}

	h.mu.RLock()
	if h.state.Jobs[0].Status != "Cancelled" {
		t.Fatalf("expected job status Cancelled, got %q", h.state.Jobs[0].Status)
	}
	statusByID := make(map[string]SyncJobItem)
	for _, ji := range h.state.JobItems {
		statusByID[ji.Id] = ji
	}
	h.mu.RUnlock()

	for _, id := range []string{"ji-conv", "ji-queued", "ji-ready"} {
		if statusByID[id].Status != "Cancelled" || statusByID[id].OutputPath != "" {
			t.Fatalf("expected %s to be Cancelled with cleared OutputPath, got %+v", id, statusByID[id])
		}
	}
	if statusByID["ji-synced"].Status != "Synced" {
		t.Fatalf("expected terminal Synced item to stay Synced, got %q", statusByID["ji-synced"].Status)
	}
	if _, err := os.Stat(stagedConverting); !os.IsNotExist(err) {
		t.Fatal("expected stagedConverting cache file to be cleaned up")
	}
	if _, err := os.Stat(stagedReady); !os.IsNotExist(err) {
		t.Fatal("expected stagedReady cache file to be cleaned up")
	}
	if _, err := os.Stat(stagedSynced); err != nil {
		t.Fatalf("expected already-Synced file to remain, got err=%v", err)
	}

	// Verify processQueuedSyncItem does NOT resurrect a Cancelled job even if a Queued item work struct was already dequeued.
	libDir := filepath.Join(tmp, "lib")
	_ = os.MkdirAll(libDir, 0o755)
	srcPath := filepath.Join(libDir, "clip.mp4")
	_ = os.WriteFile(srcPath, []byte("mp4"), 0o644)
	_, _ = libRepo.CreateLibrary(context.Background(), "Movies", "movies", []string{libDir})

	h.mu.Lock()
	h.state.JobItems = append(h.state.JobItems, SyncJobItem{
		Id: "ji-race", JobId: jobID, ItemId: "i5", Status: "Queued", SourcePath: srcPath, MediaType: "Video",
	})
	h.mu.Unlock()

	// Disable FFmpeg so fallback branch would normally mark ReadyToTransfer & recomputeJobLocked.
	cfg.FFmpegPath = filepath.Join(tmp, "missing-ffmpeg")
	h.processQueuedSyncItem(context.Background(), &queuedSyncWork{
		job:       SyncJob{Id: jobID, Status: "Queued"},
		jobItem:   SyncJobItem{Id: "ji-race", JobId: jobID, ItemId: "i5", Status: "Queued"},
		srcPath:   srcPath,
		mediaType: "Video",
		bitrate:   2_000_000,
	})

	h.mu.RLock()
	if h.state.Jobs[0].Status != "Cancelled" {
		t.Fatalf("expected parent job to remain Cancelled after worker race, got %q", h.state.Jobs[0].Status)
	}
	for _, ji := range h.state.JobItems {
		if ji.Id == "ji-race" && ji.Status == "ReadyToTransfer" {
			t.Fatal("expected worker not to mark item ReadyToTransfer for a Cancelled job")
		}
	}
	h.mu.RUnlock()
}
