package strm

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestAllowedLoopbackHostsAndDefaultSecurity(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	r := New(true)

	// Default config must export empty allowed_loopback_hosts and block all loopback URLs.
	defCfg := r.DefaultConfig()
	if hosts, ok := defCfg["allowed_loopback_hosts"].([]string); !ok || len(hosts) != 0 {
		t.Fatalf("expected empty []string allowed_loopback_hosts in DefaultConfig, got %#v", defCfg["allowed_loopback_hosts"])
	}
	if r.IsAllowedLoopbackHost("http://127.0.0.1:5244/d/movie.mkv") {
		t.Fatal("expected loopback blocked by default")
	}

	strmLoop := filepath.Join(tmp, "alist.strm")
	if err := os.WriteFile(strmLoop, []byte("http://127.0.0.1:5244/d/movie.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ResolveStream(ctx, strmLoop); err == nil {
		t.Fatal("expected default resolver to reject 127.0.0.1:5244")
	}

	// Configure via comma/newline string with invalid entries mixed in.
	if err := r.Configure(map[string]any{
		"allowed_loopback_hosts": "127.0.0.1:5244, LOCALHOST:19798\n[::1]:5244; 192.168.1.5:5244, 127.0.0.1, localhost:99999",
	}); err != nil {
		t.Fatal(err)
	}
	wantHosts := []string{"127.0.0.1:5244", "[::1]:5244", "localhost:19798"}
	if got := r.AllowedLoopbackHosts(); !reflect.DeepEqual(got, wantHosts) {
		t.Fatalf("AllowedLoopbackHosts = %v, want %v", got, wantHosts)
	}

	// Exact host:port match allowed
	res, err := r.ResolveStream(ctx, strmLoop)
	if err != nil || res == nil || res.URL != "http://127.0.0.1:5244/d/movie.mkv" {
		t.Fatalf("expected allowlisted loopback URL to resolve, got res=%+v err=%v", res, err)
	}
	if !r.IsAllowedLoopbackHost("https://localhost:19798/stream.mp4") {
		t.Fatal("expected localhost:19798 allowed")
	}
	if !r.IsAllowedLoopbackHost("http://[::1]:5244/video.mkv") {
		t.Fatal("expected [::1]:5244 allowed")
	}

	// Non-matching port, non-http scheme, and control chars must remain rejected
	for _, blocked := range []string{
		"http://127.0.0.1:9999/d/movie.mkv",
		"http://localhost:8096/System/Info",
		"ftp://127.0.0.1:5244/d/movie.mkv",
		"file:///etc/passwd",
		"http://127.0.0.1:5244/a\r\nb",
		"",
	} {
		if r.IsAllowedLoopbackHost(blocked) {
			t.Fatalf("expected %q to be rejected by IsAllowedLoopbackHost", blocked)
		}
	}

	// Configure via []string and []any
	_ = r.Configure(map[string]any{"allowed_loopback_hosts": []string{"127.0.0.1:80"}})
	if !r.IsAllowedLoopbackHost("http://127.0.0.1/path") {
		t.Fatal("expected default port 80 match for http://127.0.0.1/path")
	}
	_ = r.Configure(map[string]any{"AllowedLoopbackHosts": []any{"127.0.0.1:443", 123}})
	if !r.IsAllowedLoopbackHost("https://127.0.0.1/path") {
		t.Fatal("expected default port 443 match for https://127.0.0.1/path")
	}

	var nilResolver *Resolver
	if len(nilResolver.AllowedLoopbackHosts()) != 0 || nilResolver.IsAllowedLoopbackHost("http://127.0.0.1:5244/") {
		t.Fatal("expected nil resolver to safely return empty/false")
	}
}

func TestKodiPipeHeadersParsingAndSanitization(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	r := New(true)
	_ = r.Configure(map[string]any{"allowed_loopback_hosts": []string{"127.0.0.1:5244"}})

	strmPath := filepath.Join(tmp, "headers.strm")
	line := "http://127.0.0.1:5244/movie.mkv|User-Agent=CustomUA%2F1.0%0D%0AX-Evil%3A1&Referer=https%3A%2F%2Fexample.com%2Fwatch&Origin=https%3A%2F%2Fexample.com&Connection=keep-alive&Cookie=secret&Authorization=Bearer+xyz\n"
	if err := os.WriteFile(strmPath, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := r.ResolveStream(ctx, strmPath)
	if err != nil || res == nil {
		t.Fatalf("ResolveStream failed: res=%+v err=%v", res, err)
	}
	if res.URL != "http://127.0.0.1:5244/movie.mkv" {
		t.Fatalf("unexpected URL: %q", res.URL)
	}
	if res.Headers["User-Agent"] != "CustomUA/1.0X-Evil:1" {
		t.Fatalf("expected sanitized User-Agent without CR/LF, got %q", res.Headers["User-Agent"])
	}
	if res.Headers["Referer"] != "https://example.com/watch" {
		t.Fatalf("unexpected Referer: %q", res.Headers["Referer"])
	}
	if res.Headers["Origin"] != "https://example.com" {
		t.Fatalf("unexpected Origin: %q", res.Headers["Origin"])
	}
	for _, forbidden := range []string{"Connection", "Cookie", "Authorization"} {
		if _, exists := res.Headers[forbidden]; exists {
			t.Fatalf("forbidden header %q should not be returned", forbidden)
		}
	}

	// Empty pipe or only disallowed headers -> nil Headers
	strmNoSafe := filepath.Join(tmp, "nosafe.strm")
	if err := os.WriteFile(strmNoSafe, []byte("http://127.0.0.1:5244/movie.mkv|Cookie=abc&Transfer-Encoding=chunked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := r.ResolveStream(ctx, strmNoSafe)
	if err != nil || res2 == nil || len(res2.Headers) != 0 {
		t.Fatalf("expected nil/empty headers when only disallowed headers present, got %+v err=%v", res2, err)
	}
}
