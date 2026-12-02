package compatmedia

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type spySubtitleProvider struct {
	manifest    plugins.Manifest
	mu          sync.Mutex
	lastQueries []plugins.SubtitleSearchQuery
	dlCalls     []string
	hits        []plugins.RemoteSubtitleInfo
	downloads   map[string]*plugins.SubtitleDownloadResult
}

func (p *spySubtitleProvider) Manifest() plugins.Manifest          { return p.manifest }
func (p *spySubtitleProvider) Configure(map[string]any) error      { return nil }
func (p *spySubtitleProvider) RecordedQueries() []plugins.SubtitleSearchQuery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]plugins.SubtitleSearchQuery(nil), p.lastQueries...)
}
func (p *spySubtitleProvider) RecordedDownloads() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.dlCalls...)
}
func (p *spySubtitleProvider) SearchSubtitles(_ context.Context, q plugins.SubtitleSearchQuery) ([]plugins.RemoteSubtitleInfo, error) {
	p.mu.Lock()
	p.lastQueries = append(p.lastQueries, q)
	p.mu.Unlock()
	out := make([]plugins.RemoteSubtitleInfo, len(p.hits))
	copy(out, p.hits)
	return out, nil
}
func (p *spySubtitleProvider) DownloadSubtitle(_ context.Context, subID string) (*plugins.SubtitleDownloadResult, error) {
	p.mu.Lock()
	p.dlCalls = append(p.dlCalls, subID)
	p.mu.Unlock()
	if res, ok := p.downloads[subID]; ok {
		return res, nil
	}
	return nil, sqlite.ErrNotFound
}

type stubMetaImageProvider struct {
	id     string
	name   string
	result *plugins.MetadataResult
}

func (p *stubMetaImageProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:       p.id,
		Name:     p.name,
		Version:  "1.0.0",
		Enabled:  true,
		Priority: 1,
		Kinds:    []plugins.Kind{plugins.KindMetadata, plugins.KindImage},
	}
}
func (p *stubMetaImageProvider) Configure(map[string]any) error { return nil }
func (p *stubMetaImageProvider) FetchMetadata(_ context.Context, _ plugins.MediaQuery) (*plugins.MetadataResult, error) {
	if p.result == nil {
		return nil, nil
	}
	cp := *p.result
	return &cp, nil
}
func (p *stubMetaImageProvider) SearchMetadata(_ context.Context, _ plugins.MediaQuery) ([]plugins.MetadataResult, error) {
	if p.result == nil {
		return nil, nil
	}
	return []plugins.MetadataResult{*p.result}, nil
}
func (p *stubMetaImageProvider) FetchImages(_ context.Context, _ plugins.MediaQuery) ([]plugins.RemoteImageHit, error) {
	return nil, nil
}

