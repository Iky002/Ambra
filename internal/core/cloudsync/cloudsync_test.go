package cloudsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func openTestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestWebDAVClient_PropfindAndAuth(t *testing.T) {
	var mu sync.Mutex
	var gotAuth string
	var gotDepth string
	var gotMethod string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotDepth = r.Header.Get("Depth")
		gotMethod = r.Method
		mu.Unlock()

		switch r.URL.Path {
		case "/dav/", "/dav/Movies/":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Movies/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Movies</D:displayname>
        <D:resourcetype><D:collection/></D:resourcetype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/Movies/Sci-Fi/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Sci-Fi</D:displayname>
        <D:resourcetype><D:collection/></D:resourcetype>
        <D:getlastmodified>Mon, 02 Jan 2026 15:04:05 GMT</D:getlastmodified>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/Movies/My%20Movie%20%282026%29.mkv</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>My Movie (2026).mkv</D:displayname>
        <D:resourcetype/>
        <D:getcontentlength>1048576</D:getcontentlength>
        <D:getlastmodified>Tue, 03 Jan 2026 10:00:00 GMT</D:getlastmodified>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
    <D:propstat>
      <D:prop><D:quota-available-bytes/></D:prop>
      <D:status>HTTP/1.1 404 Not Found</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/Movies/forbidden.mkv</D:href>
    <D:propstat>
      <D:prop/>
      <D:status>HTTP/1.1 403 Forbidden</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
		case "/dav/err/":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case "/dav/badxml/":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<not-valid-xml`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(true)
	ctx := context.Background()

	// 1. Basic Auth
	cfg := MountConfig{
		Provider:        ProviderWebDAV,
		BaseURL:         srv.URL + "/dav",
		Username:        "alice",
		Password:        "s3cr3t",
		AllowPrivateLAN: true,
	}
	entries, err := client.ListDir(ctx, cfg, "/Movies")
	if err != nil {
		t.Fatalf("ListDir basic auth: %v", err)
	}
	if gotMethod != "PROPFIND" || gotDepth != "1" {
		t.Fatalf("unexpected method=%q depth=%q", gotMethod, gotDepth)
	}
	if !strings.HasPrefix(gotAuth, "Basic ") {
		t.Fatalf("expected Basic auth header, got %q", gotAuth)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries (self & 403 skipped), got %d: %+v", len(entries), entries)
	}
	if !entries[0].IsDir || entries[0].Name != "Sci-Fi" || entries[0].Path != "/Movies/Sci-Fi" {
		t.Fatalf("unexpected first entry (dir): %+v", entries[0])
	}
	if entries[1].IsDir || entries[1].Name != "My Movie (2026).mkv" || entries[1].Size != 1048576 {
		t.Fatalf("unexpected second entry (file): %+v", entries[1])
	}
	if !strings.HasSuffix(entries[1].RawURL, "/dav/Movies/My%20Movie%20%282026%29.mkv") {
		t.Fatalf("unexpected RawURL: %q", entries[1].RawURL)
	}
	if entries[1].Modified.IsZero() {
		t.Fatalf("expected parsed Modified time")
	}

	// 2. Bearer token auth (raw and already-prefixed)
	cfgToken := MountConfig{
		Provider:        ProviderWebDAV,
		BaseURL:         srv.URL + "/dav",
		Token:           "my-jwt-token",
		AllowPrivateLAN: true,
	}
	if _, err := client.ListDir(ctx, cfgToken, "/Movies"); err != nil {
		t.Fatalf("ListDir bearer token: %v", err)
	}
	if gotAuth != "Bearer my-jwt-token" {
		t.Fatalf("expected Bearer header, got %q", gotAuth)
	}
	cfgToken.Token = "Bearer already-prefixed"
	if _, err := client.ListDir(ctx, cfgToken, "/Movies"); err != nil {
		t.Fatalf("ListDir prefixed bearer token: %v", err)
	}
	if gotAuth != "Bearer already-prefixed" {
		t.Fatalf("expected prefixed Bearer header, got %q", gotAuth)
	}

	// 3. Error status & malformed XML
	if _, err := client.ListDir(ctx, cfg, "/err"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
	if _, err := client.ListDir(ctx, cfg, "/badxml"); err == nil || !strings.Contains(err.Error(), "parse webdav xml") {
		t.Fatalf("expected xml parse error, got %v", err)
	}

	// 4. SSRF blocking when AllowPrivateLAN is false against loopback httptest server
	cfgNoLAN := cfg
	cfgNoLAN.AllowPrivateLAN = false
	if _, err := client.ListDir(ctx, cfgNoLAN, "/Movies"); err == nil {
		t.Fatalf("expected SSRF error for loopback when AllowPrivateLAN=false")
	}

	// 5. Unsupported provider
	cfgBadProv := cfg
	cfgBadProv.Provider = "s3"
	if _, err := client.ListDir(ctx, cfgBadProv, "/Movies"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for unsupported provider, got %v", err)
	}
}

func TestAlistClient_PaginationAndRawURL(t *testing.T) {
	var gotTokens []string
	var gotPages []int
	var gotPassword string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fs/list" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req alistListRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		gotTokens = append(gotTokens, r.Header.Get("Authorization"))
		gotPages = append(gotPages, req.Page)
		gotPassword = req.Password

		switch req.Path {
		case "/Shows":
			w.Header().Set("Content-Type", "application/json")
			if req.Page == 1 {
				_, _ = fmt.Fprint(w, `{
					"code": 200,
					"message": "success",
					"data": {
						"total": 3,
						"content": [
							{"name": "Season 01", "size": 0, "is_dir": true, "modified": "2026-01-01T00:00:00Z"},
							{"name": "Ep01.mkv", "size": 500, "is_dir": false, "modified": "2026-01-01T01:00:00Z", "raw_url": "https://cdn.example.com/ep01.mkv"}
						]
					}
				}`)
			} else {
				_, _ = fmt.Fprint(w, `{
					"code": 200,
					"message": "success",
					"data": {
						"total": 3,
						"content": [
							{"name": "Ep02.mp4", "size": 600, "is_dir": false, "modified": "2026-01-02T01:00:00Z", "sign": "sig123"}
						]
					}
				}`)
			}
		case "/api-error":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code": 403, "message": "forbidden"}`)
		case "/http-error":
			http.Error(w, "internal error", http.StatusInternalServerError)
		case "/bad-json":
			_, _ = fmt.Fprint(w, `{broken`)
		default:
			_, _ = fmt.Fprint(w, `{"code": 200, "message": "success", "data": {"total": 0, "content": []}}`)
		}
	}))
	defer srv.Close()

	client := NewClient(true)
	client.alistPerPage = 2
	ctx := context.Background()

	cfg := MountConfig{
		Provider:        ProviderOpenList,
		BaseURL:         srv.URL,
		Password:        "dirpass",
		Token:           "alist-secret-token",
		AllowPrivateLAN: true,
	}

	entries, err := client.ListDir(ctx, cfg, "/Shows")
	if err != nil {
		t.Fatalf("ListDir alist: %v", err)
	}
	if len(gotPages) != 2 || gotPages[0] != 1 || gotPages[1] != 2 {
		t.Fatalf("expected 2 paginated requests, got %v", gotPages)
	}
	if gotTokens[0] != "alist-secret-token" || gotPassword != "dirpass" {
		t.Fatalf("unexpected auth token=%q password=%q", gotTokens[0], gotPassword)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d: %+v", len(entries), entries)
	}
	// Sorted: dirs first, then alphabetical
	if !entries[0].IsDir || entries[0].Name != "Season 01" {
		t.Fatalf("unexpected dir entry: %+v", entries[0])
	}
	if entries[1].Name != "Ep01.mkv" || entries[1].RawURL != srv.URL+"/d/Shows/Ep01.mkv" {
		t.Fatalf("expected durable /d download url preferred over ephemeral raw_url, got %+v", entries[1])
	}
	if entries[2].Name != "Ep02.mp4" || !strings.Contains(entries[2].RawURL, "/d/Shows/Ep02.mp4?sign=sig123") {
		t.Fatalf("expected /d download url with sign, got %+v", entries[2])
	}

	// Error cases
	if _, err := client.ListDir(ctx, cfg, "/api-error"); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("expected api error, got %v", err)
	}
	if _, err := client.ListDir(ctx, cfg, "/http-error"); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected http 500 error, got %v", err)
	}
	if _, err := client.ListDir(ctx, cfg, "/bad-json"); err == nil || !strings.Contains(err.Error(), "decode alist") {
		t.Fatalf("expected json decode error, got %v", err)
	}
}

