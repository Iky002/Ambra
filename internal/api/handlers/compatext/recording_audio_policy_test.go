package compatext

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/handlers/livetv"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestLiveRecordingHLSOmittedAudioCodecDefaultsToCopyWhenDisabled(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "ce_rec_audio.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	cfg := config.Default(tmp)
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer tcMgr.Close()

	recDir := filepath.Join(tmp, "recordings")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	recFile := filepath.Join(recDir, "show.ts")
	if err := os.WriteFile(recFile, []byte("fake-ts"), 0o644); err != nil {
		t.Fatal(err)
	}

	ltHandler := livetv.New(store, cfg)
	defer ltHandler.Close()
	addedRec := ltHandler.AddRecording(ctx, livetv.RecordingInfo{
		Name:        "Evening News",
		ChannelId:   "ch-1",
		ChannelName: "News 1",
		Status:      "Completed",
		StartDate:   time.Now().UTC().Add(-time.Hour),
		EndDate:     time.Now().UTC(),
		Path:        recFile,
	})

	// Default non-admin user: EnablePlaybackRemuxing=true, EnableVideoPlaybackTranscoding=false, EnableAudioPlaybackTranscoding=false
	viewer := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "viewer",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)
	h.SetLiveTV(ltHandler)
	h.SetTranscodeManager(tcMgr)

	router := h.BuildRouter(AuthFuncs{})

	call := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = "127.0.0.1:51234"
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: viewer, Token: "tok"}))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Omitted AudioCodec with VideoCodec=copy succeeds (defaults to copy) and registers session with AudioCodec=copy
	if rec := call("/LiveTv/LiveRecordings/" + addedRec.Id + "/hls/master.m3u8?VideoCodec=copy&PlaySessionId=rec-ps-1"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for recording HLS remux with omitted AudioCodec, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := call("/LiveTv/LiveRecordings/" + addedRec.Id + "/hls/live.m3u8?VideoCodec=copy&PlaySessionId=rec-ps-1"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for recording live.m3u8 remux with omitted AudioCodec, got %d: %s", rec.Code, rec.Body.String())
	}
	foundCopy := false
	for _, s := range tcMgr.ActiveSessions() {
		if s.ItemID == addedRec.Id {
			tcInfo := tcMgr.ActiveTranscodingInfo(s.DeviceID, s.PlaySessionID)
			if tcInfo == nil || tcInfo.AudioCodec != "copy" || !tcInfo.IsAudioDirect {
				t.Fatalf("expected recording session AudioCodec=copy when EnableAudioPlaybackTranscoding=false, got %+v", tcInfo)
			}
			foundCopy = true
		}
	}
	if !foundCopy {
		t.Fatalf("expected active transcode session for recording %s", addedRec.Id)
	}

	// 2. Explicit AudioCodec=copy succeeds
	if rec := call("/LiveTv/LiveRecordings/" + addedRec.Id + "/hls/master.m3u8?VideoCodec=copy&AudioCodec=copy"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for explicit AudioCodec=copy, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Explicit audio transcoding requests still return 403 Forbidden
	for _, ac := range []string{"aac", "opus", "mp3", "weirdcodec"} {
		if rec := call("/LiveTv/LiveRecordings/" + addedRec.Id + "/hls/master.m3u8?VideoCodec=copy&AudioCodec=" + ac); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for explicit AudioCodec=%s when EnableAudioPlaybackTranscoding=false, got %d", ac, rec.Code)
		}
	}
}
