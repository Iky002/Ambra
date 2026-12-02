package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/dvr"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestLiveTVHLSRewriterNewlinesWhitespaceAndFailClosed(t *testing.T) {
	h := New(nil, config.Default(t.TempDir()))
	defer h.Close()
	baseURL, _ := url.Parse("https://93.184.216.34/live/index.m3u8")

	raw := "#EXTM3U\r#EXT-X-KEY:METHOD=AES-128,URI = \"https://93.184.216.34/k.key\"\r\n#EXT-X-MAP:URI = \"unclosed\rseg0.ts\r"
	out := h.rewriteHLSPlaylistWithSessionAndUser(raw, baseURL, baseURL, "ch-1", "Stream", "", false, 1000, 0, "user-123")
	if strings.Contains(out, "\r") {
		t.Fatalf("expected CR normalized out, got %q", out)
	}
	if !strings.Contains(out, "uid=user123") {
		t.Fatalf("expected uid bound in rewritten proxy URLs, got:\n%s", out)
	}
	if strings.Contains(out, "unclosed") {
		t.Fatalf("expected malformed URI= tag line to be dropped fail-closed, got:\n%s", out)
	}
	if strings.Count(out, "Stream?target=") != 2 {
		t.Fatalf("expected 2 rewritten URIs (key + seg0), got:\n%s", out)
	}
}

func TestLiveTVSignedSubTargetRevocationAndRecordingRBAC(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "livetv_hardening.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	userRepo := sqlite.NewUserRepo(store)
	libRepo := sqlite.NewLibraryRepo(store)

	viewerPol := sqlite.DefaultUserPolicy(false)
	viewerPol.EnableLiveTvAccess = true
	viewerPol.EnableMediaPlayback = true
	viewer := &sqlite.UserRecord{ID: guid.New(), Name: "viewer", Policy: viewerPol}
	if err := userRepo.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	var upURL string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\n" + upURL + "/seg0.ts\n"))
		default:
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("SEG-OK"))
		}
	}))
	defer up.Close()
	upURL = up.URL

	cfg := config.Default(tmp)
	h := New(store, cfg)
	defer h.Close()
	h.SetUserRepo(userRepo)
	h.SetLibraryRepo(libRepo)
	h.SetStreamClient(up.Client())

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{{Id: "th-1", Type: "m3u", AllowPrivateNetwork: true}}
	h.state.Channels = []ChannelInfo{{
		Id:          "ch-1",
		Name:        "News",
		Type:        "TvChannel",
		ChannelType: "TV",
		StreamUrl:   up.URL + "/live.m3u8",
		TunerHostId: "th-1",
	}}
	h.mu.Unlock()

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		RequireAuth: func(next http.Handler) http.Handler { return next },
	})

	// Initial authenticated request mints uid-bound signed segment URL.
	reqInit := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-1/Stream", nil)
	reqInit = reqInit.WithContext(middleware.WithAuthContext(reqInit.Context(), &middleware.AuthContext{User: viewer}))
	recInit := httptest.NewRecorder()
	mux.ServeHTTP(recInit, reqInit)
	if recInit.Code != http.StatusOK {
		t.Fatalf("initial HLS request failed: %d %s", recInit.Code, recInit.Body.String())
	}
	var segURL string
	for _, ln := range strings.Split(recInit.Body.String(), "\n") {
		if strings.HasPrefix(ln, "Stream?target=") {
			segURL = "/LiveTv/Channels/ch-1/" + ln
			break
		}
	}
	if segURL == "" || !strings.Contains(segURL, "&uid=") {
		t.Fatalf("expected uid-bound signed segment URL, got %q", segURL)
	}

	// Segment succeeds while user is enabled.
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, segURL, nil))
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on signed segment while user active, got %d", recOK.Code)
	}

	// Revoke LiveTV access -> signed segment must immediately return 403.
	viewer.Policy.EnableLiveTvAccess = false
	if err := userRepo.UpdateUserPolicy(ctx, viewer.ID, viewer.Policy); err != nil {
		t.Fatal(err)
	}
	recRevoked := httptest.NewRecorder()
	mux.ServeHTTP(recRevoked, httptest.NewRequest(http.MethodGet, segURL, nil))
	if recRevoked.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on signed segment after EnableLiveTvAccess revoked, got %d", recRevoked.Code)
	}

	// Recording folder RBAC: restrict viewer to another library -> recording hidden in list and 403 on direct get.
	viewer.Policy.EnableLiveTvAccess = true
	recDir := filepath.Join(tmp, "recordings")
	otherDir := filepath.Join(tmp, "other")
	_ = os.MkdirAll(recDir, 0o755)
	_ = os.MkdirAll(otherDir, 0o755)
	recLib, _ := libRepo.CreateLibrary(ctx, "Recordings", "livetv", []string{recDir})
	otherLib, _ := libRepo.CreateLibrary(ctx, "Other", "movies", []string{otherDir})
	viewer.Policy.EnableAllFolders = false
	viewer.Policy.EnabledFolders = []string{otherLib.ID}
	if err := userRepo.UpdateUserPolicy(ctx, viewer.ID, viewer.Policy); err != nil {
		t.Fatal(err)
	}

	recFile := filepath.Join(recDir, "show.mkv")
	_ = os.WriteFile(recFile, []byte("MKV"), 0o644)
	recInfo := h.AddRecording(ctx, RecordingInfo{Name: "Restricted Show", Path: recFile})
	_ = libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:        recInfo.Id,
		LibraryID: recLib.ID,
		Type:      "Video",
		MediaType: "Video",
		Name:      recInfo.Name,
		Path:      recFile,
	})

	reqGet := httptest.NewRequest(http.MethodGet, "/LiveTv/Recordings/"+recInfo.Id, nil)
	reqGet = reqGet.WithContext(middleware.WithAuthContext(reqGet.Context(), &middleware.AuthContext{User: viewer}))
	wGet := httptest.NewRecorder()
	mux.ServeHTTP(wGet, reqGet)
	if wGet.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted recording, got %d", wGet.Code)
	}

	// Deleted timer output is discarded in OnRecordingFinished.
	orphanOut := filepath.Join(recDir, "deleted_timer.mkv")
	_ = os.WriteFile(orphanOut, []byte("ORPHAN"), 0o644)
	dvrRec := dvr.NewRecorder(dvr.Options{DataDir: tmp})
	defer dvrRec.Close()
	h.SetRecorder(dvrRec)
	beforeCount := len(h.SnapshotRecordings())
	h.OnRecordingFinished(ctx, dvr.RecordingState{
		Job:        dvr.RecordingJob{TimerID: "deleted-timer-id", ProgramName: "Deleted"},
		OutputPath: orphanOut,
		Status:     dvr.StatusCompleted,
		StartedAt:  time.Now().UTC().Add(-time.Minute),
		EndedAt:    time.Now().UTC(),
	})
	if len(h.SnapshotRecordings()) != beforeCount {
		t.Fatal("expected recording for deleted timer to be discarded")
	}
	if _, err := os.Stat(orphanOut); !os.IsNotExist(err) {
		t.Fatalf("expected orphaned output file to be removed, stat err=%v", err)
	}
}