func TestService_CRUDValidationAndSecretPreservation(t *testing.T) {
	st := openTestStore(t)
	svc := NewService(st)
	ctx := context.Background()
	strmDir := filepath.Join(t.TempDir(), "strm")

	// Empty initially
	list, err := svc.ListMounts(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("expected empty list, got %v err=%v", list, err)
	}

	// Validation errors
	badCases := []MountConfig{
		{Name: "", Provider: ProviderWebDAV, BaseURL: "http://127.0.0.1:8080", LocalStrmDir: strmDir, AllowPrivateLAN: true},
		{Name: "BadProv", Provider: "ftp", BaseURL: "http://127.0.0.1:8080", LocalStrmDir: strmDir, AllowPrivateLAN: true},
		{Name: "BadScheme", Provider: ProviderWebDAV, BaseURL: "ftp://127.0.0.1:8080", LocalStrmDir: strmDir, AllowPrivateLAN: true},
		{Name: "NoHost", Provider: ProviderWebDAV, BaseURL: "http:///dav", LocalStrmDir: strmDir, AllowPrivateLAN: true},
		{Name: "MetadataIP", Provider: ProviderWebDAV, BaseURL: "http://169.254.169.254/latest", LocalStrmDir: strmDir, AllowPrivateLAN: true},
		{Name: "PrivateBlocked", Provider: ProviderWebDAV, BaseURL: "http://192.168.1.10/dav", LocalStrmDir: strmDir, AllowPrivateLAN: false},
		{Name: "EmptyDir", Provider: ProviderWebDAV, BaseURL: "http://127.0.0.1:8080", LocalStrmDir: "", AllowPrivateLAN: true},
		{Name: "DotDir", Provider: ProviderWebDAV, BaseURL: "http://127.0.0.1:8080", LocalStrmDir: ".", AllowPrivateLAN: true},
		{Name: "TraversalDir", Provider: ProviderWebDAV, BaseURL: "http://127.0.0.1:8080", LocalStrmDir: "/tmp/../etc", AllowPrivateLAN: true},
		{Name: "NulDir", Provider: ProviderWebDAV, BaseURL: "http://127.0.0.1:8080", LocalStrmDir: "/tmp/a\x00b", AllowPrivateLAN: true},
		{Name: "BadPrefix", Provider: ProviderWebDAV, BaseURL: "http://127.0.0.1:8080", LocalStrmDir: strmDir, StreamURLPrefix: "javascript:alert(1)", AllowPrivateLAN: true},
	}
	for _, bc := range badCases {
		if _, err := svc.UpsertMount(ctx, bc); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("case %q: expected ErrInvalidConfig, got %v", bc.Name, err)
		}
	}

	// Create mount with real secrets
	cfg := DefaultMountConfig()
	cfg.Name = "Home NAS"
	cfg.Provider = ProviderAlist
	cfg.BaseURL = "http://127.0.0.1:5244"
	cfg.Username = "admin"
	cfg.Password = "real-password"
	cfg.Token = "real-token"
	cfg.LocalStrmDir = strmDir
	cfg.Extensions = []string{"MKV", ".mp4", "mkv", ""}

	created, err := svc.UpsertMount(ctx, cfg)
	if err != nil {
		t.Fatalf("UpsertMount create: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("expected generated ID")
	}
	if created.Password != MaskedSecret || created.Token != MaskedSecret {
		t.Fatalf("expected masked secrets on create, got pass=%q tok=%q", created.Password, created.Token)
	}
	if len(created.Extensions) != 2 || created.Extensions[0] != ".mkv" || created.Extensions[1] != ".mp4" {
		t.Fatalf("expected normalized deduplicated extensions, got %v", created.Extensions)
	}

	// Update with masked/empty secrets preserves original secrets
	update := created
	update.Name = "Home NAS Updated"
	update.Password = MaskedSecret
	update.Token = ""
	updated, err := svc.UpsertMount(ctx, update)
	if err != nil {
		t.Fatalf("UpsertMount update: %v", err)
	}
	if updated.Password != MaskedSecret || updated.Token != MaskedSecret {
		t.Fatalf("expected masked secrets after update, got pass=%q tok=%q", updated.Password, updated.Token)
	}

	// Verify real secrets persisted in SQLite
	svc.mu.Lock()
	rawMounts, err := svc.loadMountsLocked(ctx)
	svc.mu.Unlock()
	if err != nil || len(rawMounts) != 1 {
		t.Fatalf("loadMountsLocked: %v len=%d", err, len(rawMounts))
	}
	if rawMounts[0].Password != "real-password" || rawMounts[0].Token != "real-token" {
		t.Fatalf("secrets were not preserved: pass=%q tok=%q", rawMounts[0].Password, rawMounts[0].Token)
	}

	// GetMount & DeleteMount
	got, err := svc.GetMount(ctx, created.ID)
	if err != nil || got.Name != "Home NAS Updated" || got.Password != MaskedSecret {
		t.Fatalf("GetMount: %+v err=%v", got, err)
	}
	if _, err := svc.GetMount(ctx, "nonexistent"); !errors.Is(err, ErrMountNotFound) {
		t.Fatalf("expected ErrMountNotFound, got %v", err)
	}
	if err := svc.DeleteMount(ctx, created.ID); err != nil {
		t.Fatalf("DeleteMount: %v", err)
	}
	if err := svc.DeleteMount(ctx, created.ID); !errors.Is(err, ErrMountNotFound) {
		t.Fatalf("expected ErrMountNotFound on second delete, got %v", err)
	}
}

