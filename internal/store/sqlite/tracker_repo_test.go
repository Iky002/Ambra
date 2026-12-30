package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/pkg/guid"
)

func TestPrivateSimklAndWeTrakrBindingsPersistAndCascade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "tracker_bindings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	repo := NewUserRepo(s)
	for _, name := range []string{"alice", "bob"} {
		if err := repo.CreateUser(ctx, &UserRecord{ID: name, Name: name}); err != nil {
			t.Fatal(err)
		}
		sc := SimklConfig{
			ClientID:         name + "-simkl-app",
			ClientSecret:     name + "-simkl-sec",
			AccessToken:      name + "-simkl-tok",
			RefreshToken:     name + "-simkl-ref",
			TokenExpiresAt:   1800000000,
			ScrobblePlayback: true,
			SyncWatched:      true,
		}
		if err := repo.SaveUserSimklConfig(ctx, name, sc); err != nil {
			t.Fatal(err)
		}
		wc := WeTrakrConfig{
			ClientID:         name + "-wetrakr-app",
			AccessToken:      name + "-wetrakr-tok",
			RefreshToken:     name + "-wetrakr-ref",
			TokenExpiresAt:   1800000500,
			ScrobblePlayback: true,
			SyncWatched:      false,
		}
		if err := repo.SaveUserWeTrakrConfig(ctx, name, wc); err != nil {
			t.Fatal(err)
		}
	}

	// Foreign key rejects unknown user IDs.
	if err := repo.SaveUserSimklConfig(ctx, "missing", SimklConfig{}); err == nil {
		t.Fatal("expected foreign key error for missing Simkl user")
	}
	if err := repo.SaveUserWeTrakrConfig(ctx, "missing", WeTrakrConfig{}); err == nil {
		t.Fatal("expected foreign key error for missing WeTrakr user")
	}

	// Empty user IDs are handled cleanly.
	if got, err := repo.GetUserSimklConfig(ctx, "  "); err != nil || got != nil {
		t.Fatalf("expected nil,nil for empty GetUserSimklConfig, got %+v %v", got, err)
	}
	if err := repo.SaveUserSimklConfig(ctx, "  ", SimklConfig{ClientID: "c"}); err == nil {
		t.Fatal("expected error for empty SaveUserSimklConfig")
	}
	if err := repo.DeleteUserSimklConfig(ctx, "  "); err != nil {
		t.Fatalf("expected nil for empty DeleteUserSimklConfig, got %v", err)
	}
	if got, err := repo.GetUserWeTrakrConfig(ctx, "  "); err != nil || got != nil {
		t.Fatalf("expected nil,nil for empty GetUserWeTrakrConfig, got %+v %v", got, err)
	}
	if err := repo.SaveUserWeTrakrConfig(ctx, "  ", WeTrakrConfig{ClientID: "c"}); err == nil {
		t.Fatal("expected error for empty SaveUserWeTrakrConfig")
	}
	if err := repo.DeleteUserWeTrakrConfig(ctx, "  "); err != nil {
		t.Fatalf("expected nil for empty DeleteUserWeTrakrConfig, got %v", err)
	}

	// Disabled user returns nil,nil.
	if _, err := s.Writer.Exec(`UPDATE users SET is_disabled=1 WHERE id='bob'`); err != nil {
		t.Fatal(err)
	}
	if c, err := repo.GetUserSimklConfig(ctx, "bob"); err != nil || c != nil {
		t.Fatalf("disabled user should not return Simkl config: %+v %v", c, err)
	}
	if c, err := repo.GetUserWeTrakrConfig(ctx, "bob"); err != nil || c != nil {
		t.Fatalf("disabled user should not return WeTrakr config: %+v %v", c, err)
	}

	// Deleting Alice cascades to both user_simkl and user_wetrakr.
	if err := repo.DeleteUser(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.Reader.QueryRow(`SELECT COUNT(*) FROM user_simkl WHERE user_id='alice'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleting user must cascade user_simkl, got count=%d err=%v", count, err)
	}
	if err := s.Reader.QueryRow(`SELECT COUNT(*) FROM user_wetrakr WHERE user_id='alice'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleting user must cascade user_wetrakr, got count=%d err=%v", count, err)
	}

	// Re-enabling Bob restores access to his saved credentials; update & delete work.
	if _, err := s.Writer.Exec(`UPDATE users SET is_disabled=0 WHERE id='bob'`); err != nil {
		t.Fatal(err)
	}
	sc, err := repo.GetUserSimklConfig(ctx, "bob")
	if err != nil || sc == nil || sc.ClientID != "bob-simkl-app" || sc.ClientSecret != "bob-simkl-sec" ||
		sc.AccessToken != "bob-simkl-tok" || sc.RefreshToken != "bob-simkl-ref" || sc.TokenExpiresAt != 1800000000 ||
		!sc.ScrobblePlayback || !sc.SyncWatched {
		t.Fatalf("unexpected Bob Simkl config: %+v err=%v", sc, err)
	}
	wc, err := repo.GetUserWeTrakrConfig(ctx, "bob")
	if err != nil || wc == nil || wc.ClientID != "bob-wetrakr-app" || wc.AccessToken != "bob-wetrakr-tok" ||
		wc.RefreshToken != "bob-wetrakr-ref" || wc.TokenExpiresAt != 1800000500 ||
		!wc.ScrobblePlayback || wc.SyncWatched {
		t.Fatalf("unexpected Bob WeTrakr config: %+v err=%v", wc, err)
	}

	// UUID normalization check.
	rawUpperDashed := "660E8400-E29B-41D4-A716-446655440000"
	normID := guid.Normalize(rawUpperDashed)
	if err := repo.CreateUser(ctx, &UserRecord{ID: normID, Name: "uuid-tracker-user"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveUserSimklConfig(ctx, rawUpperDashed, SimklConfig{ClientID: "s-id", AccessToken: "s-tok"}); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.GetUserSimklConfig(ctx, normID); err != nil || got == nil || got.AccessToken != "s-tok" {
		t.Fatalf("Simkl UUID normalization failed: %+v %v", got, err)
	}
	if err := repo.SaveUserWeTrakrConfig(ctx, rawUpperDashed, WeTrakrConfig{ClientID: "w-id", AccessToken: "w-tok"}); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.GetUserWeTrakrConfig(ctx, normID); err != nil || got == nil || got.AccessToken != "w-tok" {
		t.Fatalf("WeTrakr UUID normalization failed: %+v %v", got, err)
	}

	// Atomic conditional token updates preserve preferences and never resurrect deleted rows.
	ok, err := repo.UpdateUserSimklTokens(ctx, "bob", "bob-simkl-app", "bob-simkl-ref", "bob-simkl-tok-2", "bob-simkl-ref-2", 1900000000)
	if err != nil || !ok {
		t.Fatalf("UpdateUserSimklTokens expected true, got %v %v", ok, err)
	}
	sc2, err := repo.GetUserSimklConfig(ctx, "bob")
	if err != nil || sc2 == nil || sc2.AccessToken != "bob-simkl-tok-2" || sc2.RefreshToken != "bob-simkl-ref-2" ||
		sc2.TokenExpiresAt != 1900000000 || sc2.ClientSecret != "bob-simkl-sec" || !sc2.ScrobblePlayback || !sc2.SyncWatched {
		t.Fatalf("unexpected Simkl config after atomic token update: %+v %v", sc2, err)
	}
	// Stale refresh token does not update.
	if ok, err := repo.UpdateUserSimklTokens(ctx, "bob", "bob-simkl-app", "bob-simkl-ref", "stale", "stale", 0); err != nil || ok {
		t.Fatalf("stale Simkl token update must return false, got %v %v", ok, err)
	}
	if ok, err := repo.UpdateUserSimklTokens(ctx, "", "c", "r", "a", "r2", 0); err != nil || ok {
		t.Fatalf("empty user Simkl token update must return false, got %v %v", ok, err)
	}

	ok, err = repo.UpdateUserWeTrakrTokens(ctx, "bob", "bob-wetrakr-app", "bob-wetrakr-ref", "bob-wetrakr-tok-2", "bob-wetrakr-ref-2", 1900000500)
	if err != nil || !ok {
		t.Fatalf("UpdateUserWeTrakrTokens expected true, got %v %v", ok, err)
	}
	wc2, err := repo.GetUserWeTrakrConfig(ctx, "bob")
	if err != nil || wc2 == nil || wc2.AccessToken != "bob-wetrakr-tok-2" || wc2.RefreshToken != "bob-wetrakr-ref-2" ||
		wc2.TokenExpiresAt != 1900000500 || !wc2.ScrobblePlayback || wc2.SyncWatched {
		t.Fatalf("unexpected WeTrakr config after atomic token update: %+v %v", wc2, err)
	}
	if ok, err := repo.UpdateUserWeTrakrTokens(ctx, "bob", "bob-wetrakr-app", "bob-wetrakr-ref", "stale", "stale", 0); err != nil || ok {
		t.Fatalf("stale WeTrakr token update must return false, got %v %v", ok, err)
	}
	if ok, err := repo.UpdateUserWeTrakrTokens(ctx, "", "c", "r", "a", "r2", 0); err != nil || ok {
		t.Fatalf("empty user WeTrakr token update must return false, got %v %v", ok, err)
	}

	// Explicit deletes + verify conditional token update never resurrects deleted rows.
	if err := repo.DeleteUserSimklConfig(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.UpdateUserSimklTokens(ctx, "bob", "bob-simkl-app", "bob-simkl-ref-2", "resurrected", "r3", 0); err != nil || ok {
		t.Fatalf("deleted Simkl row must never be resurrected: %v %v", ok, err)
	}
	if got, err := repo.GetUserSimklConfig(ctx, "bob"); err != nil || got != nil {
		t.Fatalf("expected nil after DeleteUserSimklConfig, got %+v %v", got, err)
	}
	if err := repo.DeleteUserWeTrakrConfig(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.UpdateUserWeTrakrTokens(ctx, "bob", "bob-wetrakr-app", "bob-wetrakr-ref-2", "resurrected", "r3", 0); err != nil || ok {
		t.Fatalf("deleted WeTrakr row must never be resurrected: %v %v", ok, err)
	}
	if got, err := repo.GetUserWeTrakrConfig(ctx, "bob"); err != nil || got != nil {
		t.Fatalf("expected nil after DeleteUserWeTrakrConfig, got %+v %v", got, err)
	}
}
