package livetv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestParseM3U_CatchupAndMultiSourceBackupMerging(t *testing.T) {
	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="cctv1" tvg-chno="1" group-title="News" catchup="append" catchup-source="?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}" catchup-days="7",CCTV-1`,
		"http://cdn1.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="CCTV1" group-title="News",CCTV-1 Backup 1`,
		"http://cdn2.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="cctv1" group-title="News",CCTV-1 Duplicate Primary`,
		"http://cdn1.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="cctv1" group-title="News",CCTV-1 Backup 2`,
		"http://cdn3.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="cctv1" group-title="News",CCTV-1 Duplicate Backup 2`,
		"http://cdn3.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="cctv1" group-title="News",CCTV-1 Backup 3`,
		"http://cdn4.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="cctv1" group-title="News",CCTV-1 Backup 4`,
		"http://cdn5.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="cctv1" group-title="News",CCTV-1 Backup 5`,
		"http://cdn6.example.com/cctv1.ts",
		`#EXTINF:-1 tvg-id="cctv1" group-title="News",CCTV-1 Backup 6 Over Cap`,
		"http://cdn7.example.com/cctv1.ts",
		`#EXTINF:-1 group-title="Sports",Sports One`,
		"http://cdn1.example.com/sports.ts",
		`#EXTINF:-1 group-title="Sports",Sports One`,
		"http://cdn2.example.com/sports.ts",
	}, "\n")

	// Default ParseM3U merges by non-empty tvg-id (preserving distinct empty-tvg-id entries).
	chs, err := ParseM3UString(playlist)
	if err != nil {
		t.Fatalf("ParseM3UString: %v", err)
	}
	if len(chs) != 3 {
		t.Fatalf("ParseM3U got %d channels, want 3 (1 merged cctv1 + 2 distinct no-tvg-id)", len(chs))
	}
	c0 := chs[0]
	if c0.Catchup != "append" || c0.CatchupDays != 7 || !strings.Contains(c0.CatchupSource, "playseek=") {
		t.Fatalf("catchup attributes mismatch: %+v", c0)
	}
	if len(c0.BackupURLs) != maxM3UBackupURLs {
		t.Fatalf("expected BackupURLs capped at %d, got %d (%v)", maxM3UBackupURLs, len(c0.BackupURLs), c0.BackupURLs)
	}
	if c0.BackupURLs[0] != "http://cdn2.example.com/cctv1.ts" || c0.BackupURLs[4] != "http://cdn6.example.com/cctv1.ts" {
		t.Fatalf("unexpected BackupURLs: %v", c0.BackupURLs)
	}

	// ParseM3UWithFailover also merges empty tvg-id entries sharing normalized Name + GroupTitle.
	failoverChs, err := ParseM3UWithFailover(strings.NewReader(playlist))
	if err != nil {
		t.Fatalf("ParseM3UWithFailover: %v", err)
	}
	if len(failoverChs) != 2 {
		t.Fatalf("ParseM3UWithFailover got %d channels, want 2", len(failoverChs))
	}
	if len(failoverChs[1].BackupURLs) != 1 || failoverChs[1].BackupURLs[0] != "http://cdn2.example.com/sports.ts" {
		t.Fatalf("expected Sports One backup merged, got %+v", failoverChs[1])
	}
}

