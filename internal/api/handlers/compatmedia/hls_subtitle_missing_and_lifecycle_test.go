package compatmedia

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestValidateLocalMediaAndDynamicHLSStrmSymlinkContainment(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "hls_strm_sec.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	cfg, err := config.Load(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	libDir := filepath.Join(tmpDir, "lib")
	outsideDir := filepath.Join(tmpDir, "outside")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, nil, nil, st, cfg)
	defer h.Close()
	tcMgr := transcode.NewManager(cfg)
	defer tcMgr.Close()
	h.SetTranscodeManager(tcMgr)
	router := h.BuildRouter(AuthFuncs{})

	// Setup files and symlinks
	validStrm := filepath.Join(libDir, "good.strm")
	outsideStrm := filepath.Join(outsideDir, "secret.strm")
	escapingStrmLink := filepath.Join(libDir, "escape.strm")
	outsideTarget := filepath.Join(outsideDir, "secret.mkv")
	escapingVidLink := filepath.Join(libDir, "escape.mkv")
	insideJSON := filepath.Join(libDir, "config.json")
	strmToNonStrm := filepath.Join(libDir, "disguised.strm")
	dirAsStrm := filepath.Join(libDir, "dir.strm")
	validVid := filepath.Join(libDir, "valid.mkv")

	for _, f := range []struct {
		path string
		body string
	}{
		{validStrm, "https://93.184.216.34/stream.mp4\n"},
		{outsideStrm, "https://93.184.216.34/secret.mp4\n"},
		{outsideTarget, "SECRET"},
		{insideJSON, `{"secret":true}`},
		{validVid, "VIDEO"},
	} {
		if err := os.WriteFile(f.path, []byte(f.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideStrm, escapingStrmLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, escapingVidLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(insideJSON, strmToNonStrm); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirAsStrm, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Direct validateLocalMediaForExtraction tests for HTTP URLs & .strm containment
	wHTTP := httptest.NewRecorder()
	if got, ok := h.validateLocalMediaForExtraction(ctx, wHTTP, "https://93.184.216.34/live.m3u8", false); !ok || got != "https://93.184.216.34/live.m3u8" {
		t.Fatalf("expected HTTP URL pass-through, got ok=%v path=%q", ok, got)
	}
	wGoodStrm := httptest.NewRecorder()
	if got, ok := h.validateLocalMediaForExtraction(ctx, wGoodStrm, validStrm, false); !ok || got == "" {
		t.Fatalf("expected valid in-root .strm to pass, got ok=%v code=%d", ok, wGoodStrm.Code)
	}
	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{"escaping_strm_symlink", escapingStrmLink, http.StatusForbidden},
		{"strm_symlink_to_json", strmToNonStrm, http.StatusForbidden},
		{"strm_is_directory", dirAsStrm, http.StatusForbidden},
		{"missing_strm", filepath.Join(libDir, "missing.strm"), http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		if _, ok := h.validateLocalMediaForExtraction(ctx, w, tc.path, false); ok || w.Code != tc.want {
			t.Fatalf("%s: expected ok=false code=%d, got ok=%v code=%d", tc.name, tc.want, ok, w.Code)
		}
	}

	// 2. serveCompatDynamicHLSSegment must route through validateLocalMediaForExtraction!
	escVidItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "EscVid", Path: escapingVidLink}
	escStrmItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", IsStrm: true, Name: "EscStrm", Path: escapingStrmLink}
	okVidItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "OkVid", Path: validVid}
	for _, rec := range []*sqlite.ItemRecord{escVidItem, escStrmItem, okVidItem} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	for _, urlPath := range []string{
		"/Videos/" + escVidItem.ID + "/hls/main/init.mp4",
		"/Audio/" + escVidItem.ID + "/hls1/main/init.mp4",
		"/Videos/" + escStrmItem.ID + "/hls/main/init.mp4",
	} {
		req := httptest.NewRequest(http.MethodHead, urlPath, nil)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("HEAD %s: expected 403 for escaping symlink, got %d (%s)", urlPath, rr.Code, rr.Body.String())
		}
	}

	reqOK := httptest.NewRequest(http.MethodHead, "/Videos/"+okVidItem.ID+"/hls/main/init.mp4", nil)
	rrOK := httptest.NewRecorder()
	router.ServeHTTP(rrOK, reqOK)
	if rrOK.Code != http.StatusOK {
		t.Fatalf("HEAD valid video HLS init.mp4: expected 200, got %d (%s)", rrOK.Code, rrOK.Body.String())
	}
}

