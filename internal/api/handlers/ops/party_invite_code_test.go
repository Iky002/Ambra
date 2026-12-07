package ops

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestPrivatePartyAutoGeneratesInviteCodeAndAllowsNonAdminJoin(t *testing.T) {
	h, mux, _, _, _ := setupOpsTest(t)
	defer h.Close()

	host := &middleware.AuthContext{User: &sqlite.UserRecord{ID: guid.New(), Name: "host_user", Policy: sqlite.DefaultUserPolicy(false)}}
	guest := &middleware.AuthContext{User: &sqlite.UserRecord{ID: guid.New(), Name: "guest_user", Policy: sqlite.DefaultUserPolicy(false)}}

	// 1. Private party without InviteCode auto-generates a 6-char uppercase alphanumeric code.
	rec := doAuthReq(t, mux, host, http.MethodPost, "/Parties", map[string]any{
		"Name":     "Private Movie Night",
		"IsPublic": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 creating private party, got %d: %s", rec.Code, rec.Body.String())
	}
	var p Party
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.IsPublic {
		t.Fatal("expected IsPublic=false")
	}
	if len(p.InviteCode) != partyInviteCodeLen {
		t.Fatalf("expected %d-char auto-generated InviteCode, got %q", partyInviteCodeLen, p.InviteCode)
	}
	for _, ch := range p.InviteCode {
		if !strings.ContainsRune(partyInviteCodeAlphabet, ch) {
			t.Fatalf("expected uppercase alphanumeric InviteCode, got %q", p.InviteCode)
		}
	}

	// 2. Non-admin cannot join without InviteCode, CAN join with the auto-generated InviteCode.
	if badJoin := doAuthReq(t, mux, guest, http.MethodPost, "/Parties/"+p.Id+"/Join", map[string]any{}); badJoin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 joining private party without InviteCode, got %d", badJoin.Code)
	}
	if okJoin := doAuthReq(t, mux, guest, http.MethodPost, "/Parties/"+p.Id+"/Join", map[string]any{"InviteCode": p.InviteCode}); okJoin.Code != http.StatusOK {
		t.Fatalf("expected 200 joining private party with auto-generated InviteCode, got %d: %s", okJoin.Code, okJoin.Body.String())
	}

	// 3. Public party without InviteCode keeps InviteCode empty.
	pubRec := doAuthReq(t, mux, host, http.MethodPost, "/Parties", map[string]any{
		"Name":     "Public Room",
		"IsPublic": true,
	})
	if pubRec.Code != http.StatusOK {
		t.Fatalf("expected 200 creating public party, got %d", pubRec.Code)
	}
	var pub Party
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pub)
	if !pub.IsPublic || pub.InviteCode != "" {
		t.Fatalf("expected public party with empty InviteCode, got %+v", pub)
	}

	// 4. Private party with explicit InviteCode preserves the explicit code.
	expRec := doAuthReq(t, mux, host, http.MethodPost, "/Parties", map[string]any{
		"Name":       "Custom Code Room",
		"IsPublic":   false,
		"InviteCode": "CUSTOM99",
	})
	if expRec.Code != http.StatusOK {
		t.Fatalf("expected 200 creating private party with explicit code, got %d", expRec.Code)
	}
	var exp Party
	_ = json.Unmarshal(expRec.Body.Bytes(), &exp)
	if exp.IsPublic || exp.InviteCode != "CUSTOM99" {
		t.Fatalf("expected explicit InviteCode CUSTOM99 preserved, got %+v", exp)
	}
}
