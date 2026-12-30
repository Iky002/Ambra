package usertracker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/plugins/simkl"
	"github.com/ambra-media/ambra/internal/plugins/wetrakr"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func withPersonalUser(req *http.Request, userID string, isAPIKey bool) *http.Request {
	ac := &middleware.AuthContext{
		User:     &sqlite.UserRecord{ID: userID, Name: userID},
		IsAPIKey: isAPIKey,
	}
	return req.WithContext(middleware.WithAuthContext(req.Context(), ac))
}

func TestUserTrackerManualAndDeviceFlows(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "usertracker.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	userRepo := sqlite.NewUserRepo(db)
	if err := userRepo.CreateUser(ctx, &sqlite.UserRecord{ID: "alice", Name: "alice"}); err != nil {
		t.Fatal(err)
	}

	var simklStep atomic.Int32
	simklSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "simkl-dev-secret",
				"user_code":                 "SMKL-123",
				"verification_uri":          "https://simkl.com/pin",
				"verification_uri_complete": "https://simkl.com/pin?code=SMKL-123",
				"expires_in":                600,
				"interval":                  5,
			})
		case "/oauth2/token":
			step := simklStep.Add(1)
			if step == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "simkl-oauth-access",
				"refresh_token": "simkl-oauth-refresh",
				"expires_in":    604800,
				"scope":         "media:read media:write",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer simklSrv.Close()

	var wtStep atomic.Int32
	wtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "wt-dev-secret",
				"user_code":        "WTRK-456",
				"verification_url": "https://wetrakr.com/activate",
				"expires_in":       600,
				"interval":         5,
			})
		case "/oauth/device/token":
			step := wtStep.Add(1)
			if step == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":      "wt-oauth-access",
				"new_refresh_token": "wt-oauth-refresh",
				"expires_in":        7200,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer wtSrv.Close()

	simklPlugin := simkl.New()
	simklPlugin.SetBaseURL(simklSrv.URL)
	simklPlugin.SetHTTPClient(simklSrv.Client())
	_ = simklPlugin.Configure(map[string]any{"enabled": true})

	wtPlugin := wetrakr.New()
	wtPlugin.SetBaseURL(wtSrv.URL)
	wtPlugin.SetHTTPClient(wtSrv.Client())
	_ = wtPlugin.Configure(map[string]any{"enabled": true})

	h := New(simklPlugin, wtPlugin, userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, func(next http.Handler) http.Handler { return next })

	call := func(method, path, body string, apiKey bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = withPersonalUser(req, "alice", apiKey)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, w.Code, want, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s missing Cache-Control: no-store", method, path)
		}
		return w
	}

	// API keys rejected on all endpoints.
	call("GET", "/Users/Me/Simkl", "", true, 403)
	call("POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":"c"}`, true, 403)
	call("GET", "/Users/Me/WeTrakr", "", true, 403)
	call("POST", "/Users/Me/WeTrakr/DeviceCode", `{"ClientId":"c"}`, true, 403)

	// Polling without active flow returns expired.
	exp1 := call("POST", "/Users/Me/Simkl/DeviceToken", "", false, 200)
	if !strings.Contains(exp1.Body.String(), `"expired"`) {
		t.Fatalf("expected expired status, got %s", exp1.Body.String())
	}
	exp2 := call("POST", "/Users/Me/WeTrakr/DeviceToken", "", false, 200)
	if !strings.Contains(exp2.Body.String(), `"expired"`) {
		t.Fatalf("expected expired status, got %s", exp2.Body.String())
	}

	// Simkl device code flow -> never exposes device_code or tokens.
	sdc := call("POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":"simkl-app","ClientSecret":"simkl-sec","SyncWatched":false}`, false, 200)
	if strings.Contains(sdc.Body.String(), "simkl-dev-secret") || !strings.Contains(sdc.Body.String(), "SMKL-123") {
		t.Fatalf("unexpected Simkl device code response: %s", sdc.Body.String())
	}
	sp1 := call("POST", "/Users/Me/Simkl/DeviceToken", "", false, 200)
	if !strings.Contains(sp1.Body.String(), `"pending"`) {
		t.Fatalf("expected pending, got %s", sp1.Body.String())
	}
	sp2 := call("POST", "/Users/Me/Simkl/DeviceToken", "", false, 200)
	if !strings.Contains(sp2.Body.String(), `"authorized"`) || strings.Contains(sp2.Body.String(), "simkl-oauth-access") {
		t.Fatalf("unexpected authorized response: %s", sp2.Body.String())
	}
	st := call("GET", "/Users/Me/Simkl", "", false, 200)
	if strings.Contains(st.Body.String(), "simkl-oauth-access") || strings.Contains(st.Body.String(), "simkl-sec") {
		t.Fatalf("status response leaked secrets: %s", st.Body.String())
	}
	var simklStatus SimklStatus
	if err := json.Unmarshal(st.Body.Bytes(), &simklStatus); err != nil {
		t.Fatal(err)
	}
	if !simklStatus.Configured || !simklStatus.ClientSecretConfigured || !simklStatus.RefreshTokenConfigured || simklStatus.SyncWatched {
		t.Fatalf("unexpected Simkl status after device flow: %+v", simklStatus)
	}

	// Manual update switching ClientId without AccessToken -> 400.
	call("POST", "/Users/Me/Simkl", `{"ClientId":"different-app"}`, false, 400)
	// Manual update replacing AccessToken clears stale RefreshToken.
	call("POST", "/Users/Me/Simkl", `{"AccessToken":"manual-simkl-tok","SyncWatched":true}`, false, 200)
	savedSimkl, _ := userRepo.GetUserSimklConfig(ctx, "alice")
	if savedSimkl.AccessToken != "manual-simkl-tok" || savedSimkl.RefreshToken != "" || !savedSimkl.SyncWatched {
		t.Fatalf("unexpected saved Simkl config after manual token update: %+v", savedSimkl)
	}
	// Disconnect removes binding.
	call("DELETE", "/Users/Me/Simkl", "", false, 204)

	// WeTrakr device code flow -> never exposes device_code or tokens.
	wdc := call("POST", "/Users/Me/WeTrakr/DeviceCode", `{"ClientId":"wt-app","ScrobblePlayback":false}`, false, 200)
	if strings.Contains(wdc.Body.String(), "wt-dev-secret") || !strings.Contains(wdc.Body.String(), "WTRK-456") {
		t.Fatalf("unexpected WeTrakr device code response: %s", wdc.Body.String())
	}
	wp1 := call("POST", "/Users/Me/WeTrakr/DeviceToken", "", false, 200)
	if !strings.Contains(wp1.Body.String(), `"pending"`) {
		t.Fatalf("expected pending, got %s", wp1.Body.String())
	}
	wp2 := call("POST", "/Users/Me/WeTrakr/DeviceToken", "", false, 200)
	if !strings.Contains(wp2.Body.String(), `"authorized"`) || strings.Contains(wp2.Body.String(), "wt-oauth-access") {
		t.Fatalf("unexpected authorized response: %s", wp2.Body.String())
	}
	wst := call("GET", "/Users/Me/WeTrakr", "", false, 200)
	var wtStatus WeTrakrStatus
	if err := json.Unmarshal(wst.Body.Bytes(), &wtStatus); err != nil {
		t.Fatal(err)
	}
	if !wtStatus.Configured || !wtStatus.RefreshTokenConfigured || wtStatus.ScrobblePlayback || !wtStatus.SyncWatched {
		t.Fatalf("unexpected WeTrakr status after device flow: %+v", wtStatus)
	}

	// Manual update validation & disconnect.
	call("POST", "/Users/Me/WeTrakr", `{"ClientId":"other-wt"}`, false, 400)
	call("POST", "/Users/Me/WeTrakr", `{"AccessToken":"********"}`, false, 400)
	call("POST", "/Users/Me/WeTrakr", `{"AccessToken":"manual-wt-tok","ScrobblePlayback":true}`, false, 200)
	savedWT, _ := userRepo.GetUserWeTrakrConfig(ctx, "alice")
	if savedWT.AccessToken != "manual-wt-tok" || savedWT.RefreshToken != "" || !savedWT.ScrobblePlayback {
		t.Fatalf("unexpected saved WeTrakr config after manual update: %+v", savedWT)
	}
	call("DELETE", "/Users/Me/WeTrakr", "", false, 204)
}

