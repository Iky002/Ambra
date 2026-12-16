package updater

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func openTestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "updater_test.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestCompareSemVer(t *testing.T) {
	tests := []struct {
		a, b    string
		wantCmp int
		wantOK  bool
	}{
		{"v0.15.0", "v0.16.0", -1, true},
		{"0.16.0", "v0.15.0", 1, true},
		{"v1.2.3", "1.2.3", 0, true},
		{"V1.2.3+build.42", "v1.2.3+other", 0, true},
		{"1.2.3", "2.0.0", -1, true},
		{"2.0.0", "1.9.9", 1, true},
		{"1.2.3", "1.2.4", -1, true},
		{"1.2.4", "1.2.3", 1, true},
		{"1.0.0-alpha", "1.0.0", -1, true},
		{"1.0.0", "1.0.0-alpha", 1, true},
		{"1.0.0-alpha.1", "1.0.0-alpha.2", -1, true},
		{"1.0.0-alpha.10", "1.0.0-alpha.2", 1, true},
		{"1.0.0-1", "1.0.0-alpha", -1, true},
		{"1.0.0-alpha", "1.0.0-1", 1, true},
		{"1.0.0-alpha", "1.0.0-beta", -1, true},
		{"1.0.0-beta", "1.0.0-alpha", 1, true},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1, true},
		{"1.0.0-alpha.1", "1.0.0-alpha", 1, true},
		{"1.0.0-alpha.1", "1.0.0-alpha.1", 0, true},
		{"dev", "v0.16.0", 0, false},
		{"v0.16.0", "dev", 0, false},
		{"", "v0.16.0", 0, false},
		{"1.2", "1.2.0", 0, false},
		{"1.a.0", "1.2.0", 0, false},
		{"1.2.a", "1.2.0", 0, false},
		{"a.2.0", "1.2.0", 0, false},
		{"1.2.3-", "1.2.3", 0, false},
		{"1.2.3-alpha..1", "1.2.3", 0, false},
	}
	for _, tc := range tests {
		gotCmp, gotOK := CompareSemVer(tc.a, tc.b)
		if gotCmp != tc.wantCmp || gotOK != tc.wantOK {
			t.Errorf("CompareSemVer(%q, %q) = (%d, %v), want (%d, %v)",
				tc.a, tc.b, gotCmp, gotOK, tc.wantCmp, tc.wantOK)
		}
	}
}

