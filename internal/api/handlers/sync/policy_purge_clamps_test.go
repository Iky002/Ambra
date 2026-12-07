package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAuditWave1_H04_H05_M11_SyncPolicyPurgeTimeoutAndClamps(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	store, err := sqlite.Open(filepath.Join(tmp, "sync_wave1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(dataDir)

	hangFFmpeg := filepath.Join(tmp, "hang-ffmpeg.sh")
	hangScript := "#!/bin/sh\nexec sleep 10\n"
	if err := os.WriteFile(hangFFmpeg, []byte(hangScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = hangFFmpeg

	moviesLib, _ := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	dvrLib, _ := libRepo.CreateLibrary(ctx, "Recordings", "livetv", []string{tmp})

	mediaFile := filepath.Join(tmp, "vid.mkv")
	_ = os.WriteFile(mediaFile, []byte("MKV-CONTENT"), 0o644)

	safeMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: moviesLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Safe Movie", OfficialRating: "G", Path: mediaFile,
	}
	dvrItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: dvrLib.ID, ParentID: dvrLib.ID,
		Type: "Video", MediaType: "Video", Name: "DVR Rec", OfficialRating: "G", Path: mediaFile,
	}
	unratedSeries := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: moviesLib.ID,
		Type: "Series", Name: "Unrated Show", OfficialRating: "", IsFolder: true,
	}
	unratedEp := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: unratedSeries.ID, SeriesID: unratedSeries.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 1", OfficialRating: "", Path: mediaFile,
	}
	for _, it := range []*sqlite.ItemRecord{safeMovie, dvrItem, unratedSeries, unratedEp} {
		if err := libRepo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	alicePol := sqlite.DefaultUserPolicy(false)
	alicePol.EnableAllFolders = true
	alicePol.EnableLiveTvAccess = false
	alicePol.BlockUnratedItems = []string{"Series"}
	alicePol.EnableContentDownloading = true
	alicePol.EnableSyncTranscoding = true
	alicePol.EnableVideoPlaybackTranscoding = true
	alicePol.EnableAudioPlaybackTranscoding = true
	alice := &sqlite.UserRecord{ID: guid.New(), Name: "alice", Policy: alicePol, Config: sqlite.DefaultUserConfig()}

	bobPol := sqlite.DefaultUserPolicy(false)
	bobPol.EnableContentDownloading = true
	bobPol.EnableSyncTranscoding = true
	bobPol.EnableVideoPlaybackTranscoding = true
	bobPol.EnableAudioPlaybackTranscoding = true
	bob := &sqlite.UserRecord{ID: guid.New(), Name: "bob", Policy: bobPol, Config: sqlite.DefaultUserConfig()}

	for _, u := range []*sqlite.UserRecord{alice, bob} {
		_ = userRepo.CreateUser(ctx, u)
	}

	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)
	h.SetTranscodeTimeout(80 * time.Millisecond)
	h.StartWorker(ctx)
	defer h.StopWorker()

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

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

	// 1. H-04 & H-05: DVR livetv item and Series-unrated Episode are blocked when creating sync job!
	if code := doJSON(alice, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-a", "ItemIds": []string{dvrItem.ID},
	}).Code; code != http.StatusForbidden {
		t.Fatalf("H-04: expected 403 creating sync job for livetv item when EnableLiveTvAccess=false, got %d", code)
	}
	if code := doJSON(alice, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-a", "ItemIds": []string{unratedEp.ID},
	}).Code; code != http.StatusForbidden {
		t.Fatalf("H-05: expected 403 creating sync job for Episode of unrated Series when BlockUnratedItems=[Series], got %d", code)
	}

	// 2. M-11: Bitrate clamp (<= 200 Mbps) + transcode timeout marks item Failed instead of hanging forever!
	createAlice := doJSON(alice, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-a",
		"Quality":  "custom",
		"Bitrate":  999_999_999,
		"ItemIds":  []string{safeMovie.ID},
	})
	if createAlice.Code != http.StatusOK {
		t.Fatalf("expected 200 creating Alice sync job, got %d: %s", createAlice.Code, createAlice.Body.String())
	}
	var aliceCreated SyncJobCreationResult
	_ = json.Unmarshal(createAlice.Body.Bytes(), &aliceCreated)
	if aliceCreated.Job.Bitrate != 200_000_000 {
		t.Fatalf("M-11: expected clamped Bitrate 200000000, got %d", aliceCreated.Job.Bitrate)
	}

	// Wait for worker to time out the hanging FFmpeg transcode and mark item Failed.
	deadline := time.Now().Add(4 * time.Second)
	markedFailed := false
	for time.Now().Before(deadline) {
		if len(aliceCreated.JobItems) > 0 {
			ji, found, _ := h.GetJobItemForCaller(aliceCreated.JobItems[0].Id, guid.Normalize(alice.ID), true)
			if found && ji.Status == "Failed" {
				markedFailed = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !markedFailed {
		t.Fatal("M-11: expected timed-out sync transcode job item to transition to Failed")
	}

	// 3. M-11: handleUpdateJob enforces EnableContentDownloading!
	alicePolNoDL := alice.Policy
	alicePolNoDL.EnableContentDownloading = false
	_ = userRepo.UpdateUserPolicy(ctx, alice.ID, alicePolNoDL)
	aliceUpdated, _ := userRepo.GetUserByID(ctx, alice.ID)
	if code := doJSON(aliceUpdated, http.MethodPost, "/Sync/Jobs/"+aliceCreated.Job.Id, map[string]any{
		"Name":    "Updated",
		"Bitrate": 500_000_000,
	}).Code; code != http.StatusForbidden {
		t.Fatalf("M-11: expected 403 updating sync job when EnableContentDownloading=false, got %d", code)
	}

	// 4. M-11: PurgeUser removes all of Alice's jobs/items/cache while keeping Bob's job intact!
	createBob := doJSON(bob, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-b",
		"Quality":  "original",
		"ItemIds":  []string{safeMovie.ID},
	})
	if createBob.Code != http.StatusOK {
		t.Fatalf("expected 200 creating Bob sync job, got %d", createBob.Code)
	}
	var bobCreated SyncJobCreationResult
	_ = json.Unmarshal(createBob.Body.Bytes(), &bobCreated)

	aliceCacheDir := filepath.Join(dataDir, "cache", "sync", aliceCreated.Job.Id)
	_ = os.MkdirAll(aliceCacheDir, 0o755)
	aliceCacheFile := filepath.Join(aliceCacheDir, "out.mp4")
	_ = os.WriteFile(aliceCacheFile, []byte("CACHED"), 0o644)

	h.PurgeUser(ctx, alice.ID)

	if code := doJSON(aliceUpdated, http.MethodGet, "/Sync/Jobs/"+aliceCreated.Job.Id, nil).Code; code != http.StatusNotFound {
		t.Fatalf("M-11: expected Alice's job to be purged (404), got %d", code)
	}
	if _, statErr := os.Stat(aliceCacheFile); !os.IsNotExist(statErr) {
		t.Fatalf("M-11: expected Alice's sync cache directory to be deleted, statErr=%v", statErr)
	}
	if code := doJSON(bob, http.MethodGet, "/Sync/Jobs/"+bobCreated.Job.Id, nil).Code; code != http.StatusOK {
		t.Fatalf("M-11: expected Bob's job to remain intact (200), got %d", code)
	}
}

func TestSyncUpdateJobPolicyEnableFailClosedAndWorkerUserRecheck(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	store, err := sqlite.Open(filepath.Join(tmp, "sync_m03.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(dataDir)

	markerFile := filepath.Join(tmp, "ffmpeg-ran.marker")
	fakeFF := filepath.Join(tmp, "fake-sync-ffmpeg.sh")
	ffScript := "#!/bin/sh\nprintf 'ran' > '" + markerFile + "'\nfor last; do :; done\nprintf 'TRANSCODED' > \"$last\"\n"
	if err := os.WriteFile(fakeFF, []byte(ffScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = fakeFF

	moviesLib, _ := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	musicLib, _ := libRepo.CreateLibrary(ctx, "Music", "music", []string{tmp})

	vidFile := filepath.Join(tmp, "movie.mp4")
	_ = os.WriteFile(vidFile, []byte("MP4"), 0o644)
	audFile := filepath.Join(tmp, "song.mp3")
	_ = os.WriteFile(audFile, []byte("MP3"), 0o644)
	strmFile := filepath.Join(tmp, "remote.strm")
	_ = os.WriteFile(strmFile, []byte("https://93.184.216.34/video.mp4\n"), 0o644)

	movieItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: moviesLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Movie", Path: vidFile,
	}
	audioItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: musicLib.ID, ParentID: musicLib.ID,
		Type: "Audio", MediaType: "Audio", Name: "Song", Path: audFile,
	}
	strmItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: moviesLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Remote STRM", Path: strmFile,
	}
	for _, it := range []*sqlite.ItemRecord{movieItem, audioItem, strmItem} {
		if err := libRepo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	// User allowed to download and transcode Audio, but NOT Video!
	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableContentDownloading = true
	pol.EnableSyncTranscoding = true
	pol.EnableVideoPlaybackTranscoding = false
	pol.EnableAudioPlaybackTranscoding = true
	user := &sqlite.UserRecord{ID: guid.New(), Name: "carol", Policy: pol, Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, user)

	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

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

	// 1. Create original-quality job on Video item -> succeeds (200).
	createOrig := doJSON(user, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-c",
		"Quality":  "original",
		"ItemIds":  []string{movieItem.ID},
	})
	if createOrig.Code != http.StatusOK {
		t.Fatalf("expected 200 creating original-quality video sync job, got %d: %s", createOrig.Code, createOrig.Body.String())
	}
	var created SyncJobCreationResult
	_ = json.Unmarshal(createOrig.Body.Bytes(), &created)

	// Upgrading that Video job via handleUpdateJob to transcode (Quality=high or Bitrate>0) must return 403!
	if rec := doJSON(user, http.MethodPost, "/Sync/Jobs/"+created.Job.Id, map[string]any{
		"Quality": "high",
		"Bitrate": 4_000_000,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when handleUpdateJob enables video transcoding without EnableVideoPlaybackTranscoding, got %d", rec.Code)
	}

	// 2. handleEnableJobItem fails closed (409 Conflict, Status=Failed, OutputPath="") for .strm / http(s):// when !wantTC or !transcodeConfigured!
	userAllPol := pol
	userAllPol.EnableVideoPlaybackTranscoding = true
	_ = userRepo.UpdateUserPolicy(ctx, user.ID, userAllPol)
	userAll, _ := userRepo.GetUserByID(ctx, user.ID)

	h.SetFFmpegPath(filepath.Join(tmp, "nonexistent-ffmpeg-bin"))
	strmJobID := guid.New()
	strmJIID := guid.New()
	httpJIID := guid.New()
	h.mu.Lock()
	h.state.Jobs = append(h.state.Jobs, SyncJob{
		Id:       strmJobID,
		UserId:   guid.Normalize(userAll.ID),
		TargetId: "dev-strm",
		Quality:  "original",
		Status:   "Failed",
	})
	h.state.JobItems = append(h.state.JobItems,
		SyncJobItem{
			Id:         strmJIID,
			JobId:      strmJobID,
			ItemId:     strmItem.ID,
			MediaType:  "Video",
			SourcePath: strmFile,
			OutputPath: "",
			Status:     "Failed",
		},
		SyncJobItem{
			Id:         httpJIID,
			JobId:      strmJobID,
			ItemId:     movieItem.ID,
			MediaType:  "Video",
			SourcePath: "https://93.184.216.34/remote-movie.mp4",
			OutputPath: "",
			Status:     "Failed",
		},
	)
	h.mu.Unlock()

	// Calling /Sync/JobItems/{Id}/Enable when !wantTC (Quality=original) on .strm and https:// must fail closed with 409 Conflict!
	for _, badJIID := range []string{strmJIID, httpJIID} {
		recEnableNoTC := doJSON(userAll, http.MethodPost, "/Sync/JobItems/"+badJIID+"/Enable", nil)
		if recEnableNoTC.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict enabling remote/strm job item %s without transcoding, got %d: %s", badJIID, recEnableNoTC.Code, recEnableNoTC.Body.String())
		}
		jiAfter, found, _ := h.GetJobItemForCaller(badJIID, guid.Normalize(userAll.ID), true)
		if !found || jiAfter.Status != "Failed" || jiAfter.OutputPath != "" {
			t.Fatalf("expected Status=Failed and OutputPath=\"\" after rejected Enable, got %+v", jiAfter)
		}
	}

	// Also test Quality=high when FFmpeg is unconfigured (!transcodeConfigured) -> 409 Conflict!
	h.mu.Lock()
	for i := range h.state.Jobs {
		if h.state.Jobs[i].Id == strmJobID {
			h.state.Jobs[i].Quality = "high"
			h.state.Jobs[i].Bitrate = 2_000_000
		}
	}
	h.mu.Unlock()
	if recEnableNoFF := doJSON(userAll, http.MethodPost, "/Sync/JobItems/"+strmJIID+"/Enable", nil); recEnableNoFF.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict enabling .strm job item when transcode unconfigured, got %d", recEnableNoFF.Code)
	}

	// 3. processQueuedSyncItem re-verifies user exists, not disabled, EnableContentDownloading, and canUserTranscodeSyncMedia before running FFmpeg!
	h.SetFFmpegPath(fakeFF)
	cfg.FFmpegPath = fakeFF
	createAudioTC := doJSON(userAll, http.MethodPost, "/Sync/Jobs", map[string]any{
		"TargetId": "dev-aud",
		"Quality":  "high",
		"Bitrate":  192_000,
		"ItemIds":  []string{audioItem.ID},
	})
	if createAudioTC.Code != http.StatusOK {
		t.Fatalf("create audio transcode job: %d %s", createAudioTC.Code, createAudioTC.Body.String())
	}
	var audCreated SyncJobCreationResult
	_ = json.Unmarshal(createAudioTC.Body.Bytes(), &audCreated)
	audJI := audCreated.JobItems[0]

	// Revoke audio transcoding before worker runs -> processQueuedSyncItem must mark Failed WITHOUT invoking FFmpeg!
	revokedPol := userAllPol
	revokedPol.EnableAudioPlaybackTranscoding = false
	_ = userRepo.UpdateUserPolicy(ctx, user.ID, revokedPol)
	_ = os.Remove(markerFile)

	h.processQueuedSyncItem(ctx, &queuedSyncWork{
		job:       audCreated.Job,
		jobItem:   audJI,
		srcPath:   audFile,
		mediaType: "Audio",
	})
	if _, statErr := os.Stat(markerFile); !os.IsNotExist(statErr) {
		t.Fatal("FFmpeg should NOT have been executed after user lost EnableAudioPlaybackTranscoding")
	}
	jiRevoked, _, _ := h.GetJobItemForCaller(audJI.Id, guid.Normalize(user.ID), true)
	if jiRevoked.Status != "Failed" || jiRevoked.OutputPath != "" {
		t.Fatalf("expected item marked Failed with empty OutputPath after policy revocation, got %+v", jiRevoked)
	}

	// Disable user completely -> also fails closed before FFmpeg!
	disabledPol := userAllPol
	disabledPol.IsDisabled = true
	_ = userRepo.UpdateUserPolicy(ctx, user.ID, disabledPol)
	h.mu.Lock()
	for i := range h.state.JobItems {
		if h.state.JobItems[i].Id == audJI.Id {
			h.state.JobItems[i].Status = "Queued"
		}
	}
	h.mu.Unlock()
	h.processQueuedSyncItem(ctx, &queuedSyncWork{
		job:       audCreated.Job,
		jobItem:   audJI,
		srcPath:   audFile,
		mediaType: "Audio",
	})
	if _, statErr := os.Stat(markerFile); !os.IsNotExist(statErr) {
		t.Fatal("FFmpeg should NOT have been executed for disabled user")
	}
	jiDisabled, _, _ := h.GetJobItemForCaller(audJI.Id, guid.Normalize(user.ID), true)
	if jiDisabled.Status != "Failed" {
		t.Fatalf("expected item marked Failed for disabled user, got %+v", jiDisabled)
	}
}