func TestHandleUploadSubtitleCreatesMinimalMediaSourceAndCleansUpOnDBError(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "upload_sub.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	cfg, err := config.Load(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	libDir := filepath.Join(tmpDir, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	vidPath := filepath.Join(libDir, "alone.mkv")
	if err := os.WriteFile(vidPath, []byte("MKV"), 0o600); err != nil {
		t.Fatal(err)
	}
	item := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Alone", Path: vidPath,
	}
	if err := repo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, nil, nil, st, cfg)
	defer h.Close()
	router := h.BuildRouter(AuthFuncs{})

	srtB64 := base64.StdEncoding.EncodeToString([]byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"))

	// 1. Item has NO item_media_sources row -> handleUploadSubtitle creates minimal source & inserts stream (204).
	body := `{"Language":"en","Format":"srt","Data":"` + srtB64 + `"}`
	req := httptest.NewRequest(http.MethodPost, "/Videos/"+item.ID+"/Subtitles?MediaSourceId="+item.ID, strings.NewReader(body))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("expected 204 uploading subtitle without pre-existing media source, got %d: %s", rr.Code, rr.Body.String())
	}

	var msCount, streamCount int
	if err := st.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_sources WHERE item_id = ?`, item.ID).Scan(&msCount); err != nil || msCount != 1 {
		t.Fatalf("expected 1 item_media_sources row created, got %d (err=%v)", msCount, err)
	}
	if err := st.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_streams WHERE item_id = ? AND is_external = 1`, item.ID).Scan(&streamCount); err != nil || streamCount != 1 {
		t.Fatalf("expected 1 external subtitle stream row created, got %d (err=%v)", streamCount, err)
	}
	enDest := filepath.Join(libDir, "alone.en.srt")
	if _, err := os.Stat(enDest); err != nil {
		t.Fatalf("expected uploaded subtitle file %s to exist: %v", enDest, err)
	}

	// 2. Simulate DB error on INSERT/UPDATE into item_media_streams via SQLite trigger.
	if _, err := st.Writer.ExecContext(ctx, `
		CREATE TRIGGER fail_sub_insert BEFORE INSERT ON item_media_streams
		BEGIN SELECT RAISE(ABORT, 'simulated db error'); END;
		CREATE TRIGGER fail_sub_update BEFORE UPDATE ON item_media_streams
		BEGIN SELECT RAISE(ABORT, 'simulated db error'); END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	// 2a. Brand-new subtitle file ("fr") -> DB fails with 500 AND newly written destPath is removed!
	frDest := filepath.Join(libDir, "alone.fr.srt")
	reqFR := httptest.NewRequest(http.MethodPost, "/Videos/"+item.ID+"/Subtitles", strings.NewReader(`{"Language":"fr","Format":"srt","Data":"`+srtB64+`"}`))
	rrFR := httptest.NewRecorder()
	router.ServeHTTP(rrFR, reqFR)
	if rrFR.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on simulated DB error (fr), got %d", rrFR.Code)
	}
	if _, err := os.Stat(frDest); !os.IsNotExist(err) {
		t.Fatalf("expected newly created %s to be cleaned up after DB error, stat err=%v", frDest, err)
	}

	// 2b. Pre-existing subtitle file ("en") -> DB fails with 500 AND pre-existing file is NOT deleted!
	reqEN2 := httptest.NewRequest(http.MethodPost, "/Videos/"+item.ID+"/Subtitles", strings.NewReader(`{"Language":"en","Format":"srt","Data":"`+srtB64+`"}`))
	rrEN2 := httptest.NewRecorder()
	router.ServeHTTP(rrEN2, reqEN2)
	if rrEN2.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on simulated DB error (en overwrite), got %d", rrEN2.Code)
	}
	if _, err := os.Stat(enDest); err != nil {
		t.Fatalf("expected pre-existing %s to NOT be removed on DB error, stat err=%v", enDest, err)
	}
}

type blockingMetaProvider struct {
	started   chan struct{}
	cancelled atomic.Int32
}

func (b *blockingMetaProvider) Manifest() plugins.Manifest {
	return plugins.Manifest{ID: "mock.blocking", Name: "MockBlocking", Enabled: true, Kinds: []plugins.Kind{plugins.KindMetadata}}
}

func (b *blockingMetaProvider) Configure(_ map[string]any) error { return nil }

func (b *blockingMetaProvider) FetchMetadata(ctx context.Context, _ plugins.MediaQuery) (*plugins.MetadataResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	b.cancelled.Add(1)
	return nil, ctx.Err()
}

func TestEpisodeGroupAsyncRefreshLifecycleAndClose(t *testing.T) {
	// 1. Struct-literal Handler lazy initialization + per-series cancellation + Close()
	lit := &Handler{}
	ctx1, done1, ok1 := lit.startEpisodeGroupRefresh("series-1", time.Minute)
	if !ok1 {
		t.Fatalf("expected startEpisodeGroupRefresh ok on struct literal")
	}
	ctx2, done2, ok2 := lit.startEpisodeGroupRefresh("series-1", time.Minute)
	if !ok2 {
		t.Fatalf("expected second startEpisodeGroupRefresh ok")
	}
	// Starting a second refresh for the same series cancels the first immediately.
	select {
	case <-ctx1.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected prior refresh ctx1 to be cancelled when new refresh started for same series")
	}
	done1()

	// Calling Close() cancels ctx2 and waits until done2() is called.
	closedCh := make(chan struct{})
	go func() {
		lit.Close()
		close(closedCh)
	}()
	select {
	case <-ctx2.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected Close() to cancel in-flight ctx2")
	}
	done2()
	select {
	case <-closedCh:
	case <-time.After(time.Second):
		t.Fatalf("expected Close() to return once bgWG reaches 0")
	}
	if _, _, okAfter := lit.startEpisodeGroupRefresh("series-1", time.Minute); okAfter {
		t.Fatalf("expected startEpisodeGroupRefresh to reject new refreshes after Close()")
	}

	// 2. End-to-end POST /Items/{Id}/EpisodeGroup with >40 episodes launches tracked async goroutine cancelled by Close().
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "eg_async.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	cfg, err := config.Load(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "TV", "tvshows", []string{tmpDir})
	if err != nil {
		t.Fatal(err)
	}
	series := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", IsFolder: true, Name: "Big Show",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"Tmdb": "12345"}},
	}
	if err := repo.UpsertItem(ctx, series); err != nil {
		t.Fatal(err)
	}
	season := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Season", IsFolder: true, Name: "S1"}
	if err := repo.UpsertItem(ctx, season); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= asyncRefreshThreshold+2; i++ {
		ep := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID,
			Type: "Episode", MediaType: "Video", Name: "Ep",
		}
		if err := repo.UpsertItem(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	reg := plugins.NewRegistry()
	prov := &blockingMetaProvider{started: make(chan struct{}, 4)}
	reg.Register(prov)
	sc := scanner.New(repo, reg, nil, cfg)

	h := New(repo, sc, nil, nil, st, cfg)
	router := h.BuildRouter(AuthFuncs{})

	req := httptest.NewRequest(http.MethodPost, "/Items/"+series.ID+"/EpisodeGroup", strings.NewReader(`{"group_id":"grp_abc","refresh_children":true}`))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST EpisodeGroup: want 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["async"] != true {
		t.Fatalf("expected async=true for >%d children, got %+v", asyncRefreshThreshold, resp)
	}

	select {
	case <-prov.started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for async episode group refresh to start")
	}

	// Close() must cancel the background refresh and wait cleanly for it to exit.
	h.Close()
	if prov.cancelled.Load() == 0 {
		t.Fatalf("expected async episode group refresh context to be cancelled by Close()")
	}
}

func TestCollectionMissingExemptsCollectionsLibraryWithPolicy(t *testing.T) {
	ctx := context.Background()
	_, router, st, repo, userRepo := setupMissingTestHandler(t)

	recA, err := repo.CreateLibrary(ctx, "Movies A", "movies", []string{"/media/a"})
	if err != nil {
		t.Fatal(err)
	}
	recB, err := repo.CreateLibrary(ctx, "Movies B", "movies", []string{"/media/b"})
	if err != nil {
		t.Fatal(err)
	}
	recC, err := repo.CreateLibrary(ctx, "Movies C", "movies", []string{"/media/c"})
	if err != nil {
		t.Fatal(err)
	}
	libA, libB, libC := recA.ID, recB.ID, recC.ID
	now := time.Now().Unix()

	boxID := guid.Normalize("box-collections-virt")
	rBoxID := guid.Normalize("box-collections-rated-r")
	_, err = st.Writer.ExecContext(ctx, `
		INSERT INTO items (id, library_id, type, is_folder, name, sort_name, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified)
		VALUES (?, 'collections', 'BoxSet', 1, 'Virtual Saga', 'Virtual Saga', 'PG', ?, 'etag', '{}', ?, ?),
		       (?, 'collections', 'BoxSet', 1, 'Adult Saga', 'Adult Saga', 'R', ?, 'etag', '{}', ?, ?)`,
		boxID, sqlite.ParseParentalRatingValue("PG"), now, now,
		rBoxID, sqlite.ParseParentalRatingValue("R"), now, now,
	)
	if err != nil {
		t.Fatal(err)
	}

	m1 := guid.Normalize("coll-m1")
	m3 := guid.Normalize("coll-m3")
	m4 := guid.Normalize("coll-m4")
	for _, m := range []struct {
		id  string
		lib string
		idx int
	}{
		{m1, libA, 1},
		{m3, libA, 3},
		{m4, libB, 4},
	} {
		if _, err := st.Writer.ExecContext(ctx, `
			INSERT INTO items (id, library_id, type, media_type, name, sort_name, index_number, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified)
			VALUES (?, ?, 'Movie', 'Video', 'Part', 'Part', ?, 'PG', ?, 'etag', '{}', ?, ?)`,
			m.id, m.lib, m.idx, sqlite.ParseParentalRatingValue("PG"), now, now,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.AddItemsToContainer(ctx, boxID, []string{m1, m3, m4}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AddItemsToContainer(ctx, rBoxID, []string{m1}, false); err != nil {
		t.Fatal(err)
	}

	// User A: restricted to libA only. Must be allowed to query BoxSet in 'collections' library!
	polA := sqlite.DefaultUserPolicy(false)
	polA.EnableAllFolders = false
	polA.EnabledFolders = []string{libA}
	maxPG := sqlite.ParseParentalRatingValue("PG")
	polA.MaxParentalRating = &maxPG
	userA := &sqlite.UserRecord{ID: guid.Normalize("user-lib-a"), Name: "userA", IsAdmin: false, Policy: polA}
	if err := userRepo.CreateUser(ctx, userA); err != nil {
		t.Fatal(err)
	}

	// User C: restricted to libC only (no accessible children in boxID) -> 403 via IsItemBlockedByPolicy!
	polC := sqlite.DefaultUserPolicy(false)
	polC.EnableAllFolders = false
	polC.EnabledFolders = []string{libC}
	userC := &sqlite.UserRecord{ID: guid.Normalize("user-lib-c"), Name: "userC", IsAdmin: false, Policy: polC}
	if err := userRepo.CreateUser(ctx, userC); err != nil {
		t.Fatal(err)
	}

	reqA := httptest.NewRequest(http.MethodGet, "/Collections/"+boxID+"/Missing", nil)
	reqA = reqA.WithContext(middleware.WithAuthContext(reqA.Context(), &middleware.AuthContext{User: userA}))
	rrA := httptest.NewRecorder()
	router.ServeHTTP(rrA, reqA)
	if rrA.Code != http.StatusOK {
		t.Fatalf("expected 200 for folder-scoped user on 'collections' BoxSet, got %d: %s", rrA.Code, rrA.Body.String())
	}
	var resA dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rrA.Body.Bytes(), &resA); err != nil {
		t.Fatal(err)
	}
	if resA.TotalRecordCount != 1 || len(resA.Items) != 1 || *resA.Items[0].IndexNumber != 2 {
		t.Fatalf("expected only Part 2 missing for userA, got %+v", resA)
	}

	// R-rated BoxSet blocked by parental policy -> 403
	reqAR := httptest.NewRequest(http.MethodGet, "/Collections/"+rBoxID+"/Missing", nil)
	reqAR = reqAR.WithContext(middleware.WithAuthContext(reqAR.Context(), &middleware.AuthContext{User: userA}))
	rrAR := httptest.NewRecorder()
	router.ServeHTTP(rrAR, reqAR)
	if rrAR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for PG user on R-rated BoxSet, got %d", rrAR.Code)
	}

	// User C has no permitted children in boxID -> 403
	reqC := httptest.NewRequest(http.MethodGet, "/Collections/"+boxID+"/Missing", nil)
	reqC = reqC.WithContext(middleware.WithAuthContext(reqC.Context(), &middleware.AuthContext{User: userC}))
	rrC := httptest.NewRecorder()
	router.ServeHTTP(rrC, reqC)
	if rrC.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for userC with no accessible BoxSet children, got %d", rrC.Code)
	}
}

func TestShowsMissingAndEncodingSQLPolicyPushdown(t *testing.T) {
	ctx := context.Background()
	_, router, st, repo, userRepo := setupMissingTestHandler(t)

	recTV, err := repo.CreateLibrary(ctx, "TV", "tvshows", []string{"/media/tv"})
	if err != nil {
		t.Fatal(err)
	}
	recLive, err := repo.CreateLibrary(ctx, "LiveTV", "livetv", []string{"/media/live"})
	if err != nil {
		t.Fatal(err)
	}
	libTV, libLive := recTV.ID, recLive.ID
	now := time.Now().Unix()

	// Series 1: PG with allowed tag "kids"; E01 & E03 present -> E02 missing.
	// Series 2: PG with blocked tag "spooky"; E01 & E03 present -> hidden from kid!
	// Series 3: in livetv library -> hidden when EnableLiveTvAccess=false!
	s1 := guid.Normalize("ser-sql-1")
	s2 := guid.Normalize("ser-sql-2")
	s3 := guid.Normalize("ser-sql-3")
	for _, s := range []struct {
		id, lib, name string
	}{
		{s1, libTV, "Kid Show"},
		{s2, libTV, "Spooky Show"},
		{s3, libLive, "Live Show"},
	} {
		if _, err := st.Writer.ExecContext(ctx, `
			INSERT INTO items (id, library_id, type, is_folder, name, sort_name, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified)
			VALUES (?, ?, 'Series', 1, ?, ?, 'PG', ?, 'etag', '{}', ?, ?)`,
			s.id, s.lib, s.name, s.name, sqlite.ParseParentalRatingValue("PG"), now, now,
		); err != nil {
			t.Fatal(err)
		}
		for _, epNum := range []int{1, 3} {
			if _, err := st.Writer.ExecContext(ctx, `
				INSERT INTO items (id, library_id, parent_id, series_id, season_id, type, media_type, name, sort_name, parent_index_number, index_number, official_rating, parental_rating_value, etag, extra_json, date_created, date_modified)
				VALUES (?, ?, ?, ?, ?, 'Episode', 'Video', 'Ep', 'Ep', 1, ?, 'PG', ?, 'etag', '{}', ?, ?)`,
				guid.New(), s.lib, s.id, s.id, s.id, epNum, sqlite.ParseParentalRatingValue("PG"), now, now,
			); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = repo.ReplaceItemTaxonomies(ctx, s1, "tag", []string{"kids"})
	_ = repo.ReplaceItemTaxonomies(ctx, s2, "tag", []string{"kids", "spooky"})
	_ = repo.ReplaceItemTaxonomies(ctx, s3, "tag", []string{"kids"})

	kidPol := sqlite.DefaultUserPolicy(false)
	kidPol.EnableAllFolders = true
	kidPol.EnableLiveTvAccess = false
	kidPol.AllowedTags = []string{"kids"}
	kidPol.BlockedTags = []string{"spooky"}
	kid := &sqlite.UserRecord{ID: guid.Normalize("kid-sql"), Name: "kid-sql", IsAdmin: false, Policy: kidPol}
	if err := userRepo.CreateUser(ctx, kid); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/Shows/Missing", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: kid}))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /Shows/Missing: want 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var res dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.TotalRecordCount != 1 || len(res.Items) != 1 || res.Items[0].SeriesId != s1 || *res.Items[0].IndexNumber != 2 {
		t.Fatalf("expected only Kid Show E02 missing (Spooky & LiveTV filtered in SQL), got %+v", res)
	}
}

func TestInstantMixByQuerySnakeCaseAndForbiddenCrowding(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "instant_mix_reg.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(tmpDir)

	libAllowed, err := repo.CreateLibrary(ctx, "Allowed Music", "music", []string{filepath.Join(tmpDir, "music_ok")})
	if err != nil {
		t.Fatal(err)
	}
	libForbidden, err := repo.CreateLibrary(ctx, "Forbidden Music", "music", []string{filepath.Join(tmpDir, "music_forb")})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Standalone/compilation Audio tracks with album_artist and artists in extra_json (no MusicArtist row).
	standaloneTrack := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Audio", MediaType: "Audio", Name: "Standalone Track",
		Extra: sqlite.ItemExtra{
			AlbumArtist: "Solo Synth",
			Artists:     []string{"Solo Synth", "Guest Vocalist"},
		},
	}
	compilationTrack := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Audio", MediaType: "Audio", Name: "Compilation Track",
		Extra: sqlite.ItemExtra{
			AlbumArtist: "Various Artists",
			Artists:     []string{"Another Act", "Featured Artist"},
		},
	}
	if err := repo.UpsertItem(ctx, standaloneTrack); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertItem(ctx, compilationTrack); err != nil {
		t.Fatal(err)
	}

	// 2. Crowding test: insert 320 matching tracks in libForbidden (> candidateCap=300 for Limit=10)
	// before inserting 1 accessible track in libAllowed for the same artist & genre.
	crowdedExtra, _ := json.Marshal(sqlite.ItemExtra{
		AlbumArtist: "Crowded Artist",
		Artists:     []string{"Crowded Artist"},
	})
	indieTaxID := guid.New()
	now := time.Now().Unix()
	tx, err := st.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO taxonomies (id, kind, name, sort_name) VALUES (?, 'genre', 'Indie', 'indie')`, indieTaxID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	for i := 0; i < 320; i++ {
		tid := guid.New()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO items (id, library_id, parent_id, type, media_type, name, sort_name, etag, extra_json, date_created, date_modified)
			VALUES (?, ?, ?, 'Audio', 'Audio', 'Forbidden Crowder', 'forbidden crowder', 'etag', ?, ?, ?)`,
			tid, libForbidden.ID, libForbidden.ID, string(crowdedExtra), now, now,
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO item_taxonomies (item_id, taxonomy_id) VALUES (?, ?)`, tid, indieTaxID); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	accessibleCrowdedTrack := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Audio", MediaType: "Audio", Name: "Accessible Indie Track",
		Extra: sqlite.ItemExtra{
			AlbumArtist: "Crowded Artist",
			Artists:     []string{"Crowded Artist"},
		},
	}
	if err := repo.UpsertItem(ctx, accessibleCrowdedTrack); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceItemTaxonomies(ctx, accessibleCrowdedTrack.ID, "genre", []string{"Indie"}); err != nil {
		t.Fatal(err)
	}

	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableAllFolders = false
	pol.EnabledFolders = []string{libAllowed.ID}
	viewer := &sqlite.UserRecord{ID: guid.Normalize("mix-viewer"), Name: "viewer", IsAdmin: false, Policy: pol}
	if err := userRepo.CreateUser(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, nil, nil, st, cfg)
	defer h.Close()
	h.SetUserRepo(userRepo)
	router := h.BuildRouter(AuthFuncs{})

	doMix := func(urlPath string) dto.QueryResult[dto.BaseItemDto] {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, urlPath, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: viewer}))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: want 200, got %d: %s", urlPath, rr.Code, rr.Body.String())
		}
		var out dto.QueryResult[dto.BaseItemDto]
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", urlPath, err)
		}
		return out
	}

	// Verify album_artist match for standalone track
	resAlbumArtist := doMix("/Artists/InstantMix?Name=Solo%20Synth")
	if len(resAlbumArtist.Items) != 1 || resAlbumArtist.Items[0].Id != standaloneTrack.ID {
		t.Fatalf("expected standaloneTrack via album_artist, got %+v", resAlbumArtist)
	}

	// Verify artists array match for compilation track
	resArtists := doMix("/Artists/InstantMix?Name=Featured%20Artist")
	if len(resArtists.Items) != 1 || resArtists.Items[0].Id != compilationTrack.ID {
		t.Fatalf("expected compilationTrack via artists array, got %+v", resArtists)
	}

	// Verify forbidden library tracks cannot crowd out accessible artist track
	resCrowdedArtist := doMix("/Artists/InstantMix?Name=Crowded%20Artist&Limit=10")
	if len(resCrowdedArtist.Items) != 1 || resCrowdedArtist.Items[0].Id != accessibleCrowdedTrack.ID {
		t.Fatalf("expected accessibleCrowdedTrack not crowded out by forbidden library, got %+v", resCrowdedArtist)
	}

	// Verify forbidden library tracks cannot crowd out accessible genre track
	resCrowdedGenre := doMix("/MusicGenres/InstantMix?Name=Indie&Limit=10")
	if len(resCrowdedGenre.Items) != 1 || resCrowdedGenre.Items[0].Id != accessibleCrowdedTrack.ID {
		t.Fatalf("expected accessibleCrowdedTrack not crowded out by forbidden library on genre mix, got %+v", resCrowdedGenre)
	}
}