func TestProxyChannelStreamIgnoresUnsignedUIDParam(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n"))
	}))
	defer upstream.Close()

	h := New(nil, config.Default(t.TempDir()))
	defer h.Close()
	h.SetHTTPClient(upstream.Client())
	h.streamClient = upstream.Client()
	h.customStreamClient = true

	viewerID := guid.Normalize("viewer-user-id-1111")
	adminID := guid.Normalize("admin-user-id-9999")
	chID := "ch-uid-test"
	h.mu.Lock()
	h.state.Channels = append(h.state.Channels, ChannelInfo{
		Id:        chID,
		Name:      "News",
		StreamUrl: upstream.URL + "/index.m3u8",
	})
	h.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+chID+"/Stream?uid="+adminID, nil)
	ac := &middleware.AuthContext{
		User: &sqlite.UserRecord{
			ID:     viewerID,
			Name:   "viewer",
			Policy: sqlite.DefaultUserPolicy(false),
		},
	}
	req = req.WithContext(middleware.WithAuthContext(req.Context(), ac))
	rec := httptest.NewRecorder()

	h.ProxyChannelStream(rec, req, chID, upstream.URL+"/index.m3u8")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "uid="+adminID) {
		t.Fatalf("unsigned ?uid= admin override leaked into rewritten playlist:\n%s", body)
	}
	if !strings.Contains(body, "uid="+viewerID) {
		t.Fatalf("expected rewritten playlist sub-targets bound to authenticated caller uid=%s, got:\n%s", viewerID, body)
	}
}

