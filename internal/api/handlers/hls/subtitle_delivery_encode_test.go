package hls

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestFullSubtitleDeliveryEncodePersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(dir, "hls_sub.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(dir)
	cfg.DataDir = dir

	h := New(sqlite.NewLibraryRepo(st), nil, cfg)
	h.SetUserRepo(userRepo)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(context.Context) string { return "user-1" },
	})

	// 1. Invalid JSON -> 400
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, httptest.NewRequest(http.MethodPost, "/Encoding/FullSubtitleDeliveryEncode", strings.NewReader("{bad")))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON, got %d", badRec.Code)
	}

	// 2. Valid preference payload -> 200 and persisted in DB & memory
	payload := `{"Enabled":false,"SubtitleMethod":"Encode","SubtitleCodec":"ass","AllowBurnIn":true,"DeviceId":"dev-1"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/Encoding/FullSubtitleDeliveryEncode", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Status     string                           `json:"Status"`
		Preference SubtitleDeliveryEncodePreference `json:"Preference"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Status != "Accepted" || resp.Preference.Enabled != false || resp.Preference.SubtitleMethod != "Encode" || resp.Preference.SubtitleCodec != "ass" || resp.Preference.DeviceId != "dev-1" {
		t.Fatalf("unexpected preference response: %+v", resp)
	}
	if resp.Preference.AllowBurnIn == nil || !*resp.Preference.AllowBurnIn {
		t.Fatalf("expected AllowBurnIn=true, got %+v", resp.Preference.AllowBurnIn)
	}

	// 3. Verify a fresh handler backed by the same DB reads the persisted preference
	h2 := New(sqlite.NewLibraryRepo(st), nil, cfg)
	h2.SetUserRepo(userRepo)
	got, ok := h2.GetSubtitleDeliveryEncodePreference(context.Background())
	if !ok {
		t.Fatal("expected persisted subtitle delivery encode preference to be found")
	}
	if got.Enabled != false || got.SubtitleMethod != "Encode" || got.SubtitleCodec != "ass" || got.DeviceId != "dev-1" {
		t.Fatalf("persisted preference mismatch: %+v", got)
	}
}

func TestFullSubtitleDeliveryEncodeRequiresAdmin(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(dir, "hls_sub_admin.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(dir)
	cfg.DataDir = dir

	h := New(sqlite.NewLibraryRepo(st), nil, cfg)
	h.SetUserRepo(userRepo)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		RequireAuth: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test-Role") == "" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
			})
		},
		RequireAdmin: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test-Role") != "admin" {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
			})
		},
		UserIDFromCtx: func(context.Context) string { return "user-1" },
	})

	payload := `{"Enabled":false,"SubtitleMethod":"Encode","SubtitleCodec":"ass","AllowBurnIn":true,"DeviceId":"dev-1"}`

	// Non-admin user receives 403 Forbidden and cannot modify global config
	nonAdminReq := httptest.NewRequest(http.MethodPost, "/Encoding/FullSubtitleDeliveryEncode", strings.NewReader(payload))
	nonAdminReq.Header.Set("Content-Type", "application/json")
	nonAdminReq.Header.Set("X-Test-Role", "user")
	nonAdminRec := httptest.NewRecorder()
	mux.ServeHTTP(nonAdminRec, nonAdminReq)
	if nonAdminRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for non-admin, got %d: %s", nonAdminRec.Code, nonAdminRec.Body.String())
	}
	if _, ok := h.GetSubtitleDeliveryEncodePreference(context.Background()); ok {
		t.Fatal("expected non-admin request not to modify global subtitle delivery encode preference")
	}

	// Admin user succeeds (200 OK) and persists global config
	adminReq := httptest.NewRequest(http.MethodPost, "/Encoding/FullSubtitleDeliveryEncode", strings.NewReader(payload))
	adminReq.Header.Set("Content-Type", "application/json")
	adminReq.Header.Set("X-Test-Role", "admin")
	adminRec := httptest.NewRecorder()
	mux.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for admin, got %d: %s", adminRec.Code, adminRec.Body.String())
	}
	got, ok := h.GetSubtitleDeliveryEncodePreference(context.Background())
	if !ok || got.Enabled != false || got.SubtitleCodec != "ass" {
		t.Fatalf("expected admin update to persist, got ok=%v pref=%+v", ok, got)
	}
}
