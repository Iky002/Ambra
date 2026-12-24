package livetv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestLiveTVFailoverLivePlaylistHWAccelBitrateLimitRecordingsFolderAndDVRTimerFlags(t *testing.T) {
	h, mux, st, cfg := setupLiveTVTest(t)
	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)
	mgr := transcode.NewManager(cfg)
	h.SetTranscodeManager(mgr)

	// 1. GET /LiveTv/Recordings/Folders falls back to "livetv-recordings" before creation,
	//    then returns actual Recordings library ID once created.
	recFallback := doJSON(t, mux, http.MethodGet, "/LiveTv/Recordings/Folders", nil)
	if recFallback.Code != http.StatusOK {
		t.Fatalf("folders fallback status=%d", recFallback.Code)
	}
	var fbRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recFallback.Body.Bytes(), &fbRes)
	if len(fbRes.Items) != 1 || fbRes.Items[0].Id != "livetv-recordings" {
		t.Fatalf("expected livetv-recordings fallback, got %+v", fbRes.Items)
	}

	recLib, err := libRepo.CreateLibrary(ctx, "Recordings", "livetv", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	recReal := doJSON(t, mux, http.MethodGet, "/LiveTv/Recordings/Folders", nil)
	var realRes dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recReal.Body.Bytes(), &realRes)
	if len(realRes.Items) != 1 || realRes.Items[0].Id != recLib.ID {
		t.Fatalf("expected real Recordings library ID %q, got %+v", recLib.ID, realRes.Items)
	}

	// 2. computeHLSProxyBase emits relative failover path when resolved channel differs from request Id.
	reqStream := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-primary/Stream", nil)
	reqStream.SetPathValue("Id", "ch-primary")
	if got := computeHLSProxyBase(reqStream, "ch-backup"); got != "../ch-backup/Stream" {
		t.Fatalf("expected ../ch-backup/Stream, got %q", got)
	}
	if got := computeHLSProxyBase(reqStream, "ch-primary"); got != "Stream" {
		t.Fatalf("expected Stream when channel unchanged, got %q", got)
	}

	// 3. M3U import wires ParseM3UWithFailover (merges duplicate empty tvg-id entries by Name+GroupTitle into BackupUrls).
	m3uFailover := "#EXTM3U\n" +
		"#EXTINF:-1 group-title=\"News\",Channel One\nhttps://93.184.216.34/primary.m3u8\n" +
		"#EXTINF:-1 group-title=\"News\",Channel One\nhttps://93.184.216.34/backup.m3u8\n"
	recM3U := doJSON(t, mux, http.MethodPost, "/LiveTv/TunerHosts", map[string]any{
		"Type":               "m3u",
		"M3UContent":         m3uFailover,
		"AllowHWTranscoding": false,
		"TunerCount":         1,
	})
	if recM3U.Code != http.StatusOK {
		t.Fatalf("create m3u tuner: %d %s", recM3U.Code, recM3U.Body.String())
	}
	h.mu.RLock()
	if len(h.state.Channels) != 1 || len(h.state.Channels[0].BackupURLs) != 1 {
		t.Fatalf("expected ParseM3UWithFailover to merge 2 empty-tvg-id entries into 1 channel with 1 BackupURL, got %+v", h.state.Channels)
	}
	importedCh := h.state.Channels[0]
	h.mu.RUnlock()

	// 4. buildChannelTranscodeParams sets IsLive=true, DisableHWAccel=!tuner.AllowHWTranscoding,
	//    honors AudioOnly=1, honors LocalNetworkSubnets, and clamps RemoteClientBitrateLimit.
	cfg.LocalNetworkSubnets = []string{"203.0.113.0/24"}
	cfg.RemoteClientBitrateLimit = 2_000_000

	audioOnlyUserPol := sqlite.DefaultUserPolicy(false)
	audioOnlyUserPol.EnableLiveTvAccess = true
	audioOnlyUserPol.EnableMediaPlayback = true
	audioOnlyUserPol.EnableRemoteAccess = true
	audioOnlyUserPol.EnableAudioPlaybackTranscoding = true
	audioOnlyUserPol.EnableVideoPlaybackTranscoding = false
	audioOnlyUserPol.RemoteClientBitrateLimit = 1_500_000
	audioOnlyUser := &sqlite.UserRecord{ID: guid.New(), Name: "audlive", Policy: audioOnlyUserPol}
	if err := userRepo.CreateUser(ctx, audioOnlyUser); err != nil {
		t.Fatal(err)
	}

	reqSubnet := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+importedCh.Id+"/hls/master.m3u8?transcode=true&PlaySessionId=ps-sub&VideoBitrate=4000000", nil)
	reqSubnet.RemoteAddr = "203.0.113.10:5555"
	pSubnet, _ := h.buildChannelTranscodeParams(reqSubnet, &importedCh)
	if !pSubnet.IsLive || !pSubnet.DisableHWAccel || pSubnet.VideoBitrate != 4_000_000 {
		t.Fatalf("unexpected subnet transcode params: IsLive=%v DisableHWAccel=%v VideoBitrate=%d", pSubnet.IsLive, pSubnet.DisableHWAccel, pSubnet.VideoBitrate)
	}

	reqRemote := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+importedCh.Id+"/hls/master.m3u8?transcode=true&PlaySessionId=ps-rem&VideoBitrate=4000000&AudioBitrate=192000", nil)
	reqRemote.RemoteAddr = "198.51.100.22:5555"
	reqRemote = reqRemote.WithContext(middleware.WithAuthContext(reqRemote.Context(), &middleware.AuthContext{User: audioOnlyUser}))
	pRemote, _ := h.buildChannelTranscodeParams(reqRemote, &importedCh)
	if pRemote.VideoBitrate+pRemote.AudioBitrate > 1_500_000 {
		t.Fatalf("expected RemoteClientBitrateLimit <= 1500000 enforced, got video=%d audio=%d", pRemote.VideoBitrate, pRemote.AudioBitrate)
	}

	// AudioOnly=1 succeeds for user with EnableAudioPlaybackTranscoding=true & EnableVideoPlaybackTranscoding=false,
	// and live media playlist omits VOD and ENDLIST.
	reqAudioOnly := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+importedCh.Id+"/hls/main.m3u8?transcode=true&AudioOnly=1&PlaySessionId=ps-aud", nil)
	reqAudioOnly.RemoteAddr = "127.0.0.1:5555"
	reqAudioOnly = reqAudioOnly.WithContext(middleware.WithAuthContext(reqAudioOnly.Context(), &middleware.AuthContext{User: audioOnlyUser}))
	recAudioMedia := httptest.NewRecorder()
	mux.ServeHTTP(recAudioMedia, reqAudioOnly)
	if recAudioMedia.Code != http.StatusOK {
		t.Fatalf("expected 200 for AudioOnly=1 live HLS media playlist, got %d: %s", recAudioMedia.Code, recAudioMedia.Body.String())
	}
	if strings.Contains(recAudioMedia.Body.String(), "#EXT-X-ENDLIST") || strings.Contains(recAudioMedia.Body.String(), "#EXT-X-PLAYLIST-TYPE:VOD") {
		t.Fatalf("expected live playlist without VOD/ENDLIST:\n%s", recAudioMedia.Body.String())
	}

	// 5. SeriesTimerInfo.RecordAnyTime=false filters programs outside anchor time-of-day window.
	now := time.Now().UTC().Truncate(time.Minute)
	anchorStart := now.Add(2 * time.Hour)
	offSlotStart := anchorStart.Add(6 * time.Hour)
	h.mu.Lock()
	h.state.Programs = []ProgramInfo{
		{Id: "p-anchor", ChannelId: importedCh.Id, Name: "Nightly Show", StartDate: anchorStart, EndDate: anchorStart.Add(time.Hour)},
		{Id: "p-nextday", ChannelId: importedCh.Id, Name: "Nightly Show", StartDate: anchorStart.Add(24 * time.Hour), EndDate: anchorStart.Add(25 * time.Hour)},
		{Id: "p-rerun", ChannelId: importedCh.Id, Name: "Nightly Show", StartDate: offSlotStart, EndDate: offSlotStart.Add(time.Hour)},
	}
	h.state.Timers = nil
	h.scheduleTimersForSeriesLocked(SeriesTimerInfo{
		Id:            "st-slot",
		Name:          "Nightly Show",
		ChannelId:     importedCh.Id,
		ProgramId:     "p-anchor",
		RecordAnyTime: false,
	})
	slotCount := len(h.state.Timers)
	h.mu.Unlock()
	if slotCount != 2 {
		t.Fatalf("expected RecordAnyTime=false to schedule only the 2 matching time-slot programs (skipping +6h rerun), got %d", slotCount)
	}

	// 6. DueRecordingJobs trims optional pre-padding on back-to-back conflict when IsPrePaddingRequired=false,
	//    and keeps pre-padding when IsPrePaddingRequired=true.
	h.mu.Lock()
	h.state.Timers = []TimerInfo{
		{
			Id:                    "t-prev",
			ChannelId:             importedCh.Id,
			Name:                  "Prev Show",
			StartDate:             now.Add(-30 * time.Minute),
			EndDate:               now.Add(1 * time.Minute),
			Status:                "InProgress",
			PostPaddingSeconds:    0,
			IsPostPaddingRequired: false,
		},
		{
			Id:                   "t-opt-pre",
			ChannelId:            importedCh.Id,
			Name:                 "Next Show Optional Pre",
			StartDate:            now.Add(1 * time.Minute),
			EndDate:              now.Add(30 * time.Minute),
			Status:               "New",
			PrePaddingSeconds:    300,
			IsPrePaddingRequired: false,
		},
		{
			Id:                   "t-req-pre",
			ChannelId:            importedCh.Id,
			Name:                 "Next Show Required Pre",
			StartDate:            now.Add(1 * time.Minute),
			EndDate:              now.Add(30 * time.Minute),
			Status:               "New",
			PrePaddingSeconds:    300,
			IsPrePaddingRequired: true,
		},
	}
	// Make tuner count 2 so both can acquire if eligible.
	h.state.TunerHosts[0].TunerCount = 2
	h.mu.Unlock()

	dueJobs, err := h.DueRecordingJobs(ctx)
	if err != nil {
		t.Fatalf("DueRecordingJobs: %v", err)
	}
	if len(dueJobs) != 1 || dueJobs[0].TimerID != "t-req-pre" {
		t.Fatalf("expected only t-req-pre (IsPrePaddingRequired=true) due during overlapping pre-padding, got %+v", dueJobs)
	}
}