func TestCheckNow_HappyPath_ETag_304_Notify_Persistence(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	var hits atomic.Int32
	var gotAccept, gotUA, gotIfNoneMatch string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		gotAccept = r.Header.Get("Accept")
		gotUA = r.Header.Get("User-Agent")
		gotIfNoneMatch = r.Header.Get("If-None-Match")
		mu.Unlock()

		if r.Header.Get("If-None-Match") == `"etag-v0160"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-v0160"`)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.16.0",
			"html_url":     "https://github.com/Iky002/Ambra/releases/tag/v0.16.0",
			"published_at": "2026-12-03T00:00:00Z",
			"body":         "Release notes for v0.16.0",
			"assets": []map[string]any{
				{"name": "ambra-lite-linux-amd64.tar.gz", "browser_download_url": "https://example.com/lite.tar.gz"},
				{"name": "ambra-full-linux-amd64.tar.gz", "browser_download_url": "https://example.com/full.tar.gz"},
			},
		})
	}))
	defer srv.Close()

	svc := New(st, "v0.15.0")
	svc.goos = "linux"
	svc.goarch = "amd64"
	svc.dockerEnvPath = filepath.Join(t.TempDir(), "nonexistent")
	svc.SetHTTPClient(srv.Client())
	svc.SetCooldown(0)

	var notified []UpdateInfo
	svc.SetNotifyFunc(func(_ context.Context, info UpdateInfo) {
		notified = append(notified, info)
	})

	u := srv.URL
	if _, err := svc.UpdatePreferences(ctx, nil, &u, nil); err != nil {
		t.Fatalf("UpdatePreferences: %v", err)
	}

	info, err := svc.CheckNow(ctx, false)
	if err != nil {
		t.Fatalf("CheckNow: %v", err)
	}
	if !info.UpdateAvailable {
		t.Fatalf("expected UpdateAvailable=true")
	}
	if info.LatestVersion != "v0.16.0" {
		t.Fatalf("LatestVersion = %q, want v0.16.0", info.LatestVersion)
	}
	if info.AssetName != "ambra-full-linux-amd64.tar.gz" || info.AssetUrl != "https://example.com/full.tar.gz" {
		t.Fatalf("unexpected asset: %q %q", info.AssetName, info.AssetUrl)
	}
	if info.DeploymentType != "binary" {
		t.Fatalf("DeploymentType = %q, want binary", info.DeploymentType)
	}
	if len(notified) != 1 || notified[0].LatestVersion != "v0.16.0" {
		t.Fatalf("expected 1 notification, got %d", len(notified))
	}

	mu.Lock()
	if gotAccept != "application/vnd.github+json" || gotUA != "Ambra/v0.15.0" {
		t.Fatalf("unexpected headers: Accept=%q UA=%q", gotAccept, gotUA)
	}
	mu.Unlock()

	// Ensure ETag is NOT serialized in UpdateInfo JSON
	rawJSON, _ := json.Marshal(info)
	if json.Valid(rawJSON) {
		var m map[string]any
		_ = json.Unmarshal(rawJSON, &m)
		if _, exists := m["ETag"]; exists {
			t.Fatalf("ETag must not be exposed in UpdateInfo JSON")
		}
	}

	// Second check should send If-None-Match and receive 304 Not Modified
	info2, err := svc.CheckNow(ctx, true)
	if err != nil {
		t.Fatalf("CheckNow 304: %v", err)
	}
	if !info2.UpdateAvailable || info2.LastError != "" {
		t.Fatalf("unexpected 304 info: %+v", info2)
	}
	mu.Lock()
	if gotIfNoneMatch != `"etag-v0160"` {
		t.Fatalf("If-None-Match = %q, want %q", gotIfNoneMatch, `"etag-v0160"`)
	}
	mu.Unlock()
	if len(notified) != 1 {
		t.Fatalf("notify should not fire again on 304, got %d", len(notified))
	}

	// New Service instance reading from the same SQLite store should hydrate cached state & ETag
	svc2 := New(st, "v0.15.0")
	svc2.goos = "linux"
	svc2.goarch = "amd64"
	svc2.SetHTTPClient(srv.Client())
	svc2.SetCooldown(0)
	cached := svc2.GetCachedInfo(ctx)
	if cached.LatestVersion != "v0.16.0" || !cached.UpdateAvailable || cached.ETag != `"etag-v0160"` {
		t.Fatalf("hydrated cache mismatch: %+v", cached)
	}
}

func TestDeploymentTypeDockerAndLiteAssetFallback(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	dockerFile := filepath.Join(t.TempDir(), ".dockerenv")
	if err := os.WriteFile(dockerFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.16.1",
			"assets": []map[string]any{
				{"name": "ambra-lite-darwin-arm64.tar.gz", "browser_download_url": "https://example.com/lite-arm64.tar.gz"},
			},
		})
	}))
	defer srv.Close()

	svc := New(st, "v0.16.0")
	svc.goos = "darwin"
	svc.goarch = "arm64"
	svc.dockerEnvPath = dockerFile
	svc.SetHTTPClient(srv.Client())
	svc.SetCooldown(-1)

	u := srv.URL
	_, _ = svc.UpdatePreferences(ctx, nil, &u, nil)
	info, err := svc.CheckNow(ctx, false)
	if err != nil {
		t.Fatalf("CheckNow: %v", err)
	}
	if info.DeploymentType != "docker" {
		t.Fatalf("DeploymentType = %q, want docker", info.DeploymentType)
	}
	if info.AssetName != "ambra-lite-darwin-arm64.tar.gz" {
		t.Fatalf("AssetName = %q", info.AssetName)
	}

	// Dev version should report UpdateAvailable=false
	devSvc := New(st, "")
	devInfo := devSvc.GetCachedInfo(ctx)
	if devInfo.CurrentVersion != "dev" || devInfo.UpdateAvailable {
		t.Fatalf("dev version should not report update available: %+v", devInfo)
	}
}

