package livetv

import (
	"context"
	"encoding/json"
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
	// Sniffed HLS playlist without HLS content-type must retain sliding TTL tuner lease after manifest return.
	recSniff := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam, nil)
	if recSniff.Code != http.StatusOK || !strings.Contains(recSniff.Body.String(), "target=") {
		t.Fatalf("expected 200 rewritten sniffed HLS, got %d: %s", recSniff.Code, recSniff.Body.String())
	}
	if got := h.ActiveTunerLeaseCount("th-cap1"); got != 1 {
		t.Fatalf("expected sniffed HLS catchup to retain 1 sliding TTL tuner lease on th-cap1, got %d", got)
	}
	h.clearAllTunerLeases()
	// Catchup transcode without transcodeMgr -> 404.
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam+"&transcode=true", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when transcodeMgr nil, got %d", rec.Code)
	}
	// Hold th-cap1 slot -> ch-sniff catchup fails over to ch-sniff-alt on th-cap2!
	relHold, okHold := h.tryAcquireTunerLease("th-cap1", "busy", 0, false)
	if !okHold {
		t.Fatal("failed to hold th-cap1 slot")
	}
	recAlt := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-sniff/Catchup?start="+sParam+"&end="+eParam, nil)
	if recAlt.Code != http.StatusOK || recAlt.Body.String() != "ALT_CATCHUP" {
		t.Fatalf("expected catchup failover to th-cap2, got %d %q", recAlt.Code, recAlt.Body.String())
	}
	// Hold both th-cap1 and th-cap2 -> catchup direct and transcode both return 429!
	relHold2, okHold2 := h.tryAcquireTunerLease("th-cap2", "busy2", 0, false)
	if !okHold2 {
		t.Fatal("failed to hold th-cap2 slot")
	}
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

func TestDirectCatchupHLSSlidingLeases(t *testing.T) {
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	cfg.SimultaneousStreamLimit = 1
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	var upURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/archive.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\n" + upURL + "/seg0.ts\n"))
		case "/archive-sniff":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\n" + upURL + "/seg0.ts\n"))
		case "/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("CATCHUP-SEG-0"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	upURL = upstream.URL
	h.SetStreamClient(upstream.Client())

	fixedNow := time.Now().UTC()
	sParam := strconv.FormatInt(fixedNow.Add(-2*time.Hour).Unix(), 10)
	eParam := strconv.FormatInt(fixedNow.Add(-1*time.Hour).Unix(), 10)

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "th-m3u8", Type: "m3u", AllowPrivateNetwork: true, TunerCount: 1},
		{Id: "th-sniff", Type: "m3u", AllowPrivateNetwork: true, TunerCount: 1},
	}
	h.state.Channels = []ChannelInfo{
		{
			Id:            "ch-cu-m3u8",
			Name:          "Catchup M3U8",
			Type:          "TvChannel",
			ChannelType:   "TV",
			TunerHostId:   "th-m3u8",
			StreamUrl:     upURL + "/live.ts",
			Catchup:       "default",
			CatchupSource: upURL + "/archive.m3u8?start=${start}&end=${end}",
			CatchupDays:   7,
		},
		{
			Id:            "ch-cu-sniff",
			Name:          "Catchup Sniff",
			Type:          "TvChannel",
			ChannelType:   "TV",
			TunerHostId:   "th-sniff",
			StreamUrl:     upURL + "/live.ts",
			Catchup:       "default",
			CatchupSource: upURL + "/archive-sniff?start=${start}&end=${end}",
			CatchupDays:   7,
		},
	}
	h.mu.Unlock()

	for _, tc := range []struct {
		name        string
		channelID   string
		tunerHostID string
	}{
		{"url_pattern_m3u8", "ch-cu-m3u8", "th-m3u8"},
		{"sniffed_extm3u", "ch-cu-sniff", "th-sniff"},
	} {
		h.releaseStreamLeases()
		h.clearAllTunerLeases()

		rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/"+tc.channelID+"/Catchup?start="+sParam+"&end="+eParam, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200 on catchup manifest, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		if got := h.ActiveTunerLeaseCount(tc.tunerHostID); got != 1 {
			t.Fatalf("%s: expected sliding TTL tuner lease retained (1) after manifest return, got %d", tc.name, got)
		}
		if got := mgr.TotalActiveTranscodes(); got != 1 {
			t.Fatalf("%s: expected sliding stream lease retained (1) after manifest return, got %d", tc.name, got)
		}

		// Follow-up signed segment request refreshes the SAME tuner + stream lease without consuming a 2nd slot.
		var signedSegPath string
		for _, ln := range strings.Split(rec.Body.String(), "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "Stream?target=") {
				signedSegPath = "/LiveTv/Channels/" + tc.channelID + "/" + ln
				break
			}
		}
		if signedSegPath == "" {
			t.Fatalf("%s: missing rewritten segment URI in:\n%s", tc.name, rec.Body.String())
		}
		recSeg := doJSON(t, mux, http.MethodGet, signedSegPath, nil)
		if recSeg.Code != http.StatusOK || recSeg.Body.String() != "CATCHUP-SEG-0" {
			t.Fatalf("%s: expected 200 CATCHUP-SEG-0 reusing sliding lease, got %d %q", tc.name, recSeg.Code, recSeg.Body.String())
		}
		if got := h.ActiveTunerLeaseCount(tc.tunerHostID); got != 1 {
			t.Fatalf("%s: expected tuner lease count to stay 1 after segment refresh, got %d", tc.name, got)
		}
		if got := mgr.TotalActiveTranscodes(); got != 1 {
			t.Fatalf("%s: expected stream lease count to stay 1 after segment refresh, got %d", tc.name, got)
		}
	}
}

