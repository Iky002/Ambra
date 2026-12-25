package library

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/ambra-media/ambra/internal/core/watcher"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestUserPreferencesViewsLatestCodecs404AndTaxonomies(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	dirA := filepath.Join(tmp, "libA")
	dirB := filepath.Join(tmp, "libB")
	dirC := filepath.Join(tmp, "libC")
	dirNoWatch := filepath.Join(tmp, "nowatch")
	for _, d := range []string{dataDir, dirA, dirB, dirC, dirNoWatch} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	store, err := sqlite.Open(filepath.Join(dataDir, "prefs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(dataDir)

	var watchEvents atomic.Int32
	w, err := watcher.New(func(_ context.Context, _ string, _ []string) {
		watchEvents.Add(1)
	}, watcher.WithDebounce(20*time.Millisecond))
	if err != nil {
		t.Fatalf("watcher.New: %v", err)
	}
	if err := w.Start(ctx); err != nil {
		t.Fatalf("watcher.Start: %v", err)
	}
	defer w.Close()

	libA, _ := repo.CreateLibrary(ctx, "Alpha Movies", "movies", []string{dirA})
	libB, _ := repo.CreateLibrary(ctx, "Beta Shows", "tvshows", []string{dirB})
	libC, _ := repo.CreateLibrary(ctx, "Gamma Anime", "tvshows", []string{dirC})

	userCfg := sqlite.DefaultUserConfig()
	userCfg.OrderedViews = []string{libC.ID, libA.ID}
	userCfg.MyMediaExcludes = []string{libB.ID}
	userCfg.LatestItemsExcludes = []string{libB.ID}
	userCfg.HidePlayedInLatest = true

	user := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "alice",
		IsAdmin: false,
		Policy:  sqlite.DefaultUserPolicy(false),
		Config:  userCfg,
	}
	user.Policy.EnableAllFolders = true
	if err := userRepo.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	admin := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "admin",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}

	mAPlayed := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID,
		Type: "Movie", MediaType: "Video", Name: "Played HEVC", SortName: "played hevc", DateCreated: 300,
	}
	mAUnplayed := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID,
		Type: "Movie", MediaType: "Video", Name: "Unplayed H264", SortName: "unplayed h264", DateCreated: 200,
	}
	mBExcluded := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libB.ID, ParentID: libB.ID,
		Type: "Movie", MediaType: "Video", Name: "Excluded Lib Movie", SortName: "excluded lib movie", DateCreated: 400,
	}
	for _, it := range []*sqlite.ItemRecord{mAPlayed, mAUnplayed, mBExcluded} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, mAPlayed.ID, []sqlite.MediaSourceRecord{
		{ItemID: mAPlayed.ID, Name: "a.mkv", Path: "/a.mkv", Container: "mkv", Streams: []sqlite.MediaStreamRecord{{StreamIndex: 0, StreamType: "Video", Codec: "hevc"}}},
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, mAUnplayed.ID, []sqlite.MediaSourceRecord{
		{ItemID: mAUnplayed.ID, Name: "b.mkv", Path: "/b.mkv", Container: "mkv", Streams: []sqlite.MediaStreamRecord{{StreamIndex: 0, StreamType: "Video", Codec: "h264"}}},
	})
	if _, err := repo.MarkPlayedWithPolicy(ctx, user.ID, mAPlayed.ID, user.Policy); err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, cfg)
	h.SetUserRepo(userRepo)
	h.SetWatcher(w)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doAs := func(u *sqlite.UserRecord, method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewReader([]byte(body)))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Views honors MyMediaExcludes & OrderedViews; IncludeHidden=true includes excluded views.
	recViews := doAs(user, http.MethodGet, "/Users/"+user.ID+"/Views", "")
	if recViews.Code != http.StatusOK {
		t.Fatalf("GET Views status=%d body=%s", recViews.Code, recViews.Body.String())
	}
	var views dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recViews.Body.Bytes(), &views)
	if len(views.Items) != 2 || views.Items[0].Id != libC.ID || views.Items[1].Id != libA.ID {
		t.Fatalf("expected ordered views [libC, libA] excluding libB, got %+v", views.Items)
	}

	recHidden := doAs(user, http.MethodGet, "/Users/"+user.ID+"/Views?IncludeHidden=true", "")
	var hiddenViews dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recHidden.Body.Bytes(), &hiddenViews)
	if len(hiddenViews.Items) != 3 || hiddenViews.Items[0].Id != libC.ID || hiddenViews.Items[1].Id != libA.ID || hiddenViews.Items[2].Id != libB.ID {
		t.Fatalf("expected IncludeHidden views [libC, libA, libB], got %+v", hiddenViews.Items)
	}

	// 2. Latest honors LatestItemsExcludes (without ParentId) and HidePlayedInLatest.
	recLatest := doAs(user, http.MethodGet, "/Users/"+user.ID+"/Items/Latest", "")
	if recLatest.Code != http.StatusOK {
		t.Fatalf("GET Latest status=%d body=%s", recLatest.Code, recLatest.Body.String())
	}
	var latest []dto.BaseItemDto
	_ = json.Unmarshal(recLatest.Body.Bytes(), &latest)
	if len(latest) != 1 || latest[0].Id != mAUnplayed.ID {
		t.Fatalf("expected only mAUnplayed in Latest, got %+v", latest)
	}

	// Explicit IsPlayed=true overrides HidePlayedInLatest=true.
	recLatestWithPlayed := doAs(user, http.MethodGet, "/Users/"+user.ID+"/Items/Latest?IsPlayed=true", "")
	var latestWithPlayed []dto.BaseItemDto
	_ = json.Unmarshal(recLatestWithPlayed.Body.Bytes(), &latestWithPlayed)
	if len(latestWithPlayed) != 2 {
		t.Fatalf("expected 2 items in Latest?IsPlayed=true (still excluding libB), got %+v", latestWithPlayed)
	}

	// Explicit ParentId bypasses LatestItemsExcludes.
	recLatestParent := doAs(user, http.MethodGet, "/Users/"+user.ID+"/Items/Latest?ParentId="+libB.ID, "")
	var latestParent []dto.BaseItemDto
	_ = json.Unmarshal(recLatestParent.Body.Bytes(), &latestParent)
	if len(latestParent) != 1 || latestParent[0].Id != mBExcluded.ID {
		t.Fatalf("expected explicit ParentId=libB to return mBExcluded, got %+v", latestParent)
	}

	// 3. Codecs query param filters by video codec.
	recCodec := doAs(user, http.MethodGet, "/Users/"+user.ID+"/Items?Recursive=true&IncludeItemTypes=Movie&Codecs=hevc", "")
	if recCodec.Code != http.StatusOK {
		t.Fatalf("GET Items?Codecs=hevc status=%d body=%s", recCodec.Code, recCodec.Body.String())
	}
	var codecQR dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recCodec.Body.Bytes(), &codecQR)
	if codecQR.TotalRecordCount != 1 || len(codecQR.Items) != 1 || codecQR.Items[0].Id != mAPlayed.ID {
		t.Fatalf("expected Codecs=hevc to match mAPlayed, got %+v", codecQR)
	}

	// 4. MarkPlayed/MarkUnplayed/MarkFavorite/UnmarkFavorite return 404 for nonexistent item ID.
	missingID := guid.New()
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/Users/" + user.ID + "/PlayedItems/" + missingID},
		{http.MethodDelete, "/Users/" + user.ID + "/PlayedItems/" + missingID},
		{http.MethodPost, "/Users/" + user.ID + "/FavoriteItems/" + missingID},
		{http.MethodDelete, "/Users/" + user.ID + "/FavoriteItems/" + missingID},
	} {
		rec := doAs(user, tc.method, tc.path, "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s: expected 404 Not Found, got %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 5. CreateVirtualFolder with EnableRealtimeMonitor=false does not register watcher paths.
	bodyNoWatch, _ := json.Marshal(map[string]any{
		"Name":           "NoWatchLib",
		"CollectionType": "movies",
		"Paths":          []string{dirNoWatch},
		"LibraryOptions": map[string]any{
			"EnableRealtimeMonitor": false,
		},
	})
	recCreate := doAs(admin, http.MethodPost, "/Library/VirtualFolders", string(bodyNoWatch))
	if recCreate.Code != http.StatusOK {
		t.Fatalf("CreateVirtualFolder status=%d body=%s", recCreate.Code, recCreate.Body.String())
	}
	_ = os.WriteFile(filepath.Join(dirNoWatch, "test.mkv"), []byte("x"), 0o644)
	time.Sleep(80 * time.Millisecond)
	if watchEvents.Load() != 0 {
		t.Fatalf("expected 0 watcher events when EnableRealtimeMonitor=false, got %d", watchEvents.Load())
	}

	// 6. Taxonomies SQL pushdown via /Persons works past 5,000 rows without truncation.
	tx, err := store.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	stmtP, err := tx.PrepareContext(ctx, `INSERT INTO people (id, name, sort_name) VALUES (?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	stmtIP, err := tx.PrepareContext(ctx, `INSERT INTO item_people (item_id, person_id, role, person_type, sort_order) VALUES (?, ?, '', 'Actor', ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5020; i++ {
		pid := fmt.Sprintf("p%05d", i)
		name := fmt.Sprintf("Cast %05d", i)
		if i == 5019 {
			name = "Zzz Deep Match"
		}
		if _, err := stmtP.ExecContext(ctx, pid, name, strings.ToLower(name)); err != nil {
			t.Fatal(err)
		}
		if _, err := stmtIP.ExecContext(ctx, mAPlayed.ID, pid, i); err != nil {
			t.Fatal(err)
		}
	}
	_ = stmtP.Close()
	_ = stmtIP.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	recPersons := doAs(admin, http.MethodGet, "/Persons?SearchTerm=Deep+Match&Limit=5", "")
	if recPersons.Code != http.StatusOK {
		t.Fatalf("GET /Persons status=%d body=%s", recPersons.Code, recPersons.Body.String())
	}
	var personsQR dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(recPersons.Body.Bytes(), &personsQR)
	if personsQR.TotalRecordCount != 1 || len(personsQR.Items) != 1 || personsQR.Items[0].Name != "Zzz Deep Match" {
		t.Fatalf("expected Zzz Deep Match past 5000 rows, got total=%d items=%+v", personsQR.TotalRecordCount, personsQR.Items)
	}
}
