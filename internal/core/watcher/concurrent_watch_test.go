package watcher

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentWatchLibrarySameLibraryDoesNotInterleave(t *testing.T) {
	w, err := New(func(context.Context, string, []string) {})
	if err != nil {
		t.Fatalf("New watcher: %v", err)
	}
	defer func() { _ = w.Close() }()

	rootA := filepath.Join(t.TempDir(), "a")
	rootB := filepath.Join(t.TempDir(), "b")
	for _, sub := range []string{
		filepath.Join(rootA, "s1"),
		filepath.Join(rootA, "s2"),
		filepath.Join(rootB, "t1"),
		filepath.Join(rootB, "t2"),
	} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		roots := []string{rootA}
		if i%2 == 1 {
			roots = []string{rootB}
		}
		wg.Add(1)
		go func(r []string) {
			defer wg.Done()
			if err := w.WatchLibrary("lib-race", r); err != nil {
				t.Errorf("WatchLibrary: %v", err)
			}
		}(roots)
	}
	wg.Wait()

	// Final state must belong cleanly to either rootA OR rootB (never a mixed subset of both!).
	w.mu.Lock()
	dirs := make([]string, 0, len(w.libDirs["lib-race"]))
	for d := range w.libDirs["lib-race"] {
		dirs = append(dirs, d)
	}
	roots := append([]string(nil), w.libRoots["lib-race"]...)
	w.mu.Unlock()

	if len(roots) != 1 || len(dirs) != 3 {
		t.Fatalf("expected 1 root and 3 watched dirs (root + 2 subdirs), got roots=%v dirs=%v", roots, dirs)
	}
	activeRoot := roots[0]
	for _, d := range dirs {
		rel, err := filepath.Rel(activeRoot, d)
		if err != nil || rel == ".." || len(rel) >= 2 && rel[:2] == ".." {
			t.Fatalf("interleaved dir %q does not belong to active root %q (all dirs=%v)", d, activeRoot, dirs)
		}
	}
}
