package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type mockEscapedSubProvider struct {
	lastDownloadedID string
}

func (m *mockEscapedSubProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       "mock.sub.rawpath",
		Name:     "Mock Escaped Sub",
		Version:  "1.0.0",
		Kinds:    []plugins.Kind{plugins.KindSubtitle},
		Enabled:  true,
		Priority: 1,
	}
}
func (m *mockEscapedSubProvider) Configure(map[string]any) error { return nil }
func (m *mockEscapedSubProvider) SearchSubtitles(context.Context, plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	return nil, nil
}
func (m *mockEscapedSubProvider) DownloadSubtitle(_ context.Context, subID string) (*plugins.SubtitleDownloadResult, error) {
	m.lastDownloadedID = subID
	return &plugins.SubtitleDownloadResult{
		Language: "eng",
		Format:   "srt",
		Content:  []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"),
	}, nil
}

func TestServerEmbySubtitleEscapedSlashDispatchAndPlaylistVisibility(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cfg, err := config.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	userRepo := sqlite.NewUserRepo(srv.Store)
	libRepo := sqlite.NewLibraryRepo(srv.Store)

	// 1. Verify /emby/items/{Id}/remotesearch/subtitles/{SubtitleId} with %2F and static segment word ("download")
	// routes cleanly through EmbyPrefixAndCase + dispatchMuxAndCompat into compatmedia chi router without 404ing.
	mediaDir := t.TempDir()
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{mediaDir})
	if err != nil {
		t.Fatal(err)
	}
	moviePath := filepath.Join(mediaDir, "Sample.mp4")
	if err := os.WriteFile(moviePath, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	movieID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:        movieID,
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Sample",
		Container: "mp4",
		Path:      moviePath,
	}); err != nil {
		t.Fatal(err)
	}

	subProv := &mockEscapedSubProvider{}
	srv.Registry.Register(subProv)
	defer srv.Registry.Unregister(subProv.Manifest().ID)

	apiKey, err := srv.Auth.CreateAPIKey(ctx, "sub-test")
	if err != nil {
		t.Fatal(err)
	}
	reqSub := httptest.NewRequest(http.MethodPost,
		"/emby/items/"+movieID+"/remotesearch/subtitles/mock.sub.rawpath:folder%2Fdownload", nil)
	reqSub.Header.Set("X-Emby-Token", apiKey.Token)
	recSub := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recSub, reqSub)
	if recSub.Code != http.StatusOK && recSub.Code != http.StatusNoContent {
		t.Fatalf("expected 200/204 for %%2F SubtitleId under /emby, got %d (%s)", recSub.Code, recSub.Body.String())
	}
	if subProv.lastDownloadedID != "folder/download" && subProv.lastDownloadedID != "mock.sub.rawpath:folder/download" {
		t.Fatalf("expected preserved lowercase dynamic SubtitleId after unescape, got %q", subProv.lastDownloadedID)
	}

	// 2. Verify M-07 Playlist visibility in buildSessionItemAccessChecker and buildWSLibraryChangeFilter.
	owner, err := srv.Auth.CreateUser(ctx, "pl_owner", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := srv.Auth.CreateUser(ctx, "pl_outsider", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := srv.Auth.CreateUser(ctx, "pl_admin", "pass1234", true)
	if err != nil {
		t.Fatal(err)
	}

	privPl, err := libRepo.CreatePlaylist(ctx, "Secret Mix", "Audio", owner.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	pubPl, err := libRepo.CreatePlaylist(ctx, "Public Mix", "Audio", owner.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(pubPl.ID), `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}
	unownedPrivPl, err := libRepo.CreatePlaylist(ctx, "Unowned Mix", "Audio", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	checker := buildSessionItemAccessChecker(libRepo, userRepo)
	if !checker(ctx, owner, privPl.ID) {
		t.Fatal("playlist owner must be allowed to access own private playlist")
	}
	if checker(ctx, outsider, privPl.ID) {
		t.Fatal("outsider must be denied access to another user's private playlist")
	}
	if checker(ctx, outsider, unownedPrivPl.ID) {
		t.Fatal("outsider must be denied access to unowned non-public playlist")
	}
	if !checker(ctx, outsider, pubPl.ID) {
		t.Fatal("outsider must be allowed to access public playlist")
	}
	if !checker(ctx, admin, privPl.ID) {
		t.Fatal("admin must be allowed to access private playlist")
	}

	wsFilter := buildWSLibraryChangeFilter(userRepo, libRepo)
	if _, ok := wsFilter(ctx, outsider.ID, map[string]any{
		"LibraryId":  "playlists",
		"ItemsAdded": []string{privPl.ID},
	}); ok {
		t.Fatal("WS filter must drop private playlist ItemsAdded for non-owner")
	}
	if _, ok := wsFilter(ctx, outsider.ID, map[string]any{
		"ItemId": privPl.ID,
	}); ok {
		t.Fatal("WS filter must drop singular ItemId for private playlist to non-owner")
	}
	if out, ok := wsFilter(ctx, owner.ID, map[string]any{
		"LibraryId":  "playlists",
		"ItemsAdded": []string{privPl.ID},
	}); !ok || len(out.(map[string]any)["ItemsAdded"].([]string)) != 1 {
		t.Fatalf("WS filter must deliver own private playlist to owner, got %#v ok=%v", out, ok)
	}
	if out, ok := wsFilter(ctx, outsider.ID, map[string]any{
		"LibraryId":    "playlists",
		"ItemsUpdated": []string{privPl.ID, pubPl.ID},
	}); !ok {
		t.Fatal("WS filter should deliver filtered list containing public playlist")
	} else {
		kept := out.(map[string]any)["ItemsUpdated"].([]string)
		if len(kept) != 1 || kept[0] != pubPl.ID {
			t.Fatalf("expected only public playlist ID kept, got %#v", kept)
		}
	}
	if out, ok := wsFilter(ctx, outsider.ID, map[string]any{
		"LibraryId":    "playlists",
		"ItemsRemoved": []string{privPl.ID},
	}); !ok || len(out.(map[string]any)["ItemsRemoved"].([]string)) != 0 {
		t.Fatalf("expected playlists ItemsRemoved IDs redacted for non-admin, got %#v ok=%v", out, ok)
	}
}
