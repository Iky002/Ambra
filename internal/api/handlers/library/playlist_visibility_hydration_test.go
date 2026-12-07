package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPlaylistVisibilityHydrationInLibraryEndpoints(t *testing.T) {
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

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Regular Movie",
	}
	pubPL := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: "collections", ParentID: alice.ID,
		Type: "Playlist", Name: "Public Playlist",
	}
	privPL := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: "collections", ParentID: alice.ID,
		Type: "Playlist", Name: "Private Playlist",
	}
	for _, it := range []*sqlite.ItemRecord{movie, pubPL, privPL} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)`,
		"item_visibility_"+guid.Normalize(pubPL.ID), `{"IsPublic":true}`, time.Now().Unix(),
	); err != nil {
		t.Fatal(err)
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

	// 1. GET /Users/{UserId}/Items/{Id} for public playlist -> IsPublic == true
	recPub := doGet("/Users/" + alice.ID + "/Items/" + pubPL.ID)
	if recPub.Code != http.StatusOK {
		t.Fatalf("expected 200 for public playlist, got %d: %s", recPub.Code, recPub.Body.String())
	}
	var pubDTO dto.BaseItemDto
	if err := json.Unmarshal(recPub.Body.Bytes(), &pubDTO); err != nil {
		t.Fatal(err)
	}
	if pubDTO.IsPublic == nil || !*pubDTO.IsPublic {
		t.Fatalf("expected IsPublic=true for public playlist, got %v", pubDTO.IsPublic)
	}

	// 2. GET /Users/{UserId}/Items/{Id} for unset/private playlist -> IsPublic == false (non-nil)
	recPriv := doGet("/Users/" + alice.ID + "/Items/" + privPL.ID)
	if recPriv.Code != http.StatusOK {
		t.Fatalf("expected 200 for private playlist, got %d: %s", recPriv.Code, recPriv.Body.String())
	}
	var privDTO dto.BaseItemDto
	if err := json.Unmarshal(recPriv.Body.Bytes(), &privDTO); err != nil {
		t.Fatal(err)
	}
	if privDTO.IsPublic == nil || *privDTO.IsPublic {
		t.Fatalf("expected IsPublic=false (non-nil) for unset playlist, got %v", privDTO.IsPublic)
	}

	// 3. GET /Users/{UserId}/Items/{Id} for non-Playlist item -> IsPublic == nil
	recMov := doGet("/Users/" + alice.ID + "/Items/" + movie.ID)
	if recMov.Code != http.StatusOK {
		t.Fatalf("expected 200 for movie, got %d", recMov.Code)
	}
	var movDTO dto.BaseItemDto
	if err := json.Unmarshal(recMov.Body.Bytes(), &movDTO); err != nil {
		t.Fatal(err)
	}
	if movDTO.IsPublic != nil {
		t.Fatalf("expected IsPublic=nil for non-Playlist item, got %v", *movDTO.IsPublic)
	}

	// 4. GET /Users/{UserId}/Items?IncludeItemTypes=Playlist hydrates IsPublic on every playlist.
	recList := doGet("/Users/" + alice.ID + "/Items?IncludeItemTypes=Playlist&Recursive=true")
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 listing playlists, got %d: %s", recList.Code, recList.Body.String())
	}
	var listRes dto.QueryResult[dto.BaseItemDto]
	if err := json.Unmarshal(recList.Body.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]dto.BaseItemDto, len(listRes.Items))
	for _, it := range listRes.Items {
		byID[guid.Normalize(it.Id)] = it
	}
	gotPub, ok1 := byID[guid.Normalize(pubPL.ID)]
	gotPriv, ok2 := byID[guid.Normalize(privPL.ID)]
	if !ok1 || !ok2 {
		t.Fatalf("expected both playlists in query result, got %d items", len(listRes.Items))
	}
	if gotPub.IsPublic == nil || !*gotPub.IsPublic {
		t.Fatalf("expected list public playlist IsPublic=true, got %v", gotPub.IsPublic)
	}
	if gotPriv.IsPublic == nil || *gotPriv.IsPublic {
		t.Fatalf("expected list private playlist IsPublic=false, got %v", gotPriv.IsPublic)
	}
}
