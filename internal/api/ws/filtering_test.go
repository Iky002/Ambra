package ws

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestHubNonAdminAlwaysFilteredAndClose(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_h4.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.Default(dir)
	repo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(repo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(repo, cfg, bus)
	hub := NewHub(authSvc, sessMgr, bus)

	r := chi.NewRouter()
	hub.RegisterRoutes(r)
	srv := httptest.NewServer(r)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx := context.Background()
	if _, err := authSvc.CreateUser(ctx, "admin", "pw", true); err != nil {
		t.Fatal(err)
	}
	// Regular non-admin with EnableAllFolders=true (no folder/parental restrictions!)
	regular, err := authSvc.CreateUser(ctx, "regular", "pw", false)
	if err != nil {
		t.Fatal(err)
	}
	regular.Policy.EnableLiveTvAccess = false
	if err := repo.UpdateUserPolicy(ctx, regular.ID, regular.Policy); err != nil {
		t.Fatal(err)
	}

	adminAuth, _ := authSvc.AuthenticateByName(ctx, "admin", "pw", "", auth.ClientInfo{DeviceID: "d-adm"})
	regAuth, _ := authSvc.AuthenticateByName(ctx, "regular", "pw", "", auth.ClientInfo{DeviceID: "d-reg"})

	adminConn, _, err := websocket.Dial(ctx, wsURL+"/embywebsocket?api_key="+adminAuth.AccessToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer adminConn.Close(websocket.StatusNormalClosure, "")
	_ = readMsg(t, adminConn)

	regConn, _, err := websocket.Dial(ctx, wsURL+"/embywebsocket?api_key="+regAuth.AccessToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer regConn.Close(websocket.StatusNormalClosure, "")
	_ = readMsg(t, regConn)

	// 1. Default filter: non-admin with EnableAllFolders=true and EnableLiveTvAccess=false must NOT receive DVR output_path.
	bus.Publish(ctx, eventbus.Event{
		Type:    eventbus.EventLibraryChanged,
		Payload: map[string]any{"source": "dvr", "output_path": "/secret/dvr/rec.ts"},
	})
	admMsg := readMsg(t, adminConn)
	if admData, _ := admMsg.Data.(map[string]any); admData["output_path"] != "/secret/dvr/rec.ts" {
		t.Fatalf("admin should receive full payload, got %#v", admMsg.Data)
	}
	if err := wsjson.Write(ctx, regConn, Message{MessageType: "KeepAlive"}); err != nil {
		t.Fatal(err)
	}
	if m := readMsg(t, regConn); m.MessageType != "KeepAlive" {
		t.Fatalf("unrestricted non-admin leaked DVR output_path: %+v", m)
	}

	// 2. Custom filter is ALWAYS invoked for non-admin even when EnableAllFolders=true (prevents online policy tightening bypass).
	filterCalled := false
	hub.SetLibraryChangeFilter(func(_ context.Context, userID string, payload any) (any, bool) {
		if userID == regular.ID {
			filterCalled = true
		}
		return map[string]any{"Sanitized": true}, true
	})
	bus.Publish(ctx, eventbus.Event{
		Type:    eventbus.EventLibraryChanged,
		Payload: map[string]any{"LibraryId": "lib-1", "output_path": "/internal/path.ts"},
	})
	_ = readMsg(t, adminConn)
	regMsg := readMsg(t, regConn)
	if !filterCalled {
		t.Fatal("expected libraryChangeFilter to be invoked for non-admin with EnableAllFolders=true")
	}
	if regData, _ := regMsg.Data.(map[string]any); regData["Sanitized"] != true || regData["output_path"] != nil {
		t.Fatalf("expected filtered payload for non-admin, got %#v", regMsg.Data)
	}

	// 3. defaultFilterLibraryChange direct edge cases: disabled user, DVR with LiveTV allowed, output_path with LiveTV allowed.
	if _, ok := defaultFilterLibraryChange(nil, map[string]any{}); ok {
		t.Fatal("nil user must return false")
	}
	disabledUser := &sqlite.UserRecord{IsDisabled: true}
	if _, ok := defaultFilterLibraryChange(disabledUser, map[string]any{}); ok {
		t.Fatal("disabled user must return false")
	}
	liveUser := &sqlite.UserRecord{Policy: sqlite.DefaultUserPolicy(false)}
	if out, ok := defaultFilterLibraryChange(liveUser, map[string]any{"source": "dvr", "output_path": "/x.ts"}); !ok || out.(map[string]any)["output_path"] != nil {
		t.Fatalf("expected sanitized DVR event for liveTV user, got %#v ok=%v", out, ok)
	}
	if out, ok := defaultFilterLibraryChange(liveUser, map[string]any{"output_path": "/x.ts"}); !ok || out.(map[string]any)["output_path"] != nil {
		t.Fatalf("expected sanitized output_path event for liveTV user, got %#v ok=%v", out, ok)
	}
	noLiveUser := &sqlite.UserRecord{Policy: sqlite.DefaultUserPolicy(false)}
	noLiveUser.Policy.EnableLiveTvAccess = false
	if _, ok := defaultFilterLibraryChange(noLiveUser, map[string]any{"output_path": "/x.ts"}); ok {
		t.Fatal("output_path must be dropped when EnableLiveTvAccess=false")
	}

	// 4. Hub.Close() terminates all active connections (and nil hub is safe).
	var nilHub *Hub
	nilHub.Close()
	if hub.ClientCount() != 2 {
		t.Fatalf("expected 2 clients before Close, got %d", hub.ClientCount())
	}
	hub.Close()
	if hub.ClientCount() != 0 {
		t.Fatalf("expected 0 clients after Close, got %d", hub.ClientCount())
	}
	rctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var dummy Message
	if err := wsjson.Read(rctx, regConn, &dummy); err == nil {
		t.Fatal("expected regConn closed after Hub.Close()")
	}
}

func TestSessionsSnapshotSanitizesPathsAndScrubsUnauthorizedAdditionalUserItem(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ws_sessions_rbac.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	libRepo := sqlite.NewLibraryRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	bus := eventbus.New()
	sessMgr := session.NewManager(userRepo, cfg, bus)
	sessMgr.SetLibraryRepo(libRepo)
	hub := NewHub(authSvc, sessMgr, bus)
	t.Cleanup(hub.Close)

	kidsLib, _ := libRepo.CreateLibrary(ctx, "Kids", "movies", []string{"/srv/kids"})
	adultLib, _ := libRepo.CreateLibrary(ctx, "Adults", "movies", []string{"/srv/adults"})
	kidsMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: kidsLib.ID, ParentID: kidsLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Cartoon", Path: "/srv/kids/cartoon.mkv",
	}
	adultMovie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: adultLib.ID, ParentID: adultLib.ID,
		Type: "Movie", MediaType: "Video", Name: "Restricted Adult Film", Path: "/srv/adults/secret.mkv",
	}
	_ = libRepo.UpsertItem(ctx, kidsMovie)
	_ = libRepo.UpsertItem(ctx, adultMovie)

	admin, _ := authSvc.CreateUser(ctx, "host_admin", "pw", true)
	kid, _ := authSvc.CreateUser(ctx, "co_kid", "pw", false)
	kidPol := kid.Policy
	kidPol.EnableAllFolders = false
	kidPol.EnabledFolders = []string{kidsLib.ID}
	if err := userRepo.UpdateUserPolicy(ctx, kid.ID, kidPol); err != nil {
		t.Fatal(err)
	}

	// 1. Direct unit check: shared NowPlayingItem with Path & MediaSources.Path is sanitized for non-admin WITHOUT mutating admin slice!
	adminClient := &clientConn{id: "c-adm", userID: admin.ID, isAdmin: true, sendCh: make(chan Message, 4)}
	kidClient := &clientConn{id: "c-kid", userID: kid.ID, isAdmin: false, sendCh: make(chan Message, 4)}

	sharedAllowed := []dto.SessionInfo{{
		Id:     "sess-1",
		UserId: admin.ID,
		PlayState: dto.PlayerStateInfo{
			MediaSourceId: "ms-kids",
		},
		NowPlayingItem: &dto.BaseItemDto{
			Id:   kidsMovie.ID,
			Name: "Cartoon",
			Path: "/srv/kids/cartoon.mkv",
			MediaSources: []dto.MediaSourceInfo{{
				Id:           "ms-kids",
				Path:         "/srv/kids/cartoon.mkv",
				MediaStreams: []dto.MediaStream{{Path: "/srv/kids/cartoon.srt"}},
			}},
			MediaStreams: []dto.MediaStream{{Path: "/srv/kids/cartoon.srt"}},
		},
		AdditionalUsers: []dto.SessionUserInfo{{UserId: kid.ID, UserName: kid.Name}},
	}}

	hub.sendSessionsSnapshotToClient(kidClient, sharedAllowed)
	hub.sendSessionsSnapshotToClient(adminClient, sharedAllowed)

	kidAllowedMsg := <-kidClient.sendCh
	rawKidAllowed, _ := json.Marshal(kidAllowedMsg.Data)
	if strings.Contains(string(rawKidAllowed), "/srv/kids/") {
		t.Fatalf("non-admin WS Sessions snapshot leaked server path: %s", string(rawKidAllowed))
	}
	if !strings.Contains(string(rawKidAllowed), "Cartoon") {
		t.Fatalf("expected allowed item metadata preserved for non-admin, got %s", string(rawKidAllowed))
	}
	adminAllowedMsg := <-adminClient.sendCh
	rawAdminAllowed, _ := json.Marshal(adminAllowedMsg.Data)
	if !strings.Contains(string(rawAdminAllowed), "/srv/kids/cartoon.mkv") || !strings.Contains(string(rawAdminAllowed), "/srv/kids/cartoon.srt") {
		t.Fatalf("admin WS Sessions snapshot was mutated by non-admin sanitization: %s", string(rawAdminAllowed))
	}

	// 2. Unauthorized item on AdditionalUsers session: scrubbed for co_kid while preserved in full for host_admin!
	sharedRestricted := []dto.SessionInfo{{
		Id:     "sess-2",
		UserId: admin.ID,
		PlayState: dto.PlayerStateInfo{
			MediaSourceId: "ms-secret-adult",
		},
		NowPlayingItem: &dto.BaseItemDto{
			Id:   adultMovie.ID,
			Name: "Restricted Adult Film",
			Path: "/srv/adults/secret.mkv",
		},
		AdditionalUsers: []dto.SessionUserInfo{{UserId: kid.ID, UserName: kid.Name}},
	}}

	hub.sendSessionsSnapshotToClient(kidClient, sharedRestricted)
	hub.sendSessionsSnapshotToClient(adminClient, sharedRestricted)

	kidRestrMsg := <-kidClient.sendCh
	var kidSessions []dto.SessionInfo
	rawKidRestr, _ := json.Marshal(kidRestrMsg.Data)
	_ = json.Unmarshal(rawKidRestr, &kidSessions)
	if len(kidSessions) != 1 {
		t.Fatalf("expected 1 AdditionalUsers session for kid, got %d", len(kidSessions))
	}
	if kidSessions[0].NowPlayingItem != nil || kidSessions[0].PlayState.MediaSourceId != "" {
		t.Fatalf("expected unauthorized NowPlayingItem and MediaSourceId scrubbed for kid, got %+v", kidSessions[0])
	}
	if sharedRestricted[0].NowPlayingItem == nil || sharedRestricted[0].PlayState.MediaSourceId != "ms-secret-adult" {
		t.Fatalf("shared session struct was mutated in place: %+v", sharedRestricted[0])
	}
}
