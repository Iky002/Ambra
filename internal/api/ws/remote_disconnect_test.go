package ws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestDisconnectRemoteClients(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_remote.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(userRepo, cfg, bus)
	hub := NewHub(authSvc, sessMgr, bus)
	hub.SetConfig(cfg)
	t.Cleanup(hub.Close)

	netutil.SetTrustedProxies([]string{"127.0.0.1/32"})
	t.Cleanup(func() { netutil.SetTrustedProxies(nil) })

	ctx := context.Background()
	u, err := authSvc.CreateUser(ctx, "remoteuser", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	authRes, err := authSvc.AuthenticateByName(ctx, "remoteuser", "pass1234", "", auth.ClientInfo{DeviceID: "dev-1"})
	if err != nil {
		t.Fatal(err)
	}
	apiKey, err := authSvc.CreateAPIKey(ctx, "test-key")
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(hub.ServeHTTP))
	t.Cleanup(ts.Close)
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	dial := func(token, xff string) *websocket.Conn {
		t.Helper()
		hdr := http.Header{}
		if xff != "" {
			hdr.Set("X-Forwarded-For", xff)
		}
		c, _, err := websocket.Dial(ctx, wsBase+"?api_key="+token, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatalf("dial ws (xff=%s): %v", xff, err)
		}
		return c
	}

	// Connect 3 clients: WAN user, LAN user, WAN API key.
	wanUserConn := dial(authRes.AccessToken, "203.0.113.50")
	defer wanUserConn.CloseNow()
	lanUserConn := dial(authRes.AccessToken, "")
	defer lanUserConn.CloseNow()
	wanAPIKeyConn := dial(apiKey.Token, "203.0.113.51")
	defer wanAPIKeyConn.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for hub.ClientCount() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ClientCount() != 3 {
		t.Fatalf("expected 3 connected WS clients, got %d", hub.ClientCount())
	}

	// Disable global remote access and disconnect remote clients.
	cfg.Update(func(c *config.Config) {
		f := false
		c.EnableRemoteAccessGlobal = &f
	})
	hub.DisconnectRemoteClients()

	// WAN user client must be disconnected; LAN user and API key must remain connected.
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		_, _, rErr := wanUserConn.Read(readCtx)
		if rErr != nil {
			break
		}
	}
	if got := hub.ClientCount(); got != 2 {
		t.Fatalf("expected 2 remaining clients (LAN user + API key), got %d", got)
	}
	_ = u
}

func TestDisconnectRemoteClientsReevaluatesTrustedProxies(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_trusted_proxy.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(userRepo, cfg, bus)
	hub := NewHub(authSvc, sessMgr, bus)
	hub.SetConfig(cfg)
	t.Cleanup(hub.Close)

	netutil.SetTrustedProxies([]string{"127.0.0.1/32"})
	t.Cleanup(func() { netutil.SetTrustedProxies(nil) })

	ctx := context.Background()
	if _, err := authSvc.CreateUser(ctx, "proxyuser", "pass1234", false); err != nil {
		t.Fatal(err)
	}
	authRes, err := authSvc.AuthenticateByName(ctx, "proxyuser", "pass1234", "", auth.ClientInfo{DeviceID: "dev-proxy"})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(hub.ServeHTTP))
	t.Cleanup(ts.Close)
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Connect 1 proxied client claiming LAN IP via X-Forwarded-For (wasLocal=true while 127.0.0.1 is trusted)
	// and 1 direct LAN client with no proxy headers.
	proxiedHdr := http.Header{"X-Forwarded-For": []string{"192.168.1.50"}}
	proxiedConn, _, err := websocket.Dial(ctx, wsBase+"?api_key="+authRes.AccessToken, &websocket.DialOptions{HTTPHeader: proxiedHdr})
	if err != nil {
		t.Fatalf("dial proxied ws: %v", err)
	}
	defer proxiedConn.CloseNow()

	directConn, _, err := websocket.Dial(ctx, wsBase+"?api_key="+authRes.AccessToken, nil)
	if err != nil {
		t.Fatalf("dial direct ws: %v", err)
	}
	defer directConn.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for hub.ClientCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ClientCount() != 2 {
		t.Fatalf("expected 2 connected WS clients, got %d", hub.ClientCount())
	}

	// Revoke 127.0.0.1 from TrustedProxies (nil defaults to loopback-trusted) and disable global remote access.
	netutil.SetTrustedProxies([]string{"10.99.99.99/32"})
	cfg.Update(func(c *config.Config) {
		f := false
		c.EnableRemoteAccessGlobal = &f
	})
	hub.DisconnectRemoteClients()

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if _, _, rErr := proxiedConn.Read(readCtx); rErr != nil {
			break
		}
	}
	if got := hub.ClientCount(); got != 1 {
		t.Fatalf("expected 1 remaining direct LAN client after proxy untrusted, got %d", got)
	}
}

