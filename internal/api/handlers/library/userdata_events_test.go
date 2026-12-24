package library

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestManualUserDataMutationsPublishEventUserDataChanged(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "ud_events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(tmp)

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	itemID := guid.New()
	if err := repo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID: itemID, LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Arrival",
	}); err != nil {
		t.Fatal(err)
	}

	user := &sqlite.UserRecord{
		ID:      guid.New(),
		Name:    "alice",
		IsAdmin: true,
		Policy:  sqlite.DefaultUserPolicy(true),
		Config:  sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	bus := eventbus.New()
	eventCh := make(chan session.UserDataChangedPayload, 8)
	bus.Subscribe(eventbus.EventUserDataChanged, func(_ context.Context, e eventbus.Event) {
		if p, ok := e.Payload.(session.UserDataChangedPayload); ok {
			eventCh <- p
		}
	})

	h := New(repo, nil, cfg)
	h.SetUserRepo(userRepo)
	h.SetStore(st)
	h.SetEventBus(bus)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	callAndWait := func(method, target string) session.UserDataChangedPayload {
		t.Helper()
		req := httptest.NewRequest(method, target, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: user}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d body=%s", method, target, rec.Code, rec.Body.String())
		}
		select {
		case p := <-eventCh:
			return p
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for EventUserDataChanged after %s %s", method, target)
			return session.UserDataChangedPayload{}
		}
	}

	ev0 := callAndWait(http.MethodPost, "/Users/"+user.ID+"/PlayedItems/"+itemID)
	ev1 := callAndWait(http.MethodDelete, "/Users/"+user.ID+"/PlayedItems/"+itemID)
	ev2 := callAndWait(http.MethodPost, "/Users/"+user.ID+"/FavoriteItems/"+itemID)
	ev3 := callAndWait(http.MethodDelete, "/Users/"+user.ID+"/FavoriteItems/"+itemID)

	if !ev0.UserDataList[0].Played || ev0.ChangeReason != "TogglePlayed" {
		t.Fatalf("expected first event Played=true ChangeReason=TogglePlayed, got %+v", ev0)
	}
	if ev1.UserDataList[0].Played || ev1.ChangeReason != "TogglePlayed" {
		t.Fatalf("expected second event Played=false ChangeReason=TogglePlayed, got %+v", ev1)
	}
	if !ev2.UserDataList[0].IsFavorite || ev2.ChangeReason != "ToggleFavorite" {
		t.Fatalf("expected third event IsFavorite=true ChangeReason=ToggleFavorite, got %+v", ev2)
	}
	if ev3.UserDataList[0].IsFavorite || ev3.ChangeReason != "ToggleFavorite" {
		t.Fatalf("expected fourth event IsFavorite=false ChangeReason=ToggleFavorite, got %+v", ev3)
	}
}
