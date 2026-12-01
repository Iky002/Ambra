package migration

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestMigratorUsernameValidationAndPolicyTighteningRevocation(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "mig_val.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	userRepo := sqlite.NewUserRepo(store)
	m := NewMigrator(store, userRepo)
	ctx := context.Background()

	// 1. Control character in source username -> conflict
	_, _, _, conflict, _, err := m.resolveOrCreateUser(ctx, SourceUser{ID: "u1", Name: "bad\nname"}, true, false)
	if err != nil || conflict == nil {
		t.Fatalf("expected conflict for control char username, got conflict=%+v err=%v", conflict, err)
	}

	// 2. Excessively long username (>128 runes) -> conflict
	_, _, _, conflict, _, err = m.resolveOrCreateUser(ctx, SourceUser{ID: "u2", Name: strings.Repeat("a", 129)}, true, false)
	if err != nil || conflict == nil {
		t.Fatalf("expected conflict for >128 char username, got conflict=%+v err=%v", conflict, err)
	}

	// 3. Policy tightening on existing non-admin user triggers onUserRevoked
	existing := &sqlite.UserRecord{
		ID:     "user0000000000000000000000000001",
		Name:   "viewer",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	existing.Policy.EnableRemoteAccess = true
	existing.Policy.EnableAllFolders = true
	if err := userRepo.CreateUser(ctx, existing); err != nil {
		t.Fatal(err)
	}

	var revoked []string
	m.SetOnUserRevoked(func(_ context.Context, userID string) {
		revoked = append(revoked, userID)
	})

	tightened := sqlite.DefaultUserPolicy(false)
	tightened.EnableRemoteAccess = false
	_, matched, _, _, _, err := m.resolveOrCreateUser(ctx, SourceUser{
		ID:            "src-viewer",
		Name:          "viewer",
		Policy:        tightened,
		Configuration: sqlite.DefaultUserConfig(),
	}, true, false)
	if err != nil || !matched {
		t.Fatalf("expected matched user merge, got matched=%v err=%v", matched, err)
	}
	if len(revoked) != 1 || revoked[0] != existing.ID {
		t.Fatalf("expected onUserRevoked called with %s, got %+v", existing.ID, revoked)
	}

	// 4. EnableLiveTvAccess tightening (true -> false) triggers onUserRevoked while preserving tokens when IsDisabled=false,
	// whereas IsDisabled=true deletes tokens.
	liveTVUser := &sqlite.UserRecord{
		ID:     "user0000000000000000000000000002",
		Name:   "livetv_viewer",
		Policy: sqlite.DefaultUserPolicy(false),
		Config: sqlite.DefaultUserConfig(),
	}
	liveTVUser.Policy.EnableLiveTvAccess = true
	liveTVUser.Policy.EnableRemoteAccess = false
	liveTVUser.Policy.EnableAllFolders = true
	if err := userRepo.CreateUser(ctx, liveTVUser); err != nil {
		t.Fatal(err)
	}
	if err := userRepo.CreateAccessToken(ctx, &sqlite.AccessTokenRecord{
		Token:    "tok-livetv-viewer",
		UserID:   liveTVUser.ID,
		DeviceID: "dev-tv",
		AppName:  "Test",
	}); err != nil {
		t.Fatal(err)
	}

	revoked = nil
	noLiveTV := liveTVUser.Policy
	noLiveTV.EnableLiveTvAccess = false
	_, matched, _, _, _, err = m.resolveOrCreateUser(ctx, SourceUser{
		ID:            "src-livetv-viewer",
		Name:          "livetv_viewer",
		Policy:        noLiveTV,
		Configuration: sqlite.DefaultUserConfig(),
	}, true, false)
	if err != nil || !matched {
		t.Fatalf("expected matched livetv_viewer merge, got matched=%v err=%v", matched, err)
	}
	if len(revoked) != 1 || revoked[0] != liveTVUser.ID {
		t.Fatalf("expected onUserRevoked called on EnableLiveTvAccess tightening, got %+v", revoked)
	}
	if tok, tErr := userRepo.GetAccessToken(ctx, "tok-livetv-viewer"); tErr != nil || tok == nil {
		t.Fatalf("expected non-disabled policy tightening to preserve SQLite access token, got tok=%+v err=%v", tok, tErr)
	}

	disabledPol := noLiveTV
	disabledPol.IsDisabled = true
	_, _, _, _, _, err = m.resolveOrCreateUser(ctx, SourceUser{
		ID:            "src-livetv-viewer",
		Name:          "livetv_viewer",
		Policy:        disabledPol,
		Configuration: sqlite.DefaultUserConfig(),
	}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if tok, tErr := userRepo.GetAccessToken(ctx, "tok-livetv-viewer"); tErr == nil && tok != nil {
		t.Fatalf("expected IsDisabled=true merge to delete SQLite access token, got %+v", tok)
	}
}

func TestIsPolicyTightenedParentalPlaybackAndTagRules(t *testing.T) {
	base := sqlite.DefaultUserPolicy(false)
	r10 := 10
	r5 := 5

	noPlayback := base
	noPlayback.EnableMediaPlayback = false
	if !isPolicyTightened(base, noPlayback) {
		t.Fatal("expected isPolicyTightened=true when EnableMediaPlayback disabled")
	}

	unrated := base
	unrated.BlockUnratedItems = []string{"Movie"}
	if !isPolicyTightened(base, unrated) {
		t.Fatal("expected isPolicyTightened=true when BlockUnratedItems added")
	}

	rated10 := base
	rated10.MaxParentalRating = &r10
	rated5 := base
	rated5.MaxParentalRating = &r5
	if !isPolicyTightened(base, rated10) || !isPolicyTightened(rated10, rated5) {
		t.Fatal("expected isPolicyTightened=true when MaxParentalRating added or lowered")
	}
	if isPolicyTightened(rated5, rated10) {
		t.Fatal("expected isPolicyTightened=false when MaxParentalRating relaxed")
	}

	blockedTag := base
	blockedTag.BlockedTags = []string{"nsfw"}
	if !isPolicyTightened(base, blockedTag) {
		t.Fatal("expected isPolicyTightened=true when BlockedTags added")
	}

	allowedTag := base
	allowedTag.AllowedTags = []string{"kids"}
	if !isPolicyTightened(base, allowedTag) {
		t.Fatal("expected isPolicyTightened=true when AllowedTags changed")
	}
	sameAllowedCase := base
	sameAllowedCase.AllowedTags = []string{" KIDS "}
	if isPolicyTightened(allowedTag, sameAllowedCase) {
		t.Fatal("expected isPolicyTightened=false when AllowedTags normalized set is unchanged")
	}
}