func TestService_SyncLifecycle_Orphans_Traversal_And_Callback(t *testing.T) {
	var mu sync.Mutex
	phase := 1

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		p := phase
		mu.Unlock()

		var req alistListRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "sync-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch req.Path {
		case "/Media":
			switch p {
			case 1, 2:
				_, _ = fmt.Fprint(w, `{
					"code": 200, "message": "success",
					"data": {
						"total": 5,
						"content": [
							{"name": "Movies", "is_dir": true},
							{"name": "README.txt", "is_dir": false, "size": 10},
							{"name": "RootFilm.mkv", "is_dir": false, "size": 1000, "sign": "v1", "raw_url": "https://stream.example.com/root-v1.mkv"},
							{"name": "../../etc/passwd.mkv", "is_dir": false, "size": 100, "raw_url": "https://evil.example.com/x.mkv"},
							{"name": "..", "is_dir": true}
						]
					}
				}`)
			case 3:
				// RootFilm URL updated, Movies/Inception removed remotely!
				_, _ = fmt.Fprint(w, `{
					"code": 200, "message": "success",
					"data": {
						"total": 2,
						"content": [
							{"name": "Movies", "is_dir": true},
							{"name": "RootFilm.mkv", "is_dir": false, "size": 1000, "sign": "v2", "raw_url": "https://stream.example.com/root-v2.mkv"}
						]
					}
				}`)
			}
		case "/Media/Movies":
			if p == 1 || p == 2 {
				_, _ = fmt.Fprint(w, `{
					"code": 200, "message": "success",
					"data": {
						"total": 1,
						"content": [
							{"name": "Inception.mp4", "is_dir": false, "size": 2000, "raw_url": "https://stream.example.com/inception.mp4"}
						]
					}
				}`)
			} else {
				_, _ = fmt.Fprint(w, `{"code": 200, "message": "success", "data": {"total": 0, "content": []}}`)
			}
		default:
			_, _ = fmt.Fprint(w, `{"code": 200, "message": "success", "data": {"total": 0, "content": []}}`)
		}
	}))
	defer srv.Close()

	st := openTestStore(t)
	var callbackMounts []MountConfig
	svc := NewService(st, WithOnSyncComplete(func(_ context.Context, m MountConfig) {
		callbackMounts = append(callbackMounts, m)
	}))
	ctx := context.Background()

	strmDir := filepath.Join(t.TempDir(), "strm-out")
	// Pre-create a non-.strm file that must NEVER be deleted by orphan cleanup.
	if err := os.MkdirAll(filepath.Join(strmDir, "Movies"), 0o755); err != nil {
		t.Fatal(err)
	}
	nfoPath := filepath.Join(strmDir, "Movies", "Inception.nfo")
	if err := os.WriteFile(nfoPath, []byte("<movie/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	mount, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Alist Media",
		Provider:        ProviderAlist,
		Enabled:         true,
		BaseURL:         srv.URL,
		RemotePath:      "/Media",
		Token:           "sync-token",
		LocalStrmDir:    strmDir,
		AllowPrivateLAN: true,
		DeleteOrphans:   true,
	})
	if err != nil {
		t.Fatalf("UpsertMount: %v", err)
	}

	// Phase 1: Initial sync creates 2 .strm files and rejects 2 traversal entries
	stats1, err := svc.SyncMount(ctx, mount.ID)
	if err != nil {
		t.Fatalf("SyncMount phase 1: %v", err)
	}
	if stats1.Created != 2 || stats1.Updated != 0 || stats1.Skipped != 0 || stats1.Removed != 0 || stats1.Errors != 2 {
		t.Fatalf("unexpected phase 1 stats: %+v", stats1)
	}
	if len(callbackMounts) != 1 || callbackMounts[0].Token != MaskedSecret {
		t.Fatalf("expected onSyncComplete called with masked mount, got %+v", callbackMounts)
	}
	rootStrm, err := os.ReadFile(filepath.Join(strmDir, "RootFilm.strm"))
	if err != nil || strings.TrimSpace(string(rootStrm)) != srv.URL+"/d/Media/RootFilm.mkv?sign=v1" {
		t.Fatalf("unexpected RootFilm.strm: %q err=%v", string(rootStrm), err)
	}
	incStrm, err := os.ReadFile(filepath.Join(strmDir, "Movies", "Inception.strm"))
	if err != nil || strings.TrimSpace(string(incStrm)) != srv.URL+"/d/Media/Movies/Inception.mp4" {
		t.Fatalf("unexpected Inception.strm: %q err=%v", string(incStrm), err)
	}

	// Phase 2: Re-sync skips unchanged files
	mu.Lock()
	phase = 2
	mu.Unlock()
	stats2, err := svc.SyncMount(ctx, mount.ID)
	if err != nil {
		t.Fatalf("SyncMount phase 2: %v", err)
	}
	if stats2.Created != 0 || stats2.Updated != 0 || stats2.Skipped != 2 || stats2.Removed != 0 {
		t.Fatalf("unexpected phase 2 stats: %+v", stats2)
	}

	// Phase 3: Updated URL + orphan cleanup (must NOT delete Inception.nfo!)
	mu.Lock()
	phase = 3
	mu.Unlock()
	stats3, err := svc.SyncMount(ctx, mount.ID)
	if err != nil {
		t.Fatalf("SyncMount phase 3: %v", err)
	}
	if stats3.Created != 0 || stats3.Updated != 1 || stats3.Removed != 1 {
		t.Fatalf("unexpected phase 3 stats: %+v", stats3)
	}
	rootStrm2, _ := os.ReadFile(filepath.Join(strmDir, "RootFilm.strm"))
	if strings.TrimSpace(string(rootStrm2)) != srv.URL+"/d/Media/RootFilm.mkv?sign=v2" {
		t.Fatalf("expected updated URL, got %q", string(rootStrm2))
	}
	if _, err := os.Stat(filepath.Join(strmDir, "Movies", "Inception.strm")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected orphaned Inception.strm to be removed")
	}
	if _, err := os.Stat(nfoPath); err != nil {
		t.Fatalf("non-.strm file Inception.nfo must NEVER be deleted: %v", err)
	}

	// Verify LastSyncAt and LastSyncStats persisted
	persisted, err := svc.GetMount(ctx, mount.ID)
	if err != nil || persisted.LastSyncAt == nil || persisted.LastSyncStats == nil || persisted.LastSyncStats.Updated != 1 {
		t.Fatalf("expected persisted sync status, got %+v err=%v", persisted, err)
	}

	// Test BrowseMount by MountID (inherits saved token) and inline
	browsed, err := svc.BrowseMount(ctx, BrowseRequest{MountID: mount.ID, Path: "/Media"})
	if err != nil || len(browsed) != 2 {
		t.Fatalf("BrowseMount by ID: len=%d err=%v", len(browsed), err)
	}
	browsedInline, err := svc.BrowseMount(ctx, BrowseRequest{
		Provider: ProviderAlist,
		BaseURL:  srv.URL,
		Token:    "sync-token",
		Path:     "/Media",
	})
	if err != nil || len(browsedInline) != 2 {
		t.Fatalf("BrowseMount inline: len=%d err=%v", len(browsedInline), err)
	}
}

