package compatext

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/handlers/livetv"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAvailableRecordingOptionsReadsLiveTVConfig(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(dir, "livetv_opts.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default(dir)
	cfg.DataDir = dir
	userRepo := sqlite.NewUserRepo(st)

	h := New(st, cfg)
	h.SetUserRepo(userRepo)
	router := h.BuildRouter(AuthFuncs{})

	adminRec := &sqlite.UserRecord{
		ID:      "admin-1",
		Name:    "admin",
		IsAdmin: true,
		Policy:  dto.UserPolicy{IsAdministrator: true, EnableLiveTvAccess: true, EnableLiveTvManagement: true},
	}
	guestRec := &sqlite.UserRecord{
		ID:      "guest-1",
		Name:    "guest",
		IsAdmin: false,
		Policy:  dto.UserPolicy{EnableLiveTvAccess: true},
	}
	if err := userRepo.CreateUser(context.Background(), adminRec); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if err := userRepo.CreateUser(context.Background(), guestRec); err != nil {
		t.Fatalf("create guest: %v", err)
	}
	adminAC := &middleware.AuthContext{User: adminRec}
	guestAC := &middleware.AuthContext{User: guestRec}

	callAs := func(ac *middleware.AuthContext) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/LiveTv/AvailableRecordingOptions", nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), ac))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("AvailableRecordingOptions status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return out
	}

	// 1. Defaults when no LiveTV config is persisted
	defOpts := callAs(adminAC)
	if defOpts["PrePaddingSeconds"] != float64(60) || defOpts["PostPaddingSeconds"] != float64(120) || defOpts["EnableRecordingSubfolders"] != true {
		t.Fatalf("unexpected default recording options: %+v", defOpts)
	}

	// 2. Persist real named:livetv DVR config in server_config
	customCfg := `{
		"RecordingPath": "/srv/dvr/default",
		"MovieRecordingPath": "/srv/dvr/movies",
		"SeriesRecordingPath": "/srv/dvr/series",
		"PrePaddingSeconds": 180,
		"PostPaddingSeconds": 300,
		"EnableRecordingSubfolders": false,
		"RecordingPostProcessor": "/usr/local/bin/postproc.sh"
	}`
	if err := userRepo.SetServerConfig(context.Background(), "named:livetv", customCfg); err != nil {
		t.Fatalf("save named:livetv: %v", err)
	}

	// Admin sees full configured paths and padding
	adminOpts := callAs(adminAC)
	if adminOpts["DefaultRecordingPath"] != "/srv/dvr/default" ||
		adminOpts["MovieRecordingPath"] != "/srv/dvr/movies" ||
		adminOpts["SeriesRecordingPath"] != "/srv/dvr/series" ||
		adminOpts["PrePaddingSeconds"] != float64(180) ||
		adminOpts["PostPaddingSeconds"] != float64(300) ||
		adminOpts["EnableRecordingSubfolders"] != false ||
		adminOpts["RecordingPostProcessor"] != "/usr/local/bin/postproc.sh" {
		t.Fatalf("admin did not receive configured LiveTV recording options: %+v", adminOpts)
	}

	// Non-admin still has physical paths redacted, while seeing non-path padding/subfolder settings
	guestOpts := callAs(guestAC)
	if guestOpts["DefaultRecordingPath"] != "" || guestOpts["MovieRecordingPath"] != "" || guestOpts["SeriesRecordingPath"] != "" || guestOpts["RecordingPostProcessor"] != "" {
		t.Fatalf("expected physical paths redacted for non-admin, got %+v", guestOpts)
	}
	if guestOpts["PrePaddingSeconds"] != float64(180) || guestOpts["PostPaddingSeconds"] != float64(300) || guestOpts["EnableRecordingSubfolders"] != false {
		t.Fatalf("expected non-path DVR settings for non-admin, got %+v", guestOpts)
	}
}

func TestResetTunerExposesResetTimestampAndRefreshesTuner(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(dir, "livetv_reset.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default(dir)
	cfg.DataDir = dir

	lt := livetv.New(st, cfg)
	t.Cleanup(lt.Close)
	ltMux := http.NewServeMux()
	lt.RegisterRoutes(ltMux, livetv.AuthFuncs{})

	m3u := "#EXTM3U\n#EXTINF:-1 tvg-id=\"ch1\",News 1\nhttp://example.invalid/live/1.ts\n"
	addBody, _ := json.Marshal(map[string]any{
		"Type":         "m3u",
		"FriendlyName": "TestM3U",
		"M3UContent":   m3u,
	})
	addRec := httptest.NewRecorder()
	ltMux.ServeHTTP(addRec, httptest.NewRequest(http.MethodPost, "/LiveTv/TunerHosts", strings.NewReader(string(addBody))))
	if addRec.Code != http.StatusOK {
		t.Fatalf("add tuner failed: %d %s", addRec.Code, addRec.Body.String())
	}
	var added struct {
		Id string `json:"Id"`
	}
	_ = json.Unmarshal(addRec.Body.Bytes(), &added)
	if added.Id == "" {
		t.Fatal("expected non-empty tuner id")
	}

	h := New(st, cfg)
	h.SetLiveTV(lt)
	router := h.BuildRouter(AuthFuncs{})

	// Before reset: LastResetAt is nil
	listBefore := httptest.NewRecorder()
	router.ServeHTTP(listBefore, httptest.NewRequest(http.MethodGet, "/LiveTv/TunerHosts", nil))
	var tunersBefore []liveTVTunerHost
	_ = json.Unmarshal(listBefore.Body.Bytes(), &tunersBefore)
	if len(tunersBefore) != 1 || tunersBefore[0].LastResetAt != nil {
		t.Fatalf("expected 1 tuner with nil LastResetAt before reset, got %+v", tunersBefore)
	}

	// Reset tuner -> 204
	resetRec := httptest.NewRecorder()
	router.ServeHTTP(resetRec, httptest.NewRequest(http.MethodPost, "/LiveTv/Tuners/"+added.Id+"/Reset", nil))
	if resetRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 from ResetTuner, got %d: %s", resetRec.Code, resetRec.Body.String())
	}

	// After reset: GET /LiveTv/TunerHosts exposes LastResetAt
	listAfter := httptest.NewRecorder()
	router.ServeHTTP(listAfter, httptest.NewRequest(http.MethodGet, "/LiveTv/TunerHosts", nil))
	var tunersAfter []liveTVTunerHost
	_ = json.Unmarshal(listAfter.Body.Bytes(), &tunersAfter)
	if len(tunersAfter) != 1 || tunersAfter[0].LastResetAt == nil || tunersAfter[0].LastResetAt.IsZero() {
		t.Fatalf("expected LastResetAt populated after ResetTuner, got %+v", tunersAfter)
	}
}

func TestResetTunerRejectsEmptyID(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(dir, "livetv_reset_empty.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default(dir)
	cfg.DataDir = dir
	h := New(st, cfg)
	router := h.BuildRouter(AuthFuncs{})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/LiveTv/Tuners/%20%20/Reset", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for whitespace-only tuner id, got %d: %s", rec.Code, rec.Body.String())
	}

	h.mu.RLock()
	_, hasEmpty := h.state.TunerResetAt[""]
	h.mu.RUnlock()
	if hasEmpty {
		t.Fatal("expected empty tuner id not to be recorded in TunerResetAt")
	}
}
