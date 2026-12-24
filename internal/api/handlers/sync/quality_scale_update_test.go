package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSyncResolutionScaleFailureReasonMissingFFmpegAndUpdateRequeue(t *testing.T) {
	// 1. Resolution scale filters for high (1080p), medium (720p), low (480p), preserving aspect ratio & even dims, no upscaling.
	for _, tc := range []struct {
		quality string
		want    string
	}{
		{"high", "scale='min(1920,iw)':'min(1080,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2"},
		{"1080p", "scale='min(1920,iw)':'min(1080,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2"},
		{"medium", "scale='min(1280,iw)':'min(720,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2"},
		{"720p", "scale='min(1280,iw)':'min(720,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2"},
		{"low", "scale='min(854,iw)':'min(480,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2"},
		{"480p", "scale='min(854,iw)':'min(480,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2"},
	} {
		args := strings.Join(buildSyncFFmpegArgsWithHWAndQuality("/media/m.mkv", "/tmp/o.mp4", "Video", tc.quality, 4_000_000, nil, false), " ")
		if !strings.Contains(args, tc.want) {
			t.Fatalf("quality %q: expected scale filter %q in args: %s", tc.quality, tc.want, args)
		}
	}
	vaapiScale := strings.Join(buildSyncFFmpegArgsWithHWAndQuality("/media/m.mkv", "/tmp/o.mp4", "Video", "720p", 4_000_000, &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		Filters:              map[string]bool{"scale_vaapi": true},
	}, false), " ")
	if !strings.Contains(vaapiScale, "scale_vaapi=w='min(1280,iw)':h='min(720,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2") {
		t.Fatalf("expected VAAPI scale_vaapi filter, got: %s", vaapiScale)
	}

	// Setup handler with library + user repos.
	h, mux, st, _ := setupSyncTest(t)
	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)

	mediaDir := t.TempDir()
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	vidPath := filepath.Join(mediaDir, "movie.mkv")
	if err := os.WriteFile(vidPath, []byte("FAKE-VIDEO"), 0o644); err != nil {
		t.Fatal(err)
	}
	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Movie", Path: vidPath,
	}
	if err := libRepo.UpsertItem(ctx, movie); err != nil {
		t.Fatal(err)
	}
	admin := &sqlite.UserRecord{ID: guid.New(), Name: "adm", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true)}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}

	doJSON := func(method, target string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 2. handleCreateJob fails explicitly (503) when transcoding is requested (!original) and FFmpeg is unavailable,
	//    instead of silently marking raw srcPath as ReadyToTransfer.
	h.SetFFmpegPath(filepath.Join(mediaDir, "nonexistent-ffmpeg"))
	recNoFF := doJSON(http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-1",
		"Quality":  "medium",
		"ItemIds":  []string{movie.ID},
	})
	if recNoFF.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when transcoding requested without ffmpeg, got %d: %s", recNoFF.Code, recNoFF.Body.String())
	}

	// 3. Create original job, then configure fake FFmpeg and update Quality -> medium:
	//    handleUpdateJob re-queues applicable items (Status=Queued, OutputPath="") and recomputes job status.
	recOrig := doJSON(http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-1",
		"Quality":  "original",
		"ItemIds":  []string{movie.ID},
	})
	if recOrig.Code != http.StatusOK {
		t.Fatalf("create original job status=%d body=%s", recOrig.Code, recOrig.Body.String())
	}
	var created SyncJobCreationResult
	_ = json.Unmarshal(recOrig.Body.Bytes(), &created)
	if len(created.JobItems) != 1 || created.JobItems[0].Status != "ReadyToTransfer" {
		t.Fatalf("expected ReadyToTransfer for original job, got %+v", created.JobItems)
	}

	fakeFF := filepath.Join(mediaDir, "fake-ffmpeg.sh")
	if err := os.WriteFile(fakeFF, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.SetFFmpegPath(fakeFF)

	recUpd := doJSON(http.MethodPost, "/Sync/Jobs/"+created.Job.Id, map[string]any{
		"Quality": "medium",
		"Bitrate": 3_000_000,
	})
	if recUpd.Code != http.StatusOK {
		t.Fatalf("update job quality status=%d body=%s", recUpd.Code, recUpd.Body.String())
	}
	jiAfter, found, _ := h.GetJobItemForCaller(created.JobItems[0].Id, "", true)
	if !found || jiAfter.Status != "Queued" || jiAfter.OutputPath != "" {
		t.Fatalf("expected item re-queued after Quality/Bitrate update, got %+v", jiAfter)
	}

	// 4. markSyncItemFailed records ErrorMessage on SyncJobItem.
	h.markSyncItemFailed(ctx, created.Job.Id, created.JobItems[0].Id, "encoder exited with code 1")
	jiFailed, found, _ := h.GetJobItemForCaller(created.JobItems[0].Id, "", true)
	if !found || jiFailed.Status != "Failed" || jiFailed.ErrorMessage != "encoder exited with code 1" {
		t.Fatalf("expected Failed item with ErrorMessage recorded, got %+v", jiFailed)
	}
}