func TestRefreshAllGuidesConcurrentProviderMutationSkipsStaleSweep(t *testing.T) {
	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	now := time.Now().UTC()
	xmlStart := now.Add(-10 * time.Minute).Format("20060102150405 -0700")
	xmlStop := now.Add(50 * time.Minute).Format("20060102150405 -0700")

	epgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(fetchStarted)
		<-releaseFetch
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="epg-a"><display-name>Ch A</display-name></channel>
  <programme start="` + xmlStart + `" stop="` + xmlStop + `" channel="epg-a">
    <title>Show A</title>
  </programme>
</tv>`))
	}))
	defer epgSrv.Close()

	h := New(nil, config.Default(t.TempDir()))
	defer h.Close()
	h.SetHTTPClient(epgSrv.Client())

	h.mu.Lock()
	h.state.Channels = []ChannelInfo{
		{Id: "ch-a", Name: "Ch A", Number: "1"},
		{Id: "ch-b", Name: "Ch B", Number: "2"},
	}
	h.state.ListingProviders = []ListingProviderInfo{
		{Id: "lp-a", Type: "xmltv", Path: epgSrv.URL + "/a.xml", AllowPrivateNetwork: true, NetworkPolicySet: true},
	}
	h.state.Programs = []ProgramInfo{
		{
			Id:        "prog-b",
			ChannelId: "ch-b",
			Name:      "Show B From Concurrent Provider",
			StartDate: now.Add(-5 * time.Minute),
			EndDate:   now.Add(45 * time.Minute),
			Source:    "xmltv",
		},
	}
	h.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- h.RefreshAllGuides(context.Background())
	}()

	<-fetchStarted
	// Concurrently add a second XMLTV provider while RefreshAllGuides is fetching lp-a.
	h.mu.Lock()
	h.state.ListingProviders = append(h.state.ListingProviders, ListingProviderInfo{
		Id: "lp-b", Type: "xmltv", Path: epgSrv.URL + "/b.xml", AllowPrivateNetwork: true, NetworkPolicySet: true,
	})
	h.mu.Unlock()
	close(releaseFetch)

	if err := <-done; err != nil {
		t.Fatalf("RefreshAllGuides: %v", err)
	}

	h.mu.RLock()
	var foundB bool
	for _, p := range h.state.Programs {
		if p.Id == "prog-b" {
			foundB = true
			break
		}
	}
	h.mu.RUnlock()
	if !foundB {
		t.Fatal("expected prog-b to be preserved when listing providers mutated concurrently during RefreshAllGuides")
	}
}

func TestPruneOrphanedChannelMappingsUsesCallback(t *testing.T) {
	h := New(nil, config.Default(t.TempDir()))
	defer h.Close()

	h.mu.Lock()
	h.state.ListingProviders = []ListingProviderInfo{{Id: "lp-live", Type: "xmltv"}}
	h.state.Channels = []ChannelInfo{{Id: "ch-live", Name: "Live 1"}}
	h.mu.Unlock()

	var called bool
	var gotProviders, gotChannels map[string]struct{}
	h.SetOnPruneChannelMappings(func(_ context.Context, activeProviders, activeChannels map[string]struct{}) {
		called = true
		gotProviders = activeProviders
		gotChannels = activeChannels
	})

	h.pruneOrphanedChannelMappings(context.Background())
	if !called {
		t.Fatal("expected onPruneChannelMappings callback to be invoked")
	}
	if _, ok := gotProviders["lp-live"]; !ok {
		t.Fatalf("expected lp-live in activeProviders, got %+v", gotProviders)
	}
	if _, ok := gotChannels["ch-live"]; !ok {
		t.Fatalf("expected ch-live in activeChannels, got %+v", gotChannels)
	}
}

func TestLiveTVHLSRewriterSameOriginLANScoping(t *testing.T) {
	h := New(nil, config.Default(t.TempDir()))
	defer h.Close()

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{{Id: "th-lan", Type: "m3u", AllowPrivateNetwork: true}}
	h.state.Channels = []ChannelInfo{{
		Id:          "ch-lan",
		Name:        "LAN Tuner",
		StreamUrl:   "http://192.168.1.50/live/index.m3u8",
		TunerHostId: "th-lan",
	}}
	h.mu.Unlock()

	lanOrigin, _ := url.Parse("http://192.168.1.50/live/index.m3u8")
	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXT-X-KEY:METHOD=AES-128,URI="http://192.168.1.99:8080/secret.key"`,
		"#EXTINF:4.0,",
		"seg1.ts",
		"#EXTINF:4.0,",
		"http://192.168.1.99:8080/secret",
		"#EXTINF:4.0,",
		"https://93.184.216.34/cdn/seg2.ts",
	}, "\n")

	rewritten := h.rewriteHLSPlaylist(playlist, lanOrigin, "ch-lan", "Stream", "")
	if strings.Contains(rewritten, "192.168.1.99") {
		t.Fatalf("expected cross-host LAN segment/key to be dropped, got:\n%s", rewritten)
	}
	if !strings.Contains(rewritten, url.QueryEscape("http://192.168.1.50/live/seg1.ts")) || !strings.Contains(rewritten, "&lan=1&sig=") {
		t.Fatalf("expected same-origin LAN segment signed with lan=1, got:\n%s", rewritten)
	}
	if !strings.Contains(rewritten, url.QueryEscape("https://93.184.216.34/cdn/seg2.ts")) || !strings.Contains(rewritten, "&lan=0&sig=") {
		t.Fatalf("expected cross-origin public segment signed with lan=0, got:\n%s", rewritten)
	}

	// Post-redirect cross-origin playlist must NOT sign lan=1 or allow original LAN host.
	pubRedirectBase, _ := url.Parse("https://93.184.216.34/live/index.m3u8")
	redirectPlaylist := "#EXTM3U\n#EXTINF:4.0,\nseg_redir.ts\n#EXTINF:4.0,\nhttp://192.168.1.50/live/admin.ts\n"
	rewrittenRedir := h.rewriteHLSPlaylistWithSessionAndUser(redirectPlaylist, lanOrigin, pubRedirectBase, "ch-lan", "Stream", "", true, 1000, 0, "u1")
	if strings.Contains(rewrittenRedir, "192.168.1.50") || strings.Contains(rewrittenRedir, "&lan=1") {
		t.Fatalf("expected post-redirect cross-origin playlist to block LAN and never sign lan=1, got:\n%s", rewrittenRedir)
	}
	if !strings.Contains(rewrittenRedir, url.QueryEscape("https://93.184.216.34/live/seg_redir.ts")) || !strings.Contains(rewrittenRedir, "&lan=0") {
		t.Fatalf("expected post-redirect public segment signed with lan=0, got:\n%s", rewrittenRedir)
	}
}

func TestLiveTVStreamErrorRedactsUpstreamCredentials(t *testing.T) {
	h := New(nil, config.Default(t.TempDir()))
	defer h.Close()

	var failPlaylistRead bool
	errTransport := rtFunc(func(req *http.Request) (*http.Response, error) {
		if failPlaylistRead {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
				Body:       io.NopCloser(errReaderLiveTV{}),
			}, nil
		}
		return nil, &url.Error{
			Op:  "Get",
			URL: req.URL.String(),
			Err: errors.New("connection refused"),
		}
	})
	h.publicStreamClient = &http.Client{Transport: errTransport}
	h.streamClient = &http.Client{Transport: errTransport}

	assertRedacted := func(body string) {
		t.Helper()
		for _, secret := range []string{"iptvuser", "s3cr3tPass", "secretToken99", "93.184.216.34", "101.ts", "101.m3u8"} {
			if strings.Contains(body, secret) {
				t.Fatalf("error response leaked upstream secret %q in body: %s", secret, body)
			}
		}
	}

	// 1. Unsafe loopback URL with credentials -> 400 static message without URL
	recUnsafe := httptest.NewRecorder()
	h.ProxyChannelStream(recUnsafe, httptest.NewRequest(http.MethodGet, "/stream", nil), "ch-u", "http://iptvuser:s3cr3tPass@127.0.0.1:8080/live/secretToken99/101.ts")
	if recUnsafe.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", recUnsafe.Code)
	}
	assertRedacted(recUnsafe.Body.String())

	// 2. Direct HLS upstream connection error -> 502 static message without URL
	recHLS := httptest.NewRecorder()
	h.ProxyChannelStream(recHLS, httptest.NewRequest(http.MethodGet, "/stream", nil), "ch-hls", "http://iptvuser:s3cr3tPass@93.184.216.34:8080/live/secretToken99/101.m3u8")
	if recHLS.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", recHLS.Code)
	}
	assertRedacted(recHLS.Body.String())

	// 3. Multiplexed TS upstream connection error (b.initErr) -> 502 static message without URL
	recMux := httptest.NewRecorder()
	h.ProxyChannelStream(recMux, httptest.NewRequest(http.MethodGet, "/stream", nil), "ch-mux", "http://iptvuser:s3cr3tPass@93.184.216.34:8080/live/secretToken99/101.ts")
	if recMux.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", recMux.Code)
	}
	assertRedacted(recMux.Body.String())

	// 4. HLS playlist body read error -> 502 static message without URL
	failPlaylistRead = true
	recReadErr := httptest.NewRecorder()
	h.ProxyChannelStream(recReadErr, httptest.NewRequest(http.MethodGet, "/stream", nil), "ch-read", "http://iptvuser:s3cr3tPass@93.184.216.34:8080/live/secretToken99/101.m3u8")
	if recReadErr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", recReadErr.Code)
	}
	assertRedacted(recReadErr.Body.String())
}