func TestCatchupTranscodeEndToEnd_SingleLeaseAndFailover(t *testing.T) {
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	h.nowFn = func() time.Time { return fixedNow }

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "th-c1", Type: "m3u", TunerCount: 1},
		{Id: "th-c2", Type: "m3u", TunerCount: 1},
	}
	h.state.Channels = []ChannelInfo{
		{
			Id:            "ch-cu1",
			Name:          "News HD",
			TvgId:         "news-hd",
			Type:          "TvChannel",
			TunerHostId:   "th-c1",
			StreamUrl:     "https://93.184.216.34/live/news1.ts",
			Catchup:       "append",
			CatchupSource: "?start=${start}&end=${end}",
			CatchupDays:   7,
		},
		{
			Id:            "ch-cu2",
			Name:          "News HD",
			TvgId:         "news-hd",
			Type:          "TvChannel",
			TunerHostId:   "th-c2",
			StreamUrl:     "https://93.184.216.34/live/news2.ts",
			Catchup:       "append",
			CatchupSource: "?start=${start}&end=${end}",
			CatchupDays:   7,
		},
	}
	h.mu.Unlock()

	start := fixedNow.Add(-2 * time.Hour)
	end := fixedNow.Add(-1 * time.Hour)
	sUnix := strconv.FormatInt(start.Unix(), 10)
	eUnix := strconv.FormatInt(end.Unix(), 10)

	// 1. Request Catchup?transcode=true -> master playlist points to hls/main.m3u8 with catchup=1, start, end.
	recMaster := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-cu1/Catchup?start="+sUnix+"&end="+eUnix+"&transcode=true&PlaySessionId=ps-cu1&DeviceId=dev-cu1", nil)
	if recMaster.Code != http.StatusOK {
		t.Fatalf("expected 200 for catchup transcode master, got %d: %s", recMaster.Code, recMaster.Body.String())
	}
	body := recMaster.Body.String()
	var mainRelURL string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "hls/main.m3u8?") {
			mainRelURL = line
			break
		}
	}
	if mainRelURL == "" {
		t.Fatalf("expected hls/main.m3u8?... in master playlist, got:\n%s", body)
	}
	if !strings.Contains(mainRelURL, "catchup=1") || !strings.Contains(mainRelURL, "start="+sUnix) || !strings.Contains(mainRelURL, "end="+eUnix) {
		t.Fatalf("expected catchup=1, start, end in master playlist child URL, got: %s", mainRelURL)
	}
	if got := h.ActiveTunerLeaseCount("th-c1"); got != 1 {
		t.Fatalf("expected 1 active tuner lease on th-c1 after master, got %d", got)
	}

	// 2. Follow the exact hls/main.m3u8 URL from master -> serves catchup media playlist and reuses the SAME lease (count stays 1!).
	recMedia := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-cu1/"+mainRelURL, nil)
	if recMedia.Code != http.StatusOK {
		t.Fatalf("expected 200 for catchup hls/main.m3u8, got %d: %s", recMedia.Code, recMedia.Body.String())
	}
	if !strings.Contains(recMedia.Body.String(), "catchup=1") {
		t.Fatalf("expected catchup=1 propagated into segment URLs in media playlist, got:\n%s", recMedia.Body.String())
	}
	if got := h.ActiveTunerLeaseCount("th-c1"); got != 1 {
		t.Fatalf("expected tuner lease count on th-c1 to remain 1 (no double-count), got %d", got)
	}
	// Verify registered session is catchup (ItemID="livetv-catchup-ch-cu1"), NOT live TV ("livetv-ch-cu1").
	snaps := mgr.ActiveSessions()
	foundCatchup := false
	for _, s := range snaps {
		if s.ItemID == "livetv-catchup-ch-cu1" {
			foundCatchup = true
		}
		if s.ItemID == "livetv-ch-cu1" {
			t.Fatalf("unexpected live TV session registered for catchup transcode: %+v", s)
		}
	}
	if !foundCatchup {
		t.Fatalf("expected livetv-catchup-ch-cu1 session, got %+v", snaps)
	}

	// 3. Invalid catchup=1 request on hls/main.m3u8 -> 400.
	if recBad := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-cu1/hls/main.m3u8?transcode=true&catchup=1", nil); recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for catchup=1 without start, got %d", recBad.Code)
	}

	// 4. Primary th-c1 is full (held by ps-cu1) -> new catchup transcode request fails over to ch-cu2 on th-c2!
	recFO := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-cu1/Catchup?start="+sUnix+"&end="+eUnix+"&transcode=true&PlaySessionId=ps-cu2&DeviceId=dev-cu2", nil)
	if recFO.Code != http.StatusOK {
		t.Fatalf("expected 200 on catchup transcode failover to th-c2, got %d: %s", recFO.Code, recFO.Body.String())
	}
	if got := h.ActiveTunerLeaseCount("th-c2"); got != 1 {
		t.Fatalf("expected 1 active lease on failover tuner th-c2, got %d", got)
	}
	foundAlt := false
	for _, s := range mgr.ActiveSessions() {
		if s.ItemID == "livetv-catchup-ch-cu2" {
			foundAlt = true
		}
	}
	if !foundAlt {
		t.Fatalf("expected failover session for ch-cu2, got %+v", mgr.ActiveSessions())
	}
}

