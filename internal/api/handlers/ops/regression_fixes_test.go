package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestWatchPartyConcurrentListGetJoinRace(t *testing.T) {
	_, mux, _, _, _ := setupOpsTest(t)

	createRes := doReq(t, mux, http.MethodPost, "/Parties", map[string]any{
		"Name":       "RaceRoom",
		"HostUserId": "host-1",
		"IsPublic":   true,
	})
	if createRes.Code != http.StatusOK {
		t.Fatalf("create party failed: %d %s", createRes.Code, createRes.Body.String())
	}
	var created Party
	if err := json.Unmarshal(createRes.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal party: %v", err)
	}

	var wg sync.WaitGroup
	// Concurrent joiners appending to Party.Members
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				uid := fmt.Sprintf("user-%d-%d", worker, j)
				body, _ := json.Marshal(map[string]any{"UserId": uid})
				req := httptest.NewRequest(http.MethodPost, "/Parties/"+created.Id+"/Join", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("join failed: %d %s", rec.Code, rec.Body.String())
					return
				}
			}
		}(i)
	}
	// Concurrent readers hitting GET /Parties and GET /Parties/{Id}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				reqList := httptest.NewRequest(http.MethodGet, "/Parties", nil)
				recList := httptest.NewRecorder()
				mux.ServeHTTP(recList, reqList)
				if recList.Code != http.StatusOK {
					t.Errorf("list parties failed: %d", recList.Code)
					return
				}

				reqGet := httptest.NewRequest(http.MethodGet, "/Parties/"+created.Id, nil)
				recGet := httptest.NewRecorder()
				mux.ServeHTTP(recGet, reqGet)
				if recGet.Code != http.StatusOK {
					t.Errorf("get party failed: %d", recGet.Code)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestConnectExchangeAndPending(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(dir, "connect.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	userRepo := sqlite.NewUserRepo(st)
	ctx := context.Background()
	u := &sqlite.UserRecord{
		ID:       guid.New(),
		Name:     "alice",
		IsAdmin:  false,
	}
	if err := userRepo.CreateUser(ctx, u); err != nil {
		t.Fatalf("create user: %v", err)
	}

	cfg := config.Default(dir)
	cfg.DataDir = dir
	h := New(st, cfg, userRepo, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(c context.Context) string {
			if ac, ok := middleware.AuthFromContext(c); ok && ac != nil {
				return ac.UserID()
			}
			return ""
		},
	})

	callWithAuth := func(method, path string, body any, ac *middleware.AuthContext) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if ac != nil {
			req = req.WithContext(middleware.WithAuthContext(req.Context(), ac))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	aliceAC := &middleware.AuthContext{
		User:  u,
		Token: "tok-alice-123",
	}

	// Unlinked user -> 401
	if rec := callWithAuth(http.MethodPost, "/Connect/Exchange", map[string]any{"ConnectUserId": "emby_alice"}, aliceAC); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 before linking, got %d: %s", rec.Code, rec.Body.String())
	}

	// Pending link (IsPending: true) must be rejected with 401 Unauthorized
	linkedAt := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	pendingRaw, _ := json.Marshal(map[string]any{
		"UserId":          u.ID,
		"ConnectUsername": "emby_alice",
		"LinkedAt":        linkedAt,
		"IsPending":       true,
	})
	if err := userRepo.SetServerConfig(ctx, "user_connect_link:"+guid.Normalize(u.ID), string(pendingRaw)); err != nil {
		t.Fatalf("save pending connect link: %v", err)
	}
	if rec := callWithAuth(http.MethodPost, "/Connect/Exchange", map[string]any{"ConnectUserId": "emby_alice"}, aliceAC); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for pending connect link, got %d: %s", rec.Code, rec.Body.String())
	}

	// Persist confirmed user_connect_link:<uid> record (matching compatcore format)
	rawLink, _ := json.Marshal(map[string]any{
		"UserId":          u.ID,
		"ConnectUsername": "emby_alice",
		"LinkedAt":        linkedAt,
	})
	if err := userRepo.SetServerConfig(ctx, "user_connect_link:"+guid.Normalize(u.ID), string(rawLink)); err != nil {
		t.Fatalf("save connect link: %v", err)
	}

	// Mismatched ConnectUserId -> 401
	if rec := callWithAuth(http.MethodPost, "/Connect/Exchange", map[string]any{"ConnectUserId": "wrong_user"}, aliceAC); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for mismatched ConnectUserId, got %d", rec.Code)
	}

	// Matching ConnectUserId -> 200 with LocalUserId, AccessToken, ConnectUserId and private, no-store
	rec := callWithAuth(http.MethodPost, "/Connect/Exchange", map[string]any{"ConnectUserId": "emby_alice"}, aliceAC)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for linked ConnectUserId, got %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("expected Cache-Control private, no-store, got %q", cc)
	}
	var exResp struct {
		LocalUserId   string `json:"LocalUserId"`
		AccessToken   string `json:"AccessToken"`
		ConnectUserId string `json:"ConnectUserId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exResp); err != nil {
		t.Fatalf("unmarshal exchange response: %v", err)
	}
	if exResp.LocalUserId != guid.Normalize(u.ID) || exResp.AccessToken != "tok-alice-123" || exResp.ConnectUserId != "emby_alice" {
		t.Fatalf("unexpected exchange response: %+v", exResp)
	}

	// GET /Connect/Pending returns the persisted connect link
	pendRec := callWithAuth(http.MethodGet, "/Connect/Pending", nil, nil)
	if pendRec.Code != http.StatusOK {
		t.Fatalf("GET /Connect/Pending failed: %d %s", pendRec.Code, pendRec.Body.String())
	}
	var pending []ConnectPending
	if err := json.Unmarshal(pendRec.Body.Bytes(), &pending); err != nil {
		t.Fatalf("unmarshal pending: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 connect link in /Connect/Pending, got %d: %+v", len(pending), pending)
	}
	if pending[0].ConnectUserId != "emby_alice" || pending[0].UserName != "alice" || pending[0].Id != guid.Normalize(u.ID) {
		t.Fatalf("unexpected pending entry: %+v", pending[0])
	}
}

func TestInstallPackageValidationAndMetadata(t *testing.T) {
	_, mux, _, _, _ := setupOpsTest(t)

	// Unknown package -> 404
	if rec := doReq(t, mux, http.MethodPost, "/Packages/Installed/no-such-plugin", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown package, got %d", rec.Code)
	}

	// Oversized version -> 400
	longVer := strings.Repeat("1", 65)
	if rec := doReq(t, mux, http.MethodPost, "/Packages/Installed/ambra-tmdb?version="+longVer, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized version, got %d", rec.Code)
	}

	// Valid catalog version -> Completed with real metadata
	okRec := doReq(t, mux, http.MethodPost, "/Packages/Installed/ambra-tmdb", nil)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for catalog package, got %d: %s", okRec.Code, okRec.Body.String())
	}
	var okInst InstallationInfo
	if err := json.Unmarshal(okRec.Body.Bytes(), &okInst); err != nil {
		t.Fatalf("unmarshal okInst: %v", err)
	}
	if okInst.Status != "Completed" || okInst.PercentDone != 100 || okInst.PackageId != "ambra-tmdb" || !okInst.IsBuiltIn || okInst.ResolvedVersion != config.ServerVersion {
		t.Fatalf("unexpected completed install metadata: %+v", okInst)
	}

	// Unavailable version -> honest VersionUnavailable status & metadata
	unavailRec := doReq(t, mux, http.MethodPost, "/Packages/Installed/ambra-tmdb?version=9.9.9", nil)
	if unavailRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for unavailable version record, got %d", unavailRec.Code)
	}
	var unavailInst InstallationInfo
	if err := json.Unmarshal(unavailRec.Body.Bytes(), &unavailInst); err != nil {
		t.Fatalf("unmarshal unavailInst: %v", err)
	}
	if unavailInst.Status != "VersionUnavailable" || unavailInst.PercentDone != 0 || unavailInst.ResolvedVersion != config.ServerVersion || unavailInst.Message == "" {
		t.Fatalf("expected honest VersionUnavailable metadata, got %+v", unavailInst)
	}
}

func TestUIViewAndUICommandPersistence(t *testing.T) {
	_, mux, _, cfg, _ := setupOpsTest(t)

	cfg.Update(func(c *config.Config) {
		c.ServerName = "Configured Ambra"
	})

	// GET /UI/View reflects current cfg.ServerName
	viewRec := doReq(t, mux, http.MethodGet, "/UI/View?PageId=general", nil)
	if viewRec.Code != http.StatusOK {
		t.Fatalf("GET /UI/View status=%d", viewRec.Code)
	}
	var view UIView
	if err := json.Unmarshal(viewRec.Body.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal UIView: %v", err)
	}
	if len(view.Controls) == 0 || view.Controls[0]["Value"] != "Configured Ambra" {
		t.Fatalf("expected UIView to reflect cfg ServerName, got %+v", view.Controls)
	}

	// POST /UI/Command rejects control chars in serverName
	badRec := doReq(t, mux, http.MethodPost, "/UI/Command", map[string]any{
		"PageId":    "general",
		"CommandId": "save",
		"Data":      map[string]any{"serverName": "Bad\nName"},
	})
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for control char serverName, got %d", badRec.Code)
	}

	// POST /UI/Command applies serverName update and persists to cfg & UIView
	cmdRec := doReq(t, mux, http.MethodPost, "/UI/Command", map[string]any{
		"PageId":    "general",
		"CommandId": "save",
		"Data":      map[string]any{"serverName": "Updated Via UI"},
	})
	if cmdRec.Code != http.StatusOK {
		t.Fatalf("POST /UI/Command failed: %d %s", cmdRec.Code, cmdRec.Body.String())
	}
	if got := cfg.Snapshot().ServerName; got != "Updated Via UI" {
		t.Fatalf("expected cfg.ServerName to be updated, got %q", got)
	}

	viewRec2 := doReq(t, mux, http.MethodGet, "/UI/View?PageId=general", nil)
	var view2 UIView
	_ = json.Unmarshal(viewRec2.Body.Bytes(), &view2)
	if len(view2.Controls) == 0 || view2.Controls[0]["Value"] != "Updated Via UI" {
		t.Fatalf("expected UIView to reflect updated ServerName, got %+v", view2.Controls)
	}
}
