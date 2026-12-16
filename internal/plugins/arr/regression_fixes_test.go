package arr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestConfigure_ConcurrentNoRace(t *testing.T) {
	p := New()
	if err := p.Configure(map[string]any{
		"Enabled":             true,
		"SonarrUrl":           "https://192.168.1.10:8989",
		"SonarrApiKey":        "sonarr-secret",
		"RadarrUrl":           "https://192.168.1.11:7878",
		"RadarrApiKey":        "radarr-secret",
		"QBittorrentUrl":      "https://192.168.1.12:8080",
		"QBittorrentPassword": "qbit-secret",
	}); err != nil {
		t.Fatalf("initial configure failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = p.Configure(map[string]any{
					"SonarrUrl":    "https://192.168.1.10:8989/v1",
					"AutoApprove":  j%2 == 0,
				})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = p.Configure(map[string]any{
					"RadarrUrl":    "https://192.168.1.11:7878/v1",
					"RadarrApiKey": "radarr-secret-2",
				})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = p.Config()
				_ = p.IsEnabled()
				_ = p.HasSonarr()
				_ = p.HasRadarr()
			}
		}()
	}
	wg.Wait()

	// Verify independent concurrent updates did not clobber unrelated fields.
	cfg := p.Config()
	if cfg["SonarrUrl"] != "https://192.168.1.10:8989/v1" {
		t.Fatalf("expected SonarrUrl preserved, got %v", cfg["SonarrUrl"])
	}
	if cfg["RadarrUrl"] != "https://192.168.1.11:7878/v1" || cfg["RadarrApiKey"] != "radarr-secret-2" {
		t.Fatalf("expected Radarr config preserved, got %+v", cfg)
	}
}

func TestPushTorrentToQBittorrent_RejectsHTTP200Fails(t *testing.T) {
	bodyToReturn := "Fails."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-1"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/add":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(bodyToReturn))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if err := p.Configure(map[string]any{
		"QBittorrentUrl":      srv.URL,
		"QBittorrentUsername": "admin",
		"QBittorrentPassword": "pw",
	}); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}

	for _, badBody := range []string{"Fails.", "Fails.\n", "", "Error"} {
		bodyToReturn = badBody
		err := p.PushTorrentToQBittorrent(context.Background(), "magnet:?xt=urn:btih:deadbeef", "ambra")
		if err == nil {
			t.Fatalf("expected error for HTTP 200 body %q, got nil", badBody)
		}
		if badBody != "" && !strings.Contains(err.Error(), strings.TrimSpace(badBody)) {
			t.Fatalf("expected error message to include %q, got %v", strings.TrimSpace(badBody), err)
		}
	}

	bodyToReturn = "Ok.\n"
	if err := p.PushTorrentToQBittorrent(context.Background(), "magnet:?xt=urn:btih:deadbeef", "ambra"); err != nil {
		t.Fatalf("expected HTTP 200 Ok. to succeed, got %v", err)
	}
}