func TestSignedStreamTargetBypass_RestrictedToStreamPathOnly(t *testing.T) {
	h, _, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	h.nowFn = func() time.Time { return fixedNow }

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("SIGNED_OK"))
	}))
	defer upstream.Close()
	h.SetStreamClient(upstream.Client())

	h.mu.Lock()
	h.state.Channels = []ChannelInfo{
		{
			Id:            "ch-auth",
			Name:          "Auth Channel",
			Type:          "TvChannel",
			StreamUrl:     upstream.URL + "/live.ts",
			Catchup:       "append",
			CatchupSource: "?start=${start}&end=${end}",
			CatchupDays:   7,
		},
	}
	h.mu.Unlock()

	// Mount routes with strict RequireAuth that rejects unauthenticated requests with 401.
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		RequireAuth: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test-Auth") != "ok" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
			})
		},
	})

	// Build a valid signed target query string for ch-auth.
	targetURL := upstream.URL + "/seg0.ts"
	exp := fixedNow.Add(5 * time.Minute).Unix()
	iat := fixedNow.Unix()
	sig := h.signProxyTargetWithIATUserAndTH("ch-auth", targetURL, true, iat, exp, "", "")
	signedQS := "target=" + strings.ReplaceAll(targetURL, ":", "%3A") + "&lan=1&iat=" + strconv.FormatInt(iat, 10) + "&exp=" + strconv.FormatInt(exp, 10) + "&sig=" + sig

	// 1. /Stream with valid signed target bypasses auth middleware -> 200 OK.
	reqStream := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-auth/Stream?"+signedQS, nil)
	recStream := httptest.NewRecorder()
	mux.ServeHTTP(recStream, reqStream)
	if recStream.Code != http.StatusOK {
		t.Fatalf("expected 200 for signed /Stream request, got %d: %s", recStream.Code, recStream.Body.String())
	}

	// 2. /Catchup with the same signed target MUST NOT bypass auth -> 401 Unauthorized!
	startUnix := strconv.FormatInt(fixedNow.Add(-1*time.Hour).Unix(), 10)
	reqCatchup := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-auth/Catchup?start="+startUnix+"&"+signedQS, nil)
	recCatchup := httptest.NewRecorder()
	mux.ServeHTTP(recCatchup, reqCatchup)
	if recCatchup.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for /Catchup with signed target without auth, got %d", recCatchup.Code)
	}

	// 3. /hls/master.m3u8 and /hls/main.m3u8 with the same signed target MUST NOT bypass auth -> 401!
	for _, path := range []string{
		"/LiveTv/Channels/ch-auth/hls/master.m3u8?transcode=true&" + signedQS,
		"/LiveTv/Channels/ch-auth/hls/main.m3u8?transcode=true&" + signedQS,
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("path=%s: expected 401 without auth, got %d", path, rec.Code)
		}
	}
}

