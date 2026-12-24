package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/strm"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSyncWorkerStrmAllowedLoopbackHostsParity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg skipped on windows")
	}
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "media")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	strmPath := filepath.Join(libDir, "loopback.strm")
	if err := os.WriteFile(strmPath, []byte("http://127.0.0.1/placeholder.mp4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var allowedHits atomic.Int32
	allowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("LOOPBACK_SYNC_STREAM"))
	}))
	defer allowedSrv.Close()

	var blockedHits atomic.Int32
	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blockedHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("BLOCKED_LOOPBACK"))
	}))
	defer blockedSrv.Close()

	// Fake ffmpeg script: fetches the -i input URL via curl or just writes a valid file to the last arg.
	// Using a tiny Go-less sh script that reads output path (last arg) and touches it.
	fakeFF := filepath.Join(tmp, "fake-ffmpeg.sh")
	script := "#!/bin/sh\nfor last; do :; done\nprintf 'SYNCED_OK' > \"$last\"\nexit 0\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "sync_loopback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	if _, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{libDir}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	h.SetFFmpegPath(fakeFF)
	h.workerMu.Lock()
	h.workerRunning = true
	h.activeCancels = make(map[string]context.CancelFunc)
	h.workerMu.Unlock()
	var capturedStreamUserID atomic.Value
	h.SetStreamResolverWithHeaders(func(resolveCtx context.Context, _ string) (*plugins.StreamResolveResult, error) {
		capturedStreamUserID.Store(plugins.StreamUserIDFromContext(resolveCtx))
		return &plugins.StreamResolveResult{URL: allowedSrv.URL + "/video.mp4"}, nil
	})

	runWork := func(itemID string) SyncJobItem {
		job := SyncJob{Id: "job-" + itemID, Name: "Test", Quality: "high", Status: "Queued", UserId: "u1"}
		ji := SyncJobItem{Id: itemID, JobId: job.Id, ItemId: "media-" + itemID, SourcePath: strmPath, MediaType: "Video", Status: "Queued", TargetId: "dev1"}
		h.mu.Lock()
		h.state.Jobs = append(h.state.Jobs, job)
		h.state.JobItems = append(h.state.JobItems, ji)
		h.mu.Unlock()
		h.processQueuedSyncItem(ctx, &queuedSyncWork{
			job: job, jobItem: ji, srcPath: strmPath, mediaType: "Video", bitrate: 4_000_000,
		})
		got, _, _ := h.GetJobItemForCaller(itemID, "u1", true)
		if got == nil {
			t.Fatalf("missing job item %s", itemID)
		}
		return *got
	}

	// 1. Without plugin registry -> loopback STRM is blocked (Failed)
	if res := runWork("ji-no-reg"); res.Status != "Failed" {
		t.Fatalf("expected Failed when no plugin registry configured, got %+v", res)
	}
	if gotUID, _ := capturedStreamUserID.Load().(string); gotUID != "u1" {
		t.Fatalf("expected sync worker to propagate job UserId=u1 to StreamResolver, got %q", gotUID)
	}

	// 2. With STRM plugin allowlisting allowedSrv.URL host:port -> allowedSrv succeeds, blockedSrv still fails!
	u, _ := url.Parse(allowedSrv.URL)
	strmPlugin := strm.New(false)
	if err := strmPlugin.Configure(map[string]any{
		"allowed_loopback_hosts": []string{u.Host},
	}); err != nil {
		t.Fatal(err)
	}
	reg := plugins.NewRegistry()
	reg.Register(strmPlugin)
	h.SetPluginRegistry(reg)

	if res := runWork("ji-allowed"); res.Status != "ReadyToTransfer" || res.OutputPath == "" {
		t.Fatalf("expected ReadyToTransfer for allowlisted loopback STRM host %s, got %+v", u.Host, res)
	}

	h.SetStreamResolverWithHeaders(func(_ context.Context, _ string) (*plugins.StreamResolveResult, error) {
		return &plugins.StreamResolveResult{URL: blockedSrv.URL + "/video.mp4"}, nil
	})
	if res := runWork("ji-other-port"); res.Status != "Failed" {
		t.Fatalf("expected Failed for non-allowlisted loopback port, got %+v", res)
	}
	if blockedHits.Load() != 0 {
		t.Fatalf("expected 0 hits to non-allowlisted loopback server, got %d", blockedHits.Load())
	}
}
