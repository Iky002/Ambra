package streaming

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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

type stubLoopbackResolver struct {
	target string
}

func (s stubLoopbackResolver) Manifest() plugins.Manifest {
	return plugins.Manifest{ID: "test.loopback.strm", Name: "StubLoopback", Enabled: true, Priority: 1, Kinds: []plugins.Kind{plugins.KindStream}}
}
func (s stubLoopbackResolver) Configure(map[string]any) error { return nil }
func (s stubLoopbackResolver) ResolveStream(_ context.Context, rawPath string) (*plugins.StreamResolveResult, error) {
	if strings.HasSuffix(rawPath, ".strm") {
		return &plugins.StreamResolveResult{URL: s.target, Is302: false}, nil
	}
	return nil, nil
}

func TestStreamingContainmentRemoteBitrateImageACLAndLogRedaction(t *testing.T) {
	root := t.TempDir()
	libDir := filepath.Join(root, "library")
	outsideDir := filepath.Join(root, "outside")
	dataDir := filepath.Join(root, "data")
	for _, d := range []string{libDir, outsideDir, dataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	store, err := sqlite.Open(filepath.Join(dataDir, "hardening.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(dataDir)
	cfg.RemoteClientBitrateLimit = 2_000_000
	cfg.LocalNetworkSubnets = []string{"10.77.0.0/16"}

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	// 1. [L-01] URL & error redaction unit checks + slog verification on blocked loopback STRM [H-05].
	if got := redactLogURL(""); got != "" {
		t.Fatalf("expected empty redactLogURL, got %q", got)
	}
	if got := redactLogURL("http://alice:s3cr3t@127.0.0.1:8096/Items/1?api_key=tok99#frag"); got != "http://127.0.0.1:8096/redacted" {
		t.Fatalf("unexpected redactLogURL: %q", got)
	}
	if got := redactLogURL("https://bob:pw@bad host/path?token=xyz"); got != "https://bad host/redacted" {
		t.Fatalf("unexpected malformed URL redaction: %q", got)
	}
	if got := redactLogURL("not-a-scheme?secret=abc"); got != "http://redacted/redacted" {
		t.Fatalf("unexpected non-scheme URL redaction: %q", got)
	}
	if redactLogErr(nil) != nil {
		t.Fatal("expected nil redactLogErr(nil)")
	}
	uErr := &url.Error{Op: "Get", URL: "https://user:pass@example.com/seg.ts?sig=secret", Err: errors.New("boom")}
	if gotErr := redactLogErr(uErr).Error(); strings.Contains(gotErr, "pass") || strings.Contains(gotErr, "secret") || !strings.Contains(gotErr, "https://example.com/redacted") {
		t.Fatalf("redactLogErr leaked credentials/query: %q", gotErr)
	}

	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	reg := plugins.NewRegistry()
	reg.Register(stubLoopbackResolver{target: "http://admin:topsecret@127.0.0.1:8096/Videos/x?api_key=leakme"})
	h := New(repo, playback.New(repo, reg, cfg), imaging.New(repo))
	h.SetUserRepo(userRepo)
	var ctxUID string
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(context.Context) string { return ctxUID },
	})

	for _, badLoop := range []string{
		"http://127.0.0.1:8096/a.mp4",
		"http://[::1]:8096/a.mp4",
		"http://localhost:8096/a.mp4",
	} {
		if err := h.validateRemoteStreamURL(badLoop); err == nil {
			t.Fatalf("H-05: expected validateRemoteStreamURL to reject loopback %s", badLoop)
		}
	}

	loopStrm := filepath.Join(libDir, "loop.strm")
	_ = os.WriteFile(loopStrm, []byte("http://127.0.0.1:8096/a.mp4\n"), 0o644)
	loopItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Loop", Path: loopStrm, IsStrm: true}
	_ = repo.UpsertItem(ctx, loopItem)

	adminUser := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	remoteUserPol := sqlite.DefaultUserPolicy(false)
	remoteUserPol.EnableRemoteAccess = true
	remoteUser := &sqlite.UserRecord{ID: guid.New(), Name: "remote_ok", Policy: remoteUserPol, Config: sqlite.DefaultUserConfig()}
	lanOnlyPol := sqlite.DefaultUserPolicy(false)
	lanOnlyPol.EnableRemoteAccess = false
	lanOnlyUser := &sqlite.UserRecord{ID: guid.New(), Name: "lan_only", Policy: lanOnlyPol, Config: sqlite.DefaultUserConfig()}
	disabledUser := &sqlite.UserRecord{ID: guid.New(), Name: "disabled", IsDisabled: true, Policy: sqlite.DefaultUserPolicy(false), Config: sqlite.DefaultUserConfig()}
	for _, u := range []*sqlite.UserRecord{adminUser, remoteUser, lanOnlyUser, disabledUser} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	recLoop := httptest.NewRecorder()
	reqLoop := httptest.NewRequest(http.MethodGet, "/Videos/"+loopItem.ID+"/stream?proxy=1", nil)
	reqLoop = reqLoop.WithContext(middleware.WithAuthContext(reqLoop.Context(), &middleware.AuthContext{User: adminUser}))
	mux.ServeHTTP(recLoop, reqLoop)
	if recLoop.Code != http.StatusBadGateway {
		t.Fatalf("H-05: expected 502 on loopback STRM target, got %d", recLoop.Code)
	}
	logged := logBuf.String()
	if strings.Contains(logged, "topsecret") || strings.Contains(logged, "leakme") || !strings.Contains(logged, "http://127.0.0.1:8096/redacted") {
		t.Fatalf("L-01: slog leaked sensitive URL parts: %q", logged)
	}

	// Also exercise proxyRemoteMediaWithHeaders direct loopback block & URL redaction
	recProxyLoop := httptest.NewRecorder()
	h.proxyRemoteMedia(recProxyLoop, reqLoop, "http://user:pw2@127.0.0.1:9000/v.mp4?token=abc", false)
	if recProxyLoop.Code != http.StatusBadGateway || strings.Contains(logBuf.String(), "pw2") || strings.Contains(logBuf.String(), "token=abc") {
		t.Fatalf("H-05/L-01: proxyRemoteMedia failed to block/redact: code=%d log=%q", recProxyLoop.Code, logBuf.String())
	}

	// 2. [H-06] serveMediaFile symlink containment, .strm target rejection, directory, missing, and FIFO non-regular rejection before os.Open.
	outsideVid := filepath.Join(outsideDir, "secret.mp4")
	_ = os.WriteFile(outsideVid, []byte("OUTSIDE-DATA"), 0o644)
	escapeLink := filepath.Join(libDir, "escape.mp4")
	_ = os.Symlink(outsideVid, escapeLink)
	escItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Escape", Path: escapeLink}
	_ = repo.UpsertItem(ctx, escItem)

	realStrmTarget := filepath.Join(libDir, "hidden.strm")
	_ = os.WriteFile(realStrmTarget, []byte("https://93.184.216.34/a.mp4\n"), 0o644)
	strmSym := filepath.Join(libDir, "fake_mp4.mp4")
	_ = os.Symlink(realStrmTarget, strmSym)
	strmSymItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "StrmSym", Path: strmSym}
	_ = repo.UpsertItem(ctx, strmSymItem)

	dirMedia := filepath.Join(libDir, "dir.mp4")
	_ = os.MkdirAll(dirMedia, 0o755)
	dirItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "DirItem", Path: dirMedia}
	_ = repo.UpsertItem(ctx, dirItem)

	missingItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Missing", Path: filepath.Join(libDir, "gone.mp4")}
	_ = repo.UpsertItem(ctx, missingItem)

	doAdminStream := func(id string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/Videos/"+id+"/stream", nil)
		r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: adminUser}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	if w := doAdminStream(escItem.ID); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "OUTSIDE-DATA") {
		t.Fatalf("H-06: expected 403 on symlink escaping library root, got %d %q", w.Code, w.Body.String())
	}
	if w := doAdminStream(strmSymItem.ID); w.Code != http.StatusForbidden {
		t.Fatalf("H-06: expected 403 on symlink resolving to .strm, got %d", w.Code)
	}
	if w := doAdminStream(dirItem.ID); w.Code != http.StatusNotFound {
		t.Fatalf("H-06: expected 404 on directory media path, got %d", w.Code)
	}
	if w := doAdminStream(missingItem.ID); w.Code != http.StatusNotFound {
		t.Fatalf("H-06: expected 404 on missing media path, got %d", w.Code)
	}

	fifoVid := filepath.Join(libDir, "pipe.mp4")
	if syscall.Mkfifo(fifoVid, 0o600) == nil {
		fifoItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "FIFO", Path: fifoVid}
		_ = repo.UpsertItem(ctx, fifoItem)
		done := make(chan int, 1)
		go func() { done <- doAdminStream(fifoItem.ID).Code }()
		select {
		case code := <-done:
			if code != http.StatusForbidden {
				t.Fatalf("H-06: expected 403 on FIFO media file before os.Open, got %d", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("H-06: serveMediaFile blocked on FIFO media file")
		}
	}

	// 3. [M-02] RemoteClientBitrateLimit rejects high-bitrate direct stream on remote peer, ignores untrusted XFF, allows LAN & Download.
	hiVid := filepath.Join(libDir, "uhd.mp4")
	_ = os.WriteFile(hiVid, []byte("UHD-VIDEO-BYTES"), 0o644)
	hiItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "UHD", Path: hiVid}
	_ = repo.UpsertItem(ctx, hiItem)
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, hiItem.ID, []sqlite.MediaSourceRecord{{
		ID: guid.New(), ItemID: hiItem.ID, Path: hiVid, Container: "mp4", Bitrate: 12_000_000,
	}})

	reqRemStream := httptest.NewRequest(http.MethodGet, "/Videos/"+hiItem.ID+"/stream", nil)
	reqRemStream.RemoteAddr = "203.0.113.50:44444"
	reqRemStream.Header.Set("X-Forwarded-For", "10.77.1.5") // untrusted remote peer trying to spoof LocalNetworkSubnets
	reqRemStream = reqRemStream.WithContext(middleware.WithAuthContext(reqRemStream.Context(), &middleware.AuthContext{User: remoteUser}))
	recRemStream := httptest.NewRecorder()
	mux.ServeHTTP(recRemStream, reqRemStream)
	if recRemStream.Code != http.StatusForbidden {
		t.Fatalf("M-02: expected 403 on remote direct stream exceeding RemoteClientBitrateLimit, got %d", recRemStream.Code)
	}

	reqLANStream := httptest.NewRequest(http.MethodGet, "/Videos/"+hiItem.ID+"/stream", nil)
	reqLANStream.RemoteAddr = "192.168.1.25:44444"
	reqLANStream = reqLANStream.WithContext(middleware.WithAuthContext(reqLANStream.Context(), &middleware.AuthContext{User: remoteUser}))
	recLANStream := httptest.NewRecorder()
	mux.ServeHTTP(recLANStream, reqLANStream)
	if recLANStream.Code != http.StatusOK {
		t.Fatalf("M-02: expected 200 on LAN direct stream, got %d", recLANStream.Code)
	}

	reqRemDL := httptest.NewRequest(http.MethodGet, "/Items/"+hiItem.ID+"/Download", nil)
	reqRemDL.RemoteAddr = "203.0.113.50:44444"
	reqRemDL = reqRemDL.WithContext(middleware.WithAuthContext(reqRemDL.Context(), &middleware.AuthContext{User: adminUser}))
	recRemDL := httptest.NewRecorder()
	mux.ServeHTTP(recRemDL, reqRemDL)
	if recRemDL.Code != http.StatusOK {
		t.Fatalf("M-02: expected 200 on remote Download (exempt from bitrate limit), got %d", recRemDL.Code)
	}

	// 4. [M-03] handleImage remote ACL: global remote toggle, fresh disabled user, deleted user, EnableRemoteAccess=false, APIKey & token lookup.
	imgFile := filepath.Join(dataDir, "poster.jpg")
	_ = os.WriteFile(imgFile, []byte("\xff\xd8\xff\xe0JFIF"), 0o644)
	_ = repo.UpsertImage(ctx, &sqlite.ImageRecord{ItemID: hiItem.ID, ImageType: "Primary", ImageIndex: 0, Path: imgFile, Tag: "tag123"})

	_ = userRepo.CreateAccessToken(ctx, &sqlite.AccessTokenRecord{Token: "tok-remote-ok", UserID: remoteUser.ID, DeviceID: "d1"})
	_ = userRepo.CreateAccessToken(ctx, &sqlite.AccessTokenRecord{Token: "tok-lan-only", UserID: lanOnlyUser.ID, DeviceID: "d2"})
	_ = userRepo.CreateAPIKey(ctx, &sqlite.APIKeyRecord{Token: "apikey-img-1", AppName: "ImgTest"})

	doRemoteImg := func(ac *middleware.AuthContext, query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/Items/"+hiItem.ID+"/Images/Primary"+query, nil)
		r.RemoteAddr = "203.0.113.99:51234"
		if ac != nil {
			r = r.WithContext(middleware.WithAuthContext(r.Context(), ac))
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	if w := doRemoteImg(&middleware.AuthContext{User: disabledUser}, ""); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 for disabled user on handleImage, got %d", w.Code)
	}
	ghostUser := &sqlite.UserRecord{ID: guid.New(), Name: "ghost", Policy: remoteUserPol}
	if w := doRemoteImg(&middleware.AuthContext{User: ghostUser}, ""); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 for deleted user on handleImage, got %d", w.Code)
	}
	if w := doRemoteImg(&middleware.AuthContext{User: lanOnlyUser}, ""); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 for EnableRemoteAccess=false user on remote handleImage, got %d", w.Code)
	}
	if w := doRemoteImg(nil, "?api_key=tok-lan-only"); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 for EnableRemoteAccess=false access_token on remote handleImage, got %d", w.Code)
	}
	if w := doRemoteImg(nil, "?api_key=tok-remote-ok"); w.Code != http.StatusOK {
		t.Fatalf("M-03: expected 200 for EnableRemoteAccess=true access_token on remote handleImage, got %d", w.Code)
	}
	if w := doRemoteImg(nil, "?api_key=apikey-img-1"); w.Code != http.StatusOK {
		t.Fatalf("M-03: expected 200 for valid API key on remote handleImage, got %d", w.Code)
	}

	// Global remote access disabled -> blocks unauthed, AuthContext user, and UserIDFromCtx on non-LAN, while APIKey remains allowed.
	globalOff := false
	cfg.EnableRemoteAccessGlobal = &globalOff
	if w := doRemoteImg(nil, "?tag=tag123"); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 on unauthed remote handleImage when global remote access disabled, got %d", w.Code)
	}
	if w := doRemoteImg(&middleware.AuthContext{User: adminUser}, ""); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 on AuthContext user remote handleImage when global remote access disabled, got %d", w.Code)
	}
	ctxUID = remoteUser.ID
	if w := doRemoteImg(nil, ""); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 on UserIDFromCtx remote handleImage when global remote access disabled, got %d", w.Code)
	}
	ctxUID = guid.New() // unknown UserIDFromCtx -> 403 access denied
	if w := doRemoteImg(nil, ""); w.Code != http.StatusForbidden {
		t.Fatalf("M-03: expected 403 on unknown UserIDFromCtx handleImage, got %d", w.Code)
	}
	ctxUID = ""
	if w := doRemoteImg(&middleware.AuthContext{IsAPIKey: true}, ""); w.Code != http.StatusOK {
		t.Fatalf("M-03: expected 200 for IsAPIKey even when global remote access disabled, got %d", w.Code)
	}

	// 5. Additional helper branches (CanAccessLibrary with nil repo, matchesBlockUnratedType, isPlaylistPublic, containment helpers).
	hNilRepo := New(nil, nil, nil)
	hNilRepo.SetUserRepo(userRepo)
	folderPol := sqlite.DefaultUserPolicy(false)
	folderPol.EnableAllFolders = false
	folderPol.EnabledFolders = []string{lib.ID}
	folderUser := &sqlite.UserRecord{ID: guid.New(), Name: "folder_u", Policy: folderPol, Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, folderUser)
	if hNilRepo.CanAccessLibrary(ctx, "", lib.ID) || hNilRepo.CanAccessLibrary(ctx, guid.New(), lib.ID) {
		t.Fatal("expected CanAccessLibrary false for empty or unknown user")
	}
	if !hNilRepo.CanAccessLibrary(ctx, adminUser.ID, lib.ID) || !hNilRepo.CanAccessLibrary(ctx, remoteUser.ID, lib.ID) {
		t.Fatal("expected CanAccessLibrary true for admin and EnableAllFolders user")
	}
	if !hNilRepo.CanAccessLibrary(ctx, folderUser.ID, lib.ID) || hNilRepo.CanAccessLibrary(ctx, folderUser.ID, guid.New()) {
		t.Fatal("unexpected CanAccessLibrary EnabledFolders evaluation")
	}
	if matchesBlockUnratedType("Person", "", []string{"All"}) || !matchesBlockUnratedType("Episode", "Video", []string{"Series"}) || !matchesBlockUnratedType("MusicAlbum", "Audio", []string{"Music"}) {
		t.Fatal("unexpected matchesBlockUnratedType results")
	}
	_ = userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(hiItem.ID), "{invalid-json")
	if hNilRepo.isPlaylistPublic(ctx, "") || hNilRepo.isPlaylistPublic(ctx, hiItem.ID) {
		t.Fatal("expected isPlaylistPublic false on empty ID or invalid JSON")
	}
	if isStreamingPathWithinDir("", "/a") || resolveAllowedDir("   ") != "" || h.isPathWithinRegisteredLibraries(ctx, "") {
		t.Fatal("unexpected containment helper result on empty input")
	}
	if u, _, err := h.resolveExtractionMediaTarget(ctx, hiVid); err != nil || u != hiVid {
		t.Fatalf("expected non-.strm passthrough in resolveExtractionMediaTarget, got %q err=%v", u, err)
	}
	if _, _, err := h.resolveExtractionMediaTarget(ctx, loopStrm); err == nil {
		t.Fatal("H-05: expected resolveExtractionMediaTarget to reject loopback .strm target")
	}
	if _, _, err := hNilRepo.resolveExtractionMediaTarget(ctx, loopStrm); err == nil {
		t.Fatal("expected resolveExtractionMediaTarget error when engine is nil")
	}
	for _, ext := range []string{".mkv", ".webm", ".mov", ".avi", ".ts", ".bin"} {
		if videoContentType("a"+ext) == "" {
			t.Fatalf("empty videoContentType for %s", ext)
		}
	}
	recBIFNilExt := httptest.NewRecorder()
	reqBIF := httptest.NewRequest(http.MethodGet, "/Videos/"+hiItem.ID+"/index.bif", nil)
	reqBIF = reqBIF.WithContext(middleware.WithAuthContext(reqBIF.Context(), &middleware.AuthContext{User: adminUser}))
	mux.ServeHTTP(recBIFNilExt, reqBIF)
	if recBIFNilExt.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when extractor is nil on handleVideoBIF, got %d", recBIFNilExt.Code)
	}
	h.SetExtractor(transcode.NewExtractor(cfg))
	recBIFMissing := httptest.NewRecorder()
	mux.ServeHTTP(recBIFMissing, reqBIF)
	if recBIFMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when BIF file missing, got %d", recBIFMissing.Code)
	}
	reqBIFDenied := httptest.NewRequest(http.MethodGet, "/Videos/"+hiItem.ID+"/index.bif", nil)
	reqBIFDenied = reqBIFDenied.WithContext(middleware.WithAuthContext(reqBIFDenied.Context(), &middleware.AuthContext{User: ghostUser}))
	recBIFDenied := httptest.NewRecorder()
	mux.ServeHTTP(recBIFDenied, reqBIFDenied)
	if recBIFDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when user cannot access item on handleVideoBIF, got %d", recBIFDenied.Code)
	}
	if clampImageDim(-5) != 0 || clampImageDim(99999) != maxImageDim {
		t.Fatal("unexpected clampImageDim result")
	}
	reqDLForbidden := httptest.NewRequest(http.MethodGet, "/Items/"+hiItem.ID+"/Download", nil)
	reqDLForbidden = reqDLForbidden.WithContext(middleware.WithAuthContext(reqDLForbidden.Context(), &middleware.AuthContext{User: ghostUser}))
	recDLForbidden := httptest.NewRecorder()
	mux.ServeHTTP(recDLForbidden, reqDLForbidden)
	if recDLForbidden.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on Download for unknown user, got %d", recDLForbidden.Code)
	}
	if os.Geteuid() != 0 {
		uhdBIF := filepath.Join(libDir, "uhd.bif")
		_ = os.WriteFile(uhdBIF, []byte("BIFDATA"), 0o644)
		_ = os.Chmod(uhdBIF, 0o000)
		t.Cleanup(func() { _ = os.Chmod(uhdBIF, 0o644) })
		recBIFPerm := httptest.NewRecorder()
		mux.ServeHTTP(recBIFPerm, reqBIF)
		if recBIFPerm.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on unreadable BIF sidecar, got %d", recBIFPerm.Code)
		}
	}

	hRepoNoUR := New(repo, nil, nil)
	plItem := &sqlite.ItemRecord{ID: guid.New(), ParentID: adminUser.ID, Type: "Playlist", Name: "PrivPL"}
	_ = repo.UpsertItem(ctx, plItem)
	reqNonAdm := httptest.NewRequest(http.MethodGet, "/", nil)
	reqNonAdm = reqNonAdm.WithContext(middleware.WithAuthContext(reqNonAdm.Context(), &middleware.AuthContext{User: folderUser}))
	if !hNilRepo.canAccessItem(reqNonAdm, hiItem.ID) {
		t.Fatal("expected nil-repo canAccessItem true")
	}
	if !hRepoNoUR.canAccessItem(reqNonAdm, guid.New()) {
		t.Fatal("expected not-found item canAccessItem true when userRepo is nil")
	}
	if hRepoNoUR.canAccessItem(reqNonAdm, plItem.ID) {
		t.Fatal("expected foreign playlist denied in canAccessItem")
	}
	otherLibItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: guid.New(), Type: "Movie", Name: "OtherLib"}
	_ = repo.UpsertItem(ctx, otherLibItem)
	if hRepoNoUR.canAccessItem(reqNonAdm, otherLibItem.ID) {
		t.Fatal("expected disallowed library item denied in canAccessItem")
	}
}



