package wasmhost

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/tetratelabs/wazero/sys"
)

func TestAuditV0109_M31_RejectsManifestSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix")
	}
	ctx := context.Background()
	host, err := NewHost(ctx)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	defer host.Close(ctx)

	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")
	outsideDir := filepath.Join(tmp, "outside")
	escapedPluginDir := filepath.Join(pluginsDir, "escaped-manifest")
	if err := os.MkdirAll(escapedPluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	outsideManifest := filepath.Join(outsideDir, "manifest.json")
	if err := os.WriteFile(outsideManifest, []byte(`{"Id":"escaped","Name":"Escaped","Enabled":true,"WasmFile":"ok.wasm"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(escapedPluginDir, "ok.wasm"), buildNoopModule(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideManifest, filepath.Join(escapedPluginDir, "manifest.json")); err != nil {
		t.Fatal(err)
	}

	reg := plugins.NewRegistry()
	n, err := host.LoadFromDir(ctx, pluginsDir, reg)
	if err != nil {
		t.Fatalf("LoadFromDir: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected symlink-escaped manifest to be rejected (loaded=0), got %d", n)
	}
}

// buildAmbraNotifyStdinLogModule constructs a WebAssembly 1.0 module that exports "ambra_notify" () -> (i32).
// When called, it reads the JSON notification Request from WASI stdin (fd 0) into memory[32..],
// forwards those exact bytes to ambra.log(1, 32, nread), and returns 0.
func buildAmbraNotifyStdinLogModule() []byte {
	wasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}

	// Types:
	// 0: (i32,i32,i32,i32)->(i32) [fd_read]
	// 1: (i32,i32,i32)->()        [ambra.log]
	// 2: ()->(i32)                [ambra_notify]
	var typeSec []byte
	typeSec = appendULEB128(typeSec, 3)
	typeSec = append(typeSec, 0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f)
	typeSec = append(typeSec, 0x60, 3, 0x7f, 0x7f, 0x7f, 0)
	typeSec = append(typeSec, 0x60, 0, 1, 0x7f)
	wasm = appendSection(wasm, 1, typeSec)

	// Imports:
	// 0: wasi_snapshot_preview1.fd_read (type 0)
	// 1: ambra.log (type 1)
	var importSec []byte
	importSec = appendULEB128(importSec, 2)
	importSec = appendStr(importSec, "wasi_snapshot_preview1")
	importSec = appendStr(importSec, "fd_read")
	importSec = append(importSec, 0x00, 0x00)
	importSec = appendStr(importSec, "ambra")
	importSec = appendStr(importSec, "log")
	importSec = append(importSec, 0x00, 0x01)
	wasm = appendSection(wasm, 2, importSec)

	// Function section: func 2 has type 2
	wasm = appendSection(wasm, 3, []byte{1, 2})

	// Memory section: 1 page
	wasm = appendSection(wasm, 5, []byte{1, 0x00, 1})

	// Export section: "memory" and "ambra_notify"
	var exportSec []byte
	exportSec = appendULEB128(exportSec, 2)
	exportSec = appendStr(exportSec, "memory")
	exportSec = append(exportSec, 0x02, 0x00)
	exportSec = appendStr(exportSec, "ambra_notify")
	exportSec = append(exportSec, 0x00, 0x02)
	wasm = appendSection(wasm, 7, exportSec)

	// Code section for ambra_notify:
	// iovec at mem[0] = {ptr: 32, len: 4096}, nread at mem[8]
	// fd_read(0, 0, 1, 8) -> drop
	// ambra.log(1, 32, i32.load(8))
	// return 0
	var body []byte
	body = append(body, 0x00)             // 0 locals
	body = append(body, 0x41, 0x00)       // fd = 0 (stdin)
	body = append(body, 0x41, 0x00)       // iovs = 0
	body = append(body, 0x41, 0x01)       // iovs_len = 1
	body = append(body, 0x41, 0x08)       // nread_ptr = 8
	body = append(body, 0x10, 0x00)       // call fd_read
	body = append(body, 0x1a)             // drop
	body = append(body, 0x41, 0x01)       // level = 1
	body = append(body, 0x41, 0x20)       // msgPtr = 32
	body = append(body, 0x41, 0x08)       // addr = 8
	body = append(body, 0x28, 0x02, 0x00) // i32.load align=4 offset=0
	body = append(body, 0x10, 0x01)       // call ambra.log
	body = append(body, 0x41, 0x00)       // return 0
	body = append(body, 0x0b)             // end

	var codeSec []byte
	codeSec = appendULEB128(codeSec, 1)
	codeSec = appendULEB128(codeSec, uint32(len(body)))
	codeSec = append(codeSec, body...)
	wasm = appendSection(wasm, 10, codeSec)

	// Data section: mem[0..8] = {ptr: 32, len: 4096}
	var initMem [8]byte
	binary.LittleEndian.PutUint32(initMem[0:4], 32)
	binary.LittleEndian.PutUint32(initMem[4:8], 4096)
	var dataSec []byte
	dataSec = appendULEB128(dataSec, 1)
	dataSec = append(dataSec, 0x00, 0x41, 0x00, 0x0b)
	dataSec = appendULEB128(dataSec, uint32(len(initMem)))
	dataSec = append(dataSec, initMem[:]...)
	wasm = appendSection(wasm, 11, dataSec)
	return wasm
}

func TestAuditV0112_RedirectAllowedHostsEnforcementAndWasmNotifier(t *testing.T) {
	ctx := context.Background()
	host, err := NewHost(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(ctx)

	// H-12: Target server on "localhost" (unallowed) vs initial server on "127.0.0.1" (allowed).
	var unallowedHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unallowedHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Name":"ShouldNeverReach"}`))
	}))
	defer evilSrv.Close()
	evilParsed, _ := url.Parse(evilSrv.URL)
	unallowedRedirectURL := "http://localhost:" + evilParsed.Port() + "/secret"

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok-hop" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Name":"AllowedRedirectOK"}`))
			return
		}
		if r.URL.Path == "/redir-allowed" {
			http.Redirect(w, r, "/ok-hop", http.StatusFound)
			return
		}
		http.Redirect(w, r, unallowedRedirectURL, http.StatusFound)
	}))
	defer redirSrv.Close()

	host.SetHTTPClient(redirSrv.Client())

	// 1. 302 redirect from allowed 127.0.0.1 to unallowed "localhost" MUST fail with HostHTTPErrForbidden (-3).
	reqEvilJSON, _ := json.Marshal(hostHTTPRequestPayload{
		Method: http.MethodGet,
		URL:    redirSrv.URL + "/redir-evil",
	})
	wasmEvil := buildAmbraHTTPAndLogModule("check-redir", string(reqEvilJSON), 4096)
	plugEvil, err := host.LoadModuleWithAllowedHosts(
		ctx,
		plugins.Manifest{ID: "ext.redir.block", Enabled: true, Kinds: []plugins.Kind{plugins.KindMetadata}},
		[]string{"127.0.0.1"},
		wasmEvil,
		5*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = plugEvil.FetchMetadata(ctx, plugins.MediaQuery{Title: "Test"})
	if err == nil {
		t.Fatal("expected 302 redirect to unallowed host to fail")
	}
	var exitErr *sys.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != uint32(-HostHTTPErrForbidden) {
		t.Fatalf("expected HostHTTPErrForbidden exit code %d, got err=%v", -HostHTTPErrForbidden, err)
	}
	if unallowedHits.Load() != 0 {
		t.Fatalf("unallowed redirect target was contacted %d times!", unallowedHits.Load())
	}

	// 2. 302 redirect staying on allowed host 127.0.0.1 succeeds!
	reqAllowedJSON, _ := json.Marshal(hostHTTPRequestPayload{
		Method: http.MethodGet,
		URL:    redirSrv.URL + "/redir-allowed",
	})
	wasmOK := buildAmbraHTTPAndLogModule("check-ok", string(reqAllowedJSON), 4096)
	plugOK, err := host.LoadModuleWithAllowedHosts(
		ctx,
		plugins.Manifest{ID: "ext.redir.ok", Enabled: true, Kinds: []plugins.Kind{plugins.KindMetadata}},
		[]string{"127.0.0.1"},
		wasmOK,
		5*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	// FetchMetadata parses the stdout hostHTTPResponsePayload (which has Body string, Status int — valid JSON object)
	if _, err := plugOK.FetchMetadata(ctx, plugins.MediaQuery{Title: "OK"}); err != nil {
		t.Fatalf("expected 302 redirect to allowed host 127.0.0.1 to succeed, got %v", err)
	}

	// 3. 3.1-5: WasmPlugin.Notify returns nil cleanly when ambra_notify is NOT exported.
	noNotifyPlug, err := host.LoadModule(
		ctx,
		plugins.Manifest{ID: "ext.no.notify", Enabled: true, Kinds: []plugins.Kind{plugins.KindMetadata}},
		buildNoopModule(),
		time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := noNotifyPlug.Notify(ctx, plugins.NotificationPayload{Event: "playback.start", Title: "Movie"}); err != nil {
		t.Fatalf("expected nil error when ambra_notify is not exported, got %v", err)
	}

	// 4. 3.1-5: WasmPlugin.Notify invokes exported ambra_notify and forwards JSON event payload!
	var (
		logMu      sync.Mutex
		loggedMsgs []string
	)
	host.mu.Lock()
	host.logHook = func(pluginID string, level uint32, msg string) {
		if pluginID == "ext.with.notify" {
			logMu.Lock()
			loggedMsgs = append(loggedMsgs, msg)
			logMu.Unlock()
		}
	}
	host.mu.Unlock()

	notifyPlug, err := host.LoadModule(
		ctx,
		plugins.Manifest{ID: "ext.with.notify", Enabled: true, Kinds: []plugins.Kind{plugins.KindNotifier}},
		buildAmbraNotifyStdinLogModule(),
		2*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = notifyPlug.Configure(map[string]any{"webhook": "https://hooks.example.test", "enabled": true})

	reg := plugins.NewRegistry()
	reg.Register(notifyPlug)
	notifiers := reg.Notifiers()
	if len(notifiers) != 1 {
		t.Fatalf("expected WasmPlugin registered in registry.Notifiers(), got %d", len(notifiers))
	}
	if err := notifiers[0].Notify(ctx, plugins.NotificationPayload{
		Event:   "library.item_added",
		Title:   "Dune: Part Two",
		Message: "Added to Movies",
	}); err != nil {
		t.Fatalf("WasmPlugin.Notify failed: %v", err)
	}

	logMu.Lock()
	defer logMu.Unlock()
	if len(loggedMsgs) != 1 || !strings.Contains(loggedMsgs[0], `"action":"notify"`) || !strings.Contains(loggedMsgs[0], `"Dune: Part Two"`) {
		t.Fatalf("expected ambra_notify to receive JSON notification envelope, got %+v", loggedMsgs)
	}
}

func TestWasmResolveStreamAllowedHostsNoLoopbackAndRedirectHeaderStrip(t *testing.T) {
	ctx := context.Background()
	host, err := NewHost(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(ctx)

	// 1. Production mode (!customHTTP): ResolveStream blocks loopback and private LAN IPs even with wildcard AllowedHosts
	for _, blockedURL := range []string{
		"http://127.0.0.1:8096/System/Info",
		"http://[::1]:8096/System/Info",
		"http://localhost:8096/System/Info",
		"http://192.168.1.20:8080/video.mp4",
		"ftp://93.184.216.34/video.mp4",
	} {
		outJSON := `{"URL":"` + blockedURL + `","Is302":true}`
		plug, err := host.LoadModuleWithAllowedHosts(
			ctx,
			plugins.Manifest{ID: "ext.stream.ssrf", Enabled: true, Kinds: []plugins.Kind{plugins.KindStream}},
			[]string{"*"},
			buildWasiOutputModule(1, outJSON, false, 0),
			2*time.Second,
		)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := plug.ResolveStream(ctx, "/media/test.strm"); err == nil || res != nil {
			t.Fatalf("expected ResolveStream to reject unsafe URL %q, got res=%+v err=%v", blockedURL, res, err)
		}
	}

	// 2. ResolveStream enforces AllowedHosts (both non-empty mismatch and empty fail-closed!)
	pubStreamJSON := `{"URL":"https://93.184.216.34/movie.mkv","Is302":true}`
	emptyAllowedPlug, err := host.LoadModule(
		ctx,
		plugins.Manifest{ID: "ext.stream.emptyhosts", Enabled: true, Kinds: []plugins.Kind{plugins.KindStream}},
		buildWasiOutputModule(1, pubStreamJSON, false, 0),
		2*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := emptyAllowedPlug.ResolveStream(ctx, "/media/test.strm"); err == nil || !strings.Contains(err.Error(), "AllowedHosts") {
		t.Fatalf("expected ResolveStream to fail closed when AllowedHosts is empty, got res=%+v err=%v", res, err)
	}

	disallowedPlug, err := host.LoadModuleWithAllowedHosts(
		ctx,
		plugins.Manifest{ID: "ext.stream.hostcheck", Enabled: true, Kinds: []plugins.Kind{plugins.KindStream}},
		[]string{"cdn.example.com"},
		buildWasiOutputModule(1, pubStreamJSON, false, 0),
		2*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := disallowedPlug.ResolveStream(ctx, "/media/test.strm"); err == nil || !strings.Contains(err.Error(), "AllowedHosts") {
		t.Fatalf("expected ResolveStream to reject URL outside AllowedHosts, got res=%+v err=%v", res, err)
	}

	allowedPlug, err := host.LoadModuleWithAllowedHosts(
		ctx,
		plugins.Manifest{ID: "ext.stream.hostok", Enabled: true, Kinds: []plugins.Kind{plugins.KindStream}},
		[]string{"93.184.216.34"},
		buildWasiOutputModule(1, pubStreamJSON, false, 0),
		2*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := allowedPlug.ResolveStream(ctx, "/media/test.strm"); err != nil || res == nil || res.URL != "https://93.184.216.34/movie.mkv" {
		t.Fatalf("expected ResolveStream to allow matching host, got res=%+v err=%v", res, err)
	}

	// 3. wrapWasmHTTPClient strips sensitive headers (including Client-Key) & Referer BEFORE calling prevCheck, and denies cross-origin body redirects
	var sawAtPrevCheck http.Header
	baseWithPrev := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			sawAtPrevCheck = req.Header.Clone()
			return nil
		},
	}
	wrapped := wrapWasmHTTPClient(baseWithPrev, true)

	prevReq, _ := http.NewRequest(http.MethodGet, "https://origin.example.com/a", nil)
	nextReq, _ := http.NewRequest(http.MethodGet, "https://cdn.example.com/b", nil)
	for _, hdr := range wasmSensitiveRedirectHeaders {
		nextReq.Header.Set(hdr, "secret-"+hdr)
	}
	nextReq.Header.Set("Client-Key", "secret-client-key")
	nextReq.Header.Set("X-Keep", "ok")
	if err := wrapped.CheckRedirect(nextReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("CheckRedirect failed: %v", err)
	}
	for _, hdr := range wasmSensitiveRedirectHeaders {
		if got := sawAtPrevCheck.Get(hdr); got != "" {
			t.Fatalf("expected %s stripped BEFORE prevCheck ran, got %q", hdr, got)
		}
	}
	if got := sawAtPrevCheck.Get("Client-Key"); got != "" {
		t.Fatalf("expected Client-Key stripped on cross-origin redirect, got %q", got)
	}
	if sawAtPrevCheck.Get("X-Keep") != "ok" {
		t.Fatal("expected non-sensitive header preserved")
	}

	bodyNextReq, _ := http.NewRequest(http.MethodPost, "https://cdn.example.com/login", strings.NewReader("secret"))
	if err := wrapped.CheckRedirect(bodyNextReq, []*http.Request{prevReq}); err == nil || !strings.Contains(err.Error(), "cross-origin redirect with request body denied") {
		t.Fatalf("expected cross-origin body redirect denied in wrapWasmHTTPClient, got %v", err)
	}
}

func TestWasmSandboxEmptyAllowedHostsFailClosedAndCompiledModuleCleanup(t *testing.T) {
	ctx := context.Background()
	host, err := NewHost(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(ctx)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Name":"ShouldNotReach"}`))
	}))
	defer srv.Close()
	host.SetHTTPClient(srv.Client())

	// 1. hostHTTPRequest MUST fail closed with HostHTTPErrForbidden (-3) when AllowedHosts is empty.
	reqJSON, _ := json.Marshal(hostHTTPRequestPayload{Method: http.MethodGet, URL: srv.URL + "/probe"})
	emptyPlug, err := host.LoadModule(
		ctx,
		plugins.Manifest{ID: "ext.empty.allowed", Enabled: true, Kinds: []plugins.Kind{plugins.KindMetadata}},
		buildAmbraHTTPAndLogModule("empty-allowed", string(reqJSON), 4096),
		2*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = emptyPlug.FetchMetadata(ctx, plugins.MediaQuery{Title: "FailClosed"})
	var exitErr *sys.ExitError
	if !errors.As(err, &exitErr) || int32(exitErr.ExitCode()) != -HostHTTPErrForbidden {
		t.Fatalf("expected HostHTTPErrForbidden (%d) when AllowedHosts is empty, got err=%v", -HostHTTPErrForbidden, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected zero outbound HTTP hits when AllowedHosts is empty, got %d", hits.Load())
	}

	// 2. wrapWasmHTTPClient CheckRedirect MUST fail closed when wasmCallContext has empty allowedHosts.
	wrapped := wrapWasmHTTPClient(&http.Client{}, true)
	emptyCallCtx := context.WithValue(ctx, wasmCallCtxKey{}, wasmCallContext{pluginID: "ext.empty", allowedHosts: nil})
	redirReq, _ := http.NewRequestWithContext(emptyCallCtx, http.MethodGet, "https://93.184.216.34/next", nil)
	if err := wrapped.CheckRedirect(redirReq, nil); !errors.Is(err, errRedirectHostForbidden) {
		t.Fatalf("expected errRedirectHostForbidden for empty allowedHosts in CheckRedirect, got %v", err)
	}

	// 3. WasmPlugin.Close waits for in-flight invocation and rejects subsequent invoke/Notify calls;
	//    Host.LoadFromDir closes replaced WasmPlugin cleanly when reloading a plugin dir.
	pluginsDir := t.TempDir()
	plugDir := filepath.Join(pluginsDir, "reloadable")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(plugDir, "manifest.json"), []byte(`{
		"Id": "ext.reloadable",
		"Name": "Reloadable",
		"Version": "1.0.0",
		"Enabled": true,
		"Kinds": ["metadata", "notifier"],
		"WasmFile": "plugin.wasm"
	}`), 0o644)
	_ = os.WriteFile(filepath.Join(plugDir, "plugin.wasm"), buildWasiOutputModule(1, `{"Name":"V1"}`, false, 0), 0o644)

	reg := plugins.NewRegistry()
	if n, err := host.LoadFromDir(ctx, pluginsDir, reg); err != nil || n != 1 {
		t.Fatalf("first LoadFromDir failed: n=%d err=%v", n, err)
	}
	firstRaw, ok := reg.Get("ext.reloadable")
	if !ok {
		t.Fatal("expected ext.reloadable registered")
	}
	firstPlug := firstRaw.(*WasmPlugin)

	// Reload with V2 -> firstPlug must be replaced and closed cleanly!
	_ = os.WriteFile(filepath.Join(plugDir, "plugin.wasm"), buildWasiOutputModule(1, `{"Name":"V2"}`, false, 0), 0o644)
	if n, err := host.LoadFromDir(ctx, pluginsDir, reg); err != nil || n != 1 {
		t.Fatalf("second LoadFromDir failed: n=%d err=%v", n, err)
	}
	secondRaw, ok := reg.Get("ext.reloadable")
	if !ok {
		t.Fatal("expected reloaded ext.reloadable registered")
	}
	secondPlug := secondRaw.(*WasmPlugin)
	if secondPlug == firstPlug {
		t.Fatal("expected new WasmPlugin instance after reload")
	}

	// Replaced plugin must reject subsequent invocations cleanly and second Close is idempotent.
	if _, err := firstPlug.FetchMetadata(ctx, plugins.MediaQuery{Title: "Old"}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed error on replaced plugin FetchMetadata, got %v", err)
	}
	if err := firstPlug.Notify(ctx, plugins.NotificationPayload{Event: "old"}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed error on replaced plugin Notify, got %v", err)
	}
	if err := firstPlug.Close(nil); err != nil {
		t.Fatalf("expected idempotent second Close to return nil, got %v", err)
	}
	var nilPlug *WasmPlugin
	if err := nilPlug.Close(ctx); err != nil {
		t.Fatalf("expected nil WasmPlugin.Close to return nil, got %v", err)
	}

	// New plugin executes V2 cleanly!
	res, err := secondPlug.FetchMetadata(ctx, plugins.MediaQuery{Title: "New"})
	if err != nil || res == nil || res.Name != "V2" {
		t.Fatalf("expected V2 result from reloaded plugin, got (%+v, %v)", res, err)
	}

	// Concurrent in-flight invocation + Close finishes cleanly without race!
	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	slowHost, err := NewHost(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer slowHost.Close(ctx)
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFlightEntered)
		<-releaseInFlight
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Name":"InFlightOK"}`))
	}))
	defer slowSrv.Close()
	slowHost.SetHTTPClient(slowSrv.Client())

	slowReqJSON, _ := json.Marshal(hostHTTPRequestPayload{Method: http.MethodGet, URL: slowSrv.URL + "/slow"})
	inFlightPlug, err := slowHost.LoadModuleWithAllowedHosts(
		ctx,
		plugins.Manifest{ID: "ext.inflight", Enabled: true, Kinds: []plugins.Kind{plugins.KindMetadata}},
		[]string{"127.0.0.1"},
		buildAmbraHTTPAndLogModule("inflight", string(slowReqJSON), 4096),
		5*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}

	invokeDone := make(chan error, 1)
	go func() {
		_, callErr := inFlightPlug.FetchMetadata(ctx, plugins.MediaQuery{Title: "Wait"})
		invokeDone <- callErr
	}()
	<-inFlightEntered

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- inFlightPlug.Close(ctx)
	}()

	time.Sleep(20 * time.Millisecond)
	close(releaseInFlight)

	if err := <-invokeDone; err != nil {
		t.Fatalf("expected in-flight invocation to complete cleanly before Close freed module, got %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("expected Close to succeed cleanly, got %v", err)
	}
}