func TestCooldownSingleflightAndScheduledCheck(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	var hits atomic.Int32
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			<-gate
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.17.0",
		})
	}))
	defer srv.Close()

	svc := New(st, "v0.16.0")
	svc.SetHTTPClient(srv.Client())
	svc.SetCooldown(60 * time.Second)

	u := srv.URL
	_, _ = svc.UpdatePreferences(ctx, nil, &u, nil)

	// Launch 5 concurrent CheckNow calls -> singleflight coalesces to 1 HTTP request
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.CheckNow(ctx, false)
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced HTTP hit, got %d", got)
	}

	// Immediate non-forced check should hit cooldown (no new HTTP request)
	if _, err := svc.CheckNow(ctx, false); err != nil {
		t.Fatalf("cooldown CheckNow: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected cooldown to prevent second hit, got %d", got)
	}

	// Forced check bypasses cooldown
	if _, err := svc.CheckNow(ctx, true); err != nil {
		t.Fatalf("forced CheckNow: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected forced check to issue hit 2, got %d", got)
	}

	// Disable AutoCheckEnabled -> RunScheduledCheck skips
	disabled := false
	if _, err := svc.UpdatePreferences(ctx, &disabled, nil, nil); err != nil {
		t.Fatalf("UpdatePreferences disable: %v", err)
	}
	svc.SetCooldown(0)
	if err := svc.RunScheduledCheck(ctx); err != nil {
		t.Fatalf("RunScheduledCheck disabled: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected scheduled check to skip when disabled, got %d", got)
	}

	// Enable AutoCheckEnabled -> RunScheduledCheck runs
	enabled := true
	if _, err := svc.UpdatePreferences(ctx, &enabled, nil, nil); err != nil {
		t.Fatalf("UpdatePreferences enable: %v", err)
	}
	if err := svc.RunScheduledCheck(ctx); err != nil {
		t.Fatalf("RunScheduledCheck enabled: %v", err)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("expected scheduled check to run when enabled, got %d", got)
	}
}

func TestPreferencesValidationAndIgnoredVersion(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Default SSRF-safe client rejects loopback URLs
	svc := New(st, "v0.15.0")
	badLoopback := "http://127.0.0.1:8080/releases"
	if _, err := svc.UpdatePreferences(ctx, nil, &badLoopback, nil); err == nil {
		t.Fatalf("expected SSRF validation error for loopback URL")
	}

	// Custom client still rejects non-http schemes and empty hosts
	svc.SetHTTPClient(&http.Client{})
	badScheme := "ftp://example.com/releases"
	if _, err := svc.UpdatePreferences(ctx, nil, &badScheme, nil); err == nil {
		t.Fatalf("expected error for ftp scheme")
	}
	badHost := "https:///no-host"
	if _, err := svc.UpdatePreferences(ctx, nil, &badHost, nil); err == nil {
		t.Fatalf("expected error for empty host")
	}
	// Resetting to nil restores default safe client
	svc.SetHTTPClient(nil)
	if _, err := svc.UpdatePreferences(ctx, nil, &badLoopback, nil); err == nil {
		t.Fatalf("expected SSRF validation error after SetHTTPClient(nil)")
	}

	// IgnoredVersion suppresses UpdateAvailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.16.0"})
	}))
	defer srv.Close()

	svc.SetHTTPClient(srv.Client())
	svc.SetCooldown(0)
	u := srv.URL
	if _, err := svc.UpdatePreferences(ctx, nil, &u, nil); err != nil {
		t.Fatalf("UpdatePreferences url: %v", err)
	}
	info, err := svc.CheckNow(ctx, true)
	if err != nil || !info.UpdateAvailable {
		t.Fatalf("expected UpdateAvailable=true before ignore, got %+v err=%v", info, err)
	}

	ignored := "v0.16.0"
	info, err = svc.UpdatePreferences(ctx, nil, nil, &ignored)
	if err != nil {
		t.Fatalf("UpdatePreferences ignore: %v", err)
	}
	if info.UpdateAvailable {
		t.Fatalf("expected UpdateAvailable=false when version is ignored")
	}

	// Clearing UpdateCheckUrl resets to empty
	emptyURL := ""
	info, err = svc.UpdatePreferences(ctx, nil, &emptyURL, nil)
	if err != nil || info.UpdateCheckUrl != "" {
		t.Fatalf("expected cleared UpdateCheckUrl, got %q err=%v", info.UpdateCheckUrl, err)
	}
}

