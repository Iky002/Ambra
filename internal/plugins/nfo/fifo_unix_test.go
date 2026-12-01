//go:build !windows

package nfo

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/plugins"
)

func TestReadLimitedNFORejectsFIFOWithoutBlocking(t *testing.T) {
	tmp := t.TempDir()
	mediaDir := filepath.Join(tmp, "movie")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	moviePath := filepath.Join(mediaDir, "Movie.mkv")
	if err := os.WriteFile(moviePath, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(mediaDir, "Movie.nfo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := readLimitedNFO(fifoPath)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected readLimitedNFO to reject FIFO .nfo")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("readLimitedNFO blocked on FIFO .nfo")
	}

	// Intra-directory symlink pointing to a FIFO must also be rejected before os.Open without blocking.
	symDir := filepath.Join(tmp, "symmovie")
	if err := os.MkdirAll(symDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symMovie := filepath.Join(symDir, "SymMovie.mkv")
	if err := os.WriteFile(symMovie, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	localFIFO := filepath.Join(symDir, "target_pipe.nfo")
	if err := syscall.Mkfifo(localFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo localFIFO: %v", err)
	}
	symNFO := filepath.Join(symDir, "SymMovie.nfo")
	if err := os.Symlink(localFIFO, symNFO); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	doneSym := make(chan error, 1)
	go func() {
		_, err := readLimitedNFO(symNFO)
		doneSym <- err
	}()
	select {
	case err := <-doneSym:
		if err == nil {
			t.Fatal("expected readLimitedNFO to reject symlink to FIFO .nfo")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("readLimitedNFO blocked on symlink to FIFO .nfo")
	}

	p := New()
	metaDone := make(chan *plugins.MetadataResult, 1)
	go func() {
		res, _ := p.FetchMetadata(context.Background(), plugins.MediaQuery{ItemType: "Movie", Path: moviePath})
		metaDone <- res
	}()
	select {
	case res := <-metaDone:
		if res != nil {
			t.Fatalf("expected nil metadata for FIFO .nfo, got %+v", res)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("FetchMetadata blocked on FIFO .nfo")
	}
}
