package hls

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

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestABRRungSwitchingAndActiveEncodingsStopForNonAdmin(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_abr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	cfg.SimultaneousStreamLimit = 1
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	ctx := context.Background()

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(tmp, "abr_movie.mkv")
	if err := os.WriteFile(videoPath, []byte("fake-mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	msID := guid.New()
	rt := int64(600_000_000)
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", MediaType: "Video", Name: "ABR Film", Container: "mkv", Path: videoPath, RuntimeTicks: &rt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := libRepo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: itemID, Name: "Main", Path: videoPath, Container: "mkv", RuntimeTicks: 600_000_000,
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 0, StreamType: "Video", Codec: "h264", Width: 1920, Height: 1080},
			{MediaSourceID: msID, ItemID: itemID, StreamIndex: 1, StreamType: "Audio", Codec: "aac", Channels: 2},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	userPol := sqlite.DefaultUserPolicy(false)
	userPol.EnableVideoPlaybackTranscoding = true
	userPol.EnableAudioPlaybackTranscoding = true
	userPol.SimultaneousStreamLimit = 1
	alice := &sqlite.UserRecord{ID: guid.New(), Name: "alice", Policy: userPol, Config: sqlite.DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	aliceAC := &middleware.AuthContext{User: alice}

	h := New(libRepo, mgr, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doAs := func(method, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), aliceAC))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Fetch ABR master playlist
	recMaster := doAs(http.MethodGet, "/Videos/"+itemID+"/master.m3u8?abr=true&PlaySessionId=ps-abr&VideoCodec=h264&AudioCodec=aac")
	if recMaster.Code != http.StatusOK || !strings.Contains(recMaster.Body.String(), "ps-abr-abr-1080p-8000000") || !strings.Contains(recMaster.Body.String(), "ps-abr-abr-720p-4000000") {
		t.Fatalf("unexpected ABR master response: %d\n%s", recMaster.Code, recMaster.Body.String())
	}

	// 2. Start 1080p rung
	if rec := doAs(http.MethodGet, "/Videos/"+itemID+"/main.m3u8?PlaySessionId=ps-abr-abr-1080p-8000000&VideoCodec=h264&AudioCodec=aac&VideoBitRate=8000000&MaxHeight=1080"); rec.Code != http.StatusOK {
		t.Fatalf("1080p rung expected 200, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Switch to 720p rung under SimultaneousStreamLimit=1 -> must succeed!
	if rec := doAs(http.MethodGet, "/Videos/"+itemID+"/main.m3u8?PlaySessionId=ps-abr-abr-720p-4000000&VideoCodec=h264&AudioCodec=aac&VideoBitRate=4000000&MaxHeight=720"); rec.Code != http.StatusOK {
		t.Fatalf("720p ABR rung switch expected 200 under limit=1, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Separate PlaySessionId must still be rejected with 429
	if rec := doAs(http.MethodGet, "/Videos/"+itemID+"/main.m3u8?PlaySessionId=ps-other&VideoCodec=h264&AudioCodec=aac"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for distinct PlaySessionId under limit=1, got %d", rec.Code)
	}

	// 5. ActiveTranscodingInfo resolves using raw PlaySessionId "ps-abr"
	if info := mgr.ActiveTranscodingInfo("", "ps-abr"); info == nil {
		t.Fatal("expected ActiveTranscodingInfo to find non-admin ABR session by raw PlaySessionId")
	}

	// 6. DELETE /Videos/ActiveEncodings?PlaySessionId=ps-abr stops ALL ABR rungs for alice
	if rec := doAs(http.MethodDelete, "/Videos/ActiveEncodings?PlaySessionId=ps-abr"); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE ActiveEncodings got %d", rec.Code)
	}
	if active := mgr.ActiveSessions(); len(active) != 0 {
		t.Fatalf("expected all ABR rungs stopped, still have %+v", active)
	}
}

func TestLiveStreamOpenTokenHardeningAndParams(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_ls_open.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(tmp)
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	ctx := context.Background()

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(tmp, "open_movie.mkv")
	if err := os.WriteFile(videoPath, []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	msID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Open Film", Container: "mkv", Path: videoPath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := libRepo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: itemID, Name: "Main", Path: videoPath, Container: "mkv", Bitrate: 12_000_000,
		SupportsDirectPlay: true, SupportsDirectStream: true, SupportsTranscoding: true,
	}}); err != nil {
		t.Fatal(err)
	}

	adminPol := sqlite.DefaultUserPolicy(true)
	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: adminPol, Config: sqlite.DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	adminAC := &middleware.AuthContext{User: admin}

	h := New(libRepo, nil, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doOpen := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/LiveStreams/Open", bytes.NewReader([]byte(payload)))
		req = req.WithContext(middleware.WithAuthContext(req.Context(), adminAC))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Unsupported/unknown OpenToken with no ItemId -> 400 (no empty-Path stub)
	recBad := doOpen(`{"OpenToken":"unknown-tuner-token"}`)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported OpenToken without ItemId, got %d body=%s", recBad.Code, recBad.Body.String())
	}

	// 2. OpenToken resolving to real item + wiring MaxStreamingBitrate, AudioStreamIndex, SubtitleStreamIndex, StartTimeTicks
	body := `{"OpenToken":"` + itemID + `","PlaySessionId":"ps-open-1","MaxStreamingBitrate":3000000,"AudioStreamIndex":2,"SubtitleStreamIndex":4,"StartTimeTicks":1200000000}`
	recOK := doOpen(body)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid OpenToken item, got %d body=%s", recOK.Code, recOK.Body.String())
	}
	var out struct {
		LiveStreamId string              `json:"LiveStreamId"`
		MediaSource  dto.MediaSourceInfo `json:"MediaSource"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.MediaSource.Bitrate != 3_000_000 {
		t.Fatalf("expected MediaSource.Bitrate=3000000, got %d", out.MediaSource.Bitrate)
	}
	if out.MediaSource.DefaultAudioStreamIndex == nil || *out.MediaSource.DefaultAudioStreamIndex != 2 {
		t.Fatalf("expected DefaultAudioStreamIndex=2, got %v", out.MediaSource.DefaultAudioStreamIndex)
	}
	if out.MediaSource.DefaultSubtitleStreamIndex == nil || *out.MediaSource.DefaultSubtitleStreamIndex != 4 {
		t.Fatalf("expected DefaultSubtitleStreamIndex=4, got %v", out.MediaSource.DefaultSubtitleStreamIndex)
	}
	for _, want := range []string{"VideoBitrate=3000000", "AudioStreamIndex=2", "SubtitleStreamIndex=4", "StartTimeTicks=1200000000", "PlaySessionId=ps-open-1"} {
		if !strings.Contains(out.MediaSource.TranscodingUrl, want) {
			t.Fatalf("expected TranscodingUrl to contain %q, got %q", want, out.MediaSource.TranscodingUrl)
		}
	}
}
