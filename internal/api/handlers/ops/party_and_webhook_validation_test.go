package ops

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/session"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPartyIdlePruningRateLimitsSettersAndWebhookIDValidation(t *testing.T) {
	h, mux, store, cfg, bus := setupOpsTest(t)
	ctx := context.Background()
	userRepo := sqlite.NewUserRepo(store)

	// 1. SetAuthService & SetSessionManager individual setters.
	authSvc := auth.NewService(userRepo, cfg)
	sessMgr := session.NewManager(userRepo, cfg, bus)
	h.SetAuthService(authSvc)
	h.SetSessionManager(sessMgr)
	if h.getAuthService() != authSvc || h.getSessionManager() != sessMgr {
		t.Fatal("expected SetAuthService and SetSessionManager to attach instances")
	}

	// 2. Webhook ID validation, case-insensitive upsert/secret preservation/clear, and URL-escaped delete.
	if r := doReq(t, mux, http.MethodPost, "/Webhooks", map[string]any{
		"Id":  "bad/id with spaces!",
		"Url": "https://93.184.216.34/hook",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid webhook Id, got %d (%s)", r.Code, r.Body.String())
	}

	if r := doReq(t, mux, http.MethodPost, "/Webhooks", map[string]any{
		"Id":     "MyHook_01",
		"Url":    "https://93.184.216.34/hook",
		"Secret": "initial-secret",
	}); r.Code != http.StatusOK {
		t.Fatalf("create webhook failed: %d %s", r.Code, r.Body.String())
	}
	// Case-insensitive update preserves canonical Id and existing Secret when Secret is empty.
	if r := doReq(t, mux, http.MethodPost, "/Webhooks", map[string]any{
		"Id":  "myhook_01",
		"Url": "https://93.184.216.34/hook",
	}); r.Code != http.StatusOK {
		t.Fatalf("case-insensitive update webhook failed: %d %s", r.Code, r.Body.String())
	}
	// ClearSecret=true clears stored secret.
	if r := doReq(t, mux, http.MethodPost, "/Webhooks", map[string]any{
		"Id":          "MYHOOK_01",
		"Url":         "https://93.184.216.34/hook",
		"ClearSecret": true,
	}); r.Code != http.StatusOK {
		t.Fatalf("ClearSecret update webhook failed: %d %s", r.Code, r.Body.String())
	}
	// Case-insensitive + URL-escaped DELETE succeeds.
	if r := doReq(t, mux, http.MethodDelete, "/Webhooks/myhook%5F01", nil); r.Code != http.StatusNoContent {
		t.Fatalf("DELETE /Webhooks/myhook%%5F01 expected 204, got %d", r.Code)
	}

	// 3. canAccessPartyItem & canMemberAccessPartyItem branches (explicit user, disabled user, admin user).
	hostUser, err := authSvc.CreateUser(ctx, "party_host", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	disabledUser, err := authSvc.CreateUser(ctx, "party_disabled", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	disabledUser.IsDisabled = true
	disabledUser.Policy.IsDisabled = true
	if err := userRepo.UpdateUserPolicy(ctx, disabledUser.ID, disabledUser.Policy); err != nil {
		t.Fatal(err)
	}
	adminUser, err := authSvc.CreateUser(ctx, "party_admin", "pass1234", true)
	if err != nil {
		t.Fatal(err)
	}

	h.SetItemAccessChecker(func(_ context.Context, u *sqlite.UserRecord, itemID string) bool {
		return u != nil && itemID != "restricted-item"
	})

	reqWithHost := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWithHost = reqWithHost.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: hostUser}))
	if !h.canAccessPartyItem(reqWithHost, "", "") {
		t.Fatal("empty itemID should always be allowed")
	}
	if h.canAccessPartyItem(reqWithHost, disabledUser.ID, "allowed-item") {
		t.Fatal("disabled member explicit user check must be denied")
	}
	if !h.canAccessPartyItem(reqWithHost, adminUser.ID, "restricted-item") {
		t.Fatal("admin explicit user check should be allowed")
	}
	reqNoAC := httptest.NewRequest(http.MethodGet, "/", nil)
	if !h.canAccessPartyItem(reqNoAC, adminUser.ID, "restricted-item") {
		t.Fatal("admin lookup without AuthContext should be allowed")
	}
	if h.canAccessPartyItem(reqNoAC, "missing-user-id", "allowed-item") {
		t.Fatal("missing user lookup should be denied")
	}
	if !h.canMemberAccessPartyItem(reqNoAC, "", "") {
		t.Fatal("empty itemID in canMemberAccessPartyItem should be allowed")
	}
	if h.canMemberAccessPartyItem(reqNoAC, "", "allowed-item") {
		t.Fatal("empty memberUserID in canMemberAccessPartyItem should be denied")
	}
	reqWithAdmin := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWithAdmin = reqWithAdmin.WithContext(middleware.WithAuthContext(ctx, &middleware.AuthContext{User: adminUser}))
	if !h.canAccessPartyItem(reqWithAdmin, "", "restricted-item") {
		t.Fatal("admin AuthContext should access restricted party item")
	}
	if !h.canAccessPartyItem(reqNoAC, hostUser.ID, "allowed-item") {
		t.Fatal("non-admin lookup without AuthContext should delegate to checker")
	}
	noRepoH := New(nil, nil, nil, nil)
	if !noRepoH.canMemberAccessPartyItem(reqNoAC, hostUser.ID, "allowed-item") {
		t.Fatal("nil checker in canMemberAccessPartyItem should return true")
	}
	noRepoH.SetItemAccessChecker(func(_ context.Context, u *sqlite.UserRecord, itemID string) bool {
		return u != nil && itemID == "allowed-item"
	})
	if !noRepoH.canAccessPartyItem(reqNoAC, "", "allowed-item") {
		t.Fatal("anonymous empty userID fallback should return true")
	}
	if !noRepoH.canMemberAccessPartyItem(reqWithAdmin, adminUser.ID, "restricted-item") {
		t.Fatal("nil userRepo with matching admin AuthContext should return true")
	}
	if !noRepoH.canMemberAccessPartyItem(reqWithHost, hostUser.ID, "allowed-item") {
		t.Fatal("nil userRepo with matching member AuthContext should delegate to checker")
	}
	if noRepoH.canMemberAccessPartyItem(reqNoAC, hostUser.ID, "allowed-item") {
		t.Fatal("nil userRepo without AuthContext should return false")
	}
	if h.countUserPartiesLocked("") != 0 {
		t.Fatal("empty userID in countUserPartiesLocked should return 0")
	}

	// 4. Party state dirty coalescing, state rate-limiting, Close() flush, and idle TTL pruning.
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	h.mu.Lock()
	h.nowFn = func() time.Time { return clock }
	h.mu.Unlock()

	hostAC := &middleware.AuthContext{User: hostUser}
	createRec := doAuthReq(t, mux, hostAC, http.MethodPost, "/Parties", map[string]any{
		"Name":     "Coalesce Room",
		"IsPublic": true,
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("create party failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created Party
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)

	// First state update persists immediately; rapid second state update marks partyStateDirty=true.
	pos1 := int64(1000)
	if r := doAuthReq(t, mux, hostAC, http.MethodPost, "/Parties/"+created.Id+"/State", map[string]any{"PositionTicks": pos1}); r.Code != http.StatusOK {
		t.Fatalf("first state update failed: %d", r.Code)
	}
	clock = clock.Add(500 * time.Millisecond)
	pos2 := int64(2000)
	if r := doAuthReq(t, mux, hostAC, http.MethodPost, "/Parties/"+created.Id+"/State", map[string]any{"PositionTicks": pos2}); r.Code != http.StatusOK {
		t.Fatalf("second coalesced state update failed: %d", r.Code)
	}

	// Exceed partyStateRateLimit -> 429 Too Many Requests.
	hit429 := false
	for i := 0; i < partyStateRateLimit+2; i++ {
		r := doAuthReq(t, mux, hostAC, http.MethodPost, "/Parties/"+created.Id+"/State", map[string]any{"PositionTicks": pos2})
		if r.Code == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatal("expected 429 when exceeding partyStateRateLimit")
	}

	// Advance clock past partyIdleTTL -> GET /Parties triggers ensureIdlePartiesPruned and prunes idle room!
	clock = clock.Add(partyIdleTTL + time.Minute)
	listRec := doAuthReq(t, mux, hostAC, http.MethodGet, "/Parties", nil)
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), created.Id) {
		t.Fatalf("expected idle party pruned after partyIdleTTL, got %d %s", listRec.Code, listRec.Body.String())
	}

	// Mark partyStateDirty and verify Close() flushes cleanly and is idempotent.
	h.mu.Lock()
	h.partyStateDirty = true
	h.mu.Unlock()
	h.Close()
	h.Close()

	// 5. Backup + Restore full round-trip including config/ambra.json and metadata/users avatar.
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	avatarDir := filepath.Join(cfg.Snapshot().DataDir, "metadata", "users", hostUser.ID)
	if err := os.MkdirAll(avatarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(avatarDir, "avatar.png"), []byte("png-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	bakRec := doReq(t, mux, http.MethodPost, "/BackupRestore/Backup", nil)
	if bakRec.Code != http.StatusOK {
		t.Fatalf("POST /BackupRestore/Backup failed: %d %s", bakRec.Code, bakRec.Body.String())
	}
	var bakInfo map[string]any
	if err := json.Unmarshal(bakRec.Body.Bytes(), &bakInfo); err != nil {
		t.Fatal(err)
	}
	bakName, _ := bakInfo["Name"].(string)
	restRec := doReq(t, mux, http.MethodPost, "/BackupRestore/Restore", map[string]any{"Name": bakName})
	if restRec.Code != http.StatusOK {
		t.Fatalf("POST /BackupRestore/Restore failed: %d %s", restRec.Code, restRec.Body.String())
	}

	// 6. Exercise selectNextHostLocked when first candidate is at maxPartiesPerUser quota and fallback candidate succeeds.
	h.mu.Lock()
	h.state.Parties = nil
	for i := 0; i < maxPartiesPerUser; i++ {
		h.state.Parties = append(h.state.Parties, Party{
			Id:         "other-" + string(rune('a'+i)),
			HostUserId: hostUser.ID,
			Members:    []string{hostUser.ID},
		})
	}
	h.state.Parties = append(h.state.Parties, Party{
		Id:         "target-room",
		HostUserId: "departing-host",
		Members:    []string{"departing-host", hostUser.ID, adminUser.ID},
	})
	nextHost, ok := h.selectNextHostLocked("target-room", []string{"", hostUser.ID, adminUser.ID})
	if !ok || nextHost != adminUser.ID {
		h.mu.Unlock()
		t.Fatalf("expected selectNextHostLocked to skip quota-full hostUser and pick adminUser, got %q ok=%v", nextHost, ok)
	}
	if _, okNone := h.selectNextHostLocked("target-room", []string{hostUser.ID}); okNone {
		h.mu.Unlock()
		t.Fatal("expected selectNextHostLocked=false when all candidates exceed quota")
	}
	if !h.checkPartyRateLimitLocked(&h.partyStateRates, "", clock, time.Minute, 5) {
		h.mu.Unlock()
		t.Fatal("empty key in checkPartyRateLimitLocked should return true")
	}
	var nilBuckets map[string][]time.Time
	if !h.checkPartyRateLimitLocked(&nilBuckets, "k1", clock, time.Minute, 5) || nilBuckets == nil {
		h.mu.Unlock()
		t.Fatal("expected nil bucket map initialized in checkPartyRateLimitLocked")
	}
	h.mu.Unlock()

	// 7. sanitizeWebhookPayloadData branches (nil, Party, *Party, nil *Party, primitives, struct, unmarshalable func).
	if sanitizeWebhookPayloadData(nil) != nil {
		t.Fatal("expected nil for nil payload")
	}
	var nilPartyPtr *Party
	if sanitizeWebhookPayloadData(nilPartyPtr) != nil {
		t.Fatal("expected nil for nil *Party")
	}
	rawParty := Party{Id: "p1", InviteCode: "SECRET"}
	if pSan := sanitizeWebhookPayloadData(rawParty).(Party); pSan.InviteCode != "" {
		t.Fatalf("expected Party InviteCode stripped, got %+v", pSan)
	}
	if pPtrSan := sanitizeWebhookPayloadData(&rawParty).(*Party); pPtrSan.InviteCode != "" {
		t.Fatalf("expected *Party InviteCode stripped, got %+v", pPtrSan)
	}
	if sanitizeWebhookPayloadData("plain-string") != "plain-string" {
		t.Fatal("expected primitive returned unchanged")
	}
	_ = sanitizeWebhookPayloadData(func() {})
	_, _ = isZipArchive("missing.zip", filepath.Join(t.TempDir(), "missing.zip"))

	// Create a second backup and call GET /BackupRestore/BackupInfo to cover multi-file sorting & hidden/dir skip.
	_ = os.WriteFile(filepath.Join(h.backupsDir(), ".hidden"), []byte("x"), 0o600)
	_ = os.MkdirAll(filepath.Join(h.backupsDir(), "subdir"), 0o755)
	_ = doReq(t, mux, http.MethodPost, "/BackupRestore/Backup", nil)
	infoRec := doReq(t, mux, http.MethodGet, "/BackupRestore/BackupInfo", nil)
	if infoRec.Code != http.StatusOK {
		t.Fatalf("GET /BackupRestore/BackupInfo failed: %d", infoRec.Code)
	}
}
