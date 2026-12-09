package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestScanLibraryPrunesDeletedPhotoBookAudioBook(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "prune_leaves.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	libDir := filepath.Join(tmpDir, "mixed_lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Keep one surviving file in the root so the empty-root unmounted-storage guard does not skip pruning.
	keptMovie := filepath.Join(libDir, "KeepMe (2024).mkv")
	photoPath := filepath.Join(libDir, "vacation.jpg")
	bookPath := filepath.Join(libDir, "guide.epub")
	audioBookPath := filepath.Join(libDir, "story.m4b")
	videoPath := filepath.Join(libDir, "clip.mp4")
	musicVideoPath := filepath.Join(libDir, "live_mv.mkv")

	for _, p := range []string{keptMovie, photoPath, bookPath, audioBookPath, videoPath, musicVideoPath} {
		if err := os.WriteFile(p, []byte("dummy-media-data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	lib, err := repo.CreateLibrary(ctx, "Mixed", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}

	seedItems := []*sqlite.ItemRecord{
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Movie", MediaType: "Video", Name: "KeepMe", Path: keptMovie},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Photo", MediaType: "Photo", Name: "Vacation", Path: photoPath},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Book", MediaType: "Book", Name: "Guide", Path: bookPath},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "AudioBook", MediaType: "Audio", Name: "Story", Path: audioBookPath},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Video", MediaType: "Video", Name: "Clip", Path: videoPath},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "MusicVideo", MediaType: "Video", Name: "Live MV", Path: musicVideoPath},
	}
	for _, rec := range seedItems {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatalf("seed %s: %v", rec.Type, err)
		}
	}

	// Verify ListLibraryItemPaths returns all 6 leaf items before deletion.
	pathsBefore, err := repo.ListLibraryItemPaths(ctx, lib.ID)
	if err != nil {
		t.Fatalf("ListLibraryItemPaths before: %v", err)
	}
	for _, rec := range seedItems {
		if pathsBefore[rec.Path] != rec.ID {
			t.Fatalf("expected %s (%s) in ListLibraryItemPaths before delete", rec.Type, rec.Path)
		}
	}

	// Delete Photo, Book, AudioBook, Video, MusicVideo from disk (leaving keptMovie on disk).
	for _, p := range []string{photoPath, bookPath, audioBookPath, videoPath, musicVideoPath} {
		if err := os.Remove(p); err != nil {
			t.Fatalf("remove %s: %v", p, err)
		}
	}

	sc := New(repo, nil, nil, nil)
	if _, err := sc.ScanLibrary(ctx, lib.ID); err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}

	// Surviving movie remains; all deleted Photo/Book/AudioBook/Video/MusicVideo items must be pruned.
	if _, err := repo.GetItemRecordByID(ctx, seedItems[0].ID); err != nil {
		t.Fatalf("expected surviving Movie to remain, got err=%v", err)
	}
	for _, rec := range seedItems[1:] {
		if got, err := repo.GetItemRecordByID(ctx, rec.ID); err == nil && got != nil {
			t.Fatalf("expected deleted %s (%s) to be pruned during scan, but still present", rec.Type, rec.Path)
		}
	}
}

