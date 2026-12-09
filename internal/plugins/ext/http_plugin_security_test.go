package ext

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestAuditV0107_H9_HostChangeClearsKeyAndLoaderSecurityLimits(t *testing.T) {
	// 1. H-9: Endpoint host change without new APIKey clears existing apiKey
	p, err := NewHTTPPlugin(ExternalManifest{
		ID:       "ext.hostchange",
		Name:     "Host Change Plugin",
		Endpoint: "https://93.184.216.34/api",
		APIKey:   "secret-ext-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	p.SetHTTPClient(nil)
	p.SetHTTPClient(&http.Client{})

	if err := p.Configure(map[string]any{"Endpoint": "https://1.1.1.1/api"}); err != nil {
		t.Fatalf("Configure host change: %v", err)
	}
	p.mu.RLock()
	gotKey := p.apiKey
	p.mu.RUnlock()
	if gotKey != "" {
		t.Fatalf("expected apiKey cleared on Endpoint host change, got %q", gotKey)
	}
	if urlHostLower("://bad") != "" {
		t.Fatal("expected empty host on invalid URL")
	}

	// 2. Low: Loader enforces 1 MiB manifest limit & blocks symlinks escaping plugins dir
	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")
	outsideDir := filepath.Join(tmp, "outside")
	_ = os.MkdirAll(filepath.Join(pluginsDir, "oversized"), 0o755)
	_ = os.MkdirAll(outsideDir, 0o755)

	oversized := bytes.Repeat([]byte("a"), maxManifestBytes+128)
	_ = os.WriteFile(filepath.Join(pluginsDir, "oversized", "manifest.json"), oversized, 0o600)

	if runtime.GOOS != "windows" {
		_ = os.MkdirAll(filepath.Join(pluginsDir, "escaped"), 0o755)
		outsideManifest := filepath.Join(outsideDir, "manifest.json")
		_ = os.WriteFile(outsideManifest, []byte(`{"Id":"ext.escaped","Name":"Escaped","Endpoint":"https://example.com"}`), 0o600)
		_ = os.Symlink(outsideManifest, filepath.Join(pluginsDir, "escaped", "manifest.json"))
	}

	loader := NewLoader()
	reg := plugins.NewRegistry()
	n, loadErr := loader.LoadFromDir(pluginsDir, reg)
	if n != 0 || loadErr == nil {
		t.Fatalf("expected 0 loaded and error for oversized/escaping manifests, got n=%d err=%v", n, loadErr)
	}
}

func TestAuditV0109_M27_AtomicConfigure(t *testing.T) {
	p, err := NewHTTPPlugin(ExternalManifest{
		ID:        "ext.atomic",
		Name:      "Atomic Test",
		Endpoint:  "https://orig.example.com/api",
		APIKey:    "orig-key",
		Priority:  10,
		TimeoutMs: 5000,
	})
	if err != nil {
		t.Fatalf("NewHTTPPlugin: %v", err)
	}

	// Invalid TimeoutMs at the end must not leave APIKey, Endpoint, Enabled, or Priority mutated.
	err = p.Configure(map[string]any{
		"APIKey":    "new-key",
		"Endpoint":  "https://other.example.com/api",
		"Enabled":   false,
		"Priority":  99,
		"TimeoutMs": -1,
	})
	if err == nil {
		t.Fatal("expected error for negative TimeoutMs")
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.apiKey != "orig-key" || p.endpoint != "https://orig.example.com/api" || !p.enabled || p.priority != 10 {
		t.Fatalf("Configure partially mutated HTTPPlugin state: apiKey=%q endpoint=%q enabled=%v priority=%d",
			p.apiKey, p.endpoint, p.enabled, p.priority)
	}
}

func TestHTTPPluginNoLoopbackRuntimeConfigureSubtitlesNotifierAndWasmSkip(t *testing.T) {
	ctx := context.Background()

	// 1. Loader silently skips manifest.json that declares WasmFile without Endpoint (no error!)
	root := t.TempDir()
	wasmSubDir := filepath.Join(root, "wasm-only")
	_ = os.MkdirAll(wasmSubDir, 0o755)
	_ = os.WriteFile(filepath.Join(wasmSubDir, "manifest.json"), []byte(`{
		"Id": "ext.wasm.only",
		"Name": "WASM Scraper",
		"WasmFile": "plugin.wasm",
		"Enabled": true
	}`), 0o644)

	loader := NewLoader()
	reg := plugins.NewRegistry()
	n, err := loader.LoadFromDir(root, reg)
	if err != nil || n != 0 {
		t.Fatalf("expected WasmFile manifest with empty Endpoint silently skipped (0, nil), got (%d, %v)", n, err)
	}

	// 2. Runtime Configure MUST reject loopback / cloud metadata endpoints (127.0.0.1, localhost, ::1, 169.254.169.254)
	var notifiedEvent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search_subtitles":
			_ = json.NewEncoder(w).Encode([]plugins.RemoteSubtitleInfo{
				{ID: "ext-sub-1", Name: "Arrival.zh.srt", ProviderName: "ExtSub", Language: "zh", Format: "srt"},
			})
		case "/download_subtitle":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"language": "zh-CN",
				"format":   "srt",
				"content":  "1\n00:00:01,000 --> 00:00:02,000\n外挂字幕\n",
			})
		case "/notify":
			var np plugins.NotificationPayload
			_ = json.NewDecoder(r.Body).Decode(&np)
			notifiedEvent = np.Event
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Initial load from manifest allows explicit local endpoint
	hp, err := NewHTTPPlugin(ExternalManifest{
		ID:       "ext.sub.notify",
		Name:     "Sub & Notify Plugin",
		Endpoint: srv.URL,
		Priority: 25,
		Kinds:    []plugins.Kind{plugins.KindSubtitle, plugins.KindNotifier},
	})
	if err != nil {
		t.Fatalf("NewHTTPPlugin: %v", err)
	}

	// SubtitleProvider & Notifier forwarding
	subs, err := hp.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "Arrival", Language: "zh"})
	if err != nil || len(subs) != 1 || subs[0].ID != "ext-sub-1" {
		t.Fatalf("SearchSubtitles got (%+v, %v)", subs, err)
	}
	dl, err := hp.DownloadSubtitle(ctx, "ext-sub-1")
	if err != nil || dl == nil || dl.Format != "srt" || len(dl.Content) == 0 {
		t.Fatalf("DownloadSubtitle got (%+v, %v)", dl, err)
	}
	if err := hp.Notify(ctx, plugins.NotificationPayload{Event: "library.new", Title: "Added"}); err != nil || notifiedEvent != "library.new" {
		t.Fatalf("Notify failed: err=%v event=%q", err, notifiedEvent)
	}

	// Runtime Configure attempting to redirect to another loopback port, localhost, or IMDS MUST be rejected!
	for _, unsafeURL := range []string{
		"http://127.0.0.1:6379/evil",
		"http://localhost:8096/System/Info",
		"http://[::1]:9000/api",
		"http://169.254.169.254/latest/meta-data",
	} {
		if err := hp.Configure(map[string]any{"Endpoint": unsafeURL}); err == nil {
			t.Fatalf("expected runtime Configure to block unsafe Endpoint %q", unsafeURL)
		}
	}

	defCfg := hp.DefaultConfig()
	if defCfg["priority"] != 25 || defCfg["enabled"] != true {
		t.Fatalf("unexpected DefaultConfig: %+v", defCfg)
	}
}