func TestTunerHostAllowHWTranscodingDefaultAndExplicit(t *testing.T) {
	h, mux, _, _ := setupLiveTVTest(t)

	boolPtr := func(v bool) *bool { return &v }

	// Direct helper checks: nil -> enabled, true -> enabled, false -> disabled.
	if !(TunerHostInfo{}).AllowHWTranscodingEnabled() {
		t.Fatal("expected nil AllowHWTranscoding to default to enabled")
	}
	if !(TunerHostInfo{AllowHWTranscoding: boolPtr(true)}).AllowHWTranscodingEnabled() {
		t.Fatal("expected explicit true AllowHWTranscoding to be enabled")
	}
	if (TunerHostInfo{AllowHWTranscoding: boolPtr(false)}).AllowHWTranscodingEnabled() {
		t.Fatal("expected explicit false AllowHWTranscoding to be disabled")
	}

	// JSON POST omitting AllowHWTranscoding (UI-created / legacy tuner) keeps HW transcoding enabled.
	m3u := "#EXTM3U\n#EXTINF:-1,Default HW Channel\nhttps://93.184.216.34/default.m3u8\n"
	recOmitted := doJSON(t, mux, http.MethodPost, "/LiveTv/TunerHosts", map[string]any{
		"Type":       "m3u",
		"M3UContent": m3u,
	})
	if recOmitted.Code != http.StatusOK {
		t.Fatalf("create omitted-hw tuner: %d %s", recOmitted.Code, recOmitted.Body.String())
	}
	var omittedHost TunerHostInfo
	if err := json.Unmarshal(recOmitted.Body.Bytes(), &omittedHost); err != nil {
		t.Fatal(err)
	}
	if omittedHost.AllowHWTranscoding != nil {
		t.Fatalf("expected nil AllowHWTranscoding when omitted, got %v", *omittedHost.AllowHWTranscoding)
	}
	if !omittedHost.AllowHWTranscodingEnabled() {
		t.Fatal("expected omitted AllowHWTranscodingEnabled() == true")
	}
	if h.tunerDisablesHWTranscoding(omittedHost.Id) {
		t.Fatal("expected tunerDisablesHWTranscoding == false for nil AllowHWTranscoding")
	}

	// Explicit false disables HW transcoding; explicit true keeps it enabled.
	recFalse := doJSON(t, mux, http.MethodPost, "/LiveTv/TunerHosts", map[string]any{
		"Type":               "m3u",
		"M3UContent":         m3u,
		"AllowHWTranscoding": false,
	})
	if recFalse.Code != http.StatusOK {
		t.Fatalf("create false-hw tuner: %d %s", recFalse.Code, recFalse.Body.String())
	}
	var falseHost TunerHostInfo
	_ = json.Unmarshal(recFalse.Body.Bytes(), &falseHost)
	if !h.tunerDisablesHWTranscoding(falseHost.Id) {
		t.Fatal("expected tunerDisablesHWTranscoding == true for explicit false")
	}

	recTrue := doJSON(t, mux, http.MethodPost, "/LiveTv/TunerHosts", map[string]any{
		"Type":               "m3u",
		"M3UContent":         m3u,
		"AllowHWTranscoding": true,
	})
	if recTrue.Code != http.StatusOK {
		t.Fatalf("create true-hw tuner: %d %s", recTrue.Code, recTrue.Body.String())
	}
	var trueHost TunerHostInfo
	_ = json.Unmarshal(recTrue.Body.Bytes(), &trueHost)
	if h.tunerDisablesHWTranscoding(trueHost.Id) {
		t.Fatal("expected tunerDisablesHWTranscoding == false for explicit true")
	}
}