func TestService_StreamURLPrefix_SyncAllEnabled_And_Limits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		switch r.URL.Path {
		case "/dav/":
			_, _ = fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
  <d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
  <d:response><d:href>/dav/a.mkv</d:href><d:propstat><d:prop><d:getcontentlength>10</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case "/dav/sub/":
			_, _ = fmt.Fprint(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
  <d:response><d:href>/dav/sub/b.mp4</d:href><d:propstat><d:prop><d:getcontentlength>20</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := openTestStore(t)
	svc := NewService(st)
	ctx := context.Background()

	dir1 := filepath.Join(t.TempDir(), "enabled-mount")
	dir2 := filepath.Join(t.TempDir(), "disabled-mount")

	m1, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Enabled DAV",
		Provider:        ProviderWebDAV,
		Enabled:         true,
		BaseURL:         srv.URL + "/dav",
		RemotePath:      "/",
		LocalStrmDir:    dir1,
		StreamURLPrefix: "https://proxy.example.com/stream",
		AllowPrivateLAN: true,
		DeleteOrphans:   false,
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Disabled DAV",
		Provider:        ProviderWebDAV,
		Enabled:         false,
		BaseURL:         srv.URL + "/dav",
		RemotePath:      "/",
		LocalStrmDir:    dir2,
		AllowPrivateLAN: true,
		DeleteOrphans:   true,
	})
	if err != nil {
		t.Fatal(err)
	}

	results, err := svc.SyncAllEnabled(ctx)
	if err != nil {
		t.Fatalf("SyncAllEnabled: %v", err)
	}
	if len(results) != 1 || results[m1.ID].Created != 2 {
		t.Fatalf("expected only enabled mount synced with 2 created, got %+v", results)
	}
	if _, exists := results[m2.ID]; exists {
		t.Fatalf("disabled mount should not be synced")
	}

	content, err := os.ReadFile(filepath.Join(dir1, "sub", "b.strm"))
	if err != nil || strings.TrimSpace(string(content)) != "https://proxy.example.com/stream/sub/b.mp4" {
		t.Fatalf("expected StreamURLPrefix applied, got %q err=%v", string(content), err)
	}

	// Verify maxDepth=0 skips subdirectory
	dir3 := filepath.Join(t.TempDir(), "shallow")
	svc.maxDepth = 0
	m3, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Shallow",
		Provider:        ProviderWebDAV,
		Enabled:         false,
		BaseURL:         srv.URL + "/dav",
		LocalStrmDir:    dir3,
		AllowPrivateLAN: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stShallow, err := svc.SyncMount(ctx, m3.ID)
	if err != nil || stShallow.Created != 1 {
		t.Fatalf("expected 1 file at depth 0, got %+v err=%v", stShallow, err)
	}

	// Verify SyncMount on nonexistent ID
	if _, err := svc.SyncMount(ctx, "missing-id"); !errors.Is(err, ErrMountNotFound) {
		t.Fatalf("expected ErrMountNotFound, got %v", err)
	}
}

