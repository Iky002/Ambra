package compatext

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/api/handlers/livetv"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAuditWave1_CompatExtHardeningAndRBAC(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	libDir := filepath.Join(tmp, "library")
	outsideDir := filepath.Join(tmp, "outside")
	recDir := filepath.Join(dataDir, "recordings")
	for _, d := range []string{dataDir, libDir, outsideDir, recDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default(dataDir)
	cfg.FFmpegPath = "/secret/internal/ffmpeg-binary-path"
	cfg.RemoteClientBitrateLimit = 1_200_000

	store, err := sqlite.Open(filepath.Join(dataDir, "ce_wave1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	dvrMgr, _ := authSvc.CreateUser(ctx, "dvrmgr", "dvrmgr123", false)
	noPlay, _ := authSvc.CreateUser(ctx, "noplay", "noplay123", false)
	noTC, _ := authSvc.CreateUser(ctx, "notc", "notc123", false)
	viewer, _ := authSvc.CreateUser(ctx, "viewer", "viewer123", false)

	dvrPol := dvrMgr.Policy
	dvrPol.EnableLiveTvManagement = true
	dvrPol.EnableContentDownloading = true
	dvrPol.EnableVideoPlaybackTranscoding = true
	dvrPol.EnableAudioPlaybackTranscoding = true
	_ = userRepo.UpdateUserPolicy(ctx, dvrMgr.ID, dvrPol)

	npPol := noPlay.Policy
	npPol.EnableMediaPlayback = false
	_ = userRepo.UpdateUserPolicy(ctx, noPlay.ID, npPol)

	ntcPol := noTC.Policy
	ntcPol.EnableVideoPlaybackTranscoding = false
	ntcPol.EnablePlaybackRemuxing = true
	_ = userRepo.UpdateUserPolicy(ctx, noTC.ID, ntcPol)

	vPol := viewer.Policy
	vPol.EnableAllFolders = true
	vPol.EnableLiveTvAccess = false
	vPol.EnableContentDownloading = true
	vPol.EnableVideoPlaybackTranscoding = true
	vPol.EnableAudioPlaybackTranscoding = true
	vPol.BlockUnratedItems = []string{"Series"}
	_ = userRepo.UpdateUserPolicy(ctx, viewer.ID, vPol)

	dvrMgrLogin, _ := authSvc.AuthenticateByName(ctx, "dvrmgr", "dvrmgr123", "", auth.ClientInfo{DeviceID: "d-mgr"})
	noPlayLogin, _ := authSvc.AuthenticateByName(ctx, "noplay", "noplay123", "", auth.ClientInfo{DeviceID: "d-np"})
	noTCLogin, _ := authSvc.AuthenticateByName(ctx, "notc", "notc123", "", auth.ClientInfo{DeviceID: "d-ntc"})

	moviesLib, _ := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	dvrLib, _ := libRepo.CreateLibrary(ctx, "Recordings", "livetv", []string{recDir})

	recFile := filepath.Join(recDir, "show.ts")
	_ = os.WriteFile(recFile, []byte("REC-TS"), 0o644)

	outsideMKV := filepath.Join(outsideDir, "secret.mkv")
	_ = os.WriteFile(outsideMKV, []byte("OUTSIDE-MKV"), 0o644)
	symlinkInLib := filepath.Join(libDir, "escaped_link.mkv")
	_ = os.Symlink(outsideMKV, symlinkInLib)

	escapedItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: moviesLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Escaped", OfficialRating: "G", Path: symlinkInLib,
	}
	_ = libRepo.UpsertItem(ctx, escapedItem)
	_ = libRepo.ReplaceMediaSourcesAndStreams(ctx, escapedItem.ID, []sqlite.MediaSourceRecord{{
		ID: escapedItem.ID, ItemID: escapedItem.ID, Name: "Escaped", Path: symlinkInLib,
		Streams: []sqlite.MediaStreamRecord{{
			StreamIndex: 2, StreamType: "Subtitle", Codec: "subrip", Language: "eng", IsExternal: false,
		}},
	}})

	dvrLibItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: dvrLib.ID, ParentID: dvrLib.ID,
		Type: "Video", MediaType: "Video", Name: "DVR Lib Item", OfficialRating: "G", Path: recFile,
	}
	unratedSeries := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: moviesLib.ID,
		Type: "Series", Name: "Unrated Series", OfficialRating: "", IsFolder: true,
	}
	unratedEp := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: moviesLib.ID, ParentID: unratedSeries.ID, SeriesID: unratedSeries.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 1", OfficialRating: "", Path: recFile,
	}
	for _, it := range []*sqlite.ItemRecord{dvrLibItem, unratedSeries, unratedEp} {
		_ = libRepo.UpsertItem(ctx, it)
	}

	lt := livetv.New(store, cfg)
	lt.SetUserRepo(userRepo)
	addedRec := lt.AddRecording(ctx, livetv.RecordingInfo{Id: "rec-hls-1", Name: "Rec HLS", Path: recFile})

	tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer tcMgr.Close()

	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)
	h.SetLiveTV(lt)
	h.SetTranscodeManager(tcMgr)

	_ = h.writeConfigJSON(ctx, syncConfigKey, sharedSyncState{
		Jobs:     []sharedSyncJob{{Id: "job-esc", UserId: dvrMgr.ID, TargetId: "dev-1"}},
		JobItems: []sharedSyncJobItem{{Id: "ji-esc", JobId: "job-esc", ItemId: escapedItem.ID, Status: "ReadyToTransfer"}},
	})

	authMW := middleware.NewAuth(authSvc, nil)
	router := h.BuildRouter(AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
	})

	call := func(token, remoteAddr, method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("X-Emby-Token", token)
		if remoteAddr != "" {
			req.RemoteAddr = remoteAddr
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. H-03: EnableMediaPlayback=false -> 403 on LiveRecordings stream & HLS!
	if code := call(noPlayLogin.AccessToken, "", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/stream", "").Code; code != http.StatusForbidden {
		t.Fatalf("H-03: expected 403 on LiveRecording stream when EnableMediaPlayback=false, got %d", code)
	}
	if code := call(noPlayLogin.AccessToken, "", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8", "").Code; code != http.StatusForbidden {
		t.Fatalf("H-03: expected 403 on LiveRecording HLS when EnableMediaPlayback=false, got %d", code)
	}

	// 2. H-04 & H-05: canAccessItemID blocks livetv library items and Episode of unrated Series!
	reqViewer := httptest.NewRequest(http.MethodGet, "/", nil)
	reqViewer = reqViewer.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: viewer}))
	if h.canAccessItemID(reqViewer, dvrLibItem.ID) {
		t.Fatal("H-04: expected viewer with EnableLiveTvAccess=false to be denied livetv library item")
	}
	if h.canAccessItemID(reqViewer, unratedEp.ID) {
		t.Fatal("H-05: expected viewer with BlockUnratedItems=[Series] to be denied Episode of unrated Series")
	}

	// 3. H-07: LiveRecording dynamic HLS HEAD early-return, transcode/remux policy, remote bitrate clamp, and sanitized 502!
	for _, ep := range []string{"master.m3u8", "live.m3u8", "init.mp4", "0.ts"} {
		rec := call(dvrMgrLogin.AccessToken, "", http.MethodHead, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/"+ep, "")
		if rec.Code != http.StatusOK || tcMgr.ActiveSessionCount() != 0 {
			t.Fatalf("H-07: HEAD %s expected 200 with 0 sessions, got code=%d sessions=%d", ep, rec.Code, tcMgr.ActiveSessionCount())
		}
	}
	// Transcoding disabled user gets 403 on h264 transcode, 403 on implicit aac audio transcode,
	// 200 on local LAN VideoCodec=copy&AudioCodec=copy (since EnablePlaybackRemuxing=true),
	// and 403 on remote WAN VideoCodec=copy&AudioCodec=copy when RemoteClientBitrateLimit requires transcoding!
	if code := call(noTCLogin.AccessToken, "127.0.0.1:51234", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8?VideoCodec=h264&AudioCodec=copy", "").Code; code != http.StatusForbidden {
		t.Fatalf("H-07: expected 403 when EnableVideoPlaybackTranscoding=false, got %d", code)
	}
	if code := call(noTCLogin.AccessToken, "127.0.0.1:51234", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8?VideoCodec=copy&AudioCodec=aac", "").Code; code != http.StatusForbidden {
		t.Fatalf("expected 403 when EnableAudioPlaybackTranscoding=false and AudioCodec=aac, got %d", code)
	}
	if code := call(noTCLogin.AccessToken, "127.0.0.1:51234", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8?VideoCodec=copy&AudioCodec=copy", "").Code; code != http.StatusOK {
		t.Fatalf("H-07: expected 200 on LAN when VideoCodec=copy&AudioCodec=copy and EnablePlaybackRemuxing=true, got %d", code)
	}
	if code := call(noTCLogin.AccessToken, "8.8.8.8:51234", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8?VideoCodec=copy&AudioCodec=copy", "").Code; code != http.StatusForbidden {
		t.Fatalf("M-02: expected 403 on WAN when VideoCodec=copy exceeds/unknown under RemoteClientBitrateLimit and transcoding is disabled, got %d", code)
	}
	// EnablePlaybackRemuxing=false must block VideoCodec=copy directly even if EnableVideoPlaybackTranscoding=true.
	noRemuxUser, _ := authSvc.CreateUser(ctx, "noremux", "noremux123", false)
	noRemuxPol := noRemuxUser.Policy
	noRemuxPol.EnableVideoPlaybackTranscoding = true
	noRemuxPol.EnableAudioPlaybackTranscoding = true
	noRemuxPol.EnablePlaybackRemuxing = false
	_ = userRepo.UpdateUserPolicy(ctx, noRemuxUser.ID, noRemuxPol)
	noRemuxLogin, _ := authSvc.AuthenticateByName(ctx, "noremux", "noremux123", "", auth.ClientInfo{DeviceID: "d-nr"})
	if code := call(noRemuxLogin.AccessToken, "127.0.0.1:51234", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8?VideoCodec=copy&AudioCodec=copy", "").Code; code != http.StatusForbidden {
		t.Fatalf("expected 403 when EnablePlaybackRemuxing=false and VideoCodec=copy even with EnableVideoPlaybackTranscoding=true, got %d", code)
	}
	// Remote non-LAN IP clamps master.m3u8 BANDWIDTH to RemoteClientBitrateLimit (1,200,000) and never overflows on huge VideoBitrate!
	remoteMaster := call(dvrMgrLogin.AccessToken, "8.8.8.8:51234", http.MethodGet,
		"/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/master.m3u8?VideoBitrate=2000000000&AudioBitrate=192000", "")
	if remoteMaster.Code != http.StatusOK || !strings.Contains(remoteMaster.Body.String(), "BANDWIDTH=1200000") {
		t.Fatalf("H-07: expected remote master playlist BANDWIDTH clamped to 1200000, got %d:\n%s", remoteMaster.Code, remoteMaster.Body.String())
	}
	// Failing FFmpeg returns sanitized 502 without leaking internal binary path!
	seg502 := call(dvrMgrLogin.AccessToken, "", http.MethodGet, "/LiveTv/LiveRecordings/"+addedRec.Id+"/hls/0.ts?PlaySessionId=fail-ps", "")
	if seg502.Code != http.StatusBadGateway || strings.Contains(seg502.Body.String(), "ffmpeg-binary-path") {
		t.Fatalf("H-07: expected sanitized 502 without internal path leak, got %d: %s", seg502.Code, seg502.Body.String())
	}

	// 4. M-10: Embedded subtitle extraction in AdditionalFiles rejects symlink escaping outside registered libraries!
	var probeMarker atomic.Int32
	fakeExtractFFmpeg := filepath.Join(tmp, "spy-ffmpeg.sh")
	markerFile := filepath.Join(tmp, "ffmpeg_ran_marker")
	_ = os.WriteFile(fakeExtractFFmpeg, []byte("#!/bin/sh\ntouch "+markerFile+"\nexit 1\n"), 0o755)
	cfg.FFmpegPath = fakeExtractFFmpeg
	_ = probeMarker

	addRec := call(dvrMgrLogin.AccessToken, "", http.MethodGet, "/Sync/JobItems/ji-esc/AdditionalFiles?Name=sub.srt&StreamIndex=2", "")
	if addRec.Code != http.StatusOK || addRec.Body.Len() != 0 {
		t.Fatalf("M-10: expected empty fallback response for escaped symlink mediaPath, got %d %q", addRec.Code, addRec.Body.String())
	}
	if _, mErr := os.Stat(markerFile); !os.IsNotExist(mErr) {
		t.Fatal("M-10: FFmpeg was invoked on symlink-escaped file outside registered library roots!")
	}

	// 5. 3.1-8: SetNotificationTester dispatches real test notification and propagates errors as 502;
	// non-admin empty-body global test is rejected with 403!
	var notifCalls atomic.Int32
	var gotTargetID string
	h.SetNotificationTester(func(ctx context.Context, title, desc string) error {
		notifCalls.Add(1)
		gotTargetID = NotificationTestTargetIDFromContext(ctx)
		if title == "" || desc == "" {
			return errors.New("empty payload")
		}
		return nil
	})
	if code := call(dvrMgrLogin.AccessToken, "", http.MethodPost, "/Notifications/Services/Test", `{}`).Code; code != http.StatusForbidden || notifCalls.Load() != 0 {
		t.Fatalf("expected 403 and 0 calls for non-admin global notification test, got code=%d calls=%d", code, notifCalls.Load())
	}
	if rec := call(dvrMgrLogin.AccessToken, "", http.MethodPost, "/Notifications/Services/Configured", `{"Id":"svc-dvrmgr","Name":"My Hook","Enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("failed to configure own notification service: %d %s", rec.Code, rec.Body.String())
	}
	if code := call(dvrMgrLogin.AccessToken, "", http.MethodPost, "/Notifications/Services/Test", `{"Id":"svc-dvrmgr"}`).Code; code != http.StatusNoContent || notifCalls.Load() != 1 || gotTargetID != "svc-dvrmgr" {
		t.Fatalf("3.1-8: expected 204, 1 invocation, targetID=svc-dvrmgr, got code=%d calls=%d targetID=%q", code, notifCalls.Load(), gotTargetID)
	}
	h.SetNotificationTester(func(_ context.Context, _, _ string) error {
		return errors.New("webhook unreachable")
	})
	if code := call(dvrMgrLogin.AccessToken, "", http.MethodPost, "/Notifications/Services/Test", `{"Id":"svc-dvrmgr"}`).Code; code != http.StatusBadGateway {
		t.Fatalf("3.1-8: expected 502 when notification tester fails, got %d", code)
	}

	// 6. 3.2-5: EnableLiveTvManagement non-admin user can access ChannelMappingOptions & ChannelMappings; regular viewer cannot!
	if code := call(dvrMgrLogin.AccessToken, "", http.MethodGet, "/LiveTv/ChannelMappingOptions?ProviderId=p1", "").Code; code != http.StatusOK {
		t.Fatalf("3.2-5: expected 200 on ChannelMappingOptions for EnableLiveTvManagement user, got %d", code)
	}
	if code := call(dvrMgrLogin.AccessToken, "", http.MethodPost, "/LiveTv/ChannelMappings",
		`{"ProviderId":"p1","TunerChannelId":"ch1","ProviderChannelId":"epg1"}`).Code; code != http.StatusOK {
		t.Fatalf("3.2-5: expected 200 on ChannelMappings for EnableLiveTvManagement user, got %d", code)
	}
	if code := call(noTCLogin.AccessToken, "", http.MethodGet, "/LiveTv/ChannelMappingOptions?ProviderId=p1", "").Code; code != http.StatusForbidden {
		t.Fatalf("3.2-5: expected 403 on ChannelMappingOptions for user without EnableLiveTvManagement, got %d", code)
	}
}

func TestOfflineActionsCascadePolicyAndChannelMappingBounds(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dataDir)
	store, err := sqlite.Open(filepath.Join(dataDir, "ce_bounds.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)

	admin, _ := authSvc.CreateUser(ctx, "adm_ce", "admpw123", true)
	kid, _ := authSvc.CreateUser(ctx, "kid_ce", "kidpw123", false)

	libAllowed, _ := libRepo.CreateLibrary(ctx, "Allowed", "movies", []string{filepath.Join(tmp, "a")})
	libSecret, _ := libRepo.CreateLibrary(ctx, "Secret", "movies", []string{filepath.Join(tmp, "b")})

	maxPG := 5
	kidPol := kid.Policy
	kidPol.EnableAllFolders = false
	kidPol.EnabledFolders = []string{libAllowed.ID}
	kidPol.MaxParentalRating = &maxPG
	_ = userRepo.UpdateUserPolicy(ctx, kid.ID, kidPol)

	movG := &sqlite.ItemRecord{ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID, Type: "Movie", Name: "G Mov", OfficialRating: "G"}
	movR := &sqlite.ItemRecord{ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID, Type: "Movie", Name: "R Mov", OfficialRating: "R"}
	movSecret := &sqlite.ItemRecord{ID: guid.New(), LibraryID: libSecret.ID, ParentID: libSecret.ID, Type: "Movie", Name: "Sec Mov", OfficialRating: "G"}
	for _, m := range []*sqlite.ItemRecord{movG, movR, movSecret} {
		_ = libRepo.UpsertItem(ctx, m)
	}
	box, _ := libRepo.CreateCollection(ctx, "Kid Mixed Box", "", []string{movG.ID, movR.ID, movSecret.ID})
	box.OfficialRating = "G"
	_ = libRepo.UpsertItem(ctx, box)

	var guideRefreshHits atomic.Int32
	epgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		guideRefreshHits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><tv><channel id="epg-1"><display-name>One</display-name></channel></tv>`))
	}))
	defer epgSrv.Close()

	_, err = store.Writer.ExecContext(ctx, `
		INSERT INTO server_config (key, value_json, updated_at)
		VALUES ('livetv:state', ?, 1)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`,
		`{"listing_providers":[{"Id":"prov-1","Type":"xmltv","Path":"`+epgSrv.URL+`/epg.xml","AllowPrivateNetwork":true,"NetworkPolicySet":true}]}`,
	)
	if err != nil {
		t.Fatal(err)
	}
	ltReload := livetv.New(store, cfg)
	defer ltReload.Close()
	ltReload.SetUserRepo(userRepo)
	ltReload.SetHTTPClient(epgSrv.Client())

	h := New(store, cfg)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)
	h.SetLiveTV(ltReload)

	authMW := middleware.NewAuth(authSvc, nil)
	router := h.BuildRouter(AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
	})

	admLogin, _ := authSvc.AuthenticateByName(ctx, "adm_ce", "admpw123", "", auth.ClientInfo{DeviceID: "d1"})
	kidLogin, _ := authSvc.AuthenticateByName(ctx, "kid_ce", "kidpw123", "", auth.ClientInfo{DeviceID: "d2"})

	postJSON := func(tok, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("X-Emby-Token", tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	_ = admin

	// 1. [H-06] OfflineActions Played/Unplayed on BoxSet enforces kid's policy (movR and movSecret untouched)!
	if rec := postJSON(kidLogin.AccessToken, "/Sync/OfflineActions", `[{"ItemId":"`+box.ID+`","Type":"Played"}]`); rec.Code != http.StatusNoContent {
		t.Fatalf("OfflineActions Played got %d: %s", rec.Code, rec.Body.String())
	}
	udG, _ := libRepo.GetUserItemData(ctx, kid.ID, movG.ID)
	udR, _ := libRepo.GetUserItemData(ctx, kid.ID, movR.ID)
	udSec, _ := libRepo.GetUserItemData(ctx, kid.ID, movSecret.ID)
	if !udG.Played || udR.Played || udSec.Played {
		t.Fatalf("expected only movG played via OfflineActions, got G=%v R=%v Sec=%v", udG.Played, udR.Played, udSec.Played)
	}
	_, _ = libRepo.MarkPlayed(ctx, kid.ID, movR.ID)
	_, _ = libRepo.MarkPlayed(ctx, kid.ID, movSecret.ID)
	if rec := postJSON(admLogin.AccessToken, "/Sync/OfflineActions", `[{"ItemId":"`+box.ID+`","UserId":"`+kid.ID+`","Type":"Unplayed"}]`); rec.Code != http.StatusNoContent {
		t.Fatalf("OfflineActions admin-for-kid Unplayed got %d", rec.Code)
	}
	udG, _ = libRepo.GetUserItemData(ctx, kid.ID, movG.ID)
	udR, _ = libRepo.GetUserItemData(ctx, kid.ID, movR.ID)
	udSec, _ = libRepo.GetUserItemData(ctx, kid.ID, movSecret.ID)
	if udG.Played || !udR.Played || !udSec.Played {
		t.Fatalf("expected movG unplayed and movR/movSecret still played, got G=%v R=%v Sec=%v", udG.Played, udR.Played, udSec.Played)
	}

	// 2. [L-03] handleSetChannelMapping bounds & unchanged-mapping guide refresh suppression!
	// Empty ProviderId -> 400
	if rec := postJSON(admLogin.AccessToken, "/LiveTv/ChannelMappings", `{"TunerChannelId":"ch-1","ProviderChannelId":"epg-1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty ProviderId, got %d", rec.Code)
	}
	// >256 runes -> 400
	tooLong := strings.Repeat("x", 257)
	for _, payload := range []string{
		`{"ProviderId":"` + tooLong + `","TunerChannelId":"ch-1","ProviderChannelId":"epg-1"}`,
		`{"ProviderId":"prov-1","TunerChannelId":"` + tooLong + `","ProviderChannelId":"epg-1"}`,
		`{"ProviderId":"prov-1","TunerChannelId":"ch-1","ProviderChannelId":"` + tooLong + `"}`,
	} {
		if rec := postJSON(admLogin.AccessToken, "/LiveTv/ChannelMappings", payload); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for >256 rune field, got %d", rec.Code)
		}
	}

	// First valid mapping triggers RefreshAllGuides (hits == 1); identical repeat does NOT trigger RefreshAllGuides (hits remains 1)!
	guideRefreshHits.Store(0)
	if rec := postJSON(admLogin.AccessToken, "/LiveTv/ChannelMappings", `{"ProviderId":"prov-1","TunerChannelId":"ch-1","ProviderChannelId":"epg-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 setting initial mapping, got %d", rec.Code)
	}
	if got := guideRefreshHits.Load(); got != 1 {
		t.Fatalf("expected 1 RefreshAllGuides hit on changed mapping, got %d", got)
	}
	if rec := postJSON(admLogin.AccessToken, "/LiveTv/ChannelMappings", `{"ProviderId":"prov-1","TunerChannelId":"ch-1","ProviderChannelId":"epg-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on idempotent mapping, got %d", rec.Code)
	}
	if got := guideRefreshHits.Load(); got != 1 {
		t.Fatalf("expected RefreshAllGuides skipped on unchanged mapping (want 1, got %d)", got)
	}

	// Provider cap (64) and per-provider mapping cap (10000) -> 400!
	h.mu.Lock()
	for i := 0; i < 64; i++ {
		pid := "p-cap-" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		h.state.ChannelMappings[pid] = []ChannelMapping{{Name: "c1", Value: "e1"}}
	}
	bigList := make([]ChannelMapping, 10000)
	for i := range bigList {
		bigList[i] = ChannelMapping{Name: "c-" + guid.New()[:8], Value: "e"}
	}
	h.state.ChannelMappings["prov-1"] = bigList
	h.mu.Unlock()

	if rec := postJSON(admLogin.AccessToken, "/LiveTv/ChannelMappings", `{"ProviderId":"new-prov-65","TunerChannelId":"ch-1","ProviderChannelId":"epg-1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when >64 distinct ProviderId keys, got %d", rec.Code)
	}
	if rec := postJSON(admLogin.AccessToken, "/LiveTv/ChannelMappings", `{"ProviderId":"prov-1","TunerChannelId":"ch-10001","ProviderChannelId":"epg-1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when >10000 mappings for a provider, got %d", rec.Code)
	}

	// 3. [M-01] GET /LiveTv/ChannelMappingOptions without ProviderId returns first listing provider's ProviderId!
	reqOpt := httptest.NewRequest(http.MethodGet, "/LiveTv/ChannelMappingOptions", nil)
	reqOpt.Header.Set("X-Emby-Token", admLogin.AccessToken)
	recOpt := httptest.NewRecorder()
	router.ServeHTTP(recOpt, reqOpt)
	if recOpt.Code != http.StatusOK || !strings.Contains(recOpt.Body.String(), `"ProviderId":"prov-1"`) {
		t.Fatalf("expected ChannelMappingOptions to default ProviderId to prov-1, got %d %s", recOpt.Code, recOpt.Body.String())
	}
}

func TestLiveRecordingCodecsTokenHeadersAndHeadForbidden(t *testing.T) {
	// Codec sanitizers
	for _, tc := range []struct{ in, want string }{
		{"", "h264"}, {"avc", "h264"}, {"hevc", "hevc"}, {"h265", "hevc"},
		{"av1", "av1"}, {"vp9", "vp9"}, {"copy", "copy"}, {"mpeg2video", "h264"},
	} {
		if got := sanitizeLiveRecVideoCodec(tc.in); got != tc.want {
			t.Fatalf("sanitizeLiveRecVideoCodec(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct{ in, want string }{
		{"", "aac"}, {"aac", "aac"}, {"mp3", "mp3"}, {"opus", "opus"},
		{"flac", "flac"}, {"ac3", "ac3"}, {"eac3", "eac3"}, {"vorbis", "vorbis"},
		{"copy", "copy"}, {"pcm_s16le", "aac"},
	} {
		if got := sanitizeLiveRecAudioCodec(tc.in); got != tc.want {
			t.Fatalf("sanitizeLiveRecAudioCodec(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Token extraction across query, AuthContext, X-MediaBrowser-Token, Bearer, and X-Emby-Authorization
	r1 := httptest.NewRequest(http.MethodGet, "/?api_key=qtok", nil)
	if got := resolveLiveRecordingRequestToken(r1, r1.URL.Query()); got != "qtok" {
		t.Fatalf("expected qtok, got %q", got)
	}
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	r2 = r2.WithContext(middleware.WithAuthContext(r2.Context(), &middleware.AuthContext{Token: "ctx-tok"}))
	if got := resolveLiveRecordingRequestToken(r2, r2.URL.Query()); got != "ctx-tok" {
		t.Fatalf("expected ctx-tok, got %q", got)
	}
	r3 := httptest.NewRequest(http.MethodGet, "/", nil)
	r3.Header.Set("X-MediaBrowser-Token", "mb-tok")
	if got := resolveLiveRecordingRequestToken(r3, r3.URL.Query()); got != "mb-tok" {
		t.Fatalf("expected mb-tok, got %q", got)
	}
	r4 := httptest.NewRequest(http.MethodGet, "/", nil)
	r4.Header.Set("Authorization", "Bearer bear-tok")
	if got := resolveLiveRecordingRequestToken(r4, r4.URL.Query()); got != "bear-tok" {
		t.Fatalf("expected bear-tok, got %q", got)
	}
	r5 := httptest.NewRequest(http.MethodGet, "/", nil)
	r5.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Web", Token="emby-hdr-tok"`)
	if got := resolveLiveRecordingRequestToken(r5, r5.URL.Query()); got != "emby-hdr-tok" {
		t.Fatalf("expected emby-hdr-tok, got %q", got)
	}
	r6 := httptest.NewRequest(http.MethodGet, "/", nil)
	if got := resolveLiveRecordingRequestToken(r6, r6.URL.Query()); got != "" {
		t.Fatalf("expected empty token, got %q", got)
	}

	// HEAD branch of writeCompatExtForbidden writes 403 with empty body
	wHead := httptest.NewRecorder()
	writeCompatExtForbidden(wHead, httptest.NewRequest(http.MethodHead, "/", nil), true, "denied")
	if wHead.Code != http.StatusForbidden || wHead.Body.Len() != 0 {
		t.Fatalf("expected 403 empty body for HEAD writeCompatExtForbidden, got %d %q", wHead.Code, wHead.Body.String())
	}

	// Standalone Handler (liveTV == nil) KV fallback for snapshotLiveTVProviderChannels, DefaultTunerHost, DeleteTunerHost, DeleteListingProvider
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "standalone_lt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hStandalone := New(st, config.Default(tmp))
	rStandalone := hStandalone.BuildRouter(AuthFuncs{})
	ctx := context.Background()
	_ = hStandalone.writeConfigJSON(ctx, liveTVConfigKey, sharedLiveTVState{
		TunerHosts:       []liveTVTunerHost{{Id: "th-1", Type: "m3u"}, {Id: "th-2", Type: "hdhomerun"}},
		ListingProviders: []liveTVListingProvider{{Id: "lp-1", Type: "xmltv"}, {Id: "lp-2", Type: "xmltv"}},
		ProviderChannels: map[string][]liveTVProviderChannel{
			"lp-1": {{Id: "epg-a", Name: "Alpha"}, {Id: "", Name: "Empty"}},
			"lp-2": {{Id: "EPG-A", Name: "DupAlpha"}, {Id: "epg-b", Name: "Beta"}},
		},
	})
	if got := hStandalone.snapshotLiveTVProviderChannels(ctx, "lp-1"); len(got) != 2 {
		t.Fatalf("expected 2 provider channels for lp-1, got %d", len(got))
	}
	if merged := hStandalone.snapshotLiveTVProviderChannels(ctx, ""); len(merged) != 2 {
		t.Fatalf("expected 2 deduplicated merged provider channels, got %d", len(merged))
	}
	for _, tc := range []struct{ m, p string }{
		{http.MethodGet, "/LiveTv/TunerHosts/Default/m3u"},
		{http.MethodPost, "/LiveTv/TunerHosts/Delete?Id=th-1"},
		{http.MethodPost, "/LiveTv/ListingProviders/Delete?Id=lp-1"},
		{http.MethodGet, "/LiveTv/ListingProviders/Default"},
		{http.MethodGet, "/LiveTv/ListingProviders/Lineups"},
	} {
		rec := httptest.NewRecorder()
		rStandalone.ServeHTTP(rec, httptest.NewRequest(tc.m, tc.p, nil))
		if rec.Code >= 400 {
			t.Fatalf("%s %s got %d", tc.m, tc.p, rec.Code)
		}
	}
	wAvail := httptest.NewRecorder()
	hStandalone.handleAvailableListingProviders(wAvail, httptest.NewRequest(http.MethodGet, "/", nil))
	if wAvail.Code != http.StatusOK {
		t.Fatalf("handleAvailableListingProviders got %d", wAvail.Code)
	}
	hStandalone.mu.Lock()
	hStandalone.state.ChannelMappings["orphan-prov"] = []ChannelMapping{{Name: "ch-x", Value: "epg-x"}}
	hStandalone.mu.Unlock()
	hStandalone.PruneOrphanedChannelMappings(ctx, map[string]struct{}{"lp-2": {}}, map[string]struct{}{"ch-1": {}})

	// callerPolicy branches without userRepo & via UserIDFromCtx
	rNonAdm := httptest.NewRequest(http.MethodGet, "/", nil)
	rNonAdm = rNonAdm.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: &sqlite.UserRecord{ID: guid.New()}}))
	if _, isAdm, hasAuth := hStandalone.callerPolicy(rNonAdm); isAdm || !hasAuth {
		t.Fatalf("expected non-admin hasAuth=true")
	}
	var ctxUID string
	_ = hStandalone.BuildRouter(AuthFuncs{UserIDFromCtx: func(context.Context) string { return ctxUID }})
	ctxUID = guid.New()
	if _, isAdm, hasAuth := hStandalone.callerPolicy(httptest.NewRequest(http.MethodGet, "/", nil)); isAdm || !hasAuth {
		t.Fatalf("expected UserIDFromCtx no-userRepo fallback")
	}
	ur := sqlite.NewUserRepo(st)
	aSvc := auth.NewService(ur, config.Default(tmp))
	uAdm, _ := aSvc.CreateUser(ctx, "ca", "pass1234", true)
	uReg, _ := aSvc.CreateUser(ctx, "cr", "pass1234", false)
	hStandalone.SetUserRepo(ur)
	for _, id := range []string{uAdm.ID, uReg.ID, guid.New()} {
		ctxUID = id
		_, _, _ = hStandalone.callerPolicy(httptest.NewRequest(http.MethodGet, "/", nil))
	}
}