func TestCheckNow_ErrorPaths(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// HTTP 500
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv500.Close()

	svc := New(st, "v0.15.0")
	svc.SetHTTPClient(srv500.Client())
	svc.SetCooldown(0)
	u500 := srv500.URL
	_, _ = svc.UpdatePreferences(ctx, nil, &u500, nil)
	info, err := svc.CheckNow(ctx, true)
	if err == nil || info.LastError == "" {
		t.Fatalf("expected error on HTTP 500, got info=%+v err=%v", info, err)
	}

	// Malformed JSON
	srvBadJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{not-json`))
	}))
	defer srvBadJSON.Close()

	uBad := srvBadJSON.URL
	_, _ = svc.UpdatePreferences(ctx, nil, &uBad, nil)
	info, err = svc.CheckNow(ctx, true)
	if err == nil || info.LastError == "" {
		t.Fatalf("expected error on bad JSON, got info=%+v err=%v", info, err)
	}

	// Closed server -> transport error
	srvClosed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	uClosed := srvClosed.URL
	srvClosed.Close()
	_, _ = svc.UpdatePreferences(ctx, nil, &uClosed, nil)
	info, err = svc.CheckNow(ctx, true)
	if err == nil || info.LastError == "" {
		t.Fatalf("expected transport error on closed server")
	}

	// Nil store works in-memory without panicking
	memSvc := New(nil, "v0.15.0")
	memSvc.SetHTTPClient(srv500.Client())
	if _, err := memSvc.UpdatePreferences(ctx, nil, &u500, nil); err != nil {
		t.Fatalf("nil-store UpdatePreferences: %v", err)
	}
	if _, err := memSvc.CheckNow(ctx, true); err == nil {
		t.Fatalf("expected HTTP 500 error with nil store")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCheckNow_GitHubRateLimitRedirectFallback(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name      string
		apiStatus int
		goos      string
		goarch    string
		wantAsset string
	}{
		{"403 linux amd64", http.StatusForbidden, "linux", "amd64", "ambra-full-linux-amd64.tar.gz"},
		{"429 linux arm64", http.StatusTooManyRequests, "linux", "arm64", "ambra-full-linux-arm64.tar.gz"},
		{"403 darwin arm64", http.StatusForbidden, "darwin", "arm64", "ambra-full-darwin-arm64.tar.gz"},
		{"429 windows amd64", http.StatusTooManyRequests, "windows", "amd64", "ambra-full-windows-amd64.zip"},
		{"403 windows arm64", http.StatusForbidden, "windows", "arm64", "ambra-lite-windows-arm64.exe"},
		{"429 freebsd amd64", http.StatusTooManyRequests, "freebsd", "amd64", "ambra-lite-freebsd-amd64"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			var apiHits, webHits atomic.Int32

			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.String() {
					case DefaultCheckURL:
						apiHits.Add(1)
						return &http.Response{
							StatusCode: tc.apiStatus,
							Header:     make(http.Header),
							Body:       http.NoBody,
						}, nil
					case "https://github.com/Iky002/Ambra/releases/latest":
						webHits.Add(1)
						h := make(http.Header)
						h.Set("Location", "https://github.com/Iky002/Ambra/releases/tag/v0.18.0")
						return &http.Response{
							StatusCode: http.StatusFound,
							Header:     h,
							Body:       http.NoBody,
						}, nil
					default:
						t.Fatalf("unexpected request URL: %s", r.URL.String())
						return nil, nil
					}
				}),
			}

			svc := New(st, "v0.15.0")
			svc.goos = tc.goos
			svc.goarch = tc.goarch
			svc.SetHTTPClient(client)
			svc.SetCooldown(0)

			info, err := svc.CheckNow(ctx, true)
			if err != nil {
				t.Fatalf("CheckNow fallback error: %v", err)
			}
			if apiHits.Load() != 1 || webHits.Load() != 1 {
				t.Fatalf("hits api=%d web=%d, want 1/1", apiHits.Load(), webHits.Load())
			}
			if !info.UpdateAvailable || info.LatestVersion != "v0.18.0" {
				t.Fatalf("unexpected info: %+v", info)
			}
			wantReleaseURL := "https://github.com/Iky002/Ambra/releases/tag/v0.18.0"
			if info.ReleaseUrl != wantReleaseURL {
				t.Fatalf("ReleaseUrl = %q, want %q", info.ReleaseUrl, wantReleaseURL)
			}
			wantAssetURL := "https://github.com/Iky002/Ambra/releases/download/v0.18.0/" + tc.wantAsset
			if info.AssetName != tc.wantAsset || info.AssetUrl != wantAssetURL {
				t.Fatalf("asset = (%q, %q), want (%q, %q)", info.AssetName, info.AssetUrl, tc.wantAsset, wantAssetURL)
			}
			if info.LastError != "" {
				t.Fatalf("expected empty LastError, got %q", info.LastError)
			}
		})
	}

	// Fallback failure paths: non-3xx response and missing tag in Location
	for _, tc := range []struct {
		name   string
		status int
		loc    string
	}{
		{"non-3xx", http.StatusOK, ""},
		{"missing tag", http.StatusFound, "https://github.com/Iky002/Ambra/releases"},
	} {
		t.Run("fallback_fail_"+tc.name, func(t *testing.T) {
			st := openTestStore(t)
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() == DefaultCheckURL {
						return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: http.NoBody}, nil
					}
					h := make(http.Header)
					if tc.loc != "" {
						h.Set("Location", tc.loc)
					}
					return &http.Response{StatusCode: tc.status, Header: h, Body: http.NoBody}, nil
				}),
			}
			svc := New(st, "v0.15.0")
			svc.SetHTTPClient(client)
			svc.SetCooldown(0)
			if info, err := svc.CheckNow(ctx, true); err == nil || info.LastError == "" {
				t.Fatalf("expected fallback error, got info=%+v err=%v", info, err)
			}
		})
	}
}

func TestCheckNow_SanitizesUnsafeReleaseAndAssetURLs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.19.0",
			"html_url": "javascript:alert(1)",
			"assets": []map[string]any{
				{"name": "ambra-full-linux-amd64.tar.gz", "browser_download_url": "ftp://evil.example/a.tar.gz"},
			},
		})
	}))
	defer srv.Close()

	svc := New(st, "v0.15.0")
	svc.goos = "linux"
	svc.goarch = "amd64"
	svc.SetHTTPClient(srv.Client())
	svc.SetCooldown(0)
	u := srv.URL
	_, _ = svc.UpdatePreferences(ctx, nil, &u, nil)

	info, err := svc.CheckNow(ctx, true)
	if err != nil {
		t.Fatalf("CheckNow: %v", err)
	}
	if info.ReleaseUrl != "" || info.AssetUrl != "" {
		t.Fatalf("expected unsafe URLs discarded, got ReleaseUrl=%q AssetUrl=%q", info.ReleaseUrl, info.AssetUrl)
	}
}

func TestCheckNow_SingleflightForceDetachedContextAndConcurrentPreferences(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	var hits atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("ETag", `"etag-v0200"`)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.20.0",
			"html_url": "https://github.com/Iky002/Ambra/releases/tag/v0.20.0",
		})
	}))
	defer srv.Close()

	svc := New(st, "v0.15.0")
	svc.SetHTTPClient(srv.Client())
	svc.SetCooldown(0)
	u := srv.URL
	_, _ = svc.UpdatePreferences(ctx, nil, &u, nil)

	// Start a non-forced check with a cancelable caller context, and a concurrent forced check.
	// Both must coalesce under the single "check" singleflight key and succeed even if caller 1 cancels.
	c1, cancel1 := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var info1, info2 UpdateInfo
	var err1, err2 error

	wg.Add(1)
	go func() {
		defer wg.Done()
		info1, err1 = svc.CheckNow(c1, false)
	}()

	<-started

	wg.Add(1)
	go func() {
		defer wg.Done()
		info2, err2 = svc.CheckNow(ctx, true)
	}()

	// Cancel caller 1 mid-flight while also updating preferences concurrently.
	cancel1()
	disabled := false
	ignored := "v0.20.0"
	if _, err := svc.UpdatePreferences(ctx, &disabled, nil, &ignored); err != nil {
		t.Fatalf("concurrent UpdatePreferences: %v", err)
	}

	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if hits.Load() != 1 {
		t.Fatalf("expected force=false and force=true to coalesce into 1 hit, got %d", hits.Load())
	}
	if err1 != nil || err2 != nil {
		t.Fatalf("expected detached check to succeed despite caller cancel, got err1=%v err2=%v", err1, err2)
	}
	if info1.LatestVersion != "v0.20.0" || info2.LatestVersion != "v0.20.0" {
		t.Fatalf("unexpected versions: %+v / %+v", info1, info2)
	}

	// Verify concurrent UpdatePreferences was NOT lost when doCheck saved its result.
	final := svc.GetCachedInfo(ctx)
	if final.AutoCheckEnabled != false || final.IgnoredVersion != "v0.20.0" || final.UpdateAvailable {
		t.Fatalf("concurrent preference update was lost: %+v", final)
	}
}


func TestLoadState_DoesNotPoisonCacheOnTransientDBError(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Persist real update state using a first Service instance.
	svc1 := New(st, "v0.15.0")
	persisted := svc1.defaultInfo()
	persisted.LatestVersion = "v0.20.0"
	persisted.AutoCheckEnabled = false
	persisted.IgnoredVersion = "v0.19.0"
	persisted.ETag = `"etag-v0200"`
	if err := svc1.saveState(ctx, persisted); err != nil {
		t.Fatalf("saveState: %v", err)
	}

	// Fresh Service instance with empty in-memory cache.
	svc2 := New(st, "v0.15.0")

	// Simulate transient DB/context error on first read.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	errInfo := svc2.GetCachedInfo(canceledCtx)
	if errInfo.LastError == "" {
		t.Fatalf("expected LastError to be populated on canceled context DB read, got %+v", errInfo)
	}

	// Verify cache was NOT poisoned so a subsequent healthy read loads the persisted state.
	recovered := svc2.GetCachedInfo(ctx)
	if recovered.LastError != "" {
		t.Fatalf("expected empty LastError on recovered read, got %q", recovered.LastError)
	}
	if recovered.LatestVersion != "v0.20.0" || recovered.AutoCheckEnabled != false || recovered.IgnoredVersion != "v0.19.0" || recovered.ETag != `"etag-v0200"` {
		t.Fatalf("expected persisted state after transient error recovery, got %+v", recovered)
	}
}