func TestService_EdgeCases_And_Helpers(t *testing.T) {
	ctx := context.Background()

	// 1. Nil store errors
	nilSvc := NewService(nil)
	if _, err := nilSvc.ListMounts(ctx); err == nil {
		t.Fatalf("expected error on nil store ListMounts")
	}
	if _, err := nilSvc.GetMount(ctx, "x"); err == nil {
		t.Fatalf("expected error on nil store GetMount")
	}
	if _, err := nilSvc.UpsertMount(ctx, MountConfig{Name: "x"}); err == nil {
		t.Fatalf("expected error on nil store UpsertMount")
	}
	if err := nilSvc.DeleteMount(ctx, "x"); err == nil {
		t.Fatalf("expected error on nil store DeleteMount")
	}
	if _, err := nilSvc.SyncMount(ctx, "x"); err == nil {
		t.Fatalf("expected error on nil store SyncMount")
	}
	if _, err := nilSvc.SyncAllEnabled(ctx); err == nil {
		t.Fatalf("expected error on nil store SyncAllEnabled")
	}
	if _, err := nilSvc.BrowseMount(ctx, BrowseRequest{MountID: "x"}); err == nil {
		t.Fatalf("expected error on nil store BrowseMount")
	}
	nilSvc.mu.Lock()
	if err := nilSvc.saveMountsLocked(ctx, nil); err == nil {
		t.Fatalf("expected error on nil store saveMountsLocked")
	}
	nilSvc.mu.Unlock()

	// 2. Corrupt JSON in server_config
	st := openTestStore(t)
	_, err := st.Writer.ExecContext(ctx,
		`INSERT INTO server_config(key, value_json, updated_at) VALUES(?, ?, 1)`,
		ConfigKey, "{not-json",
	)
	if err != nil {
		t.Fatal(err)
	}
	corruptSvc := NewService(st)
	if _, err := corruptSvc.ListMounts(ctx); err == nil {
		t.Fatalf("expected error decoding corrupt json")
	}
	// Reset to empty string
	_, _ = st.Writer.ExecContext(ctx, `UPDATE server_config SET value_json = '' WHERE key = ?`, ConfigKey)
	if list, err := corruptSvc.ListMounts(ctx); err != nil || len(list) != 0 {
		t.Fatalf("expected empty list for empty value_json, got %v err=%v", list, err)
	}

	// 3. Client helpers & options
	var factoryCalled bool
	svc := NewService(st, WithClientFactory(func(allowPrivateLAN bool) *Client {
		factoryCalled = true
		return NewClient(allowPrivateLAN)
	}))
	var cbCalled bool
	svc.SetOnSyncComplete(func(_ context.Context, _ MountConfig) { cbCalled = true })

	var zeroClient *Client
	if zeroClient.perPage() != defaultAlistPerPage {
		t.Fatalf("expected default perPage on nil client")
	}
	c := NewClient(false)
	if c.httpClientFor(true) == c.httpClient {
		t.Fatalf("expected fresh client when allowPrivateLAN differs")
	}

	// WebDAV & URL helper edge cases
	if got := stripBasePathPrefix("/dav/a", ""); got != "/dav/a" {
		t.Fatalf("stripBasePathPrefix empty base: %q", got)
	}
	if got := stripBasePathPrefix("rel/a", ""); got != "/rel/a" {
		t.Fatalf("stripBasePathPrefix relative: %q", got)
	}
	if got := stripBasePathPrefix("/dav/", "/dav"); got != "/" {
		t.Fatalf("stripBasePathPrefix exact: %q", got)
	}
	if got := stripBasePathPrefix("other/a", "/dav"); got != "/other/a" {
		t.Fatalf("stripBasePathPrefix non-matching: %q", got)
	}
	if got := extractEntryName("/", "Fallback"); got != "Fallback" {
		t.Fatalf("extractEntryName fallback: %q", got)
	}
	if got := extractEntryName("bare", ""); got != "bare" {
		t.Fatalf("extractEntryName bare: %q", got)
	}
	if !parseRemoteTime("not-a-date").IsZero() {
		t.Fatalf("expected zero time for invalid date")
	}
	if !parseRemoteTime("").IsZero() {
		t.Fatalf("expected zero time for empty date")
	}
	if escapeURLPath("/") != "/" {
		t.Fatalf("escapeURLPath root failed")
	}
	if isSafePathSegment("..hidden") || isSafePathSegment("bad..") {
		t.Fatalf("expected leading/trailing .. rejected")
	}
	if isWithinDir("/a/b", "/a/c") || isWithinDir("/a/b", "/a/b") {
		t.Fatalf("isWithinDir should reject sibling and self")
	}
	if _, ok := selectOKPropstat(nil); !ok {
		t.Fatalf("empty propstats should be accepted")
	}

	// buildStreamURL fallback when RawURL is empty
	u, err := buildStreamURL(MountConfig{BaseURL: "http://127.0.0.1:8080/dav", AllowPrivateLAN: true}, RemoteEntry{Path: "/Movies/A.mkv"})
	if err != nil || u != "http://127.0.0.1:8080/dav/Movies/A.mkv" {
		t.Fatalf("buildStreamURL fallback: %q err=%v", u, err)
	}

	// 4. Create mount with MaskedSecret placeholders (must be cleared on create) + empty-only extensions
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req alistListRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Path {
		case "/root":
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":3,"content":[
				{"name":"bad-subdir","is_dir":true},
				{"name":"ok1.mkv","is_dir":false,"raw_url":"https://x.test/1.mkv"},
				{"name":"ok2.mkv","is_dir":false,"raw_url":"https://x.test/2.mkv"}
			]}}`)
		case "/root/bad-subdir":
			http.Error(w, "subdir failed", http.StatusInternalServerError)
		case "/fail-root":
			http.Error(w, "root failed", http.StatusInternalServerError)
		default:
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":0,"content":[]}}`)
		}
	}))
	defer srv.Close()

	strmDir := filepath.Join(t.TempDir(), "edge-strm")
	m, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Edge Mount",
		Provider:        ProviderAlist,
		Enabled:         true,
		BaseURL:         srv.URL,
		RemotePath:      "/root",
		Password:        MaskedSecret,
		Token:           MaskedSecret,
		LocalStrmDir:    strmDir,
		Extensions:      []string{"", "."},
		AllowPrivateLAN: true,
		DeleteOrphans:   true,
	})
	if err != nil {
		t.Fatalf("UpsertMount: %v", err)
	}
	if m.Password != "" || m.Token != "" {
		t.Fatalf("expected MaskedSecret cleared on create, got pass=%q tok=%q", m.Password, m.Token)
	}
	if len(m.Extensions) != len(defaultVideoExtensions) {
		t.Fatalf("expected default extensions fallback, got %v", m.Extensions)
	}

	// BrowseMount edge cases: nonexistent ID, overrides on saved ID, inline masked secrets, invalid provider/url
	if _, err := svc.BrowseMount(ctx, BrowseRequest{MountID: "nope"}); !errors.Is(err, ErrMountNotFound) {
		t.Fatalf("expected ErrMountNotFound, got %v", err)
	}
	allowLAN := true
	if entries, err := svc.BrowseMount(ctx, BrowseRequest{
		MountID:         m.ID,
		Provider:        ProviderOpenList,
		BaseURL:         srv.URL,
		Username:        "u",
		Password:        "p",
		Token:           "t",
		AllowPrivateLAN: &allowLAN,
		Path:            "/empty",
	}); err != nil || len(entries) != 0 {
		t.Fatalf("BrowseMount overrides: len=%d err=%v", len(entries), err)
	}
	if entries, err := svc.BrowseMount(ctx, BrowseRequest{
		Provider:        ProviderAlist,
		BaseURL:         srv.URL,
		Password:        MaskedSecret,
		Token:           MaskedSecret,
		AllowPrivateLAN: &allowLAN,
		Path:            "/empty",
	}); err != nil || len(entries) != 0 {
		t.Fatalf("BrowseMount inline masked: len=%d err=%v", len(entries), err)
	}
	if _, err := svc.BrowseMount(ctx, BrowseRequest{Provider: "bad", BaseURL: srv.URL}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for bad browse provider, got %v", err)
	}
	if _, err := svc.BrowseMount(ctx, BrowseRequest{Provider: ProviderAlist, BaseURL: "ftp://bad"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for bad browse url, got %v", err)
	}

	// SyncMount with failing subdir (non-fatal -> stats.Errors++ and callback still fires)
	stats, err := svc.SyncMount(ctx, m.ID)
	if err != nil {
		t.Fatalf("SyncMount with failing subdir: %v", err)
	}
	if !factoryCalled || !cbCalled || stats.Created != 2 || stats.Errors != 1 {
		t.Fatalf("unexpected sync result: factory=%v cb=%v stats=%+v", factoryCalled, cbCalled, stats)
	}

	// SyncMount with maxEntries=2 cap (1 dir + 1 file processed, 2nd file capped)
	svc.maxEntries = 2
	statsCap, err := svc.SyncMount(ctx, m.ID)
	if err != nil {
		t.Fatalf("SyncMount maxEntries: %v", err)
	}
	if statsCap.Skipped != 1 {
		t.Fatalf("expected 1 file processed before cap, got %+v", statsCap)
	}
	svc.maxEntries = MaxSyncEntries

	// ListMounts non-empty
	listed, err := svc.ListMounts(ctx)
	if err != nil || len(listed) == 0 {
		t.Fatalf("ListMounts non-empty: len=%d err=%v", len(listed), err)
	}

	// nil clientFactory fallback
	svcNoFactory := &Service{store: st}
	if svcNoFactory.newClient(true) == nil {
		t.Fatalf("expected default client when clientFactory is nil")
	}

	// writeStrmIfChanged error when target is a directory
	tmpDirBase := t.TempDir()
	dirAsFile := filepath.Join(tmpDirBase, "conflict.strm")
	if err := os.MkdirAll(dirAsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeStrmIfChanged(tmpDirBase, dirAsFile, "https://example.com/a.mkv"); err == nil {
		t.Fatalf("expected error writing strm over directory")
	}

	// cleanupOrphanStrmFiles on missing directory
	if _, err := cleanupOrphanStrmFiles(filepath.Join(t.TempDir(), "does-not-exist"), nil); err == nil {
		t.Fatalf("expected walk error on nonexistent dir")
	}

	// buildStreamURL error branches
	if _, err := buildStreamURL(MountConfig{StreamURLPrefix: "://bad"}, RemoteEntry{Path: "/a.mkv"}); err == nil {
		t.Fatalf("expected error for invalid stream_url_prefix")
	}
	if _, err := buildStreamURL(MountConfig{BaseURL: "://bad"}, RemoteEntry{Path: "/a.mkv"}); err == nil {
		t.Fatalf("expected error for invalid base_url")
	}

	// WebDAV XML edge cases: empty href, bad href, empty API error message in Alist
	srvExtra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<multistatus>
				<response><href></href></response>
				<response><href>http://[::1]:badport/</href></response>
				<response><href>/dav/..mkv</href><propstat><prop><getcontentlength>5</getcontentlength></prop><status>HTTP/1.1 200 OK</status></propstat></response>
			</multistatus>`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/emptymsg/api/fs/list" {
			_, _ = fmt.Fprint(w, `{"code":500,"message":""}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":1,"content":[{"name":"","is_dir":false}]}}`)
	}))
	defer srvExtra.Close()

	cl := NewClient(true)
	if entries, err := cl.ListDir(ctx, MountConfig{Provider: ProviderWebDAV, BaseURL: srvExtra.URL + "/dav", AllowPrivateLAN: true}, "/"); err != nil || len(entries) != 1 {
		t.Fatalf("WebDAV edge xml: len=%d err=%v", len(entries), err)
	}
	if _, err := cl.ListDir(ctx, MountConfig{Provider: ProviderAlist, BaseURL: srvExtra.URL + "/emptymsg", AllowPrivateLAN: true}, "/"); err == nil || !strings.Contains(err.Error(), "unknown error") {
		t.Fatalf("expected unknown error fallback, got %v", err)
	}
	if entries, err := cl.ListDir(ctx, MountConfig{Provider: ProviderAlist, BaseURL: srvExtra.URL, AllowPrivateLAN: true}, "/"); err != nil || len(entries) != 0 {
		t.Fatalf("expected empty name skipped in alist, got %+v err=%v", entries, err)
	}

	// SyncMount with canceled context
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.SyncMount(cctx, m.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// SyncAllEnabled with a failing root mount -> records LastError and returns aggregated error
	mFail, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Fail Root",
		Provider:        ProviderAlist,
		Enabled:         true,
		BaseURL:         srv.URL,
		RemotePath:      "/fail-root",
		LocalStrmDir:    filepath.Join(t.TempDir(), "fail-strm"),
		AllowPrivateLAN: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAllEnabled(ctx); err == nil {
		t.Fatalf("expected aggregated error from SyncAllEnabled")
	}
	persistedFail, err := svc.GetMount(ctx, mFail.ID)
	if err != nil || persistedFail.LastError == "" {
		t.Fatalf("expected LastError persisted on failed mount, got %+v err=%v", persistedFail, err)
	}
}

