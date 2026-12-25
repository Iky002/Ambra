package livetv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestDVRStartupRecoveryPaddingAndListingProviderValidation(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "livetv_recovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Default(tmp)
	ctx := context.Background()

	// 1. Persist custom named:livetv default padding
	padCfg, _ := json.Marshal(map[string]any{
		"PrePaddingSeconds":  90,
		"PostPaddingSeconds": 240,
	})
	if _, err := st.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)`,
		namedLiveTVConfigKey, string(padCfg), time.Now().UTC().Unix(),
	); err != nil {
		t.Fatal(err)
	}

	h := New(st, cfg)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// Seed a channel
	h.mu.Lock()
	h.state.Channels = []ChannelInfo{{
		Id: "ch-pad", Name: "Pad TV", Type: "TvChannel", ChannelType: "TV", StreamUrl: "http://example.com/live.ts",
	}}
	_ = h.saveStateLocked(ctx)
	h.mu.Unlock()

	// GET /LiveTv/Timers/Defaults uses named:livetv padding (90 / 240)
	recDef := doJSON(t, mux, http.MethodGet, "/LiveTv/Timers/Defaults", nil)
	if recDef.Code != http.StatusOK {
		t.Fatalf("GET /LiveTv/Timers/Defaults got %d", recDef.Code)
	}
	var defTimer TimerInfo
	_ = json.Unmarshal(recDef.Body.Bytes(), &defTimer)
	if defTimer.PrePaddingSeconds != 90 || defTimer.PostPaddingSeconds != 240 {
		t.Fatalf("expected named:livetv default padding 90/240, got %d/%d", defTimer.PrePaddingSeconds, defTimer.PostPaddingSeconds)
	}

	// POST /LiveTv/Timers omitting padding applies named:livetv 90/240
	now := time.Now().UTC()
	recCreate := doJSON(t, mux, http.MethodPost, "/LiveTv/Timers", map[string]any{
		"Id": "t-def", "Name": "Default Pad", "ChannelId": "ch-pad",
		"StartDate": now.Add(time.Hour), "EndDate": now.Add(2 * time.Hour),
	})
	if recCreate.Code != http.StatusOK {
		t.Fatalf("create timer default pad got %d: %s", recCreate.Code, recCreate.Body.String())
	}
	var createdDef TimerInfo
	_ = json.Unmarshal(recCreate.Body.Bytes(), &createdDef)
	if createdDef.PrePaddingSeconds != 90 || createdDef.PostPaddingSeconds != 240 {
		t.Fatalf("expected created timer padding 90/240, got %d/%d", createdDef.PrePaddingSeconds, createdDef.PostPaddingSeconds)
	}

	// Explicit 0 padding is honored
	recZero := doJSON(t, mux, http.MethodPost, "/LiveTv/Timers", map[string]any{
		"Id": "t-zero", "Name": "Zero Pad", "ChannelId": "ch-pad",
		"StartDate": now.Add(time.Hour), "EndDate": now.Add(2 * time.Hour),
		"PrePaddingSeconds": 0, "PostPaddingSeconds": 0,
	})
	if recZero.Code != http.StatusOK {
		t.Fatalf("create timer zero pad got %d: %s", recZero.Code, recZero.Body.String())
	}
	var createdZero TimerInfo
	_ = json.Unmarshal(recZero.Body.Bytes(), &createdZero)
	if createdZero.PrePaddingSeconds != 0 || createdZero.PostPaddingSeconds != 0 {
		t.Fatalf("expected explicit 0/0 padding, got %d/%d", createdZero.PrePaddingSeconds, createdZero.PostPaddingSeconds)
	}

	// 2. Reject non-XMLTV listing providers with 400
	for _, badType := range []string{"schedulesdirect", "emby", "unknown"} {
		recLP := doJSON(t, mux, http.MethodPost, "/LiveTv/ListingProviders", map[string]any{
			"Type": badType,
		})
		if recLP.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for unsupported listing provider type %q, got %d", badType, recLP.Code)
		}
	}

	// 3. Startup recovery for orphaned InProgress timers in loadState
	h.mu.Lock()
	h.state.Recordings = []RecordingInfo{{
		Id: "rec-done-1", ChannelId: "ch-pad", ProgramId: "prog-done", Name: "Done Show", Status: "Completed",
		StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-1 * time.Hour),
	}}
	h.state.Timers = []TimerInfo{
		{
			Id: "t-resume", ChannelId: "ch-pad", Name: "Resume Show", Status: "InProgress",
			StartDate: now.Add(-5 * time.Minute), EndDate: now.Add(20 * time.Minute), PostPaddingSeconds: 60,
		},
		{
			Id: "t-expired-err", ChannelId: "ch-pad", Name: "Missed Show", Status: "InProgress",
			StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-1 * time.Hour), PostPaddingSeconds: 60,
		},
		{
			Id: "t-expired-done", ChannelId: "ch-pad", ProgramId: "prog-done", Name: "Done Show", Status: "InProgress",
			StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-1 * time.Hour), PostPaddingSeconds: 60,
		},
	}
	if err := h.saveStateLocked(ctx); err != nil {
		t.Fatal(err)
	}
	h.mu.Unlock()

	recovered := New(st, cfg)
	statusByID := make(map[string]string)
	for _, tm := range recovered.state.Timers {
		statusByID[tm.Id] = tm.Status
	}
	if statusByID["t-resume"] != "New" {
		t.Fatalf("expected in-window orphaned timer to recover to New, got %q", statusByID["t-resume"])
	}
	if statusByID["t-expired-err"] != "Error" {
		t.Fatalf("expected past-window orphaned timer without recording to become Error, got %q", statusByID["t-expired-err"])
	}
	if statusByID["t-expired-done"] != "Completed" {
		t.Fatalf("expected past-window orphaned timer with recording to become Completed, got %q", statusByID["t-expired-done"])
	}
}

func TestLiveTVHeadShortCircuitFailoverAndNonAdminPlaySessionStop(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "livetv_hls_head.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.Default(tmp)
	cfg.SimultaneousStreamLimit = 1
	tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer tcMgr.Close()

	userRepo := sqlite.NewUserRepo(st)
	viewerPol := sqlite.DefaultUserPolicy(false)
	viewerPol.EnableVideoPlaybackTranscoding = true
	viewerPol.EnableAudioPlaybackTranscoding = true
	viewer := &sqlite.UserRecord{
		ID:     "user-live-1",
		Name:   "viewer",
		Policy: viewerPol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(context.Background(), viewer); err != nil {
		t.Fatal(err)
	}

	h := New(st, cfg)
	h.SetUserRepo(userRepo)
	h.SetTranscodeManager(tcMgr)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "th-1", Type: "m3u", TunerCount: 1, AllowPrivateNetwork: true},
		{Id: "th-2", Type: "m3u", TunerCount: 1, AllowPrivateNetwork: true},
	}
	h.state.Channels = []ChannelInfo{
		{Id: "ch-primary", Name: "News HD", TvgId: "news.hd", TunerHostId: "th-1", StreamUrl: "http://192.168.1.10/primary.ts"},
		{Id: "ch-backup", Name: "News HD", TvgId: "news.hd", TunerHostId: "th-2", StreamUrl: "http://192.168.1.11/backup.ts"},
	}
	h.mu.Unlock()

	userAC := &middleware.AuthContext{User: viewer}
	doReq := func(method, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), userAC))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. HEAD on master.m3u8, main.m3u8, and segment .ts must return 200, empty body, and NOT acquire leases/slots/sessions!
	for _, ep := range []string{
		"/LiveTv/Channels/ch-primary/hls/master.m3u8?transcode=true&PlaySessionId=ps-head-1",
		"/LiveTv/Channels/ch-primary/hls/main.m3u8?transcode=true&PlaySessionId=ps-head-1",
		"/LiveTv/Channels/ch-primary/hls/hls1/main/0.ts?transcode=true&PlaySessionId=ps-head-1",
	} {
		rec := doReq(http.MethodHead, ep)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD %s got %d body=%s", ep, rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD %s expected empty body, got %d bytes", ep, rec.Body.Len())
		}
	}
	if got := h.ActiveTunerLeaseCount("th-1"); got != 0 {
		t.Fatalf("expected 0 tuner leases after HEAD probes, got %d", got)
	}
	if got := len(tcMgr.ActiveSessions()); got != 0 {
		t.Fatalf("expected 0 registered transcode sessions after HEAD probes, got %d", got)
	}
	if got := tcMgr.TotalActiveTranscodes(); got != 0 {
		t.Fatalf("expected 0 active stream slots after HEAD probes, got %d", got)
	}

	// 2. Occupy th-1 tuner slot so GET /LiveTv/Channels/ch-primary/hls/main.m3u8 fails over to ch-backup and emits ../../ch-backup/hls/hls1/main/
	relBusy, ok := h.tryAcquireTunerLease("th-1", "busy-slot", 0, false)
	if !ok {
		t.Fatal("failed to acquire busy slot on th-1")
	}
	defer relBusy()

	recMedia := doReq(http.MethodGet, "/LiveTv/Channels/ch-primary/hls/main.m3u8?transcode=true&PlaySessionId=ps-fo-live")
	if recMedia.Code != http.StatusOK {
		t.Fatalf("GET failover main.m3u8 got %d: %s", recMedia.Code, recMedia.Body.String())
	}
	if !strings.Contains(recMedia.Body.String(), "../../ch-backup/hls/hls1/main/") {
		t.Fatalf("expected failover media playlist to route segments to ch-backup, got:\n%s", recMedia.Body.String())
	}

	// 3. Non-admin session is scoped and stoppable via StopSessionsScoped (both scoped and raw query PS).
	active := tcMgr.ActiveSessions()
	if len(active) != 1 || active[0].PlaySessionID != "userlive1:ps-fo-live" {
		t.Fatalf("expected user-scoped PlaySessionID on LiveTV session, got %+v", active)
	}
	if stopped := tcMgr.StopSessionsScoped("userlive1", "userlive1:ps-fo-live", "", false); stopped != 1 {
		t.Fatalf("expected non-admin StopSessionsScoped to stop LiveTV session, got %d", stopped)
	}
}

func TestSniffedHLSNonM3U8ChannelPromotesLeasesToTTL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/channel1":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"))
		case "/live/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("TS-SEGMENT-BYTES"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	for _, useHub := range []bool{true, false} {
		name := "direct"
		if useHub {
			name = "multiplexed"
		}
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			st, err := sqlite.Open(filepath.Join(tmp, "sniff_"+name+".db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			cfg := config.Default(tmp)
			cfg.SimultaneousStreamLimit = 1
			tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
			defer tcMgr.Close()

			h := New(st, cfg)
			h.SetTranscodeManager(tcMgr)
			h.SetStreamClient(upstream.Client())
			if !useHub {
				h.streamHub = nil
			}
			mux := http.NewServeMux()
			h.RegisterRoutes(mux, AuthFuncs{})

			h.mu.Lock()
			h.state.TunerHosts = []TunerHostInfo{{Id: "th-sniff", Type: "m3u", TunerCount: 1, AllowPrivateNetwork: true}}
			h.state.Channels = []ChannelInfo{{
				Id: "ch-sniff", Name: "Sniff HLS", TunerHostId: "th-sniff", StreamUrl: upstream.URL + "/live/channel1",
			}}
			h.mu.Unlock()

			// Request non-.m3u8 URL that returns #EXTM3U body
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-sniff/Stream", nil))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "target=") {
				t.Fatalf("expected rewritten HLS playlist, got %d:\n%s", rec.Code, rec.Body.String())
			}

			// After returning the playlist, BOTH the tuner lease AND the simultaneous stream lease must have been promoted to sliding TTL!
			if got := h.ActiveTunerLeaseCount("th-sniff"); got != 1 {
				t.Fatalf("expected promoted TTL tuner lease count=1 after sniffed HLS response, got %d", got)
			}
			if got := tcMgr.TotalActiveTranscodes(); got != 1 {
				t.Fatalf("expected promoted TTL simultaneous stream lease count=1, got %d", got)
			}

			// Extract rewritten segment URL and fetch it -> must reuse promoted leases without 429!
			var segPath string
			for _, line := range strings.Split(rec.Body.String(), "\n") {
				line = strings.TrimSpace(line)
				if strings.Contains(line, "target=") {
					segPath = line
					break
				}
			}
			if segPath == "" {
				t.Fatalf("failed to locate rewritten segment URI in:\n%s", rec.Body.String())
			}
			if !strings.HasPrefix(segPath, "/") {
				segPath = "/LiveTv/Channels/ch-sniff/" + segPath
			}
			recSeg := httptest.NewRecorder()
			mux.ServeHTTP(recSeg, httptest.NewRequest(http.MethodGet, segPath, nil))
			if recSeg.Code != http.StatusOK || recSeg.Body.String() != "TS-SEGMENT-BYTES" {
				t.Fatalf("expected sub-target segment fetch to reuse promoted leases, got %d body=%q", recSeg.Code, recSeg.Body.String())
			}
		})
	}
}
