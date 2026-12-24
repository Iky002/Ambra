package cloudsync

import (
	"context"
	"path/filepath"
	"testing"
)

func TestClientCachesPrivateAndPublicHTTPClients(t *testing.T) {
	c := NewClient(false)
	pub1 := c.httpClientFor(false)
	pub2 := c.httpClientFor(false)
	if pub1 == nil || pub1 != pub2 {
		t.Fatalf("expected cached public http.Client, got %p vs %p", pub1, pub2)
	}
	priv1 := c.httpClientFor(true)
	priv2 := c.httpClientFor(true)
	if priv1 == nil || priv1 != priv2 {
		t.Fatalf("expected cached private http.Client, got %p vs %p", priv1, priv2)
	}
	if pub1 == priv1 {
		t.Fatal("expected distinct cached clients for public vs private LAN")
	}
}

func TestUpsertMountClearPasswordAndClearToken(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	svc := NewService(st)

	created, err := svc.UpsertMount(ctx, MountConfig{
		Name:            "WebDAV Creds",
		Provider:        ProviderWebDAV,
		BaseURL:         "https://dav.example.com/root",
		RemotePath:      "/",
		Username:        "alice",
		Password:        "top-secret",
		Token:           "tok-secret",
		LocalStrmDir:    filepath.Join(t.TempDir(), "strm"),
		AllowPrivateLAN: false,
	})
	if err != nil {
		t.Fatalf("UpsertMount create: %v", err)
	}
	if created.Password != MaskedSecret || created.Token != MaskedSecret {
		t.Fatalf("expected masked secrets on create, got pass=%q tok=%q", created.Password, created.Token)
	}

	// Updating with empty strings preserves existing secrets on same origin/provider.
	kept, err := svc.UpsertMount(ctx, MountConfig{
		ID:              created.ID,
		Name:            "WebDAV Creds Updated",
		Provider:        ProviderWebDAV,
		BaseURL:         "https://dav.example.com/root",
		RemotePath:      "/",
		Username:        "alice",
		LocalStrmDir:    created.LocalStrmDir,
		AllowPrivateLAN: false,
	})
	if err != nil {
		t.Fatalf("UpsertMount preserve: %v", err)
	}
	if kept.Password != MaskedSecret || kept.Token != MaskedSecret {
		t.Fatalf("expected secrets preserved when empty without Clear flags, got pass=%q tok=%q", kept.Password, kept.Token)
	}

	// Explicitly clearing password and token clears saved secrets on same origin/provider.
	cleared, err := svc.UpsertMount(ctx, MountConfig{
		ID:              created.ID,
		Name:            "WebDAV Creds Cleared",
		Provider:        ProviderWebDAV,
		BaseURL:         "https://dav.example.com/root",
		RemotePath:      "/",
		Username:        "alice",
		ClearPassword:   true,
		ClearToken:      true,
		LocalStrmDir:    created.LocalStrmDir,
		AllowPrivateLAN: false,
	})
	if err != nil {
		t.Fatalf("UpsertMount clear: %v", err)
	}
	if cleared.Password != "" || cleared.Token != "" {
		t.Fatalf("expected secrets cleared when ClearPassword/ClearToken=true, got pass=%q tok=%q", cleared.Password, cleared.Token)
	}
	if cleared.ClearPassword || cleared.ClearToken {
		t.Fatal("expected ClearPassword/ClearToken reset to false after save")
	}
}
