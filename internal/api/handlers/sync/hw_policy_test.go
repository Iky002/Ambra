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
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSyncDefaultOffPolicyEnforcementAndEnableSyncTranscoding(t *testing.T) {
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

	// 1. Brand-new regular user with DefaultUserPolicy(false):
	//    EnableSyncTranscoding=false, EnableContentDownloading=false -> POST /Sync/Jobs returns 403
	//    with "offline sync transcoding is disabled for this user".
	defaultUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "default_regular",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, defaultUser); err != nil {
		t.Fatal(err)
	}

	// 2. User with EnableSyncTranscoding=true but EnableContentDownloading=false -> 403 on POST /Sync/Jobs and GET /Sync/Items/Ready.
	syncNoDLPol := sqlite.DefaultUserPolicy(false)
	syncNoDLPol.EnableSyncTranscoding = true
	syncNoDLPol.EnableContentDownloading = false
	syncNoDLUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "sync_no_dl",
		Policy: syncNoDLPol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, syncNoDLUser); err != nil {
		t.Fatal(err)
	}

	// 3. User with EnableSyncTranscoding=true & EnableContentDownloading=true & EnableVideoPlaybackTranscoding=true -> succeeds,
	//    then revoking EnableSyncTranscoding blocks handleUpdateJob & handleEnableJobItem with 403.
	allowedPol := sqlite.DefaultUserPolicy(false)
	allowedPol.EnableSyncTranscoding = true
	allowedPol.EnableContentDownloading = true
	allowedPol.EnableVideoPlaybackTranscoding = true
	allowedUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "sync_allowed",
		Policy: allowedPol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, allowedUser); err != nil {
		t.Fatal(err)
	}

	// 4. Admin user succeeds by default.
	adminUser := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "sync_admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, adminUser); err != nil {
		t.Fatal(err)
	}

	doJSON := func(u *sqlite.UserRecord, method, target string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Default regular user (EnableContentDownloading=false, EnableSyncTranscoding=false) -> 403 'content downloading is disabled'
	recDef := doJSON(defaultUser, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-1",
		"Quality":  "original",
		"ItemIds":  []string{movie.ID},
	})
	if recDef.Code != http.StatusForbidden || !strings.Contains(recDef.Body.String(), "content downloading is disabled") {
		t.Fatalf("expected 403 'content downloading is disabled', got %d: %s", recDef.Code, recDef.Body.String())
	}

	// Download-only user (EnableContentDownloading=true, EnableSyncTranscoding=false):
	//   - Quality: "original" -> 200 OK
	//   - Quality: "720p" -> 403 'offline sync transcoding is disabled for this user'
	dlOnlyPol := sqlite.DefaultUserPolicy(false)
	dlOnlyPol.EnableContentDownloading = true
	dlOnlyPol.EnableSyncTranscoding = false
	dlOnlyUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "dl_only_user",
		Policy: dlOnlyPol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, dlOnlyUser); err != nil {
		t.Fatal(err)
	}
	recOrig := doJSON(dlOnlyUser, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-orig",
		"Quality":  "original",
		"ItemIds":  []string{movie.ID},
	})
	if recOrig.Code != http.StatusOK {
		t.Fatalf("expected 200 for original sync job when EnableContentDownloading=true & EnableSyncTranscoding=false, got %d: %s", recOrig.Code, recOrig.Body.String())
	}
	rec720p := doJSON(dlOnlyUser, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-720p",
		"Quality":  "720p",
		"ItemIds":  []string{movie.ID},
	})
	if rec720p.Code != http.StatusForbidden || !strings.Contains(rec720p.Body.String(), "offline sync transcoding is disabled for this user") {
		t.Fatalf("expected 403 'offline sync transcoding is disabled for this user' for 720p job, got %d: %s", rec720p.Code, rec720p.Body.String())
	}

	// Default regular user -> 403 on GET /Sync/Items/Ready
	if recReady := doJSON(defaultUser, http.MethodGet, "/Sync/Items/Ready", nil); recReady.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on /Sync/Items/Ready for default regular user, got %d", recReady.Code)
	}

	// Sync enabled, Download disabled -> 403 on POST /Sync/Jobs and GET /Sync/Items/Ready
	recNoDL := doJSON(syncNoDLUser, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-2",
		"Quality":  "original",
		"ItemIds":  []string{movie.ID},
	})
	if recNoDL.Code != http.StatusForbidden || !strings.Contains(recNoDL.Body.String(), "content downloading is disabled") {
		t.Fatalf("expected 403 'content downloading is disabled', got %d: %s", recNoDL.Code, recNoDL.Body.String())
	}
	if recReady := doJSON(syncNoDLUser, http.MethodGet, "/Sync/Items/Ready", nil); recReady.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on /Sync/Items/Ready when EnableContentDownloading=false, got %d", recReady.Code)
	}

	// Admin succeeds on POST /Sync/Jobs
	if recAdm := doJSON(adminUser, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-adm",
		"Quality":  "high",
		"ItemIds":  []string{movie.ID},
	}); recAdm.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin POST /Sync/Jobs, got %d: %s", recAdm.Code, recAdm.Body.String())
	}

	// Allowed user creates original job, then EnableSyncTranscoding is revoked -> update to transcode & Enable return 403
	recOK := doJSON(allowedUser, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-ok",
		"Quality":  "original",
		"ItemIds":  []string{movie.ID},
	})
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 creating allowed user job, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var created SyncJobCreationResult
	if err := json.Unmarshal(recOK.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	revokedPol := allowedPol
	revokedPol.EnableSyncTranscoding = false
	if err := userRepo.UpdateUserPolicy(ctx, allowedUser.ID, revokedPol); err != nil {
		t.Fatal(err)
	}

	recUpd := doJSON(allowedUser, http.MethodPost, "/Sync/Jobs/"+created.Job.Id, map[string]any{
		"Quality": "high",
		"Bitrate": 4_000_000,
	})
	if recUpd.Code != http.StatusForbidden || !strings.Contains(recUpd.Body.String(), "offline sync transcoding is disabled for this user") {
		t.Fatalf("expected 403 on handleUpdateJob after revoking EnableSyncTranscoding, got %d: %s", recUpd.Code, recUpd.Body.String())
	}

	// Mark parent job as transcode and verify handleEnableJobItem rejects when EnableSyncTranscoding=false
	h.mu.Lock()
	for i := range h.state.Jobs {
		if h.state.Jobs[i].Id == created.Job.Id {
			h.state.Jobs[i].Quality = "high"
		}
	}
	h.mu.Unlock()
	recEn := doJSON(allowedUser, http.MethodPost, "/Sync/JobItems/"+created.JobItems[0].Id+"/Enable", nil)
	if recEn.Code != http.StatusForbidden || !strings.Contains(recEn.Body.String(), "offline sync transcoding is disabled for this user") {
		t.Fatalf("expected 403 on handleEnableJobItem after revoking EnableSyncTranscoding, got %d: %s", recEn.Code, recEn.Body.String())
	}

	if canUserTranscodeSyncMedia(&sqlite.UserRecord{Policy: revokedPol}, "Video") {
		t.Fatal("expected canUserTranscodeSyncMedia=false when EnableSyncTranscoding=false")
	}
}

