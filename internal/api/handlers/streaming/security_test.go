package streaming

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/core/playback"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPlaybackInfoUserIsolationAndDownloadPolicy(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "stream_sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)

	lib, _ := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	vidPath := filepath.Join(tmp, `evil"name.mp4`)
	if err := os.WriteFile(vidPath, []byte("movie-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "TestMovie", SortName: "testmovie", Path: vidPath,
	}
	_ = repo.UpsertItem(ctx, movie)
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, movie.ID, []sqlite.MediaSourceRecord{{
		ID: guid.New(), ItemID: movie.ID, Path: vidPath, Container: "mp4",
	}})

	alicePolicy := sqlite.DefaultUserPolicy(false)
	alicePolicy.EnableContentDownloading = false
	alice := &sqlite.UserRecord{ID: guid.New(), Name: "alice", Policy: alicePolicy, Config: sqlite.DefaultUserConfig()}

	bobPolicy := sqlite.DefaultUserPolicy(false)
	bobPolicy.EnableContentDownloading = true
	bob := &sqlite.UserRecord{ID: guid.New(), Name: "bob", Policy: bobPolicy, Config: sqlite.DefaultUserConfig()}

	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, alice)
	_ = userRepo.CreateUser(ctx, bob)
	_ = userRepo.CreateUser(ctx, admin)

	mux := http.NewServeMux()
	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.SetUserRepo(userRepo)
	h.RegisterRoutes(mux, AuthFuncs{})

	doReq := func(method, path, body string, u *sqlite.UserRecord) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if u != nil {
			req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. PlaybackInfo cross-user UserId isolation (GET query & POST JSON body)
	if rec := doReq(http.MethodGet, "/Items/"+movie.ID+"/PlaybackInfo?UserId="+bob.ID, "", alice); rec.Code != http.StatusForbidden {
		t.Fatalf("alice GET PlaybackInfo for bob: want 403, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/Items/"+movie.ID+"/PlaybackInfo", `{"UserId":"`+bob.ID+`"}`, alice); rec.Code != http.StatusForbidden {
		t.Fatalf("alice POST PlaybackInfo for bob: want 403, got %d", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/Items/"+movie.ID+"/PlaybackInfo?UserId="+alice.ID, "", alice); rec.Code != http.StatusOK {
		t.Fatalf("alice GET PlaybackInfo for self: want 200, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/Items/"+movie.ID+"/PlaybackInfo", `{"UserId":"`+bob.ID+`"}`, admin); rec.Code != http.StatusOK {
		t.Fatalf("admin POST PlaybackInfo for bob: want 200, got %d", rec.Code)
	}

	// 2. Download enforces EnableContentDownloading for non-admins
	if rec := doReq(http.MethodGet, "/Items/"+movie.ID+"/Download", "", alice); rec.Code != http.StatusForbidden {
		t.Fatalf("alice Download with EnableContentDownloading=false: want 403, got %d", rec.Code)
	}
	recBob := doReq(http.MethodGet, "/Items/"+movie.ID+"/Download", "", bob)
	if recBob.Code != http.StatusOK {
		t.Fatalf("bob Download with EnableContentDownloading=true: want 200, got %d", recBob.Code)
	}
	cd := recBob.Header().Get("Content-Disposition")
	if !strings.Contains(cd, `evil\"name.mp4`) {
		t.Fatalf("expected escaped quote in Content-Disposition, got %q", cd)
	}
	if rec := doReq(http.MethodGet, "/Items/"+movie.ID+"/Download", "", admin); rec.Code != http.StatusOK {
		t.Fatalf("admin Download: want 200, got %d", rec.Code)
	}

	// 3. Direct unit test for sanitizeContentDispositionFilename (newlines, quotes, backslashes, empty)
	if got := sanitizeContentDispositionFilename("a\r\nb\"c\\d.mkv"); got != `ab\"c\\d.mkv` {
		t.Fatalf("sanitizeContentDispositionFilename got %q", got)
	}
	if got := sanitizeContentDispositionFilename("\r\n"); got != "media" {
		t.Fatalf("sanitizeContentDispositionFilename empty fallback got %q", got)
	}

	// 4. Image dimension clamping (<= 4096)
	if clampImageDim(-10) != 0 || clampImageDim(1024) != 1024 || clampImageDim(999999) != maxImageDim {
		t.Fatalf("unexpected clampImageDim results")
	}

	// 5. Fail-closed authorization when user cannot be resolved or DB is closed
	if h.CanAccessLibrary(ctx, "", lib.ID) {
		t.Fatalf("expected CanAccessLibrary fail-closed for empty userID")
	}
	if h.CanAccessLibrary(ctx, "nonexistent-user", lib.ID) {
		t.Fatalf("expected CanAccessLibrary fail-closed for unknown user")
	}
	if h.canDownloadContent(httptest.NewRequest(http.MethodGet, "/Items/"+movie.ID+"/Download", nil)) {
		t.Fatalf("expected canDownloadContent fail-closed without caller")
	}
	if h.canAccessItem(httptest.NewRequest(http.MethodGet, "/Videos/"+movie.ID+"/stream", nil), movie.ID) {
		t.Fatalf("expected canAccessItem fail-closed without caller")
	}
}

func TestSubtitleAndVideoBIFPlaybackPolicyContainmentAndRegularFile(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "movies")
	outsideDir := filepath.Join(tmp, "outside")
	dataDir := filepath.Join(tmp, "data")
	for _, d := range []string{libDir, outsideDir, dataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	store, err := sqlite.Open(filepath.Join(tmp, "sub_bif_sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(dataDir)

	lib, _ := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	vidPath := filepath.Join(libDir, "film.mp4")
	_ = os.WriteFile(vidPath, []byte("movie-bytes"), 0o644)
	bifPath := filepath.Join(libDir, "film.bif")
	_ = os.WriteFile(bifPath, []byte("BIF-SIDE-BYTES"), 0o644)

	validSub := filepath.Join(libDir, "film.en.srt")
	_ = os.WriteFile(validSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nValid Sub\n"), 0o644)

	cachedSubDir := cfg.SubtitleCacheDir()
	_ = os.MkdirAll(cachedSubDir, 0o755)
	cachedSub := filepath.Join(cachedSubDir, "cached.vtt")
	_ = os.WriteFile(cachedSub, []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nCached Sub\n"), 0o644)

	outsideSecret := filepath.Join(outsideDir, "secret.srt")
	_ = os.WriteFile(outsideSecret, []byte("1\n00:00:01,000 --> 00:00:02,000\nOUTSIDE_SECRET\n"), 0o644)
	escapedSubLink := filepath.Join(libDir, "escaped.srt")
	if err := os.Symlink(outsideSecret, escapedSubLink); err != nil {
		t.Fatal(err)
	}

	strmSub := filepath.Join(libDir, "evil.strm")
	_ = os.WriteFile(strmSub, []byte("http://internal:8080/secret\n"), 0o644)

	fifoSub := filepath.Join(libDir, "pipe.srt")
	hasFIFO := syscall.Mkfifo(fifoSub, 0o600) == nil

	msID := guid.New()
	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Film", SortName: "film", Path: vidPath,
	}
	_ = repo.UpsertItem(ctx, movie)
	streams := []sqlite.MediaStreamRecord{
		{StreamIndex: 0, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: validSub},
		{StreamIndex: 1, StreamType: "Subtitle", Codec: "vtt", IsExternal: true, Path: cachedSub},
		{StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: escapedSubLink},
		{StreamIndex: 3, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: strmSub},
	}
	if hasFIFO {
		streams = append(streams, sqlite.MediaStreamRecord{
			StreamIndex: 4, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: fifoSub,
		})
	}
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, movie.ID, []sqlite.MediaSourceRecord{{
		ID: msID, ItemID: movie.ID, Path: vidPath, Container: "mp4", Streams: streams,
	}})

	viewerPol := sqlite.DefaultUserPolicy(false)
	viewerPol.EnableMediaPlayback = true
	viewer := &sqlite.UserRecord{ID: guid.New(), Name: "viewer", Policy: viewerPol, Config: sqlite.DefaultUserConfig()}

	noPlayPol := sqlite.DefaultUserPolicy(false)
	noPlayPol.EnableMediaPlayback = false
	noPlay := &sqlite.UserRecord{ID: guid.New(), Name: "noplay", Policy: noPlayPol, Config: sqlite.DefaultUserConfig()}

	_ = userRepo.CreateUser(ctx, viewer)
	_ = userRepo.CreateUser(ctx, noPlay)

	mux := http.NewServeMux()
	h := New(repo, playback.New(repo, plugins.NewRegistry(), cfg), imaging.New(repo))
	h.SetUserRepo(userRepo)
	h.SetExtractor(transcode.NewExtractor(cfg))
	h.RegisterRoutes(mux, AuthFuncs{})

	doGet := func(u *sqlite.UserRecord, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. EnableMediaPlayback=false -> 403 on both handleSubtitle and handleVideoBIF.
	if rec := doGet(noPlay, "/Videos/"+movie.ID+"/"+msID+"/Subtitles/0/Stream.vtt"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on handleSubtitle when EnableMediaPlayback=false, got %d", rec.Code)
	}
	if rec := doGet(noPlay, "/Videos/"+movie.ID+"/index.bif"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on handleVideoBIF when EnableMediaPlayback=false, got %d", rec.Code)
	}

	// 2. Valid library subtitle & SubtitleCacheDir subtitle succeed (200), and regular BIF succeeds (200).
	if rec := doGet(viewer, "/Videos/"+movie.ID+"/"+msID+"/Subtitles/0/Stream.vtt"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Valid Sub") {
		t.Fatalf("expected 200 on valid library subtitle, got %d %q", rec.Code, rec.Body.String())
	}
	if rec := doGet(viewer, "/Videos/"+movie.ID+"/"+msID+"/Subtitles/1/Stream.vtt"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Cached Sub") {
		t.Fatalf("expected 200 on SubtitleCacheDir subtitle, got %d %q", rec.Code, rec.Body.String())
	}
	if rec := doGet(viewer, "/Videos/"+movie.ID+"/index.bif"); rec.Code != http.StatusOK || rec.Body.String() != "BIF-SIDE-BYTES" {
		t.Fatalf("expected 200 on regular BIF, got %d %q", rec.Code, rec.Body.String())
	}

	// 3. Symlink subtitle escaping library roots -> 403, .strm subtitle -> 403, and PGS conversion of .srt -> 400/error (no raw .srt leak).
	if rec := doGet(viewer, "/Videos/"+movie.ID+"/"+msID+"/Subtitles/2/Stream.vtt"); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "OUTSIDE_SECRET") {
		t.Fatalf("expected 403 on symlink subtitle escaping library, got %d %q", rec.Code, rec.Body.String())
	}
	if rec := doGet(viewer, "/Videos/"+movie.ID+"/"+msID+"/Subtitles/3/Stream.vtt"); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "internal:8080") {
		t.Fatalf("expected 403 on .strm subtitle, got %d %q", rec.Code, rec.Body.String())
	}
	if rec := doGet(viewer, "/Videos/"+movie.ID+"/"+msID+"/Subtitles/0/Stream.sup"); rec.Code == http.StatusOK {
		t.Fatalf("expected error converting .srt to .sup, got 200 %q", rec.Body.String())
	}

	// 4. FIFO subtitle and FIFO BIF sidecar are rejected promptly without blocking.
	if hasFIFO {
		subDone := make(chan int, 1)
		go func() {
			subDone <- doGet(viewer, "/Videos/"+movie.ID+"/"+msID+"/Subtitles/4/Stream.vtt").Code
		}()
		select {
		case code := <-subDone:
			if code != http.StatusForbidden {
				t.Fatalf("expected 403 on FIFO external subtitle, got %d", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("handleSubtitle blocked on FIFO subtitle")
		}

		_ = os.Remove(bifPath)
		if err := syscall.Mkfifo(bifPath, 0o600); err == nil {
			bifDone := make(chan int, 1)
			go func() {
				bifDone <- doGet(viewer, "/Videos/"+movie.ID+"/index.bif").Code
			}()
			select {
			case code := <-bifDone:
				if code != http.StatusNotFound {
					t.Fatalf("expected 404 on FIFO BIF sidecar, got %d", code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("handleVideoBIF blocked on FIFO BIF sidecar")
			}
		}
	}
}