func TestDisconnectRemoteClientsMultiValueProxyHeader(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_multival_proxy.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(userRepo, cfg, bus)
	hub := NewHub(authSvc, sessMgr, bus)
	hub.SetConfig(cfg)
	t.Cleanup(hub.Close)

	netutil.SetTrustedProxies([]string{"127.0.0.1/32"})
	t.Cleanup(func() { netutil.SetTrustedProxies(nil) })

	ctx := context.Background()
	if _, err := authSvc.CreateUser(ctx, "multivaluser", "pass1234", false); err != nil {
		t.Fatal(err)
	}
	authRes, err := authSvc.AuthenticateByName(ctx, "multivaluser", "pass1234", "", auth.ClientInfo{DeviceID: "dev-mv"})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(hub.ServeHTTP))
	t.Cleanup(ts.Close)
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Multi-value X-Forwarded-For with leading blank value followed by a LAN IP.
	proxiedHdr := http.Header{"X-Forwarded-For": []string{"", "192.168.1.50"}}
	proxiedConn, _, err := websocket.Dial(ctx, wsBase+"?api_key="+authRes.AccessToken, &websocket.DialOptions{HTTPHeader: proxiedHdr})
	if err != nil {
		t.Fatalf("dial multi-value proxied ws: %v", err)
	}
	defer proxiedConn.CloseNow()

	directConn, _, err := websocket.Dial(ctx, wsBase+"?api_key="+authRes.AccessToken, nil)
	if err != nil {
		t.Fatalf("dial direct ws: %v", err)
	}
	defer directConn.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for hub.ClientCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ClientCount() != 2 {
		t.Fatalf("expected 2 connected WS clients, got %d", hub.ClientCount())
	}

	// Revoke 127.0.0.1 from TrustedProxies and disable global remote access.
	// Because hasProxyHeaders must inspect all header values (not just Header.Get),
	// the multi-value proxied client must be disconnected while the direct client stays.
	netutil.SetTrustedProxies([]string{"10.99.99.99/32"})
	cfg.Update(func(c *config.Config) {
		f := false
		c.EnableRemoteAccessGlobal = &f
	})
	hub.DisconnectRemoteClients()

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if _, _, rErr := proxiedConn.Read(readCtx); rErr != nil {
			break
		}
	}
	if got := hub.ClientCount(); got != 1 {
		t.Fatalf("expected 1 remaining direct LAN client after revoking proxy for multi-value XFF, got %d", got)
	}
}

