package livetv

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestLiveTVAuditHardening_StreamLimitsAudioPolicyAndTimers(t *testing.T) {
	// 1. effectiveLiveTVStreamLimit min(globalLimit, userLimit)
	if got := effectiveLiveTVStreamLimit(0, 0); got != 0 {
		t.Fatalf("expected 0, got %d", got)
	}
	if got := effectiveLiveTVStreamLimit(5, 2); got != 2 {
		t.Fatalf("expected min(5,2)=2, got %d", got)
	}
	if got := effectiveLiveTVStreamLimit(2, 5); got != 2 {
		t.Fatalf("expected min(2,5)=2, got %d", got)
	}
	if got := effectiveLiveTVStreamLimit(0, 1); got != 1 {
		t.Fatalf("expected 1 when global unlimited and user=1, got %d", got)
	}
	if got := effectiveLiveTVStreamLimit(3, 0); got != 3 {
		t.Fatalf("expected 3 when global=3 and user unlimited, got %d", got)
	}

	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "livetv_audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	cfg := config.Default(tmp)
	cfg.SimultaneousStreamLimit = 5
	userRepo := sqlite.NewUserRepo(store)
	tcMgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer tcMgr.Close()

	h := New(store, cfg)
	defer h.Close()
	h.SetUserRepo(userRepo)
	h.SetTranscodeManager(tcMgr)

	// Users:
	// - limitUser: SimultaneousStreamLimit=1, EnableVideoPlaybackTranscoding=true, EnableAudioPlaybackTranscoding=false
	// - fullUser: SimultaneousStreamLimit=0, EnableVideoPlaybackTranscoding=true, EnableAudioPlaybackTranscoding=true
	// - adminUser: admin
	limitPol := sqlite.DefaultUserPolicy(false)
	limitPol.EnableLiveTvAccess = true
	limitPol.EnableLiveTvManagement = true
	limitPol.SimultaneousStreamLimit = 1
	limitPol.EnableVideoPlaybackTranscoding = true
	limitPol.EnableAudioPlaybackTranscoding = false
	limitUser := &sqlite.UserRecord{ID: guid.New(), Name: "limit-user", Policy: limitPol, Config: sqlite.DefaultUserConfig()}

	fullPol := sqlite.DefaultUserPolicy(false)
	fullPol.EnableLiveTvAccess = true
	fullPol.EnableVideoPlaybackTranscoding = true
	fullPol.EnableAudioPlaybackTranscoding = true
	fullUser := &sqlite.UserRecord{ID: guid.New(), Name: "full-user", Policy: fullPol, Config: sqlite.DefaultUserConfig()}

	adminUser := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	for _, u := range []*sqlite.UserRecord{limitUser, fullUser, adminUser} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UTC()
	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{{
		Id:                  "th-1",
		Type:                "m3u",
		AllowPrivateNetwork: true,
		TunerCount:          10,
	}}
	h.state.Channels = []ChannelInfo{
		{
			Id:            "ch-1",
			Name:          "Channel 1",
			Type:          "TvChannel",
			ChannelType:   "TV",
			TunerHostId:   "th-1",
			StreamUrl:     "http://192.168.1.50/ch1.ts",
			Catchup:       "default",
			CatchupSource: "http://192.168.1.50/catchup/${start}.ts",
			CatchupDays:   7,
		},
		{
			Id:            "ch-2",
			Name:          "Channel 2",
			Type:          "TvChannel",
			ChannelType:   "TV",
			TunerHostId:   "th-1",
			StreamUrl:     "http://192.168.1.50/ch2.ts",
			Catchup:       "default",
			CatchupSource: "http://192.168.1.50/catchup2/${start}.ts",
			CatchupDays:   7,
		},
	}
	h.state.Timers = []TimerInfo{
		{Id: "t-new", ChannelId: "ch-1", Name: "Pending", Status: "New", StartDate: now.Add(time.Hour), EndDate: now.Add(2 * time.Hour)},
		{Id: "t-inprog", ChannelId: "ch-1", Name: "Active", Status: "InProgress", StartDate: now.Add(-10 * time.Minute), EndDate: now.Add(50 * time.Minute)},
		{Id: "t-comp", ChannelId: "ch-1", Name: "Done", Status: "Completed", StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-time.Hour)},
		{Id: "t-fail", ChannelId: "ch-1", Name: "Fail", Status: "Failed", StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-time.Hour)},
		{Id: "t-canc", ChannelId: "ch-1", Name: "Canc", Status: "Cancelled", StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-time.Hour)},
	}
	_ = h.saveStateLocked(ctx)
	h.mu.Unlock()

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	withUser := func(req *http.Request, u *sqlite.UserRecord) *http.Request {
		return req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u, Token: "tok"}))
	}

	// 2. Per-user SimultaneousStreamLimit=1 in touchOrAcquireLiveStreamLease (even when global limit is 5!)
	reqLimit := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/Stream", nil), limitUser)
	if !h.touchOrAcquireLiveStreamLease(reqLimit, "ch-1", now.Unix(), limitUser.ID) {
		t.Fatal("expected first HLS lease to succeed for limitUser")
	}
	if h.touchOrAcquireLiveStreamLease(reqLimit, "ch-2", now.Unix(), limitUser.ID) {
		t.Fatal("expected second concurrent HLS lease to be rejected by user SimultaneousStreamLimit=1")
	}
	// Fallback uid lookup (no auth context on signed segment request) also enforces limit=1
	if h.touchOrAcquireLiveStreamLease(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-2/Stream", nil), "ch-2", now.Unix(), limitUser.ID) {
		t.Fatal("expected fallback uid lease to be rejected by user SimultaneousStreamLimit=1")
	}
	h.releaseStreamLeases()

	// 3. Per-user SimultaneousStreamLimit=1 in tryAcquireLiveStreamSlot
	rel1, ok1 := h.tryAcquireLiveStreamSlot(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/Stream?PlaySessionId=s1", nil), limitUser), "ch-1")
	if !ok1 {
		t.Fatal("expected first direct live stream slot to succeed for limitUser")
	}
	if _, ok2 := h.tryAcquireLiveStreamSlot(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-2/Stream?PlaySessionId=s2", nil), limitUser), "ch-2"); ok2 {
		t.Fatal("expected second direct live stream slot to fail for limitUser (SimultaneousStreamLimit=1)")
	}
	rel1()

	// 4. EnableAudioPlaybackTranscoding & SimultaneousStreamLimit in LiveTV channel transcode + catchup transcode
	// 4a. Non-admin with EnableAudioPlaybackTranscoding=false: omitted AudioCodec -> AudioCodec="copy" (NOT "aac")
	reqTC := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/hls/master.m3u8?transcode=true&PlaySessionId=ps-tc-1", nil), limitUser)
	reqTC.SetPathValue("Id", "ch-1")
	recTC := httptest.NewRecorder()
	_, paramsTC, _, relTC, okTC := h.prepareChannelTranscodeRequest(recTC, reqTC)
	if !okTC {
		t.Fatalf("expected channel transcode to succeed with AudioCodec=copy, got %d: %s", recTC.Code, recTC.Body.String())
	}
	if paramsTC.AudioCodec != "copy" {
		relTC()
		t.Fatalf("expected AudioCodec=copy when EnableAudioPlaybackTranscoding=false, got %q", paramsTC.AudioCodec)
	}
	// While holding slot 1, second channel transcode session hits user SimultaneousStreamLimit=1 -> 429!
	reqTC2 := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-2/hls/master.m3u8?transcode=true&PlaySessionId=ps-tc-2", nil), limitUser)
	reqTC2.SetPathValue("Id", "ch-2")
	recTC2 := httptest.NewRecorder()
	if _, _, _, _, ok2 := h.prepareChannelTranscodeRequest(recTC2, reqTC2); ok2 || recTC2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 2nd channel transcode for SimultaneousStreamLimit=1, got ok=%v code=%d", ok2, recTC2.Code)
	}
	relTC()

	// 4b. Explicit audio transcode / audio-only on channel transcode returns 403 when EnableAudioPlaybackTranscoding=false
	for _, q := range []string{
		"transcode=true&AudioCodec=aac",
		"transcode=true&VideoCodec=none",
		"transcode=true&AudioOnly=true",
	} {
		recDeny := httptest.NewRecorder()
		reqDeny := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/hls/master.m3u8?"+q, nil), limitUser)
		mux.ServeHTTP(recDeny, reqDeny)
		if recDeny.Code != http.StatusForbidden {
			t.Fatalf("channel transcode %s expected 403, got %d body=%s", q, recDeny.Code, recDeny.Body.String())
		}
	}

	// 4c. Catchup transcode: omitted AudioCodec -> AudioCodec="copy", explicit audio transcode -> 403, 2nd slot -> 429!
	startUnix := strconv.FormatInt(now.Add(-2*time.Hour).Unix(), 10)
	endUnix := strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)
	reqCU := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/Catchup?transcode=true&catchup=1&start="+startUnix+"&end="+endUnix+"&PlaySessionId=ps-cu-1", nil), limitUser)
	ch1, _ := h.GetChannelByID("ch-1")
	recCU := httptest.NewRecorder()
	_, paramsCU, _, relCU, okCU := h.prepareCatchupTranscodeSession(recCU, reqCU, ch1, "http://192.168.1.50/catchup/1.ts", now.Add(-2*time.Hour), now.Add(-time.Hour), now, true)
	if !okCU {
		t.Fatalf("expected catchup transcode to succeed, got %d: %s", recCU.Code, recCU.Body.String())
	}
	if paramsCU.AudioCodec != "copy" {
		relCU()
		t.Fatalf("expected catchup AudioCodec=copy when EnableAudioPlaybackTranscoding=false, got %q", paramsCU.AudioCodec)
	}
	reqCU2 := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-2/Catchup?transcode=true&catchup=1&start="+startUnix+"&end="+endUnix+"&PlaySessionId=ps-cu-2", nil), limitUser)
	ch2, _ := h.GetChannelByID("ch-2")
	recCU2 := httptest.NewRecorder()
	if _, _, _, _, ok2 := h.prepareCatchupTranscodeSession(recCU2, reqCU2, ch2, "http://192.168.1.50/catchup2/1.ts", now.Add(-2*time.Hour), now.Add(-time.Hour), now, true); ok2 || recCU2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 2nd catchup transcode for SimultaneousStreamLimit=1, got ok=%v code=%d", ok2, recCU2.Code)
	}
	relCU()

	for _, q := range []string{
		"transcode=true&start=" + startUnix + "&end=" + endUnix + "&AudioCodec=aac",
		"transcode=true&start=" + startUnix + "&end=" + endUnix + "&VideoCodec=none",
		"transcode=true&start=" + startUnix + "&end=" + endUnix + "&AudioOnly=true",
	} {
		recDeny := httptest.NewRecorder()
		reqDeny := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/Catchup?"+q, nil), limitUser)
		mux.ServeHTTP(recDeny, reqDeny)
		if recDeny.Code != http.StatusForbidden {
			t.Fatalf("catchup transcode %s expected 403, got %d body=%s", q, recDeny.Code, recDeny.Body.String())
		}
	}

	// User with EnableAudioPlaybackTranscoding=true still defaults to "aac"
	reqFull := withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/hls/master.m3u8?transcode=true&PlaySessionId=ps-full-1", nil), fullUser)
	paramsFull, _ := h.buildChannelTranscodeParams(reqFull, ch1)
	if paramsFull.AudioCodec != "aac" {
		t.Fatalf("expected AudioCodec=aac when EnableAudioPlaybackTranscoding=true, got %q", paramsFull.AudioCodec)
	}

	// 5. handleUpdateTimer strict state machine:
	//    - ANY update (omitted, unchanged, or changed Status) on InProgress/Completed/Failed/Cancelled -> 409 Conflict
	postTimer := func(tid string, payload map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		req := withUser(httptest.NewRequest(http.MethodPost, "/LiveTv/Timers/"+tid, bytes.NewReader(b)), adminUser)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	for _, tc := range []struct {
		id     string
		status string
	}{
		{"t-inprog", "InProgress"},
		{"t-comp", "Completed"},
		{"t-fail", "Failed"},
		{"t-canc", "Cancelled"},
	} {
		// Status omitted
		if rec := postTimer(tc.id, map[string]any{"Name": "Mutated"}); rec.Code != http.StatusConflict {
			t.Fatalf("timer %s update with omitted Status expected 409, got %d body=%s", tc.id, rec.Code, rec.Body.String())
		}
		// Status unchanged
		if rec := postTimer(tc.id, map[string]any{"Name": "Mutated", "Status": tc.status}); rec.Code != http.StatusConflict {
			t.Fatalf("timer %s update with unchanged Status expected 409, got %d body=%s", tc.id, rec.Code, rec.Body.String())
		}
		// Status changed
		if rec := postTimer(tc.id, map[string]any{"Status": "Cancelled"}); rec.Code != http.StatusConflict {
			t.Fatalf("timer %s update with changed Status expected 409, got %d body=%s", tc.id, rec.Code, rec.Body.String())
		}
	}

	// Updating "New" timer: invalid statuses -> 400 Bad Request; "", "New", "Cancelled" -> 200 OK
	for _, badStatus := range []string{"InProgress", "Completed", "Failed", "Bogus"} {
		if rec := postTimer("t-new", map[string]any{"Status": badStatus}); rec.Code != http.StatusBadRequest {
			t.Fatalf("New timer transition to %q expected 400, got %d body=%s", badStatus, rec.Code, rec.Body.String())
		}
	}
	if rec := postTimer("t-new", map[string]any{"Name": "Still Pending"}); rec.Code != http.StatusOK {
		t.Fatalf("New timer update with empty Status expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postTimer("t-new", map[string]any{"Name": "Explicit New", "Status": "New"}); rec.Code != http.StatusOK {
		t.Fatalf("New timer update with Status=New expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postTimer("t-new", map[string]any{"Status": "Cancelled"}); rec.Code != http.StatusOK {
		t.Fatalf("New timer transition to Cancelled expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	// Once Cancelled, any subsequent update -> 409 Conflict!
	if rec := postTimer("t-new", map[string]any{"Name": "After Cancel"}); rec.Code != http.StatusConflict {
		t.Fatalf("Cancelled timer subsequent update expected 409, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Per-user SimultaneousStreamLimit isolation in Live TV:
	//    User B (fullUser) holding 1 active stream MUST NOT block User A (limitUser, SimultaneousStreamLimit=1) when globalLimit=5!
	relOther, okOther := h.tryAcquireLiveStreamSlot(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/Stream?PlaySessionId=s-other", nil), fullUser), "ch-1")
	if !okOther {
		t.Fatal("expected fullUser stream slot to succeed")
	}
	relLimitA, okLimitA := h.tryAcquireLiveStreamSlot(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-2/Stream?PlaySessionId=s-lim-a", nil), limitUser), "ch-2")
	if !okLimitA {
		relOther()
		t.Fatal("expected limitUser (SimultaneousStreamLimit=1) to NOT be blocked by fullUser's active stream")
	}
	relLimitA()
	relOther()

	// 7. Stricter globalLimit=1 cannot be bypassed even when userLimit=5 > globalLimit.
	cfg.Update(func(c *config.Config) {
		c.SimultaneousStreamLimit = 1
	})
	limitPol.SimultaneousStreamLimit = 5
	if err := userRepo.UpdateUserPolicy(ctx, limitUser.ID, limitPol); err != nil {
		t.Fatal(err)
	}
	limitUser.Policy = limitPol
	relGlobal, okGlobal := h.tryAcquireLiveStreamSlot(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/Stream?PlaySessionId=s-glob-b", nil), fullUser), "ch-1")
	if !okGlobal {
		t.Fatal("expected fullUser to acquire single global slot")
	}
	if _, okBypass := h.tryAcquireLiveStreamSlot(withUser(httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-2/Stream?PlaySessionId=s-glob-a", nil), limitUser), "ch-2"); okBypass {
		relGlobal()
		t.Fatal("expected userLimit=5 to NOT bypass stricter globalLimit=1")
	}
	relGlobal()
}
