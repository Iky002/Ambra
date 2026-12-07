package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/dvr"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestBuildCatchupURL_ModesAndPlaceholders(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	start := time.Date(2026, 12, 6, 18, 0, 0, 0, loc) // 10:00:00 UTC
	end := time.Date(2026, 12, 6, 19, 30, 0, 0, loc)  // 11:30:00 UTC
	now := time.Date(2026, 12, 6, 20, 0, 0, 0, loc)   // 12:00:00 UTC

	startUnix := strconv.FormatInt(start.UTC().Unix(), 10)
	endUnix := strconv.FormatInt(end.UTC().Unix(), 10)
	nowUnix := strconv.FormatInt(now.UTC().Unix(), 10)

	t.Run("append mode with formatted placeholders and existing query", func(t *testing.T) {
		ch := &ChannelInfo{
			StreamUrl:     "http://cdn.example.com/live/ch1.m3u8?token=abc",
			Catchup:       "append",
			CatchupSource: "?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}&bu=${(b)yyyyMMddHHmmss:utc}&eu=${(eu)yyyyMMddHHmmss}&dur=${duration}",
		}
		got, err := BuildCatchupURL(ch, start, end, now)
		if err != nil {
			t.Fatalf("BuildCatchupURL: %v", err)
		}
		want := "http://cdn.example.com/live/ch1.m3u8?token=abc&playseek=20261206180000-20261206193000&bu=20261206100000&eu=20261206113000&dur=5400"
		if got != want {
			t.Fatalf("got %q\nwant %q", got, want)
		}
	})

	t.Run("default mode with unix placeholders", func(t *testing.T) {
		ch := &ChannelInfo{
			StreamUrl:     "http://cdn.example.com/live/ch1.ts",
			Catchup:       "default",
			CatchupSource: "http://archive.example.com/ch1/${start}-${end}.ts?utc=${utc}&utcend=${utcend}&ts=${timestamp}&off=${offset}",
		}
		got, err := BuildCatchupURL(ch, start, end, now)
		if err != nil {
			t.Fatalf("BuildCatchupURL: %v", err)
		}
		want := "http://archive.example.com/ch1/" + startUnix + "-" + endUnix + ".ts?utc=" + startUnix + "&utcend=" + endUnix + "&ts=" + nowUnix + "&off=7200"
		if got != want {
			t.Fatalf("got %q\nwant %q", got, want)
		}
	})

	t.Run("shift mode default query when catchup-source empty", func(t *testing.T) {
		ch := &ChannelInfo{
			StreamUrl: "http://cdn.example.com/live/ch2.ts",
			Catchup:   "shift",
		}
		got, err := BuildCatchupURL(ch, start, end, now)
		if err != nil {
			t.Fatalf("BuildCatchupURL: %v", err)
		}
		want := "http://cdn.example.com/live/ch2.ts?utc=" + startUnix + "&lutc=" + nowUnix
		if got != want {
			t.Fatalf("got %q\nwant %q", got, want)
		}
	})

	t.Run("shift mode with custom catchup-source", func(t *testing.T) {
		ch := &ChannelInfo{
			StreamUrl:     "http://cdn.example.com/live/ch2.ts",
			Catchup:       "shift",
			CatchupSource: "?start=${start}&end=${end}",
		}
		got, err := BuildCatchupURL(ch, start, end, now)
		if err != nil {
			t.Fatalf("BuildCatchupURL: %v", err)
		}
		want := "http://cdn.example.com/live/ch2.ts?start=" + startUnix + "&end=" + endUnix
		if got != want {
			t.Fatalf("got %q\nwant %q", got, want)
		}
	})

	t.Run("error cases", func(t *testing.T) {
		if _, err := BuildCatchupURL(nil, start, end, now); err == nil {
			t.Fatal("expected error for nil channel")
		}
		if _, err := BuildCatchupURL(&ChannelInfo{StreamUrl: "http://example.com/a.ts"}, start, end, now); err == nil {
			t.Fatal("expected error when catchup disabled")
		}
		if _, err := BuildCatchupURL(&ChannelInfo{Catchup: "unknown", CatchupSource: "x"}, start, end, now); err == nil {
			t.Fatal("expected error for unsupported catchup mode")
		}
		if _, err := BuildCatchupURL(&ChannelInfo{Catchup: "default"}, start, end, now); err == nil {
			t.Fatal("expected error for default mode without source")
		}
	})
}

