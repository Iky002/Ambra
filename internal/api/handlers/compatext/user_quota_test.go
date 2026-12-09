package compatext

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/handlers/livetv"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestEffectiveCompatExtQuotaHelpers(t *testing.T) {
	if got := effectiveStreamLimit(4, 2); got != 2 {
		t.Fatalf("effectiveStreamLimit(4, 2) = %d, want 2", got)
	}
	if got := effectiveStreamLimit(4, 0); got != 4 {
		t.Fatalf("effectiveStreamLimit(4, 0) = %d, want 4", got)
	}
	if got := effectiveRemoteBitrateLimit(6_000_000, 1_000_000); got != 1_000_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(6M, 1M) = %d, want 1M", got)
	}
	if got := effectiveRemoteBitrateLimit(6_000_000, 0); got != 6_000_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(6M, 0) = %d, want 6M", got)
	}
}

func TestPerUserLiveRecordingQuotas(t *testing.T) {
	tmp := t.TempDir()
	recDir := filepath.Join(tmp, "recordings")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(filepath.Join(tmp, "ce_quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	cfg := config.Default(tmp)
	cfg.RemoteClientBitrateLimit = 0 // global unlimited
	cfg.SimultaneousStreamLimit = 0  // global unlimited
	cfg.FFmpegPath = "/nonexistent/ffmpeg"

	userRepo := sqlite.NewUserRepo(store)
	libRepo := sqlite.NewLibraryRepo(store)
	authSvc := auth.NewService(userRepo, cfg)

	u, err := authSvc.CreateUser(ctx, "dvr_quota_user", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableLiveTvAccess = true
	pol.EnableVideoPlaybackTranscoding = true
	pol.EnableAudioPlaybackTranscoding = true
	pol.SimultaneousStreamLimit = 1
	pol.RemoteClientBitrateLimit = 1_000_000
	if err := userRepo.UpdateUserPolicy(ctx, u.ID, pol); err != nil {
		t.Fatal(err)
	}
	uAuth, err := authSvc.AuthenticateByName(ctx, "dvr_quota_user", "pass1234", "", auth.ClientInfo{DeviceID: "d-quota"})
	if err != nil {
		t.Fatal(err)
	}

	recFile := filepath.Join(recDir, "show.ts")
	_ = os.WriteFile(recFile, []byte("TS-RECORDING-DATA"), 0o644)

	tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer tcMgr.Close()

	lt := livetv.New(store, cfg)
	defer lt.Close()
	now := time.Now().UTC()
	addedRec := lt.AddRecording(ctx, livetv.RecordingInfo{
		Id:        guid.New(),
		Name:      "Evening News",
		Path:      recFile,
		Status:    "Completed",
		StartDate: now.Add(-10 * time.Minute),
		EndDate:   now,
	})

	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)
	h.SetLiveTV(lt)
	h.SetTranscodeManager(tcMgr)

	authMW := middleware.NewAuth(authSvc, nil)
	router := h.BuildRouter(AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
	})

	doAsUser := func(target, remoteAddr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("X-Emby-Token", uAuth.AccessToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Remote live recording HLS master.m3u8 clamps BANDWIDTH to per-user RemoteClientBitrateLimit (1,000,000)
	recHLS := doAsUser("/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8?VideoBitrate=8000000&AudioBitrate=192000", "8.8.8.8:42001")
	if recHLS.Code != http.StatusOK {
		t.Fatalf("recording master.m3u8 status=%d body=%s", recHLS.Code, recHLS.Body.String())
	}
	if !strings.Contains(recHLS.Body.String(), "BANDWIDTH=1000000") {
		t.Fatalf("expected BANDWIDTH clamped to per-user 1000000, got:\n%s", recHLS.Body.String())
	}

	// 2. Per-user SimultaneousStreamLimit=1 returns 429 on direct recording stream and live.m3u8 when slot is occupied
	release, ok := tcMgr.TryAcquireStreamSlot(1, "occupied-rec-slot")
	if !ok {
		t.Fatal("failed to hold slot")
	}
	defer release()

	for _, uPath := range []string{
		"/LiveTv/LiveRecordings/" + addedRec.Id + "/stream",
		"/LiveTv/LiveRecordings/" + addedRec.Id + "/hls/live.m3u8?PlaySessionId=ps-rec-1",
	} {
		rec := doAsUser(uPath, "127.0.0.1:42002")
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 for %s when per-user SimultaneousStreamLimit=1 is occupied, got %d", uPath, rec.Code)
		}
	}
}
