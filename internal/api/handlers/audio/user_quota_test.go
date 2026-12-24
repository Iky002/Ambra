package audio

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
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestEffectiveAudioQuotaHelpers(t *testing.T) {
	if got := effectiveStreamLimit(3, 1); got != 1 {
		t.Fatalf("effectiveStreamLimit(3, 1) = %d, want 1", got)
	}
	if got := effectiveStreamLimit(1, 3); got != 1 {
		t.Fatalf("effectiveStreamLimit(1, 3) = %d, want 1", got)
	}
	if got := effectiveStreamLimit(3, 0); got != 3 {
		t.Fatalf("effectiveStreamLimit(3, 0) = %d, want 3", got)
	}
	if got := effectiveRemoteBitrateLimit(320_000, 128_000); got != 128_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(320k, 128k) = %d, want 128k", got)
	}
	if got := effectiveRemoteBitrateLimit(128_000, 320_000); got != 128_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(128k, 320k) = %d, want 128k", got)
	}
	if got := effectiveRemoteBitrateLimit(320_000, 0); got != 320_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(320k, 0) = %d, want 320k", got)
	}
}

func TestPerUserAudioBitrateAndStreamQuotas(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "audio_quota.db"))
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

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	musicLib, _ := libRepo.CreateLibrary(ctx, "Music", "music", []string{tmp})
	audioFile := filepath.Join(tmp, "track.flac")
	_ = os.WriteFile(audioFile, []byte("fLaC-DATA"), 0o644)
	rt := int64(60 * transcode.TicksPerSecond)
	song := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: musicLib.ID, ParentID: musicLib.ID,
		Type: "Audio", MediaType: "Audio", Name: "HiResTrack", Path: audioFile, RuntimeTicks: &rt,
	}
	_ = libRepo.UpsertItem(ctx, song)
	_ = libRepo.UpsertMediaSourceAndStreams(ctx, song.ID, sqlite.MediaSourceRecord{
		ID: song.ID, ItemID: song.ID, Path: audioFile, Container: "flac", Bitrate: 900_000,
	})

	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableAudioPlaybackTranscoding = true
	pol.SimultaneousStreamLimit = 1
	pol.RemoteClientBitrateLimit = 128_000
	u := &sqlite.UserRecord{ID: guid.New(), Name: "audio_quota_user", Policy: pol, Config: sqlite.DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	defaultUser := &sqlite.UserRecord{ID: guid.New(), Name: "audio_default_no_tc", Policy: sqlite.DefaultUserPolicy(false), Config: sqlite.DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, defaultUser); err != nil {
		t.Fatal(err)
	}

	h := New(libRepo, cfg)
	h.SetUserRepo(userRepo)
	h.SetTranscodeManager(mgr)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	withUser := func(r *http.Request) *http.Request {
		return r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: u}))
	}

	// 1. Direct audio stream from WAN rejects 900kbps FLAC due to per-user 128kbps RemoteClientBitrateLimit
	reqDirect := httptest.NewRequest(http.MethodGet, "/Audio/"+song.ID+"/stream", nil)
	reqDirect.RemoteAddr = "8.8.8.8:40001"
	reqDirect = withUser(reqDirect)
	recDirect := httptest.NewRecorder()
	mux.ServeHTTP(recDirect, reqDirect)
	if recDirect.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on WAN direct audio stream exceeding per-user limit, got %d", recDirect.Code)
	}

	// 2. Audio HLS master.m3u8 from WAN clamps AudioBitrate to per-user 128000
	reqHLS := httptest.NewRequest(http.MethodGet, "/Audio/"+song.ID+"/master.m3u8?AudioBitrate=320000", nil)
	reqHLS.RemoteAddr = "8.8.8.8:40002"
	reqHLS = withUser(reqHLS)
	recHLS := httptest.NewRecorder()
	mux.ServeHTTP(recHLS, reqHLS)
	if recHLS.Code != http.StatusOK {
		t.Fatalf("audio master.m3u8 status=%d body=%s", recHLS.Code, recHLS.Body.String())
	}
	if !strings.Contains(recHLS.Body.String(), "BANDWIDTH=128000") {
		t.Fatalf("expected BANDWIDTH=128000 clamped by per-user limit, got:\n%s", recHLS.Body.String())
	}

	// 3. Per-user SimultaneousStreamLimit=1 isolation: User B holding 1 slot does NOT block u
	relOther, okOther := mgr.TryAcquireStreamSlotForUser("occupied-other-audio", "user-b", 0, 1)
	if !okOther {
		t.Fatal("failed to hold user-b slot")
	}
	reqIso := httptest.NewRequest(http.MethodGet, "/Audio/"+song.ID+"/stream?PlaySessionId=ps-iso", nil)
	reqIso.RemoteAddr = "127.0.0.1:40003"
	reqIso = withUser(reqIso)
	recIso := httptest.NewRecorder()
	mux.ServeHTTP(recIso, reqIso)
	relOther()
	if recIso.Code != http.StatusOK {
		t.Fatalf("expected 200 when only another user holds a slot, got %d", recIso.Code)
	}

	// 4. Per-user SimultaneousStreamLimit=1 returns 429 on LAN direct stream, universal direct play, and HLS when u's own slot is occupied
	release, ok := mgr.TryAcquireStreamSlotForUser("occupied-audio-slot", u.ID, 0, 1)
	if !ok {
		t.Fatal("failed to hold slot")
	}
	for _, uPath := range []string{
		"/Audio/" + song.ID + "/stream?PlaySessionId=ps-1",
		"/Audio/" + song.ID + "/universal?Container=flac&PlaySessionId=ps-2",
		"/Audio/" + song.ID + "/main.m3u8?PlaySessionId=ps-3",
	} {
		req := httptest.NewRequest(http.MethodGet, uPath, nil)
		req.RemoteAddr = "127.0.0.1:40003"
		req = withUser(req)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			release()
			t.Fatalf("expected 429 for %s when per-user SimultaneousStreamLimit=1 is occupied, got %d", uPath, rec.Code)
		}
	}
	release()

	// 5. Stricter globalLimit=1 cannot be bypassed even when userLimit=5 > globalLimit
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 1
	})
	pol.SimultaneousStreamLimit = 5
	if err := userRepo.UpdateUserPolicy(ctx, u.ID, pol); err != nil {
		t.Fatal(err)
	}
	u.Policy = pol
	relGlobal, okGlobal := mgr.TryAcquireStreamSlotForUser("user-b-global-audio", "user-b", 1, 0)
	if !okGlobal {
		t.Fatal("failed to hold global slot")
	}
	reqGlob := httptest.NewRequest(http.MethodGet, "/Audio/"+song.ID+"/main.m3u8?PlaySessionId=ps-glob", nil)
	reqGlob.RemoteAddr = "127.0.0.1:40004"
	reqGlob = withUser(reqGlob)
	recGlob := httptest.NewRecorder()
	mux.ServeHTTP(recGlob, reqGlob)
	relGlobal()
	if recGlob.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when global SimultaneousStreamLimit=1 is full despite userLimit=5, got %d", recGlob.Code)
	}
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 0
	})

	// 6. Default regular user (EnableAudioPlaybackTranscoding=false) gets 403 on audio HLS transcode
	reqDefault := httptest.NewRequest(http.MethodGet, "/Audio/"+song.ID+"/master.m3u8?AudioBitrate=128000", nil)
	reqDefault = reqDefault.WithContext(middleware.WithAuthContext(reqDefault.Context(), &middleware.AuthContext{User: defaultUser}))
	recDefault := httptest.NewRecorder()
	mux.ServeHTTP(recDefault, reqDefault)
	if recDefault.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for default regular user on audio HLS transcode, got %d body=%s", recDefault.Code, recDefault.Body.String())
	}

	// 7. Book and Photo items are rejected with 403 Forbidden on Audio HLS playlist and segment endpoints
	for _, tc := range []struct {
		name      string
		itemType  string
		mediaType string
		filename  string
	}{
		{"book", "Book", "Book", "novel.epub"},
		{"photo", "Photo", "Photo", "pic.jpg"},
	} {
		fp := filepath.Join(tmp, tc.filename)
		_ = os.WriteFile(fp, []byte("DUMMY-DATA"), 0o644)
		it := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: musicLib.ID, ParentID: musicLib.ID,
			Type: tc.itemType, MediaType: tc.mediaType, Name: tc.name, Path: fp,
		}
		if err := libRepo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
		for _, ep := range []string{
			"/Audio/" + it.ID + "/master.m3u8",
			"/Audio/" + it.ID + "/main.m3u8",
			"/Audio/" + it.ID + "/hls1/main/0.ts",
		} {
			req := withUser(httptest.NewRequest(http.MethodGet, ep, nil))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s on %s: expected 403 Forbidden, got %d body=%s", tc.name, ep, rec.Code, rec.Body.String())
			}
		}
	}
}
