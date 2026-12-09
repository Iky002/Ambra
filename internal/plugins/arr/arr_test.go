package arr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestDefaultsAndManifest(t *testing.T) {
	p := New()
	if p.IsEnabled() {
		t.Fatal("expected arr plugin to be disabled by default")
	}
	if p.AutoApprove() {
		t.Fatal("expected auto-approve to be false by default")
	}
	if p.HasRadarr() || p.HasSonarr() || p.HasQBittorrent() {
		t.Fatal("expected no services configured by default")
	}

	mf := p.Manifest()
	if mf.ID != PluginID || !mf.BuiltIn || mf.Enabled {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if len(mf.Kinds) == 0 || mf.Kinds[0] != plugins.KindNotifier {
		t.Fatalf("expected KindNotifier in manifest, got %+v", mf.Kinds)
	}

	cfg := p.DefaultConfig()
	if cfg["Enabled"] != false || cfg["AutoApprove"] != false {
		t.Fatalf("unexpected default flags: %+v", cfg)
	}
	if cfg["SonarrQualityProfileId"] != 1 || cfg["RadarrQualityProfileId"] != 1 {
		t.Fatalf("unexpected default quality profiles: %+v", cfg)
	}
	if cfg["QBittorrentCategory"] != "ambra" {
		t.Fatalf("unexpected default qBittorrent category: %v", cfg["QBittorrentCategory"])
	}
}

func TestConfigureValidationAndCoercion(t *testing.T) {
	p := New()
	if err := p.Configure(nil); err != nil {
		t.Fatalf("nil config should succeed: %v", err)
	}

	// Reject non-http(s) URLs, empty hosts, query/fragment, and SSRF metadata/link-local/unspecified/multicast addresses.
	badCases := []map[string]any{
		{"SonarrUrl": "ftp://192.168.1.10:8989"},
		{"RadarrUrl": "http://"},
		{"QBittorrentUrl": "javascript:alert(1)"},
		{"SonarrUrl": "http://192.168.1.10:8989/?apikey=leak"},
		{"RadarrUrl": "http://192.168.1.11:7878?"},
		{"QBittorrentUrl": "http://192.168.1.12:8080/#frag"},
		{"SonarrUrl": "http://169.254.169.254"},
		{"RadarrUrl": "http://0.0.0.0:7878"},
		{"QBittorrentUrl": "http://224.0.0.1:8080"},
	}
	for _, tc := range badCases {
		if err := p.Configure(tc); err == nil {
			t.Fatalf("expected error for invalid config %v", tc)
		}
	}

	// Valid configuration with mixed types and trailing slashes.
	err := p.Configure(map[string]any{
		"Enabled":                "true",
		"AutoApprove":            1,
		"SonarrUrl":              "http://192.168.1.10:8989/",
		"SonarrApiKey":           "sonarr-secret",
		"SonarrRootFolder":       "/tv",
		"SonarrQualityProfileId": float64(4),
		"RadarrUrl":              "https://192.168.1.11:7878///",
		"RadarrApiKey":           "radarr-secret",
		"RadarrRootFolder":       "/movies",
		"RadarrQualityProfileId": json.Number("3"),
		"QBittorrentUrl":         "http://127.0.0.1:8080/",
		"QBittorrentUsername":    "admin",
		"QBittorrentPassword":    "pass123",
		"QBittorrentCategory":    "requests",
		"IgnoredNil":             nil,
	})
	if err != nil {
		t.Fatalf("valid configure failed: %v", err)
	}
	if !p.IsEnabled() || !p.AutoApprove() {
		t.Fatal("expected enabled and auto-approve true")
	}
	if !p.HasRadarr() || !p.HasSonarr() || !p.HasQBittorrent() {
		t.Fatal("expected all services configured")
	}
	cfg := p.Config()
	if cfg["SonarrUrl"] != "http://192.168.1.10:8989" || cfg["RadarrUrl"] != "https://192.168.1.11:7878" {
		t.Fatalf("expected trailing slashes trimmed: %+v", cfg)
	}
	if cfg["SonarrQualityProfileId"] != 4 || cfg["RadarrQualityProfileId"] != 3 {
		t.Fatalf("unexpected quality profile ids: %+v", cfg)
	}

	// Clearing URLs and resetting non-positive quality profiles / empty category.
	err = p.Configure(map[string]any{
		"Enabled":                false,
		"AutoApprove":            float64(0),
		"SonarrUrl":              "",
		"RadarrUrl":              "",
		"QBittorrentUrl":         "",
		"SonarrQualityProfileId": 0,
		"RadarrQualityProfileId": "-2",
		"QBittorrentCategory":    "",
	})
	if err != nil {
		t.Fatalf("clear configure failed: %v", err)
	}
	cfg = p.Config()
	if cfg["SonarrQualityProfileId"] != 1 || cfg["RadarrQualityProfileId"] != 1 || cfg["QBittorrentCategory"] != "ambra" {
		t.Fatalf("expected defaults restored: %+v", cfg)
	}
}

func TestTestConnectionAndPushRadarr(t *testing.T) {
	var gotAPIKey string
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-Api-Key")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/system/status":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "5.3.6.8612"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/movie":
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":42}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(strings.Repeat("x", 900)))
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if _, err := p.TestConnection(context.Background(), "radarr"); err == nil {
		t.Fatal("expected error when radarr not configured")
	}
	if _, err := p.TestConnection(context.Background(), "unknown"); err == nil {
		t.Fatal("expected error for unknown target")
	}

	if err := p.Configure(map[string]any{
		"Enabled":                true,
		"RadarrUrl":              srv.URL,
		"RadarrApiKey":           "radarr-key",
		"RadarrRootFolder":       "/data/movies",
		"RadarrQualityProfileId": 2,
	}); err != nil {
		t.Fatal(err)
	}

	ver, err := p.TestConnection(context.Background(), "radarr")
	if err != nil {
		t.Fatalf("TestConnection radarr failed: %v", err)
	}
	if ver != "5.3.6.8612" || gotAPIKey != "radarr-key" {
		t.Fatalf("unexpected version=%q key=%q", ver, gotAPIKey)
	}

	if err := p.PushMovieToRadarr(context.Background(), "Inception", 0, 2010); err == nil {
		t.Fatal("expected error for missing tmdbID")
	}
	if err := p.PushMovieToRadarr(context.Background(), "Inception", 27205, 2010); err != nil {
		t.Fatalf("PushMovieToRadarr failed: %v", err)
	}
	if gotPayload["title"] != "Inception" || gotPayload["tmdbId"].(float64) != 27205 || gotPayload["rootFolderPath"] != "/data/movies" {
		t.Fatalf("unexpected radarr payload: %+v", gotPayload)
	}
}

func TestTestConnectionAndPushSonarrWithTMDBLookup(t *testing.T) {
	var lookupCalled bool
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/system/status":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "4.0.9"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/series/lookup":
			lookupCalled = true
			term := r.URL.Query().Get("term")
			if term == "tmdb:1396" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"tvdbId": 81189, "title": "Breaking Bad", "year": 2008},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/series":
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":99}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if _, err := p.TestConnection(context.Background(), "sonarr"); err == nil {
		t.Fatal("expected error when sonarr unconfigured")
	}
	if err := p.Configure(map[string]any{
		"Enabled":          true,
		"SonarrUrl":        srv.URL,
		"SonarrApiKey":     "sonarr-key",
		"SonarrRootFolder": "/data/tv",
	}); err != nil {
		t.Fatal(err)
	}

	ver, err := p.TestConnection(context.Background(), "sonarr")
	if err != nil || ver != "4.0.9" {
		t.Fatalf("sonarr test failed: ver=%q err=%v", ver, err)
	}

	// Lookup via TMDB when tvdbID == 0
	if err := p.PushSeriesToSonarr(context.Background(), "", 0, 1396, 0); err != nil {
		t.Fatalf("PushSeriesToSonarr with tmdb lookup failed: %v", err)
	}
	if !lookupCalled {
		t.Fatal("expected sonarr tmdb lookup to be called")
	}
	if gotPayload["tvdbId"].(float64) != 81189 || gotPayload["title"] != "Breaking Bad" {
		t.Fatalf("unexpected sonarr payload: %+v", gotPayload)
	}

	// Missing both tvdb and tmdb
	if err := p.PushSeriesToSonarr(context.Background(), "Unknown", 0, 0, 2024); err == nil {
		t.Fatal("expected error when both tvdb and tmdb are 0")
	}
	// TMDB lookup returns empty
	if err := p.PushSeriesToSonarr(context.Background(), "NoMatch", 0, 999999, 2024); err == nil {
		t.Fatal("expected error when tmdb lookup finds no series")
	}
}

