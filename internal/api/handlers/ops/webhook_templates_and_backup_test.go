package ops

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWebhookPlatformTemplatesAndFormatValidation(t *testing.T) {
	h, mux, _, _, _ := setupOpsTest(t)

	var (
		mu       sync.Mutex
		received []map[string]any
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		mu.Lock()
		received = append(received, m)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	h.SetHTTPClient(ts.Client())

	// Reject unsupported format on create and test
	if rec := doReq(t, mux, http.MethodPost, "/Webhooks", map[string]any{
		"Name":   "Bad",
		"Url":    ts.URL,
		"Format": "unknown_platform",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported Format on create, got %d", rec.Code)
	}
	if rec := doReq(t, mux, http.MethodPost, "/Webhooks/Test", map[string]any{
		"Url":    ts.URL,
		"Format": "unknown_platform",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported Format on test, got %d", rec.Code)
	}

	payload := WebhookPayload{
		Event:     "LibraryChanged",
		ServerId:  "srv-1",
		Timestamp: time.Now().UTC(),
		Data:      map[string]any{"Message": "Added <Movie & Show>"},
	}

	// 1. Telegram (with chat_id query param and HTML escaping)
	if code, err := h.sendWebhook(context.Background(), WebhookConfig{
		Url:    ts.URL + "/sendMessage?chat_id=123456",
		Format: "telegram",
	}, payload); err != nil || code != http.StatusOK {
		t.Fatalf("telegram sendWebhook failed: code=%d err=%v", code, err)
	}

	// 2. Bark
	if code, err := h.sendWebhook(context.Background(), WebhookConfig{
		Url:    ts.URL + "/bark",
		Format: "bark",
	}, payload); err != nil || code != http.StatusOK {
		t.Fatalf("bark sendWebhook failed: code=%d err=%v", code, err)
	}

	// 3. WeCom
	if code, err := h.sendWebhook(context.Background(), WebhookConfig{
		Url:    ts.URL + "/wecom",
		Format: "wecom",
	}, payload); err != nil || code != http.StatusOK {
		t.Fatalf("wecom sendWebhook failed: code=%d err=%v", code, err)
	}

	// 4. Discord
	if code, err := h.sendWebhook(context.Background(), WebhookConfig{
		Url:    ts.URL + "/discord",
		Format: "discord",
	}, payload); err != nil || code != http.StatusOK {
		t.Fatalf("discord sendWebhook failed: code=%d err=%v", code, err)
	}

	// 5. Default Ambra JSON
	if code, err := h.sendWebhook(context.Background(), WebhookConfig{
		Url:    ts.URL + "/ambra",
		Format: "ambra",
	}, payload); err != nil || code != http.StatusOK {
		t.Fatalf("ambra sendWebhook failed: code=%d err=%v", code, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 5 {
		t.Fatalf("expected 5 webhook deliveries, got %d", len(received))
	}

	// Verify Telegram payload
	if received[0]["parse_mode"] != "HTML" || received[0]["chat_id"] != "123456" {
		t.Errorf("unexpected telegram payload: %+v", received[0])
	}
	if txt, _ := received[0]["text"].(string); !strings.Contains(txt, "&lt;Movie &amp; Show&gt;") {
		t.Errorf("telegram text should be HTML-escaped, got %q", txt)
	}

	// Verify Bark payload
	if received[1]["group"] != "Ambra" || received[1]["body"] != "Added <Movie & Show>" {
		t.Errorf("unexpected bark payload: %+v", received[1])
	}

	// Verify WeCom payload
	if received[2]["msgtype"] != "markdown" {
		t.Errorf("unexpected wecom payload: %+v", received[2])
	}
	md, _ := received[2]["markdown"].(map[string]any)
	if content, _ := md["content"].(string); !strings.HasPrefix(content, "### Ambra: LibraryChanged\n") {
		t.Errorf("unexpected wecom markdown content: %q", content)
	}

	// Verify Discord payload
	if content, _ := received[3]["content"].(string); !strings.HasPrefix(content, "**Ambra: LibraryChanged**\n") {
		t.Errorf("unexpected discord content: %q", content)
	}

	// Verify default Ambra payload
	if received[4]["Event"] != "LibraryChanged" || received[4]["ServerId"] != "srv-1" {
		t.Errorf("unexpected default ambra payload: %+v", received[4])
	}

	// Create webhook with Format via API and verify it persists
	createRec := doReq(t, mux, http.MethodPost, "/Webhooks", map[string]any{
		"Name":    "Discord Alerts",
		"Url":     ts.URL + "/hook",
		"Format":  "Discord",
		"Enabled": true,
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("create webhook failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created WebhookConfig
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	if created.Format != "discord" {
		t.Fatalf("expected normalized Format=discord, got %q", created.Format)
	}

	// Test webhook by Id with Format override
	testRec := doReq(t, mux, http.MethodPost, "/Webhooks/Test", map[string]any{
		"Id":     created.Id,
		"Format": "bark",
	})
	if testRec.Code != http.StatusOK {
		t.Fatalf("test webhook failed: %d %s", testRec.Code, testRec.Body.String())
	}
}

func TestCreateAutoBackupPruningAndDownloadDelete(t *testing.T) {
	h, mux, _, _, _ := setupOpsTest(t)

	// Create 4 auto backups with maxKeep=2 -> only 2 newest .zip files must remain
	var last BackupInfo
	for i := 0; i < 4; i++ {
		info, err := h.CreateAutoBackup(context.Background(), 2)
		if err != nil {
			t.Fatalf("CreateAutoBackup(%d) failed: %v", i, err)
		}
		last = info
		// Slight sleep so modtimes/timestamps strictly advance
		time.Sleep(5 * time.Millisecond)
	}

	entries, err := os.ReadDir(h.backupsDir())
	if err != nil {
		t.Fatal(err)
	}
	zipCount := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".zip") {
			zipCount++
		}
	}
	if zipCount != 2 {
		t.Fatalf("expected 2 backups remaining after pruning (maxKeep=2), got %d", zipCount)
	}

	// Default maxKeep=0 falls back to 7
	if _, err := h.CreateAutoBackup(context.Background(), 0); err != nil {
		t.Fatalf("CreateAutoBackup(0) failed: %v", err)
	}

	// Download valid backup
	dlRec := doReq(t, mux, http.MethodGet, "/BackupRestore/Backups/"+last.Name+"/Download", nil)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download backup status=%d body=%s", dlRec.Code, dlRec.Body.String())
	}
	if cd := dlRec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, last.Name) {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}
	if dlRec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("unexpected Content-Type: %q", dlRec.Header().Get("Content-Type"))
	}
	if dlRec.Body.Len() == 0 {
		t.Fatal("expected non-empty downloaded backup body")
	}

	// Reject bad filenames, unsupported extensions, missing files, and symlinks on Download & Delete
	for _, bad := range []string{"..%2Fescape.zip", ".hidden.zip", "notes.txt"} {
		if r := doReq(t, mux, http.MethodGet, "/BackupRestore/Backups/"+bad+"/Download", nil); r.Code != http.StatusBadRequest {
			t.Errorf("Download(%q) expected 400, got %d", bad, r.Code)
		}
		if r := doReq(t, mux, http.MethodDelete, "/BackupRestore/Backups/"+bad, nil); r.Code != http.StatusBadRequest {
			t.Errorf("Delete(%q) expected 400, got %d", bad, r.Code)
		}
	}
	if r := doReq(t, mux, http.MethodGet, "/BackupRestore/Backups/missing.zip/Download", nil); r.Code != http.StatusNotFound {
		t.Errorf("Download missing expected 404, got %d", r.Code)
	}
	if r := doReq(t, mux, http.MethodDelete, "/BackupRestore/Backups/missing.zip", nil); r.Code != http.StatusNotFound {
		t.Errorf("Delete missing expected 404, got %d", r.Code)
	}

	// Symlink containment check
	outside := filepath.Join(t.TempDir(), "outside.zip")
	_ = os.WriteFile(outside, []byte("PK\x03\x04"), 0o600)
	symPath := filepath.Join(h.backupsDir(), "escape-link.zip")
	if err := os.Symlink(outside, symPath); err == nil {
		if r := doReq(t, mux, http.MethodGet, "/BackupRestore/Backups/escape-link.zip/Download", nil); r.Code != http.StatusBadRequest {
			t.Errorf("Download symlink expected 400, got %d", r.Code)
		}
		if r := doReq(t, mux, http.MethodDelete, "/BackupRestore/Backups/escape-link.zip", nil); r.Code != http.StatusBadRequest {
			t.Errorf("Delete symlink expected 400, got %d", r.Code)
		}
	}

	// Delete valid backup
	delRec := doReq(t, mux, http.MethodDelete, "/BackupRestore/Backups/"+last.Name, nil)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE backup expected 204, got %d %s", delRec.Code, delRec.Body.String())
	}
	if _, err := os.Stat(last.Path); !os.IsNotExist(err) {
		t.Fatalf("expected backup file %q to be deleted", last.Path)
	}
}
