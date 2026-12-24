package hls

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/strm"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestStrmLoopbackAllowlistInHLS(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_loopback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg)

	lib, _ := repo.CreateLibrary(ctx, "STRM", "movies", []string{tmp})
	allowedStrm := filepath.Join(tmp, "alist.strm")
	blockedStrm := filepath.Join(tmp, "blocked.strm")
	_ = os.WriteFile(allowedStrm, []byte("http://127.0.0.1:5244/d/movie.mkv\n"), 0o644)
	_ = os.WriteFile(blockedStrm, []byte("http://127.0.0.1:8096/System/Info\n"), 0o644)

	strmPlugin := strm.New(false)
	if err := strmPlugin.Configure(map[string]any{
		"allowed_loopback_hosts": []string{"127.0.0.1:5244"},
	}); err != nil {
		t.Fatal(err)
	}
	reg := plugins.NewRegistry()
	reg.Register(strmPlugin)

	h := New(repo, mgr, cfg)
	h.SetPluginRegistry(reg)

	rt := int64(3600 * 10_000_000)
	req := httptest.NewRequest(http.MethodGet, "/Videos/x/main.m3u8?SubtitleStreamIndex=2&SubtitleMethod=Encode", nil)
	q := httpx.ParseQuery(req)

	// 1. Allowlisted loopback host in .strm file (direct file read) + allowlisted external HTTP subtitle
	itemAllowed := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Path: allowedStrm, Type: "Movie", MediaType: "Video", RuntimeTicks: &rt,
	}
	srcAllowed := &sqlite.MediaSourceRecord{
		ID: itemAllowed.ID, Path: allowedStrm, RuntimeTicks: rt,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: "http://127.0.0.1:5244/d/movie.srt"},
		},
	}
	params, strmErr := h.buildSessionParamsChecked(req, itemAllowed, srcAllowed, q)
	if strmErr != nil {
		t.Fatalf("expected allowlisted loopback STRM to succeed, got err=%v", strmErr)
	}
	if params.InputPath != "http://127.0.0.1:5244/d/movie.mkv" {
		t.Fatalf("unexpected InputPath: %q", params.InputPath)
	}
	if params.SubtitlePath != "http://127.0.0.1:5244/d/movie.srt" {
		t.Fatalf("expected allowlisted loopback subtitle URL preserved, got %q", params.SubtitlePath)
	}

	// 2. Non-allowlisted loopback port in .strm file must be rejected
	itemBlocked := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Path: blockedStrm, Type: "Movie", MediaType: "Video", RuntimeTicks: &rt,
	}
	srcBlocked := &sqlite.MediaSourceRecord{
		ID: itemBlocked.ID, Path: blockedStrm, RuntimeTicks: rt,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: "http://127.0.0.1:9999/secret.srt"},
		},
	}
	paramsBlocked, blockedErr := h.buildSessionParamsChecked(req, itemBlocked, srcBlocked, q)
	if blockedErr == nil || paramsBlocked.InputPath != "" {
		t.Fatalf("expected non-allowlisted loopback STRM to be blocked, got path=%q err=%v", paramsBlocked.InputPath, blockedErr)
	}
	if paramsBlocked.SubtitlePath != "" {
		t.Fatalf("expected non-allowlisted loopback subtitle to be stripped, got %q", paramsBlocked.SubtitlePath)
	}

	// 3. Direct HTTP URL on allowlisted vs non-allowlisted loopback host
	itemDirectAllowed := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, Path: "http://127.0.0.1:5244/live.ts", Type: "Movie", RuntimeTicks: &rt}
	pDirect, directErr := h.buildSessionParamsChecked(req, itemDirectAllowed, nil, q)
	if directErr != nil || pDirect.InputPath != "http://127.0.0.1:5244/live.ts" {
		t.Fatalf("expected direct allowlisted loopback URL to pass, got %q err=%v", pDirect.InputPath, directErr)
	}
	itemDirectBlocked := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, Path: "http://127.0.0.1:8096/live.ts", Type: "Movie", RuntimeTicks: &rt}
	if _, err := h.buildSessionParamsChecked(req, itemDirectBlocked, nil, q); err == nil {
		t.Fatal("expected direct non-allowlisted loopback URL to be rejected")
	}
}