func TestQBittorrentAuthVersionAndAdd(t *testing.T) {
	var gotURLs, gotCategory, gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_ = r.ParseForm()
			if r.FormValue("username") != "admin" || r.FormValue("password") != "secret" {
				_, _ = w.Write([]byte("Fails."))
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "session-123"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			if c, err := r.Cookie("SID"); err == nil {
				gotCookie = c.Value
			}
			_, _ = w.Write([]byte("v4.6.5"))
		case "/api/v2/torrents/add":
			if c, err := r.Cookie("SID"); err == nil {
				gotCookie = c.Value
			}
			_ = r.ParseForm()
			gotURLs = r.FormValue("urls")
			gotCategory = r.FormValue("category")
			_, _ = w.Write([]byte("Ok."))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	if _, err := p.TestConnection(context.Background(), "qbittorrent"); err == nil {
		t.Fatal("expected error when qbittorrent unconfigured")
	}

	// Bad credentials
	if err := p.Configure(map[string]any{
		"QBittorrentUrl":      srv.URL,
		"QBittorrentUsername": "admin",
		"QBittorrentPassword": "wrong",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.TestConnection(context.Background(), "qbittorrent"); err == nil {
		t.Fatal("expected login failure for wrong password")
	}

	// Good credentials
	if err := p.Configure(map[string]any{
		"QBittorrentPassword": "secret",
	}); err != nil {
		t.Fatal(err)
	}
	ver, err := p.TestConnection(context.Background(), "qbittorrent")
	if err != nil || ver != "v4.6.5" || gotCookie != "session-123" {
		t.Fatalf("unexpected qbittorrent test result: ver=%q cookie=%q err=%v", ver, gotCookie, err)
	}

	if err := p.PushTorrentToQBittorrent(context.Background(), "", ""); err == nil {
		t.Fatal("expected error for empty magnet")
	}
	if err := p.PushTorrentToQBittorrent(context.Background(), "magnet:?xt=urn:btih:1234", ""); err != nil {
		t.Fatalf("PushTorrentToQBittorrent failed: %v", err)
	}
	if gotURLs != "magnet:?xt=urn:btih:1234" || gotCategory != "ambra" {
		t.Fatalf("unexpected torrent add form: urls=%q category=%q", gotURLs, gotCategory)
	}
}

func TestErrorStatusAndTruncation(t *testing.T) {
	longBody := strings.Repeat("E", 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(longBody))
	}))
	defer srv.Close()

	p := New()
	p.SetHTTPClient(srv.Client())
	_ = p.Configure(map[string]any{
		"RadarrUrl":      srv.URL,
		"RadarrApiKey":   "k",
		"SonarrUrl":      srv.URL,
		"SonarrApiKey":   "k",
		"QBittorrentUrl": srv.URL,
	})

	if _, err := p.TestConnection(context.Background(), "radarr"); err == nil || len(err.Error()) > 600 {
		t.Fatalf("expected truncated error, got: %v", err)
	}
	if err := p.PushMovieToRadarr(context.Background(), "X", 1, 2024); err == nil || len(err.Error()) > 600 {
		t.Fatalf("expected truncated radarr error, got: %v", err)
	}
	if err := p.PushSeriesToSonarr(context.Background(), "X", 1, 0, 2024); err == nil || len(err.Error()) > 600 {
		t.Fatalf("expected truncated sonarr error, got: %v", err)
	}
	if err := p.PushTorrentToQBittorrent(context.Background(), "magnet:?xt=urn:btih:abc", "cat"); err == nil || len(err.Error()) > 600 {
		t.Fatalf("expected truncated qbittorrent error, got: %v", err)
	}
}

