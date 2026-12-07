package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPhotoEXIFHydrationInLibraryEndpoints(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default(t.TempDir())
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	h := New(repo, nil, cfg)
	h.SetUserRepo(userRepo)
	h.SetStore(store)

	alice := &sqlite.UserRecord{
		ID:     guid.New(),
		Name:   "alice",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "Photos", "photos", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	photoWithEXIF := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "Golden Gate",
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{
				"exif_orientation": "6",
				"exif_lat":         "37.819929",
				"exif_lon":         "-122.478255",
			},
		},
	}
	photoInvalidEXIF := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "Invalid EXIF",
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{
				"exif_orientation": "99",
				"exif_lat":         "not-a-number",
				"exif_lon":         "999.0",
			},
		},
	}
	movieItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Not A Photo",
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{
				"exif_orientation": "6",
				"exif_lat":         "10.0",
				"exif_lon":         "20.0",
			},
		},
	}
	for _, it := range []*sqlite.ItemRecord{photoWithEXIF, photoInvalidEXIF, movieItem} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: alice}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /Users/{UserId}/Items/{Id} hydrates Orientation, Latitude, Longitude
	rec := doGet("/Users/" + alice.ID + "/Items/" + photoWithEXIF.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET photo item: %d %s", rec.Code, rec.Body.String())
	}
	var got dto.BaseItemDto
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Orientation != 6 || got.Latitude == nil || *got.Latitude != 37.819929 || got.Longitude == nil || *got.Longitude != -122.478255 {
		t.Fatalf("unexpected hydrated EXIF on GetItem: orient=%d lat=%v lon=%v", got.Orientation, got.Latitude, got.Longitude)
	}

	// 2. GET /Users/{UserId}/Items WITHOUT Fields=ProviderIds still hydrates EXIF on Photo items
	recList := doGet("/Users/" + alice.ID + "/Items?ParentId=" + lib.ID)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET items list: %d %s", recList.Code, recList.Body.String())
	}
	var listRes dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(recList.Body.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	foundValid := false
	for _, it := range listRes.Items {
		switch it.Id {
		case photoWithEXIF.ID:
			foundValid = true
			if it.Orientation != 6 || it.Latitude == nil || *it.Latitude != 37.819929 || it.Longitude == nil || *it.Longitude != -122.478255 {
				t.Errorf("QueryItems photo EXIF mismatch: orient=%d lat=%v lon=%v", it.Orientation, it.Latitude, it.Longitude)
			}
		case photoInvalidEXIF.ID:
			if it.Orientation != 0 || it.Latitude != nil || it.Longitude != nil {
				t.Errorf("expected invalid EXIF ignored, got orient=%d lat=%v lon=%v", it.Orientation, it.Latitude, it.Longitude)
			}
		case movieItem.ID:
			if it.Orientation != 0 || it.Latitude != nil || it.Longitude != nil {
				t.Errorf("non-Photo item must not hydrate EXIF, got orient=%d lat=%v lon=%v", it.Orientation, it.Latitude, it.Longitude)
			}
		}
	}
	if !foundValid {
		t.Fatal("photoWithEXIF not found in QueryItems result")
	}

	// 3. GET /Users/{UserId}/Items/Latest hydrates Photo EXIF
	recLatest := doGet("/Users/" + alice.ID + "/Items/Latest?ParentId=" + lib.ID + "&IncludeItemTypes=Photo")
	if recLatest.Code != http.StatusOK {
		t.Fatalf("GET latest photos: %d %s", recLatest.Code, recLatest.Body.String())
	}
	var latest []dto.BaseItemDto
	if err := json.Unmarshal(recLatest.Body.Bytes(), &latest); err != nil {
		t.Fatal(err)
	}
	foundLatest := false
	for _, it := range latest {
		if it.Id == photoWithEXIF.ID {
			foundLatest = true
			if it.Orientation != 6 || it.Latitude == nil || it.Longitude == nil {
				t.Errorf("Latest photo EXIF not hydrated: %+v", it)
			}
		}
	}
	if !foundLatest {
		t.Fatal("photoWithEXIF not found in Latest items")
	}
}
