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
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestHLSStartTimeDurationSubtitleEncodePrefLiveStreamsOpenPolicyAndSubnets(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.LocalNetworkSubnets = []string{"203.0.113.0/24"}
	st, err := sqlite.Open(filepath.Join(tmp, "hls_shift.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	vidPath := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(vidPath, []byte("FAKE-MKV"), 0o644); err != nil {
		t.Fatal(err)
	}
	rtTicks := int64(120 * 10_000_000) // 120 seconds
	item := &sqlite.ItemRecord{
		ID:           guid.New(),
		LibraryID:    lib.ID,
		ParentID:     lib.ID,
		Type:         "Movie",
		MediaType:    "Video",
		Name:         "Shift Movie",
		Path:         vidPath,
		RuntimeTicks: &rtTicks,
	}
	if err := libRepo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	srcRec := &sqlite.MediaSourceRecord{
		ID:        item.ID,
		ItemID:    item.ID,
		Path:      vidPath,
		Container: "mkv",
		Bitrate:   5_000_000,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "h264", Width: 1920, Height: 1080},
			{StreamIndex: 1, StreamType: "Audio", Codec: "aac", Channels: 2},
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "pgssub", Language: "eng"},
		},
	}
	if err := libRepo.ReplaceMediaSourcesAndStreams(ctx, item.ID, []sqlite.MediaSourceRecord{*srcRec}); err != nil {
		t.Fatal(err)
	}

	adminUser := &sqlite.UserRecord{ID: guid.New(), Name: "adm", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true)}
	limitedPol := sqlite.DefaultUserPolicy(false)
	limitedPol.EnablePlaybackRemuxing = false
	limitedPol.EnableVideoPlaybackTranscoding = false
	limitedPol.EnableAudioPlaybackTranscoding = false
	limitedUser := &sqlite.UserRecord{ID: guid.New(), Name: "lim", Policy: limitedPol}
	for _, u := range []*sqlite.UserRecord{adminUser, limitedUser} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	mgr := transcode.NewManager(cfg)
	h := New(libRepo, mgr, cfg)
	h.SetUserRepo(userRepo)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. StartTimeTicks > 0 reduces effective VOD media playlist duration (120s - 60s = 60s = 10 x 6s segments).
	reqZero := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?PlaySessionId=ps-zero&DeviceId=d1&SegmentLength=6", nil)
	reqZero = reqZero.WithContext(middleware.WithAuthContext(reqZero.Context(), &middleware.AuthContext{User: adminUser}))
	recZero := httptest.NewRecorder()
	mux.ServeHTTP(recZero, reqZero)
	if recZero.Code != http.StatusOK {
		t.Fatalf("main.m3u8 StartTimeTicks=0 status=%d body=%s", recZero.Code, recZero.Body.String())
	}
	zeroSegs := strings.Count(recZero.Body.String(), "#EXTINF:")

	reqShift := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?PlaySessionId=ps-shift&DeviceId=d1&SegmentLength=6&StartTimeTicks=600000000", nil)
	reqShift = reqShift.WithContext(middleware.WithAuthContext(reqShift.Context(), &middleware.AuthContext{User: adminUser}))
	recShift := httptest.NewRecorder()
	mux.ServeHTTP(recShift, reqShift)
	if recShift.Code != http.StatusOK {
		t.Fatalf("main.m3u8 StartTimeTicks=60s status=%d body=%s", recShift.Code, recShift.Body.String())
	}
	shiftSegs := strings.Count(recShift.Body.String(), "#EXTINF:")
	if zeroSegs != 20 || shiftSegs != 10 {
		t.Fatalf("expected 20 segments at 0s and 10 segments at 60s shift, got zero=%d shift=%d", zeroSegs, shiftSegs)
	}

	// 2. SubtitleDeliveryEncodePreference disables burn-in when Enabled=false and applies Encode when Enabled=true.
	reqBurn := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/master.m3u8?PlaySessionId=ps-sub&DeviceId=tv-1&SubtitleStreamIndex=2&SubtitleMethod=Encode", nil)
	reqBurn = reqBurn.WithContext(middleware.WithAuthContext(reqBurn.Context(), &middleware.AuthContext{User: adminUser}))
	h.subPrefMu.Lock()
	h.subtitleDelivery = SubtitleDeliveryEncodePreference{Enabled: false, DeviceId: "tv-1"}
	h.subtitleDeliverySet = true
	h.subPrefMu.Unlock()
	paramsNoBurn, err := h.buildSessionParamsChecked(reqBurn, item, srcRec, httpx.ParseQuery(reqBurn))
	if err != nil {
		t.Fatalf("buildSessionParamsChecked failed: %v", err)
	}
	if strings.EqualFold(paramsNoBurn.SubtitleMethod, "Encode") {
		t.Fatalf("expected burn-in suppressed by SubtitleDeliveryEncodePreference{Enabled:false}, got method=%q idx=%v", paramsNoBurn.SubtitleMethod, paramsNoBurn.SubtitleStreamIndex)
	}

	reqAutoSub := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/master.m3u8?PlaySessionId=ps-sub2&DeviceId=tv-1&SubtitleStreamIndex=2", nil)
	reqAutoSub = reqAutoSub.WithContext(middleware.WithAuthContext(reqAutoSub.Context(), &middleware.AuthContext{User: adminUser}))
	h.subPrefMu.Lock()
	h.subtitleDelivery = SubtitleDeliveryEncodePreference{Enabled: true, DeviceId: "tv-1", SubtitleMethod: "Encode"}
	h.subtitleDeliverySet = true
	h.subPrefMu.Unlock()
	paramsPrefBurn, err := h.buildSessionParamsChecked(reqAutoSub, item, srcRec, httpx.ParseQuery(reqAutoSub))
	if err != nil {
		t.Fatalf("buildSessionParamsChecked failed: %v", err)
	}
	if !strings.EqualFold(paramsPrefBurn.SubtitleMethod, "Encode") || paramsPrefBurn.SubtitleStreamIndex == nil || *paramsPrefBurn.SubtitleStreamIndex != 2 {
		t.Fatalf("expected burn-in enabled from SubtitleDeliveryEncodePreference, got method=%q idx=%v", paramsPrefBurn.SubtitleMethod, paramsPrefBurn.SubtitleStreamIndex)
	}

	// 3. POST /LiveStreams/Open enforces caller playback/transcode/remux permissions instead of hardcoding true.
	openBody, _ := json.Marshal(map[string]any{"ItemId": item.ID, "OpenToken": item.ID})
	reqOpen := httptest.NewRequest(http.MethodPost, "/LiveStreams/Open", bytes.NewReader(openBody))
	reqOpen.Header.Set("Content-Type", "application/json")
	reqOpen = reqOpen.WithContext(middleware.WithAuthContext(reqOpen.Context(), &middleware.AuthContext{User: limitedUser}))
	recOpen := httptest.NewRecorder()
	mux.ServeHTTP(recOpen, reqOpen)
	if recOpen.Code != http.StatusOK {
		t.Fatalf("LiveStreams/Open status=%d body=%s", recOpen.Code, recOpen.Body.String())
	}
	var openRes struct {
		MediaSource dto.MediaSourceInfo `json:"MediaSource"`
	}
	if err := json.Unmarshal(recOpen.Body.Bytes(), &openRes); err != nil {
		t.Fatal(err)
	}
	if openRes.MediaSource.SupportsTranscoding || openRes.MediaSource.SupportsDirectStream {
		t.Fatalf("expected LiveStreams/Open to honor disabled transcoding/remuxing policy, got %+v", openRes.MediaSource)
	}

	// 4. LocalNetworkSubnets honored in isRemoteClientRequest.
	subReq := httptest.NewRequest(http.MethodGet, "/", nil)
	subReq.RemoteAddr = "203.0.113.50:12345"
	if isRemoteClientRequest(subReq, cfg) {
		t.Fatal("expected IP in LocalNetworkSubnets to be treated as local (not remote)")
	}
	pubReq := httptest.NewRequest(http.MethodGet, "/", nil)
	pubReq.RemoteAddr = "198.51.100.10:12345"
	if !isRemoteClientRequest(pubReq, cfg) {
		t.Fatal("expected IP outside LocalNetworkSubnets to be treated as remote")
	}
}