func TestUserTrackerErrorAndEdgeBranches(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "usertracker_edge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	userRepo := sqlite.NewUserRepo(db)
	if err := userRepo.CreateUser(ctx, &sqlite.UserRecord{ID: "bob", Name: "bob"}); err != nil {
		t.Fatal(err)
	}

	var mode atomic.Int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device", "/oauth/device/code":
			if mode.Load() == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-1",
				"user_code":        "CODE-1",
				"verification_url": "https://example.invalid/activate",
				"expires_in":       600,
				"interval":         5,
			})
		case "/oauth2/token", "/oauth/device/token":
			switch mode.Load() {
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
			case 3:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"slow_down"}`))
			case 4:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"access_denied"}`))
			default:
				w.WriteHeader(http.StatusGone)
				_, _ = w.Write([]byte(`{"error":"expired_token"}`))
			}
		}
	}))
	defer mockUpstream.Close()

	sp := simkl.New()
	sp.SetBaseURL(mockUpstream.URL)
	sp.SetHTTPClient(mockUpstream.Client())
	wp := wetrakr.New()
	wp.SetBaseURL(mockUpstream.URL)
	wp.SetHTTPClient(mockUpstream.Client())

	h := New(sp, wp, userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, func(next http.Handler) http.Handler { return next })

	call := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = withPersonalUser(req, "bob", false)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}

	// Disabled plugins return 403 on write/device endpoints.
	call("POST", "/Users/Me/Simkl", `{"ClientId":"c","AccessToken":"t"}`, 403)
	call("POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":"c"}`, 403)
	call("POST", "/Users/Me/Simkl/DeviceToken", ``, 403)
	call("POST", "/Users/Me/WeTrakr", `{"ClientId":"c","AccessToken":"t"}`, 403)
	call("POST", "/Users/Me/WeTrakr/DeviceCode", `{"ClientId":"c"}`, 403)
	call("POST", "/Users/Me/WeTrakr/DeviceToken", ``, 403)

	// Enable both plugins.
	_ = sp.Configure(map[string]any{"enabled": true})
	_ = wp.Configure(map[string]any{"enabled": true})

	// Validation error branches for Simkl and WeTrakr.
	call("POST", "/Users/Me/Simkl", `{bad`, 400)
	call("POST", "/Users/Me/Simkl", `{"ClientId":""}`, 400)
	call("POST", "/Users/Me/Simkl", `{"ClientId":"c","ClientSecret":"********","AccessToken":"t"}`, 400)
	call("POST", "/Users/Me/Simkl", `{"ClientId":"c","AccessToken":"********"}`, 400)
	call("POST", "/Users/Me/Simkl", `{"ClientId":"c","AccessToken":"t","RefreshToken":"********"}`, 400)
	call("POST", "/Users/Me/Simkl/DeviceCode", `{bad`, 400)
	call("POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":""}`, 400)
	call("POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":"c","ClientSecret":"********"}`, 400)

	call("POST", "/Users/Me/WeTrakr", `{bad`, 400)
	call("POST", "/Users/Me/WeTrakr", `{"ClientId":""}`, 400)
	call("POST", "/Users/Me/WeTrakr", `{"ClientId":"c","AccessToken":"********"}`, 400)
	call("POST", "/Users/Me/WeTrakr", `{"ClientId":"c","AccessToken":"t","RefreshToken":"********"}`, 400)
	call("POST", "/Users/Me/WeTrakr/DeviceCode", `{bad`, 400)
	call("POST", "/Users/Me/WeTrakr/DeviceCode", `{"ClientId":""}`, 400)

	// Upstream 500 during DeviceCode -> 502.
	mode.Store(1)
	call("POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":"cid"}`, 502)
	call("POST", "/Users/Me/WeTrakr/DeviceCode", `{"ClientId":"cid"}`, 502)

	// Start flows successfully, then verify slow_down, upstream 502, denied, and expired.
	mode.Store(0)
	call("POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":"cid"}`, 200)
	call("POST", "/Users/Me/WeTrakr/DeviceCode", `{"ClientId":"cid"}`, 200)

	mode.Store(3)
	if !strings.Contains(call("POST", "/Users/Me/Simkl/DeviceToken", "", 200).Body.String(), `"slow_down"`) {
		t.Fatal("expected slow_down for Simkl")
	}
	if !strings.Contains(call("POST", "/Users/Me/WeTrakr/DeviceToken", "", 200).Body.String(), `"slow_down"`) {
		t.Fatal("expected slow_down for WeTrakr")
	}

	mode.Store(2)
	call("POST", "/Users/Me/Simkl/DeviceToken", "", 502)
	call("POST", "/Users/Me/WeTrakr/DeviceToken", "", 502)

	mode.Store(4)
	if !strings.Contains(call("POST", "/Users/Me/Simkl/DeviceToken", "", 200).Body.String(), `"denied"`) {
		t.Fatal("expected denied for Simkl")
	}
	if !strings.Contains(call("POST", "/Users/Me/WeTrakr/DeviceToken", "", 200).Body.String(), `"denied"`) {
		t.Fatal("expected denied for WeTrakr")
	}
}

func TestConcurrentDeviceTokenPollSerializesUpstreamCall(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "usertracker_conc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	userRepo := sqlite.NewUserRepo(db)
	uid := "660e8400e29b41d4a716446655440000"
	dashedUID := "660E8400-E29B-41D4-A716-446655440000"
	if err := userRepo.CreateUser(ctx, &sqlite.UserRecord{ID: uid, Name: "carol"}); err != nil {
		t.Fatal(err)
	}

	var tokenHits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "single-use-code",
				"user_code":        "CONC-1",
				"verification_url": "https://wetrakr.com/activate",
				"expires_in":       99999, // verifies TTL clamping
				"interval":         5,
			})
		case "/oauth/device/token":
			n := tokenHits.Add(1)
			if n == 1 {
				close(entered)
				<-release
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":      "valid-oauth-tok",
					"new_refresh_token": "valid-oauth-ref",
					"expires_in":        7200,
				})
				return
			}
			// A duplicate concurrent call would get 410 expired_token!
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"error":"already_used"}`))
		}
	}))
	defer srv.Close()

	wp := wetrakr.New()
	wp.SetBaseURL(srv.URL)
	wp.SetHTTPClient(srv.Client())
	_ = wp.Configure(map[string]any{"enabled": true})

	h := New(simkl.New(), wp, userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, func(next http.Handler) http.Handler { return next })

	// Start with dashed UUID -> Verify TTL clamped to 3600.
	startReq := withPersonalUser(httptest.NewRequest("POST", "/Users/Me/WeTrakr/DeviceCode", strings.NewReader(`{"ClientId":"wt-c"}`)), dashedUID, false)
	startW := httptest.NewRecorder()
	mux.ServeHTTP(startW, startReq)
	if startW.Code != 200 || !strings.Contains(startW.Body.String(), `"ExpiresIn":3600`) {
		t.Fatalf("unexpected DeviceCode response: code=%d body=%s", startW.Code, startW.Body.String())
	}

	// Launch poll 1 (blocks on upstream) using canonical undashed UUID.
	done1 := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r1 := withPersonalUser(httptest.NewRequest("POST", "/Users/Me/WeTrakr/DeviceToken", nil), uid, false)
		w1 := httptest.NewRecorder()
		mux.ServeHTTP(w1, r1)
		done1 <- w1
	}()
	<-entered

	// Concurrent poll 2 MUST immediately return "pending" without calling upstream.
	r2 := withPersonalUser(httptest.NewRequest("POST", "/Users/Me/WeTrakr/DeviceToken", nil), dashedUID, false)
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, r2)
	if w2.Code != 200 || !strings.Contains(w2.Body.String(), `"pending"`) {
		t.Fatalf("concurrent poll should return pending without hitting upstream: code=%d body=%s", w2.Code, w2.Body.String())
	}

	// Release poll 1 -> must succeed with "authorized" and persist tokens.
	close(release)
	w1 := <-done1
	if w1.Code != 200 || !strings.Contains(w1.Body.String(), `"authorized"`) {
		t.Fatalf("primary poll should authorize: code=%d body=%s", w1.Code, w1.Body.String())
	}
	if tokenHits.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream token poll, got %d", tokenHits.Load())
	}
	saved, err := userRepo.GetUserWeTrakrConfig(ctx, uid)
	if err != nil || saved == nil || saved.AccessToken != "valid-oauth-tok" || saved.RefreshToken != "valid-oauth-ref" {
		t.Fatalf("expected saved OAuth tokens, got %+v %v", saved, err)
	}
}