type errReaderLiveTV struct{}

func (errReaderLiveTV) Read(_ []byte) (int, error) {
	return 0, errors.New("broken stream read")
}

func TestLiveTVSignedHLSRemoteAccessAndEXTM3UBodySniffing(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "livetv_remote_sniff.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	userRepo := sqlite.NewUserRepo(store)

	viewerPol := sqlite.DefaultUserPolicy(false)
	viewerPol.EnableLiveTvAccess = true
	viewerPol.EnableMediaPlayback = true
	viewerPol.EnableRemoteAccess = true
	viewer := &sqlite.UserRecord{ID: guid.New(), Name: "viewer", Policy: viewerPol}
	if err := userRepo.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	adminPol := sqlite.DefaultUserPolicy(true)
	adminPol.EnableRemoteAccess = false
	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: adminPol}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}

	var upURL string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/iptvuser/s3cr3t/101.ts":
			// Non-.m3u8 URL with video/mp2t Content-Type and UTF-8 BOM + whitespace before #EXTM3U!
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("\xef\xbb\xbf  \n#EXTM3U\n#EXTINF:4.0,\n" + upURL + "/live/iptvuser/s3cr3t/variant.bin\n"))
		case "/live/iptvuser/s3cr3t/variant.bin":
			// Sub-target also has non-.m3u8 extension and octet-stream Content-Type, returning #EXTM3U with credentials!
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\n" + upURL + "/live/iptvuser/s3cr3t/seg0.ts?tok=secret999\n"))
		default:
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte("MPEGTS-PAYLOAD"))
		}
	}))
	defer up.Close()
	upURL = up.URL

	cfg := config.Default(tmp)
	h := New(store, cfg)
	defer h.Close()
	h.SetUserRepo(userRepo)
	h.SetStreamClient(up.Client())

	h.mu.Lock()
	h.state.TunerHosts = []TunerHostInfo{{Id: "th-1", Type: "m3u", AllowPrivateNetwork: true}}
	h.state.Channels = []ChannelInfo{{
		Id:          "ch-sniff",
		Name:        "IPTV Sniff",
		Type:        "TvChannel",
		ChannelType: "TV",
		StreamUrl:   up.URL + "/live/iptvuser/s3cr3t/101.ts",
		TunerHostId: "th-1",
	}}
	h.mu.Unlock()

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		RequireAuth: func(next http.Handler) http.Handler { return next },
	})

	// 1. [M-01] Non-.m3u8 channel URL returning [BOM + whitespace]#EXTM3U is sniffed and rewritten in LiveStreamHub / handleStreamChannel!
	reqCh := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-sniff/Stream", nil)
	reqCh.RemoteAddr = "192.168.1.25:50000"
	reqCh = reqCh.WithContext(middleware.WithAuthContext(reqCh.Context(), &middleware.AuthContext{User: viewer}))
	recCh := httptest.NewRecorder()
	mux.ServeHTTP(recCh, reqCh)
	if recCh.Code != http.StatusOK {
		t.Fatalf("expected 200 on sniffed HLS channel stream, got %d %s", recCh.Code, recCh.Body.String())
	}
	masterBody := recCh.Body.String()
	if strings.Contains(masterBody, "\n"+up.URL) || strings.Contains(masterBody, "%EF%BB%BF") || !strings.Contains(masterBody, "Stream?target=") {
		t.Fatalf("expected #EXTM3U on .ts URL to be rewritten into signed proxy URLs without raw upstream URLs or BOM URI, got:\n%s", masterBody)
	}
	if !strings.Contains(recCh.Header().Get("Content-Type"), "mpegurl") {
		t.Fatalf("expected HLS Content-Type on sniffed playlist, got %q", recCh.Header().Get("Content-Type"))
	}

	// Non-admin calling ProxyChannelStream without channelID on a non-.m3u8 URL returning #EXTM3U must fail closed (502) and never leak raw #EXTM3U credentials!
	reqNoCh := httptest.NewRequest(http.MethodGet, "/LiveTv/Stream", nil)
	reqNoCh.RemoteAddr = "192.168.1.25:50009"
	reqNoCh = reqNoCh.WithContext(middleware.WithAuthContext(reqNoCh.Context(), &middleware.AuthContext{User: viewer}))
	recNoCh := httptest.NewRecorder()
	h.ProxyChannelStream(recNoCh, reqNoCh, "", up.URL+"/live/iptvuser/s3cr3t/101.ts")
	if recNoCh.Code != http.StatusBadGateway || strings.Contains(recNoCh.Body.String(), "s3cr3t") || strings.Contains(recNoCh.Body.String(), "#EXTM3U") {
		t.Fatalf("expected 502 fail-closed without leaking #EXTM3U credentials when channelID is empty for non-admin, got %d %q", recNoCh.Code, recNoCh.Body.String())
	}

	var variantSignedPath string
	for _, ln := range strings.Split(masterBody, "\n") {
		if strings.HasPrefix(ln, "Stream?target=") {
			variantSignedPath = "/LiveTv/Channels/ch-sniff/" + ln
			break
		}
	}
	if variantSignedPath == "" {
		t.Fatalf("missing signed variant URL in:\n%s", masterBody)
	}

	// Follow signed sub-target (.bin returning #EXTM3U with application/octet-stream) -> also sniffed & rewritten!
	reqVar := httptest.NewRequest(http.MethodGet, variantSignedPath, nil)
	reqVar.RemoteAddr = "192.168.1.25:50001"
	recVar := httptest.NewRecorder()
	mux.ServeHTTP(recVar, reqVar)
	if recVar.Code != http.StatusOK {
		t.Fatalf("expected 200 on sniffed variant sub-target, got %d %s", recVar.Code, recVar.Body.String())
	}
	varBody := recVar.Body.String()
	if strings.Contains(varBody, "\n"+up.URL) || !strings.Contains(varBody, "Stream?target=") {
		t.Fatalf("expected variant #EXTM3U to be rewritten via signed Stream?target=, got:\n%s", varBody)
	}

	var segSignedPath string
	for _, ln := range strings.Split(varBody, "\n") {
		if strings.HasPrefix(ln, "Stream?target=") {
			segSignedPath = "/LiveTv/Channels/ch-sniff/" + ln
			break
		}
	}
	if segSignedPath == "" {
		t.Fatalf("missing signed segment URL in:\n%s", varBody)
	}

	// 2. [H-09] Signed HLS target enforces both global EnableRemoteAccessGlobal and per-user EnableRemoteAccess on non-LAN IPs!
	// Remote IP succeeds initially when global remote access and viewer.Policy.EnableRemoteAccess are true.
	reqRemoteOK := httptest.NewRequest(http.MethodGet, segSignedPath, nil)
	reqRemoteOK.RemoteAddr = "8.8.8.8:51000"
	recRemoteOK := httptest.NewRecorder()
	mux.ServeHTTP(recRemoteOK, reqRemoteOK)
	if recRemoteOK.Code != http.StatusOK || recRemoteOK.Body.String() != "MPEGTS-PAYLOAD" {
		t.Fatalf("expected 200 on remote signed segment when remote access enabled, got %d %q", recRemoteOK.Code, recRemoteOK.Body.String())
	}

	// Disable per-user EnableRemoteAccess -> remote IP gets 403, while LAN IP still gets 200!
	viewer.Policy.EnableRemoteAccess = false
	if err := userRepo.UpdateUserPolicy(ctx, viewer.ID, viewer.Policy); err != nil {
		t.Fatal(err)
	}
	reqRemoteUserDenied := httptest.NewRequest(http.MethodGet, segSignedPath, nil)
	reqRemoteUserDenied.RemoteAddr = "8.8.8.8:51001"
	recRemoteUserDenied := httptest.NewRecorder()
	mux.ServeHTTP(recRemoteUserDenied, reqRemoteUserDenied)
	if recRemoteUserDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on remote signed segment when user EnableRemoteAccess=false, got %d", recRemoteUserDenied.Code)
	}
	// Direct channel stream from remote IP also denied when user EnableRemoteAccess=false.
	reqDirectRemoteDenied := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-sniff/Stream", nil)
	reqDirectRemoteDenied.RemoteAddr = "8.8.8.8:51002"
	reqDirectRemoteDenied = reqDirectRemoteDenied.WithContext(middleware.WithAuthContext(reqDirectRemoteDenied.Context(), &middleware.AuthContext{User: viewer}))
	recDirectRemoteDenied := httptest.NewRecorder()
	mux.ServeHTTP(recDirectRemoteDenied, reqDirectRemoteDenied)
	if recDirectRemoteDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on remote channel stream when user EnableRemoteAccess=false, got %d", recDirectRemoteDenied.Code)
	}
	// LAN IP still succeeds for the same signed URL.
	reqLANOK := httptest.NewRequest(http.MethodGet, segSignedPath, nil)
	reqLANOK.RemoteAddr = "192.168.1.25:51003"
	recLANOK := httptest.NewRecorder()
	mux.ServeHTTP(recLANOK, reqLANOK)
	if recLANOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on LAN signed segment even when EnableRemoteAccess=false, got %d", recLANOK.Code)
	}

	// Re-enable user remote access, disable global remote access -> remote IP denied (even for admin!), LAN IP allowed.
	viewer.Policy.EnableRemoteAccess = true
	_ = userRepo.UpdateUserPolicy(ctx, viewer.ID, viewer.Policy)
	globalOff := false
	cfg.EnableRemoteAccessGlobal = &globalOff

	reqGlobalDenied := httptest.NewRequest(http.MethodGet, segSignedPath, nil)
	reqGlobalDenied.RemoteAddr = "8.8.8.8:51004"
	recGlobalDenied := httptest.NewRecorder()
	mux.ServeHTTP(recGlobalDenied, reqGlobalDenied)
	if recGlobalDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on remote signed segment when EnableRemoteAccessGlobal=false, got %d", recGlobalDenied.Code)
	}
	reqAdminRemoteGlobalOff := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/ch-sniff/Stream", nil)
	reqAdminRemoteGlobalOff.RemoteAddr = "8.8.8.8:51005"
	reqAdminRemoteGlobalOff = reqAdminRemoteGlobalOff.WithContext(middleware.WithAuthContext(reqAdminRemoteGlobalOff.Context(), &middleware.AuthContext{User: admin}))
	recAdminRemoteGlobalOff := httptest.NewRecorder()
	mux.ServeHTTP(recAdminRemoteGlobalOff, reqAdminRemoteGlobalOff)
	if recAdminRemoteGlobalOff.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on remote channel stream when EnableRemoteAccessGlobal=false even for admin, got %d", recAdminRemoteGlobalOff.Code)
	}
}

