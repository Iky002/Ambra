package compatmedia

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestItemsAccessPerItemPersistenceAndSharedLeave(t *testing.T) {
	h, router, _, _, _ := setupMissingTestHandler(t)
	ctx := context.Background()

	aliceID := guid.New()
	bobID := guid.New()
	item1 := guid.New()
	item2 := guid.New()

	// 1. Set access on item1 with Users [alice, bob] and Public=false
	body1 := `{"ItemIds":["` + item1 + `"],"Public":false,"Users":[{"UserId":"` + aliceID + `","ItemAccess":"Read"},{"UserId":"` + bobID + `","ItemAccess":"Read"}]}`
	req1 := httptest.NewRequest(http.MethodPost, "/Items/Access", strings.NewReader(body1))
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusNoContent {
		t.Fatalf("POST /Items/Access item1 status=%d", rec1.Code)
	}

	// 2. Set access on item2 with Public=true (must NOT overwrite item1!)
	body2 := `{"ItemIds":["` + item2 + `"],"Public":true}`
	req2 := httptest.NewRequest(http.MethodPost, "/Items/Access", strings.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("POST /Items/Access item2 status=%d", rec2.Code)
	}

	// Verify both per-item records exist independently
	var acc1, acc2 map[string]any
	if ok, err := h.getConfigJSON(ctx, "item_access:"+guid.Normalize(item1), &acc1); err != nil || !ok {
		t.Fatalf("expected item1 access record, ok=%v err=%v", ok, err)
	}
	if ok, err := h.getConfigJSON(ctx, "item_access:"+guid.Normalize(item2), &acc2); err != nil || !ok {
		t.Fatalf("expected item2 access record, ok=%v err=%v", ok, err)
	}
	if acc1["Public"] != false || acc2["Public"] != true {
		t.Fatalf("per-item access records collided: acc1=%+v acc2=%+v", acc1, acc2)
	}

	// 3. Alice calls POST /Items/Shared/Leave for item1
	leaveReq := httptest.NewRequest(http.MethodPost, "/Items/Shared/Leave", strings.NewReader(`{"ItemIds":["`+item1+`"]}`))
	leaveReq.Header.Set("Content-Type", "application/json")
	leaveReq = leaveReq.WithContext(middleware.WithAuthContext(leaveReq.Context(), &middleware.AuthContext{
		User: &sqlite.UserRecord{ID: aliceID, Name: "alice"},
	}))
	leaveRec := httptest.NewRecorder()
	router.ServeHTTP(leaveRec, leaveReq)
	if leaveRec.Code != http.StatusNoContent {
		t.Fatalf("POST /Items/Shared/Leave status=%d", leaveRec.Code)
	}

	// Verify Alice was removed from item1's Users while Bob remains, and LeftUserIds records Alice
	var afterLeave map[string]any
	if ok, err := h.getConfigJSON(ctx, "item_access:"+guid.Normalize(item1), &afterLeave); err != nil || !ok {
		t.Fatalf("failed to reload item1 access record: ok=%v err=%v", ok, err)
	}
	users, _ := afterLeave["Users"].([]any)
	if len(users) != 1 {
		t.Fatalf("expected 1 remaining user after alice left, got %+v", users)
	}
	u0, _ := users[0].(map[string]any)
	if guid.Normalize(u0["UserId"].(string)) != guid.Normalize(bobID) {
		t.Fatalf("expected bob to remain in Users, got %+v", u0)
	}
	leftIDs, _ := afterLeave["LeftUserIds"].([]any)
	if len(leftIDs) != 1 || guid.Normalize(leftIDs[0].(string)) != guid.Normalize(aliceID) {
		t.Fatalf("expected LeftUserIds to contain alice, got %+v", leftIDs)
	}
}
