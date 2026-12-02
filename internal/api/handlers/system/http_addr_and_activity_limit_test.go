package system

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestConfigurationHTTPAddrValidationAndActivityLogLimitClamp(t *testing.T) {
	r, h, _, userRepo, adminTok, _ := setupSystemHandler(t)
	ctx := context.Background()

	origAddr := h.cfg.Snapshot().HTTPAddr

	// 1. Invalid HTTPAddr values in POST /System/Configuration & /Partial return 400 without mutating config.
	invalidAddrs := []string{
		`{"HTTPAddr": 12345}`,
		`{"HTTPAddr": "http://127.0.0.1:8096"}`,
		`{"HTTPAddr": "https://example.com:8096"}`,
		`{"HTTPAddr": "127.0.0.1:8096/System/Ping"}`,
		`{"HTTPAddr": "127.0.0.1:8096?x=1"}`,
		`{"HTTPAddr": "127.0.0.1:8096#frag"}`,
		`{"HTTPAddr": "user@127.0.0.1:8096"}`,
		`{"HTTPAddr": "127.0.0.1:0"}`,
		`{"HTTPAddr": "127.0.0.1:65536"}`,
		`{"HTTPAddr": "127.0.0.1:008096"}`,
		`{"HTTPAddr": "127.0.0.1:+8096"}`,
		`{"HTTPAddr": "8096"}`,
		`{"HTTPAddr": "[1-5]:8096"}`,
		`{"HTTPAddr": "[127.0.0.1]:8096"}`,
		`{"HTTPAddr": "-badhost.local:8096"}`,
		`{"HTTPAddr": "badhost-.local:8096"}`,
		`{"HTTPAddr": "bad..local:8096"}`,
		`{"HTTPAddr": "bad_host.local:8096"}`,
		`{"HTTPAddr": ".:8096"}`,
		`{"HTTPAddr": "` + strings.Repeat("a.", 130) + `local:8096"}`,
		`{"HTTPAddr": "` + strings.Repeat("a", 64) + `.local:8096"}`,
	}
	for _, payload := range invalidAddrs {
		for _, path := range []string{"/System/Configuration", "/System/Configuration/Partial"} {
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(payload))
			req.Header.Set("X-Emby-Token", adminTok)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s with %s: expected 400 Bad Request, got %d (%s)", path, payload, rec.Code, rec.Body.String())
			}
			if got := h.cfg.Snapshot().HTTPAddr; got != origAddr {
				t.Fatalf("invalid HTTPAddr mutated config: got %q, want %q", got, origAddr)
			}
		}
	}

	// 2. Valid HTTPAddr values succeed and normalize cleanly.
	validCases := []struct {
		input string
		want  string
	}{
		{":8096", ":8096"},
		{"0.0.0.0:8097", "0.0.0.0:8097"},
		{"[::]:8098", "[::]:8098"},
		{"[::1]:8099", "[::1]:8099"},
		{"ambra-host.local:8100", "ambra-host.local:8100"},
	}
	for _, tc := range validCases {
		req := httptest.NewRequest(http.MethodPost, "/System/Configuration/Partial",
			bytes.NewBufferString(fmt.Sprintf(`{"HTTPAddr":%q}`, tc.input)))
		req.Header.Set("X-Emby-Token", adminTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("valid HTTPAddr %q expected 204, got %d (%s)", tc.input, rec.Code, rec.Body.String())
		}
		if got := h.cfg.Snapshot().HTTPAddr; got != tc.want {
			t.Fatalf("HTTPAddr %q: got %q, want %q", tc.input, got, tc.want)
		}
	}

	// 3. GET /System/ActivityLog/Entries clamps Limit: <= 0 -> 100, > 500 -> 500.
	for i := 0; i < 520; i++ {
		if err := userRepo.CreateActivityLog(ctx, &sqlite.ActivityLogRecord{
			Name:     fmt.Sprintf("Entry-%03d", i),
			Type:     "System",
			Severity: "Info",
		}); err != nil {
			t.Fatal(err)
		}
	}

	queryCount := func(query string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/System/ActivityLog/Entries"+query, nil)
		req.Header.Set("X-Emby-Token", adminTok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /System/ActivityLog/Entries%s: %d %s", query, rec.Code, rec.Body.String())
		}
		var qr dto.QueryResult[ActivityLogEntryDto]
		if err := json.Unmarshal(rec.Body.Bytes(), &qr); err != nil {
			t.Fatal(err)
		}
		return len(qr.Items)
	}

	if got := queryCount(""); got != 100 {
		t.Fatalf("default Limit expected 100 items, got %d", got)
	}
	if got := queryCount("?Limit=0"); got != 100 {
		t.Fatalf("Limit=0 expected 100 items, got %d", got)
	}
	if got := queryCount("?Limit=-10"); got != 100 {
		t.Fatalf("Limit=-10 expected 100 items, got %d", got)
	}
	if got := queryCount("?Limit=5000"); got != 500 {
		t.Fatalf("Limit=5000 expected clamped 500 items, got %d", got)
	}
}