func TestTunerLeaseFailoverLeaksAndCatchupBounds(t *testing.T) {
	h, mux, _, cfg := setupLiveTVTest(t)
	defer h.Close()

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	h.nowFn = func() time.Time { return fixedNow }

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("OK"))
	}))
	defer upstream.Close()
	h.SetStreamClient(upstream.Client())

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "th-p1", Type: "m3u", TunerCount: 1, AllowPrivateNetwork: false},
		{Id: "th-p2", Type: "m3u", TunerCount: 1, AllowPrivateNetwork: false},
	}
	h.state.Channels = []ChannelInfo{
		{
			Id:            "ch-main",
			Name:          "Main TV",
			TvgId:         "main-tv",
			Type:          "TvChannel",
			TunerHostId:   "th-p1",
			StreamUrl:     "https://93.184.216.34/live/main.ts",
			Catchup:       "append",
			CatchupSource: "?start=${start}&end=${end}",
			CatchupDays:   7,
		},
		{
			// Alternate on th-p2 with NO catchup config!
			Id:          "ch-alt-nocatchup",
			Name:        "Main TV",
			TvgId:       "main-tv",
			Type:        "TvChannel",
			TunerHostId: "th-p2",
			StreamUrl:   "https://93.184.216.34/live/alt.ts",
		},
		{
			Id:          "ch-unsafe-url",
			Name:        "Unsafe",
			Type:        "TvChannel",
			TunerHostId: "th-p2",
			StreamUrl:   "http://10.0.0.9/live.ts",
		},
	}
	h.mu.Unlock()

	// 1. [Medium #15] Reject end > now+5m and end-start > 24h (returning 400).
	startOK := fixedNow.Add(-2 * time.Hour)
	endFuture := fixedNow.Add(10 * time.Minute)
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-main/Catchup?start="+strconv.FormatInt(startOK.Unix(), 10)+"&end="+strconv.FormatInt(endFuture.Unix(), 10), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for end > now+5m, got %d", rec.Code)
	}
	start25h := fixedNow.Add(-25 * time.Hour)
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-main/Catchup?start="+strconv.FormatInt(start25h.Unix(), 10)+"&end="+strconv.FormatInt(fixedNow.Unix(), 10), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for catchup duration > 24h, got %d", rec.Code)
	}

	// 2. [Medium #14] Catchup direct & transcode MUST NOT fail over to alternate without catchup config (and must NOT leak th-p2 lease).
	relP1, _ := h.tryAcquireTunerLease("th-p1", "busy-p1", 0, false)
	sUnix := strconv.FormatInt(startOK.Unix(), 10)
	eUnix := strconv.FormatInt(fixedNow.Add(-1*time.Hour).Unix(), 10)
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-main/Catchup?start="+sUnix+"&end="+eUnix, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when alternate lacks catchup config, got %d", rec.Code)
	}
	if got := h.ActiveTunerLeaseCount("th-p2"); got != 0 {
		t.Fatalf("expected 0 leases on th-p2 (no leak), got %d", got)
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-main/Catchup?start="+sUnix+"&end="+eUnix+"&transcode=true", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for catchup transcode when alternate lacks catchup config, got %d", rec.Code)
	}
	if got := h.ActiveTunerLeaseCount("th-p2"); got != 0 {
		t.Fatalf("expected 0 leases on th-p2 after catchup transcode 429, got %d", got)
	}

	// 3. [Medium #14] Signed sub-target on /Stream MUST NOT fail over across tuners when th-p1 is full.
	targetURL := "https://93.184.216.34/live/seg0.ts"
	exp := fixedNow.Add(5 * time.Minute).Unix()
	iat := fixedNow.Unix()
	sig := h.signProxyTargetWithIATUserAndTH("ch-main", targetURL, false, iat, exp, "", "")
	signedQS := "target=" + strings.ReplaceAll(targetURL, ":", "%3A") + "&lan=0&iat=" + strconv.FormatInt(iat, 10) + "&exp=" + strconv.FormatInt(exp, 10) + "&sig=" + sig
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-main/Stream?"+signedQS, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for signed sub-target when primary tuner is full (no failover), got %d: %s", rec.Code, rec.Body.String())
	}
	if got := h.ActiveTunerLeaseCount("th-p2"); got != 0 {
		t.Fatalf("expected 0 leases on th-p2 for signed sub-target, got %d", got)
	}

	// 4. [Medium #14] prepareChannelTranscodeRequest validates URL BEFORE acquiring TTL tuner lease (no leak on 400).
	h.customStreamClient = false
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-unsafe-url/hls/master.m3u8?transcode=true&PlaySessionId=ps-unsafe", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsafe channel stream URL, got %d", rec.Code)
	}
	if got := h.ActiveTunerLeaseCount("th-p2"); got != 0 {
		t.Fatalf("expected 0 leases on th-p2 after 400 unsafe URL, got %d", got)
	}

	// 5. [Medium #14] prepareChannelTranscodeRequest acquires stream slot BEFORE TTL tuner lease (no leak on 429 stream limit).
	cfg.SimultaneousStreamLimit = 1
	relSlot, okSlot := mgr.TryAcquireStreamSlot(1, "other-session")
	if !okSlot {
		t.Fatal("failed to hold test stream slot")
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-alt-nocatchup/hls/master.m3u8?transcode=true&PlaySessionId=ps-limit", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when SimultaneousStreamLimit reached, got %d", rec.Code)
	}
	if got := h.ActiveTunerLeaseCount("th-p2"); got != 0 {
		t.Fatalf("expected 0 leases on th-p2 after 429 stream limit, got %d", got)
	}
	relSlot()
	cfg.SimultaneousStreamLimit = 0

	// 6. [Medium #14] Live transcode failover keys lease consistently with resolved channel (refresh keeps count=1).
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-main/hls/master.m3u8?transcode=true&PlaySessionId=ps-fo1&DeviceId=d1", nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on live transcode failover to th-p2, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, mux, http.MethodGet, "/LiveTv/Channels/ch-main/hls/main.m3u8?transcode=true&PlaySessionId=ps-fo1&DeviceId=d1", nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on follow-up main.m3u8 failover, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := h.ActiveTunerLeaseCount("th-p2"); got != 1 {
		t.Fatalf("expected consistent single lease on th-p2 after failover master+media, got %d", got)
	}
	relP1()
}

