package system

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/core/updater"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAdminUpdaterEndpoints(t *testing.T) {
	r, h, store, _, adminTok, viewerTok := setupSystemHandler(t)

	// Non-admin viewer is rejected (403)
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/System/UpdateInfo"},
		{http.MethodPost, "/System/CheckUpdate"},
		{http.MethodPost, "/System/UpdatePreferences"},
		{http.MethodGet, "/api/admin/reports/playback"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("X-Emby-Token", viewerTok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("viewer %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Unconfigured services return 503 for admin
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/System/UpdateInfo"},
		{http.MethodPost, "/System/CheckUpdate"},
		{http.MethodPost, "/System/UpdatePreferences"},
		{http.MethodGet, "/api/admin/reports/playback"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(`{}`))
		req.Header.Set("X-Emby-Token", adminTok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("unconfigured %s %s = %d, want 503", tc.method, tc.path, rec.Code)
		}
	}

	// Wire updater with mock GitHub release endpoint
	failNext := false
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.16.0",
			"html_url":     "https://github.com/Iky002/Ambra/releases/tag/v0.16.0",
			"published_at": "2026-12-03T00:00:00Z",
			"body":         "New release",
		})
	}))
	defer ghSrv.Close()

	upd := updater.New(store, "v0.15.0")
	upd.SetHTTPClient(ghSrv.Client())
	upd.SetCooldown(0)
	h.SetUpdater(upd)

	// Invalid JSON body on UpdatePreferences -> 400
	req := httptest.NewRequest(http.MethodPost, "/System/UpdatePreferences", bytes.NewBufferString(`{bad`))
	req.Header.Set("X-Emby-Token", adminTok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("UpdatePreferences bad json = %d, want 400", rec.Code)
	}

	// Invalid UpdateCheckUrl -> 400
	req = httptest.NewRequest(http.MethodPost, "/System/UpdatePreferences", bytes.NewBufferString(`{"UpdateCheckUrl":"ftp://bad.example.com"}`))
	req.Header.Set("X-Emby-Token", adminTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("UpdatePreferences invalid url = %d, want 400", rec.Code)
	}

	// Valid UpdatePreferences sets mock URL
	prefBody, _ := json.Marshal(map[string]any{
		"AutoCheckEnabled": true,
		"UpdateCheckUrl":   ghSrv.URL,
	})
	req = httptest.NewRequest(http.MethodPost, "/System/UpdatePreferences", bytes.NewReader(prefBody))
	req.Header.Set("X-Emby-Token", adminTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdatePreferences valid = %d %s", rec.Code, rec.Body.String())
	}

	// CheckUpdate via JSON Force:true -> 200 with UpdateAvailable=true
	req = httptest.NewRequest(http.MethodPost, "/System/CheckUpdate", bytes.NewBufferString(`{"Force":true}`))
	req.Header.Set("X-Emby-Token", adminTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("CheckUpdate = %d %s", rec.Code, rec.Body.String())
	}
	var info updater.UpdateInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode UpdateInfo: %v", err)
	}
	if !info.UpdateAvailable || info.LatestVersion != "v0.16.0" {
		t.Fatalf("unexpected UpdateInfo: %+v", info)
	}

	// GetUpdateInfo returns cached info
	req = httptest.NewRequest(http.MethodGet, "/System/UpdateInfo", nil)
	req.Header.Set("X-Emby-Token", adminTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetUpdateInfo = %d %s", rec.Code, rec.Body.String())
	}

	// GetSystemInfo exposes HasUpdateAvailable=true for admin and false for non-admin viewer
	req = httptest.NewRequest(http.MethodGet, "/System/Info", nil)
	req.Header.Set("X-Emby-Token", adminTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetSystemInfo admin = %d %s", rec.Code, rec.Body.String())
	}
	var adminSysInfo systemInfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &adminSysInfo); err != nil {
		t.Fatalf("decode admin system info: %v", err)
	}
	if !adminSysInfo.HasUpdateAvailable {
		t.Fatalf("expected HasUpdateAvailable=true for admin when update is available")
	}

	req = httptest.NewRequest(http.MethodGet, "/System/Info", nil)
	req.Header.Set("X-Emby-Token", viewerTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetSystemInfo viewer = %d %s", rec.Code, rec.Body.String())
	}
	var viewerSysInfo systemInfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &viewerSysInfo); err != nil {
		t.Fatalf("decode viewer system info: %v", err)
	}
	if viewerSysInfo.HasUpdateAvailable {
		t.Fatalf("expected HasUpdateAvailable=false for non-admin viewer")
	}

	// Upstream failure on CheckUpdate -> 502 with LastError populated
	failNext = true
	req = httptest.NewRequest(http.MethodPost, "/System/CheckUpdate?force=true", nil)
	req.Header.Set("X-Emby-Token", adminTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("CheckUpdate upstream fail = %d, want 502", rec.Code)
	}
}

func TestAdminPlaybackReportEndpoint(t *testing.T) {
	r, h, store, _, adminTok, _ := setupSystemHandler(t)
	ctx := context.Background()

	repo := sqlite.NewPlaybackHistoryRepo(store)
	h.SetPlaybackHistoryRepo(repo)

	now := time.Now().UTC().Unix()
	if err := repo.Record(ctx, sqlite.PlaybackHistoryRecord{
		UserID:          "u1",
		UserName:        "admin",
		ItemID:          "m1",
		ItemName:        "Matrix",
		ItemType:        "Movie",
		PlayMethod:      "Transcode",
		ClientName:      "Ambra Web",
		DeviceName:      "Chrome",
		DurationSeconds: 900,
		StartedAt:       now - 900,
		EndedAt:         now,
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	// Default days (30)
	req := httptest.NewRequest(http.MethodGet, "/api/admin/reports/playback", nil)
	req.Header.Set("X-Emby-Token", adminTok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetPlaybackReport default = %d %s", rec.Code, rec.Body.String())
	}
	var rep sqlite.PlaybackReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode PlaybackReport: %v", err)
	}
	if rep.Days != 30 || rep.TotalPlays != 1 || rep.TotalDurationSeconds != 900 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	// Clamping days < 1 -> 1 and days > 365 -> 365
	for _, tc := range []struct {
		query    string
		wantDays int
	}{
		{"?days=0", 1},
		{"?days=-5", 1},
		{"?days=999", 365},
		{"?days=7", 7},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/admin/reports/playback"+tc.query, nil)
		req.Header.Set("X-Emby-Token", adminTok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GetPlaybackReport%s = %d", tc.query, rec.Code)
		}
		var out sqlite.PlaybackReport
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Days != tc.wantDays {
			t.Fatalf("GetPlaybackReport%s days=%d want %d err=%v", tc.query, out.Days, tc.wantDays, err)
		}
	}
}