func TestDisconnectRemoteClientsMultiHopTrustedProxyChain(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_multihop_proxy.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(userRepo, cfg, bus)
	hub := NewHub(authSvc, sessMgr, bus)
	hub.SetConfig(cfg)
	t.Cleanup(hub.Close)

	// Initially trust both loopback (127.0.0.1) and upstream edge proxy (203.0.113.10).
	netutil.SetTrustedProxies([]string{"127.0.0.1/32", "203.0.113.10/32"})
	t.Cleanup(func() { netutil.SetTrustedProxies(nil) })

	ctx := context.Background()
	if _, err := authSvc.CreateUser(ctx, "multihopuser", "pass1234", false); err != nil {
		t.Fatal(err)
	}
	authRes, err := authSvc.AuthenticateByName(ctx, "multihopuser", "pass1234", "", auth.ClientInfo{DeviceID: "dev-mh"})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(hub.ServeHTTP))
	t.Cleanup(ts.Close)
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Multi-hop XFF: client claims 192.168.1.50 via upstream proxy 203.0.113.10 -> 127.0.0.1.
	multiHopHdr := http.Header{"X-Forwarded-For": []string{"192.168.1.50, 203.0.113.10"}}
	multiHopConn, _, err := websocket.Dial(ctx, wsBase+"?api_key="+authRes.AccessToken, &websocket.DialOptions{HTTPHeader: multiHopHdr})
	if err != nil {
		t.Fatalf("dial multi-hop ws: %v", err)
	}
	defer multiHopConn.CloseNow()

	// Single-hop LAN XFF via 127.0.0.1 (stays trusted when only 203.0.113.10 is removed).
	lanHopHdr := http.Header{"X-Forwarded-For": []string{"192.168.1.60"}}
	lanHopConn, _, err := websocket.Dial(ctx, wsBase+"?api_key="+authRes.AccessToken, &websocket.DialOptions{HTTPHeader: lanHopHdr})
	if err != nil {
		t.Fatalf("dial lan-hop ws: %v", err)
	}
	defer lanHopConn.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for hub.ClientCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ClientCount() != 2 {
		t.Fatalf("expected 2 connected WS clients, got %d", hub.ClientCount())
	}

	// Remove 203.0.113.10 from TrustedProxies while keeping 127.0.0.1 trusted, and disable remote access.
	netutil.SetTrustedProxies([]string{"127.0.0.1/32"})
	cfg.Update(func(c *config.Config) {
		f := false
		c.EnableRemoteAccessGlobal = &f
	})
	hub.DisconnectRemoteClients()

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if _, _, rErr := multiHopConn.Read(readCtx); rErr != nil {
			break
		}
	}
	if got := hub.ClientCount(); got != 1 {
		t.Fatalf("expected multi-hop client disconnected and 1 single-hop LAN client remaining, got %d", got)
	}
}

func TestCloneBoundedProxyHeadersRetainsRightmostAndFreshUserPolicyDisconnect(t *testing.T) {
	// 1. cloneBoundedProxyHeaders keeps trailing maxProxyHeaderValues for X-Real-IP and CF-Connecting-IP.
	inHdr := http.Header{}
	for i := 0; i < maxProxyHeaderValues+4; i++ {
		inHdr.Add("X-Real-IP", "192.168.1.5")
		inHdr.Add("CF-Connecting-IP", "10.0.0.5")
	}
	inHdr.Add("X-Real-IP", "203.0.113.91")
	inHdr.Add("CF-Connecting-IP", "203.0.113.92")

	cloned := cloneBoundedProxyHeaders(inHdr)
	xriVals := cloned.Values("X-Real-Ip")
	cfVals := cloned.Values("Cf-Connecting-Ip")
	if len(xriVals) != maxProxyHeaderValues || xriVals[len(xriVals)-1] != "203.0.113.91" {
		t.Fatalf("expected trailing X-Real-IP 203.0.113.91 retained, got %v", xriVals)
	}
	if len(cfVals) != maxProxyHeaderValues || cfVals[len(cfVals)-1] != "203.0.113.92" {
		t.Fatalf("expected trailing CF-Connecting-IP 203.0.113.92 retained, got %v", cfVals)
	}

	// 2. DisconnectRemoteClients resolves fresh user EnableRemoteAccess from DB rather than stale connect-time c.user.
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_fresh_pol.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(userRepo, cfg, bus)
	hub := NewHub(authSvc, sessMgr, bus)
	hub.SetConfig(cfg)
	hub.SetUserLookup(userRepo.GetUserByID)
	t.Cleanup(hub.Close)

	netutil.SetTrustedProxies([]string{"127.0.0.1/32"})
	t.Cleanup(func() { netutil.SetTrustedProxies(nil) })

	ctx := context.Background()
	u, err := authSvc.CreateUser(ctx, "freshuser", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	authRes, err := authSvc.AuthenticateByName(ctx, "freshuser", "pass1234", "", auth.ClientInfo{DeviceID: "dev-fresh"})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(hub.ServeHTTP))
	t.Cleanup(ts.Close)
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Connect over WAN while EnableRemoteAccess=true (global remote access remains true!).
	wanHdr := http.Header{"X-Forwarded-For": []string{"203.0.113.55"}}
	conn, _, err := websocket.Dial(ctx, wsBase+"?api_key="+authRes.AccessToken, &websocket.DialOptions{HTTPHeader: wanHdr})
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for hub.ClientCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.ClientCount() != 1 {
		t.Fatalf("expected 1 connected WS client, got %d", hub.ClientCount())
	}

	// Update per-user EnableRemoteAccess=false in DB (while global remote access stays enabled).
	pol := u.Policy
	pol.EnableRemoteAccess = false
	if err := userRepo.UpdateUserPolicy(ctx, u.ID, pol); err != nil {
		t.Fatal(err)
	}

	hub.DisconnectRemoteClients()

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if _, _, rErr := conn.Read(readCtx); rErr != nil {
			break
		}
	}
	if got := hub.ClientCount(); got != 0 {
		t.Fatalf("expected remote client disconnected via fresh user policy lookup, got %d", got)
	}
}

