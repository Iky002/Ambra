package governance

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestCleanupOrphansDoesNotHoldWriterLockDuringStatAndDeletesChildExtras(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "gov_cleanup.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	svc, err := NewService(Options{Store: st, LibraryRepo: repo})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	libDir := filepath.Join(tmpDir, "movies")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	existingPath := filepath.Join(libDir, "alive.mkv")
	if err := os.WriteFile(existingPath, []byte("alive"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingPath := filepath.Join(libDir, "gone.mkv")
	extraPath := filepath.Join(libDir, "gone-trailer.mkv")

	alive := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Alive", Path: existingPath}
	orphan := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "Orphan", Path: missingPath}
	extra := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: orphan.ID, Type: "Video", MediaType: "Video", Name: "Orphan Trailer", Path: extraPath,
		Extra: sqlite.ItemExtra{ExtraType: "Trailer"},
	}
	for _, rec := range []*sqlite.ItemRecord{alive, orphan, extra} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.EnqueueAudit(ctx, EnqueueAuditInput{ItemID: orphan.ID, ItemName: orphan.Name, ItemType: "Movie"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnqueueAudit(ctx, EnqueueAuditInput{ItemID: extra.ID, ItemName: extra.Name, ItemType: "Video"}); err != nil {
		t.Fatal(err)
	}

	// 1. Verify CleanupOrphans with ONLY existing (non-orphan) items does NOT acquire Writer tx at all!
	// Hold an active Writer transaction on st.Writer; CleanupOrphans on `alive.ID` must complete
	// immediately using only st.Reader + os.Stat without blocking on the writer lock.
	holdTx, err := st.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin holding tx: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	noopRes, err := svc.CleanupOrphans(shortCtx, []string{alive.ID})
	_ = holdTx.Rollback()
	if err != nil {
		t.Fatalf("CleanupOrphans on existing item blocked or failed while writer tx held: %v", err)
	}
	if noopRes.Deleted != 0 || noopRes.Requested != 1 {
		t.Fatalf("expected 0 deleted for existing item, got %+v", noopRes)
	}

	// 2. Now run CleanupOrphans on [alive, orphan]: deletes orphan + child extra + audits, preserves alive.
	res, err := svc.CleanupOrphans(ctx, []string{alive.ID, orphan.ID})
	if err != nil {
		t.Fatalf("CleanupOrphans: %v", err)
	}
	if res.Deleted != 1 || len(res.DeletedIDs) != 1 || res.DeletedIDs[0] != orphan.ID {
		t.Fatalf("expected only orphan deleted, got %+v", res)
	}
	if _, err := repo.GetItemRecordByID(ctx, alive.ID); err != nil {
		t.Fatalf("alive item should remain: %v", err)
	}
	if _, err := repo.GetItemRecordByID(ctx, orphan.ID); err == nil {
		t.Fatalf("orphan item should be deleted")
	}
	if _, err := repo.GetItemRecordByID(ctx, extra.ID); err == nil {
		t.Fatalf("orphan child extra should be deleted")
	}
	audits, err := svc.ListAudits(ctx, "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 0 {
		t.Fatalf("expected scrape_audit_queue entries for orphan and child extra removed, got %+v", audits)
	}
}

func TestCleanupOrphansPhase2TOCTOUGuard(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "gov_cleanup_toctou.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	svc, err := NewService(Options{Store: st, LibraryRepo: repo})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	libDir := filepath.Join(tmpDir, "movies")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	liveFile := filepath.Join(libDir, "reappeared.mkv")
	if err := os.WriteFile(liveFile, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}

	itemPathChanged := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "PathChanged", Path: filepath.Join(libDir, "missing1.mkv")}
	itemSourcesChanged := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "SourcesChanged", Path: filepath.Join(libDir, "missing2.mkv")}
	itemBecameStrm := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "BecameStrm", Path: filepath.Join(libDir, "missing3.mkv")}
	itemBecameFolder := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "BecameFolder", Path: filepath.Join(libDir, "missing4.mkv")}
	itemStillOrphan := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "StillOrphan", Path: filepath.Join(libDir, "missing5.mkv")}

	for _, rec := range []*sqlite.ItemRecord{itemPathChanged, itemSourcesChanged, itemBecameStrm, itemBecameFolder, itemStillOrphan} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate concurrent mutations occurring AFTER Phase 1 scan and BEFORE Phase 2 delete tx!
	svc.beforeOrphanDeleteTx = func() {
		if _, err := st.Writer.ExecContext(ctx, `UPDATE items SET path = ? WHERE id = ?`, liveFile, itemPathChanged.ID); err != nil {
			t.Errorf("mutate itemPathChanged: %v", err)
		}
		if _, err := st.Writer.ExecContext(ctx, `INSERT INTO item_media_sources (id, item_id, name, path, protocol, is_remote) VALUES (?, ?, 'live', ?, 'File', 0)`, guid.New(), itemSourcesChanged.ID, liveFile); err != nil {
			t.Errorf("mutate itemSourcesChanged: %v", err)
		}
		if _, err := st.Writer.ExecContext(ctx, `UPDATE items SET is_strm = 1 WHERE id = ?`, itemBecameStrm.ID); err != nil {
			t.Errorf("mutate itemBecameStrm: %v", err)
		}
		if _, err := st.Writer.ExecContext(ctx, `UPDATE items SET is_folder = 1 WHERE id = ?`, itemBecameFolder.ID); err != nil {
			t.Errorf("mutate itemBecameFolder: %v", err)
		}
	}

	res, err := svc.CleanupOrphans(ctx, []string{
		itemPathChanged.ID,
		itemSourcesChanged.ID,
		itemBecameStrm.ID,
		itemBecameFolder.ID,
		itemStillOrphan.ID,
	})
	if err != nil {
		t.Fatalf("CleanupOrphans: %v", err)
	}
	if res.Deleted != 1 || len(res.DeletedIDs) != 1 || res.DeletedIDs[0] != itemStillOrphan.ID {
		t.Fatalf("expected ONLY itemStillOrphan deleted, got %+v", res)
	}

	for _, keep := range []*sqlite.ItemRecord{itemPathChanged, itemSourcesChanged, itemBecameStrm, itemBecameFolder} {
		if _, err := repo.GetItemRecordByID(ctx, keep.ID); err != nil {
			t.Fatalf("expected mutated item %s (%s) to be skipped cleanly and preserved, err=%v", keep.Name, keep.ID, err)
		}
	}
	if _, err := repo.GetItemRecordByID(ctx, itemStillOrphan.ID); err == nil {
		t.Fatalf("expected unchanged orphan itemStillOrphan to be deleted")
	}
}
