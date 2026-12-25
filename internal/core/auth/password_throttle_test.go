package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPasswordMaxLengthArgonSemaphoreAndAdminBootstrapGuards(t *testing.T) {
	// 1. MaxPasswordBytes enforced across HashPassword, VerifyPassword, and DummyPasswordWork.
	tooLong := strings.Repeat("p", MaxPasswordBytes+1)
	if _, err := HashPassword(tooLong); !errors.Is(err, ErrPasswordTooLong) {
		t.Fatalf("expected ErrPasswordTooLong from HashPassword, got %v", err)
	}
	validHash, err := HashPassword("valid-pass")
	if err != nil {
		t.Fatalf("HashPassword valid: %v", err)
	}
	if ok, err := VerifyPassword(tooLong, validHash); ok || err != nil {
		t.Fatalf("expected (false, nil) from VerifyPassword on >MaxPasswordBytes, got (%v, %v)", ok, err)
	}
	DummyPasswordWork(tooLong)

	// 2. Argon2 concurrency semaphore timeout behavior when all slots are occupied.
	releaseSlots := SaturateArgonSlotsForTest(5 * time.Millisecond)
	defer releaseSlots()

	if _, err := HashPassword("busy-pass"); !errors.Is(err, ErrAuthBusy) {
		t.Fatalf("expected ErrAuthBusy when argonSem saturated, got %v", err)
	}
	if ok, err := VerifyPassword("valid-pass", validHash); ok || !errors.Is(err, ErrAuthBusy) {
		t.Fatalf("expected (false, ErrAuthBusy) when argonSem saturated, got (%v, %v)", ok, err)
	}
	DummyPasswordWork("busy-dummy")

	// Release slots before service tests below.
	releaseSlots()

	// 3. EnsureDefaultAdmin skips blank AMBRA_ADMIN_PASS, rejects <4 chars, and CreateUser rejects empty admin password.
	svc, repo := setupAuthTest(t)
	ctx := context.Background()

	t.Setenv("AMBRA_SKIP_DEFAULT_ADMIN", "")
	t.Setenv("AMBRA_ADMIN_PASS", "   ")
	if err := svc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin blank pass expected nil skip, got %v", err)
	}
	if n, _ := repo.CountUsers(ctx); n != 0 {
		t.Fatalf("expected 0 users created when AMBRA_ADMIN_PASS is blank, got %d", n)
	}

	t.Setenv("AMBRA_ADMIN_PASS", "123")
	if err := svc.EnsureDefaultAdmin(ctx); err == nil {
		t.Fatal("expected error when AMBRA_ADMIN_PASS is shorter than 4 chars")
	}

	if _, err := svc.CreateUser(ctx, "emptyadmin", "   ", true); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("expected ErrWeakPassword creating admin with blank password, got %v", err)
	}

	// 4. VerifyCredentials and ChangePasswordKeepToken propagate ErrAuthBusy untouched.
	u, err := svc.CreateUser(ctx, "busyuser", "secret-pass", false)
	if err != nil {
		t.Fatalf("CreateUser busyuser: %v", err)
	}
	releaseSlots2 := SaturateArgonSlotsForTest(5 * time.Millisecond)
	defer releaseSlots2()
	if _, err := svc.VerifyCredentials(ctx, "busyuser", "secret-pass", ""); !errors.Is(err, ErrAuthBusy) {
		t.Fatalf("VerifyCredentials expected ErrAuthBusy, got %v", err)
	}
	if err := svc.ChangePasswordKeepToken(ctx, u.ID, "secret-pass", "new-secret", false, ""); !errors.Is(err, ErrAuthBusy) {
		t.Fatalf("ChangePasswordKeepToken expected ErrAuthBusy, got %v", err)
	}
	releaseSlots2()

	// 5. CreateUserWithPasswordHash validation branches.
	if _, err := svc.CreateUserWithPasswordHash(ctx, "bad\x00name", validHash, false); !errors.Is(err, ErrInvalidUsername) {
		t.Fatalf("expected ErrInvalidUsername for control char, got %v", err)
	}
	if _, err := svc.CreateUserWithPasswordHash(ctx, "   ", validHash, false); !errors.Is(err, ErrInvalidUsername) {
		t.Fatalf("expected ErrInvalidUsername for blank name, got %v", err)
	}
	if _, err := svc.CreateUserWithPasswordHash(ctx, "adminnohash", "", true); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("expected ErrWeakPassword for admin with empty hash, got %v", err)
	}
	if _, err := svc.CreateUserWithPasswordHash(ctx, "busyuser", validHash, false); !errors.Is(err, ErrUserExists) {
		t.Fatalf("expected ErrUserExists for duplicate user, got %v", err)
	}
}