func TestChannelInfo_PersistsCatchupAndBackupURLs(t *testing.T) {
	h, mux, _, _ := setupLiveTVTest(t)
	defer h.Close()

	m3u := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="ch-catchup" group-title="News" catchup="default" catchup-source="http://archive.example.com/${start}.ts" catchup-days="3",Catchup TV`,
		"https://93.184.216.34/live/primary.ts",
		`#EXTINF:-1 tvg-id="ch-catchup" group-title="News",Catchup TV Backup`,
		"https://93.184.216.34/live/backup1.ts",
	}, "\n")

	rec := doJSON(t, mux, http.MethodPost, "/LiveTv/TunerHosts", map[string]any{
		"Type":       "m3u",
		"M3UContent": m3u,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("save tuner host: %d %s", rec.Code, rec.Body.String())
	}

	listRec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list channels: %d", listRec.Code)
	}
	var resp struct {
		Items []ChannelInfo `json:"Items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("expected 1 merged channel, got %d", len(resp.Items))
	}
	ch := resp.Items[0]
	if ch.Catchup != "default" || ch.CatchupDays != 3 || ch.CatchupSource != "http://archive.example.com/${start}.ts" {
		t.Fatalf("persisted catchup mismatch: %+v", ch)
	}
	if len(ch.BackupURLs) != 1 || ch.BackupURLs[0] != "https://93.184.216.34/live/backup1.ts" {
		t.Fatalf("persisted BackupURLs mismatch: %v", ch.BackupURLs)
	}

	// Verify cloneLiveTVState deep-copies BackupURLs without aliasing.
	cloned := cloneLiveTVState(h.state)
	cloned.Channels[0].BackupURLs[0] = "https://mutated.example.com/x.ts"
	if h.state.Channels[0].BackupURLs[0] != "https://93.184.216.34/live/backup1.ts" {
		t.Fatalf("cloneLiveTVState aliased BackupURLs slice")
	}
}

func TestStreamChannel_MultiSourceFailover_HubAndHLS(t *testing.T) {
	h, mux, _, _ := setupLiveTVTest(t)
	defer h.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/primary-down.ts":
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
		case "/backup-ok.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("BACKUP_TS_PAYLOAD"))
		case "/primary-down.m3u8":
			http.Error(w, "playlist error", http.StatusInternalServerError)
		case "/backup-ok.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n"))
		case "/always-fail.ts":
			http.Error(w, "gone", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	h.streamClient = upstream.Client()
	h.customStreamClient = true

	// Seed 3 channels:
	// 1. Continuous TS stream (multiplexed via LiveStreamHub) where primary fails (503),
	//    backup[0] is SSRF metadata URL (must be skipped!), backup[1] is healthy.
	// 2. Direct HLS (.m3u8) where primary fails (500) and backup succeeds.
	// 3. Channel where primary and all backups fail -> 502.
	h.mu.Lock()
	h.state.Channels = []ChannelInfo{
		{
			Id:        "ch-failover-ts",
			Name:      "Failover TS",
			Type:      "TvChannel",
			StreamUrl: upstream.URL + "/primary-down.ts",
			BackupURLs: []string{
				"http://169.254.169.254/latest/meta-data/",
				upstream.URL + "/primary-down.ts", // duplicate of primary, skipped
				upstream.URL + "/backup-ok.ts",
			},
		},
		{
			Id:        "ch-failover-hls",
			Name:      "Failover HLS",
			Type:      "TvChannel",
			StreamUrl: upstream.URL + "/primary-down.m3u8",
			BackupURLs: []string{
				"file:///etc/passwd", // unsafe, skipped
				upstream.URL + "/backup-ok.m3u8",
			},
		},
		{
			Id:         "ch-failover-all-bad",
			Name:       "All Bad",
			Type:       "TvChannel",
			StreamUrl:  upstream.URL + "/always-fail.ts",
			BackupURLs: []string{upstream.URL + "/primary-down.ts"},
		},
	}
	h.mu.Unlock()

	// 1. LiveStreamHub failover to healthy backup TS
	recTS := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-failover-ts/Stream", nil)
	if recTS.Code != http.StatusOK {
		t.Fatalf("expected 200 on TS failover, got %d: %s", recTS.Code, recTS.Body.String())
	}
	if !strings.Contains(recTS.Body.String(), "BACKUP_TS_PAYLOAD") {
		t.Fatalf("expected backup TS payload, got %q", recTS.Body.String())
	}

	// 2. Direct HLS failover to healthy backup .m3u8
	recHLS := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-failover-hls/Stream", nil)
	if recHLS.Code != http.StatusOK {
		t.Fatalf("expected 200 on HLS failover, got %d: %s", recHLS.Code, recHLS.Body.String())
	}
	if !strings.Contains(recHLS.Body.String(), "#EXTM3U") || !strings.Contains(recHLS.Body.String(), "target=") {
		t.Fatalf("expected rewritten backup HLS playlist, got %q", recHLS.Body.String())
	}

	// 3. All sources failing -> 502 Bad Gateway
	recBad := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-failover-all-bad/Stream", nil)
	if recBad.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when all failover sources fail, got %d", recBad.Code)
	}
}

func TestChannelBrowserTranscode_PolicyLimitAndHLS(t *testing.T) {
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	// Upstream public-IP-style stream URL (use httptest with custom client for passthrough fallback,
	// and a valid non-loopback URL for RegisterSession which enforces ValidateRemoteURLNoLoopback).
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("DIRECT_PASSTHROUGH"))
	}))
	defer upstream.Close()
	h.streamClient = upstream.Client()
	h.customStreamClient = true

	h.mu.Lock()
	h.state.Channels = []ChannelInfo{
		{
			Id:        "ch-transcode",
			Name:      "HEVC IPTV",
			Type:      "TvChannel",
			StreamUrl: "https://93.184.216.34/live/hevc.ts",
		},
		{
			Id:        "ch-disabled",
			Name:      "Disabled",
			Type:      "TvChannel",
			StreamUrl: "https://93.184.216.34/live/dis.ts",
			Disabled:  true,
		},
		{
			Id:        "ch-direct",
			Name:      "Direct Fallback",
			Type:      "TvChannel",
			StreamUrl: upstream.URL + "/direct.ts",
		},
	}
	h.mu.Unlock()

	withUser := func(req *http.Request, userID string, allowTranscode bool, isAdmin bool) *http.Request {
		ac := &middleware.AuthContext{
			User: &sqlite.UserRecord{
				ID:      userID,
				IsAdmin: isAdmin,
				Policy: dto.UserPolicy{
					IsAdministrator:                isAdmin,
					EnableLiveTvAccess:             true,
					EnableMediaPlayback:            true,
					EnableRemoteAccess:             true,
					EnableVideoPlaybackTranscoding: allowTranscode,
				},
			},
		}
		return req.WithContext(middleware.WithAuthContext(context.Background(), ac))
	}

	// 1. User without EnableVideoPlaybackTranscoding -> 403 Forbidden
	recNoPolicy := httptest.NewRecorder()
	reqNoPolicy := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/master.m3u8?transcode=true&PlaySessionId=ps-deny", nil), "u-notrans", false, false)
	mux.ServeHTTP(recNoPolicy, reqNoPolicy)
	if recNoPolicy.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when EnableVideoPlaybackTranscoding=false, got %d: %s", recNoPolicy.Code, recNoPolicy.Body.String())
	}

	// 2. Authorized user on /hls/master.m3u8?transcode=true -> 200 OK with H.264+AAC master playlist
	recMaster := httptest.NewRecorder()
	reqMaster := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/master.m3u8?transcode=true&PlaySessionId=ps-live-1&VideoBitrate=3000000&AudioBitrate=128000&api_key=tok1", nil), "u-ok", true, false)
	mux.ServeHTTP(recMaster, reqMaster)
	if recMaster.Code != http.StatusOK {
		t.Fatalf("expected 200 on transcoded master.m3u8, got %d: %s", recMaster.Code, recMaster.Body.String())
	}
	body := recMaster.Body.String()
	if !strings.Contains(body, "#EXTM3U") || !strings.Contains(body, "avc1.") || !strings.Contains(body, "mp4a.") || !strings.Contains(body, "main.m3u8") {
		t.Fatalf("unexpected transcoded master playlist:\n%s", body)
	}
	if mgr.ActiveSessionCount() < 1 {
		t.Fatalf("expected transcode session registered in transcodeMgr")
	}

	// 3. Authorized user on lowercase /stream?transcode=true -> 200 OK pointing to hls/main.m3u8
	recStream := httptest.NewRecorder()
	reqStream := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/stream?transcode=true&PlaySessionId=ps-live-2", nil), "u-ok", true, false)
	mux.ServeHTTP(recStream, reqStream)
	if recStream.Code != http.StatusOK {
		t.Fatalf("expected 200 on /stream?transcode=true, got %d: %s", recStream.Code, recStream.Body.String())
	}
	if !strings.Contains(recStream.Body.String(), "hls/main.m3u8") {
		t.Fatalf("expected hls/main.m3u8 in /stream?transcode=true response:\n%s", recStream.Body.String())
	}

	// 4. Media playlist /hls/main.m3u8 -> 200 OK with hls1/main/0.ts
	recMedia := httptest.NewRecorder()
	reqMedia := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/main.m3u8?transcode=true&PlaySessionId=ps-live-1", nil), "u-ok", true, false)
	mux.ServeHTTP(recMedia, reqMedia)
	if recMedia.Code != http.StatusOK || !strings.Contains(recMedia.Body.String(), "hls1/main/0.ts") {
		t.Fatalf("expected 200 media playlist with hls1/main/0.ts, got %d: %s", recMedia.Code, recMedia.Body.String())
	}

	// 5. Invalid segment name -> 400 Bad Request
	recBadSeg := httptest.NewRecorder()
	reqBadSeg := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/evil.mp4?transcode=true", nil), "u-ok", true, false)
	mux.ServeHTTP(recBadSeg, reqBadSeg)
	if recBadSeg.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid segment name, got %d", recBadSeg.Code)
	}

	// 5b. Segment endpoint with already-canceled context hits GetSegment error path cleanly (502)
	canceledCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	reqSeg := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/hls1/main/0.ts?transcode=true&PlaySessionId=ps-live-1", nil)
	reqSeg = reqSeg.WithContext(middleware.WithAuthContext(canceledCtx, &middleware.AuthContext{
		User: &sqlite.UserRecord{
			ID: "u-ok",
			Policy: dto.UserPolicy{
				EnableLiveTvAccess:             true,
				EnableMediaPlayback:            true,
				EnableRemoteAccess:             true,
				EnableVideoPlaybackTranscoding: true,
			},
		},
	}))
	recSeg := httptest.NewRecorder()
	mux.ServeHTTP(recSeg, reqSeg)
	if recSeg.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on canceled GetSegment, got %d", recSeg.Code)
	}

	// 6. Disabled & missing channels on /hls/master.m3u8?transcode=true
	recDis := httptest.NewRecorder()
	mux.ServeHTTP(recDis, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-disabled/hls/master.m3u8?transcode=true", nil), "u-ok", true, false))
	if recDis.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled channel, got %d", recDis.Code)
	}
	rec404 := httptest.NewRecorder()
	mux.ServeHTTP(rec404, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/missing/hls/master.m3u8?transcode=true", nil), "u-ok", true, false))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing channel, got %d", rec404.Code)
	}

	// 7. SimultaneousStreamLimit enforcement -> 429 Too Many Requests when limit is 1 and another session occupies it
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 1
	})
	recLimit := httptest.NewRecorder()
	reqLimit := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/master.m3u8?transcode=true&PlaySessionId=ps-live-overlimit", nil), "u-other", true, false)
	mux.ServeHTTP(recLimit, reqLimit)
	if recLimit.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when SimultaneousStreamLimit reached, got %d: %s", recLimit.Code, recLimit.Body.String())
	}

	// 8. Without ?transcode=true, /hls/master.m3u8 falls back to direct stream proxy
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 0
	})
	recDirect := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-direct/hls/master.m3u8", nil)
	if recDirect.Code != http.StatusOK || !strings.Contains(recDirect.Body.String(), "DIRECT_PASSTHROUGH") {
		t.Fatalf("expected direct fallback without transcode=true, got %d: %s", recDirect.Code, recDirect.Body.String())
	}

	// 9. Negative segment index -> 400; unsafe channel URL -> 400; remote denied -> 403; nil transcodeMgr on main.m3u8 -> 404
	recNegSeg := httptest.NewRecorder()
	mux.ServeHTTP(recNegSeg, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/seg-1.ts?transcode=true", nil), "u-ok", true, false))
	if recNegSeg.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on negative segment index, got %d", recNegSeg.Code)
	}

	h.mu.Lock()
	h.state.Channels = append(h.state.Channels, ChannelInfo{
		Id:        "ch-unsafe-tx",
		Name:      "Unsafe",
		Type:      "TvChannel",
		StreamUrl: "http://169.254.169.254/live.ts",
	})
	h.mu.Unlock()
	recUnsafe := httptest.NewRecorder()
	mux.ServeHTTP(recUnsafe, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-unsafe-tx/hls/master.m3u8?transcode=true", nil), "u-ok", true, false))
	if recUnsafe.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unsafe transcode url, got %d", recUnsafe.Code)
	}

	reqRemote := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/master.m3u8?transcode=true", nil)
	reqRemote.RemoteAddr = "8.8.8.8:12345"
	reqRemote = reqRemote.WithContext(middleware.WithAuthContext(context.Background(), &middleware.AuthContext{
		User: &sqlite.UserRecord{
			ID: "u-noremote",
			Policy: dto.UserPolicy{
				EnableLiveTvAccess:             true,
				EnableMediaPlayback:            true,
				EnableRemoteAccess:             false,
				EnableVideoPlaybackTranscoding: true,
			},
		},
	}))
	recRemote := httptest.NewRecorder()
	mux.ServeHTTP(recRemote, reqRemote)
	if recRemote.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when remote access disabled, got %d", recRemote.Code)
	}

	h.SetTranscodeManager(nil)
	recNoMgr := httptest.NewRecorder()
	mux.ServeHTTP(recNoMgr, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/hls/main.m3u8", nil), "u-ok", true, false))
	if recNoMgr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when transcodeMgr is nil, got %d", recNoMgr.Code)
	}
}

func TestChannelTranscode_SlotDeduplicationAndPrivateLANPolicy(t *testing.T) {
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "tuner-public", Type: "m3u", AllowPrivateNetwork: false},
		{Id: "tuner-lan", Type: "m3u", AllowPrivateNetwork: true},
	}
	h.state.Channels = []ChannelInfo{
		{
			Id:          "ch-pub",
			Name:        "Public IPTV",
			Type:        "TvChannel",
			StreamUrl:   "https://93.184.216.34/live/ch1.ts",
			TunerHostId: "tuner-public",
		},
		{
			Id:          "ch-lan",
			Name:        "LAN IPTV",
			Type:        "TvChannel",
			StreamUrl:   "http://192.168.1.50/live/ch2.ts",
			TunerHostId: "tuner-lan",
		},
	}
	h.mu.Unlock()

	withUser := func(req *http.Request, userID string) *http.Request {
		ac := &middleware.AuthContext{
			User: &sqlite.UserRecord{
				ID: userID,
				Policy: dto.UserPolicy{
					EnableLiveTvAccess:             true,
					EnableMediaPlayback:            true,
					EnableRemoteAccess:             true,
					EnableVideoPlaybackTranscoding: true,
				},
			},
		}
		return req.WithContext(middleware.WithAuthContext(context.Background(), ac))
	}

	// Verify DisallowPrivateLAN propagation in buildChannelTranscodeParams
	pubCh, _ := h.GetChannelByID("ch-pub")
	lanCh, _ := h.GetChannelByID("ch-lan")
	pubParams, _ := h.buildChannelTranscodeParams(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-pub/hls/master.m3u8?transcode=true&PlaySessionId=ps-pub", nil), "u1"), pubCh)
	if !pubParams.DisallowPrivateLAN {
		t.Fatalf("expected DisallowPrivateLAN=true for public-only tuner")
	}
	lanParams, _ := h.buildChannelTranscodeParams(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-lan/hls/master.m3u8?transcode=true&PlaySessionId=ps-lan", nil), "u1"), lanCh)
	if lanParams.DisallowPrivateLAN {
		t.Fatalf("expected DisallowPrivateLAN=false for LAN-enabled tuner")
	}

	// With SimultaneousStreamLimit=2, two transcoded LiveTV sessions must each consume exactly 1 slot (no double-counting).
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 2
	})

	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-pub/hls/master.m3u8?transcode=true&PlaySessionId=ps-slot-1", nil), "u1"))
	if rec1.Code != http.StatusOK {
		t.Fatalf("session 1 master = %d %s", rec1.Code, rec1.Body.String())
	}
	if got := mgr.TotalActiveTranscodes(); got != 1 {
		t.Fatalf("after 1 LiveTV transcode, TotalActiveTranscodes = %d, want 1", got)
	}

	// Polling main.m3u8 for session 1 reuses the same slot without double-counting
	rec1Media := httptest.NewRecorder()
	mux.ServeHTTP(rec1Media, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-pub/hls/main.m3u8?transcode=true&PlaySessionId=ps-slot-1", nil), "u1"))
	if rec1Media.Code != http.StatusOK {
		t.Fatalf("session 1 media = %d %s", rec1Media.Code, rec1Media.Body.String())
	}
	if got := mgr.TotalActiveTranscodes(); got != 1 {
		t.Fatalf("after session 1 media poll, TotalActiveTranscodes = %d, want 1", got)
	}

	// Second concurrent LiveTV transcode succeeds under limit=2
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-lan/hls/master.m3u8?transcode=true&PlaySessionId=ps-slot-2", nil), "u2"))
	if rec2.Code != http.StatusOK {
		t.Fatalf("session 2 master = %d %s", rec2.Code, rec2.Body.String())
	}
	if got := mgr.TotalActiveTranscodes(); got != 2 {
		t.Fatalf("after 2 LiveTV transcodes, TotalActiveTranscodes = %d, want 2", got)
	}

	// Third concurrent LiveTV transcode is rejected with 429
	rec3 := httptest.NewRecorder()
	mux.ServeHTTP(rec3, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-pub/hls/master.m3u8?transcode=true&PlaySessionId=ps-slot-3", nil), "u3"))
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("session 3 master = %d, want 429", rec3.Code)
	}
}

func TestChannelHLSMediaRealLivePlaylistAndSegmentServing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub requires POSIX")
	}
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	tmp := t.TempDir()
	argsLog := filepath.Join(tmp, "live_ffmpeg_args.log")
	fakeFFmpeg := filepath.Join(tmp, "fake-live-ffmpeg.sh")
	script := `#!/bin/sh
echo "$@" >> ` + argsLog + `
for last; do :; done
dir=$(dirname "$last")
printf 'LIVE_TS_SEG_0' > "$dir/seg_0.ts"
printf 'LIVE_TS_SEG_1' > "$dir/seg_1.ts"
cat > "$last" <<'EOF'
#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:0
#EXT-X-PLAYLIST-TYPE:EVENT
#EXTINF:4.000000,
seg_0.ts
#EXTINF:4.000000,
seg_1.ts
EOF
sleep 5
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.FFmpegPath = fakeFFmpeg
	})
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{{Id: "th-live", Type: "m3u", AllowPrivateNetwork: true}}
	h.state.Channels = []ChannelInfo{{
		Id:          "ch-live-real",
		Name:        "Live Real",
		Type:        "TvChannel",
		ChannelType: "TV",
		TunerHostId: "th-live",
		StreamUrl:   "https://93.184.216.34/live/real.ts",
	}}
	h.mu.Unlock()

	withUser := func(req *http.Request) *http.Request {
		ac := &middleware.AuthContext{
			User: &sqlite.UserRecord{
				ID: "u-live",
				Policy: dto.UserPolicy{
					EnableLiveTvAccess:             true,
					EnableMediaPlayback:            true,
					EnableRemoteAccess:             true,
					EnableVideoPlaybackTranscoding: true,
					EnableAudioPlaybackTranscoding: true,
				},
			},
		}
		return req.WithContext(middleware.WithAuthContext(context.Background(), ac))
	}

	recMedia := httptest.NewRecorder()
	mux.ServeHTTP(recMedia, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-live-real/hls/main.m3u8?transcode=true&PlaySessionId=ps-live-real", nil)))
	if recMedia.Code != http.StatusOK {
		t.Fatalf("expected 200 on live main.m3u8, got %d: %s", recMedia.Code, recMedia.Body.String())
	}
	body := recMedia.Body.String()
	if strings.Contains(body, "#EXT-X-ENDLIST") || strings.Contains(body, "#EXT-X-PLAYLIST-TYPE:VOD") {
		t.Fatalf("live main.m3u8 must not contain VOD or ENDLIST:\n%s", body)
	}
	if strings.Contains(body, "899.ts") || strings.Count(body, "#EXTINF:") != 2 {
		t.Fatalf("expected exactly 2 real segments instead of 900 fake future segments:\n%s", body)
	}
	if !strings.Contains(body, "hls1/main/seg_0.ts?") || !strings.Contains(body, "hls1/main/seg_1.ts?") {
		t.Fatalf("expected rewritten seg_0.ts and seg_1.ts entries:\n%s", body)
	}

	// Verify FFmpeg was launched without -ss
	argsRaw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("failed reading ffmpeg args log: %v", err)
	}
	if strings.Contains(" "+string(argsRaw)+" ", " -ss ") {
		t.Fatalf("live FFmpeg invocation must omit -ss, got: %s", string(argsRaw))
	}

	// Verify seg_0.ts URL from the rewritten playlist is served cleanly by handleChannelHLSSegment.
	recSeg := httptest.NewRecorder()
	mux.ServeHTTP(recSeg, withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-live-real/hls/hls1/main/seg_0.ts?transcode=true&PlaySessionId=ps-live-real", nil)))
	if recSeg.Code != http.StatusOK || recSeg.Body.String() != "LIVE_TS_SEG_0" {
		t.Fatalf("expected 200 LIVE_TS_SEG_0 for seg_0.ts, got %d %q", recSeg.Code, recSeg.Body.String())
	}
}

