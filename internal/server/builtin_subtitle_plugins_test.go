package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/subtitles"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestBuiltinSubtitleProvidersEndToEndWiringAndPersistence(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfg, err := config.Load(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.EnableDLNA = false

	srv, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	if _, err := srv.Auth.CreateUser(ctx, "admin", "admin-pass-123", true); err != nil {
		t.Fatal(err)
	}
	authRes, err := srv.Auth.AuthenticateByName(ctx, "admin", "admin-pass-123", "", auth.ClientInfo{DeviceID: "sub-test"})
	if err != nil {
		t.Fatal(err)
	}
	token := authRes.AccessToken

	doJSON := func(targetSrv *Server, method, path, body string, wantCode int) *httptest.ResponseRecorder {
		t.Helper()
		var rBody *strings.Reader
		if body != "" {
			rBody = strings.NewReader(body)
		} else {
			rBody = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, rBody)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Emby-Token", token)
		w := httptest.NewRecorder()
		targetSrv.Handler.ServeHTTP(w, req)
		if w.Code != wantCode {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, wantCode, w.Body.String())
		}
		return w
	}

	// 1. Verify GET /emby/Plugins lists all 4 built-in subtitle providers, all disabled by default
	wList := doJSON(srv, http.MethodGet, "/emby/Plugins", "", http.StatusOK)
	var manifests []plugins.Manifest
	if err := json.Unmarshal(wList.Body.Bytes(), &manifests); err != nil {
		t.Fatalf("unmarshal /emby/Plugins: %v", err)
	}
	wantProviders := map[string]bool{
		"ambra.builtin.opensubtitles": false,
		"ambra.builtin.assrt":         false,
		"ambra.builtin.zimuku":        false,
		"ambra.builtin.subhd":         false,
	}
	for _, mf := range manifests {
		if _, exists := wantProviders[mf.ID]; exists {
			if mf.Enabled {
				t.Fatalf("expected %s disabled by default", mf.ID)
			}
			if !mf.BuiltIn || len(mf.Kinds) != 1 || mf.Kinds[0] != plugins.KindSubtitle {
				t.Fatalf("unexpected manifest metadata for %s: %+v", mf.ID, mf)
			}
			wantProviders[mf.ID] = true
		}
	}
	for id, seen := range wantProviders {
		if !seen {
			t.Fatalf("missing built-in subtitle provider %s in /emby/Plugins", id)
		}
	}
	if got := srv.Registry.SubtitleProviders(); len(got) != 0 {
		t.Fatalf("expected 0 enabled SubtitleProviders initially, got %d", len(got))
	}

	// 2. Stand up mock Assrt server returning a .zip with GB18030 Chinese .ass subtitle
	var mockURL string
	mockAssrt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sub/search":
			if r.Header.Get("Authorization") != "Bearer super-secret-assrt-token" {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 0,
				"sub": map[string]any{
					"subs": []map[string]any{
						{
							"id":          5566,
							"native_name": "流浪地球2.S01E02.简英双语特效.ass",
							"subtype":     "ASS",
							"vote_score":  96,
							"down_count":  1024,
							"lang":        map[string]any{"desc": "简英双语"},
						},
					},
				},
			})
		case "/v1/sub/detail":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 0,
				"sub": map[string]any{
					"subs": []map[string]any{
						{
							"id":       5566,
							"filename": "WanderingEarth2.zip",
							"url":      mockURL + "/dl/WanderingEarth2.zip",
							"lang":     map[string]any{"desc": "简英双语"},
						},
					},
				},
			})
		case "/dl/WanderingEarth2.zip":
			gbAss, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("[Script Info]\nScriptType: v4.00+\n\n[Events]\nDialogue: 0,0:00:01.00,0:00:04.00,Default,,0,0,0,,危难当前，唯有责任！\n"))
			var zbuf bytes.Buffer
			zw := zip.NewWriter(&zbuf)
			fw, _ := zw.Create("WanderingEarth2.S01E02.chs&eng.ass")
			_, _ = fw.Write(gbAss)
			_ = zw.Close()
			_, _ = w.Write(zbuf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockAssrt.Close()
	mockURL = mockAssrt.URL

	// Inject test HTTP client before configuring loopback base_url
	rawPlugin, ok := srv.Registry.Get("ambra.builtin.assrt")
	if !ok {
		t.Fatal("ambra.builtin.assrt not found in registry")
	}
	assrtProv := rawPlugin.(*subtitles.AssrtProvider)
	assrtProv.SetHTTPClient(mockAssrt.Client())

	// 3. Enable & configure via POST /emby/Plugins/{Id}/Configuration and verify secret masking
	cfgPayload, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"priority": 12,
		"base_url": mockAssrt.URL + "/v1",
		"token":    "super-secret-assrt-token",
	})
	wPostCfg := doJSON(srv, http.MethodPost, "/emby/Plugins/ambra.builtin.assrt/Configuration", string(cfgPayload), http.StatusOK)
	if strings.Contains(wPostCfg.Body.String(), "super-secret-assrt-token") {
		t.Fatalf("POST Configuration leaked plaintext token: %s", wPostCfg.Body.String())
	}

	wGetCfg := doJSON(srv, http.MethodGet, "/emby/Plugins/ambra.builtin.assrt/Configuration", "", http.StatusOK)
	var gotCfg map[string]any
	if err := json.Unmarshal(wGetCfg.Body.Bytes(), &gotCfg); err != nil {
		t.Fatal(err)
	}
	if gotCfg["token"] != "********" || gotCfg["enabled"] != true {
		t.Fatalf("expected masked token and enabled=true, got %+v", gotCfg)
	}

	// 4. Seed library + media item and run end-to-end RemoteSearch & Download
	mediaDir := filepath.Join(tmpDir, "media")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(mediaDir, "WanderingEarth2.S01E02.mkv")
	if err := os.WriteFile(videoPath, bytes.Repeat([]byte{0x42}, 160*1024), 0o644); err != nil {
		t.Fatal(err)
	}

	libRepo := sqlite.NewLibraryRepo(srv.Store)
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	seasonNum, epNum := 1, 2
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:                itemID,
		LibraryID:         lib.ID,
		ParentID:          lib.ID,
		Type:              "Episode",
		MediaType:         "Video",
		Name:              "流浪地球2",
		Path:              videoPath,
		ParentIndexNumber: &seasonNum,
		IndexNumber:       &epNum,
	}); err != nil {
		t.Fatal(err)
	}
	if err := libRepo.ReplaceMediaSourcesAndStreams(ctx, itemID, []sqlite.MediaSourceRecord{
		{ID: itemID, ItemID: itemID, Path: videoPath, Container: "mkv"},
	}); err != nil {
		t.Fatal(err)
	}

	// Search remote subtitles via Emby-compatible endpoint
	wSearch := doJSON(srv, http.MethodGet, "/emby/Items/"+itemID+"/RemoteSearch/Subtitles/zh-CN", "", http.StatusOK)
	var hits []plugins.RemoteSubtitleInfo
	if err := json.Unmarshal(wSearch.Body.Bytes(), &hits); err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !strings.HasPrefix(hits[0].ID, "ambra.builtin.assrt:") || hits[0].Format != "ass" {
		t.Fatalf("unexpected remote search hits: %+v", hits)
	}

	// Download remote subtitle via Emby-compatible endpoint -> writes UTF-8 sidecar & registers subtitle stream
	doJSON(srv, http.MethodPost, "/emby/Items/"+itemID+"/RemoteSearch/Subtitles/"+hits[0].ID, "", http.StatusNoContent)

	sidecarPath := filepath.Join(mediaDir, "WanderingEarth2.S01E02.zh-cn.ass")
	savedBytes, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatalf("expected UTF-8 subtitle sidecar at %s: %v", sidecarPath, err)
	}
	if !strings.Contains(string(savedBytes), "危难当前，唯有责任！") {
		t.Fatalf("expected GB18030 converted to UTF-8 in saved subtitle, got %q", string(savedBytes))
	}

	sources, err := libRepo.GetMediaSourcesByItemID(ctx, itemID)
	if err != nil || len(sources) == 0 {
		t.Fatalf("GetMediaSourcesByItemID failed: %v", err)
	}
	foundSubStream := false
	for _, st := range sources[0].Streams {
		if st.StreamType == "Subtitle" && st.Codec == "ass" {
			foundSubStream = true
			break
		}
	}
	if !foundSubStream {
		t.Fatalf("expected persisted Subtitle stream on item %s, got %+v", itemID, sources[0].Streams)
	}
}