func TestStrmLazyProbeSingleflightInHLS(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_lazyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg)

	lib, _ := repo.CreateLibrary(ctx, "STRM", "movies", []string{tmp})
	strmPath := filepath.Join(tmp, "dv_movie.strm")
	_ = os.WriteFile(strmPath, []byte("https://198.51.100.20/dv_movie.mkv\n"), 0o644)

	itemID := guid.New()
	item := &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "DVMovie", SortName: "dvmovie",
		Path: strmPath, IsStrm: true,
	}
	_ = repo.UpsertItem(ctx, item)
	src := &sqlite.MediaSourceRecord{
		ID: itemID, Name: "DVMovie", Path: strmPath, Container: "strm", IsRemote: true, RuntimeTicks: 0,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Subtitle", Codec: "ass", Language: "chi", IsExternal: true, Path: filepath.Join(tmp, "dv_movie.chi.ass")},
		},
	}
	_ = repo.UpsertMediaSourceAndStreams(ctx, itemID, *src)

	h := New(repo, mgr, cfg)
	var probeCalls atomic.Int32
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	h.probeFunc = func(ctx context.Context, targetURL string) (*scanner.ProbeResult, error) {
		probeCalls.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return &scanner.ProbeResult{
			Container:    "mkv",
			RuntimeTicks: 5400 * 10_000_000,
			Bitrate:      18_000_000,
			Size:         12_000_000_000,
			Streams: []scanner.ProbedStream{
				{Index: 0, StreamType: "Video", Codec: "hevc", Width: 3840, Height: 2160, VideoRange: "DolbyVision", VideoRangeType: "DOVI", BitDepth: 10},
				{Index: 1, StreamType: "Audio", Codec: "truehd", Channels: 8, AudioLayout: "7.1", AudioSpatialFormat: "DolbyAtmos", IsDefault: true},
			},
		}, nil
	}

	req := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/main.m3u8?VideoCodec=h264&AudioCodec=aac", nil)
	q := httpx.ParseQuery(req)

	var ready sync.WaitGroup
	ready.Add(3)
	var wg sync.WaitGroup
	results := make([]transcode.SessionParams, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ready.Done()
			p, err := h.buildSessionParamsChecked(req, item, src, q)
			if err != nil {
				t.Errorf("goroutine %d unexpected err: %v", idx, err)
			}
			results[idx] = p
		}(i)
	}
	ready.Wait()
	<-entered
	time.Sleep(150 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to run probe once, got %d", got)
	}
	for i, p := range results {
		if p.DurationSec != 5400 {
			t.Fatalf("result %d expected DurationSec=5400, got %v", i, p.DurationSec)
		}
		if p.VideoRangeType != "DOVI" || !p.IsHDR {
			t.Fatalf("result %d expected VideoRangeType=DOVI & IsHDR=true, got %q %v", i, p.VideoRangeType, p.IsHDR)
		}
		if p.SourceAudioChannels != 8 {
			t.Fatalf("result %d expected SourceAudioChannels=8, got %d", i, p.SourceAudioChannels)
		}
	}

	// Verify persisted in SQLite with external subtitle preserved
	loadedSrcs, err := repo.GetMediaSourcesByItemID(ctx, itemID)
	if err != nil || len(loadedSrcs) != 1 {
		t.Fatalf("GetMediaSourcesByItemID: len=%d err=%v", len(loadedSrcs), err)
	}
	if loadedSrcs[0].RuntimeTicks != 5400*10_000_000 || len(loadedSrcs[0].Streams) != 3 {
		t.Fatalf("expected persisted RuntimeTicks=5400s and 3 streams (2 probed + 1 ext sub), got rt=%d streams=%+v", loadedSrcs[0].RuntimeTicks, loadedSrcs[0].Streams)
	}
}