func TestHTTPPluginResolveStreamNoLoopbackAndSubtitleVariants(t *testing.T) {
	ctx := context.Background()
	streamTarget := "http://127.0.0.1:8096/System/Info"
	subSearchMode := "wrapped_subtitles"
	subDownloadMode := "base64_field"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resolve":
			_ = json.NewEncoder(w).Encode(plugins.StreamResolveResult{
				URL:   streamTarget,
				Is302: true,
			})
		case "/search_subtitles":
			switch subSearchMode {
			case "wrapped_subtitles":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"subtitles": []plugins.RemoteSubtitleInfo{{ID: "s1", Name: "WrappedSub.srt"}},
				})
			case "wrapped_results":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []plugins.RemoteSubtitleInfo{{ID: "s2", Name: "WrappedRes.srt"}},
				})
			case "bad_array":
				_, _ = w.Write([]byte(`[{corrupt`))
			default:
				_, _ = w.Write([]byte(`{corrupt`))
			}
		case "/download_subtitle":
			switch subDownloadMode {
			case "base64_field":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Language":       "zh-TW",
					"Format":         "ass",
					"content_base64": "SGVsbG8gQXNz", // "Hello Ass"
				})
			case "bad_base64":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"content_base64": "%%%not-base64%%%",
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Language": "en",
					"Format":   "srt",
					"Content":  "SGVsbG8gV29ybGQ=", // "Hello World"
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Default HTTPPlugin (!customClient) blocks loopback stream URLs while allowing RFC1918 LAN stream URLs!
	hp, err := NewHTTPPlugin(ExternalManifest{
		ID:       "ext.stream.noloopback",
		Name:     "NoLoopback Stream",
		Endpoint: srv.URL,
		Kinds:    []plugins.Kind{plugins.KindStream, plugins.KindSubtitle},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, loopURL := range []string{
		"http://127.0.0.1:8096/System/Info",
		"http://[::1]:8096/System/Info",
		"http://localhost:8096/System/Info",
	} {
		streamTarget = loopURL
		if res, err := hp.ResolveStream(ctx, "/media/test.strm"); err == nil || res != nil {
			t.Fatalf("expected ResolveStream to reject loopback stream URL %q, got res=%+v err=%v", loopURL, res, err)
		}
	}
	streamTarget = "http://192.168.1.50:5244/d/movie.mkv"
	if res, err := hp.ResolveStream(ctx, "/media/lan.strm"); err != nil || res == nil || res.URL != streamTarget {
		t.Fatalf("expected ResolveStream to allow LAN stream URL, got res=%+v err=%v", res, err)
	}

	// 2. Even with customClient=true, once runtimeNoLoopback is triggered via Configure, loopback stream URLs remain blocked!
	hpCustom, err := NewHTTPPlugin(ExternalManifest{
		ID:       "ext.stream.custom",
		Name:     "Custom Client Runtime Update",
		Endpoint: "https://93.184.216.34/old",
		Kinds:    []plugins.Kind{plugins.KindStream},
	})
	if err != nil {
		t.Fatal(err)
	}
	hpCustom.SetHTTPClient(&http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       nopReadCloser(`{"URL":"http://127.0.0.1:8096/secret","Is302":true}`),
			}, nil
		}),
	})
	if err := hpCustom.Configure(map[string]any{"Endpoint": "https://1.1.1.1/new", "TimeoutMs": 2500}); err != nil {
		t.Fatal(err)
	}
	if err := hpCustom.Configure(map[string]any{"TimeoutMs": 3000}); err != nil {
		t.Fatal(err)
	}
	if res, err := hpCustom.ResolveStream(ctx, "/media/test.strm"); err == nil || res != nil {
		t.Fatalf("expected runtimeNoLoopback to reject 127.0.0.1 stream URL even with customClient, got (%+v, %v)", res, err)
	}

	// 3. Exercise SearchSubtitles / DownloadSubtitle / Notify branches
	if hits, err := hp.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "A"}); err != nil || len(hits) != 1 || hits[0].ID != "s1" {
		t.Fatalf("wrapped_subtitles failed: %+v %v", hits, err)
	}
	subSearchMode = "wrapped_results"
	if hits, err := hp.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "A"}); err != nil || len(hits) != 1 || hits[0].ID != "s2" {
		t.Fatalf("wrapped_results failed: %+v %v", hits, err)
	}
	for _, badMode := range []string{"bad_array", "bad_obj"} {
		subSearchMode = badMode
		if _, err := hp.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "A"}); err == nil {
			t.Fatalf("expected decode error for %s", badMode)
		}
	}

	if dl, err := hp.DownloadSubtitle(ctx, "s1"); err != nil || dl.Language != "zh-TW" || dl.Format != "ass" || string(dl.Content) != "Hello Ass" {
		t.Fatalf("base64_field download failed: %+v %v", dl, err)
	}
	subDownloadMode = "bad_base64"
	if _, err := hp.DownloadSubtitle(ctx, "s1"); err == nil {
		t.Fatal("expected error for invalid content_base64")
	}
	subDownloadMode = "content_upper"
	if dl, err := hp.DownloadSubtitle(ctx, "s1"); err != nil || dl.Language != "en" || string(dl.Content) != "Hello World" {
		t.Fatalf("Content upper base64 download failed: %+v %v", dl, err)
	}

	// Unsupported kind skips cleanly
	if err := hp.Notify(ctx, plugins.NotificationPayload{Event: "skip"}); err != nil {
		t.Fatalf("expected non-notifier plugin to skip Notify, got %v", err)
	}
	if hits, err := hpCustom.SearchSubtitles(ctx, plugins.SubtitleSearchQuery{Title: "Skip"}); err != nil || hits != nil {
		t.Fatalf("expected stream-only plugin to skip SearchSubtitles, got %+v %v", hits, err)
	}
	if dl, err := hpCustom.DownloadSubtitle(ctx, "skip"); err != nil || dl != nil {
		t.Fatalf("expected stream-only plugin to skip DownloadSubtitle, got %+v %v", dl, err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stringReadCloser struct{ *bytes.Reader }

func (stringReadCloser) Close() error { return nil }

func nopReadCloser(s string) stringReadCloser {
	return stringReadCloser{bytes.NewReader([]byte(s))}
}

func TestHTTPPluginManifestNoLoopbackEnforcement(t *testing.T) {
	// 1. When NoLoopback=true, NewHTTPPlugin MUST reject loopback and cloud metadata endpoints.
	for _, bad := range []string{
		"http://127.0.0.1:8096/api",
		"http://localhost:8096/api",
		"http://[::1]:8096/api",
		"http://169.254.169.254/latest/meta-data",
	} {
		if _, err := NewHTTPPlugin(ExternalManifest{
			ID:         "ext.mkt.bad",
			Name:       "Bad Marketplace HTTP",
			Endpoint:   bad,
			NoLoopback: true,
		}); err == nil {
			t.Fatalf("expected NewHTTPPlugin(NoLoopback=true) to reject %q", bad)
		}
	}

	// 2. When NoLoopback=true with a valid public IP, NewHTTPPlugin succeeds and sets runtimeNoLoopback=true.
	p, err := NewHTTPPlugin(ExternalManifest{
		ID:         "ext.mkt.ok",
		Name:       "OK Marketplace HTTP",
		Endpoint:   "https://93.184.216.34/api",
		NoLoopback: true,
		TimeoutMs:  2000,
	})
	if err != nil {
		t.Fatalf("expected valid public IP with NoLoopback=true to succeed, got %v", err)
	}
	if !p.runtimeNoLoopback {
		t.Fatal("expected runtimeNoLoopback=true when ExternalManifest.NoLoopback=true")
	}

	// 3. Loader.LoadFromDir respects "NoLoopback": true from manifest.json on disk.
	dir := t.TempDir()
	badDir := filepath.Join(dir, "mkt-loopback")
	_ = os.MkdirAll(badDir, 0o755)
	_ = os.WriteFile(filepath.Join(badDir, "manifest.json"), []byte(`{
		"Id": "ext.mkt.loop",
		"Name": "Marketplace Loopback",
		"Endpoint": "http://127.0.0.1:8096",
		"NoLoopback": true
	}`), 0o644)

	loader := NewLoader()
	reg := plugins.NewRegistry()
	n, loadErr := loader.LoadFromDir(dir, reg)
	if n != 0 || loadErr == nil {
		t.Fatalf("expected NoLoopback=true loopback manifest rejected by Loader, got n=%d err=%v", n, loadErr)
	}
}

func TestHTTPPluginManifestBlockPrivateLANEnforcement(t *testing.T) {
	// 1. NewHTTPPlugin with BlockPrivateLAN=true rejects RFC1918 private LAN and loopback endpoints.
	for _, bad := range []string{
		"http://192.168.1.50:8080/api",
		"http://10.0.0.25:8080/api",
		"http://172.16.0.10:8080/api",
		"http://127.0.0.1:8096/api",
		"http://169.254.169.254/latest/meta-data",
	} {
		if _, err := NewHTTPPlugin(ExternalManifest{
			ID:              "ext.mkt.lan.bad",
			Name:            "Bad LAN HTTP",
			Endpoint:        bad,
			NoLoopback:      true,
			BlockPrivateLAN: true,
		}); err == nil {
			t.Fatalf("expected NewHTTPPlugin(BlockPrivateLAN=true) to reject %q", bad)
		}
	}

	// 2. Valid public endpoint with BlockPrivateLAN=true succeeds and blocks runtime Configure to private LAN!
	p, err := NewHTTPPlugin(ExternalManifest{
		ID:              "ext.mkt.lan.ok",
		Name:            "Public Only HTTP",
		Endpoint:        "https://93.184.216.34/api",
		NoLoopback:      true,
		BlockPrivateLAN: true,
		Kinds:           []plugins.Kind{plugins.KindStream},
	})
	if err != nil {
		t.Fatalf("expected valid public IP with BlockPrivateLAN=true to succeed, got %v", err)
	}
	if !p.blockPrivateLAN || !p.runtimeNoLoopback {
		t.Fatalf("expected blockPrivateLAN=true and runtimeNoLoopback=true, got block=%v noloop=%v", p.blockPrivateLAN, p.runtimeNoLoopback)
	}
	for _, lanURL := range []string{
		"http://192.168.1.50:8080/api",
		"http://10.10.10.10:8080/api",
		"http://172.20.0.5:8080/api",
		"http://127.0.0.1:8096/api",
	} {
		if err := p.Configure(map[string]any{"Endpoint": lanURL}); err == nil {
			t.Fatalf("expected runtime Configure with BlockPrivateLAN=true to reject %q", lanURL)
		}
	}
	// Updating to another valid public endpoint still works and preserves blockPrivateLAN.
	if err := p.Configure(map[string]any{"Endpoint": "https://1.1.1.1/api", "TimeoutMs": 2000}); err != nil {
		t.Fatalf("expected runtime Configure to valid public IP to succeed, got %v", err)
	}
	if !p.blockPrivateLAN {
		t.Fatal("expected blockPrivateLAN preserved after Configure")
	}

	// 3. ResolveStream also enforces BlockPrivateLAN=true against private LAN stream targets!
	p.SetHTTPClient(&http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       nopReadCloser(`{"URL":"http://192.168.1.50:5244/d/movie.mkv","Is302":true}`),
			}, nil
		}),
	})
	if res, err := p.ResolveStream(context.Background(), "/media/test.strm"); err == nil || res != nil {
		t.Fatalf("expected ResolveStream with BlockPrivateLAN=true to reject LAN stream URL, got (%+v, %v)", res, err)
	}

	// 4. Loader.LoadFromDir enforces "BlockPrivateLAN": true from manifest.json on disk.
	dir := t.TempDir()
	lanDir := filepath.Join(dir, "mkt-lan")
	_ = os.MkdirAll(lanDir, 0o755)
	_ = os.WriteFile(filepath.Join(lanDir, "manifest.json"), []byte(`{
		"Id": "ext.mkt.lan.disk",
		"Name": "Marketplace LAN",
		"Endpoint": "http://192.168.1.50:8080",
		"NoLoopback": true,
		"BlockPrivateLAN": true
	}`), 0o644)

	loader := NewLoader()
	reg := plugins.NewRegistry()
	n, loadErr := loader.LoadFromDir(dir, reg)
	if n != 0 || loadErr == nil {
		t.Fatalf("expected BlockPrivateLAN=true LAN manifest rejected by Loader, got n=%d err=%v", n, loadErr)
	}
}


