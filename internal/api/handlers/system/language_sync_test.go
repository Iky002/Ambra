package system

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUpdateConfiguration_SyncsTMDBLanguageFromPreferredMetadataLanguage(t *testing.T) {
	r, h, _, _, adminTok, _ := setupSystemHandler(t)

	// 1. Updating PreferredMetadataLanguage without explicit TMDBLanguage syncs cfg.TMDBLanguage.
	req := httptest.NewRequest(http.MethodPost, "/System/Configuration", bytes.NewBufferString(`{"PreferredMetadataLanguage":"ja-JP"}`))
	req.Header.Set("X-Emby-Token", adminTok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /System/Configuration expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := h.cfg.Snapshot().TMDBLanguage; got != "ja-JP" {
		t.Fatalf("expected cfg.TMDBLanguage synced to %q, got %q", "ja-JP", got)
	}

	// 2. When TMDBLanguage IS explicitly supplied alongside PreferredMetadataLanguage, explicit TMDBLanguage wins.
	req = httptest.NewRequest(http.MethodPost, "/System/Configuration", bytes.NewBufferString(`{"PreferredMetadataLanguage":"fr-FR","TMDBLanguage":"en-US"}`))
	req.Header.Set("X-Emby-Token", adminTok)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /System/Configuration expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := h.cfg.Snapshot().TMDBLanguage; got != "en-US" {
		t.Fatalf("expected explicit cfg.TMDBLanguage %q preserved, got %q", "en-US", got)
	}
}
