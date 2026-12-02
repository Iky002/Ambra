package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/handlers/system"
)

func TestSanitizeRestoredConfigPreservesHostNetworkAndOriginSettings(t *testing.T) {
	dir := t.TempDir()
	existingPath := filepath.Join(dir, "ambra.json")
	if err := os.WriteFile(existingPath, []byte(`{
		"server_name": "Host Server",
		"http_addr": "127.0.0.1:8096",
		"trusted_proxies": ["10.0.0.1", "172.16.0.0/12"],
		"local_network_subnets": ["192.168.50.0/24"],
		"allowed_origins": ["https://media.example.com"]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	attackerRestore := []byte(`{
		"server_name": "Restored Server",
		"http_addr": "0.0.0.0:9999",
		"HTTPAddr": "0.0.0.0:9998",
		"trusted_proxies": ["0.0.0.0/0"],
		"TrustedProxies": ["0.0.0.0/0"],
		"local_network_subnets": ["0.0.0.0/0"],
		"LocalNetworkSubnets": ["0.0.0.0/0"],
		"allowed_origins": ["https://evil.attacker.example"],
		"AllowedOrigins": ["https://evil.attacker.example"]
	}`)

	sanitized, ok := sanitizeRestoredConfigJSON(attackerRestore, existingPath)
	if !ok {
		t.Fatal("expected sanitizeRestoredConfigJSON to succeed")
	}
	var parsed map[string]any
	if err := json.Unmarshal(sanitized, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["http_addr"] != "127.0.0.1:8096" {
		t.Fatalf("expected host http_addr preserved, got %v", parsed["http_addr"])
	}
	if !reflect.DeepEqual(parsed["trusted_proxies"], []any{"10.0.0.1", "172.16.0.0/12"}) {
		t.Fatalf("expected host trusted_proxies preserved, got %#v", parsed["trusted_proxies"])
	}
	if !reflect.DeepEqual(parsed["local_network_subnets"], []any{"192.168.50.0/24"}) {
		t.Fatalf("expected host local_network_subnets preserved, got %#v", parsed["local_network_subnets"])
	}
	if !reflect.DeepEqual(parsed["allowed_origins"], []any{"https://media.example.com"}) {
		t.Fatalf("expected host allowed_origins preserved, got %#v", parsed["allowed_origins"])
	}
	for _, alt := range []string{"HTTPAddr", "TrustedProxies", "LocalNetworkSubnets", "AllowedOrigins"} {
		if _, exists := parsed[alt]; exists {
			t.Fatalf("expected %s stripped, got %+v", alt, parsed)
		}
	}

	// Fresh directory without existing ambra.json strips all four network/trust keys completely.
	freshOut, ok := sanitizeRestoredConfigJSON(attackerRestore, filepath.Join(t.TempDir(), "ambra.json"))
	if !ok {
		t.Fatal("expected sanitizeRestoredConfigJSON on fresh dir to succeed")
	}
	var parsedFresh map[string]any
	if err := json.Unmarshal(freshOut, &parsedFresh); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{
		"http_addr", "HTTPAddr",
		"trusted_proxies", "TrustedProxies",
		"local_network_subnets", "LocalNetworkSubnets",
		"allowed_origins", "AllowedOrigins",
	} {
		if _, exists := parsedFresh[k]; exists {
			t.Fatalf("expected %s stripped when no prior ambra.json exists, got %+v", k, parsedFresh)
		}
	}
}

func TestDockerHealthcheckScriptSymlinkHostPortAndCurlFlags(t *testing.T) {
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "docker", "healthcheck.sh"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	mockBin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(mockBin, 0o755); err != nil {
		t.Fatal(err)
	}
	curlOut := filepath.Join(tmp, "curl.out")
	mockCurl := filepath.Join(mockBin, "curl")
	if err := os.WriteFile(mockCurl, []byte("#!/bin/sh\nprintf 'CURL|%s\\n' \"$*\" > \""+curlOut+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyCmdline := filepath.Join(tmp, "cmdline")
	if err := os.WriteFile(emptyCmdline, []byte("/usr/local/bin/ambra\x00"), 0o644); err != nil {
		t.Fatal(err)
	}

	runHC := func(extraEnv ...string) string {
		t.Helper()
		_ = os.Remove(curlOut)
		cmd := exec.Command("sh", scriptPath)
		env := []string{
			"PATH=" + mockBin + ":" + os.Getenv("PATH"),
			"AMBRA_PROC_CMDLINE=" + emptyCmdline,
		}
		cmd.Env = append(env, extraEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("healthcheck.sh failed: %v (%s)", err, string(out))
		}
		got, err := os.ReadFile(curlOut)
		if err != nil {
			t.Fatalf("read mock curl output: %v", err)
		}
		return strings.TrimSpace(string(got))
	}

	// 1. Symlink ambra.json must NOT be read -> falls back to 127.0.0.1:8096 with -g -fsS --max-time 4.
	symData := filepath.Join(tmp, "symdata")
	if err := os.MkdirAll(filepath.Join(symData, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	targetCfg := filepath.Join(tmp, "evil_ambra.json")
	if err := os.WriteFile(targetCfg, []byte(`{"http_addr":"127.0.0.9:9999"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetCfg, filepath.Join(symData, "config", "ambra.json")); err != nil {
		t.Fatal(err)
	}
	if got := runHC("DATA_DIR=" + symData); got != "CURL|-g -fsS --max-time 4 http://127.0.0.1:8096/System/Ping" {
		t.Fatalf("symlink ambra.json must be ignored, got %q", got)
	}

	// 2. Malicious/glob hosts fall back to 127.0.0.1 and invalid >5-digit port falls back to 8096.
	if got := runHC("AMBRA_HTTP_ADDR=[1-5]:8096"); got != "CURL|-g -fsS --max-time 4 http://127.0.0.1:8096/System/Ping" {
		t.Fatalf("glob bracket host must fall back to 127.0.0.1, got %q", got)
	}
	if got := runHC("AMBRA_HTTP_ADDR=evil.example/steal?:008096"); got != "CURL|-g -fsS --max-time 4 http://127.0.0.1:8096/System/Ping" {
		t.Fatalf("path/query host and 6-digit port must fall back to 127.0.0.1:8096, got %q", got)
	}

	// 3. Valid IPv6 and hostname binds preserved with -g -fsS --max-time 4.
	if got := runHC("AMBRA_HTTP_ADDR=[fd00::1]:9096"); got != "CURL|-g -fsS --max-time 4 http://[fd00::1]:9096/System/Ping" {
		t.Fatalf("expected valid IPv6 preserved, got %q", got)
	}
	if got := runHC("AMBRA_HTTP_ADDR=ambra-node_1.local:8123"); got != "CURL|-g -fsS --max-time 4 http://ambra-node_1.local:8123/System/Ping" {
		t.Fatalf("expected valid hostname preserved, got %q", got)
	}
}

func TestStagePendingRestoreAndRunServerEdgeCases(t *testing.T) {
	// 1. Nil pendingRestoreState commit/rollback are safe no-ops; fresh rollback cleans up promoted files.
	var nilState *pendingRestoreState
	nilState.commit()
	nilState.rollback()

	if out := extractNonEmptyStringSlice("not-a-slice"); out != nil {
		t.Fatalf("expected nil for non-slice, got %v", out)
	}
	if out := extractNonEmptyStringSlice([]any{"  ", 123}); out != nil {
		t.Fatalf("expected nil for blank/non-string elements, got %v", out)
	}
	if _, ok := sanitizeRestoredConfigJSON([]byte("{invalid"), ""); ok {
		t.Fatal("expected false for invalid JSON")
	}
	if _, ok := sanitizeRestoredConfigJSON([]byte("null"), ""); ok {
		t.Fatal("expected false for null JSON")
	}

	if st := stagePendingRestore("   "); st != nil {
		t.Fatalf("expected nil for blank dataDir, got %+v", st)
	}

	// 2. Empty and invalid JSON ambra.json.restore files are discarded safely.
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "ambra.json.restore"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if st := stagePendingRestore(dir); st != nil {
		t.Fatalf("expected nil for empty ambra.json.restore, got %+v", st)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "ambra.json.restore"), []byte("{corrupt-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := stagePendingRestore(dir); st != nil {
		t.Fatalf("expected nil for corrupt ambra.json.restore, got %+v", st)
	}

	// 3. Fresh config + metadata promotion followed by rollback when hadExistingCfg/hadExistingUsersMeta are false.
	freshDir := t.TempDir()
	freshCfgDir := filepath.Join(freshDir, "config")
	freshMetaUsers := filepath.Join(freshDir, "metadata.restore", "users", "u1")
	if err := os.MkdirAll(freshCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(freshMetaUsers, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(freshCfgDir, "ambra.json.restore"), []byte(`{"server_name":"Fresh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(freshMetaUsers, "avatar.png"), []byte("img"), 0o600); err != nil {
		t.Fatal(err)
	}
	stFresh := stagePendingRestore(freshDir)
	if stFresh == nil || !stFresh.promotedCfg || !stFresh.promotedUsersMeta {
		t.Fatalf("expected promoted fresh config & metadata, got %+v", stFresh)
	}
	stFresh.rollback()
	if _, err := os.Stat(filepath.Join(freshCfgDir, "ambra.json")); !os.IsNotExist(err) {
		t.Fatalf("expected promoted fresh ambra.json removed on rollback, err=%v", err)
	}

	// 4. validatePendingDBRestoreFile on short (<16 byte) regular file returns (true, false).
	shortDB := filepath.Join(t.TempDir(), "short.db")
	if err := os.WriteFile(shortDB, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if present, valid := validatePendingDBRestoreFile(shortDB); !present || valid {
		t.Fatalf("expected (true, false) for <16 byte db restore, got (%v, %v)", present, valid)
	}

	// 5. runWithArgs covers -version, invalid flag, config.Load failure, and TriggerProcessShutdown lifecycle.
	var verBuf bytes.Buffer
	if code := runWithArgs([]string{"-version"}, &verBuf); code != 0 || !strings.Contains(verBuf.String(), "Ambra") {
		t.Fatalf("expected exit 0 and version string, got code=%d out=%q", code, verBuf.String())
	}
	var errBuf bytes.Buffer
	if code := runWithArgs([]string{"-unknown-flag-xyz"}, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 on invalid CLI flag, got %d", code)
	}
	notDir := filepath.Join(t.TempDir(), "file-not-dir")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runWithArgs([]string{"-data", notDir}, &errBuf); code != 1 {
		t.Fatalf("expected exit 1 when -data is a regular file, got %d", code)
	}

	liveDir := t.TempDir()
	webOverride := t.TempDir()
	addr := allocateFreeLoopbackAddr(t)
	exitCh := make(chan int, 1)
	go func() {
		exitCh <- runWithArgs([]string{"-data", liveDir, "-addr", addr, "-web", webOverride}, &errBuf)
	}()
	// Wait until server registers lifecycle controller, trigger hot-restart once, then trigger graceful shutdown!
	restarted := false
	for i := 0; i < 400; i++ {
		pending, _, canRestart := system.ProcessLifecycleState()
		if canRestart && !restarted {
			system.TriggerProcessRestart()
			restarted = true
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if restarted && canRestart && !pending {
			system.TriggerProcessShutdown()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !restarted {
		system.TriggerProcessShutdown()
	}
	code := <-exitCh
	if code != 0 {
		t.Fatalf("expected exit 0 on TriggerProcessShutdown after hot-restart, got %d", code)
	}
}
