package ops

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestStartupConfigurationInvokesTMDBChangedCallback(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "ops_tmdb_cb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := config.Default(dir)
	userRepo := sqlite.NewUserRepo(store)
	bus := eventbus.New()
	defer bus.Close(t.Context())

	h := New(store, cfg, userRepo, bus)
	defer h.Close()

	var cbCalls atomic.Int32
	h.SetOnTMDBConfigChanged(func() {
		cbCalls.Add(1)
	})

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// Updating only ServerName should NOT trigger TMDB callback.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/Startup/Configuration", bytes.NewBufferString(`{"ServerName":"Renamed"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if cbCalls.Load() != 0 {
		t.Fatalf("expected 0 TMDB sync calls when only ServerName changed, got %d", cbCalls.Load())
	}

	// Updating PreferredMetadataLanguage triggers TMDB callback.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/Startup/Configuration", bytes.NewBufferString(`{"PreferredMetadataLanguage":"en-US"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if cbCalls.Load() != 1 {
		t.Fatalf("expected 1 TMDB sync call after language update, got %d", cbCalls.Load())
	}

	// Updating MetadataCountryCode triggers TMDB callback.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/Startup/Configuration", bytes.NewBufferString(`{"MetadataCountryCode":"US"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if cbCalls.Load() != 2 {
		t.Fatalf("expected 2 TMDB sync calls after country code update, got %d", cbCalls.Load())
	}
}
