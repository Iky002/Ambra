package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestBurnInSubtitleSSRFPolicy_RemoteDownload(t *testing.T) {
	privateURLs := []string{
		"http://10.0.0.5:8080/sub.srt",
		"http://192.168.1.25:8080/sub.srt",
	}

	for _, rawURL := range privateURLs {
		t.Run("disallow_private_lan_nil_client_"+rawURL, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "burn_sub.srt")
			err := downloadRemoteSubtitleAtomicWithPolicy(context.Background(), rawURL, dst, nil, false)
			if err == nil {
				t.Fatalf("expected private LAN subtitle URL %s to be rejected when allowPrivateLAN=false", rawURL)
			}
			if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
				t.Fatalf("expected no staged subtitle file on rejection, statErr=%v", statErr)
			}
		})

		t.Run("disallow_private_lan_via_stageBurnInFilesForManager_"+rawURL, func(t *testing.T) {
			var hits atomic.Int32
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("1\n00:00:01,000 --> 00:00:02,000\nHello\n")),
					}, nil
				}),
			}
			workDir := t.TempDir()
			out := stageBurnInFilesForManager(context.Background(), nil, SessionParams{
				SubtitleMethod:     "Encode",
				SubtitlePath:       rawURL,
				SubtitleCodec:      "srt",
				DisallowPrivateLAN: true,
			}, workDir, "ffmpeg", client)
			if out.SubtitlePath != "" || out.SubtitleMethod != "" {
				t.Fatalf("expected rejected burn-in subtitle to clear SubtitlePath/SubtitleMethod, got path=%q method=%q", out.SubtitlePath, out.SubtitleMethod)
			}
			if hits.Load() != 0 {
				t.Fatalf("expected zero HTTP requests for disallowed private LAN URL %s, got %d", rawURL, hits.Load())
			}
		})

		t.Run("allow_private_lan_via_stageBurnInFilesForManager_"+rawURL, func(t *testing.T) {
			var hits atomic.Int32
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("1\n00:00:01,000 --> 00:00:02,000\nHello LAN\n")),
					}, nil
				}),
			}
			workDir := t.TempDir()
			out := stageBurnInFilesForManager(context.Background(), nil, SessionParams{
				SubtitleMethod:     "Encode",
				SubtitlePath:       rawURL,
				SubtitleCodec:      "srt",
				DisallowPrivateLAN: false,
			}, workDir, "ffmpeg", client)
			if out.SubtitleMethod != "Encode" || out.SubtitlePath == "" {
				t.Fatalf("expected private LAN subtitle to be staged when DisallowPrivateLAN=false, got path=%q method=%q", out.SubtitlePath, out.SubtitleMethod)
			}
			if hits.Load() != 1 {
				t.Fatalf("expected 1 HTTP request when DisallowPrivateLAN=false, got %d", hits.Load())
			}
			if !fileReady(out.SubtitlePath) {
				t.Fatalf("expected staged subtitle file to exist and be non-empty at %q", out.SubtitlePath)
			}
		})

		t.Run("allow_private_lan_nil_client_passes_url_validation_"+rawURL, func(t *testing.T) {
			cancCtx, cancel := context.WithCancel(context.Background())
			cancel()
			dst := filepath.Join(t.TempDir(), "burn_sub.srt")
			err := downloadRemoteSubtitleAtomicWithPolicy(cancCtx, rawURL, dst, nil, true)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected URL validation to pass and fail only on canceled context, got: %v", err)
			}
		})
	}
}

func TestBurnInSubtitleSSRFPolicy_RemoteEmbeddedExtractAndProxy(t *testing.T) {
	privateURLs := []string{
		"http://10.0.0.5:8080/movie.mkv",
		"http://192.168.1.25:8080/movie.mkv",
	}

	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-ffmpeg.sh")
	script := "#!/bin/sh\nout=\"\"\nfor arg in \"$@\"; do out=\"$arg\"; done\nprintf '1\\n00:00:01,000 --> 00:00:02,000\\nEmbedded\\n' > \"$out\"\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	for _, rawURL := range privateURLs {
		t.Run("proxy_disallow_private_lan_"+rawURL, func(t *testing.T) {
			if _, cleanup, err := startExtractorInputProxyWithOptions(rawURL, nil, nil, false); err == nil {
				cleanup()
				t.Fatalf("expected startExtractorInputProxyWithOptions to reject %s when allowPrivateLAN=false", rawURL)
			}
		})

		t.Run("proxy_allow_private_lan_"+rawURL, func(t *testing.T) {
			proxyURL, cleanup, err := startExtractorInputProxyWithOptions(rawURL, nil, nil, true)
			if err != nil {
				t.Fatalf("expected startExtractorInputProxyWithOptions to allow %s when allowPrivateLAN=true, got: %v", rawURL, err)
			}
			defer cleanup()
			if !strings.HasPrefix(proxyURL, "http://127.0.0.1:") {
				t.Fatalf("expected loopback proxy URL, got %q", proxyURL)
			}
		})

		t.Run("extract_disallow_private_lan_"+rawURL, func(t *testing.T) {
			subIdx := 2
			workDir := t.TempDir()
			out := stageBurnInFilesForManager(context.Background(), nil, SessionParams{
				InputPath:           rawURL,
				SubtitleMethod:      "Encode",
				SubtitleCodec:       "srt",
				SubtitleStreamIndex: &subIdx,
				DisallowPrivateLAN:  true,
			}, workDir, fakeFFmpeg, nil)
			if out.SubtitleMethod != "" || out.SubtitlePath != "" {
				t.Fatalf("expected embedded subtitle extraction to be rejected when DisallowPrivateLAN=true, got path=%q method=%q", out.SubtitlePath, out.SubtitleMethod)
			}
		})

		t.Run("extract_allow_private_lan_"+rawURL, func(t *testing.T) {
			subIdx := 2
			workDir := t.TempDir()
			client := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("dummy-media")),
					}, nil
				}),
			}
			out := stageBurnInFilesForManager(context.Background(), nil, SessionParams{
				InputPath:           rawURL,
				SubtitleMethod:      "Encode",
				SubtitleCodec:       "srt",
				SubtitleStreamIndex: &subIdx,
				DisallowPrivateLAN:  false,
			}, workDir, fakeFFmpeg, client)
			if out.SubtitleMethod != "Encode" || out.SubtitlePath == "" {
				t.Fatalf("expected embedded subtitle extraction to succeed when DisallowPrivateLAN=false, got path=%q method=%q", out.SubtitlePath, out.SubtitleMethod)
			}
			if !fileReady(out.SubtitlePath) {
				t.Fatalf("expected extracted embedded subtitle file at %q", out.SubtitlePath)
			}
		})
	}
}
