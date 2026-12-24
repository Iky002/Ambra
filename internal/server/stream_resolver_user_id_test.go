package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/ext"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestExternalStreamResolverReceivesVerifiedUserID(t *testing.T) {
	t.Setenv("AMBRA_ADMIN_PASS", "admin12345")
	tmp := t.TempDir()
	mediaDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	strmPath := filepath.Join(mediaDir, "CloudMovie.strm")
	if err := os.WriteFile(strmPath, []byte("https://93.184.216.34/fallback.mp4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/resolve" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		payloads = append(payloads, body)
		mu.Unlock()
		uid, _ := body["user_id"].(string)
		target := "https://93.184.216.34/direct.mp4"
		if uid != "" {
			target = "https://93.184.216.34/direct.mp4?u=" + uid
		}
		_ = json.NewEncoder(w).Encode(plugins.StreamResolveResult{
			URL:   target,
			Is302: true,
		})
	}))
	defer extSrv.Close()

	cfg := config.Default(tmp)
	cfg.FFprobePath = ""
	srv, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Register an external HTTP StreamResolver with priority 1 (< built-in STRM default 10).
	hp, err := ext.NewHTTPPlugin(ext.ExternalManifest{
		ID:        "ext.strm302.peruser",
		Name:      "Per-User STRM 302",
		Endpoint:  extSrv.URL,
		Priority:  1,
		TimeoutMs: 2000,
		Kinds:     []plugins.Kind{plugins.KindStream},
	})
	if err != nil {
		t.Fatalf("NewHTTPPlugin: %v", err)
	}
	srv.Registry.Register(hp)

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(srv.Store)
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	runtimeTicks := int64(36_000_000_000)
	item := &sqlite.ItemRecord{
		LibraryID:    lib.ID,
		Type:         "Movie",
		Name:         "CloudMovie",
		Path:         strmPath,
		IsStrm:       true,
		Container:    "mp4",
		RuntimeTicks: &runtimeTicks,
	}
	if err := libRepo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}

	// Login as admin to obtain a verified user session token and user ID.
	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader([]byte(`{"Username":"admin","Pw":"admin12345"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var authRes struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			Id string `json:"Id"`
		} `json:"User"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &authRes); err != nil {
		t.Fatal(err)
	}
	if authRes.User.Id == "" {
		t.Fatal("expected non-empty authenticated user ID")
	}

	// 1. Authenticated user stream request -> plugin receives verified user_id (ignoring spoofed query param) and redirects 302.
	streamReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item.ID+"/stream?static=true&userId=spoofed", nil)
	streamReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	streamRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(streamRec, streamReq)
	if streamRec.Code != http.StatusFound {
		t.Fatalf("expected 302 Found for STRM 302 redirect, got %d %s", streamRec.Code, streamRec.Body.String())
	}
	wantLoc := "https://93.184.216.34/direct.mp4?u=" + authRes.User.Id
	if gotLoc := streamRec.Header().Get("Location"); gotLoc != wantLoc {
		t.Fatalf("expected Location %q, got %q", wantLoc, gotLoc)
	}

	mu.Lock()
	if len(payloads) != 1 {
		t.Fatalf("expected 1 /resolve call, got %d", len(payloads))
	}
	gotPath, _ := payloads[0]["path"].(string)
	gotUID, _ := payloads[0]["user_id"].(string)
	mu.Unlock()
	if gotPath != strmPath || gotUID != authRes.User.Id {
		t.Fatalf("unexpected /resolve payload: path=%q user_id=%q (want path=%q user_id=%q)", gotPath, gotUID, strmPath, authRes.User.Id)
	}

	// 2. PlaybackInfo with authenticated user -> also passes verified user_id to /resolve (without outbound lazy ffprobe).
	pbReq := httptest.NewRequest(http.MethodPost, "/emby/Items/"+item.ID+"/PlaybackInfo", bytes.NewReader([]byte(`{}`)))
	pbReq.Header.Set("Content-Type", "application/json")
	pbReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	pbRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(pbRec, pbReq)
	if pbRec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo failed: %d %s", pbRec.Code, pbRec.Body.String())
	}
	mu.Lock()
	if len(payloads) != 2 {
		t.Fatalf("expected exactly 2 /resolve calls after PlaybackInfo, got %d", len(payloads))
	}
	lastUID, _ := payloads[1]["user_id"].(string)
	mu.Unlock()
	if lastUID != authRes.User.Id {
		t.Fatalf("expected PlaybackInfo /resolve user_id=%q, got %q", authRes.User.Id, lastUID)
	}

	// 3. API key stream request -> /resolve omits user_id even if client appends ?userId=spoofed.
	apiKey, err := srv.Auth.CreateAPIKey(ctx, "TestKey")
	if err != nil {
		t.Fatal(err)
	}
	keyReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item.ID+"/stream?static=true&api_key="+apiKey.Token+"&userId=spoofed", nil)
	keyRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(keyRec, keyReq)
	if keyRec.Code != http.StatusFound {
		t.Fatalf("expected 302 Found for API key STRM redirect, got %d %s", keyRec.Code, keyRec.Body.String())
	}
	if gotLoc := keyRec.Header().Get("Location"); gotLoc != "https://93.184.216.34/direct.mp4" {
		t.Fatalf("expected API key Location without user_id, got %q", gotLoc)
	}
	mu.Lock()
	apiPayload := payloads[len(payloads)-1]
	mu.Unlock()
	if _, exists := apiPayload["user_id"]; exists {
		t.Fatalf("expected user_id omitted for API key request, got %+v", apiPayload)
	}
}