func TestSameURLOriginAndSecretInheritance(t *testing.T) {
	// 1. sameURLOrigin unit checks
	if !sameURLOrigin("http://Example.COM/dav", "http://example.com:80/other") {
		t.Fatalf("expected same origin for normalized http default port")
	}
	if !sameURLOrigin("https://nas.local/a", "HTTPS://NAS.LOCAL:443/b") {
		t.Fatalf("expected same origin for normalized https default port")
	}
	if sameURLOrigin("http://example.com", "https://example.com") {
		t.Fatalf("expected different origin for http vs https")
	}
	if sameURLOrigin("http://example.com:8080", "http://example.com:8081") {
		t.Fatalf("expected different origin for different ports")
	}
	if sameURLOrigin("http://a.example.com", "http://b.example.com") {
		t.Fatalf("expected different origin for different hosts")
	}
	if sameURLOrigin("://bad", "http://example.com") || sameURLOrigin("http://example.com", "://bad") {
		t.Fatalf("expected false for unparseable URLs")
	}
	if !sameURLOrigin("ftp://example.com", "ftp://example.com") {
		t.Fatalf("expected same origin for identical ftp urls")
	}
	if sameURLOrigin("/relative", "http://example.com") || sameURLOrigin("http:///nohost", "http:///nohost") {
		t.Fatalf("expected false for empty scheme or host")
	}

	// 2. UpsertMount secret inheritance vs origin/provider change
	st := openTestStore(t)
	svc := NewService(st)
	ctx := context.Background()
	strmDir := filepath.Join(t.TempDir(), "strm")

	var gotAuthPrimary, gotAuthAttacker string
	var authMu sync.Mutex

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authMu.Lock()
		gotAuthPrimary = r.Header.Get("Authorization")
		authMu.Unlock()
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprint(w, `<D:multistatus xmlns:D="DAV:"></D:multistatus>`)
	}))
	defer primarySrv.Close()

	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authMu.Lock()
		gotAuthAttacker = r.Header.Get("Authorization")
		authMu.Unlock()
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprint(w, `<D:multistatus xmlns:D="DAV:"></D:multistatus>`)
	}))
	defer attackerSrv.Close()

	created, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Primary",
		Provider:        ProviderWebDAV,
		BaseURL:         primarySrv.URL + "/dav",
		Username:        "alice",
		Password:        "super-secret",
		Token:           "secret-tok",
		LocalStrmDir:    strmDir,
		AllowPrivateLAN: true,
	})
	if err != nil {
		t.Fatalf("UpsertMount create: %v", err)
	}

	// BrowseMount with same origin (different path) inherits saved secret
	if _, err := svc.BrowseMount(ctx, BrowseRequest{
		MountID: created.ID,
		BaseURL: primarySrv.URL + "/other-path",
		Path:    "/",
	}); err != nil {
		t.Fatalf("BrowseMount same origin: %v", err)
	}
	authMu.Lock()
	if !strings.HasPrefix(gotAuthPrimary, "Basic ") {
		authMu.Unlock()
		t.Fatalf("expected Basic auth inherited on same origin, got %q", gotAuthPrimary)
	}
	authMu.Unlock()

	// BrowseMount with attacker origin MUST NOT forward saved password or token
	if _, err := svc.BrowseMount(ctx, BrowseRequest{
		MountID: created.ID,
		BaseURL: attackerSrv.URL + "/dav",
		Path:    "/",
	}); err != nil {
		t.Fatalf("BrowseMount different origin: %v", err)
	}
	authMu.Lock()
	if gotAuthAttacker != "" && strings.Contains(gotAuthAttacker, "super-secret") {
		authMu.Unlock()
		t.Fatalf("saved password leaked to attacker origin: %q", gotAuthAttacker)
	}
	if strings.HasPrefix(gotAuthAttacker, "Bearer ") {
		authMu.Unlock()
		t.Fatalf("saved token leaked to attacker origin: %q", gotAuthAttacker)
	}
	// Note: Username is still set so BasicAuth would send alice:"" unless cleared, check password is empty.
	authMu.Unlock()

	// Verify UpsertMount with origin change clears saved secrets when masked/empty
	changedOrigin := created
	changedOrigin.BaseURL = attackerSrv.URL + "/dav"
	changedOrigin.Password = MaskedSecret
	changedOrigin.Token = ""
	updated, err := svc.UpsertMount(ctx, changedOrigin)
	if err != nil {
		t.Fatalf("UpsertMount origin change: %v", err)
	}
	if updated.Password != "" || updated.Token != "" {
		t.Fatalf("expected saved secrets cleared on origin change, got pass=%q tok=%q", updated.Password, updated.Token)
	}

	// Re-set secrets, then change provider on same origin -> secrets cleared
	updated.Password = "new-secret"
	updated.Token = "new-tok"
	reSaved, err := svc.UpsertMount(ctx, updated)
	if err != nil {
		t.Fatalf("UpsertMount re-save: %v", err)
	}
	reSaved.Provider = ProviderAlist
	reSaved.Password = MaskedSecret
	reSaved.Token = MaskedSecret
	changedProv, err := svc.UpsertMount(ctx, reSaved)
	if err != nil {
		t.Fatalf("UpsertMount provider change: %v", err)
	}
	if changedProv.Password != "" || changedProv.Token != "" {
		t.Fatalf("expected saved secrets cleared on provider change, got pass=%q tok=%q", changedProv.Password, changedProv.Token)
	}
}

