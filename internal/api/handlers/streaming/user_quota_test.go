package streaming

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/playback"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestEffectiveQuotaHelpers(t *testing.T) {
	if got := effectiveStreamLimit(5, 2); got != 2 {
		t.Fatalf("effectiveStreamLimit(5, 2) = %d, want 2", got)
	}
	if got := effectiveStreamLimit(2, 5); got != 2 {
		t.Fatalf("effectiveStreamLimit(2, 5) = %d, want 2", got)
	}
	if got := effectiveStreamLimit(5, 0); got != 5 {
		t.Fatalf("effectiveStreamLimit(5, 0) = %d, want 5", got)
	}
	if got := effectiveRemoteBitrateLimit(8_000_000, 1_500_000); got != 1_500_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(8M, 1.5M) = %d, want 1.5M", got)
	}
	if got := effectiveRemoteBitrateLimit(1_500_000, 8_000_000); got != 1_500_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(1.5M, 8M) = %d, want 1.5M", got)
	}
	if got := effectiveRemoteBitrateLimit(8_000_000, 0); got != 8_000_000 {
		t.Fatalf("effectiveRemoteBitrateLimit(8M, 0) = %d, want 8M", got)
	}
}

func TestPerUserStreamAndRemoteBitrateQuotas(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)
	cfg.RemoteClientBitrateLimit = 0 // global unlimited; per-user overrides must still enforce
	cfg.SimultaneousStreamLimit = 0  // global unlimited; per-user overrides must still enforce

	authSvc := auth.NewService(userRepo, cfg)
	tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer tcMgr.Close()

	lib, _ := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	videoPath := filepath.Join(tmp, "movie.mp4")
	_ = os.WriteFile(videoPath, []byte("MP4-DATA-CONTENT"), 0o644)

	rt := int64(600 * transcode.TicksPerSecond)
	item := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "HighBitrateMovie", Path: videoPath, RuntimeTicks: &rt,
	}
	_ = libRepo.UpsertItem(ctx, item)
	_ = libRepo.UpsertMediaSourceAndStreams(ctx, item.ID, sqlite.MediaSourceRecord{
		ID: item.ID, ItemID: item.ID, Path: videoPath, Container: "mp4", Bitrate: 5_000_000,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "h264", Width: 1920, Height: 1080, Bitrate: 4_800_000},
			{StreamIndex: 1, StreamType: "Audio", Codec: "aac", Channels: 2, Bitrate: 200_000},
		},
	})

	quotaUser, err := authSvc.CreateUser(ctx, "quota_user", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	pol := sqlite.DefaultUserPolicy(false)
	pol.SimultaneousStreamLimit = 1
	pol.RemoteClientBitrateLimit = 1_500_000
	if err := userRepo.UpdateUserPolicy(ctx, quotaUser.ID, pol); err != nil {
		t.Fatal(err)
	}
	quotaUser.Policy = pol

	engine := playback.New(libRepo, plugins.NewRegistry(), cfg)
	h := New(libRepo, engine, nil)
	h.SetUserRepo(userRepo)
	h.SetTranscodeManager(tcMgr)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	withUser := func(r *http.Request) *http.Request {
		return r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: quotaUser}))
	}

	// 1. PlaybackInfo from remote IP clamps MaxStreamingBitrate to user's 1.5 Mbps limit (disabling DirectPlay for 5 Mbps source)
	pbReq := httptest.NewRequest(http.MethodPost, "/Items/"+item.ID+"/PlaybackInfo", strings.NewReader(`{"MaxStreamingBitrate":20000000}`))
	pbReq.RemoteAddr = "8.8.8.8:44321"
	pbReq = withUser(pbReq)
	pbRec := httptest.NewRecorder()
	mux.ServeHTTP(pbRec, pbReq)
	if pbRec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status=%d body=%s", pbRec.Code, pbRec.Body.String())
	}
	var pbResp dto.PlaybackInfoResponse
	if err := json.Unmarshal(pbRec.Body.Bytes(), &pbResp); err != nil {
		t.Fatal(err)
	}
	if len(pbResp.MediaSources) == 0 || pbResp.MediaSources[0].SupportsDirectPlay {
		t.Fatalf("expected SupportsDirectPlay=false when 5Mbps source exceeds per-user 1.5Mbps remote limit, got %+v", pbResp.MediaSources)
	}

	// 2. Remote direct stream rejects 5 Mbps source with 403 due to per-user RemoteClientBitrateLimit
	remReq := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/stream", nil)
	remReq.RemoteAddr = "8.8.8.8:44322"
	remReq = withUser(remReq)
	remRec := httptest.NewRecorder()
	mux.ServeHTTP(remRec, remReq)
	if remRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on remote direct stream exceeding per-user RemoteClientBitrateLimit, got %d", remRec.Code)
	}

	// 3. Per-user SimultaneousStreamLimit=1 isolation: User B holding 1 slot does NOT block quotaUser
	relOtherUser, okOther := tcMgr.TryAcquireStreamSlotForUser("other-user-session", "user-b", 0, 1)
	if !okOther {
		t.Fatal("failed to hold user-b stream slot")
	}
	isoReq := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/stream?PlaySessionId=ps-iso", nil)
	isoReq.RemoteAddr = "127.0.0.1:44323"
	isoReq = withUser(isoReq)
	isoRec := httptest.NewRecorder()
	mux.ServeHTTP(isoRec, isoReq)
	if isoRec.Code != http.StatusOK {
		relOtherUser()
		t.Fatalf("expected 200 when only another user holds a slot (per-user isolation), got %d", isoRec.Code)
	}
	relOtherUser()

	// 4. Per-user SimultaneousStreamLimit=1 returns 429 on local direct stream when quotaUser's own slot is occupied
	release, ok := tcMgr.TryAcquireStreamSlotForUser("other-session", quotaUser.ID, 0, 1)
	if !ok {
		t.Fatal("failed to hold stream slot for quotaUser")
	}
	slotReq := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/stream?PlaySessionId=ps-new", nil)
	slotReq.RemoteAddr = "127.0.0.1:44323"
	slotReq = withUser(slotReq)
	slotRec := httptest.NewRecorder()
	mux.ServeHTTP(slotRec, slotReq)
	if slotRec.Code != http.StatusTooManyRequests {
		release()
		t.Fatalf("expected 429 when per-user SimultaneousStreamLimit=1 is occupied, got %d", slotRec.Code)
	}
	release()

	// 5. Stricter globalLimit=1 cannot be bypassed even when userLimit=5 > globalLimit
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 1
	})
	pol.SimultaneousStreamLimit = 5
	if err := userRepo.UpdateUserPolicy(ctx, quotaUser.ID, pol); err != nil {
		t.Fatal(err)
	}
	quotaUser.Policy = pol
	relGlobal, okGlobal := tcMgr.TryAcquireStreamSlotForUser("user-b-global", "user-b", 1, 0)
	if !okGlobal {
		t.Fatal("failed to hold global slot")
	}
	defer relGlobal()
	globReq := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/stream?PlaySessionId=ps-glob", nil)
	globReq.RemoteAddr = "127.0.0.1:44324"
	globReq = withUser(globReq)
	globRec := httptest.NewRecorder()
	mux.ServeHTTP(globRec, globReq)
	if globRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when global SimultaneousStreamLimit=1 is full despite userLimit=5, got %d", globRec.Code)
	}
}
