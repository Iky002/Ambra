package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestItemsFilters2ReturnsCodecsAndVideoTypesWithPolicyScope(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "filters2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)

	libA, _ := repo.CreateLibrary(ctx, "Movies A", "movies", []string{filepath.Join(tmp, "a")})
	libB, _ := repo.CreateLibrary(ctx, "Movies B", "movies", []string{filepath.Join(tmp, "b")})

	mA := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID,
		Type: "Movie", MediaType: "Video", Name: "HEVC HDR", OfficialRating: "PG",
	}
	mB := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libB.ID, ParentID: libB.ID,
		Type: "Movie", MediaType: "Video", Name: "AV1 DOVI", OfficialRating: "PG",
	}
	for _, m := range []*sqlite.ItemRecord{mA, mB} {
		if err := repo.UpsertItem(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, mA.ID, []sqlite.MediaSourceRecord{
		{
			ItemID: mA.ID, Name: "a.mkv", Path: "/a.mkv", Container: "mkv",
			Streams: []sqlite.MediaStreamRecord{
				{StreamIndex: 0, StreamType: "Video", Codec: "hevc", VideoRange: "HDR10"},
			},
		},
	})
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, mB.ID, []sqlite.MediaSourceRecord{
		{
			ItemID: mB.ID, Name: "b.mkv", Path: "/b.mkv", Container: "mkv",
			Streams: []sqlite.MediaStreamRecord{
				{StreamIndex: 0, StreamType: "Video", Codec: "av1", VideoRange: "DOVI"},
			},
		},
	})

	scopedPol := sqlite.DefaultUserPolicy(false)
	scopedPol.EnableAllFolders = false
	scopedPol.EnabledFolders = []string{libA.ID}
	user := &sqlite.UserRecord{ID: guid.New(), Name: "scoped", Policy: scopedPol, Config: sqlite.DefaultUserConfig()}
	if err := userRepo.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	h := New(repo, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// Admin sees both codecs and both video types.
	recAll := httptest.NewRecorder()
	mux.ServeHTTP(recAll, httptest.NewRequest(http.MethodGet, "/Items/Filters2", nil))
	if recAll.Code != http.StatusOK {
		t.Fatalf("GET /Items/Filters2 status=%d body=%s", recAll.Code, recAll.Body.String())
	}
	var respAll queryFilters2Response
	if err := json.Unmarshal(recAll.Body.Bytes(), &respAll); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(respAll.Codecs, []string{"av1", "hevc"}) {
		t.Fatalf("expected Codecs=[av1 hevc], got %+v", respAll.Codecs)
	}
	if !reflect.DeepEqual(respAll.VideoTypes, []string{"DOVI", "HDR10"}) {
		t.Fatalf("expected VideoTypes=[DOVI HDR10], got %+v", respAll.VideoTypes)
	}

	// Restricted user only sees libA codec/videoType.
	reqScoped := httptest.NewRequest(http.MethodGet, "/Items/Filters2?UserId="+user.ID, nil)
	reqScoped = reqScoped.WithContext(middleware.WithAuthContext(reqScoped.Context(), &middleware.AuthContext{User: user}))
	recScoped := httptest.NewRecorder()
	mux.ServeHTTP(recScoped, reqScoped)
	if recScoped.Code != http.StatusOK {
		t.Fatalf("GET /Items/Filters2 scoped status=%d body=%s", recScoped.Code, recScoped.Body.String())
	}
	var respScoped queryFilters2Response
	if err := json.Unmarshal(recScoped.Body.Bytes(), &respScoped); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(respScoped.Codecs, []string{"hevc"}) || !reflect.DeepEqual(respScoped.VideoTypes, []string{"HDR10"}) {
		t.Fatalf("expected scoped Codecs=[hevc] VideoTypes=[HDR10], got codecs=%+v videoTypes=%+v", respScoped.Codecs, respScoped.VideoTypes)
	}

	// Stream query error propagates cleanly as 500.
	if _, err := store.Writer.ExecContext(ctx, `DROP TABLE item_media_streams`); err != nil {
		t.Fatal(err)
	}
	recErr := httptest.NewRecorder()
	mux.ServeHTTP(recErr, httptest.NewRequest(http.MethodGet, "/Items/Filters2", nil))
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when item_media_streams query fails, got %d", recErr.Code)
	}
}