func TestIntroDetector_RejectsEscapingSymlinksNonRegularAndOutsideRoot(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "intro_security.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	libDir := filepath.Join(tmpDir, "tv_root")
	outsideDir := filepath.Join(tmpDir, "outside")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	lib, err := repo.CreateLibrary(ctx, "TV", "tvshows", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}
	series := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", IsFolder: true, Name: "SecShow"}
	season := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Season", IsFolder: true, Name: "S1"}
	for _, rec := range []*sqlite.ItemRecord{series, season} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	rt := int64(1300) * introTicksPerSecond
	validEp1 := filepath.Join(libDir, "s01e01.mkv")
	validEp2 := filepath.Join(libDir, "s01e02.mkv")
	outsideTarget := filepath.Join(outsideDir, "secret.mkv")
	escapingLink := filepath.Join(libDir, "s01e03_escape.mkv")
	dirAsEp := filepath.Join(libDir, "s01e04_dir.mkv")
	strmFile := filepath.Join(libDir, "s01e05.strm")

	for _, p := range []string{validEp1, validEp2, outsideTarget, strmFile} {
		if err := os.WriteFile(p, []byte("vid"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideTarget, escapingLink); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirAsEp, 0o755); err != nil {
		t.Fatal(err)
	}

	eps := []*sqlite.ItemRecord{
		{ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID, Type: "Episode", MediaType: "Video", Name: "Valid 1", Path: validEp1, RuntimeTicks: &rt},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID, Type: "Episode", MediaType: "Video", Name: "Valid 2", Path: validEp2, RuntimeTicks: &rt},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID, Type: "Episode", MediaType: "Video", Name: "Escape Symlink", Path: escapingLink, RuntimeTicks: &rt},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID, Type: "Episode", MediaType: "Video", Name: "Outside Direct", Path: outsideTarget, RuntimeTicks: &rt},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID, Type: "Episode", MediaType: "Video", Name: "Dir Ep", Path: dirAsEp, RuntimeTicks: &rt},
		{ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID, Type: "Episode", MediaType: "Video", Name: "Strm Ext", Path: strmFile, IsStrm: false, RuntimeTicks: &rt},
	}
	for _, ep := range eps {
		if err := repo.UpsertItem(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	det := NewIntroDetector(repo, "ffmpeg")
	seen := map[string]bool{}
	det.extractFingerprintFn = func(_ context.Context, mediaPath string) ([]AudioFeatureFrame, error) {
		seen[mediaPath] = true
		return makeDeterministicFrames(60, 1), nil
	}
	det.detectCreditsFn = func(_ context.Context, mediaPath string, _ float64) (float64, bool, error) {
		seen[mediaPath] = true
		return 0, false, nil
	}

	if _, err := det.DetectSeasonMarkers(ctx, season.ID); err != nil {
		t.Fatalf("DetectSeasonMarkers: %v", err)
	}
	realEp1, _ := filepath.EvalSymlinks(validEp1)
	realEp2, _ := filepath.EvalSymlinks(validEp2)
	if len(seen) != 2 || !seen[realEp1] || !seen[realEp2] {
		t.Fatalf("expected ONLY valid in-root regular files to reach FFmpeg, got seen=%+v", seen)
	}
}

func TestFindItemsInOrMatchingDir_PrefixScoped(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "find_dir.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	libDir := filepath.Join(tmpDir, "tv")
	seasonDir := filepath.Join(libDir, "Show", "Season 1")
	otherDir := filepath.Join(libDir, "Show", "Season 10")
	nestedDir := filepath.Join(seasonDir, "Extras")
	for _, d := range []string{seasonDir, otherDir, nestedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	lib, err := repo.CreateLibrary(ctx, "TV", "tvshows", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}
	series := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", IsFolder: true, Name: "Show", Path: filepath.Join(libDir, "Show")}
	season1 := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Season", IsFolder: true, Name: "Season 1", Path: seasonDir}
	ep1 := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, SeasonID: season1.ID, Type: "Episode", MediaType: "Video", Name: "E1", Path: filepath.Join(seasonDir, "ep01.mkv")}
	ep10 := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Episode", MediaType: "Video", Name: "S10E1", Path: filepath.Join(otherDir, "s10e01.mkv")}
	nested := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, Type: "Video", MediaType: "Video", Name: "Extra", Path: filepath.Join(nestedDir, "bonus.mkv")}
	for _, rec := range []*sqlite.ItemRecord{series, season1, ep1, ep10, nested} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	sc := New(repo, nil, nil, nil)
	got := sc.findItemsInOrMatchingDir(ctx, lib.ID, seasonDir)
	gotIDs := make(map[string]bool, len(got))
	for _, r := range got {
		gotIDs[r.ID] = true
	}
	if !gotIDs[season1.ID] || !gotIDs[ep1.ID] || !gotIDs[series.ID] {
		t.Fatalf("expected season1, ep1, and series in results, got %+v", gotIDs)
	}
	if gotIDs[ep10.ID] || gotIDs[nested.ID] {
		t.Fatalf("must not include sibling Season 10 or nested Extras items, got %+v", gotIDs)
	}
}