func TestLocalStrmDirRestrictionAndSymlinkEscape(t *testing.T) {
	st := openTestStore(t)
	svc := NewService(st)
	ctx := context.Background()

	// 1. Reject relative path and filesystem root
	for _, badDir := range []string{"relative/strm", "strm", "/"} {
		if _, err := sanitizeLocalStrmDir(badDir); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for local_strm_dir=%q, got %v", badDir, err)
		}
	}

	// 2. Symlink escape tests during executeSync and writeStrmIfChanged
	outsideDir := t.TempDir()
	victimFile := filepath.Join(outsideDir, "victim.txt")
	if err := os.WriteFile(victimFile, []byte("DO_NOT_OVERWRITE"), 0o644); err != nil {
		t.Fatal(err)
	}

	strmDir := filepath.Join(t.TempDir(), "strm-root")
	if err := os.MkdirAll(strmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink directory: strmDir/EscapedDir -> outsideDir
	if err := os.Symlink(outsideDir, filepath.Join(strmDir, "EscapedDir")); err != nil {
		t.Fatal(err)
	}
	// Symlink leaf file: strmDir/LeafLink.strm -> outsideDir/victim.txt
	if err := os.Symlink(victimFile, filepath.Join(strmDir, "LeafLink.strm")); err != nil {
		t.Fatal(err)
	}
	// Regular file blocking directory creation: strmDir/NotADir
	if err := os.WriteFile(filepath.Join(strmDir, "NotADir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req alistListRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Path {
		case "/":
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":4,"content":[
				{"name":"EscapedDir","is_dir":true},
				{"name":"NotADir","is_dir":true},
				{"name":"LeafLink.mkv","is_dir":false},
				{"name":"Safe.mkv","is_dir":false}
			]}}`)
		case "/EscapedDir":
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":1,"content":[
				{"name":"Pwned.mkv","is_dir":false}
			]}}`)
		case "/NotADir":
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":1,"content":[
				{"name":"Blocked.mkv","is_dir":false}
			]}}`)
		default:
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":0,"content":[]}}`)
		}
	}))
	defer srv.Close()

	m, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Symlink Test",
		Provider:        ProviderAlist,
		BaseURL:         srv.URL,
		RemotePath:      "/",
		LocalStrmDir:    strmDir,
		AllowPrivateLAN: true,
		DeleteOrphans:   true,
	})
	if err != nil {
		t.Fatalf("UpsertMount: %v", err)
	}

	stats, err := svc.SyncMount(ctx, m.ID)
	if err != nil {
		t.Fatalf("SyncMount: %v", err)
	}
	if stats.Created != 1 || stats.Errors != 3 {
		t.Fatalf("expected 1 safe file created and 3 symlink/file errors, got %+v", stats)
	}
	// Verify outsideDir/Pwned.strm was NOT created
	if _, err := os.Stat(filepath.Join(outsideDir, "Pwned.strm")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink dir escape created file outside base dir!")
	}
	// Verify victim.txt was NOT overwritten
	gotVictim, _ := os.ReadFile(victimFile)
	if string(gotVictim) != "DO_NOT_OVERWRITE" {
		t.Fatalf("symlink leaf escape overwrote victim file: %q", string(gotVictim))
	}
	// Verify LeafLink.strm symlink was NOT removed by orphan cleanup
	if _, err := os.Lstat(filepath.Join(strmDir, "LeafLink.strm")); err != nil {
		t.Fatalf("expected symlink skipped by orphan cleanup: %v", err)
	}

	// Direct writeStrmIfChanged escape check
	if _, err := writeStrmIfChanged(strmDir, filepath.Join(outsideDir, "direct.strm"), "https://example.com/a.mkv"); err == nil {
		t.Fatalf("expected writeStrmIfChanged to reject path outside realBaseDir")
	}
}

func TestDeleteOrphansSkippedOnIncompleteSync(t *testing.T) {
	var mu sync.Mutex
	failSubdir := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req alistListRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		fail := failSubdir
		mu.Unlock()

		switch req.Path {
		case "/":
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":2,"content":[
				{"name":"KeepDir","is_dir":true},
				{"name":"Root.mkv","is_dir":false}
			]}}`)
		case "/KeepDir":
			if fail {
				http.Error(w, "transient upstream failure", http.StatusBadGateway)
				return
			}
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":1,"content":[
				{"name":"Episode.mkv","is_dir":false}
			]}}`)
		default:
			_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":0,"content":[]}}`)
		}
	}))
	defer srv.Close()

	st := openTestStore(t)
	svc := NewService(st)
	ctx := context.Background()
	strmDir := filepath.Join(t.TempDir(), "orphan-safe")

	m, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Orphan Safe",
		Provider:        ProviderAlist,
		BaseURL:         srv.URL,
		RemotePath:      "/",
		LocalStrmDir:    strmDir,
		AllowPrivateLAN: true,
		DeleteOrphans:   true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Initial healthy sync creates Root.strm and KeepDir/Episode.strm
	st1, err := svc.SyncMount(ctx, m.ID)
	if err != nil || st1.Created != 2 {
		t.Fatalf("initial sync: %+v err=%v", st1, err)
	}
	epPath := filepath.Join(strmDir, "KeepDir", "Episode.strm")

	// Case A: Subdirectory fails -> Episode.strm MUST NOT be deleted, LastError recorded
	mu.Lock()
	failSubdir = true
	mu.Unlock()
	st2, err := svc.SyncMount(ctx, m.ID)
	if err != nil || st2.Removed != 0 {
		t.Fatalf("subdir failure sync: expected 0 removed, got %+v err=%v", st2, err)
	}
	if _, err := os.Stat(epPath); err != nil {
		t.Fatalf("Episode.strm was wrongly wiped on subdir failure: %v", err)
	}
	got, _ := svc.GetMount(ctx, m.ID)
	if !strings.Contains(got.LastError, "incomplete sync") {
		t.Fatalf("expected incomplete sync recorded in LastError, got %q", got.LastError)
	}

	// Case B: maxDepth skips KeepDir -> Episode.strm MUST NOT be deleted, LastError recorded
	mu.Lock()
	failSubdir = false
	mu.Unlock()
	svc.maxDepth = 0
	st3, err := svc.SyncMount(ctx, m.ID)
	if err != nil || st3.Removed != 0 {
		t.Fatalf("maxDepth sync: expected 0 removed, got %+v err=%v", st3, err)
	}
	if _, err := os.Stat(epPath); err != nil {
		t.Fatalf("Episode.strm was wrongly wiped when maxDepth skipped subdir: %v", err)
	}
	got, _ = svc.GetMount(ctx, m.ID)
	if !strings.Contains(got.LastError, "max depth") {
		t.Fatalf("expected max depth recorded in LastError, got %q", got.LastError)
	}
	svc.maxDepth = MaxSyncDepth

	// Case C: maxEntries truncates traversal -> Episode.strm MUST NOT be deleted, LastError recorded
	svc.maxEntries = 1
	st4, err := svc.SyncMount(ctx, m.ID)
	if err != nil || st4.Removed != 0 {
		t.Fatalf("maxEntries sync: expected 0 removed, got %+v err=%v", st4, err)
	}
	if _, err := os.Stat(epPath); err != nil {
		t.Fatalf("Episode.strm was wrongly wiped when maxEntries truncated sync: %v", err)
	}
	got, _ = svc.GetMount(ctx, m.ID)
	if !strings.Contains(got.LastError, "entry limit") {
		t.Fatalf("expected entry limit recorded in LastError, got %q", got.LastError)
	}
	svc.maxEntries = MaxSyncEntries
}