func TestUploadSubtitleSingleVersionAndMultiVersionMediaSourceId(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "upload_sub_ms_reg.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(tmpDir)
	libDir := filepath.Join(tmpDir, "movies")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, nil, nil, st, cfg)
	defer h.Close()
	router := h.BuildRouter(AuthFuncs{})

	srtB64 := base64.StdEncoding.EncodeToString([]byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"))
	body := `{"Language":"en","Format":"srt","Data":"` + srtB64 + `"}`

	// Case 1: Single-version movie with 1 existing media source whose ID != item.ID.
	// Uploading with MediaSourceId=<ItemId> must bind to the existing primary media source
	// and keep COUNT(item_media_sources) == 1 (no phantom duplicate row!).
	singlePath := filepath.Join(libDir, "single.mkv")
	if err := os.WriteFile(singlePath, []byte("MKV"), 0o600); err != nil {
		t.Fatal(err)
	}
	singleItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Single", Path: singlePath,
	}
	if err := repo.UpsertItem(ctx, singleItem); err != nil {
		t.Fatal(err)
	}
	primaryMSID := guid.New()
	if _, err := st.Writer.ExecContext(ctx, `
		INSERT INTO item_media_sources (id, item_id, name, path, protocol, is_remote)
		VALUES (?, ?, 'single.mkv', ?, 'File', 0)`,
		primaryMSID, singleItem.ID, singlePath,
	); err != nil {
		t.Fatal(err)
	}

	req1 := httptest.NewRequest(http.MethodPost, "/Videos/"+singleItem.ID+"/Subtitles?MediaSourceId="+singleItem.ID, strings.NewReader(body))
	rr1 := httptest.NewRecorder()
	router.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusNoContent {
		t.Fatalf("single-version upload: want 204, got %d: %s", rr1.Code, rr1.Body.String())
	}

	var msCount int
	if err := st.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_sources WHERE item_id = ?`, singleItem.ID).Scan(&msCount); err != nil || msCount != 1 {
		t.Fatalf("single-version upload: expected COUNT(item_media_sources) == 1, got %d (err=%v)", msCount, err)
	}
	var attachedMSID string
	if err := st.Reader.QueryRowContext(ctx, `SELECT media_source_id FROM item_media_streams WHERE item_id = ? AND is_external = 1 LIMIT 1`, singleItem.ID).Scan(&attachedMSID); err != nil {
		t.Fatalf("single-version upload: query stream: %v", err)
	}
	if attachedMSID != primaryMSID {
		t.Fatalf("single-version upload: expected subtitle attached to existing primary media source %s, got %s", primaryMSID, attachedMSID)
	}

	// Case 2: Multi-version movie (2 existing media sources) with MediaSourceId=<ItemId> -> 400 Bad Request.
	mv1Path := filepath.Join(libDir, "multi-1080p.mkv")
	mv2Path := filepath.Join(libDir, "multi-4k.mkv")
	_ = os.WriteFile(mv1Path, []byte("MKV"), 0o600)
	_ = os.WriteFile(mv2Path, []byte("MKV"), 0o600)
	multiItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Multi", Path: mv1Path,
	}
	if err := repo.UpsertItem(ctx, multiItem); err != nil {
		t.Fatal(err)
	}
	for _, ms := range []struct{ id, name, path string }{
		{guid.New(), "1080p", mv1Path},
		{guid.New(), "4K", mv2Path},
	} {
		if _, err := st.Writer.ExecContext(ctx, `
			INSERT INTO item_media_sources (id, item_id, name, path, protocol, is_remote)
			VALUES (?, ?, ?, ?, 'File', 0)`,
			ms.id, multiItem.ID, ms.name, ms.path,
		); err != nil {
			t.Fatal(err)
		}
	}

	req2 := httptest.NewRequest(http.MethodPost, "/Videos/"+multiItem.ID+"/Subtitles?MediaSourceId="+multiItem.ID, strings.NewReader(body))
	rr2 := httptest.NewRecorder()
	router.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusBadRequest {
		t.Fatalf("multi-version upload with ItemId: want 400, got %d: %s", rr2.Code, rr2.Body.String())
	}
	if err := st.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_sources WHERE item_id = ?`, multiItem.ID).Scan(&msCount); err != nil || msCount != 2 {
		t.Fatalf("multi-version upload: expected COUNT(item_media_sources) == 2, got %d (err=%v)", msCount, err)
	}

	// Case 3: Zero-source movie (COUNT == 0) with MediaSourceId=<ItemId> -> synthesizes 1 minimal source (204).
	zeroPath := filepath.Join(libDir, "zero.mkv")
	_ = os.WriteFile(zeroPath, []byte("MKV"), 0o600)
	zeroItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Zero", Path: zeroPath,
	}
	if err := repo.UpsertItem(ctx, zeroItem); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodPost, "/Videos/"+zeroItem.ID+"/Subtitles?MediaSourceId="+zeroItem.ID, strings.NewReader(body))
	rr3 := httptest.NewRecorder()
	router.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusNoContent {
		t.Fatalf("zero-source upload: want 204, got %d: %s", rr3.Code, rr3.Body.String())
	}
	if err := st.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM item_media_sources WHERE item_id = ?`, zeroItem.ID).Scan(&msCount); err != nil || msCount != 1 {
		t.Fatalf("zero-source upload: expected 1 synthesized media source, got %d (err=%v)", msCount, err)
	}
}
