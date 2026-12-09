package audio

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAudioLANDelegationAndFailClosedListLibraries(t *testing.T) {
	// 1. isLocalOrSubnetAudioRequest delegates directly to netutil.IsLocalOrLANRequest(r)
	netutil.SetLocalNetworkSubnets(nil)
	t.Cleanup(func() { netutil.SetLocalNetworkSubnets(nil) })

	pubReq := httptest.NewRequest(http.MethodGet, "/", nil)
	pubReq.RemoteAddr = "203.0.113.42:12345"
	if isLocalOrSubnetAudioRequest(pubReq, []string{"203.0.113.0/24"}) {
		t.Fatal("expected legacy customSubnets slice to be ignored in favor of netutil.IsLocalOrLANRequest")
	}

	netutil.SetLocalNetworkSubnets([]string{"203.0.113.0/24"})
	if !isLocalOrSubnetAudioRequest(pubReq, nil) {
		t.Fatal("expected netutil.SetLocalNetworkSubnets to be honored by isLocalOrSubnetAudioRequest")
	}

	spoofedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	spoofedReq.RemoteAddr = "203.0.113.42:12345"
	spoofedReq.Header.Set("X-Forwarded-For", "8.8.8.8")
	if isLocalOrSubnetAudioRequest(spoofedReq, []string{"203.0.113.0/24"}) {
		t.Fatal("expected untrusted forwarding header to be rejected as non-local")
	}

	// 2. resolveSafeLocalAudioPath, isPathWithinRegisteredLibraries, and serveAudioFile fail closed
	//    when h.repo.ListLibraries returns a non-nil error (e.g. closed DB).
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "audio_failclosed.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	if _, err := libRepo.CreateLibrary(ctx, "Music", "music", []string{tmp}); err != nil {
		t.Fatal(err)
	}
	songPath := filepath.Join(tmp, "track.mp3")
	if err := os.WriteFile(songPath, []byte("MP3DATA"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := New(libRepo, config.Default(tmp))
	// While DB is open, path inside registered library succeeds.
	if got, err := h.resolveSafeLocalAudioPath(ctx, songPath, false); err != nil || got == "" {
		t.Fatalf("expected open DB resolveSafeLocalAudioPath to succeed, got path=%q err=%v", got, err)
	}
	if !h.isPathWithinRegisteredLibraries(ctx, songPath) {
		t.Fatal("expected isPathWithinRegisteredLibraries true while DB is open")
	}

	// Close DB so ListLibraries returns an error -> MUST fail closed!
	_ = store.Close()

	if _, err := h.resolveSafeLocalAudioPath(ctx, songPath, false); err == nil {
		t.Fatal("expected resolveSafeLocalAudioPath to fail closed when ListLibraries returns error")
	}
	if h.isPathWithinRegisteredLibraries(ctx, songPath) {
		t.Fatal("expected isPathWithinRegisteredLibraries to return false when ListLibraries returns error")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/Audio/x/stream", nil)
	h.serveAudioFile(rec, req, songPath)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected serveAudioFile to fail closed with 500 when ListLibraries errors, got %d body=%s", rec.Code, rec.Body.String())
	}
}
