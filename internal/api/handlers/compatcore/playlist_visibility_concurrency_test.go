package compatcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestHiddenPrivatePlaylistIDsConcurrentSingleReaderPoolNoDeadlock(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Constrain Reader pool to 1 open connection: if hiddenPrivatePlaylistIDs kept
	// rows open while issuing nested server_config queries via canViewPlaylist,
	// a single call would deadlock forever waiting for the lone reader connection.
	env.store.Reader.SetMaxOpenConns(1)
	env.store.Reader.SetMaxIdleConns(1)

	libRepo := sqlite.NewLibraryRepo(env.store)
	ownerID := env.admin.ID
	viewer := env.user2

	var privateIDs []string
	var publicIDs []string
	for i := 0; i < 8; i++ {
		plID := guid.New()
		if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
			ID:        plID,
			LibraryID: "playlists",
			ParentID:  ownerID,
			Type:      "Playlist",
			Name:      fmt.Sprintf("Playlist %d", i),
			IsFolder:  true,
		}); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			publicIDs = append(publicIDs, plID)
			raw, _ := json.Marshal(map[string]any{"IsPublic": true})
			if _, err := env.store.Writer.ExecContext(ctx,
				`INSERT OR REPLACE INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)`,
				"item_visibility_"+guid.Normalize(plID), string(raw), time.Now().Unix(),
			); err != nil {
				t.Fatal(err)
			}
		} else {
			privateIDs = append(privateIDs, plID)
		}
	}

	ownPlaylistID := guid.New()
	if err := libRepo.UpsertItem(ctx, &sqlite.ItemRecord{
		ID:        ownPlaylistID,
		LibraryID: "playlists",
		ParentID:  viewer.ID,
		Type:      "Playlist",
		Name:      "Viewer Own Playlist",
		IsFolder:  true,
	}); err != nil {
		t.Fatal(err)
	}

	standaloneRouter := env.handler.BuildRouter(AuthFuncs{})
	done := make(chan error, 24)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			ac := &middleware.AuthContext{User: viewer}
			req := httptest.NewRequest(http.MethodGet, "/Users/"+viewer.ID+"/Suggestions", nil)
			req = req.WithContext(middleware.WithAuthContext(reqCtx, ac))

			hidden := env.handler.hiddenPrivatePlaylistIDs(req)
			hiddenSet := make(map[string]bool, len(hidden))
			for _, id := range hidden {
				hiddenSet[guid.Normalize(id)] = true
			}
			for _, priv := range privateIDs {
				if !hiddenSet[guid.Normalize(priv)] {
					done <- fmt.Errorf("worker %d: expected private playlist %s to be hidden", worker, priv)
					return
				}
			}
			for _, pub := range publicIDs {
				if hiddenSet[guid.Normalize(pub)] {
					done <- fmt.Errorf("worker %d: expected public playlist %s to be visible", worker, pub)
					return
				}
			}
			if hiddenSet[guid.Normalize(ownPlaylistID)] {
				done <- fmt.Errorf("worker %d: expected viewer's own playlist %s to be visible", worker, ownPlaylistID)
				return
			}

			rec := httptest.NewRecorder()
			standaloneRouter.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				done <- fmt.Errorf("worker %d: GET /Users/%s/Suggestions status=%d", worker, viewer.ID, rec.Code)
				return
			}
		}(g)
	}

	waitCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitCh)
	}()

	select {
	case <-waitCh:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock or timeout in concurrent hiddenPrivatePlaylistIDs")
	}
	close(done)
	for err := range done {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoveSupersededCameraUploadFileContainment(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	outsideFile := filepath.Join(outside, "keep.jpg")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	insideOld := filepath.Join(root, "user1", "Roll", "old.jpg")
	insideCur := filepath.Join(root, "user1", "Roll", "cur.jpg")
	if err := os.MkdirAll(filepath.Dir(insideOld), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(insideOld, []byte("old"), 0o644)
	_ = os.WriteFile(insideCur, []byte("cur"), 0o644)

	// Empty, outside path, traversal, and currentFinalPath must NOT be removed.
	removeSupersededCameraUploadFile(root, "", insideCur)
	removeSupersededCameraUploadFile(root, "camera-uploads/", insideCur)
	removeSupersededCameraUploadFile(root, outsideFile, insideCur)
	removeSupersededCameraUploadFile(root, "camera-uploads/../../keep.jpg", insideCur)
	removeSupersededCameraUploadFile(root, "camera-uploads/user1/Roll/cur.jpg", insideCur)

	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("expected outsideFile untouched: %v", err)
	}
	if _, err := os.Stat(insideCur); err != nil {
		t.Fatalf("expected currentFinalPath untouched: %v", err)
	}

	// Valid superseded relative path inside root IS removed.
	removeSupersededCameraUploadFile(root, "camera-uploads/user1/Roll/old.jpg", insideCur)
	if _, err := os.Stat(insideOld); !os.IsNotExist(err) {
		t.Fatalf("expected insideOld removed, stat err=%v", err)
	}

	// Valid superseded absolute path inside root IS removed.
	insideAbsOld := filepath.Join(root, "user1", "Roll", "abs_old.jpg")
	_ = os.WriteFile(insideAbsOld, []byte("old2"), 0o644)
	removeSupersededCameraUploadFile(root, insideAbsOld, insideCur)
	if _, err := os.Stat(insideAbsOld); !os.IsNotExist(err) {
		t.Fatalf("expected insideAbsOld removed, stat err=%v", err)
	}
}

type stubRemovablePlugin struct {
	id      string
	builtIn bool
}

func (p *stubRemovablePlugin) Manifest() plugins.Manifest {
	return plugins.Manifest{ID: p.id, Name: p.id, Version: "1.0.0", Enabled: true, BuiltIn: p.builtIn}
}
func (p *stubRemovablePlugin) Configure(map[string]any) error { return nil }

func TestSessionQueueParsingPluginDeleteAndCameraUploadKVFallback(t *testing.T) {
	if got := parseSessionQueueItemIDs([]string{"a", "b"}); len(got) != 2 {
		t.Fatalf("expected 2 string IDs, got %v", got)
	}
	if got := parseSessionQueueItemIDs([]any{"x", 123, "y"}); len(got) != 2 {
		t.Fatalf("expected 2 []any string IDs, got %v", got)
	}
	if got := parseSessionQueueItemIDs(" m1 , , m2 "); len(got) != 2 || got[0] != "m1" || got[1] != "m2" {
		t.Fatalf("expected 2 comma-split IDs, got %v", got)
	}
	if got := parseSessionQueueItemIDs(42); got != nil {
		t.Fatalf("expected nil for unsupported type, got %v", got)
	}
	if !isLoopbackIPString("127.0.0.1") || !isLoopbackIPString("::1") || isLoopbackIPString("8.8.8.8") || isLoopbackIPString("not-an-ip") {
		t.Fatal("unexpected isLoopbackIPString result")
	}

	env := newTestEnv(t)
	adminAC := &middleware.AuthContext{User: env.admin}
	userAC := &middleware.AuthContext{User: env.user2}
	standalone := env.handler.BuildRouter(AuthFuncs{})

	// POST /Sessions/{Id}/Users/{UserId}/Delete -> deleteSessionRemoveUser
	reqDelUser := httptest.NewRequest(http.MethodPost, "/Sessions/no-such-sess/Users/"+env.user2.ID+"/Delete", nil)
	reqDelUser = reqDelUser.WithContext(middleware.WithAuthContext(reqDelUser.Context(), adminAC))
	recDelUser := httptest.NewRecorder()
	standalone.ServeHTTP(recDelUser, reqDelUser)
	if recDelUser.Code != http.StatusNotFound && recDelUser.Code != http.StatusNoContent {
		t.Fatalf("unexpected deleteSessionRemoveUser status: %d", recDelUser.Code)
	}

	// Non-admin handler-level 403 guard on getDeviceCameraUploads / postDeviceCameraUploads
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		r := httptest.NewRequest(m, "/Devices/CameraUploads?DeviceId=d1&Name=a.jpg", strings.NewReader("img"))
		r = r.WithContext(middleware.WithAuthContext(r.Context(), userAC))
		w := httptest.NewRecorder()
		standalone.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for non-admin %s CameraUploads on standalone router, got %d", m, w.Code)
		}
	}

	// Standalone Handler without userRepo exercises in-memory/KV CameraUploads & plugin delete branches
	reg := plugins.NewRegistry()
	reg.Register(&stubRemovablePlugin{id: "ext-demo-plug", builtIn: false})
	reg.Register(&stubRemovablePlugin{id: "builtin-demo-plug", builtIn: true})
	hKV := New(env.cfg, env.store, nil, nil, nil, reg)
	rKV := hKV.BuildRouter(AuthFuncs{})

	for _, method := range []struct{ m, path, body string }{
		{http.MethodPost, "/Devices/CameraUploads?DeviceId=kv-dev&Id=kv1&Name=shot.jpg", "JPGDATA"},
		{http.MethodGet, "/Devices/CameraUploads?DeviceId=kv-dev", ""},
		{http.MethodPost, "/Plugins/EXT-DEMO-PLUG/Delete", ""},
		{http.MethodPost, "/Plugins/builtin-demo-plug/Uninstall", ""},
	} {
		req := httptest.NewRequest(method.m, method.path, strings.NewReader(method.body))
		req = req.WithContext(middleware.WithAuthContext(req.Context(), adminAC))
		rec := httptest.NewRecorder()
		rKV.ServeHTTP(rec, req)
		if rec.Code >= 400 {
			t.Fatalf("%s %s failed: %d %s", method.m, method.path, rec.Code, rec.Body.String())
		}
	}

	// Custom pluginUninstaller error mapping (404, 400, 500, 204)
	for _, tc := range []struct {
		err  error
		want int
	}{
		{sqlite.ErrNotFound, http.StatusNotFound},
		{errors.New("invalid plugin id"), http.StatusBadRequest},
		{errors.New("disk io failure"), http.StatusInternalServerError},
		{nil, http.StatusNoContent},
	} {
		hKV.SetPluginUninstaller(func(context.Context, string) error { return tc.err })
		req := httptest.NewRequest(http.MethodPost, "/Plugins/any-id/Delete", nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), adminAC))
		rec := httptest.NewRecorder()
		rKV.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("deletePlugin uninstaller err=%v got %d, want %d", tc.err, rec.Code, tc.want)
		}
	}
}


