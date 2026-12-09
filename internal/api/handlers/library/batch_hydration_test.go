package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestBatchHydration_PhotoEXIFAndPlaylistVisibility(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "lib_batch.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg, err := config.Load(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	h := New(repo, nil, cfg)
	h.SetUserRepo(userRepo)
	h.SetStore(st)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	photoLib, err := repo.CreateLibrary(ctx, "Photos", "homevideos", []string{filepath.Join(tmpDir, "photos")})
	if err != nil {
		t.Fatal(err)
	}
	p1 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: photoLib.ID, ParentID: photoLib.ID, Type: "Photo", MediaType: "Photo", Name: "Sunrise",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"exif_orientation": "6", "exif_lat": "35.6762", "exif_lon": "139.6503"}},
	}
	p2 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: photoLib.ID, ParentID: photoLib.ID, Type: "Photo", MediaType: "Photo", Name: "Sunset",
		Extra: sqlite.ItemExtra{ProviderIDs: map[string]string{"exif_orientation": "8", "exif_lat": "-33.8688", "exif_lon": "151.2093"}},
	}
	plPub := &sqlite.ItemRecord{ID: guid.New(), LibraryID: "playlists", ParentID: "owner1", Type: "Playlist", IsFolder: true, Name: "Public Mix"}
	plPriv := &sqlite.ItemRecord{ID: guid.New(), LibraryID: "playlists", ParentID: "owner1", Type: "Playlist", IsFolder: true, Name: "Private Mix"}
	for _, rec := range []*sqlite.ItemRecord{p1, p2, plPub, plPriv} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+plPub.ID, `{"IsPublic":true}`); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.SetServerConfig(ctx, "item_visibility_"+plPriv.ID, `{"IsPublic":false}`); err != nil {
		t.Fatal(err)
	}

	// Query Photos without Fields=ProviderIds so hydratePhotoEXIFSlice batch-loads extra_json.
	req := httptest.NewRequest(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Photo", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET Photos: want 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var photoRes dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rr.Body.Bytes(), &photoRes); err != nil {
		t.Fatal(err)
	}
	byID := map[string]dto.BaseItemDto{}
	for _, it := range photoRes.Items {
		byID[it.Id] = it
	}
	if got := byID[p1.ID]; got.Orientation != 6 || got.Latitude == nil || *got.Latitude != 35.6762 || got.Longitude == nil || *got.Longitude != 139.6503 {
		t.Fatalf("p1 EXIF not batch-hydrated: %+v", got)
	}
	if got := byID[p2.ID]; got.Orientation != 8 || got.Latitude == nil || *got.Latitude != -33.8688 || got.Longitude == nil || *got.Longitude != 151.2093 {
		t.Fatalf("p2 EXIF not batch-hydrated: %+v", got)
	}

	// Query Playlists so hydratePlaylistVisibilitySlice batch-loads visibility flags.
	reqPl := httptest.NewRequest(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Playlist", nil)
	rrPl := httptest.NewRecorder()
	mux.ServeHTTP(rrPl, reqPl)
	if rrPl.Code != http.StatusOK {
		t.Fatalf("GET Playlists: want 200, got %d: %s", rrPl.Code, rrPl.Body.String())
	}
	var plRes dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(rrPl.Body.Bytes(), &plRes); err != nil {
		t.Fatal(err)
	}
	plByID := map[string]dto.BaseItemDto{}
	for _, it := range plRes.Items {
		plByID[it.Id] = it
	}
	if got := plByID[plPub.ID]; got.IsPublic == nil || !*got.IsPublic {
		t.Fatalf("expected plPub IsPublic=true, got %+v", got.IsPublic)
	}
	if got := plByID[plPriv.ID]; got.IsPublic == nil || *got.IsPublic {
		t.Fatalf("expected plPriv IsPublic=false, got %+v", got.IsPublic)
	}
}
