package hls

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestHLSV0107AuditStrmBadGatewayAndPermissionDenied(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "hls_v0107.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	badStrmPath := filepath.Join(tmp, "blocked.strm")
	_ = os.WriteFile(badStrmPath, []byte("http://169.254.169.254/latest/meta-data/\n"), 0o644)

	item := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: "lib1", Type: "Movie", MediaType: "Video",
		Name: "Blocked STRM", Path: badStrmPath, IsStrm: true,
	}
	_ = repo.UpsertItem(ctx, item)

	h := New(repo, mgr, cfg)
	h.allowTestLocalPaths = true
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. [M-14] Blocked SSRF .strm causes master.m3u8, main.m3u8, segment, and init.mp4 to return 502 Bad Gateway
	for _, ep := range []string{
		"/Videos/" + item.ID + "/master.m3u8",
		"/Videos/" + item.ID + "/main.m3u8",
		"/Videos/" + item.ID + "/hls1/main/0.ts",
		"/Videos/" + item.ID + "/init.mp4",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("GET %s expected 502 for blocked .strm, got %d body=%q", ep, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "169.254.169.254") || strings.Contains(rec.Body.String(), tmp) {
			t.Fatalf("GET %s leaked internal URL/path: %q", ep, rec.Body.String())
		}
	}

	// Resolver error -> 502 Bad Gateway
	h.SetStreamResolver(func(_ context.Context, _ string) (string, error) {
		return "", errors.New("upstream auth secret token failure")
	})
	for _, ep := range []string{
		"/Videos/" + item.ID + "/master.m3u8",
		"/Videos/" + item.ID + "/main.m3u8",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("GET %s expected 502 on resolver error, got %d", ep, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret token") {
			t.Fatalf("GET %s leaked raw resolver error: %q", ep, rec.Body.String())
		}
	}

	// 2. [Task 1 / M-7] serveHLSFile permission denied, missing file, directory
	missingRec := httptest.NewRecorder()
	serveHLSFile(missingRec, httptest.NewRequest(http.MethodGet, "/seg.ts", nil), filepath.Join(tmp, "nope.ts"))
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing segment, got %d", missingRec.Code)
	}
	dirRec := httptest.NewRecorder()
	serveHLSFile(dirRec, httptest.NewRequest(http.MethodGet, "/seg.ts", nil), tmp)
	if dirRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for directory segment, got %d", dirRec.Code)
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		var logBuf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })

		lockedSeg := filepath.Join(tmp, "locked.ts")
		_ = os.WriteFile(lockedSeg, []byte("TS"), 0o644)
		_ = os.Chmod(lockedSeg, 0o000)
		t.Cleanup(func() { _ = os.Chmod(lockedSeg, 0o644) })

		recPerm := httptest.NewRecorder()
		serveHLSFile(recPerm, httptest.NewRequest(http.MethodGet, "/seg.ts", nil), lockedSeg)
		if recPerm.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on unreadable segment, got %d body=%q", recPerm.Code, recPerm.Body.String())
		}
		if !strings.Contains(recPerm.Body.String(), "permission denied reading media file") || strings.Contains(recPerm.Body.String(), tmp) {
			t.Fatalf("unexpected permission response: %q", recPerm.Body.String())
		}
		logOut := logBuf.String()
		if !strings.Contains(logOut, "uid=") || !strings.Contains(logOut, "gid=") || !strings.Contains(logOut, lockedSeg) {
			t.Fatalf("expected uid/gid/path in slog output, got %q", logOut)
		}
	}

	// 3. Invalid segment id -> sanitized 400
	recBadSeg := httptest.NewRecorder()
	mux.ServeHTTP(recBadSeg, httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/hls1/main/notanumber.ts", nil))
	if recBadSeg.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid segment id, got %d", recBadSeg.Code)
	}
}