func TestRemoteSubtitlesEscapingIsolationMediaSourceAndForced(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	userRepo := sqlite.NewUserRepo(env.store)
	authSvc := auth.NewService(userRepo, env.cfg)
	env.handler.SetUserRepo(userRepo)

	admin, err := authSvc.CreateUser(ctx, "admin", "adminpass", true)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := authSvc.CreateUser(ctx, "viewer", "viewerpass", false)
	if err != nil {
		t.Fatal(err)
	}
	adminAC := &middleware.AuthContext{User: admin}
	viewerAC := &middleware.AuthContext{User: viewer}

	libDir := filepath.Join(env.tmpDir, "subs_lib")
	outsideDir := t.TempDir()
	_ = os.MkdirAll(libDir, 0o755)
	lib, err := env.repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	realVideo := filepath.Join(libDir, "Matrix.1999.mkv")
	_ = os.WriteFile(realVideo, []byte("MKV-DATA"), 0o644)

	outsideSecret := filepath.Join(outsideDir, "secret.mkv")
	_ = os.WriteFile(outsideSecret, []byte("SECRET"), 0o644)
	escapedLink := filepath.Join(libDir, "Escaped.mkv")
	_ = os.Symlink(outsideSecret, escapedLink)

	movieOK := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "The Matrix", Path: realVideo,
	}
	movieEsc := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Escaped Movie", Path: escapedLink,
	}
	unprobedPath := filepath.Join(libDir, "Unprobed.2024.mp4")
	_ = os.WriteFile(unprobedPath, []byte("MP4-DATA"), 0o644)
	movieNoMS := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Unprobed Movie", Path: unprobedPath,
	}
	otherMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Other Movie", Path: realVideo,
	}
	for _, it := range []*sqlite.ItemRecord{movieOK, movieEsc, movieNoMS, otherMovie} {
		if err := env.repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	msOK1 := guid.New()
	msOK2 := guid.New()
	v2Path := filepath.Join(libDir, "Matrix.1999.4K.mkv")
	_ = os.WriteFile(v2Path, []byte("MKV-4K"), 0o644)
	if err := env.repo.ReplaceMediaSourcesAndStreams(ctx, movieOK.ID, []sqlite.MediaSourceRecord{
		{ID: msOK1, ItemID: movieOK.ID, Name: "1080p", Path: realVideo, Container: "mkv"},
		{ID: msOK2, ItemID: movieOK.ID, Name: "4K", Path: v2Path, Container: "mkv"},
	}); err != nil {
		t.Fatal(err)
	}
	otherMS := guid.New()
	if err := env.repo.ReplaceMediaSourcesAndStreams(ctx, otherMovie.ID, []sqlite.MediaSourceRecord{
		{ID: otherMS, ItemID: otherMovie.ID, Name: "Other", Path: realVideo, Container: "mkv"},
	}); err != nil {
		t.Fatal(err)
	}

	srtPayload := []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n")
	activeProv := &spySubtitleProvider{
		manifest: plugins.Manifest{
			ID: "opensub-active", Name: "OpenSubtitles", Version: "1.0",
			Enabled: true, Priority: 1, Kinds: []plugins.Kind{plugins.KindSubtitle},
		},
		hits: []plugins.RemoteSubtitleInfo{
			// Hit ID already containing ':' must STILL get prefixed with manifest ID!
			{ID: "en:sub/42", Name: "Matrix.en.srt", Format: "srt"},
			// Already-prefixed hit ID must NOT be double-prefixed!
			{ID: "opensub-active:already-prefixed", Name: "Matrix2.srt", Format: "srt"},
		},
		downloads: map[string]*plugins.SubtitleDownloadResult{
			"en:sub/42":        {Language: "eng", Format: "srt", Content: srtPayload},
			"already-prefixed": {Language: "eng", Format: "", Content: srtPayload},
			"bad-html":         {Language: "eng", Format: "html", Content: []byte("<script>alert(1)</script>")},
			// Even if activeProv happened to have a matching raw key, disabled/other builtin prefix must NOT fall through!
			"ambra.builtin.assrt:secret-1": {Language: "chi", Format: "srt", Content: srtPayload},
			"disabled-sub-prov:secret-2":   {Language: "chi", Format: "srt", Content: srtPayload},
		},
	}
	disabledProv := &spySubtitleProvider{
		manifest: plugins.Manifest{
			ID: "disabled-sub-prov", Name: "DisabledSubProv", Version: "1.0",
			Enabled: false, Priority: 2, Kinds: []plugins.Kind{plugins.KindSubtitle},
		},
		downloads: map[string]*plugins.SubtitleDownloadResult{
			"secret-2": {Language: "chi", Format: "srt", Content: srtPayload},
		},
	}
	env.reg.Register(activeProv)
	env.reg.Register(disabledProv)

	router := env.handler.BuildRouter(AuthFuncs{
		RequireAdmin: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ac, ok := middleware.AuthFromContext(r.Context())
				if !ok || ac == nil || !ac.IsAdmin() {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
			})
		},
	})
	embyWrapped := middleware.EmbyPrefixAndCase(router)

	doAs := func(h http.Handler, ac *middleware.AuthContext, method, rawTarget string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, rawTarget, nil)
		if ac != nil {
			req = req.WithContext(middleware.WithAuthContext(req.Context(), ac))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 1. M-09: Non-admin is rejected with 403 on GET /Items/{Id}/RemoteSearch/Subtitles/{Language}
	if rec := doAs(router, viewerAC, http.MethodGet, "/Items/"+movieOK.ID+"/RemoteSearch/Subtitles/eng"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin RemoteSearch/Subtitles, got %d", rec.Code)
	}

	// 2. M-09 + H-10: Escaped symlink sets MediaPath="", while regular file passes resolved path;
	// percent-encoded Language and hit IDs with ':' are properly handled!
	if rec := doAs(embyWrapped, adminAC, http.MethodGet, "/emby/Items/"+movieEsc.ID+"/RemoteSearch/Subtitles/zh%2Fcn"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on escaped-symlink item search, got %d", rec.Code)
	}
	qs := activeProv.RecordedQueries()
	if len(qs) != 1 || qs[0].MediaPath != "" || qs[0].Language != "zh/cn" {
		t.Fatalf("expected MediaPath='' and unescaped Language='zh/cn' for symlink outside library, got %+v", qs)
	}

	recOK := doAs(router, adminAC, http.MethodGet, "/Items/"+movieOK.ID+"/RemoteSearch/Subtitles/eng")
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on movieOK search, got %d", recOK.Code)
	}
	qs = activeProv.RecordedQueries()
	if len(qs) != 2 || qs[1].MediaPath == "" {
		t.Fatalf("expected resolved regular MediaPath for movieOK, got %+v", qs)
	}
	var hits []plugins.RemoteSubtitleInfo
	_ = json.Unmarshal(recOK.Body.Bytes(), &hits)
	if len(hits) != 2 || hits[0].ID != "opensub-active:en:sub/42" || hits[1].ID != "opensub-active:already-prefixed" {
		t.Fatalf("unexpected hit ID prefixing: %+v", hits)
	}

	// 3. H-10 + M-09: Percent-encoded %3A and %2F work both with and without /emby prefix,
	// and ?IsForced=true writes <stem>.<lang>.forced.<format>!
	encodedSubID := url.PathEscape("opensub-active:en:sub/42")
	for _, prefix := range []string{"", "/emby"} {
		dlRec := doAs(embyWrapped, adminAC, http.MethodPost,
			prefix+"/Items/"+movieOK.ID+"/RemoteSearch/Subtitles/"+encodedSubID+"?MediaSourceId="+msOK2+"&IsForced=true")
		if dlRec.Code != http.StatusNoContent {
			t.Fatalf("POST %s RemoteSearch/Subtitles with %%3A/%%2F failed: %d %s", prefix, dlRec.Code, dlRec.Body.String())
		}
	}
	forcedSidecar := filepath.Join(libDir, "Matrix.1999.4K.eng.forced.srt")
	if got, err := os.ReadFile(forcedSidecar); err != nil || !bytes.Equal(got, srtPayload) {
		t.Fatalf("expected forced sidecar at %s, err=%v", forcedSidecar, err)
	}

	// 4. H-10 + M-09: GET /Providers/Subtitles/Subtitles/{Id} unescapes %3A/%2F, defaults empty format to srt,
	// and rejects disallowed format (html -> 400)!
	for _, prefix := range []string{"", "/emby"} {
		pRec := doAs(embyWrapped, adminAC, http.MethodGet, prefix+"/Providers/Subtitles/Subtitles/"+encodedSubID)
		if pRec.Code != http.StatusOK || !bytes.Equal(pRec.Body.Bytes(), srtPayload) {
			t.Fatalf("GET %s/Providers/Subtitles/Subtitles encoded ID got %d %q", prefix, pRec.Code, pRec.Body.String())
		}
	}
	emptyFmtID := url.PathEscape("opensub-active:already-prefixed")
	if pRec := doAs(embyWrapped, adminAC, http.MethodGet, "/emby/Providers/Subtitles/Subtitles/"+emptyFmtID); pRec.Code != http.StatusOK || !strings.Contains(pRec.Header().Get("Content-Type"), "subrip") {
		t.Fatalf("expected 200 application/x-subrip for empty format default, got %d ct=%q", pRec.Code, pRec.Header().Get("Content-Type"))
	}
	badFmtID := url.PathEscape("opensub-active:bad-html")
	if pRec := doAs(embyWrapped, adminAC, http.MethodGet, "/Providers/Subtitles/Subtitles/"+badFmtID); pRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for disallowed html subtitle format on ProviderSubtitleDownload, got %d", pRec.Code)
	}

	// 5. M-09: Registry isolation — disabled plugin prefix or ambra.builtin.* prefix NEVER falls through to activeProv!
	callsBefore := len(activeProv.RecordedDownloads())
	for _, isolatedID := range []string{"ambra.builtin.assrt:secret-1", "disabled-sub-prov:secret-2", "DisabledSubProv:secret-2"} {
		esc := url.PathEscape(isolatedID)
		if rec := doAs(router, adminAC, http.MethodPost, "/Items/"+movieOK.ID+"/RemoteSearch/Subtitles/"+esc); rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for isolated/disabled provider %q, got %d", isolatedID, rec.Code)
		}
	}
	if got := len(activeProv.RecordedDownloads()); got != callsBefore {
		t.Fatalf("expected 0 fallback calls to unrelated activeProv, got %d new calls", got-callsBefore)
	}

	// 6. M-09: Cross-item or nonexistent MediaSourceId -> 400 Bad Request on download & delete!
	for _, badMS := range []string{otherMS, guid.New(), movieOK.ID} {
		if rec := doAs(router, adminAC, http.MethodPost,
			"/Items/"+movieOK.ID+"/RemoteSearch/Subtitles/"+emptyFmtID+"?MediaSourceId="+badMS); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 downloading subtitle with invalid MediaSourceId=%s, got %d", badMS, rec.Code)
		}
		if rec := doAs(router, adminAC, http.MethodDelete,
			"/Items/"+movieOK.ID+"/Subtitles/0?MediaSourceId="+badMS); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 deleting subtitle with invalid MediaSourceId=%s, got %d", badMS, rec.Code)
		}
	}

	// 7. M-09: Item with NO item_media_sources row succeeds without SQLite FOREIGN KEY 500 (both omitted & MediaSourceId=itemID)!
	if rec := doAs(router, adminAC, http.MethodPost,
		"/Items/"+movieNoMS.ID+"/RemoteSearch/Subtitles/"+emptyFmtID+"?MediaSourceId="+movieNoMS.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 downloading subtitle onto item without media_sources row, got %d %s", rec.Code, rec.Body.String())
	}
	sourcesNoMS, err := env.repo.GetMediaSourcesByItemID(ctx, movieNoMS.ID)
	if err != nil || len(sourcesNoMS) != 1 || len(sourcesNoMS[0].Streams) != 1 {
		t.Fatalf("expected synthesized minimal media source + 1 subtitle stream, got %+v err=%v", sourcesNoMS, err)
	}

	// 8. M-09: Deleting subtitle without ?MediaSourceId= on multi-version item only deletes the matched MediaSource's stream!
	sub1File := filepath.Join(libDir, "Matrix.1999.sharedidx.srt")
	sub2File := filepath.Join(libDir, "Matrix.1999.4K.sharedidx.srt")
	_ = os.WriteFile(sub1File, srtPayload, 0o644)
	_ = os.WriteFile(sub2File, srtPayload, 0o644)
	for _, pair := range []struct{ ms, p string }{{msOK1, sub1File}, {msOK2, sub2File}} {
		if _, err := env.store.Writer.ExecContext(ctx, `
			INSERT INTO item_media_streams (
				media_source_id, item_id, stream_index, stream_type, codec, language, is_default, is_forced, is_external, path
			) VALUES (?, ?, 9, 'Subtitle', 'srt', 'eng', 0, 0, 1, ?)`,
			pair.ms, movieOK.ID, pair.p,
		); err != nil {
			t.Fatal(err)
		}
	}
	if rec := doAs(router, adminAC, http.MethodDelete, "/Items/"+movieOK.ID+"/Subtitles/9"); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting subtitle index 9 without MediaSourceId, got %d %s", rec.Code, rec.Body.String())
	}
	var remaining int
	_ = env.store.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM item_media_streams WHERE item_id = ? AND media_source_id = ? AND stream_index = 9`,
		movieOK.ID, msOK2,
	).Scan(&remaining)
	if remaining != 1 {
		t.Fatalf("expected second merged version's external subtitle at index 9 to survive, remaining=%d", remaining)
	}
	if _, err := os.Stat(sub2File); err != nil {
		t.Fatalf("expected %s to remain on disk: %v", sub2File, err)
	}
}

func TestDeleteInfoDescendantPolicyAndSanitizedPaths(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	userRepo := sqlite.NewUserRepo(env.store)
	authSvc := auth.NewService(userRepo, env.cfg)
	env.handler.SetUserRepo(userRepo)

	admin, _ := authSvc.CreateUser(ctx, "admin", "adminpass", true)
	parentUser, _ := authSvc.CreateUser(ctx, "deleter", "pass1234", false)

	maxPG13 := 7 // PG-13=7, R=9
	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableContentDeletion = true
	pol.MaxParentalRating = &maxPG13
	pol.BlockedTags = []string{"secret-cut"}
	_ = userRepo.UpdateUserPolicy(ctx, parentUser.ID, pol)
	parentUser.Policy = pol

	libDir := filepath.Join(env.tmpDir, "tv_del_info")
	_ = os.MkdirAll(libDir, 0o755)
	lib, _ := env.repo.CreateLibrary(ctx, "TV", "tvshows", []string{libDir})

	safeEpPath := filepath.Join(libDir, "Show.S01E01.mkv")
	restrictedEpPath := filepath.Join(libDir, "Show.S01E02.mkv")
	_ = os.WriteFile(safeEpPath, []byte("ep1"), 0o644)
	_ = os.WriteFile(restrictedEpPath, []byte("ep2"), 0o644)

	seriesSafe := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Series", Name: "Safe Show", OfficialRating: "PG", IsFolder: true, Path: libDir,
	}
	epSafe := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: seriesSafe.ID, SeriesID: seriesSafe.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 1", OfficialRating: "PG", Path: safeEpPath,
	}
	seriesMixed := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Series", Name: "Mixed Show", OfficialRating: "PG", IsFolder: true, Path: libDir,
	}
	epRestricted := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: seriesMixed.ID, SeriesID: seriesMixed.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep Restricted", OfficialRating: "R", Path: restrictedEpPath,
	}
	otherPlaylist := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: "playlists", ParentID: admin.ID,
		Type: "Playlist", Name: "Admin Public Playlist", IsFolder: true,
	}
	for _, it := range []*sqlite.ItemRecord{seriesSafe, epSafe, seriesMixed, epRestricted, otherPlaylist} {
		if err := env.repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	_ = env.repo.ReplaceItemAncestors(ctx, epSafe.ID, []sqlite.AncestorLink{{AncestorID: seriesSafe.ID, Depth: 1}, {AncestorID: lib.ID, Depth: 2}})
	_ = env.repo.ReplaceItemAncestors(ctx, epRestricted.ID, []sqlite.AncestorLink{{AncestorID: seriesMixed.ID, Depth: 1}, {AncestorID: lib.ID, Depth: 2}})
	_, _ = env.store.Writer.ExecContext(ctx,
		`INSERT OR REPLACE INTO server_config (key, value_json, updated_at) VALUES (?, '{"IsPublic":true}', 1)`,
		"item_visibility_"+guid.Normalize(otherPlaylist.ID),
	)

	router := env.handler.BuildRouter(AuthFuncs{})
	call := func(u *sqlite.UserRecord, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. M-08: Non-admin DeleteInfo on Series containing R-rated Episode -> 403 Forbidden!
	if rec := call(parentUser, "/Items/"+seriesMixed.ID+"/DeleteInfo"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on DeleteInfo when descendant episode is parental-blocked, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. M-08: Non-admin DeleteInfo on another user's public Playlist -> 403 Forbidden!
	if rec := call(parentUser, "/Items/"+otherPlaylist.ID+"/DeleteInfo"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on DeleteInfo for another user's playlist, got %d", rec.Code)
	}

	// 3. M-08: Non-admin DeleteInfo on accessible Series returns basenames only; admin gets full paths!
	userInfo := call(parentUser, "/Items/"+seriesSafe.ID+"/DeleteInfo")
	if userInfo.Code != http.StatusOK {
		t.Fatalf("expected 200 on safe Series DeleteInfo, got %d", userInfo.Code)
	}
	var uBody struct {
		Paths []string `json:"Paths"`
	}
	_ = json.Unmarshal(userInfo.Body.Bytes(), &uBody)
	if len(uBody.Paths) != 1 || uBody.Paths[0] != "Show.S01E01.mkv" || strings.Contains(uBody.Paths[0], string(filepath.Separator)) {
		t.Fatalf("expected sanitized basename [Show.S01E01.mkv] for non-admin, got %+v", uBody.Paths)
	}

	admInfo := call(admin, "/Items/"+seriesSafe.ID+"/DeleteInfo")
	var aBody struct {
		Paths []string `json:"Paths"`
	}
	_ = json.Unmarshal(admInfo.Body.Bytes(), &aBody)
	if len(aBody.Paths) != 1 || !filepath.IsAbs(aBody.Paths[0]) {
		t.Fatalf("expected full path for admin DeleteInfo, got %+v", aBody.Paths)
	}
}

func TestItemRefreshRemoteApplyLockPreservationAndSplitVersionImages(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	imgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00})
	}))
	defer imgServer.Close()

	reg := plugins.NewRegistry()
	metaProv := &stubMetaImageProvider{
		id:   "stub-tmdb",
		name: "StubTMDB",
		result: &plugins.MetadataResult{
			Name:           "Provider Overwritten Title",
			OriginalTitle:  "Provider Orig",
			Overview:       "Provider Overwritten Overview",
			Year:           2025,
			OfficialRating: "PG-13",
			Genres:         []string{"Action"},
			PosterURL:      imgServer.URL + "/poster.png",
			ProviderIDs:    map[string]string{"Tmdb": "77777"},
		},
	}
	reg.Register(metaProv)
	sc := scanner.New(env.repo, reg, nil, env.cfg)
	h := New(env.repo, sc, nil, reg, env.store, env.cfg)
	router := h.BuildRouter(AuthFuncs{})

	libDir := filepath.Join(env.tmpDir, "locks_lib")
	_ = os.MkdirAll(libDir, 0o755)
	lib, _ := env.repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})

	// Disable SaveLocalMetadata on library so images save to DataDir/metadata/images/<id>
	_, _ = env.repo.UpdateLibraryOptions(ctx, lib.ID, map[string]any{
		"SaveLocalMetadata": false,
	})

	vidPath := filepath.Join(libDir, "LockedMovie.mkv")
	_ = os.WriteFile(vidPath, []byte("MKV"), 0o644)

	origYr := 1999
	lockedItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video",
		Name: "Custom Locked Name", SortName: "custom locked name",
		ProductionYear: &origYr,
		Path:           vidPath,
		Extra: sqlite.ItemExtra{
			Overview:     "Custom Locked Overview",
			LockData:     true,
			LockedFields: []string{"Name"},
		},
	}
	if err := env.repo.UpsertItem(ctx, lockedItem); err != nil {
		t.Fatal(err)
	}

	// 1. L-06: Refresh with ReplaceAllImages=true & ReplaceAllMetadata=false on LockData=true item
	// preserves ALL metadata fields AND restores LockData=true + original LockedFields=["Name"]!
	reqImgOnly := httptest.NewRequest(http.MethodPost,
		"/Items/"+lockedItem.ID+"/Refresh?ReplaceAllImages=true&ReplaceAllMetadata=false", nil)
	recImgOnly := httptest.NewRecorder()
	router.ServeHTTP(recImgOnly, reqImgOnly)
	if recImgOnly.Code != http.StatusNoContent {
		t.Fatalf("Refresh images-only got %d: %s", recImgOnly.Code, recImgOnly.Body.String())
	}
	afterImgOnly, _ := env.repo.GetItemRecordByID(ctx, lockedItem.ID)
	if !afterImgOnly.Extra.LockData || len(afterImgOnly.Extra.LockedFields) != 1 || afterImgOnly.Extra.LockedFields[0] != "Name" {
		t.Fatalf("expected LockData=true & LockedFields=[Name] restored, got %+v", afterImgOnly.Extra)
	}
	if afterImgOnly.Name != "Custom Locked Name" || afterImgOnly.Extra.Overview != "Custom Locked Overview" || *afterImgOnly.ProductionYear != 1999 {
		t.Fatalf("expected metadata untouched when only ReplaceAllImages=true, got name=%q ov=%q yr=%v",
			afterImgOnly.Name, afterImgOnly.Extra.Overview, *afterImgOnly.ProductionYear)
	}

	// 2. L-06: Refresh with ReplaceAllMetadata=true on LockData=true + LockedFields=["Name"]
	// updates unlocked Overview/Year, preserves locked Name, and restores LockData=true!
	reqFullMeta := httptest.NewRequest(http.MethodPost,
		"/Items/"+lockedItem.ID+"/Refresh?ReplaceAllMetadata=true&ReplaceAllImages=false", nil)
	recFullMeta := httptest.NewRecorder()
	router.ServeHTTP(recFullMeta, reqFullMeta)
	if recFullMeta.Code != http.StatusNoContent {
		t.Fatalf("Refresh full-meta got %d", recFullMeta.Code)
	}
	afterFullMeta, _ := env.repo.GetItemRecordByID(ctx, lockedItem.ID)
	if !afterFullMeta.Extra.LockData {
		t.Fatalf("expected LockData=true restored after ReplaceAllMetadata refresh, got false")
	}
	if afterFullMeta.Name != "Custom Locked Name" || afterFullMeta.Extra.Overview != "Provider Overwritten Overview" {
		t.Fatalf("expected Name locked & Overview updated, got name=%q ov=%q", afterFullMeta.Name, afterFullMeta.Extra.Overview)
	}

	// 3. L-06: handleRemoteSearchApply respects LockedFields (and whole-item LockData when LockedFields is empty)!
	applyBody := `{"Name":"Candidate Name","Overview":"Candidate Overview","ProductionYear":2022,"ProviderIds":{"Tmdb":"88888"}}`
	reqApplyPartial := httptest.NewRequest(http.MethodPost,
		"/Items/RemoteSearch/Apply/"+lockedItem.ID+"?ReplaceAllImages=false", strings.NewReader(applyBody))
	reqApplyPartial.Header.Set("Content-Type", "application/json")
	recApplyPartial := httptest.NewRecorder()
	router.ServeHTTP(recApplyPartial, reqApplyPartial)
	if recApplyPartial.Code != http.StatusNoContent {
		t.Fatalf("RemoteSearch/Apply partial lock got %d", recApplyPartial.Code)
	}
	afterApplyPartial, _ := env.repo.GetItemRecordByID(ctx, lockedItem.ID)
	if !afterApplyPartial.Extra.LockData || afterApplyPartial.Name != "Custom Locked Name" {
		t.Fatalf("expected LockData=true and locked Name preserved on RemoteSearch/Apply, got lock=%v name=%q",
			afterApplyPartial.Extra.LockData, afterApplyPartial.Name)
	}
	if afterApplyPartial.Extra.ProviderIDs["Tmdb"] == "" {
		t.Fatalf("expected unlocked ProviderIds updated on RemoteSearch/Apply, got %+v", afterApplyPartial.Extra.ProviderIDs)
	}

	wholeLocked := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video",
		Name: "Whole Locked Title", SortName: "whole locked title",
		ProductionYear: &origYr, Path: vidPath,
		Extra: sqlite.ItemExtra{Overview: "Whole Locked Overview", LockData: true},
	}
	_ = env.repo.UpsertItem(ctx, wholeLocked)
	reqApplyWhole := httptest.NewRequest(http.MethodPost,
		"/Items/RemoteSearch/Apply/"+wholeLocked.ID+"?ReplaceAllImages=false", strings.NewReader(applyBody))
	reqApplyWhole.Header.Set("Content-Type", "application/json")
	recApplyWhole := httptest.NewRecorder()
	router.ServeHTTP(recApplyWhole, reqApplyWhole)
	if recApplyWhole.Code != http.StatusNoContent {
		t.Fatalf("RemoteSearch/Apply whole lock got %d", recApplyWhole.Code)
	}
	afterApplyWhole, _ := env.repo.GetItemRecordByID(ctx, wholeLocked.ID)
	if !afterApplyWhole.Extra.LockData || afterApplyWhole.Name != "Whole Locked Title" || afterApplyWhole.Extra.Overview != "Whole Locked Overview" {
		t.Fatalf("expected whole-item LockData to preserve Name & Overview, got %+v", afterApplyWhole)
	}

	// 4. L-06: SplitItemVersions + DELETE primary item preserves shared managed image files for split sibling,
	// removes unshared files, and cleans up the shared file once the sibling is also deleted!
	vA := filepath.Join(libDir, "BladeRunner - 1080p.mkv")
	vB := filepath.Join(libDir, "BladeRunner - 2160p.mkv")
	_ = os.WriteFile(vA, []byte("1080p"), 0o644)
	_ = os.WriteFile(vB, []byte("2160p"), 0o644)

	primaryID := guid.New()
	msA, msB := guid.New(), guid.New()
	_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: primaryID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Blade Runner", Path: vA,
	})
	_ = env.repo.ReplaceMediaSourcesAndStreams(ctx, primaryID, []sqlite.MediaSourceRecord{
		{ID: msA, ItemID: primaryID, Name: "1080p", Path: vA, Container: "mkv"},
		{ID: msB, ItemID: primaryID, Name: "2160p", Path: vB, Container: "mkv"},
	})

	imgDir := filepath.Join(env.cfg.Snapshot().DataDir, "metadata", "images", primaryID)
	_ = os.MkdirAll(imgDir, 0o755)
	sharedPoster := filepath.Join(imgDir, "primary_0.jpg")
	unsharedLogo := filepath.Join(imgDir, "logo_only_primary.png")
	_ = os.WriteFile(sharedPoster, []byte("POSTER"), 0o644)
	_ = os.WriteFile(unsharedLogo, []byte("LOGO"), 0o644)
	_, _ = env.store.Writer.ExecContext(ctx,
		`INSERT INTO item_images (item_id, image_type, image_index, path, tag, width, height) VALUES (?, 'Primary', 0, ?, 't1', 100, 150)`,
		primaryID, sharedPoster,
	)

	splitIDs, err := env.repo.SplitItemVersions(ctx, primaryID)
	if err != nil || len(splitIDs) != 1 {
		t.Fatalf("SplitItemVersions failed: ids=%v err=%v", splitIDs, err)
	}
	siblingID := splitIDs[0]

	// Add an unshared Logo image ONLY to primaryID after split.
	_, _ = env.store.Writer.ExecContext(ctx,
		`INSERT INTO item_images (item_id, image_type, image_index, path, tag, width, height) VALUES (?, 'Logo', 0, ?, 't2', 100, 50)`,
		primaryID, unsharedLogo,
	)

	// Delete primaryID: unsharedLogo must be deleted, sharedPoster must remain for siblingID!
	delRec1 := httptest.NewRecorder()
	router.ServeHTTP(delRec1, httptest.NewRequest(http.MethodDelete, "/Items/"+primaryID, nil))
	if delRec1.Code != http.StatusNoContent {
		t.Fatalf("DELETE primary item failed: %d %s", delRec1.Code, delRec1.Body.String())
	}
	if _, err := os.Stat(unsharedLogo); !os.IsNotExist(err) {
		t.Fatalf("expected unsharedLogo removed when primary deleted, err=%v", err)
	}
	if _, err := os.Stat(sharedPoster); err != nil {
		t.Fatalf("expected sharedPoster preserved for split sibling %s: %v", siblingID, err)
	}

	// Now delete siblingID: sharedPoster has 0 remaining references and is cleaned up!
	delRec2 := httptest.NewRecorder()
	router.ServeHTTP(delRec2, httptest.NewRequest(http.MethodDelete, "/Items/"+siblingID, nil))
	if delRec2.Code != http.StatusNoContent {
		t.Fatalf("DELETE sibling item failed: %d %s", delRec2.Code, delRec2.Body.String())
	}
	if _, err := os.Stat(sharedPoster); !os.IsNotExist(err) {
		t.Fatalf("expected sharedPoster cleaned up once last referencing sibling was deleted, err=%v", err)
	}
}

func TestSimilarAndInstantMixLimitClamping(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	userRepo := sqlite.NewUserRepo(env.store)
	authSvc := auth.NewService(userRepo, env.cfg)
	env.handler.SetUserRepo(userRepo)

	viewer, _ := authSvc.CreateUser(ctx, "tagviewer", "pass1234", false)
	pol := sqlite.DefaultUserPolicy(false)
	pol.AllowedTags = []string{"keep"}
	_ = userRepo.UpdateUserPolicy(ctx, viewer.ID, pol)
	viewer.Policy = pol

	lib, _ := env.repo.CreateLibrary(ctx, "Movies", "movies", []string{t.TempDir()})

	var seedID string
	for i := 0; i < 16; i++ {
		id := guid.New()
		if i == 0 {
			seedID = id
		}
		_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: id, LibraryID: lib.ID, ParentID: lib.ID,
			Type: "Movie", MediaType: "Video", Name: fmt.Sprintf("SciFi %d", i), OfficialRating: "G",
		})
		if err := env.repo.ReplaceItemTaxonomies(ctx, id, "genre", []string{"Sci-Fi"}); err != nil {
			t.Fatal(err)
		}
		if err := env.repo.ReplaceItemTaxonomies(ctx, id, "tag", []string{"keep"}); err != nil {
			t.Fatal(err)
		}
	}

	// Upcoming episode fixture for clampCompatLimit in handleShowsUpcoming
	future := time.Now().UTC().Add(48 * time.Hour).Unix()
	_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Episode", MediaType: "Video", Name: "Future Ep", PremiereDate: &future, OfficialRating: "G",
	})

	router := env.handler.BuildRouter(AuthFuncs{})
	call := func(target string) dto.QueryResult[dto.BaseItemDto] {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: viewer}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", target, w.Code, w.Body.String())
		}
		var qr dto.QueryResult[dto.BaseItemDto]
		_ = json.Unmarshal(w.Body.Bytes(), &qr)
		return qr
	}

	// Limit=0 on /Similar clamps to default 12 (so out of 15 candidates, at most 12 are returned)
	simZero := call("/Items/" + seedID + "/Similar?Limit=0")
	if len(simZero.Items) != 12 {
		t.Fatalf("expected /Similar?Limit=0 clamped to default 12, got %d", len(simZero.Items))
	}
	simNeg := call("/Items/" + seedID + "/Similar?Limit=-10")
	if len(simNeg.Items) != 12 {
		t.Fatalf("expected /Similar?Limit=-10 clamped to default 12, got %d", len(simNeg.Items))
	}
	simHuge := call("/Items/" + seedID + "/Similar?Limit=999999")
	if len(simHuge.Items) != 15 {
		t.Fatalf("expected /Similar?Limit=999999 clamped to 200 returning all 15 peers, got %d", len(simHuge.Items))
	}

	// /InstantMix with Limit=0 and Limit=999999 clamps cleanly
	mixZero := call("/Items/" + seedID + "/InstantMix?Limit=0")
	if len(mixZero.Items) == 0 {
		t.Fatalf("expected non-empty /InstantMix?Limit=0")
	}
	_ = call("/Items/" + seedID + "/InstantMix?Limit=999999")
	_ = call("/Shows/Upcoming?Limit=0")
	_ = call("/Shows/Upcoming?Limit=999999")

	if clampCompatLimit(0, 20, 200) != 20 || clampCompatLimit(-5, 20, 200) != 20 || clampCompatLimit(500, 20, 200) != 200 || clampCompatLimit(42, 20, 200) != 42 {
		t.Fatal("unexpected clampCompatLimit behavior")
	}
}

func TestInstantMixByArtistGenreImageIndexSwapAndExtractionGuards(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	libDir := filepath.Join(env.tmpDir, "mix_lib")
	_ = os.MkdirAll(libDir, 0o755)
	lib, _ := env.repo.CreateLibrary(ctx, "Music", "music", []string{libDir})

	artistID := guid.New()
	_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: artistID, LibraryID: lib.ID, ParentID: lib.ID,
		Type: "MusicArtist", Name: "Daft Punk", IsFolder: true,
	})
	trackID := guid.New()
	_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: trackID, LibraryID: lib.ID, ParentID: artistID,
		Type: "Audio", MediaType: "Audio", Name: "Harder Better",
		Extra: sqlite.ItemExtra{AlbumArtist: "Daft Punk", Artists: []string{"Daft Punk"}},
	})
	_ = env.repo.ReplaceItemAncestors(ctx, trackID, []sqlite.AncestorLink{{AncestorID: artistID, Depth: 1}, {AncestorID: lib.ID, Depth: 2}})
	_ = env.repo.ReplaceItemTaxonomies(ctx, trackID, "musicgenre", []string{"French House"})

	var genreID string
	_ = env.store.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE LOWER(name) = 'french house' LIMIT 1`).Scan(&genreID)

	for _, ep := range []string{
		"/Artists/InstantMix?Name=Daft%20Punk&Limit=10",
		"/Artists/InstantMix?Ids=" + artistID,
		"/MusicGenres/InstantMix?Name=French%20House&Limit=10",
		"/MusicGenres/InstantMix?Ids=" + genreID,
	} {
		w := doReq(env.router, http.MethodGet, ep, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Harder Better") {
			t.Fatalf("GET %s expected 200 with Harder Better, got %d %s", ep, w.Code, w.Body.String())
		}
	}

	// Empty candidate InstantMix returns 200 empty list
	for _, ep := range []string{
		"/Artists/InstantMix?Name=NoSuchArtistEver",
		"/MusicGenres/InstantMix?Name=NoSuchGenreEver",
	} {
		if w := doReq(env.router, http.MethodGet, ep, ""); w.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200 empty, got %d", ep, w.Code)
		}
	}

	// Image index swap (targetExists > 0) and move to unused index (targetExists == 0) + invalid index 400
	imgItemID := guid.New()
	_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: imgItemID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", Name: "ImgSwap",
	})
	_, _ = env.store.Writer.ExecContext(ctx,
		`INSERT INTO item_images (item_id, image_type, image_index, path, tag, width, height) VALUES (?, 'Backdrop', 0, '/a.jpg', 'ta', 10, 10), (?, 'Backdrop', 1, '/b.jpg', 'tb', 10, 10)`,
		imgItemID, imgItemID,
	)
	if w := doReq(env.router, http.MethodPost, "/Items/"+imgItemID+"/Images/Backdrop/0/Index?newIndex=1", ""); w.Code != http.StatusNoContent {
		t.Fatalf("swap image index expected 204, got %d", w.Code)
	}
	if w := doReq(env.router, http.MethodPost, "/Items/"+imgItemID+"/Images/Backdrop/1/Index?newIndex=5", ""); w.Code != http.StatusNoContent {
		t.Fatalf("move image index expected 204, got %d", w.Code)
	}
	if w := doReq(env.router, http.MethodPost, "/Items/"+imgItemID+"/Images/Backdrop/-1/Index?newIndex=0", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("negative oldIdx expected 400, got %d", w.Code)
	}
	if w := doReq(env.router, http.MethodPost, "/Items/"+imgItemID+"/Images/Backdrop/0/Index?newIndex=-2", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("negative newIdx expected 400, got %d", w.Code)
	}

	// unescapeCompatPathParam invalid escape fallback & ensureMinimalMediaSourceTx HTTP URL branch
	if got := unescapeCompatPathParam("%ZZbad"); got != "%ZZbad" {
		t.Fatalf("expected invalid percent escape fallback, got %q", got)
	}
	httpItemID := guid.New()
	_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: httpItemID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video",
		Name: "HttpStream", Path: "https://93.184.216.34/live.mp4",
	})
	if err := env.handler.saveSubtitleBytesAndRegisterStream(ctx, httpItemID, "", "", "https://93.184.216.34/live.mp4", "eng", "srt", false, []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), true); err != nil {
		t.Fatalf("saveSubtitleBytesAndRegisterStream HTTP mediaPath failed: %v", err)
	}

	// validateLocalMediaForExtraction branches: missing file (empty array vs 404), symlink to .strm (403)
	wArr := httptest.NewRecorder()
	if _, ok := env.handler.validateLocalMediaForExtraction(ctx, wArr, filepath.Join(libDir, "missing.mkv"), true); ok || wArr.Code != http.StatusOK {
		t.Fatalf("expected empty array 200 on missing file, got ok=%v code=%d", ok, wArr.Code)
	}
	wNF := httptest.NewRecorder()
	if _, ok := env.handler.validateLocalMediaForExtraction(ctx, wNF, filepath.Join(libDir, "missing.mkv"), false); ok || wNF.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing file, got ok=%v code=%d", ok, wNF.Code)
	}
	realStrm := filepath.Join(libDir, "target.strm")
	_ = os.WriteFile(realStrm, []byte("https://93.184.216.34/v.mp4"), 0o644)
	mkvToStrm := filepath.Join(libDir, "disguised.mkv")
	_ = os.Symlink(realStrm, mkvToStrm)
	wStrmLink := httptest.NewRecorder()
	if _, ok := env.handler.validateLocalMediaForExtraction(ctx, wStrmLink, mkvToStrm, false); ok || wStrmLink.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on symlink pointing to .strm, got ok=%v code=%d", ok, wStrmLink.Code)
	}
	outsideFile := filepath.Join(t.TempDir(), "outside.mkv")
	_ = os.WriteFile(outsideFile, []byte("OUT"), 0o644)
	wOutExt := httptest.NewRecorder()
	if _, ok := env.handler.validateLocalMediaForExtraction(ctx, wOutExt, outsideFile, false); ok || wOutExt.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on outside file in validateLocalMediaForExtraction, got ok=%v code=%d", ok, wOutExt.Code)
	}
	wDirExt := httptest.NewRecorder()
	if _, ok := env.handler.validateLocalMediaForExtraction(ctx, wDirExt, libDir, false); ok || wDirExt.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on directory in validateLocalMediaForExtraction, got ok=%v code=%d", ok, wDirExt.Code)
	}
	validVid := filepath.Join(libDir, "valid.mkv")
	_ = os.WriteFile(validVid, []byte("MKV"), 0o644)
	wValidExt := httptest.NewRecorder()
	if gotReal, ok := env.handler.validateLocalMediaForExtraction(ctx, wValidExt, validVid, false); !ok || gotReal == "" {
		t.Fatalf("expected ok=true for valid library file, got ok=%v real=%q", ok, gotReal)
	}

	// handleItemFile edge cases: symlink to .strm (403), outside library root (403), missing on disk (404), empty path (404)
	for _, tc := range []struct {
		path string
		want int
	}{
		{mkvToStrm, http.StatusForbidden},
		{outsideFile, http.StatusForbidden},
		{filepath.Join(libDir, "no-such-file.mkv"), http.StatusNotFound},
		{"", http.StatusNotFound},
	} {
		fid := guid.New()
		_ = env.repo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID: fid, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "F", Path: tc.path,
		})
		if w := doReq(env.router, http.MethodGet, "/Items/"+fid+"/File", ""); w.Code != tc.want {
			t.Fatalf("GET /Items/%s/File (path=%q) got %d, want %d", fid, tc.path, w.Code, tc.want)
		}
	}

	// Nested directory in removeUnsharedManagedImagesInDir
	nestedDir := filepath.Join(t.TempDir(), "sub")
	_ = os.MkdirAll(nestedDir, 0o755)
	_ = os.WriteFile(filepath.Join(nestedDir, "orphan.jpg"), []byte("x"), 0o644)
	env.handler.removeUnsharedManagedImagesInDir(ctx, guid.New(), filepath.Dir(nestedDir))

	// resolveImageCaller branches on Handler without UserIDFromCtx + scanner==nil image upload
	userRepo := sqlite.NewUserRepo(env.store)
	authSvc := auth.NewService(userRepo, env.cfg)
	env.handler.SetUserRepo(userRepo)

	hImg := New(env.repo, nil, env.imaging, env.reg, env.store, env.cfg)
	hImg.SetUserRepo(userRepo)
	rImg := hImg.BuildRouter(AuthFuncs{})

	// Upload PNG image when scanner==nil (writes to DataDir/metadata/images/<id>/primary_0.png)
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00}
	reqUpImg := httptest.NewRequest(http.MethodPost, "/Items/"+imgItemID+"/Images/Primary", bytes.NewReader(pngBytes))
	reqUpImg.Header.Set("Content-Type", "image/png")
	wUpImg := httptest.NewRecorder()
	rImg.ServeHTTP(wUpImg, reqUpImg)
	if wUpImg.Code != http.StatusNoContent {
		t.Fatalf("upload image without scanner expected 204, got %d %s", wUpImg.Code, wUpImg.Body.String())
	}

	imgUser, _ := authSvc.CreateUser(ctx, "imgu", "pass1234", false)
	imgLogin, _ := authSvc.AuthenticateByName(ctx, "imgu", "pass1234", "", auth.ClientInfo{DeviceID: "img-dev"})
	rawKeyTok := "ak-img-test-raw-tok"
	if err := userRepo.CreateAPIKey(ctx, &sqlite.APIKeyRecord{KeyID: guid.New(), Token: rawKeyTok, AppName: "TestApp"}); err != nil {
		t.Fatal(err)
	}

	// 1) IsAPIKey in AuthContext
	rAKCtx := httptest.NewRequest(http.MethodGet, "/", nil)
	rAKCtx = rAKCtx.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{IsAPIKey: true}))
	if _, authed, denied := hImg.resolveImageCaller(rAKCtx); !authed || denied {
		t.Fatalf("expected authed=true denied=false for IsAPIKey AuthContext")
	}
	// 2) APIKey via query ?api_key=...
	rAKQuery := httptest.NewRequest(http.MethodGet, "/?api_key="+rawKeyTok, nil)
	if _, authed, denied := hImg.resolveImageCaller(rAKQuery); !authed || denied {
		t.Fatalf("expected authed=true denied=false for APIKey token")
	}
	// 3) AccessToken via X-Emby-Token
	rAT := httptest.NewRequest(http.MethodGet, "/", nil)
	rAT.RemoteAddr = "127.0.0.1:5555"
	rAT.Header.Set("X-Emby-Token", imgLogin.AccessToken)
	if _, authed, denied := hImg.resolveImageCaller(rAT); !authed || denied {
		t.Fatalf("expected authed=true for valid AccessToken")
	}
	// 4) Query /Artists/InstantMix?Id=<trackID> under non-admin AllowedTags policy + CollectionProviderItems + cross-user UserId=403
	tagPol := sqlite.DefaultUserPolicy(false)
	tagPol.AllowedTags = []string{"keep-mix"}
	_ = userRepo.UpdateUserPolicy(ctx, imgUser.ID, tagPol)
	imgUser.Policy = tagPol
	_ = env.repo.ReplaceItemTaxonomies(ctx, trackID, "tag", []string{"keep-mix"})
	rMixID := httptest.NewRequest(http.MethodGet, "/Artists/InstantMix?Id="+trackID+"&Limit=1", nil)
	rMixID = rMixID.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: imgUser}))
	wMixID := httptest.NewRecorder()
	rImg.ServeHTTP(wMixID, rMixID)
	if wMixID.Code != http.StatusOK {
		t.Fatalf("GET /Artists/InstantMix?Id= post-filter got %d %s", wMixID.Code, wMixID.Body.String())
	}
	// Non-BoxSet on /Collections/{Id}/ProviderItems -> 404; BoxSet with AllowedTags -> 200
	if wNonBS := doReq(rImg, http.MethodGet, "/Collections/"+trackID+"/ProviderItems", ""); wNonBS.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on non-BoxSet ProviderItems, got %d", wNonBS.Code)
	}
	boxRec, _ := env.repo.CreateCollection(ctx, "TaggedBox", "", []string{trackID})
	_ = env.repo.ReplaceItemTaxonomies(ctx, boxRec.ID, "tag", []string{"keep-mix"})
	rBox := httptest.NewRequest(http.MethodGet, "/Collections/"+boxRec.ID+"/ProviderItems?StartIndex=0&Limit=5", nil)
	rBox = rBox.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: imgUser}))
	wBox := httptest.NewRecorder()
	rImg.ServeHTTP(wBox, rBox)
	if wBox.Code != http.StatusOK {
		t.Fatalf("GET /Collections/%s/ProviderItems got %d %s", boxRec.ID, wBox.Code, wBox.Body.String())
	}
	for _, ep := range []string{
		"/Items/" + trackID + "/LocalTrailers?UserId=" + guid.New(),
		"/Items/" + trackID + "/SpecialFeatures?UserId=" + guid.New(),
		"/Items/" + trackID + "/ThemeSongs?UserId=" + guid.New(),
	} {
		r := httptest.NewRequest(http.MethodGet, ep, nil)
		r = r.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: imgUser}))
		w := httptest.NewRecorder()
		rImg.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on cross-user %s, got %d", ep, w.Code)
		}
	}

	// 5) Disabled user on WAN when global remote access disabled
	disableRemote := false
	env.cfg.Update(func(c *config.Config) { c.EnableRemoteAccessGlobal = &disableRemote })
	disPol := imgUser.Policy
	disPol.IsDisabled = true
	_ = userRepo.UpdateUserPolicy(ctx, imgUser.ID, disPol)
	rWAN := httptest.NewRequest(http.MethodGet, "/", nil)
	rWAN.RemoteAddr = "8.8.8.8:5555"
	rWAN.Header.Set("X-Emby-Token", imgLogin.AccessToken)
	if _, authed, denied := hImg.resolveImageCaller(rWAN); authed || !denied {
		t.Fatalf("expected authed=false denied=true for disabled user on WAN with remote access disabled")
	}
	rWANAnon := httptest.NewRequest(http.MethodGet, "/", nil)
	rWANAnon.RemoteAddr = "8.8.8.8:5555"
	if _, authed, denied := hImg.resolveImageCaller(rWANAnon); authed || !denied {
		t.Fatalf("expected authed=false denied=true for anonymous WAN with remote access disabled")
	}
	// 6) UserIDFromCtx with unknown user vs nil userRepo
	hCtxUID := New(env.repo, env.scanner, env.imaging, env.reg, env.store, env.cfg)
	hCtxUID.SetUserRepo(userRepo)
	_ = hCtxUID.BuildRouter(AuthFuncs{UserIDFromCtx: func(context.Context) string { return guid.New() }})
	if _, authed, denied := hCtxUID.resolveImageCaller(rWANAnon); authed || !denied {
		t.Fatalf("expected authed=false denied=true for unknown UserIDFromCtx on WAN")
	}
	hNoUR := New(env.repo, env.scanner, env.imaging, env.reg, env.store, env.cfg)
	_ = hNoUR.BuildRouter(AuthFuncs{UserIDFromCtx: func(context.Context) string { return guid.New() }})
	if _, authed, denied := hNoUR.resolveImageCaller(rWANAnon); authed || !denied {
		t.Fatalf("expected authed=false denied=true for no-userRepo UserIDFromCtx on WAN")
	}

	// 7) Closed-DB fail-closed 500 on InstantMix, PersonCredits, AudioBooks/NextUp, Channels/Items/Latest, Shows/Upcoming & extras routes
	_ = env.store.Close()
	adminAC := &middleware.AuthContext{IsAPIKey: true}
	for _, ep := range []string{
		"/Artists/InstantMix?Id=" + trackID,
		"/Artists/InstantMix?Ids=" + artistID,
		"/MusicGenres/InstantMix?Ids=" + genreID,
		"/Persons/" + artistID + "/Credits",
		"/AudioBooks/NextUp",
		"/Channels/Items/Latest?ChannelIds=ch1,ch2",
		"/Shows/Upcoming",
		"/Collections/" + boxRec.ID + "/ProviderItems",
		"/Items/" + trackID + "/LocalTrailers",
		"/Items/" + trackID + "/SpecialFeatures",
		"/Items/" + trackID + "/ThemeSongs",
	} {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req = req.WithContext(middleware.WithAuthContext(ctx, adminAC))
		rec := httptest.NewRecorder()
		rImg.ServeHTTP(rec, req)
		if rec.Code < 400 {
			t.Fatalf("expected error on closed DB %s, got %d", ep, rec.Code)
		}
	}

	// 8) Nil-repo / nil-cfg defensive branches
	if isItemFieldLocked(nil, "Name") || (*Handler)(nil).isManagedImageStillReferenced(ctx, "/a.jpg") {
		t.Fatal("expected false on nil guards")
	}
	hNil := New(nil, nil, nil, nil, nil, nil)
	if !hNil.isGlobalRemoteAccessEnabled() {
		t.Fatal("expected nil cfg isGlobalRemoteAccessEnabled=true")
	}
	rNil := hNil.BuildRouter(AuthFuncs{})
	for _, ep := range []string{
		"/Items/" + trackID + "/LocalTrailers",
		"/Items/" + trackID + "/SpecialFeatures",
		"/Items/" + trackID + "/ThemeSongs",
		"/Items/" + trackID + "/ThemeVideos",
		"/Items/" + trackID + "/ThemeMedia",
	} {
		if w := doReq(rNil, http.MethodGet, ep, ""); w.Code != http.StatusOK {
			t.Fatalf("nil-repo %s got %d", ep, w.Code)
		}
	}
}