func TestLiveTVSecretRedactionTimerGuardsAndLeaseRelease(t *testing.T) {
	h, mux, st, _ := setupLiveTVTest(t)
	ctx := context.Background()
	userRepo := sqlite.NewUserRepo(st)
	h.SetUserRepo(userRepo)

	adminUser := &sqlite.UserRecord{
		ID:      "admin-red",
		Name:    "admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	viewerUser := &sqlite.UserRecord{
		ID:     "viewer-red",
		Name:   "viewer",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	viewerUser.Policy.EnableLiveTvAccess = true
	viewerUser.Policy.EnableLiveTvManagement = true
	if err := userRepo.CreateUser(ctx, adminUser); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, viewerUser); err != nil {
		t.Fatal(err)
	}
	adminAC := &middleware.AuthContext{User: adminUser}
	viewerAC := &middleware.AuthContext{User: viewerUser}

	now := time.Now().UTC()
	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{
		{Id: "th-1", Type: "m3u", TunerCount: 1},
		{Id: "th-2", Type: "m3u", TunerCount: 1},
	}
	h.state.Channels = []ChannelInfo{
		{
			Id:            "ch-sec",
			Name:          "Secret News",
			Type:          "TvChannel",
			ChannelType:   "TV",
			TunerHostId:   "th-1",
			StreamUrl:     "http://user:secretpass@192.168.1.50/live.ts?token=abc",
			BackupURLs:    []string{"http://user:backuppass@192.168.1.51/backup.ts?token=def"},
			Catchup:       "default",
			CatchupSource: "http://user:catchuppass@192.168.1.52/catchup/{start}.m3u8?token=ghi",
		},
		{
			Id:          "ch-th2",
			Name:        "Host2 Channel",
			Type:        "TvChannel",
			ChannelType: "TV",
			TunerHostId: "th-2",
			StreamUrl:   "http://192.168.1.60/live.ts",
		},
	}
	h.state.SeriesTimers = []SeriesTimerInfo{
		{Id: "st-lease", Name: "Nightly Show", ChannelId: "ch-sec"},
	}
	h.state.Timers = []TimerInfo{
		{Id: "t-inprog", ChannelId: "ch-sec", SeriesTimerId: "st-lease", Name: "Rec1", Status: "InProgress", StartDate: now.Add(-5 * time.Minute), EndDate: now.Add(55 * time.Minute)},
		{Id: "t-completed", ChannelId: "ch-sec", Name: "Done", Status: "Completed", StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-1 * time.Hour)},
		{Id: "t-failed", ChannelId: "ch-sec", Name: "Fail", Status: "Failed", StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-1 * time.Hour)},
		{Id: "t-cancelled", ChannelId: "ch-sec", Name: "Canc", Status: "Cancelled", StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-1 * time.Hour)},
		{Id: "t-conflicted", ChannelId: "ch-sec", Name: "Conf", Status: "Conflicted", StartDate: now.Add(time.Hour), EndDate: now.Add(2 * time.Hour)},
		{Id: "t-th2-inprog", ChannelId: "ch-th2", Name: "Host2Rec", Status: "InProgress", StartDate: now.Add(-5 * time.Minute), EndDate: now.Add(55 * time.Minute)},
	}
	_ = h.saveStateLocked(ctx)
	h.mu.Unlock()

	// 1. Non-admin GET /LiveTv/Channels and GET /LiveTv/Channels/{Id} MUST redact StreamUrl, BackupUrls, and CatchupSource
	recListViewer := doLiveTVAuthReq(t, mux, viewerAC, http.MethodGet, "/LiveTv/Channels", nil)
	if recListViewer.Code != http.StatusOK {
		t.Fatalf("viewer GET /LiveTv/Channels status=%d", recListViewer.Code)
	}
	var listResp dto.QueryResult[ChannelInfo]
	if err := json.Unmarshal(recListViewer.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	for _, ch := range listResp.Items {
		if ch.Id == "ch-sec" {
			if ch.StreamUrl != "" || len(ch.BackupURLs) != 0 || ch.CatchupSource != "" {
				t.Fatalf("non-admin list leaked upstream channel URLs: %+v", ch)
			}
		}
	}

	recGetViewer := doLiveTVAuthReq(t, mux, viewerAC, http.MethodGet, "/LiveTv/Channels/ch-sec", nil)
	if recGetViewer.Code != http.StatusOK {
		t.Fatalf("viewer GET /LiveTv/Channels/ch-sec status=%d", recGetViewer.Code)
	}
	var gotViewer ChannelInfo
	if err := json.Unmarshal(recGetViewer.Body.Bytes(), &gotViewer); err != nil {
		t.Fatal(err)
	}
	if gotViewer.StreamUrl != "" || len(gotViewer.BackupURLs) != 0 || gotViewer.CatchupSource != "" {
		t.Fatalf("non-admin get leaked upstream channel URLs: %+v", gotViewer)
	}

	// Admin still sees full URLs
	recGetAdmin := doLiveTVAuthReq(t, mux, adminAC, http.MethodGet, "/LiveTv/Channels/ch-sec", nil)
	var gotAdmin ChannelInfo
	if err := json.Unmarshal(recGetAdmin.Body.Bytes(), &gotAdmin); err != nil {
		t.Fatal(err)
	}
	if gotAdmin.StreamUrl == "" || len(gotAdmin.BackupURLs) != 1 || gotAdmin.CatchupSource == "" {
		t.Fatalf("admin should retain channel URLs: %+v", gotAdmin)
	}

	// 2. handleUpdateTimer rejects status mutations on terminal/InProgress timers (409) and transitions back to New (400)
	for _, tid := range []string{"t-inprog", "t-completed", "t-failed", "t-cancelled"} {
		rec := doLiveTVAuthReq(t, mux, adminAC, http.MethodPost, "/LiveTv/Timers/"+tid, map[string]any{
			"Status": "New",
		})
		if rec.Code != http.StatusConflict {
			t.Fatalf("timer %s status mutation expected 409 Conflict, got %d body=%s", tid, rec.Code, rec.Body.String())
		}
	}
	recBackToNew := doLiveTVAuthReq(t, mux, adminAC, http.MethodPost, "/LiveTv/Timers/t-conflicted", map[string]any{
		"Status": "New",
	})
	if recBackToNew.Code != http.StatusBadRequest {
		t.Fatalf("transitioning timer back to New expected 400 Bad Request, got %d body=%s", recBackToNew.Code, recBackToNew.Body.String())
	}
	// Any update on InProgress timer (even omitting Status) is rejected with 409 Conflict
	recMetaUpd := doLiveTVAuthReq(t, mux, adminAC, http.MethodPost, "/LiveTv/Timers/t-inprog", map[string]any{
		"Name": "Rec1 Updated",
	})
	if recMetaUpd.Code != http.StatusConflict {
		t.Fatalf("metadata update on InProgress timer expected 409 Conflict, got %d body=%s", recMetaUpd.Code, recMetaUpd.Body.String())
	}

	// 3. DeleteSeriesTimer releases recording tuner leases for cancelled InProgress timers
	chSec, _ := h.GetChannelByID("ch-sec")
	if _, ok := h.acquireRecordingTunerLease("t-inprog", chSec); !ok {
		t.Fatal("failed to acquire recording tuner lease for t-inprog")
	}
	if got := h.ActiveTunerLeaseCount("th-1"); got != 1 {
		t.Fatalf("expected 1 active tuner lease on th-1, got %d", got)
	}
	if !h.DeleteSeriesTimer(ctx, "st-lease") {
		t.Fatal("DeleteSeriesTimer returned false")
	}
	if got := h.ActiveTunerLeaseCount("th-1"); got != 0 {
		t.Fatalf("expected 0 active tuner leases on th-1 after DeleteSeriesTimer, got %d", got)
	}

	// 4. DeleteTunerHost releases recording tuner leases for cancelled InProgress timers
	chTh2, _ := h.GetChannelByID("ch-th2")
	if _, ok := h.acquireRecordingTunerLease("t-th2-inprog", chTh2); !ok {
		t.Fatal("failed to acquire recording tuner lease for t-th2-inprog")
	}
	if got := h.ActiveTunerLeaseCount("th-2"); got != 1 {
		t.Fatalf("expected 1 active tuner lease on th-2, got %d", got)
	}
	if !h.DeleteTunerHost(ctx, "th-2") {
		t.Fatal("DeleteTunerHost returned false")
	}
	if got := h.ActiveTunerLeaseCount("th-2"); got != 0 {
		t.Fatalf("expected 0 active tuner leases on th-2 after DeleteTunerHost, got %d", got)
	}
}