func TestEdgeCasesAndMalformedResponses(t *testing.T) {
	p := New()
	p.SetHTTPClient(nil) // should be a no-op

	// Unconfigured push calls
	if err := p.PushMovieToRadarr(context.Background(), "M", 1, 2024); err == nil {
		t.Fatal("expected error when radarr unconfigured")
	}
	if err := p.PushSeriesToSonarr(context.Background(), "S", 1, 0, 2024); err == nil {
		t.Fatal("expected error when sonarr unconfigured")
	}
	if err := p.PushTorrentToQBittorrent(context.Background(), "magnet:?xt=1", ""); err == nil {
		t.Fatal("expected error when qbittorrent unconfigured")
	}

	// Malformed JSON for status and lookup, plus HTTP 500 on qBittorrent login and no-auth version
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/system/status":
			_, _ = w.Write([]byte(`{not-json`))
		case "/api/v3/series/lookup":
			_, _ = w.Write([]byte(`{not-json`))
		case "/api/v2/auth/login":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("banned"))
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v4.6.0"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	p.SetHTTPClient(srv.Client())
	_ = p.Configure(map[string]any{
		"RadarrUrl":           srv.URL,
		"RadarrApiKey":        "k",
		"SonarrUrl":           srv.URL,
		"SonarrApiKey":        "k",
		"QBittorrentUrl":      srv.URL,
		"QBittorrentUsername": "u",
		"QBittorrentPassword": "p",
	})

	if _, err := p.TestConnection(context.Background(), "radarr"); err == nil {
		t.Fatal("expected JSON decode error for radarr status")
	}
	if err := p.PushSeriesToSonarr(context.Background(), "S", 0, 123, 2024); err == nil {
		t.Fatal("expected JSON decode error for sonarr lookup")
	}
	if _, err := p.TestConnection(context.Background(), "qbittorrent"); err == nil {
		t.Fatal("expected HTTP 403 login error for qbittorrent")
	}

	// No-auth qBittorrent version check
	_ = p.Configure(map[string]any{
		"QBittorrentUsername": "",
		"QBittorrentPassword": "",
	})
	ver, err := p.TestConnection(context.Background(), "qbittorrent")
	if err != nil || ver != "v4.6.0" {
		t.Fatalf("expected no-auth qbittorrent version v4.6.0, got ver=%q err=%v", ver, err)
	}

	// Helper type conversion edge cases
	if _, ok := toBool(struct{}{}); ok {
		t.Fatal("expected toBool false for struct")
	}
	if _, ok := toInt(struct{}{}); ok {
		t.Fatal("expected toInt false for struct")
	}
	if n, ok := toInt(int64(7)); !ok || n != 7 {
		t.Fatalf("expected int64 conversion to 7, got %d %v", n, ok)
	}
}

