package ops

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/handlers/system"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestConcurrentSetupAdminAndStartupUserNeverCreatesTwoAdmins(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(filepath.Join(dir, "setup_race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	userRepo := sqlite.NewUserRepo(store)
	authSvc := auth.NewService(userRepo, cfg)
	authMW := middleware.NewAuth(authSvc, nil)

	// Mount /api/setup/admin via system.Handler
	sysH := system.NewHandler(cfg, userRepo, plugins.NewRegistry()).WithSetupDeps(system.SetupDeps{
		Auth: authSvc,
	})
	sysRouter := chi.NewRouter()
	system.RegisterSetupRoutes(sysRouter, authMW, sysH)

	// Mount /Startup/User via ops.Handler sharing the same authSvc
	opsH := New(store, cfg, userRepo, nil)
	opsH.SetAuthService(authSvc)
	opsMux := http.NewServeMux()
	opsH.RegisterRoutes(opsMux, AuthFuncs{
		RequireAuth:  authMW.RequireAuth,
		RequireAdmin: authMW.RequireAdmin,
	})

	const perEndpoint = 4
	startCh := make(chan struct{})
	var succeeded atomic.Int32
	var forbidden atomic.Int32
	var wg sync.WaitGroup

	for i := 0; i < perEndpoint; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			body := fmt.Sprintf(`{"username":"setup_admin_%d","password":"Password123!"}`, idx)
			req := httptest.NewRequest(http.MethodPost, "/api/setup/admin", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "127.0.0.1:41000"
			rec := httptest.NewRecorder()
			sysRouter.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusOK:
				succeeded.Add(1)
			case http.StatusForbidden:
				forbidden.Add(1)
			default:
				t.Errorf("/api/setup/admin worker %d unexpected status %d: %s", idx, rec.Code, rec.Body.String())
			}
		}(i)

		go func(idx int) {
			defer wg.Done()
			<-startCh
			body := fmt.Sprintf(`{"Name":"startup_admin_%d","Password":"Password123!"}`, idx)
			req := httptest.NewRequest(http.MethodPost, "/Startup/User", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "127.0.0.1:42000"
			rec := httptest.NewRecorder()
			opsMux.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusNoContent:
				succeeded.Add(1)
			case http.StatusForbidden:
				forbidden.Add(1)
			default:
				t.Errorf("/Startup/User worker %d unexpected status %d: %s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}

	close(startCh)
	wg.Wait()

	if succeeded.Load() != 1 {
		t.Fatalf("expected exactly 1 initial admin creation to succeed across /api/setup/admin and /Startup/User, got %d (forbidden=%d)", succeeded.Load(), forbidden.Load())
	}
	if forbidden.Load() != 2*perEndpoint-1 {
		t.Fatalf("expected %d losing concurrent requests to receive 403, got %d", 2*perEndpoint-1, forbidden.Load())
	}
	count, err := userRepo.CountUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 user in database after concurrent setup race, got %d", count)
	}
}