func TestBuildSyncFFmpegArgsWithHWAndHDRTonemapAndFallback(t *testing.T) {
	// 1. Default software fallback (nil caps, SDR)
	swSDR := strings.Join(buildSyncFFmpegArgsWithHW("/media/m.mkv", "/tmp/o.mp4", "Video", 4_000_000, nil, false), " ")
	if !strings.Contains(swSDR, "-c:v libx264 -preset veryfast -pix_fmt yuv420p") {
		t.Fatalf("expected libx264 -preset veryfast fallback, got: %s", swSDR)
	}

	// 2. Software HDR-to-SDR tonemapping
	swHDR := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, nil, true), " ")
	if !strings.Contains(swHDR, "zscale=t=linear:npl=100,tonemap=hable") || !strings.Contains(swHDR, "-c:v libx264") {
		t.Fatalf("expected software HDR tonemap + libx264, got: %s", swHDR)
	}

	// 3. VAAPI SDR & HDR (with tonemap_vaapi, with zscale+tonemap, and without tonemap filter)
	vaapiCaps := &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		VAAPIDevice:          "/dev/dri/renderD129",
		Filters:              map[string]bool{"tonemap_vaapi": true},
	}
	vaapiSDR := strings.Join(buildSyncFFmpegArgsWithHW("/media/m.mkv", "/tmp/o.mp4", "Video", 4_000_000, vaapiCaps, false), " ")
	if !strings.Contains(vaapiSDR, "-vaapi_device /dev/dri/renderD129") || !strings.Contains(vaapiSDR, "-hwaccel_output_format vaapi") || !strings.Contains(vaapiSDR, "-c:v h264_vaapi") {
		t.Fatalf("expected VAAPI SDR args, got: %s", vaapiSDR)
	}
	vaapiHDR := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, vaapiCaps, true), " ")
	if !strings.Contains(vaapiHDR, "tonemap_vaapi=format=nv12") || !strings.Contains(vaapiHDR, "-c:v h264_vaapi") {
		t.Fatalf("expected VAAPI HW tonemap args, got: %s", vaapiHDR)
	}
	vaapiNoTM := &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		Filters:              map[string]bool{"zscale": true, "tonemap": true},
	}
	vaapiSWFallbackTM := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, vaapiNoTM, true), " ")
	if !strings.Contains(vaapiSWFallbackTM, "zscale=t=linear:npl=100,tonemap=hable") || !strings.Contains(vaapiSWFallbackTM, "format=nv12,hwupload") {
		t.Fatalf("expected VAAPI SW tonemap + hwupload, got: %s", vaapiSWFallbackTM)
	}
	vaapiMissingTonemap := &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		Filters:              map[string]bool{"zscale": true},
	}
	vaapiNoSWFilter := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, vaapiMissingTonemap, true), " ")
	if strings.Contains(vaapiNoSWFilter, "zscale=") || strings.Contains(vaapiNoSWFilter, "tonemap=") || !strings.Contains(vaapiNoSWFilter, "format=nv12,hwupload") {
		t.Fatalf("expected VAAPI without tonemap filter to skip zscale/tonemap while keeping hwupload, got: %s", vaapiNoSWFilter)
	}

	// 4. NVENC SDR & HDR (with and without tonemap_cuda)
	nvencCaps := &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_nvenc",
		Filters:              map[string]bool{"tonemap_cuda": true},
	}
	nvencHDR := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, nvencCaps, true), " ")
	if !strings.Contains(nvencHDR, "-hwaccel cuda -hwaccel_output_format cuda") || !strings.Contains(nvencHDR, "tonemap_cuda=format=nv12:tonemap=hable") || !strings.Contains(nvencHDR, "-c:v h264_nvenc") || !strings.Contains(nvencHDR, "-preset p4") {
		t.Fatalf("expected NVENC HW tonemap args, got: %s", nvencHDR)
	}
	nvencNoTM := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, &transcode.HWCapabilities{PreferredH264Encoder: "h264_nvenc"}, true), " ")
	if !strings.Contains(nvencNoTM, "tonemap=hable") || !strings.Contains(nvencNoTM, "-pix_fmt yuv420p") {
		t.Fatalf("expected NVENC SW tonemap + yuv420p, got: %s", nvencNoTM)
	}

	// 5. QSV, VideoToolbox, RKMPP, AMF
	qsvHDR := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_qsv",
		Filters:              map[string]bool{"vpp_qsv": true},
	}, true), " ")
	if !strings.Contains(qsvHDR, "-hwaccel qsv -hwaccel_output_format qsv") || !strings.Contains(qsvHDR, "vpp_qsv=tonemap=1:format=nv12") {
		t.Fatalf("expected QSV HW tonemap args, got: %s", qsvHDR)
	}
	qsvSW := strings.Join(buildSyncFFmpegArgsWithHW("/media/hdr.mkv", "/tmp/o.mp4", "Video", 4_000_000, &transcode.HWCapabilities{PreferredH264Encoder: "h264_qsv"}, true), " ")
	if !strings.Contains(qsvSW, "-pix_fmt nv12") {
		t.Fatalf("expected QSV SW tonemap with nv12, got: %s", qsvSW)
	}
	vt := strings.Join(buildSyncFFmpegArgsWithHW("/media/m.mkv", "/tmp/o.mp4", "Video", 4_000_000, &transcode.HWCapabilities{PreferredH264Encoder: "h264_videotoolbox"}, false), " ")
	if !strings.Contains(vt, "-hwaccel videotoolbox") || !strings.Contains(vt, "-c:v h264_videotoolbox -pix_fmt yuv420p") {
		t.Fatalf("expected VideoToolbox args, got: %s", vt)
	}
	rkmpp := strings.Join(buildSyncFFmpegArgsWithHW("/media/m.mkv", "/tmp/o.mp4", "Video", 4_000_000, &transcode.HWCapabilities{PreferredH264Encoder: "h264_rkmpp"}, false), " ")
	if !strings.Contains(rkmpp, "-hwaccel rkmpp -hwaccel_output_format drm_prime") || !strings.Contains(rkmpp, "-c:v h264_rkmpp") {
		t.Fatalf("expected RKMPP args, got: %s", rkmpp)
	}
	amf := strings.Join(buildSyncFFmpegArgsWithHW("/media/m.mkv", "/tmp/o.mp4", "Video", 4_000_000, &transcode.HWCapabilities{PreferredH264Encoder: "h264_amf"}, false), " ")
	if !strings.Contains(amf, "-c:v h264_amf -pix_fmt yuv420p") {
		t.Fatalf("expected AMF args, got: %s", amf)
	}

	// 6. Audio ignores HW caps
	aud := strings.Join(buildSyncFFmpegArgsWithHW("/media/s.flac", "/tmp/o.mp4", "Audio", 192_000, vaapiCaps, true), " ")
	if strings.Contains(aud, "vaapi") || !strings.Contains(aud, "-vn -c:a aac") {
		t.Fatalf("expected audio-only args without HW flags, got: %s", aud)
	}
}