func TestHandleChannelCatchup_ValidationSSRFStreamAndTranscode(t *testing.T) {
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	h.nowFn = func() time.Time { return fixedNow }

	var capturedQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedQuery = r.URL.RawQuery
		switch r.URL.Path {
		case "/live.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("CATCHUP_TS_BYTES"))
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n"))
		default:
			http.Error(w, "upstream err", http.StatusBadGateway)
		}
	}))
	defer upstream.Close()
	h.SetStreamClient(upstream.Client())

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "th-public", Type: "m3u", AllowPrivateNetwork: false},
	}
	h.state.Channels = []ChannelInfo{
		{
			Id:            "ch-ts",
			Name:          "Catchup TS",
			Type:          "TvChannel",
			StreamUrl:     upstream.URL + "/live.ts",
			Catchup:       "append",
			CatchupSource: "?start=${start}&end=${end}",
			CatchupDays:   3,
		},
		{
			Id:            "ch-hls",
			Name:          "Catchup HLS",
			Type:          "TvChannel",
			StreamUrl:     upstream.URL + "/live.m3u8",
			Catchup:       "shift",
			CatchupDays:   0, // defaults to 7 days
		},
		{
			Id:        "ch-nocatchup",
			Name:      "No Catchup",
			Type:      "TvChannel",
			StreamUrl: upstream.URL + "/live.ts",
		},
		{
			Id:            "ch-ssrf",
			Name:          "SSRF Catchup",
			Type:          "TvChannel",
			TunerHostId:   "th-public",
			StreamUrl:     "https://93.184.216.34/live.ts",
			Catchup:       "default",
			CatchupSource: "http://10.0.0.5/archive/${start}.ts",
		},
		{
			Id:            "ch-transcode",
			Name:          "Transcode Catchup",
			Type:          "TvChannel",
			StreamUrl:     "https://93.184.216.34/live.ts",
			Catchup:       "append",
			CatchupSource: "?start=${start}&end=${end}",
			CatchupDays:   7,
		},
	}
	h.mu.Unlock()

	startOK := fixedNow.Add(-2 * time.Hour)
	endOK := fixedNow.Add(-1 * time.Hour)

	// 1. Not found / catchup disabled / missing start / bad timestamps / out of retention window.
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/missing/Catchup?start="+strconv.FormatInt(startOK.Unix(), 10), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing channel, got %d", rec.Code)
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-nocatchup/Catchup?start="+strconv.FormatInt(startOK.Unix(), 10), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for channel without catchup, got %d", rec.Code)
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-ts/Catchup", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing start, got %d", rec.Code)
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-ts/Catchup?start=not-a-time", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid start, got %d", rec.Code)
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-ts/Catchup?start="+strconv.FormatInt(endOK.Unix(), 10)+"&end="+strconv.FormatInt(startOK.Unix(), 10), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for end <= start, got %d", rec.Code)
	}
	tooOld := fixedNow.Add(-4 * 24 * time.Hour) // ch-ts has CatchupDays=3
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-ts/Catchup?start="+tooOld.Format(time.RFC3339)+"&end="+endOK.Format(time.RFC3339), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for start older than CatchupDays=3, got %d", rec.Code)
	}
	tooOldDefault := fixedNow.Add(-8 * 24 * time.Hour) // ch-hls defaults to 7 days
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-hls/Catchup?start="+tooOldDefault.Format(time.RFC3339), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for start older than default 7 days, got %d", rec.Code)
	}

	// 2. SSRF policy enforcement (tuner host has AllowPrivateNetwork=false -> 10.0.0.5 rejected).
	h.customStreamClient = false
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-ssrf/Catchup?start="+strconv.FormatInt(startOK.Unix(), 10)+"&end="+strconv.FormatInt(endOK.Unix(), 10), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SSRF private network catchup URL, got %d: %s", rec.Code, rec.Body.String())
	}
	h.customStreamClient = true

	// 3. Direct TS catchup streaming with RFC3339 start/end.
	recTS := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-ts/Catchup?start="+startOK.Format(time.RFC3339)+"&end="+endOK.Format(time.RFC3339), nil)
	if recTS.Code != http.StatusOK {
		t.Fatalf("expected 200 for catchup TS, got %d: %s", recTS.Code, recTS.Body.String())
	}
	if recTS.Body.String() != "CATCHUP_TS_BYTES" {
		t.Fatalf("unexpected TS body: %q", recTS.Body.String())
	}
	if !strings.Contains(capturedQuery, "start="+strconv.FormatInt(startOK.Unix(), 10)) {
		t.Fatalf("expected expanded start in upstream query, got %q", capturedQuery)
	}

	// 4. HLS catchup streaming with Unix seconds start (end defaults to now) and rewritten playlist.
	recHLS := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-hls/Catchup?start="+strconv.FormatInt(startOK.Unix(), 10), nil)
	if recHLS.Code != http.StatusOK {
		t.Fatalf("expected 200 for catchup HLS, got %d: %s", recHLS.Code, recHLS.Body.String())
	}
	if !strings.Contains(recHLS.Body.String(), "#EXTM3U") || !strings.Contains(recHLS.Body.String(), "target=") {
		t.Fatalf("expected rewritten HLS playlist, got %q", recHLS.Body.String())
	}

	// 5. ?transcode=true gated by EnableVideoPlaybackTranscoding for non-admin users.
	reqNoTrans := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/Catchup?start="+strconv.FormatInt(startOK.Unix(), 10)+"&end="+strconv.FormatInt(endOK.Unix(), 10)+"&transcode=true", nil)
	reqNoTrans = reqNoTrans.WithContext(middleware.WithAuthContext(reqNoTrans.Context(), &middleware.AuthContext{
		User: &sqlite.UserRecord{
			ID: "user-no-trans",
			Policy: dto.UserPolicy{
				EnableLiveTvAccess:             true,
				EnableMediaPlayback:            true,
				EnableRemoteAccess:             true,
				EnableVideoPlaybackTranscoding: false,
			},
		},
	}))
	recNoTrans := httptest.NewRecorder()
	mux.ServeHTTP(recNoTrans, reqNoTrans)
	if recNoTrans.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when EnableVideoPlaybackTranscoding=false, got %d: %s", recNoTrans.Code, recNoTrans.Body.String())
	}

	// Admin (or user with transcoding enabled) gets HLS master playlist.
	reqTransOK := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-transcode/Catchup?start="+strconv.FormatInt(startOK.Unix(), 10)+"&end="+strconv.FormatInt(endOK.Unix(), 10)+"&transcode=true", nil)
	reqTransOK = reqTransOK.WithContext(middleware.WithAuthContext(reqTransOK.Context(), &middleware.AuthContext{
		User: &sqlite.UserRecord{
			ID:      "admin-1",
			IsAdmin: true,
			Policy: dto.UserPolicy{
				IsAdministrator:                true,
				EnableLiveTvAccess:             true,
				EnableMediaPlayback:            true,
				EnableRemoteAccess:             true,
				EnableVideoPlaybackTranscoding: true,
			},
		},
	}))
	recTransOK := httptest.NewRecorder()
	mux.ServeHTTP(recTransOK, reqTransOK)
	if recTransOK.Code != http.StatusOK || !strings.Contains(recTransOK.Body.String(), "#EXTM3U") {
		t.Fatalf("expected 200 HLS master for transcoded catchup, got %d: %s", recTransOK.Code, recTransOK.Body.String())
	}
}

