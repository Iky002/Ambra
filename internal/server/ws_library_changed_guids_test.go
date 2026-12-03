package server

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestWSLibraryChangedGUIDSliceFiltering(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "ws_guids.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)

	libA, _ := libRepo.CreateLibrary(ctx, "Movies A", "movies", []string{filepath.Join(tmp, "a")})
	libB, _ := libRepo.CreateLibrary(ctx, "Movies B", "movies", []string{filepath.Join(tmp, "b")})

	admin := &sqlite.UserRecord{
		ID: guid.New(), Name: "admin", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, admin)

	userAPol := sqlite.DefaultUserPolicy(false)
	userAPol.EnableAllFolders = false
	userAPol.EnabledFolders = []string{libA.ID}
	userA := &sqlite.UserRecord{
		ID: guid.New(), Name: "userA", IsAdmin: false,
		Policy: userAPol, Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, userA)

	userTaggedPol := sqlite.DefaultUserPolicy(false)
	userTaggedPol.EnableAllFolders = false
	userTaggedPol.EnabledFolders = []string{libA.ID}
	userTaggedPol.BlockedTags = []string{"adult"}
	userTagged := &sqlite.UserRecord{
		ID: guid.New(), Name: "userTagged", IsAdmin: false,
		Policy: userTaggedPol, Config: sqlite.DefaultUserConfig(),
	}
	_ = userRepo.CreateUser(ctx, userTagged)

	itemA1 := &sqlite.ItemRecord{ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID, Type: "Movie", MediaType: "Video", Name: "A1", SortName: "a1"}
	itemABlocked := &sqlite.ItemRecord{ID: guid.New(), LibraryID: libA.ID, ParentID: libA.ID, Type: "Movie", MediaType: "Video", Name: "ABlocked", SortName: "ablocked"}
	itemB1 := &sqlite.ItemRecord{ID: guid.New(), LibraryID: libB.ID, ParentID: libB.ID, Type: "Movie", MediaType: "Video", Name: "B1", SortName: "b1"}
	privPL := &sqlite.ItemRecord{ID: guid.New(), LibraryID: "playlists", ParentID: admin.ID, Type: "Playlist", Name: "AdminPrivatePL", SortName: "adminprivatepl"}
	_ = libRepo.UpsertItem(ctx, itemA1)
	_ = libRepo.UpsertItem(ctx, itemABlocked)
	_ = libRepo.UpsertItem(ctx, itemB1)
	_ = libRepo.UpsertItem(ctx, privPL)
	_ = libRepo.ReplaceItemTaxonomies(ctx, itemABlocked.ID, "Tag", []string{"adult"})

	filter := buildWSLibraryChangeFilter(userRepo, libRepo)

	removedGUID := guid.New()
	payload := map[string]any{
		"LibraryId":    libA.ID,
		"Phase":        "discovery",
		"ItemsAdded":   []string{itemA1.ID, itemABlocked.ID, itemB1.ID, privPL.ID},
		"ItemsUpdated": []string{itemA1.ID, privPL.ID},
		"ItemsRemoved": []string{removedGUID},
	}

	// 1. Admin receives full []string GUID slices unchanged
	adminOut, ok := filter(ctx, admin.ID, payload)
	if !ok {
		t.Fatal("expected admin to receive LibraryChanged event")
	}
	adminMap := adminOut.(map[string]any)
	if !reflect.DeepEqual(adminMap["ItemsAdded"], []string{itemA1.ID, itemABlocked.ID, itemB1.ID, privPL.ID}) {
		t.Fatalf("admin ItemsAdded mismatch: %+v", adminMap["ItemsAdded"])
	}
	if !reflect.DeepEqual(adminMap["ItemsRemoved"], []string{removedGUID}) {
		t.Fatalf("admin ItemsRemoved mismatch: %+v", adminMap["ItemsRemoved"])
	}

	// 2. Non-admin (userA, no content policy) receives only accessible Lib A GUIDs (blocks Lib B & private playlist),
	//    preserves real ItemsRemoved GUIDs for Lib A, and preserves Phase.
	userAOut, ok := filter(ctx, userA.ID, payload)
	if !ok {
		t.Fatal("expected userA to receive filtered LibraryChanged event")
	}
	userAMap := userAOut.(map[string]any)
	if userAMap["Phase"] != "discovery" {
		t.Fatalf("expected Phase=discovery preserved, got %+v", userAMap["Phase"])
	}
	if !reflect.DeepEqual(userAMap["ItemsAdded"], []string{itemA1.ID, itemABlocked.ID}) {
		t.Fatalf("userA ItemsAdded should only contain Lib A items, got %+v", userAMap["ItemsAdded"])
	}
	if !reflect.DeepEqual(userAMap["ItemsUpdated"], []string{itemA1.ID}) {
		t.Fatalf("userA ItemsUpdated should block private playlist, got %+v", userAMap["ItemsUpdated"])
	}
	if !reflect.DeepEqual(userAMap["ItemsRemoved"], []string{removedGUID}) {
		t.Fatalf("userA ItemsRemoved should preserve real GUID for accessible library, got %+v", userAMap["ItemsRemoved"])
	}

	// 3. Non-admin with BlockedTags policy filters blocked-tag item from ItemsAdded and clears ItemsRemoved
	taggedOut, ok := filter(ctx, userTagged.ID, payload)
	if !ok {
		t.Fatal("expected userTagged to receive filtered LibraryChanged event")
	}
	taggedMap := taggedOut.(map[string]any)
	if !reflect.DeepEqual(taggedMap["ItemsAdded"], []string{itemA1.ID}) {
		t.Fatalf("userTagged ItemsAdded should exclude blocked-tag item, got %+v", taggedMap["ItemsAdded"])
	}
	if !reflect.DeepEqual(taggedMap["ItemsRemoved"], []string{}) {
		t.Fatalf("userTagged ItemsRemoved should be cleared when content policy applies, got %+v", taggedMap["ItemsRemoved"])
	}

	// 4. Non-admin without access to Lib B receives nothing for Lib B events
	libBPayload := map[string]any{
		"LibraryId":    libB.ID,
		"ItemsAdded":   []string{itemB1.ID},
		"ItemsRemoved": []string{guid.New()},
	}
	if _, ok := filter(ctx, userA.ID, libBPayload); ok {
		t.Fatal("expected userA to be blocked from Lib B LibraryChanged event")
	}
}