func TestSyncWorkerHWTranscodeHDRAndSoftwareFallbackRetry(t *testing.T) {
	h, _, st, cfg := setupSyncTest(t)
	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(st)
	h.SetLibraryRepo(libRepo)

	tmp := t.TempDir()
	lib, _ := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	srcFile := filepath.Join(tmp, "hdr_movie.mkv")
	_ = os.WriteFile(srcFile, []byte("HDR-MEDIA"), 0o644)

	hdrItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "HDR Movie", Path: srcFile,
	}
	_ = libRepo.UpsertItem(ctx, hdrItem)
	_ = libRepo.ReplaceMediaSourcesAndStreams(ctx, hdrItem.ID, []sqlite.MediaSourceRecord{{
		ID: hdrItem.ID, ItemID: hdrItem.ID, Path: srcFile, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hevc", VideoRange: "HDR", VideoRangeType: "HDR10"},
		},
	}})

	if !h.isSyncItemHDR(ctx, hdrItem.ID) {
		t.Fatal("expected isSyncItemHDR=true for HDR10 video item")
	}
	if isSyncHDRVideoRange("SDR") || isSyncHDRVideoRange("") {
		t.Fatal("expected SDR/empty not to be detected as HDR")
	}

	// Wire transcode.Manager with NVENC capabilities including zscale+tonemap.
	mgr := transcode.NewManager(config.Default(tmp), transcode.WithCapabilities(&transcode.HWCapabilities{
		PreferredH264Encoder: "h264_nvenc",
		Filters:              map[string]bool{"tonemap_cuda": true, "zscale": true, "tonemap": true},
	}))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)
	if caps := h.resolveHWCapabilities(ctx); caps == nil || caps.PreferredH264Encoder != "h264_nvenc" {
		t.Fatalf("expected resolveHWCapabilities to read from transcodeMgr, got %+v", caps)
	}

	// Mock FFmpeg that fails on h264_nvenc and succeeds on libx264 retry, recording all invocations.
	argsLog := filepath.Join(tmp, "ffmpeg_args.log")
	mockFF := filepath.Join(tmp, "mock-hw-fallback.sh")
	script := `#!/bin/sh
echo "$*" >> "` + argsLog + `"
for arg in "$@"; do
  if [ "$arg" = "h264_nvenc" ]; then
    exit 1
  fi
done
for last; do true; done
printf 'FALLBACK-SW-MP4' > "$last"
`
	if err := os.WriteFile(mockFF, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.SetFFmpegPath(mockFF)
	cfg.FFmpegPath = mockFF
	h.StartWorker(ctx)
	defer h.StopWorker()

	jobID := guid.New()
	jiID := guid.New()
	job := SyncJob{Id: jobID, Quality: "medium", Bitrate: 4_000_000, Status: "Queued"}
	ji := SyncJobItem{Id: jiID, JobId: jobID, ItemId: hdrItem.ID, MediaType: "Video", SourcePath: srcFile, Status: "Queued"}
	h.mu.Lock()
	h.state.Jobs = append(h.state.Jobs, job)
	h.state.JobItems = append(h.state.JobItems, ji)
	h.mu.Unlock()
	h.wakeWorker()

	waitReady := func(id string) *SyncJobItem {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			got, found, _ := h.GetJobItemForCaller(id, "", true)
			if found && got.Status == "ReadyToTransfer" {
				return got
			}
			time.Sleep(20 * time.Millisecond)
		}
		got, _, _ := h.GetJobItemForCaller(id, "", true)
		t.Fatalf("timed out waiting for ReadyToTransfer, got %+v", got)
		return got
	}

	gotJI := waitReady(jiID)
	if !gotJI.Transcoded {
		t.Fatalf("expected Transcoded=true after HW->SW fallback retry, got %+v", gotJI)
	}
	logBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, "h264_nvenc") || !strings.Contains(logStr, "tonemap_cuda") {
		t.Fatalf("expected first attempt to use h264_nvenc + tonemap_cuda, got:\n%s", logStr)
	}
	if !strings.Contains(logStr, "-c:v libx264") || !strings.Contains(logStr, "-preset veryfast") || !strings.Contains(logStr, "tonemap=hable") {
		t.Fatalf("expected fallback retry to use libx264 -preset veryfast + software tonemap, got:\n%s", logStr)
	}

	// Verify software fallback retry omits zscale+tonemap when caps.Filters lacks them.
	_ = os.Remove(argsLog)
	h.SetHWCapabilities(&transcode.HWCapabilities{
		PreferredH264Encoder: "h264_nvenc",
		Filters:              map[string]bool{"tonemap_cuda": true},
	})
	jobID2 := guid.New()
	jiID2 := guid.New()
	job2 := SyncJob{Id: jobID2, Quality: "medium", Bitrate: 4_000_000, Status: "Queued"}
	ji2 := SyncJobItem{Id: jiID2, JobId: jobID2, ItemId: hdrItem.ID, MediaType: "Video", SourcePath: srcFile, Status: "Queued"}
	h.mu.Lock()
	h.state.Jobs = append(h.state.Jobs, job2)
	h.state.JobItems = append(h.state.JobItems, ji2)
	h.mu.Unlock()
	h.wakeWorker()
	_ = waitReady(jiID2)
	logBytes2, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines2 := strings.Split(strings.TrimSpace(string(logBytes2)), "\n")
	if len(lines2) < 2 {
		t.Fatalf("expected 2 ffmpeg invocations (HW + SW retry), got:\n%s", string(logBytes2))
	}
	if !strings.Contains(lines2[1], "-c:v libx264") || strings.Contains(lines2[1], "zscale=") || strings.Contains(lines2[1], "tonemap=hable") {
		t.Fatalf("expected SW fallback retry without zscale/tonemap filters to omit software tonemap, got:\n%s", lines2[1])
	}

	// Verify non-HDR and empty itemID paths for isSyncItemHDR.
	if h.isSyncItemHDR(ctx, "") || h.isSyncItemHDR(ctx, "nonexistent-item") {
		t.Fatal("expected isSyncItemHDR=false for empty/nonexistent item")
	}

	// Verify SetHWCapabilities override takes precedence over transcodeMgr.
	h.SetHWCapabilities(transcode.SoftwareOnlyCapabilities())
	if caps := h.resolveHWCapabilities(ctx); caps == nil || caps.PreferredH264Encoder != "libx264" {
		t.Fatalf("expected SetHWCapabilities override, got %+v", caps)
	}
}