func TestUpdateJobPreservesCacheOnUnavailableTranscodeAndUntransitionedItems(t *testing.T) {
	h, mux, _, cfg := setupSyncTest(t)
	tmp := t.TempDir()

	srcFile := filepath.Join(tmp, "source.mkv")
	if err := os.WriteFile(srcFile, []byte("source-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	strmFile := filepath.Join(tmp, "remote.strm")
	if err := os.WriteFile(strmFile, []byte("https://93.184.216.34/video.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(cfg.DataDir, "cache", "sync", "job-preserve")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localCache := filepath.Join(cacheDir, "local-item.mp4")
	strmCache := filepath.Join(cacheDir, "strm-item.mp4")
	if err := os.WriteFile(localCache, []byte("cached-local"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmCache, []byte("cached-strm"), 0o644); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	h.state.Jobs = []SyncJob{{
		Id:       "job-preserve",
		TargetId: "dev-1",
		Name:     "Preserve Cache",
		Quality:  "high",
		Status:   "ReadyToTransfer",
	}}
	h.state.JobItems = []SyncJobItem{
		{
			Id:         "ji-local",
			JobId:      "job-preserve",
			ItemId:     "item-local",
			Status:     "ReadyToTransfer",
			SourcePath: srcFile,
			OutputPath: localCache,
			Transcoded: true,
		},
		{
			Id:         "ji-strm",
			JobId:      "job-preserve",
			ItemId:     "item-strm",
			Status:     "ReadyToTransfer",
			SourcePath: strmFile,
			OutputPath: strmCache,
			Transcoded: true,
		},
	}
	h.mu.Unlock()

	doPost := func(body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/Sync/Jobs/job-preserve", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Requesting transcode quality change when FFmpeg is unavailable returns 503 AND preserves existing cache files.
	h.SetFFmpegPath("/nonexistent/ffmpeg-unavailable")
	rec := doPost(map[string]any{"Quality": "low", "Bitrate": 1_500_000})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when transcoding unavailable on update, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(localCache); err != nil {
		t.Fatalf("expected localCache preserved after 503, stat err=%v", err)
	}
	if _, err := os.Stat(strmCache); err != nil {
		t.Fatalf("expected strmCache preserved after 503, stat err=%v", err)
	}

	// 2. Switching to original transitions local item (cleaning its cache) while preserving .strm item's cache (did not transition).
	recOrig := doPost(map[string]any{"Quality": "original", "Bitrate": 0})
	if recOrig.Code != http.StatusOK {
		t.Fatalf("expected 200 switching to original, got %d: %s", recOrig.Code, recOrig.Body.String())
	}
	if _, err := os.Stat(localCache); !os.IsNotExist(err) {
		t.Fatalf("expected transitioned localCache removed, stat err=%v", err)
	}
	if _, err := os.Stat(strmCache); err != nil {
		t.Fatalf("expected non-transitioned strmCache preserved, stat err=%v", err)
	}
}