func TestTunerCountEnforcement_LiveStreamsFailoverAndDVR(t *testing.T) {
	h, mux, _, _ := setupLiveTVTest(t)
	defer h.Close()

	// Block upstream on /hold.ts until we close releaseCh so we can hold an active tuner slot.
	startedCh := make(chan struct{}, 4)
	releaseCh := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		switch r.URL.Path {
		case "/hold.ts":
			_, _ = w.Write([]byte("HOLD_START"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case startedCh <- struct{}{}:
			default:
			}
			<-releaseCh
		case "/tuner2-alt.ts":
			_, _ = w.Write([]byte("FROM_TUNER2"))
		case "/ch2.ts":
			_, _ = w.Write([]byte("FROM_CH2"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	h.SetStreamClient(upstream.Client())

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "tuner-1", Type: "hdhomerun", TunerCount: 1, AllowPrivateNetwork: true},
		{Id: "tuner-2", Type: "hdhomerun", TunerCount: 1, AllowPrivateNetwork: true},
	}
	h.state.Channels = []ChannelInfo{
		{Id: "ch-a", Name: "Channel A", TvgId: "tvg-a", Type: "TvChannel", TunerHostId: "tuner-1", StreamUrl: upstream.URL + "/hold.ts"},
		{Id: "ch-b", Name: "Channel B", TvgId: "tvg-b", Type: "TvChannel", TunerHostId: "tuner-1", StreamUrl: upstream.URL + "/ch2.ts"},
		// Channel B also available on tuner-2 for failover!
		{Id: "ch-b-alt", Name: "Channel B", TvgId: "tvg-b", Type: "TvChannel", TunerHostId: "tuner-2", StreamUrl: upstream.URL + "/tuner2-alt.ts"},
		// Channel C only on tuner-1 (no failover available).
		{Id: "ch-c", Name: "Channel C", TvgId: "tvg-c", Type: "TvChannel", TunerHostId: "tuner-1", StreamUrl: upstream.URL + "/ch2.ts"},
	}
	h.mu.Unlock()

	// 1. Start a live stream on ch-a (occupies tuner-1's only slot).
	streamDone := make(chan int, 1)
	go func() {
		rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-a/Stream", nil)
		streamDone <- rec.Code
	}()
	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ch-a stream to start")
	}

	if got := h.ActiveTunerLeaseCount("tuner-1"); got != 1 {
		t.Fatalf("expected 1 active tuner-1 lease, got %d", got)
	}

	// 2. Requesting ch-c (only on tuner-1) must be rejected with 429 Too Many Requests.
	rec429 := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-c/Stream", nil)
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when tuner-1 is full and no alternate host exists, got %d: %s", rec429.Code, rec429.Body.String())
	}

	// 3. Requesting ch-b (on full tuner-1, but mirrored on tuner-2) must fail over to tuner-2!
	recFailover := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-b/Stream", nil)
	if recFailover.Code != http.StatusOK || !strings.Contains(recFailover.Body.String(), "FROM_TUNER2") {
		t.Fatalf("expected failover to tuner-2, got %d body=%q", recFailover.Code, recFailover.Body.String())
	}

	// 4. Release ch-a stream -> tuner-1 slot is freed -> ch-c succeeds!
	close(releaseCh)
	if code := <-streamDone; code != http.StatusOK {
		t.Fatalf("expected ch-a stream 200, got %d", code)
	}
	if got := h.ActiveTunerLeaseCount("tuner-1"); got != 0 {
		t.Fatalf("expected 0 active tuner-1 leases after stream ended, got %d", got)
	}

	recAfterFree := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-c/Stream", nil)
	if recAfterFree.Code != http.StatusOK {
		t.Fatalf("expected 200 for ch-c after tuner-1 slot freed, got %d", recAfterFree.Code)
	}

	// 5. DVR recording leases share TunerCount with LiveTV streams!
	now := time.Now().UTC()
	h.mu.Lock()
	h.state.Channels = []ChannelInfo{
		{Id: "ch-dvr-1", Name: "DVR 1", Type: "TvChannel", TunerHostId: "tuner-1", StreamUrl: "https://93.184.216.34/dvr1.ts"},
		{Id: "ch-dvr-2", Name: "DVR 2", Type: "TvChannel", TunerHostId: "tuner-1", StreamUrl: "https://93.184.216.34/dvr2.ts"},
	}
	h.state.Timers = []TimerInfo{
		{Id: "timer-1", ChannelId: "ch-dvr-1", Name: "Show 1", Status: "New", StartDate: now.Add(-time.Minute), EndDate: now.Add(30 * time.Minute)},
		{Id: "timer-2", ChannelId: "ch-dvr-2", Name: "Show 2", Status: "New", StartDate: now.Add(-time.Minute), EndDate: now.Add(30 * time.Minute)},
	}
	h.mu.Unlock()

	jobs, err := h.DueRecordingJobs(context.Background())
	if err != nil {
		t.Fatalf("DueRecordingJobs: %v", err)
	}
	if len(jobs) != 1 || jobs[0].TimerID != "timer-1" {
		t.Fatalf("expected only 1 DVR job dispatched (TunerCount=1), got %+v", jobs)
	}
	if got := h.ActiveTunerLeaseCount("tuner-1"); got != 1 {
		t.Fatalf("expected 1 active tuner-1 lease held by DVR, got %d", got)
	}

	// While DVR holds tuner-1's slot, a LiveTV stream on ch-dvr-2 must get 429!
	recBlockedByDVR := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-dvr-2/Stream", nil)
	if recBlockedByDVR.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 while DVR holds tuner-1 slot, got %d", recBlockedByDVR.Code)
	}

	// Finishing timer-1 releases the tuner-1 lease, allowing timer-2 to start!
	h.OnRecordingFinished(context.Background(), dvr.RecordingState{
		Job:    jobs[0],
		Status: dvr.StatusCompleted,
	})
	if got := h.ActiveTunerLeaseCount("tuner-1"); got != 0 {
		t.Fatalf("expected 0 active tuner-1 leases after OnRecordingFinished, got %d", got)
	}

	jobs2, err := h.DueRecordingJobs(context.Background())
	if err != nil || len(jobs2) != 1 || jobs2[0].TimerID != "timer-2" {
		t.Fatalf("expected timer-2 to dispatch after timer-1 released slot, got %+v err=%v", jobs2, err)
	}

	// Deleting active timer-2 also releases the tuner-1 lease!
	if !h.DeleteTimer(context.Background(), "timer-2") {
		t.Fatal("expected DeleteTimer(timer-2) to succeed")
	}
	if got := h.ActiveTunerLeaseCount("tuner-1"); got != 0 {
		t.Fatalf("expected 0 active tuner-1 leases after DeleteTimer, got %d", got)
	}
}

