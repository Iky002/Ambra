package sqlite

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ambra-media/ambra/internal/pkg/guid"
)

func TestDeleteUserPurges2FAAndActivityLogHookFires(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "user_2fa_act.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	userRepo := NewUserRepo(st)

	// 1. DeleteUserSafe purges user_2fa:<userID> from server_config.
	admin := &UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: DefaultUserPolicy(true)}
	target := &UserRecord{ID: guid.New(), Name: "victim", IsAdmin: false, Policy: DefaultUserPolicy(false)}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateUser(ctx, target); err != nil {
		t.Fatal(err)
	}
	key2FA := "user_2fa:" + guid.Normalize(target.ID)
	if err := userRepo.SetServerConfig(ctx, key2FA, `{"enabled":true,"secret":"BASE32SECRET"}`); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.DeleteUserSafe(ctx, target.ID); err != nil {
		t.Fatalf("DeleteUserSafe: %v", err)
	}
	if raw, _ := userRepo.GetServerConfig(ctx, key2FA); raw != "" {
		t.Fatalf("expected %s purged on user deletion, still got %q", key2FA, raw)
	}

	// 2. SetOnActivityLogCreated hook fires on CreateActivityLog (including via another UserRepo on the same Store).
	var mu sync.Mutex
	var hooked []ActivityLogRecord
	userRepo.SetOnActivityLogCreated(func(rec ActivityLogRecord) {
		mu.Lock()
		hooked = append(hooked, rec)
		mu.Unlock()
	})

	otherRepo := NewUserRepo(st)
	entry := &ActivityLogRecord{
		Name:     "User login succeeded",
		Type:     "Authentication",
		UserID:   admin.ID,
		Severity: "Info",
	}
	if err := otherRepo.CreateActivityLog(ctx, entry); err != nil {
		t.Fatalf("CreateActivityLog: %v", err)
	}
	if entry.ID <= 0 {
		t.Fatalf("expected positive activity log ID, got %d", entry.ID)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hooked) != 1 || hooked[0].ID != entry.ID || hooked[0].Name != entry.Name {
		t.Fatalf("expected hook invoked with inserted activity log, got %+v", hooked)
	}
}