func TestLiveTVXMLTVChannelAndProgramCaps(t *testing.T) {
	// 1. [H-13] parseXMLTVWithLimits caps channels at maxXMLTVChannels (20,000) and display-names per channel at 16,
	// while still parsing <programme> elements that follow skipped excess <channel> elements!
	var sb strings.Builder
	sb.Grow(1_600_000)
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><tv>`)
	sb.WriteString(`<channel id="ch-0">`)
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&sb, `<display-name>Name-%d</display-name>`, i)
	}
	sb.WriteString(`</channel>`)
	for i := 1; i < maxXMLTVChannels+50; i++ {
		fmt.Fprintf(&sb, `<channel id="ch-%d"><display-name>C%d</display-name></channel>`, i, i)
	}
	sb.WriteString(`<programme start="20261201120000 +0000" stop="20261201130000 +0000" channel="ch-0"><title>News</title></programme>`)
	sb.WriteString(`</tv>`)

	guide, err := ParseXMLTV(strings.NewReader(sb.String()))
	if err != nil {
		t.Fatalf("ParseXMLTV failed: %v", err)
	}
	if len(guide.Channels) != maxXMLTVChannels {
		t.Fatalf("H-13: expected channels capped at %d, got %d", maxXMLTVChannels, len(guide.Channels))
	}
	if len(guide.Channels[0].DisplayNames) != maxDisplayNamesPerChannel {
		t.Fatalf("H-13: expected display-names capped at %d, got %d", maxDisplayNamesPerChannel, len(guide.Channels[0].DisplayNames))
	}
	if len(guide.Programmes) != 1 || guide.Programmes[0].Title != "News" {
		t.Fatalf("H-13: expected trailing <programme> to still parse after channel cap, got %+v", guide.Programmes)
	}

	// 2. [H-13] applyXMLTVGuideWithMappingsLocked enforces maxTotalLiveTVPrograms (250,000) on fan-out newPrograms and merged Programs!
	h := New(nil, config.Default(t.TempDir()))
	defer h.Close()

	now := time.Now().UTC().Truncate(time.Hour)
	h.mu.Lock()
	h.state.Channels = []ChannelInfo{
		{Id: "c1", Name: "FanCh", TvgId: "epg-fan"},
		{Id: "c2", Name: "FanCh", TvgId: "epg-fan"},
		{Id: "c3", Name: "FanCh", TvgId: "epg-fan"},
		{Id: "c4", Name: "FanCh", TvgId: "epg-fan"},
		{Id: "c5", Name: "FanCh", TvgId: "epg-fan"},
		{Id: "c-keep", Name: "OtherCh", TvgId: "epg-other"},
	}
	for i := 0; i < 500; i++ {
		h.state.Programs = append(h.state.Programs, ProgramInfo{
			Id:        fmt.Sprintf("old-%d", i),
			ChannelId: "c-keep",
			Name:      "ExistingShow",
			StartDate: now,
			EndDate:   now.Add(time.Hour),
		})
	}
	progs := make([]XMLTVProgramme, 50_010) // 50,010 * 5 channels = 250,050 > maxTotalLiveTVPrograms
	for i := range progs {
		progs[i] = XMLTVProgramme{
			Channel: "epg-fan",
			Title:   "Show",
			Start:   now,
			Stop:    now.Add(30 * time.Minute),
		}
	}
	matched := h.applyXMLTVGuideWithMappingsLocked(&XMLTVGuide{Programmes: progs}, nil)
	totalGot := len(h.state.Programs)
	h.mu.Unlock()
	if len(matched) == 0 || totalGot != maxTotalLiveTVPrograms {
		t.Fatalf("H-13: expected merged Programs capped at %d, got %d (matched=%d)", maxTotalLiveTVPrograms, totalGot, len(matched))
	}
}

func TestLiveTVSignedStreamTokenRevocationAndHelpers(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default(dir)
	cfg.SimultaneousStreamLimit = 2
	st, err := sqlite.Open(filepath.Join(dir, "l02.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	userRepo := sqlite.NewUserRepo(st)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n")
		case "/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "TS-BYTES-OK")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	h := New(st, cfg)
	h.SetUserRepo(userRepo)
	h.SetTranscodeManager(mgr)
	h.SetStreamClient(upstream.Client())
	h.leaseTTL = 40 * time.Millisecond
	defer h.Close()

	chID := "ch-l02"
	h.mu.Lock()
	h.state.Channels = append(h.state.Channels, ChannelInfo{
		Id:        chID,
		Name:      "L02 News",
		StreamUrl: upstream.URL + "/live.m3u8",
	})
	h.state.ListingProviders = []ListingProviderInfo{
		{Id: "lp-active", Type: "xmltv", Path: "http://example.com/epg.xml"},
	}
	h.state.ProviderChannels = map[string][]ProviderChannelInfo{
		"lp-active": {
			{Id: "epg-1", DisplayNames: []string{"One", "1"}},
			{Id: "epg-1", DisplayNames: []string{"Dup"}},
			{Id: "", DisplayNames: []string{"Empty"}},
		},
	}
	h.mu.Unlock()

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableLiveTvAccess = true
	pol.EnableMediaPlayback = true
	pol.EnableRemoteAccess = true
	viewer := &sqlite.UserRecord{ID: guid.New(), Name: "viewer_l02", Policy: pol, Config: sqlite.DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	rawTok := "session-secret-token-alpha"
	if err := userRepo.CreateAccessToken(ctx, &sqlite.AccessTokenRecord{
		Token:    rawTok,
		UserID:   viewer.ID,
		DeviceID: "dev-l02",
		AppName:  "AmbraWeb",
	}); err != nil {
		t.Fatal(err)
	}
	wantTH := computeStreamTokenHash(rawTok)

	// 1. [L-02] User session stream embeds &th=<16-hex> in rewritten HLS URLs, succeeds while active, and returns 403 immediately on logout/revocation!
	reqPlaylist := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+chID+"/Stream", nil)
	reqPlaylist.RemoteAddr = "192.168.1.20:51000"
	reqPlaylist = reqPlaylist.WithContext(middleware.WithAuthContext(reqPlaylist.Context(), &middleware.AuthContext{
		User:  viewer,
		Token: rawTok,
	}))
	recPlaylist := httptest.NewRecorder()
	mux.ServeHTTP(recPlaylist, reqPlaylist)
	if recPlaylist.Code != http.StatusOK {
		t.Fatalf("expected 200 on initial HLS playlist, got %d %s", recPlaylist.Code, recPlaylist.Body.String())
	}
	plBody := recPlaylist.Body.String()
	if !strings.Contains(plBody, "&th="+wantTH) {
		t.Fatalf("L-02: expected rewritten HLS URLs to carry &th=%s, got:\n%s", wantTH, plBody)
	}

	var segRel string
	for _, ln := range strings.Split(plBody, "\n") {
		if strings.HasPrefix(ln, "Stream?target=") {
			segRel = "/LiveTv/Channels/" + chID + "/" + strings.TrimSpace(ln)
			break
		}
	}
	if segRel == "" {
		t.Fatalf("missing rewritten segment line in:\n%s", plBody)
	}

	// Unauthenticated HLS player request with signed URL succeeds while token row is active.
	reqSegOK := httptest.NewRequest(http.MethodGet, segRel, nil)
	reqSegOK.RemoteAddr = "192.168.1.20:51001"
	recSegOK := httptest.NewRecorder()
	mux.ServeHTTP(recSegOK, reqSegOK)
	if recSegOK.Code != http.StatusOK || recSegOK.Body.String() != "TS-BYTES-OK" {
		t.Fatalf("L-02: expected 200 on active token signed segment, got %d %q", recSegOK.Code, recSegOK.Body.String())
	}

	// Tampering or stripping th invalidates HMAC signature -> 403/401 (rejected).
	tamperedURL := strings.Replace(segRel, "&th="+wantTH, "&th=0000000000000000", 1)
	reqTamper := httptest.NewRequest(http.MethodGet, tamperedURL, nil)
	reqTamper.RemoteAddr = "192.168.1.20:51002"
	recTamper := httptest.NewRecorder()
	mux.ServeHTTP(recTamper, reqTamper)
	if recTamper.Code == http.StatusOK {
		t.Fatal("L-02: expected tampered th to fail HMAC verification")
	}

	// Revoke session token (logout) -> same previously valid signed segment URL immediately returns 403 Forbidden!
	if err := userRepo.DeleteAccessToken(ctx, rawTok); err != nil {
		t.Fatal(err)
	}
	reqSegRevoked := httptest.NewRequest(http.MethodGet, segRel, nil)
	reqSegRevoked.RemoteAddr = "192.168.1.20:51003"
	recSegRevoked := httptest.NewRecorder()
	mux.ServeHTTP(recSegRevoked, reqSegRevoked)
	if recSegRevoked.Code != http.StatusForbidden {
		t.Fatalf("L-02: expected 403 Forbidden after access_token deletion, got %d %s", recSegRevoked.Code, recSegRevoked.Body.String())
	}

	// 2. [L-02] API key session (uid == "", IsAPIKey == true, Token != "") also binds &th= and is invalidated when API key is revoked!
	apiTok := "api-key-secret-beta"
	if err := userRepo.CreateAPIKey(ctx, &sqlite.APIKeyRecord{Token: apiTok, AppName: "ExternalPlayer"}); err != nil {
		t.Fatal(err)
	}
	reqAPIPL := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+chID+"/Stream", nil)
	reqAPIPL.RemoteAddr = "192.168.1.21:51010"
	reqAPIPL = reqAPIPL.WithContext(middleware.WithAuthContext(reqAPIPL.Context(), &middleware.AuthContext{
		IsAPIKey: true,
		Token:    apiTok,
	}))
	recAPIPL := httptest.NewRecorder()
	mux.ServeHTTP(recAPIPL, reqAPIPL)
	if recAPIPL.Code != http.StatusOK {
		t.Fatalf("expected 200 on API key HLS playlist, got %d", recAPIPL.Code)
	}
	var apiSegRel string
	for _, ln := range strings.Split(recAPIPL.Body.String(), "\n") {
		if strings.HasPrefix(ln, "Stream?target=") {
			apiSegRel = "/LiveTv/Channels/" + chID + "/" + strings.TrimSpace(ln)
			break
		}
	}
	recAPISegOK := httptest.NewRecorder()
	reqAPISegOK := httptest.NewRequest(http.MethodGet, apiSegRel, nil)
	reqAPISegOK.RemoteAddr = "192.168.1.21:51011"
	mux.ServeHTTP(recAPISegOK, reqAPISegOK)
	if recAPISegOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on active API key signed segment, got %d", recAPISegOK.Code)
	}
	if _, err := st.Writer.ExecContext(ctx, `DELETE FROM api_keys WHERE token = ?`, apiTok); err != nil {
		t.Fatal(err)
	}
	recAPISegRev := httptest.NewRecorder()
	reqAPISegRev := httptest.NewRequest(http.MethodGet, apiSegRel, nil)
	reqAPISegRev.RemoteAddr = "192.168.1.21:51012"
	mux.ServeHTTP(recAPISegRev, reqAPISegRev)
	if recAPISegRev.Code != http.StatusForbidden {
		t.Fatalf("L-02: expected 403 after API key revocation, got %d", recAPISegRev.Code)
	}

	// Wait briefly for short leaseTTL timer to exercise expireStreamLease!
	time.Sleep(80 * time.Millisecond)

	// 3. Cover helper wrappers & edge branches (storedTokenMatchesStreamHash, signProxyTargetWithIAT, SnapshotProviderChannels, pruneOrphanedChannelMappings, tryAcquireLiveStreamSlot).
	if computeStreamTokenHash("") != "" {
		t.Fatal("expected empty token hash for empty input")
	}
	if _, ok := normalizeStreamTokenHash("bad-len"); ok {
		t.Fatal("expected normalizeStreamTokenHash to reject non-16-char input")
	}
	if _, ok := normalizeStreamTokenHash("zzzzzzzzzzzzzzzz"); ok {
		t.Fatal("expected normalizeStreamTokenHash to reject non-hex input")
	}
	if !storedTokenMatchesStreamHash("sha256:"+wantTH+"0011223344556677", wantTH) || storedTokenMatchesStreamHash("", wantTH) {
		t.Fatal("unexpected storedTokenMatchesStreamHash sha256-prefix result")
	}
	nowUnix := h.nowUTC().Unix()
	sigIAT := h.signProxyTargetWithIAT(chID, upstream.URL+"/seg0.ts", true, nowUnix, nowUnix+300)
	if _, _, ok := h.verifyProxyTargetWithIAT(chID, upstream.URL+"/seg0.ts", true, fmt.Sprintf("%d", nowUnix), fmt.Sprintf("%d", nowUnix+300), sigIAT); !ok {
		t.Fatal("expected verifyProxyTargetWithIAT to succeed")
	}
	sigNoIAT := h.signProxyTargetWithUserAndTH(chID, upstream.URL+"/seg0.ts", true, nowUnix+300, viewer.ID, "")
	if !h.verifyProxyTargetWithUserAndTH(chID, upstream.URL+"/seg0.ts", true, fmt.Sprintf("%d", nowUnix+300), viewer.ID, "", sigNoIAT) {
		t.Fatal("expected verifyProxyTargetWithUserAndTH to succeed")
	}
	if !h.isSignedStreamUserAllowed(ctx, viewer.ID) || !h.isSignedStreamAllowedForRequest(nil, viewer.ID) {
		t.Fatal("expected isSignedStreamUserAllowed / isSignedStreamAllowedForRequest true for active viewer")
	}
	reqChk := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+chID+"/Stream?target="+url.QueryEscape(upstream.URL+"/seg0.ts")+"&exp="+fmt.Sprintf("%d", nowUnix+300)+"&lan=1&sig="+h.signProxyTarget(chID, upstream.URL+"/seg0.ts", true, nowUnix+300), nil)
	reqChk.SetPathValue("Id", chID)
	if !h.hasValidSignedStreamTarget(reqChk) {
		t.Fatal("expected hasValidSignedStreamTarget true")
	}

	if pcs := h.SnapshotProviderChannels("lp-active"); len(pcs) != 3 {
		t.Fatalf("unexpected SnapshotProviderChannels(lp-active): %+v", pcs)
	}
	if mergedPCs := h.SnapshotProviderChannels(""); len(mergedPCs) != 1 || mergedPCs[0].Id != "epg-1" {
		t.Fatalf("unexpected merged SnapshotProviderChannels: %+v", mergedPCs)
	}
	if h.SnapshotProviderChannels("missing") != nil {
		t.Fatal("expected nil SnapshotProviderChannels for unknown provider")
	}

	reqSlot := httptest.NewRequest(http.MethodGet, "/LiveTv/Channels/"+chID+"/Stream?PlaySessionId=ps-slot-1", nil)
	reqSlot = reqSlot.WithContext(middleware.WithAuthContext(reqSlot.Context(), &middleware.AuthContext{User: viewer}))
	relSlot, okSlot := h.tryAcquireLiveStreamSlot(reqSlot, chID)
	if !okSlot {
		t.Fatal("expected tryAcquireLiveStreamSlot to succeed")
	}
	relSlot()

	// Seed compatext:state with active + orphaned channel_mappings and exercise loadManualChannelMappingsLocked & pruneOrphanedChannelMappings!
	_, _ = st.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		"compatext:state",
		`{"channel_mappings":{"lp-active":[{"Name":"`+chID+`","Value":"epg-1"},{"Name":"gone-ch","Value":"epg-2"},{"Name":"","Value":""}],"lp-orphan":[{"Name":"`+chID+`","Value":"epg-9"}]}}`,
		time.Now().UTC().Unix(),
	)
	h.mu.Lock()
	allMappings := h.loadManualChannelMappingsLocked(ctx)
	h.mu.Unlock()
	if len(allMappings["epg-1"]) != 1 || allMappings["epg-1"][0] != chID {
		t.Fatalf("unexpected loadManualChannelMappingsLocked: %+v", allMappings)
	}
	h.pruneOrphanedChannelMappings(ctx)
	var cleanedJSON string
	_ = st.Reader.QueryRowContext(ctx, `SELECT value_json FROM server_config WHERE key = ?`, "compatext:state").Scan(&cleanedJSON)
	if strings.Contains(cleanedJSON, "lp-orphan") || strings.Contains(cleanedJSON, "gone-ch") || !strings.Contains(cleanedJSON, "epg-1") {
		t.Fatalf("pruneOrphanedChannelMappings did not clean stale entries: %s", cleanedJSON)
	}

	var zeroH Handler
	c1, cl1 := zeroH.acquireStreamHTTPClient(true)
	cl1()
	c2, cl2 := zeroH.acquireStreamHTTPClient(false)
	cl2()
	c3, cl3 := zeroH.acquireMetadataHTTPClient(true)
	cl3()
	c4, cl4 := zeroH.acquireMetadataHTTPClient(false)
	cl4()
	if c1 == nil || c2 == nil || c3 == nil || c4 == nil {
		t.Fatal("expected non-nil safe fallback HTTP clients")
	}
	if err := zeroH.fetchHDHomeRunJSON(ctx, "http://127.0.0.1:8080/discover.json", "TestUA", &map[string]any{}); err == nil {
		t.Fatal("H-05: expected fetchHDHomeRunJSON to reject loopback URL when no custom client is set")
	}
}