func TestSafeHTTPClientStripsCredentialsOnCrossOriginRedirect(t *testing.T) {
	var leakedAPIKey string
	var leakedCookie string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAPIKey = r.Header.Get("X-Api-Key")
		leakedCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"5.0.0"}`))
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/system/status":
			http.Redirect(w, r, targetSrv.URL+"/api/v3/system/status", http.StatusFound)
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "secret-sid"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			http.Redirect(w, r, targetSrv.URL+"/api/v2/app/version", http.StatusFound)
		default:
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		}
	}))
	defer redirectSrv.Close()

	p := New()
	if err := p.Configure(map[string]any{
		"Enabled":             true,
		"RadarrUrl":           redirectSrv.URL,
		"RadarrApiKey":        "top-secret-radarr-key",
		"QBittorrentUrl":      redirectSrv.URL,
		"QBittorrentUsername": "admin",
		"QBittorrentPassword": "pw",
	}); err != nil {
		t.Fatalf("configure failed: %v", err)
	}

	// Radarr redirect to another port (different origin) must strip X-Api-Key.
	if _, err := p.TestConnection(context.Background(), "radarr"); err != nil {
		t.Fatalf("radarr redirect request failed: %v", err)
	}
	if leakedAPIKey != "" {
		t.Fatalf("expected X-Api-Key stripped on cross-origin redirect, got %q", leakedAPIKey)
	}

	// qBittorrent redirect to another port (different origin) must strip Cookie.
	if _, err := p.TestConnection(context.Background(), "qbittorrent"); err != nil {
		t.Fatalf("qbittorrent redirect request failed: %v", err)
	}
	if leakedCookie != "" {
		t.Fatalf("expected Cookie stripped on cross-origin redirect, got %q", leakedCookie)
	}

	// Redirect to cloud metadata IP must be blocked.
	metaRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer metaRedirectSrv.Close()
	_ = p.Configure(map[string]any{"SonarrUrl": metaRedirectSrv.URL, "SonarrApiKey": "k"})
	if _, err := p.TestConnection(context.Background(), "sonarr"); err == nil {
		t.Fatal("expected redirect to 169.254.169.254 to be blocked")
	}
}

func TestConfigureClearsSecretsOnOriginChangeAndSchemeDowngrade(t *testing.T) {
	p := New()
	if err := p.Configure(map[string]any{
		"Enabled":             true,
		"SonarrUrl":           "https://192.168.1.10:8989",
		"SonarrApiKey":        "sonarr-secret",
		"RadarrUrl":           "https://192.168.1.11:7878",
		"RadarrApiKey":        "radarr-secret",
		"QBittorrentUrl":      "https://192.168.1.12:8080",
		"QBittorrentUsername": "admin",
		"QBittorrentPassword": "qbit-secret",
	}); err != nil {
		t.Fatalf("initial configure failed: %v", err)
	}

	// 1. Same-origin path change preserves all secrets.
	if err := p.Configure(map[string]any{
		"SonarrUrl": "https://192.168.1.10:8989/sonarr",
	}); err != nil {
		t.Fatalf("same-origin path change failed: %v", err)
	}
	cfg := p.Config()
	if cfg["SonarrApiKey"] != "sonarr-secret" || cfg["RadarrApiKey"] != "radarr-secret" || cfg["QBittorrentPassword"] != "qbit-secret" {
		t.Fatalf("expected all secrets preserved on same-origin path change, got %+v", cfg)
	}

	// 2. Host change on SonarrUrl without new SonarrApiKey clears ONLY SonarrApiKey.
	if err := p.Configure(map[string]any{
		"SonarrUrl": "https://192.168.1.99:8989",
	}); err != nil {
		t.Fatalf("sonarr host change failed: %v", err)
	}
	cfg = p.Config()
	if cfg["SonarrApiKey"] != "" {
		t.Fatalf("expected SonarrApiKey cleared on host change, got %q", cfg["SonarrApiKey"])
	}
	if cfg["RadarrApiKey"] != "radarr-secret" || cfg["QBittorrentPassword"] != "qbit-secret" {
		t.Fatalf("expected other service secrets preserved, got %+v", cfg)
	}

	// 3. HTTPS -> HTTP downgrade on RadarrUrl without new RadarrApiKey clears ONLY RadarrApiKey.
	if err := p.Configure(map[string]any{
		"RadarrUrl": "http://192.168.1.11:7878",
	}); err != nil {
		t.Fatalf("radarr downgrade failed: %v", err)
	}
	cfg = p.Config()
	if cfg["RadarrApiKey"] != "" {
		t.Fatalf("expected RadarrApiKey cleared on HTTPS->HTTP downgrade, got %q", cfg["RadarrApiKey"])
	}
	if cfg["QBittorrentPassword"] != "qbit-secret" {
		t.Fatalf("expected QBittorrentPassword preserved, got %q", cfg["QBittorrentPassword"])
	}

	// 4. Port change (origin change) on QBittorrentUrl without new password clears QBittorrentPassword.
	if err := p.Configure(map[string]any{
		"QBittorrentUrl": "https://192.168.1.12:9090",
	}); err != nil {
		t.Fatalf("qbit port change failed: %v", err)
	}
	if got := p.Config()["QBittorrentPassword"]; got != "" {
		t.Fatalf("expected QBittorrentPassword cleared on port change, got %q", got)
	}

	// 5. Host change WITH a new non-empty secret in the same Configure call keeps the new secret.
	if err := p.Configure(map[string]any{
		"SonarrUrl":      "https://192.168.1.50:8989",
		"SonarrApiKey":   "brand-new-sonarr-key",
		"RadarrUrl":      "https://192.168.1.51:7878",
		"RadarrApiKey":   "brand-new-radarr-key",
		"QBittorrentUrl": "https://192.168.1.52:8080",
		"QBittorrentPassword": "brand-new-qbit-pass",
	}); err != nil {
		t.Fatalf("host change with new secrets failed: %v", err)
	}
	cfg = p.Config()
	if cfg["SonarrApiKey"] != "brand-new-sonarr-key" || cfg["RadarrApiKey"] != "brand-new-radarr-key" || cfg["QBittorrentPassword"] != "brand-new-qbit-pass" {
		t.Fatalf("expected new secrets kept when supplied alongside origin change, got %+v", cfg)
	}

	// 6. Direct helper edge case for invalid URL strings.
	if !serviceOriginChangedOrDowngraded("://bad", "https://192.168.1.50:8989") {
		t.Fatal("expected parse error in serviceOriginChangedOrDowngraded to return true")
	}
}