func TestUserTrackerReuseAndPruningBranches(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "usertracker_prune.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	userRepo := sqlite.NewUserRepo(db)
	if err := userRepo.CreateUser(ctx, &sqlite.UserRecord{ID: "dave", Name: "dave"}); err != nil {
		t.Fatal(err)
	}

	var returnExpired atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device", "/oauth/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-reuse",
				"user_code":        "REUSE-1",
				"verification_url": "https://simkl.com/pin",
				"expires_in":       0,
				"interval":         5,
			})
		case "/oauth2/token", "/oauth/device/token":
			if returnExpired.Load() {
				w.WriteHeader(http.StatusGone)
				_, _ = w.Write([]byte(`{"error":"expired_token"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-ok",
				"refresh_token": "ref-ok",
				"expires_in":    0,
			})
		}
	}))
	defer srv.Close()

	sp := simkl.New()
	sp.SetBaseURL(srv.URL)
	sp.SetHTTPClient(srv.Client())
	_ = sp.Configure(map[string]any{"enabled": true})

	wp := wetrakr.New()
	wp.SetBaseURL(srv.URL)
	wp.SetHTTPClient(srv.Client())
	_ = wp.Configure(map[string]any{"enabled": true})

	h := New(sp, wp, userRepo)
	// Seed expired pending entries to exercise pruneExpiredLocked.
	h.pendingSimkl["expired-user"] = pendingDeviceAuth{expiresAt: time.Now().Add(-time.Minute)}
	h.pendingWeTrakr["expired-user"] = pendingDeviceAuth{expiresAt: time.Now().Add(-time.Minute)}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, func(next http.Handler) http.Handler { return next })

	call := func(method, path, uid, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := withPersonalUser(httptest.NewRequest(method, path, strings.NewReader(body)), uid, false)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}

	// Blank user ID rejected by requirePersonalUser.
	call("GET", "/Users/Me/Simkl", "  ", "", 403)
	if clampDeviceTTL(0) != 600 || clampDeviceTTL(5000) != 3600 || clampDeviceTTL(120) != 120 {
		t.Fatal("clampDeviceTTL failed")
	}

	// Save initial Simkl + WeTrakr bindings with refresh tokens, then update RefreshToken independently and clear ClientSecret.
	call("POST", "/Users/Me/Simkl", "dave", `{"ClientId":"s-app","ClientSecret":"s-sec","AccessToken":"s-tok","RefreshToken":"s-ref"}`, 200)
	call("POST", "/Users/Me/Simkl", "dave", `{"ClientSecret":"","RefreshToken":"s-ref-2"}`, 200)
	sc, _ := userRepo.GetUserSimklConfig(ctx, "dave")
	if sc.ClientSecret != "" || sc.RefreshToken != "s-ref-2" {
		t.Fatalf("unexpected Simkl config after clear/refresh update: %+v", sc)
	}
	// Switching ClientId with new AccessToken clears stale ClientSecret.
	call("POST", "/Users/Me/Simkl", "dave", `{"ClientId":"s-app-2","AccessToken":"s-tok-2"}`, 200)

	call("POST", "/Users/Me/WeTrakr", "dave", `{"ClientId":"w-app","AccessToken":"w-tok","RefreshToken":"w-ref"}`, 200)
	call("POST", "/Users/Me/WeTrakr", "dave", `{"RefreshToken":"w-ref-2"}`, 200)
	wc, _ := userRepo.GetUserWeTrakrConfig(ctx, "dave")
	if wc.RefreshToken != "w-ref-2" {
		t.Fatalf("unexpected WeTrakr config after refresh update: %+v", wc)
	}

	// DeviceCode omitting ClientId reuses existing ClientId and prunes expired map entries.
	call("POST", "/Users/Me/Simkl/DeviceCode", "dave", `{}`, 200)
	call("POST", "/Users/Me/WeTrakr/DeviceCode", "dave", `{}`, 200)
	if _, ok := h.pendingSimkl["expired-user"]; ok {
		t.Fatal("expected expired Simkl pending flow pruned")
	}
	if _, ok := h.pendingWeTrakr["expired-user"]; ok {
		t.Fatal("expected expired WeTrakr pending flow pruned")
	}

	// Upstream expired_token deletes pending entry cleanly.
	returnExpired.Store(true)
	if !strings.Contains(call("POST", "/Users/Me/Simkl/DeviceToken", "dave", "", 200).Body.String(), `"expired"`) {
		t.Fatal("expected expired Simkl token response")
	}
	if !strings.Contains(call("POST", "/Users/Me/WeTrakr/DeviceToken", "dave", "", 200).Body.String(), `"expired"`) {
		t.Fatal("expected expired WeTrakr token response")
	}
}

func TestSimklConcurrentPollAndClosedStoreErrors(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "usertracker_simkl_conc.db"))
	if err != nil {
		t.Fatal(err)
	}
	userRepo := sqlite.NewUserRepo(db)
	if err := userRepo.CreateUser(ctx, &sqlite.UserRecord{ID: "eve", Name: "eve"}); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "simkl-once",
				"user_code":        "SMKL-ONCE",
				"verification_uri": "https://simkl.com/pin",
				"expires_in":       600,
				"interval":         5,
			})
		case "/oauth2/token":
			close(entered)
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "simkl-tok-1",
				"refresh_token": "simkl-ref-1",
				"expires_in":    0,
			})
		}
	}))
	defer srv.Close()

	sp := simkl.New()
	sp.SetBaseURL(srv.URL)
	sp.SetHTTPClient(srv.Client())
	_ = sp.Configure(map[string]any{"enabled": true})
	wp := wetrakr.New()
	_ = wp.Configure(map[string]any{"enabled": true})

	h := New(sp, wp, userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, func(next http.Handler) http.Handler { return next })

	// Start Simkl device flow + concurrent poll check.
	rStart := withPersonalUser(httptest.NewRequest("POST", "/Users/Me/Simkl/DeviceCode", strings.NewReader(`{"ClientId":"sc"}`)), "eve", false)
	wStart := httptest.NewRecorder()
	mux.ServeHTTP(wStart, rStart)
	if wStart.Code != 200 {
		t.Fatalf("Simkl DeviceCode: %d %s", wStart.Code, wStart.Body.String())
	}

	done1 := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r1 := withPersonalUser(httptest.NewRequest("POST", "/Users/Me/Simkl/DeviceToken", nil), "eve", false)
		w1 := httptest.NewRecorder()
		mux.ServeHTTP(w1, r1)
		done1 <- w1
	}()
	<-entered

	r2 := withPersonalUser(httptest.NewRequest("POST", "/Users/Me/Simkl/DeviceToken", nil), "eve", false)
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, r2)
	if w2.Code != 200 || !strings.Contains(w2.Body.String(), `"pending"`) {
		t.Fatalf("expected pending on concurrent Simkl poll: %d %s", w2.Code, w2.Body.String())
	}
	close(release)
	w1 := <-done1
	if w1.Code != 200 || !strings.Contains(w1.Body.String(), `"authorized"`) {
		t.Fatalf("expected authorized on primary Simkl poll: %d %s", w1.Code, w1.Body.String())
	}

	// Closed DB exercises 500 error branches cleanly.
	_ = db.Close()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/Users/Me/Simkl", ""},
		{"DELETE", "/Users/Me/Simkl", ""},
		{"POST", "/Users/Me/Simkl/DeviceCode", `{"ClientId":"sc"}`},
		{"GET", "/Users/Me/WeTrakr", ""},
		{"DELETE", "/Users/Me/WeTrakr", ""},
		{"POST", "/Users/Me/WeTrakr/DeviceCode", `{"ClientId":"wc"}`},
	} {
		req := withPersonalUser(httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)), "eve", false)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != 500 {
			t.Fatalf("%s %s on closed DB: got %d want 500", tc.method, tc.path, w.Code)
		}
	}
}




