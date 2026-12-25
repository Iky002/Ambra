package compatext

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestOfflineActionsPositionOnlyPublishesUserDataChanged(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "sync_pos_event.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(filepath.Join(tmp, "data"))
	userRepo := sqlite.NewUserRepo(store)
	libRepo := sqlite.NewLibraryRepo(store)
	bus := eventbus.New()
	defer bus.Close(context.Background())

	authSvc := auth.NewService(userRepo, cfg)
	defer authSvc.Close()
	sessMgr := session.NewManager(userRepo, cfg, bus)
	authMW := middleware.NewAuth(authSvc, sessMgr)

	u, err := authSvc.CreateUser(ctx, "syncuser", "syncpass123", false)
	if err != nil {
		t.Fatal(err)
	}
	authRes, err := authSvc.AuthenticateByName(ctx, "syncuser", "syncpass123", "", auth.ClientInfo{Client: "Test", DeviceID: "dev-1"})
	if err != nil {
		t.Fatal(err)
	}

	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:        itemID,
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Sync Progress Movie",
		SortName:  "sync progress movie",
		Path:      filepath.Join(tmp, "movie.mkv"),
	}); err != nil {
		t.Fatal(err)
	}

	h := New(store, cfg)
	h.SetEventBus(bus)
	h.SetLibraryRepo(libRepo)
	h.SetUserRepo(userRepo)

	router := h.BuildRouter(AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
		UserIDFromCtx: func(c context.Context) string {
			if ac, ok := middleware.AuthFromContext(c); ok && ac != nil {
				return ac.UserID()
			}
			return ""
		},
	})

	eventCh := make(chan session.UserDataChangedPayload, 2)
	bus.Subscribe(eventbus.EventUserDataChanged, func(_ context.Context, e eventbus.Event) {
		if payload, ok := e.Payload.(session.UserDataChangedPayload); ok {
			eventCh <- payload
		}
	})

	// Position-only offline action (no Played / IsFavorite fields).
	const wantPos int64 = 1234567890
	body := `[{"ItemId":"` + itemID + `","PlaybackPositionTicks":1234567890}]`
	req := httptest.NewRequest(http.MethodPost, "/Sync/OfflineActions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", authRes.AccessToken)
	rec := httptest.NewRecorder()
	authMW.ParseAuth(router).ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /Sync/OfflineActions expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	select {
	case ev := <-eventCh:
		if ev.UserId != guid.Normalize(u.ID) {
			t.Fatalf("unexpected UserId %q, want %q", ev.UserId, guid.Normalize(u.ID))
		}
		if ev.ChangeReason != "UpdateUserData" {
			t.Fatalf("expected ChangeReason=UpdateUserData, got %q", ev.ChangeReason)
		}
		if len(ev.UserDataList) != 1 || ev.UserDataList[0].PlaybackPositionTicks != wantPos {
			t.Fatalf("expected PlaybackPositionTicks=%d in EventUserDataChanged, got %+v", wantPos, ev.UserDataList)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventUserDataChanged on position-only offline sync action")
	}
}
