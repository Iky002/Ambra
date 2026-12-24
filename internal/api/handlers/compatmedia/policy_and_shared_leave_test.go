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

	// 2. Another user occupying a slot must NOT block viewer when global limit is 0 and viewer limit is 1.
	releaseOther, ok := tcMgr.TryAcquireStreamSlotForUser("other-user-session", "another-user-id", 0, 1)
	if !ok {
		t.Fatal("failed to occupy other user stream slot")
	}
	defer releaseOther()

	reqOther := withViewer(httptest.NewRequest(http.MethodGet, "/Videos/"+movID+"/hls/main/0.ts?VideoCodec=copy&AudioCodec=copy&PlaySessionId=ps-isolated&DeviceId=dev-isolated", nil))
	recOther := httptest.NewRecorder()
	router.ServeHTTP(recOther, reqOther)
	if recOther.Code == http.StatusTooManyRequests {
		t.Fatalf("expected another user's slot not to 429 viewer, got 429 body=%s", recOther.Body.String())
	}
	tcMgr.StopSessionsScoped(viewer.ID, "", "dev-isolated", false)

	// 3. Viewer's own occupied slot enforces viewer's SimultaneousStreamLimit=1 (returns 429).
	releaseViewer, ok := tcMgr.TryAcquireStreamSlotForUser("viewer-session-1", viewer.ID, 0, 1)
	if !ok {
		t.Fatal("failed to occupy viewer stream slot")
	}
	defer releaseViewer()

	req2 := withViewer(httptest.NewRequest(http.MethodGet, "/Videos/"+movID+"/hls/main/0.ts?VideoCodec=copy&AudioCodec=copy&PlaySessionId=ps2", nil))
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when viewer's own SimultaneousStreamLimit=1 is occupied, got %d body=%s", rec2.Code, rec2.Body.String())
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

func TestCompatDynamicHLSVideoCodecNonePolicy(t *testing.T) {
	if got := sanitizeCompatVideoCodec("none"); got != "none" {
		t.Fatalf("sanitizeCompatVideoCodec(\"none\") = %q, want \"none\"", got)
	}
	if got := sanitizeCompatVideoCodec(" NONE "); got != "none" {
		t.Fatalf("sanitizeCompatVideoCodec(\" NONE \") = %q, want \"none\"", got)
	}

	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "hls_vcodec_none.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(filepath.Join(tmp, "data"))

	libDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(libDir, "Concert.mkv")
	if err := os.WriteFile(mediaFile, []byte("dummy-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	movID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: movID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Concert", Path: mediaFile,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertMediaSourceAndStreams(ctx, movID, sqlite.MediaSourceRecord{
		ID: movID, ItemID: movID, Name: "Concert", Path: mediaFile, Protocol: "File", Container: "mkv",
	}); err != nil {
		t.Fatal(err)
	}

	audioOnlyPol := sqlite.DefaultUserPolicy(false)
	audioOnlyPol.EnableMediaPlayback = true
	audioOnlyPol.EnablePlaybackRemuxing = false
	audioOnlyPol.EnableVideoPlaybackTranscoding = false
	audioOnlyPol.EnableAudioPlaybackTranscoding = true
	audioUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "audio-transcode-only",
		Policy: audioOnlyPol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, audioUser); err != nil {
		t.Fatal(err)
	}

	videoOnlyPol := sqlite.DefaultUserPolicy(false)
	videoOnlyPol.EnableMediaPlayback = true
	videoOnlyPol.EnablePlaybackRemuxing = true
	videoOnlyPol.EnableVideoPlaybackTranscoding = true
	videoOnlyPol.EnableAudioPlaybackTranscoding = false
	videoUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "video-transcode-only",
		Policy: videoOnlyPol,
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, videoUser); err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, nil, nil, st, cfg)
	h.SetUserRepo(userRepo)
	defer h.Close()
	tcMgr := transcode.NewManager(cfg)
	defer tcMgr.Close()
	h.SetTranscodeManager(tcMgr)
	router := h.BuildRouter(AuthFuncs{})

	withUser := func(u *sqlite.UserRecord, req *http.Request) *http.Request {
		return req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
	}

	// 1. User with audio transcoding enabled & video transcoding disabled succeeds with VideoCodec=none.
	req := withUser(audioUser, httptest.NewRequest(http.MethodHead, "/Videos/"+movID+"/hls/main/0.ts?VideoCodec=none&AudioCodec=aac", nil))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for VideoCodec=none when EnableAudioPlaybackTranscoding=true, EnableVideoPlaybackTranscoding=false, got %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/mp2t" {
		t.Fatalf("expected audio/mp2t Content-Type for VideoCodec=none, got %q", ct)
	}

	// 2. Same user requesting VideoCodec=h264 is still denied (403 video transcoding disabled).
	reqV := withUser(audioUser, httptest.NewRequest(http.MethodHead, "/Videos/"+movID+"/hls/main/0.ts?VideoCodec=h264&AudioCodec=aac", nil))
	recV := httptest.NewRecorder()
	router.ServeHTTP(recV, reqV)
	if recV.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for VideoCodec=h264 when EnableVideoPlaybackTranscoding=false, got %d body=%s", recV.Code, recV.Body.String())
	}

	// 3. User with audio transcoding disabled & video transcoding enabled is denied with VideoCodec=none.
	reqDeny := withUser(videoUser, httptest.NewRequest(http.MethodHead, "/Videos/"+movID+"/hls/main/0.ts?VideoCodec=none&AudioCodec=aac", nil))
	recDeny := httptest.NewRecorder()
	router.ServeHTTP(recDeny, reqDeny)
	if recDeny.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for VideoCodec=none when EnableAudioPlaybackTranscoding=false, got %d body=%s", recDeny.Code, recDeny.Body.String())
	}
}