func TestHLSContainmentLoopbackRemoteBitrateAndTagPolicy(t *testing.T) {
	root := t.TempDir()
	libDir := filepath.Join(root, "lib")
	outsideDir := filepath.Join(root, "outside")
	dataDir := filepath.Join(root, "data")
	for _, d := range []string{libDir, outsideDir, dataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st, err := sqlite.Open(filepath.Join(dataDir, "hls_sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(dataDir)
	cfg.RemoteClientBitrateLimit = 3_000_000
	cfg.LocalNetworkSubnets = []string{"10.88.0.0/16"}

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	var ctxUID string
	h := New(repo, mgr, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(context.Context) string { return ctxUID },
	})

	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	viewerPol := sqlite.DefaultUserPolicy(false)
	viewerPol.EnableMediaPlayback = true
	viewerPol.EnableVideoPlaybackTranscoding = true
	viewerPol.EnablePlaybackRemuxing = true
	viewer := &sqlite.UserRecord{ID: guid.New(), Name: "viewer", Policy: viewerPol, Config: sqlite.DefaultUserConfig()}

	noVTransPol := sqlite.DefaultUserPolicy(false)
	noVTransPol.EnableMediaPlayback = true
	noVTransPol.EnableVideoPlaybackTranscoding = false
	noVTransPol.EnablePlaybackRemuxing = true
	noVTransUser := &sqlite.UserRecord{ID: guid.New(), Name: "novtrans", Policy: noVTransPol, Config: sqlite.DefaultUserConfig()}
	for _, u := range []*sqlite.UserRecord{admin, viewer, noVTransUser} {
		if err := userRepo.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	// 1. [H-05] Loopback .strm and HTTP MediaSource blocked by default unless setAllowLoopbackStrmForTest(true).
	for _, loopURL := range []string{"http://127.0.0.1:8096/v.mp4", "http://[::1]:8096/v.mp4", "http://localhost:8096/v.mp4"} {
		if isSafeStrmURL(loopURL) {
			t.Fatalf("H-05: expected isSafeStrmURL(%q) to be false", loopURL)
		}
	}
	loopStrm := filepath.Join(libDir, "loop.strm")
	_ = os.WriteFile(loopStrm, []byte("http://127.0.0.1:8096/v.mp4\n"), 0o644)
	loopItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Loop", Path: loopStrm, IsStrm: true}
	_ = repo.UpsertItem(ctx, loopItem)

	recLoop := httptest.NewRecorder()
	reqLoop := httptest.NewRequest(http.MethodGet, "/Videos/"+loopItem.ID+"/master.m3u8", nil)
	reqLoop = reqLoop.WithContext(middleware.WithAuthContext(reqLoop.Context(), &middleware.AuthContext{User: viewer}))
	mux.ServeHTTP(recLoop, reqLoop)
	if recLoop.Code != http.StatusBadGateway {
		t.Fatalf("H-05: expected 502 on loopback .strm, got %d", recLoop.Code)
	}
	h.setAllowLoopbackStrmForTest(true)
	recLoopOK := httptest.NewRecorder()
	mux.ServeHTTP(recLoopOK, reqLoop)
	if recLoopOK.Code != http.StatusOK {
		t.Fatalf("expected 200 when setAllowLoopbackStrmForTest(true), got %d", recLoopOK.Code)
	}
	h.setAllowLoopbackStrmForTest(false)

	// 2. [H-06] Local input & external subtitle symlink containment, .strm symlink rejection, and FIFO rejection.
	outsideVid := filepath.Join(outsideDir, "secret.mkv")
	_ = os.WriteFile(outsideVid, []byte("OUTSIDE"), 0o644)
	escInLink := filepath.Join(libDir, "esc.mkv")
	_ = os.Symlink(outsideVid, escInLink)
	escItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Esc", Path: escInLink}
	_ = repo.UpsertItem(ctx, escItem)

	outsideStrm := filepath.Join(outsideDir, "outside.strm")
	_ = os.WriteFile(outsideStrm, []byte("https://93.184.216.34/v.mp4\n"), 0o644)
	escStrmLink := filepath.Join(libDir, "esc_strm.strm")
	_ = os.Symlink(outsideStrm, escStrmLink)
	escStrmItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "EscStrm", Path: escStrmLink, IsStrm: true}
	_ = repo.UpsertItem(ctx, escStrmItem)

	for _, id := range []string{escItem.ID, escStrmItem.ID} {
		r := httptest.NewRequest(http.MethodGet, "/Videos/"+id+"/master.m3u8", nil)
		r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: viewer}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("H-06: expected 403 for escaping symlink item %s, got %d", id, w.Code)
		}
	}

	fifoIn := filepath.Join(libDir, "pipe.mkv")
	if syscall.Mkfifo(fifoIn, 0o600) == nil {
		fifoItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "FIFO", Path: fifoIn}
		_ = repo.UpsertItem(ctx, fifoItem)
		r := httptest.NewRequest(http.MethodGet, "/Videos/"+fifoItem.ID+"/master.m3u8", nil)
		r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: viewer}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("H-06: expected 403 for FIFO input path, got %d", w.Code)
		}
	}

	validVid := filepath.Join(libDir, "good.mkv")
	_ = os.WriteFile(validVid, []byte("GOOD-MKV"), 0o644)
	outsideSub := filepath.Join(outsideDir, "secret.srt")
	_ = os.WriteFile(outsideSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nSecret\n"), 0o644)
	escSubLink := filepath.Join(libDir, "esc.srt")
	_ = os.Symlink(outsideSub, escSubLink)
	cacheSubDir := cfg.SubtitleCacheDir()
	_ = os.MkdirAll(cacheSubDir, 0o755)
	cachedSub := filepath.Join(cacheSubDir, "ok.srt")
	_ = os.WriteFile(cachedSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nOK\n"), 0o644)

	goodItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Good", Path: validVid}
	_ = repo.UpsertItem(ctx, goodItem)
	goodSrc := &sqlite.MediaSourceRecord{
		ID: guid.New(), ItemID: goodItem.ID, Path: validVid, Container: "mkv", Bitrate: 10_000_000,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: escSubLink},
			{StreamIndex: 3, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: loopStrm},
			{StreamIndex: 4, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: cachedSub},
		},
	}
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, goodItem.ID, []sqlite.MediaSourceRecord{*goodSrc})

	for _, badIdx := range []string{"2", "3"} {
		rSub := httptest.NewRequest(http.MethodGet, "/Videos/"+goodItem.ID+"/main.m3u8?SubtitleStreamIndex="+badIdx+"&SubtitleMethod=Encode", nil)
		rSub = rSub.WithContext(middleware.WithAuthContext(rSub.Context(), &middleware.AuthContext{User: viewer}))
		p, pErr := h.buildSessionParamsChecked(rSub, goodItem, goodSrc, httpx.ParseQuery(rSub))
		if pErr != nil || p.SubtitlePath != "" || p.SubtitleMethod != "" {
			t.Fatalf("H-06: expected disallowed subtitle idx=%s to be cleared, got path=%q method=%q err=%v", badIdx, p.SubtitlePath, p.SubtitleMethod, pErr)
		}
	}
	rCacheSub := httptest.NewRequest(http.MethodGet, "/Videos/"+goodItem.ID+"/main.m3u8?SubtitleStreamIndex=4&SubtitleMethod=Encode", nil)
	rCacheSub = rCacheSub.WithContext(middleware.WithAuthContext(rCacheSub.Context(), &middleware.AuthContext{User: viewer}))
	if p, pErr := h.buildSessionParamsChecked(rCacheSub, goodItem, goodSrc, httpx.ParseQuery(rCacheSub)); pErr != nil || p.SubtitlePath == "" {
		t.Fatalf("H-06: expected SubtitleCacheDir subtitle to be accepted, got path=%q err=%v", p.SubtitlePath, pErr)
	}

	// 3. [M-02] Remote bitrate clamping forces VideoCodec="h264" on VideoCodec=copy (or returns 403 when video transcoding disabled), ignoring untrusted XFF.
	rRemCopy := httptest.NewRequest(http.MethodGet, "/Videos/"+goodItem.ID+"/main.m3u8?VideoCodec=copy", nil)
	rRemCopy.RemoteAddr = "203.0.113.88:50000"
	rRemCopy.Header.Set("X-Forwarded-For", "10.88.1.9") // untrusted remote peer trying to spoof LocalNetworkSubnets
	rRemCopy = rRemCopy.WithContext(middleware.WithAuthContext(rRemCopy.Context(), &middleware.AuthContext{User: viewer}))
	pRem, errRem := h.buildSessionParamsChecked(rRemCopy, goodItem, goodSrc, httpx.ParseQuery(rRemCopy))
	if errRem != nil || pRem.VideoCodec != "h264" || pRem.VideoBitrate <= 0 {
		t.Fatalf("M-02: expected remote VideoCodec=copy to force h264 with bitrate cap, got codec=%q vbr=%d err=%v", pRem.VideoCodec, pRem.VideoBitrate, errRem)
	}

	// User without EnableVideoPlaybackTranscoding gets 403 on remote clamped VideoCodec=copy!
	rRemDenied := httptest.NewRequest(http.MethodGet, "/Videos/"+goodItem.ID+"/master.m3u8?VideoCodec=copy", nil)
	rRemDenied.RemoteAddr = "203.0.113.88:50001"
	rRemDenied = rRemDenied.WithContext(middleware.WithAuthContext(rRemDenied.Context(), &middleware.AuthContext{User: noVTransUser}))
	wRemDenied := httptest.NewRecorder()
	mux.ServeHTTP(wRemDenied, rRemDenied)
	if wRemDenied.Code != http.StatusForbidden {
		t.Fatalf("M-02: expected 403 when remote VideoCodec=copy requires video transcode but policy forbids it, got %d", wRemDenied.Code)
	}

	// 4. itemHasAnyAllowedTag, canAccessItem, matchesUnratedType, callerPolicy & containment helper branches.
	seriesItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", Name: "Show", IsFolder: true}
	epItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: seriesItem.ID, SeriesID: seriesItem.ID, Type: "Episode", MediaType: "Video", Name: "Ep1", Path: validVid}
	_ = repo.UpsertItem(ctx, seriesItem)
	_ = repo.UpsertItem(ctx, epItem)
	_ = repo.ReplaceItemTaxonomies(ctx, goodItem.ID, "tag", []string{"FamilySafe"})
	_ = repo.ReplaceItemTaxonomies(ctx, seriesItem.ID, "tag", []string{"SeriesAllowed"})

	if !itemHasAnyAllowedTag(ctx, repo, goodItem, nil) || itemHasAnyAllowedTag(ctx, nil, goodItem, []string{"FamilySafe"}) {
		t.Fatal("unexpected itemHasAnyAllowedTag nil/empty behavior")
	}
	if !itemHasAnyAllowedTag(ctx, repo, goodItem, []string{"familysafe"}) || itemHasAnyAllowedTag(ctx, repo, goodItem, []string{"other"}) {
		t.Fatal("unexpected itemHasAnyAllowedTag direct item match")
	}
	if !itemHasAnyAllowedTag(ctx, repo, epItem, []string{"seriesallowed"}) {
		t.Fatal("expected episode to inherit Series AllowedTag in itemHasAnyAllowedTag")
	}

	plID := guid.New()
	plItem := &sqlite.ItemRecord{ID: plID, ParentID: admin.ID, Type: "Playlist", Name: "AdminPL"}
	_ = userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(plID), `{"IsPublic":true}`)
	ctxUID = viewer.ID
	reqViaCtx := httptest.NewRequest(http.MethodGet, "/Videos/"+plID+"/master.m3u8", nil)
	if !h.canAccessItem(reqViaCtx, plItem) {
		t.Fatal("expected public playlist accessible via UserIDFromCtx")
	}
	_ = userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(plID), `{"IsPublic":false}`)
	if h.canAccessItem(reqViaCtx, plItem) {
		t.Fatal("expected private playlist denied for non-owner")
	}
	ctxUID = ""

	hNoRepo := New(nil, mgr, cfg)
	hNoRepo.SetUserRepo(userRepo)
	ltdPol := sqlite.DefaultUserPolicy(false)
	ltdPol.EnableAllFolders = false
	ltdPol.EnabledFolders = []string{lib.ID}
	ltdUser := &sqlite.UserRecord{ID: guid.New(), Name: "ltd", Policy: ltdPol, Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, ltdUser)
	reqLtd := httptest.NewRequest(http.MethodGet, "/", nil)
	reqLtd = reqLtd.WithContext(middleware.WithAuthContext(reqLtd.Context(), &middleware.AuthContext{User: ltdUser}))
	if !hNoRepo.canAccessItem(reqLtd, goodItem) || hNoRepo.canAccessItem(reqLtd, &sqlite.ItemRecord{ID: guid.New(), LibraryID: guid.New(), Type: "Movie"}) {
		t.Fatal("unexpected hNoRepo EnabledFolders canAccessItem result")
	}
	reqAPIKey := httptest.NewRequest(http.MethodGet, "/", nil)
	reqAPIKey = reqAPIKey.WithContext(middleware.WithAuthContext(reqAPIKey.Context(), &middleware.AuthContext{IsAPIKey: true}))
	if pol, isAdm := h.callerPolicy(reqAPIKey); pol != nil || !isAdm {
		t.Fatal("expected IsAPIKey callerPolicy to grant admin")
	}
	if matchesUnratedType("CollectionFolder", "", []string{"*"}) || !matchesUnratedType("Episode", "Video", []string{"Series"}) || !matchesUnratedType("MusicAlbum", "Audio", []string{"Music"}) {
		t.Fatal("unexpected matchesUnratedType result")
	}
	if isHLSPathWithinDir("", "/a") || resolveHLSAllowedDir("   ") != "" || h.isPathWithinRegisteredLibraries(ctx, "") || h.isAllowedSubtitlePath(ctx, "", "") {
		t.Fatal("unexpected HLS path containment empty-input result")
	}
}