func TestCatchupAndTunerLeases_EdgeCases(t *testing.T) {
	// 1. Additional BuildCatchupURL & parseCatchupTimestamp edge cases.
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	start := now.Add(-1 * time.Hour)
	end := now.Add(-30 * time.Minute)

	// Implicit mode detection (empty Catchup with HTTP vs relative CatchupSource).
	if got, err := BuildCatchupURL(&ChannelInfo{StreamUrl: "http://a/live.ts", CatchupSource: "http://b/${(bu)yyyyMMddHHmmss}.ts?loc=${(b)yyyyMMdd:local}&u=${unknown}"}, start, end, now); err != nil || !strings.Contains(got, "20261206110000") || !strings.Contains(got, "${unknown}") {
		t.Fatalf("implicit default mode failed: %q err=%v", got, err)
	}
	if got, err := BuildCatchupURL(&ChannelInfo{StreamUrl: "http://a/live.ts", CatchupSource: "?s=${start}"}, start, end, now); err != nil || !strings.HasPrefix(got, "http://a/live.ts?s=") {
		t.Fatalf("implicit append mode failed: %q err=%v", got, err)
	}
	// Shift mode with full HTTP catchup-source.
	if got, err := BuildCatchupURL(&ChannelInfo{Catchup: "shift", CatchupSource: "https://archive.example.com/${start}.m3u8"}, start, end, now); err != nil || !strings.HasPrefix(got, "https://archive.example.com/") {
		t.Fatalf("shift full url failed: %q err=%v", got, err)
	}
	// Missing StreamUrl / CatchupSource errors.
	if _, err := BuildCatchupURL(&ChannelInfo{Catchup: "append", CatchupSource: "?a=1"}, start, end, now); err == nil {
		t.Fatal("expected error for append without StreamUrl")
	}
	if _, err := BuildCatchupURL(&ChannelInfo{Catchup: "append", StreamUrl: "http://a/1.ts"}, start, end, now); err == nil {
		t.Fatal("expected error for append without CatchupSource")
	}
	if _, err := BuildCatchupURL(&ChannelInfo{Catchup: "shift"}, start, end, now); err == nil {
		t.Fatal("expected error for shift without StreamUrl")
	}
	if _, err := BuildCatchupURL(&ChannelInfo{Catchup: "shift", CatchupSource: "?a=1"}, start, end, now); err == nil {
		t.Fatal("expected error for shift relative source without StreamUrl")
	}
	if _, err := parseCatchupTimestamp(""); err == nil {
		t.Fatal("expected error for empty timestamp")
	}
	if _, err := parseCatchupTimestamp("-10"); err == nil {
		t.Fatal("expected error for negative unix timestamp")
	}
	if got := expandCatchupTemplate("${duration}:${offset}", now.Add(time.Hour), start, now); got != "0:0" {
		t.Fatalf("expected negative duration/offset clamped to 0:0, got %q", got)
	}

	// 2. Tuner lease mechanics: unknown/unlimited host, shared refCount, duplicate non-shared, sliding TTL refresh & expiry.
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	if h.ActiveTunerLeaseCount("") != 0 {
		t.Fatal("expected 0 active leases for empty host")
	}
	if h.tunerCountForHost("unknown-host") != 0 {
		t.Fatal("expected 0 tuner count for unknown host")
	}
	h.releaseTunerLease("unknown-host", "k")
	h.releaseTunerLeaseRef("unknown-host", "k")
	h.releaseRecordingTunerLease("")

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "th-cap1", Type: "m3u", TunerCount: 1, AllowPrivateNetwork: true},
		{Id: "th-cap2", Type: "m3u", TunerCount: 1, AllowPrivateNetwork: true},
		{Id: "th-unlim", Type: "m3u", TunerCount: 0, AllowPrivateNetwork: true},
	}
	h.mu.Unlock()

	if h.tunerCountForHost("th-unlim") != 0 {
		t.Fatal("expected 0 tuner count for unlimited host")
	}

	// Shared refCount: 2 viewers share 1 slot, released only when both release.
	rel1, ok1 := h.tryAcquireTunerLease("th-cap1", "hub:ch1", 0, true)
	rel2, ok2 := h.tryAcquireTunerLease("th-cap1", "hub:ch1", 0, true)
	if !ok1 || !ok2 || h.ActiveTunerLeaseCount("th-cap1") != 1 {
		t.Fatalf("expected shared refCount lease ok=%v/%v count=%d", ok1, ok2, h.ActiveTunerLeaseCount("th-cap1"))
	}
	rel1()
	if h.ActiveTunerLeaseCount("th-cap1") != 1 {
		t.Fatalf("expected lease still held after 1st release, got %d", h.ActiveTunerLeaseCount("th-cap1"))
	}
	rel2()
	if h.ActiveTunerLeaseCount("th-cap1") != 0 {
		t.Fatalf("expected lease released after 2nd release, got %d", h.ActiveTunerLeaseCount("th-cap1"))
	}

	// Non-shared duplicate key and sliding TTL refresh + expiry.
	curTime := now
	h.nowFn = func() time.Time { return curTime }
	relDup1, ok := h.tryAcquireTunerLease("th-cap1", "k1", 0, false)
	if !ok {
		t.Fatal("expected k1 acquire")
	}
	relDup2, ok := h.tryAcquireTunerLease("th-cap1", "k1", 0, false)
	if !ok {
		t.Fatal("expected k1 duplicate acquire")
	}
	relDup2()
	relDup1()

	_, ok = h.tryAcquireTunerLease("th-cap1", "hls:s1", 10*time.Second, false)
	if !ok {
		t.Fatal("expected sliding lease acquire")
	}
	// Refresh same sliding key succeeds.
	_, ok = h.tryAcquireTunerLease("th-cap1", "hls:s1", 10*time.Second, false)
	if !ok {
		t.Fatal("expected sliding lease refresh")
	}
	// Different key blocked until TTL expires.
	if _, ok := h.tryAcquireTunerLease("th-cap1", "hls:s2", 10*time.Second, false); ok {
		t.Fatal("expected hls:s2 blocked while hls:s1 active")
	}
	curTime = curTime.Add(15 * time.Second)
	if _, ok := h.tryAcquireTunerLease("th-cap1", "hls:s2", 10*time.Second, false); !ok {
		t.Fatal("expected hls:s2 allowed after hls:s1 expired")
	}
	h.clearAllTunerLeases()

	// 3. Catchup handler error paths: disabled, invalid end, future start, upstream 502, sniffed HLS, transcode without mgr / 429.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			http.Error(w, "boom", http.StatusBadGateway)
		case "/sniff-hls":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\nseg0.ts\n"))
		case "/alt.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("ALT_CATCHUP"))
		}
	}))
	defer upstream.Close()
	h.SetStreamClient(upstream.Client())

	h.mu.Lock()
	h.state.Channels = []ChannelInfo{
		{Id: "ch-dis", Name: "Dis", Type: "TvChannel", Disabled: true, Catchup: "shift", StreamUrl: upstream.URL + "/alt.ts"},
		{Id: "ch-bad", Name: "Bad", Type: "TvChannel", TunerHostId: "th-cap1", Catchup: "append", CatchupSource: "?s=${start}", StreamUrl: upstream.URL + "/bad"},
		{Id: "ch-sniff", Name: "Sniff", Type: "TvChannel", TunerHostId: "th-cap1", Catchup: "append", CatchupSource: "?s=${start}", StreamUrl: upstream.URL + "/sniff-hls"},
		{Id: "ch-sniff-alt", Name: "Sniff", Type: "TvChannel", TunerHostId: "th-cap2", Catchup: "append", CatchupSource: "?s=${start}", StreamUrl: upstream.URL + "/alt.ts"},
	}
	h.mu.Unlock()

	sParam := strconv.FormatInt(start.Unix(), 10)
	eParam := strconv.FormatInt(end.Unix(), 10)

	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-dis/Catchup?start="+sParam, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled channel, got %d", rec.Code)
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-bad/Catchup?start="+sParam+"&end=invalid", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid end, got %d", rec.Code)
	}
	future := strconv.FormatInt(curTime.Add(2*time.Hour).Unix(), 10)
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-bad/Catchup?start="+future+"&end="+strconv.FormatInt(curTime.Add(3*time.Hour).Unix(), 10), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for future start, got %d", rec.Code)
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-bad/Catchup?start="+sParam+"&end="+eParam, nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for upstream error, got %d", rec.Code)
	}
	// Sniffed HLS playlist without HLS content-type.
	recSniff := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam, nil)
	if recSniff.Code != http.StatusOK || !strings.Contains(recSniff.Body.String(), "target=") {
		t.Fatalf("expected 200 rewritten sniffed HLS, got %d: %s", recSniff.Code, recSniff.Body.String())
	}
	// Catchup transcode without transcodeMgr -> 404.
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam+"&transcode=true", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when transcodeMgr nil, got %d", rec.Code)
	}
	// Hold th-cap1 slot -> ch-sniff catchup fails over to ch-sniff-alt on th-cap2!
	relHold, _ := h.tryAcquireTunerLease("th-cap1", "busy", 0, false)
	recAlt := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam, nil)
	if recAlt.Code != http.StatusOK || recAlt.Body.String() != "ALT_CATCHUP" {
		t.Fatalf("expected catchup failover to th-cap2, got %d %q", recAlt.Code, recAlt.Body.String())
	}
	// Hold both th-cap1 and th-cap2 -> catchup direct and transcode both return 429!
	relHold2, _ := h.tryAcquireTunerLease("th-cap2", "busy2", 0, false)
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when all tuner slots full on catchup, got %d", rec.Code)
	}
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam+"&transcode=true", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when all tuner slots full on catchup transcode, got %d", rec.Code)
	}
	relHold()
	relHold2()
}