func TestBuildSessionParamsVideoRangeTypeAndSourceAudioChannels(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_params.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg)

	lib, _ := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	mkvPath := filepath.Join(tmp, "sample.mkv")
	_ = os.WriteFile(mkvPath, []byte("fake-mkv"), 0o644)

	h := New(repo, mgr, cfg)
	rt := int64(1800 * 10_000_000)
	item := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, Path: mkvPath, Type: "Movie", MediaType: "Video", RuntimeTicks: &rt}

	// 1. Explicit VideoRangeType="DOVIWithHDR10" + explicit AudioStreamIndex selecting 8ch vs 6ch
	src := &sqlite.MediaSourceRecord{
		ID: item.ID, Path: mkvPath, RuntimeTicks: rt,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hevc", VideoRangeType: "DOVIWithHDR10"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "eac3", Channels: 6, IsDefault: true},
			{StreamIndex: 2, StreamType: "Audio", Codec: "truehd", Channels: 8},
		},
	}

	reqDefault := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?VideoCodec=h264&AudioCodec=aac", nil)
	pDef, err := h.buildSessionParamsChecked(reqDefault, item, src, httpx.ParseQuery(reqDefault))
	if err != nil {
		t.Fatal(err)
	}
	if pDef.VideoRangeType != "DOVIWithHDR10" || !pDef.IsHDR {
		t.Fatalf("expected VideoRangeType=DOVIWithHDR10 & IsHDR=true, got %q %v", pDef.VideoRangeType, pDef.IsHDR)
	}
	if pDef.SourceAudioChannels != 6 {
		t.Fatalf("expected default audio stream SourceAudioChannels=6, got %d", pDef.SourceAudioChannels)
	}

	reqAltAudio := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?AudioStreamIndex=2", nil)
	pAlt, err := h.buildSessionParamsChecked(reqAltAudio, item, src, httpx.ParseQuery(reqAltAudio))
	if err != nil {
		t.Fatal(err)
	}
	if pAlt.SourceAudioChannels != 8 {
		t.Fatalf("expected selected audio stream index 2 SourceAudioChannels=8, got %d", pAlt.SourceAudioChannels)
	}

	// 2. VideoRange fallback when VideoRangeType is empty + first audio stream fallback when none is IsDefault
	srcFallback := &sqlite.MediaSourceRecord{
		ID: item.ID, Path: mkvPath, RuntimeTicks: rt,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hevc", VideoRange: "HDR10"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "ac3", Channels: 6},
		},
	}
	pFB, err := h.buildSessionParamsChecked(reqDefault, item, srcFallback, httpx.ParseQuery(reqDefault))
	if err != nil {
		t.Fatal(err)
	}
	if pFB.VideoRangeType != "HDR10" || !pFB.IsHDR || pFB.SourceAudioChannels != 6 {
		t.Fatalf("unexpected fallback params: VideoRangeType=%q IsHDR=%v SourceAudioChannels=%d", pFB.VideoRangeType, pFB.IsHDR, pFB.SourceAudioChannels)
	}
}