func TestURLValidation_EmbeddedCreds_WebDAVCrossOrigin_And_NoDoubleUnescape(t *testing.T) {
	// 1. Embedded credentials rejected in validateHTTPURL (BaseURL and StreamURLPrefix)
	if err := validateHTTPURL("http://user:pass@127.0.0.1:8080/dav", true); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for embedded credentials in BaseURL, got %v", err)
	}
	st := openTestStore(t)
	svc := NewService(st)
	ctx := context.Background()
	if _, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "CredPrefix",
		Provider:        ProviderWebDAV,
		BaseURL:         "http://127.0.0.1:8080/dav",
		StreamURLPrefix: "https://user:pass@cdn.example.com",
		LocalStrmDir:    filepath.Join(t.TempDir(), "strm"),
		AllowPrivateLAN: true,
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for embedded credentials in StreamURLPrefix, got %v", err)
	}

	// 2. buildStreamURL validation: control chars, pipe, bad schemes, embedded creds, WebDAV cross-origin, blocked IPs
	davMount := MountConfig{
		Provider:        ProviderWebDAV,
		BaseURL:         "http://127.0.0.1:8080/dav",
		AllowPrivateLAN: true,
	}
	badURLs := []string{
		"http://127.0.0.1:8080/dav/a.mkv\r\nX-Injected: 1",
		"http://127.0.0.1:8080/dav/a.mkv\nhttp://evil.com/b.mkv",
		"http://127.0.0.1:8080/dav/a\x00.mkv",
		"http://127.0.0.1:8080/dav/a.mkv|Header=Evil",
		"file:///etc/passwd",
		"http://user:pass@127.0.0.1:8080/dav/a.mkv",
		"http://evil.example.com/dav/a.mkv", // cross-origin for WebDAV
		"http:///nohost.mkv",
	}
	for _, raw := range badURLs {
		if _, err := buildStreamURL(davMount, RemoteEntry{Path: "/a.mkv", RawURL: raw}); err == nil {
			t.Fatalf("expected buildStreamURL to reject %q", raw)
		}
	}
	// Blocked metadata IP even on Alist
	alistMount := MountConfig{Provider: ProviderAlist, BaseURL: "http://127.0.0.1:5244", AllowPrivateLAN: true}
	if _, err := buildStreamURL(alistMount, RemoteEntry{Path: "/a.mkv", RawURL: "http://169.254.169.254/latest"}); err == nil {
		t.Fatalf("expected metadata IP rejected in buildStreamURL")
	}

	// 3. WebDAV parseWebDAVMultistatus: cross-origin href skipped AND no double PathUnescape (%2520 -> %20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Movies/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>http://evil.example.com/dav/Movies/Hijack.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>10</D:getcontentlength></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/Movies/100%2520Pure%20Film.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>20</D:getcontentlength></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
	}))
	defer srv.Close()

	cl := NewClient(true)
	entries, err := cl.ListDir(ctx, MountConfig{
		Provider:        ProviderWebDAV,
		BaseURL:         srv.URL + "/dav",
		AllowPrivateLAN: true,
	}, "/Movies")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry (cross-origin skipped), got %d: %+v", len(entries), entries)
	}
	if entries[0].Name != "100%20Pure Film.mkv" || entries[0].Path != "/Movies/100%20Pure Film.mkv" {
		t.Fatalf("double PathUnescape detected: got name=%q path=%q", entries[0].Name, entries[0].Path)
	}
}

func TestTruncateErrorBodiesAndPerMountSyncLock(t *testing.T) {
	longBody := strings.Repeat("E", 2048)

	// 1. Truncate remote HTTP error bodies to 512 bytes (+ "...")
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			http.Error(w, longBody, http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/api-long/api/fs/list" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":500,"message":%q}`, longBody)
			return
		}
		http.Error(w, longBody, http.StatusBadGateway)
	}))
	defer errSrv.Close()

	cl := NewClient(true)
	ctx := context.Background()

	_, err := cl.ListDir(ctx, MountConfig{Provider: ProviderWebDAV, BaseURL: errSrv.URL + "/dav", AllowPrivateLAN: true}, "/")
	if err == nil || len(err.Error()) > maxErrorBodyBytes+80 || !strings.HasSuffix(err.Error(), "...") {
		t.Fatalf("expected truncated webdav error, got len=%d err=%v", len(err.Error()), err)
	}
	_, err = cl.ListDir(ctx, MountConfig{Provider: ProviderAlist, BaseURL: errSrv.URL, AllowPrivateLAN: true}, "/")
	if err == nil || len(err.Error()) > maxErrorBodyBytes+80 || !strings.HasSuffix(err.Error(), "...") {
		t.Fatalf("expected truncated alist HTTP error, got len=%d err=%v", len(err.Error()), err)
	}
	_, err = cl.ListDir(ctx, MountConfig{Provider: ProviderAlist, BaseURL: errSrv.URL + "/api-long", AllowPrivateLAN: true}, "/")
	if err == nil || len(err.Error()) > maxErrorBodyBytes+80 || !strings.HasSuffix(err.Error(), "...") {
		t.Fatalf("expected truncated alist API error, got len=%d err=%v", len(err.Error()), err)
	}

	// 2. Per-mount sync lock prevents concurrent syncs on the same mount
	started := make(chan struct{})
	release := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"code":200,"message":"ok","data":{"total":0,"content":[]}}`)
	}))
	defer slowSrv.Close()

	st := openTestStore(t)
	svc := NewService(st)
	m, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "Lock Test",
		Provider:        ProviderAlist,
		BaseURL:         slowSrv.URL,
		RemotePath:      "/",
		LocalStrmDir:    filepath.Join(t.TempDir(), "lock-strm"),
		AllowPrivateLAN: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	firstDone := make(chan error, 1)
	go func() {
		_, syncErr := svc.SyncMount(ctx, m.ID)
		firstDone <- syncErr
	}()

	<-started

	// Concurrent sync for same mount must fail with ErrSyncInProgress
	if _, err := svc.SyncMount(ctx, m.ID); !errors.Is(err, ErrSyncInProgress) {
		close(release)
		t.Fatalf("expected ErrSyncInProgress for concurrent sync, got %v", err)
	}

	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first sync failed: %v", err)
	}

	// Subsequent sync after completion succeeds
	if _, err := svc.SyncMount(ctx, m.ID); err != nil {
		t.Fatalf("subsequent sync after lock release failed: %v", err)
	}
}




func TestValidateAndNormalizeMount_StreamURLPrefixPrivateLANPolicy(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	syncer := NewService(st)
	strmDir := filepath.Join(t.TempDir(), "strm")

	for _, privatePrefix := range []string{"http://10.0.0.10:5244/d", "http://192.168.1.50:5244/d"} {
		t.Run("reject_private_lan_when_disallowed_"+privatePrefix, func(t *testing.T) {
			cfg := MountConfig{
				Name:            "PrivatePrefixDenied",
				Provider:        ProviderWebDAV,
				BaseURL:         "https://example.com/dav",
				RemotePath:      "/Movies",
				LocalStrmDir:    strmDir,
				StreamURLPrefix: privatePrefix,
				AllowPrivateLAN: false,
			}
			if _, err := syncer.UpsertMount(ctx, cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig for private StreamURLPrefix %q with AllowPrivateLAN=false, got %v", privatePrefix, err)
			}
		})

		t.Run("accept_private_lan_when_allowed_"+privatePrefix, func(t *testing.T) {
			cfg := MountConfig{
				Name:            "PrivatePrefixAllowed-" + privatePrefix,
				Provider:        ProviderWebDAV,
				BaseURL:         "https://example.com/dav",
				RemotePath:      "/Movies",
				LocalStrmDir:    strmDir,
				StreamURLPrefix: privatePrefix,
				AllowPrivateLAN: true,
			}
			created, err := syncer.UpsertMount(ctx, cfg)
			if err != nil {
				t.Fatalf("expected UpsertMount (create) to accept private StreamURLPrefix %q with AllowPrivateLAN=true, got %v", privatePrefix, err)
			}
			if created.StreamURLPrefix != privatePrefix {
				t.Fatalf("StreamURLPrefix = %q, want %q", created.StreamURLPrefix, privatePrefix)
			}

			// Updating AllowPrivateLAN back to false with the private prefix must also be rejected.
			created.AllowPrivateLAN = false
			if _, err := syncer.UpsertMount(ctx, created); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected UpsertMount (update) to reject private StreamURLPrefix %q when AllowPrivateLAN=false, got %v", privatePrefix, err)
			}
		})
	}
}
