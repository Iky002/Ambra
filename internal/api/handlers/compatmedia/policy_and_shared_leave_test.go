package compatmedia

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestSharedLeaveBatchCapAndItemValidation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "shared_leave.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(tmp)
	h := New(repo, nil, nil, nil, st, cfg)
	h.SetUserRepo(userRepo)
	defer h.Close()
	router := h.BuildRouter(AuthFuncs{})

	libA, err := repo.CreateLibrary(ctx, "LibA", "movies", []string{filepath.Join(tmp, "a")})
	if err != nil {
		t.Fatal(err)
	}
	libB, err := repo.CreateLibrary(ctx, "LibB", "movies", []string{filepath.Join(tmp, "b")})
	if err != nil {
		t.Fatal(err)
	}

	okItemID := guid.New()
	forbiddenItemID := guid.New()
	nonexistentID := guid.New()
	for _, item := range []*sqlite.ItemRecord{
		{ID: okItemID, LibraryID: libA.ID, ParentID: libA.ID, Type: "Movie", MediaType: "Video", Name: "Allowed"},
		{ID: forbiddenItemID, LibraryID: libB.ID, ParentID: libB.ID, Type: "Movie", MediaType: "Video", Name: "Secret"},
	} {
		if err := repo.UpsertItem(ctx, item); err != nil {
			t.Fatal(err)
		}
	}

	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableAllFolders = false
	pol.EnabledFolders = []string{libA.ID}
	alice := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "alice",
		Policy: pol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}

	withAlice := func(req *http.Request) *http.Request {
		return req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: alice}))
	}

	// 1. Over-limit batch (> 100 IDs) returns 400.
	tooMany := make([]string, maxSharedLeaveBatchSize+1)
	for i := range tooMany {
		tooMany[i] = guid.New()
	}
	rawTooMany, _ := json.Marshal(map[string]any{"ItemIds": tooMany})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, withAlice(httptest.NewRequest(http.MethodPost, "/Items/Shared/Leave", strings.NewReader(string(rawTooMany)))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >100 ItemIds, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Nonexistent and inaccessible items are skipped (no server_config rows written); accessible item succeeds.
	rawMixed, _ := json.Marshal(map[string]any{"ItemIds": []string{nonexistentID, forbiddenItemID, okItemID}})
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, withAlice(httptest.NewRequest(http.MethodPost, "/Items/Shared/Leave", strings.NewReader(string(rawMixed)))))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d body=%s", rec.Code, rec.Body.String())
	}

	var dummy map[string]any
	if ok, _ := h.getConfigJSON(ctx, "item_access:"+guid.Normalize(nonexistentID), &dummy); ok {
		t.Fatal("must not create item_access config for nonexistent item")
	}
	if ok, _ := h.getConfigJSON(ctx, "item_access:"+guid.Normalize(forbiddenItemID), &dummy); ok {
		t.Fatal("must not create item_access config for inaccessible item")
	}
	if ok, _ := h.getConfigJSON(ctx, "item_access:"+guid.Normalize(okItemID), &dummy); !ok {
		t.Fatal("expected item_access config updated for accessible item")
	}
}

func TestCompatDynamicHLSPerUserAudioTranscodeAndStreamLimits(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "hls_pol.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(filepath.Join(tmp, "data"))
	cfg.RemoteClientBitrateLimit = 0 // global unlimited
	cfg.SimultaneousStreamLimit = 0  // global unlimited

	libDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(libDir, "Test.mkv")
	if err := os.WriteFile(mediaFile, []byte("dummy-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	movID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: movID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Test", Path: mediaFile,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertMediaSourceAndStreams(ctx, movID, sqlite.MediaSourceRecord{
		ID: movID, ItemID: movID, Name: "Test", Path: mediaFile, Protocol: "File", Container: "mkv",
	}); err != nil {
		t.Fatal(err)
	}

	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableMediaPlayback = true
	pol.EnablePlaybackRemuxing = true
	pol.EnableVideoPlaybackTranscoding = true
	pol.EnableAudioPlaybackTranscoding = false
	pol.SimultaneousStreamLimit = 1
	pol.RemoteClientBitrateLimit = 1_000_000
	viewer := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "viewer",
		Policy: pol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, nil, nil, st, cfg)
	h.SetUserRepo(userRepo)
	defer h.Close()
	tcMgr := transcode.NewManager(cfg)
	defer tcMgr.Close()
	h.SetTranscodeManager(tcMgr)
	router := h.BuildRouter(AuthFuncs{})

	withViewer := func(req *http.Request) *http.Request {
		return req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: viewer}))
	}

	// 1. Explicit non-copy AudioCodec on video HLS segment denied with 403 when EnableAudioPlaybackTranscoding=false.
	req := withViewer(httptest.NewRequest(http.MethodGet, "/Videos/"+movID+"/hls/main/0.ts?VideoCodec=copy&AudioCodec=aac", nil))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for AudioCodec=aac when EnableAudioPlaybackTranscoding=false, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Per-user SimultaneousStreamLimit=1 returns 429 when 1 slot is already occupied (even though global limit is 0).
	release, ok := tcMgr.TryAcquireStreamSlot(1, "other-session-key")
	if !ok {
		t.Fatal("failed to occupy stream slot")
	}
	defer release()

	req2 := withViewer(httptest.NewRequest(http.MethodGet, "/Videos/"+movID+"/hls/main/0.ts?VideoCodec=copy&AudioCodec=copy&PlaySessionId=ps2", nil))
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when per-user SimultaneousStreamLimit=1 is occupied, got %d body=%s", rec2.Code, rec2.Body.String())
	}
}

func TestCollectionProviderItemsBlocksLibraryRestrictedUser(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "boxset_lib.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(tmp)
	h := New(repo, nil, nil, nil, st, cfg)
	h.SetUserRepo(userRepo)
	defer h.Close()
	router := h.BuildRouter(AuthFuncs{})

	libA, err := repo.CreateLibrary(ctx, "LibA", "movies", []string{filepath.Join(tmp, "a")})
	if err != nil {
		t.Fatal(err)
	}
	libB, err := repo.CreateLibrary(ctx, "LibB", "movies", []string{filepath.Join(tmp, "b")})
	if err != nil {
		t.Fatal(err)
	}

	movB := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libB.ID, ParentID: libB.ID, Type: "Movie", MediaType: "Video", Name: "Movie In B",
	}
	if err := repo.UpsertItem(ctx, movB); err != nil {
		t.Fatal(err)
	}
	box, err := repo.CreateCollection(ctx, "Secret Trilogy", "", []string{movB.ID})
	if err != nil {
		t.Fatal(err)
	}

	// User restricted ONLY to libA (no parental rating / tag restriction!).
	pol := dto.UserPolicy{
		EnableAllFolders:   false,
		EnabledFolders:     []string{libA.ID},
		EnableLiveTvAccess: true,
	}
	user := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "lib-only-user",
		Policy: pol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/Collections/"+box.ID+"/ProviderItems", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: user}))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for library-restricted user on inaccessible BoxSet, got %d body=%s", rec.Code, rec.Body.String())
	}
}
