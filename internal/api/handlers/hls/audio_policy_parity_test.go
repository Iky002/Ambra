package hls

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestHLSEmptyAudioCodecBypassClosedAndDefaultRemuxPreserved(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_audio_policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("fake-mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := int64(600 * transcode.TicksPerSecond)
	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "Movie", Container: "mkv", Path: mediaFile, RuntimeTicks: &rt,
	}
	if err := repo.UpsertItem(ctx, movie); err != nil {
		t.Fatal(err)
	}
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, movie.ID, []sqlite.MediaSourceRecord{{
		ID: movie.ID, ItemID: movie.ID, Name: "Movie", Path: mediaFile, Container: "mkv", RuntimeTicks: rt,
	}})

	audioFile := filepath.Join(tmp, "song.flac")
	_ = os.WriteFile(audioFile, []byte("fake-flac"), 0o644)
	song := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, Type: "Audio", MediaType: "Audio",
		Name: "Song", Container: "flac", Path: audioFile, RuntimeTicks: &rt,
	}
	_ = repo.UpsertItem(ctx, song)
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, song.ID, []sqlite.MediaSourceRecord{{
		ID: song.ID, ItemID: song.ID, Name: "Song", Path: audioFile, Container: "flac", RuntimeTicks: rt,
	}})

	// Default non-admin user: EnablePlaybackRemuxing=true, EnableAudioPlaybackTranscoding=false
	remuxUser := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "remux-viewer",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	adminUser := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, remuxUser); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, adminUser); err != nil {
		t.Fatal(err)
	}

	h := New(repo, mgr, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doReq := func(u *sqlite.UserRecord, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u, Token: "tok"}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Omitted AudioCodec with VideoCodec=copy succeeds and forces AudioCodec="copy" (NOT silently normalized to "aac")!
	recMaster := doReq(remuxUser, "/Videos/"+movie.ID+"/master.m3u8?VideoCodec=copy&PlaySessionId=ps-empty-ac")
	if recMaster.Code != http.StatusOK {
		t.Fatalf("expected 200 for remux with omitted AudioCodec, got %d: %s", recMaster.Code, recMaster.Body.String())
	}
	recMain := doReq(remuxUser, "/Videos/"+movie.ID+"/main.m3u8?VideoCodec=copy&PlaySessionId=ps-empty-ac")
	if recMain.Code != http.StatusOK {
		t.Fatalf("expected 200 for main.m3u8 remux with omitted AudioCodec, got %d: %s", recMain.Code, recMain.Body.String())
	}
	scopedPS := remuxUser.ID + ":ps-empty-ac"
	tcInfo := mgr.ActiveTranscodingInfo("", scopedPS)
	if tcInfo == nil {
		t.Fatalf("expected active transcode session %q registered for remuxUser", scopedPS)
	}
	if tcInfo.AudioCodec != "copy" || !tcInfo.IsAudioDirect {
		t.Fatalf("empty AudioCodec bypass! expected AudioCodec=copy IsAudioDirect=true, got %+v", tcInfo)
	}

	// 2. Explicit AudioCodec=copy succeeds
	if rec := doReq(remuxUser, "/Videos/"+movie.ID+"/master.m3u8?VideoCodec=copy&AudioCodec=copy"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for explicit AudioCodec=copy, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Explicit non-copy AudioCodec (aac, opus, invalid) returns 403 Forbidden
	for _, ac := range []string{"aac", "opus", "mp3", "weirdcodec"} {
		if rec := doReq(remuxUser, "/Videos/"+movie.ID+"/master.m3u8?VideoCodec=copy&AudioCodec="+ac); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for explicit AudioCodec=%s when EnableAudioPlaybackTranscoding=false, got %d", ac, rec.Code)
		}
	}

	// 4. Audio item with omitted AudioCodec is still rejected with 403 Forbidden
	if rec := doReq(remuxUser, "/Videos/"+song.ID+"/master.m3u8?VideoCodec=copy"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Audio item when EnableAudioPlaybackTranscoding=false, got %d", rec.Code)
	}

	// 5. Admin with omitted AudioCodec still normalizes to aac as before
	recAdmin := doReq(adminUser, "/Videos/"+movie.ID+"/main.m3u8?VideoCodec=copy&PlaySessionId=ps-admin-ac")
	if recAdmin.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin main.m3u8, got %d: %s", recAdmin.Code, recAdmin.Body.String())
	}
	adminTC := mgr.ActiveTranscodingInfo("", "ps-admin-ac")
	if adminTC == nil {
		t.Fatalf("expected active transcode session for admin")
	}
	if adminTC.AudioCodec != "aac" || adminTC.IsAudioDirect {
		t.Fatalf("expected admin omitted AudioCodec to normalize to aac, got %+v", adminTC)
	}
}