func TestBuildSessionParamsDolbyVisionStripping(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	libDir := filepath.Join(tmp, "movies")
	_ = os.MkdirAll(libDir, 0o755)
	lib, err := repo.CreateLibrary(context.Background(), "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}
	mkvPath := filepath.Join(libDir, "dv8.mkv")
	_ = os.WriteFile(mkvPath, []byte("fake-dv8"), 0o644)

	h := New(repo, mgr, cfg)
	rt := int64(1800 * 10_000_000)
	item := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, Path: mkvPath, Type: "Movie", MediaType: "Video", RuntimeTicks: &rt}

	makeSrc := func(codec, vrt string) *sqlite.MediaSourceRecord {
		return &sqlite.MediaSourceRecord{
			ID: item.ID, Path: mkvPath, RuntimeTicks: rt,
			Streams: []sqlite.MediaStreamRecord{
				{StreamIndex: 0, StreamType: "Video", Codec: codec, VideoRangeType: vrt},
				{StreamIndex: 1, StreamType: "Audio", Codec: "aac", Channels: 2, IsDefault: true},
			},
		}
	}

	// 1. DirectStream (VideoCodec=copy) + HEVC + dual-layer DV without client DV support -> StripDolbyVision=true
	for _, vrt := range []string{"DOVIWithHDR10", "DOVIWithHDR10Plus", "DOVIWithHLG", "DOVIWithSDR"} {
		req := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?VideoCodec=copy&AudioCodec=aac", nil)
		p, err := h.buildSessionParamsChecked(req, item, makeSrc("hevc", vrt), httpx.ParseQuery(req))
		if err != nil {
			t.Fatalf("vrt=%s: %v", vrt, err)
		}
		if !p.StripDolbyVision || p.SourceVideoCodec != "hevc" {
			t.Fatalf("vrt=%s: expected StripDolbyVision=true and SourceVideoCodec=hevc, got strip=%v codec=%q", vrt, p.StripDolbyVision, p.SourceVideoCodec)
		}
	}

	// 2. Client indicates DV support via EnableDolbyVision=true, hevc-videorangetype=DOVIWithHDR10, or StripDolbyVision=false -> StripDolbyVision=false
	for _, qs := range []string{
		"VideoCodec=copy&EnableDolbyVision=true",
		"VideoCodec=copy&hevc-videorangetype=DOVIWithHDR10",
		"VideoCodec=copy&VideoRangeType=DOVI",
		"VideoCodec=copy&StripDolbyVision=false",
	} {
		req := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?"+qs, nil)
		p, err := h.buildSessionParamsChecked(req, item, makeSrc("hevc", "DOVIWithHDR10"), httpx.ParseQuery(req))
		if err != nil {
			t.Fatalf("qs=%s: %v", qs, err)
		}
		if p.StripDolbyVision {
			t.Fatalf("qs=%s: expected StripDolbyVision=false when client indicates DV support", qs)
		}
	}

	// 3. Non-HEVC source, Profile 5 DOVI, or full transcode (VideoCodec=h264) -> StripDolbyVision=false
	cases := []struct {
		name  string
		qs    string
		codec string
		vrt   string
	}{
		{"h264_source", "VideoCodec=copy", "h264", "DOVIWithHDR10"},
		{"profile5_dovi", "VideoCodec=copy", "hevc", "DOVI"},
		{"full_transcode", "VideoCodec=h264", "hevc", "DOVIWithHDR10"},
		{"sdr", "VideoCodec=copy", "hevc", "SDR"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?"+tc.qs, nil)
		p, err := h.buildSessionParamsChecked(req, item, makeSrc(tc.codec, tc.vrt), httpx.ParseQuery(req))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if p.StripDolbyVision {
			t.Fatalf("%s: expected StripDolbyVision=false", tc.name)
		}
	}
}

func TestUnprobedStrmFirstRequestMasterAndMediaPlaylists(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_unprobed_strm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)
	cfg.FFmpegPath = "/nonexistent/ffmpeg"
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	strmPlugin := strm.New(false)
	if err := strmPlugin.Configure(map[string]any{
		"allowed_loopback_hosts": []string{"127.0.0.1:18080"},
	}); err != nil {
		t.Fatal(err)
	}
	reg := plugins.NewRegistry()
	reg.Register(strmPlugin)

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	makeUnprobedStrm := func(name string) *sqlite.ItemRecord {
		strmPath := filepath.Join(tmp, name+".strm")
		if err := os.WriteFile(strmPath, []byte("http://127.0.0.1:18080/"+name+".mp4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		item := &sqlite.ItemRecord{
			ID:        guid.New(),
			LibraryID: lib.ID,
			ParentID:  lib.ID,
			Type:      "Movie",
			MediaType: "Video",
			Name:      name,
			Path:      strmPath,
		}
		if err := libRepo.UpsertItem(ctx, item); err != nil {
			t.Fatal(err)
		}
		if err := libRepo.UpsertMediaSourceAndStreams(ctx, item.ID, sqlite.MediaSourceRecord{
			ID:     item.ID,
			ItemID: item.ID,
			Path:   strmPath,
		}); err != nil {
			t.Fatal(err)
		}
		return item
	}

	itemMaster := makeUnprobedStrm("first_master")
	itemMedia := makeUnprobedStrm("first_media")

	h := New(libRepo, mgr, cfg)
	h.SetPluginRegistry(reg)
	h.probeFunc = func(_ context.Context, _ string) (*scanner.ProbeResult, error) {
		return &scanner.ProbeResult{
			RuntimeTicks: 120 * transcode.TicksPerSecond,
			Container:    "mp4",
			Bitrate:      4_000_000,
			Streams: []scanner.ProbedStream{
				{Index: 0, StreamType: "Video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, StreamType: "Audio", Codec: "aac", Channels: 2},
				{Index: 2, StreamType: "Subtitle", Codec: "subrip", Language: "eng", Title: "English"},
			},
		}, nil
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Very first request to master.m3u8 on an unprobed .strm must immediately include probed resolution & text subtitle track.
	recMaster := httptest.NewRecorder()
	mux.ServeHTTP(recMaster, httptest.NewRequest(http.MethodGet, "/Videos/"+itemMaster.ID+"/master.m3u8?VideoCodec=h264", nil))
	if recMaster.Code != http.StatusOK {
		t.Fatalf("master.m3u8 status=%d body=%s", recMaster.Code, recMaster.Body.String())
	}
	masterBody := recMaster.Body.String()
	if !strings.Contains(masterBody, "RESOLUTION=1920x1080") {
		t.Fatalf("expected first-request master.m3u8 to contain probed RESOLUTION=1920x1080, got:\n%s", masterBody)
	}
	if !strings.Contains(masterBody, "#EXT-X-MEDIA:TYPE=SUBTITLES") {
		t.Fatalf("expected first-request master.m3u8 to contain probed text subtitle track, got:\n%s", masterBody)
	}

	// 2. Very first request to main.m3u8 on a fresh unprobed .strm must immediately emit all 20 segments (120s / 6s), NOT 1 truncated segment.
	recMedia := httptest.NewRecorder()
	mux.ServeHTTP(recMedia, httptest.NewRequest(http.MethodGet, "/Videos/"+itemMedia.ID+"/main.m3u8?VideoCodec=h264&SegmentLength=6", nil))
	if recMedia.Code != http.StatusOK {
		t.Fatalf("main.m3u8 status=%d body=%s", recMedia.Code, recMedia.Body.String())
	}
	mediaBody := recMedia.Body.String()
	if segCount := strings.Count(mediaBody, "#EXTINF:"); segCount != 20 {
		t.Fatalf("expected first-request main.m3u8 to emit 20 segments for 120s probed .strm, got %d:\n%s", segCount, mediaBody)
	}
}

func TestExternalSubtitleLoopbackDoesNotWidenInputAllowLoopback(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_sub_lb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	libRepo := sqlite.NewLibraryRepo(store)
	cfg := config.Default(tmp)
	strmPlugin := strm.New(false)
	if err := strmPlugin.Configure(map[string]any{
		"allowed_loopback_hosts": []string{"127.0.0.1:18099"},
	}); err != nil {
		t.Fatal(err)
	}
	reg := plugins.NewRegistry()
	reg.Register(strmPlugin)

	h := New(libRepo, nil, cfg)
	h.SetPluginRegistry(reg)

	item := &sqlite.ItemRecord{
		ID:        guid.New(),
		Type:      "Movie",
		MediaType: "Video",
		Path:      "https://93.184.216.34/video.mp4",
	}
	src := &sqlite.MediaSourceRecord{
		ID:     item.ID,
		ItemID: item.ID,
		Path:   "https://93.184.216.34/video.mp4",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "h264"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "aac"},
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: "http://127.0.0.1:18099/sub.srt"},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/main.m3u8?SubtitleStreamIndex=2&SubtitleMethod=Encode", nil)
	params, err := h.buildSessionParamsChecked(req, item, src, httpx.ParseQuery(req))
	if err != nil {
		t.Fatalf("buildSessionParamsChecked failed: %v", err)
	}
	if !params.SubtitleAllowLoopback {
		t.Fatal("expected SubtitleAllowLoopback=true for allowlisted loopback external subtitle URL")
	}
	if params.AllowLoopback {
		t.Fatal("expected AllowLoopback=false so loopback external subtitle URL does NOT widen InputPath loopback permission")
	}
}

