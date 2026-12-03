package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type stubAutoSubtitleProvider struct {
	enabled bool
	hits    []plugins.RemoteSubtitleInfo
	content []byte
}

func (s *stubAutoSubtitleProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "ext.test.autosub",
		Name:     "Test AutoSub",
		Version:  "1.0.0",
		Enabled:  s.enabled,
		Priority: 10,
		Kinds:    []plugins.Kind{plugins.KindSubtitle},
	}
}

func (s *stubAutoSubtitleProvider) Configure(map[string]any) error { return nil }

func (s *stubAutoSubtitleProvider) SearchSubtitles(context.Context, plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	return s.hits, nil
}

func (s *stubAutoSubtitleProvider) DownloadSubtitle(context.Context, string) (*plugins.SubtitleDownloadResult, error) {
	return &plugins.SubtitleDownloadResult{
		Language: "zh-CN",
		Format:   "srt",
		Content:  s.content,
	}, nil
}

func TestBuiltinScrapersDisabledByDefaultAndScheduledTasks(t *testing.T) {
	t.Setenv("AMBRA_ADMIN_PASS", "admin12345")
	cfg := config.Default(t.TempDir())
	srv, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Login as admin
	loginBody := []byte(`{"Username":"admin","Pw":"admin12345"}`)
	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var authRes struct {
		AccessToken string `json:"AccessToken"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &authRes); err != nil {
		t.Fatal(err)
	}

	// 1. Verify douban, bangumi, fanart are registered as built-in plugins and DISABLED by default.
	plugReq := httptest.NewRequest(http.MethodGet, "/emby/Plugins", nil)
	plugReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	plugRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(plugRec, plugReq)
	if plugRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Plugins failed: %d", plugRec.Code)
	}
	var pluginList []struct {
		Id      string `json:"Id"`
		BuiltIn bool   `json:"BuiltIn"`
		Enabled bool   `json:"Enabled"`
	}
	if err := json.Unmarshal(plugRec.Body.Bytes(), &pluginList); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]struct{ builtIn, enabled bool })
	for _, p := range pluginList {
		byID[p.Id] = struct{ builtIn, enabled bool }{p.BuiltIn, p.Enabled}
	}
	for _, wantID := range []string{"ambra.builtin.douban", "ambra.builtin.bangumi", "ambra.builtin.fanart"} {
		info, ok := byID[wantID]
		if !ok {
			t.Fatalf("expected built-in plugin %s in /emby/Plugins", wantID)
		}
		if !info.builtIn || info.enabled {
			t.Fatalf("plugin %s expected BuiltIn=true Enabled=false, got %+v", wantID, info)
		}
	}

	// 2. Verify AutoBackup & AutoDownloadSubtitles are registered in /emby/ScheduledTasks.
	taskReq := httptest.NewRequest(http.MethodGet, "/emby/ScheduledTasks", nil)
	taskReq.Header.Set("X-Emby-Token", authRes.AccessToken)
	taskRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(taskRec, taskReq)
	if taskRec.Code != http.StatusOK {
		t.Fatalf("GET /emby/ScheduledTasks failed: %d", taskRec.Code)
	}
	var taskList []struct {
		Id  string `json:"Id"`
		Key string `json:"Key"`
	}
	if err := json.Unmarshal(taskRec.Body.Bytes(), &taskList); err != nil {
		t.Fatal(err)
	}
	foundTasks := map[string]bool{}
	for _, tk := range taskList {
		foundTasks[tk.Key] = true
	}
	if !foundTasks["AutoBackup"] || !foundTasks["AutoDownloadSubtitles"] {
		t.Fatalf("expected AutoBackup and AutoDownloadSubtitles tasks, got %+v", foundTasks)
	}

	// 3. Exercise AutoBackup directly via opsHandler.CreateAutoBackup.
	if _, err := srv.opsHandler.CreateAutoBackup(context.Background(), 2); err != nil {
		t.Fatalf("CreateAutoBackup failed: %v", err)
	}

	// 4. Exercise runAutoDownloadSubtitles end-to-end with a seeded movie & stub subtitle provider.
	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(srv.Store)
	userRepo := sqlite.NewUserRepo(srv.Store)
	libRec, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	libID := libRec.ID
	movieID := guid.New()
	year := 2024
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:             movieID,
		LibraryID:      libID,
		Type:           "Movie",
		MediaType:      "Video",
		Name:           "Test AutoSub Movie",
		ProductionYear: &year,
		Path:           filepath.Join(t.TempDir(), "movie.mkv"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "encoding_subtitle_options", `{"DownloadMovieSubtitles":true,"DownloadEpisodeSubtitles":false,"DownloadLanguages":["zh-CN"],"RequireHashMatch":false}`); err != nil {
		t.Fatal(err)
	}
	srv.Registry.Register(&stubAutoSubtitleProvider{
		enabled: true,
		hits: []plugins.RemoteSubtitleInfo{
			{ID: "sub-1", Name: "movie.zh-CN.srt", Language: "zh-CN", Format: "srt", IsHashMatch: true},
		},
		content: []byte("1\n00:00:01,000 --> 00:00:03,000\n你好世界\n"),
	})

	var lastProg float64
	if err := runAutoDownloadSubtitles(ctx, srv.Store, libRepo, userRepo, srv.Registry, cfg, func(p float64) { lastProg = p }); err != nil {
		t.Fatalf("runAutoDownloadSubtitles failed: %v", err)
	}
	if lastProg != 100 {
		t.Fatalf("expected final progress 100, got %v", lastProg)
	}
	sources, err := libRepo.GetMediaSourcesByItemID(ctx, movieID)
	if err != nil || len(sources) == 0 || len(sources[0].Streams) == 0 {
		t.Fatalf("expected auto-downloaded subtitle stream registered, got sources=%+v err=%v", sources, err)
	}
	if sources[0].Streams[0].StreamType != "Subtitle" || !sources[0].Streams[0].IsExternal {
		t.Fatalf("unexpected stream registered: %+v", sources[0].Streams[0])
	}

	// Second run skips already-downloaded language cleanly.
	if err := runAutoDownloadSubtitles(ctx, srv.Store, libRepo, userRepo, srv.Registry, cfg, nil); err != nil {
		t.Fatalf("second runAutoDownloadSubtitles failed: %v", err)
	}
}