func TestWSHelperBranchesAndCurrentUserResolution(t *testing.T) {
	ctx := context.Background()

	// 1. truncateProxyHeaderValue & cloneBoundedProxyHeaders edge branches
	short := "192.168.1.10"
	if got := truncateProxyHeaderValue(short, true); got != short {
		t.Fatalf("expected short header preserved, got %q", got)
	}
	longNoComma := strings.Repeat("a", maxProxyHeaderValueBytes+32)
	if got := truncateProxyHeaderValue(longNoComma, false); len(got) != maxProxyHeaderValueBytes {
		t.Fatalf("expected leftmost truncation to %d bytes, got %d", maxProxyHeaderValueBytes, len(got))
	}
	if got := truncateProxyHeaderValue(longNoComma, true); got != "invalid" {
		t.Fatalf("expected rightmost truncation without comma to return invalid, got %q", got)
	}
	longWithComma := strings.Repeat("10.0.0.1,", 80) + "203.0.113.77"
	if got := truncateProxyHeaderValue(longWithComma, true); !strings.HasSuffix(got, "203.0.113.77") {
		t.Fatalf("expected rightmost truncation to keep trailing IP, got %q", got)
	}
	if cloneBoundedProxyHeaders(nil) != nil {
		t.Fatal("expected nil header clone on empty map")
	}
	many := http.Header{}
	for _, ip := range []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6", "7.7.7.7", "8.8.8.8", "9.9.9.9", "10.10.10.10"} {
		many.Add("X-Real-IP", ip)
	}
	clonedHdr := cloneBoundedProxyHeaders(many)
	if got := clonedHdr.Values("X-Real-IP"); len(got) != maxProxyHeaderValues || got[len(got)-1] != "10.10.10.10" {
		t.Fatalf("expected trailing %d X-Real-IP values ending with 10.10.10.10, got %v", maxProxyHeaderValues, got)
	}

	// 2. cloneSessionForUser pointer/slice fields
	audIdx := 2
	subIdx := 4
	origSess := dto.SessionInfo{
		Id:                 "sess-clone-1",
		PlayableMediaTypes: []string{"Video", "Audio"},
		SupportedCommands:  []string{"Pause", "Seek"},
		AdditionalUsers:    []dto.SessionUserInfo{{UserId: "u2", UserName: "bob"}},
		PlayState: dto.PlayerStateInfo{
			AudioStreamIndex:    &audIdx,
			SubtitleStreamIndex: &subIdx,
		},
		NowPlayingItem: &dto.BaseItemDto{
			Id:           "item-1",
			Path:         "/secret/movie.mkv",
			MediaSources: []dto.MediaSourceInfo{{Id: "ms-1", Path: "/secret/movie.mkv"}},
			MediaStreams: []dto.MediaStream{{Index: 0, Type: "Video"}},
		},
	}
	clonedSess := cloneSessionForUser(origSess)
	*origSess.PlayState.AudioStreamIndex = 99
	*origSess.PlayState.SubtitleStreamIndex = 88
	origSess.PlayableMediaTypes[0] = "Mutated"
	if *clonedSess.PlayState.AudioStreamIndex != 2 || *clonedSess.PlayState.SubtitleStreamIndex != 4 {
		t.Fatal("expected deep-copied PlayState stream index pointers")
	}
	if clonedSess.PlayableMediaTypes[0] != "Video" || clonedSess.NowPlayingItem.Path != "" {
		t.Fatalf("expected independent slice & sanitized path, got %+v", clonedSess)
	}

	// 3. resolveCurrentClientUser fallback chain (lookupFn -> sessionMgr -> authSvc -> c.user)
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_resolve_user.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(userRepo, cfg, bus)

	u, err := authSvc.CreateUser(ctx, "chainuser", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	authRes, err := authSvc.AuthenticateByName(ctx, "chainuser", "pass1234", "", auth.ClientInfo{DeviceID: "dev-chain"})
	if err != nil {
		t.Fatal(err)
	}

	hub := NewHub(authSvc, sessMgr, bus)
	t.Cleanup(hub.Close)

	if gotU, ok := hub.resolveCurrentClientUser(ctx, nil, nil); gotU != nil || ok {
		t.Fatal("expected nil,false on nil clientConn")
	}

	// lookupFn ErrNotFound
	c := &clientConn{userID: u.ID, token: authRes.AccessToken, user: u}
	if _, ok := hub.resolveCurrentClientUser(ctx, c, func(context.Context, string) (*sqlite.UserRecord, error) {
		return nil, sqlite.ErrNotFound
	}); ok {
		t.Fatal("expected false when lookupFn returns ErrNotFound")
	}

	// sessionMgr hit & ErrNotFound
	if gotU, ok := hub.resolveCurrentClientUser(ctx, c, nil); !ok || gotU == nil || gotU.ID != u.ID {
		t.Fatalf("expected sessionMgr lookup hit, got u=%v ok=%v", gotU, ok)
	}
	missingConn := &clientConn{userID: "non-existent-uid", user: u}
	if _, ok := hub.resolveCurrentClientUser(ctx, missingConn, nil); ok {
		t.Fatal("expected false when sessionMgr returns ErrNotFound")
	}

	// authSvc fallback (no sessionMgr)
	hubAuthOnly := NewHub(authSvc, nil, bus)
	t.Cleanup(hubAuthOnly.Close)
	tokenConn := &clientConn{token: authRes.AccessToken, user: u}
	if gotU, ok := hubAuthOnly.resolveCurrentClientUser(ctx, tokenConn, nil); !ok || gotU == nil || gotU.ID != u.ID {
		t.Fatalf("expected authSvc ValidateToken hit, got u=%v ok=%v", gotU, ok)
	}
	badTokenConn := &clientConn{token: "invalid-token", user: u}
	if _, ok := hubAuthOnly.resolveCurrentClientUser(ctx, badTokenConn, nil); ok {
		t.Fatal("expected false on unauthorized token")
	}

	// Static c.user fallback (no lookupFn, no sessionMgr, no authSvc)
	hubBare := NewHub(nil, nil, bus)
	t.Cleanup(hubBare.Close)
	disabledUser := *u
	disabledUser.IsDisabled = true
	if _, ok := hubBare.resolveCurrentClientUser(ctx, &clientConn{user: &disabledUser}, nil); ok {
		t.Fatal("expected false on disabled static c.user")
	}
	if gotU, ok := hubBare.resolveCurrentClientUser(ctx, &clientConn{user: u}, nil); !ok || gotU != u {
		t.Fatal("expected true on enabled static c.user")
	}
}




