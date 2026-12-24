package hls

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestEffectiveHLSQuotaHelpers(t *testing.T) {
	if got := effectiveStreamLimit(4, 1); got != 1 {
		t.Fatalf("effectiveStreamLimit(4, 1) = %d, want 1", got)
	}
	if got := effectiveStreamLimit(1, 4); got != 1 {
		t.Fatalf("effectiveStreamLimit(1, 4) = %d, want 1", got)
	}
	if got := effectiveStreamLimit(4, 0); got != 4 {
		t.Fatalf("effectiveStreamLimit(4, 0) = %d, want 4", got)
	}
	if got := effectiveRemoteBitrateLimit(5_000_000, 1_200_000); got != 1_200_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(5M, 1.2M) = %d, want 1.2M", got)
	}
	if got := effectiveRemoteBitrateLimit(1_200_000, 5_000_000); got != 1_200_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(1.2M, 5M) = %d, want 1.2M", got)
	}
	if got := effectiveRemoteBitrateLimit(5_000_000, 0); got != 5_000_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(5M, 0) = %d, want 5M", got)
	}
}

func TestPerUserHLSRateAndStreamLimits(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)
	cfg.RemoteClientBitrateLimit = 0 // global unlimited
	cfg.SimultaneousStreamLimit = 0  // global unlimited
	cfg.FFmpegPath = "/nonexistent/ffmpeg"

	authSvc := auth.NewService(userRepo, cfg)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	lib, _ := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	videoPath := filepath.Join(tmp, "movie.mkv")
	_ = os.WriteFile(videoPath, []byte("MKV-CONTENT"), 0o644)

	rt := int64(120 * transcode.TicksPerSecond)
	item := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "QuotaMovie", Path: videoPath, RuntimeTicks: &rt,
	}
	_ = libRepo.UpsertItem(ctx, item)
	_ = libRepo.UpsertMediaSourceAndStreams(ctx, item.ID, sqlite.MediaSourceRecord{
		ID: item.ID, ItemID: item.ID, Path: videoPath, Container: "mkv", Bitrate: 8_000_000,
	})

	u, err := authSvc.CreateUser(ctx, "hls_quota_user", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableVideoPlaybackTranscoding = true
	pol.SimultaneousStreamLimit = 1
	pol.RemoteClientBitrateLimit = 1_200_000
	if err := userRepo.UpdateUserPolicy(ctx, u.ID, pol); err != nil {
		t.Fatal(err)
	}
	u.Policy = pol

	defaultUser, err := authSvc.CreateUser(ctx, "hls_default_no_tc", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}

	h := New(libRepo, mgr, cfg)
	h.SetUserRepo(userRepo)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	withUser := func(r *http.Request) *http.Request {
		return r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: u}))
	}

	// 1. Remote HLS master.m3u8 clamps BANDWIDTH to per-user RemoteClientBitrateLimit (1,200,000)
	req := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/master.m3u8?VideoCodec=copy&MaxStreamingBitrate=10000000", nil)
	req.RemoteAddr = "8.8.8.8:55501"
	req = withUser(req)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("master.m3u8 status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "BANDWIDTH=1200000") {
		t.Fatalf("expected BANDWIDTH clamped to per-user 1200000, got:\n%s", body)
	}

	// 2. Per-user SimultaneousStreamLimit=1 isolation: User B holding 1 slot does NOT block u
	relOther, okOther := mgr.TryAcquireStreamSlotForUser("occupied-other-user", "user-b", 0, 1)
	if !okOther {
		t.Fatal("failed to hold user-b slot")
	}
	reqIso := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/master.m3u8?PlaySessionId=ps-iso", nil)
	reqIso.RemoteAddr = "127.0.0.1:55502"
	reqIso = withUser(reqIso)
	recIso := httptest.NewRecorder()
	mux.ServeHTTP(recIso, reqIso)
	if recIso.Code != http.StatusOK {
		relOther()
		t.Fatalf("expected 200 when only another user holds a slot, got %d body=%s", recIso.Code, recIso.Body.String())
	}
	relOther()

	// 3. Per-user SimultaneousStreamLimit=1 returns 429 when u's own slot is occupied
	release, ok := mgr.TryAcquireStreamSlotForUser("occupied-hls-session", u.ID, 0, 1)
	if !ok {
		t.Fatal("failed to hold slot")
	}
	req2 := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?PlaySessionId=ps-user-2", nil)
	req2.RemoteAddr = "127.0.0.1:55502"
	req2 = withUser(req2)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		release()
		t.Fatalf("expected 429 when per-user SimultaneousStreamLimit=1 is occupied, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	release()

	// 4. Stricter globalLimit=1 cannot be bypassed even when userLimit=5 > globalLimit
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 1
	})
	pol.SimultaneousStreamLimit = 5
	if err := userRepo.UpdateUserPolicy(ctx, u.ID, pol); err != nil {
		t.Fatal(err)
	}
	u.Policy = pol
	relGlobal, okGlobal := mgr.TryAcquireStreamSlotForUser("user-b-global", "user-b", 1, 0)
	if !okGlobal {
		t.Fatal("failed to hold global slot")
	}
	reqGlob := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?PlaySessionId=ps-glob", nil)
	reqGlob.RemoteAddr = "127.0.0.1:55503"
	reqGlob = withUser(reqGlob)
	recGlob := httptest.NewRecorder()
	mux.ServeHTTP(recGlob, reqGlob)
	relGlobal()
	if recGlob.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when global SimultaneousStreamLimit=1 is full despite userLimit=5, got %d body=%s", recGlob.Code, recGlob.Body.String())
	}
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 0
	})

	// 5. Default regular user (EnableVideoPlaybackTranscoding=false) gets 403 on HLS transcode
	reqDefault := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/master.m3u8?VideoCodec=h264", nil)
	reqDefault = reqDefault.WithContext(middleware.WithAuthContext(reqDefault.Context(), &middleware.AuthContext{User: defaultUser}))
	recDefault := httptest.NewRecorder()
	mux.ServeHTTP(recDefault, reqDefault)
	if recDefault.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for default regular user on HLS transcode, got %d body=%s", recDefault.Code, recDefault.Body.String())
	}
}
