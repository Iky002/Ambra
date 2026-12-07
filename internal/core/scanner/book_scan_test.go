package scanner

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func makeBookTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 120, G: 80, B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func writeBookZip(t *testing.T, dest string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(dest)
	if err != nil {
		t.Fatalf("create zip %s: %v", dest, err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip entry %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
}

func createMinimalEPUBFixture(t *testing.T, dest string) {
	t.Helper()
	writeBookZip(t, dest, map[string][]byte{
		"META-INF/container.xml": []byte(`<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles>
</container>`),
		"OEBPS/content.opf": []byte(`<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>Foundation</dc:title>
    <dc:creator>Isaac Asimov</dc:creator>
    <dc:description>Galactic Empire saga.</dc:description>
    <meta name="cover" content="cover-img"/>
  </metadata>
  <manifest>
    <item id="cover-img" href="cover.png" media-type="image/png"/>
    <item id="ch1" href="ch1.xhtml" media-type="application/xhtml+xml"/>
  </manifest>
  <spine><itemref idref="ch1"/></spine>
</package>`),
		"OEBPS/cover.png": makeBookTestPNG(t),
		"OEBPS/ch1.xhtml": []byte(`<html><body><h1>Psychohistory</h1><p>Hari Seldon.</p></body></html>`),
	})
}

func createMinimalCBZFixture(t *testing.T, dest string) {
	t.Helper()
	writeBookZip(t, dest, map[string][]byte{
		"page1.png": makeBookTestPNG(t),
		"page2.png": makeBookTestPNG(t),
	})
}

func TestIsBookAndAudioBookHelpers(t *testing.T) {
	for _, p := range []string{"a.epub", "b.CBZ", "c.pdf"} {
		if !IsBookFile(p) {
			t.Errorf("IsBookFile(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"a.mp3", "b.mkv", "c.m4b", "d.txt"} {
		if IsBookFile(p) {
			t.Errorf("IsBookFile(%q) = true, want false", p)
		}
	}
	if !IsAudioBookFile("book.m4b") || !IsAudioBookFile("BOOK.M4B") || IsAudioBookFile("song.mp3") {
		t.Error("unexpected IsAudioBookFile result")
	}
	if !IsAudioFile("book.m4b") {
		t.Error("expected .m4b to be recognized by IsAudioFile")
	}
	if defaultAudioCodecForContainer("m4b") != "aac" {
		t.Errorf("defaultAudioCodecForContainer(m4b) = %q, want aac", defaultAudioCodecForContainer("m4b"))
	}
	if isBookLibrary(nil) || isAudioBookLibrary(nil) {
		t.Error("expected nil library to return false")
	}
}

func TestScanBooksLibraryAndAudiobooks(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "books_scan.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(filepath.Join(tmp, "data"))

	booksDir := filepath.Join(tmp, "books")
	if err := os.MkdirAll(booksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	epubPath := filepath.Join(booksDir, "foundation.epub")
	cbzPath := filepath.Join(booksDir, "Akira_Vol1.cbz")
	pdfPath := filepath.Join(booksDir, "Design_Patterns.pdf")
	m4bPath := filepath.Join(booksDir, "Dune_Audiobook.m4b")

	createMinimalEPUBFixture(t, epubPath)
	createMinimalCBZFixture(t, cbzPath)
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n1 0 obj << /Type /Pages /Count 3 >> endobj\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m4bPath, []byte("fake-m4b-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake ffprobe returning chapters + duration + attached pic for .m4b
	fakeFFprobe := filepath.Join(tmp, "fake_ffprobe.sh")
	ffprobeScript := `#!/bin/sh
cat << 'EOF'
{
  "format": {
    "format_name": "mov,mp4,m4a,3gp,3g2,mj2",
    "duration": "3600.0",
    "bit_rate": "128000",
    "tags": {
      "title": "Dune Audiobook",
      "artist": "Frank Herbert"
    }
  },
  "streams": [
    {
      "index": 0,
      "codec_type": "audio",
      "codec_name": "aac",
      "channels": 2,
      "sample_rate": "44100",
      "bit_rate": "128000"
    },
    {
      "index": 1,
      "codec_type": "video",
      "codec_name": "mjpeg",
      "disposition": { "attached_pic": 1 }
    }
  ],
  "chapters": [
    { "id": 0, "start_time": "0.0", "end_time": "1800.0", "tags": { "title": "Chapter 1: Caladan" } },
    { "id": 1, "start_time": "1800.0", "end_time": "3600.0", "tags": { "title": "Chapter 2: Arrakis" } }
  ]
}
EOF
`
	if err := os.WriteFile(fakeFFprobe, []byte(ffprobeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeFFmpeg := filepath.Join(tmp, "fake_ffmpeg.sh")
	coverPNG := makeBookTestPNG(t)
	coverSrc := filepath.Join(tmp, "attached_cover.png")
	if err := os.WriteFile(coverSrc, coverPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	ffmpegScript := "#!/bin/sh\nfor last; do true; done\ncp \"" + coverSrc + "\" \"$last\"\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.FFmpegPath = fakeFFmpeg
	})

	lib, err := repo.CreateLibrary(ctx, "Books & Audiobooks", "books", []string{booksDir})
	if err != nil {
		t.Fatalf("create library: %v", err)
	}

	sc := New(repo, plugins.NewRegistry(), eventbus.New(), cfg)
	sc.SetProber(NewProber(fakeFFprobe))

	stats, err := sc.ScanLibrary(ctx, lib.ID)
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.ItemsAdded != 4 {
		t.Fatalf("ItemsAdded = %d, want 4 (epub, cbz, pdf, m4b)", stats.ItemsAdded)
	}

	// Verify EPUB item + extracted Primary cover
	epubRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, epubPath)
	if err != nil || epubRec == nil {
		t.Fatalf("find epub: %v", err)
	}
	if epubRec.Type != "Book" || epubRec.MediaType != "Book" || epubRec.Container != "epub" {
		t.Fatalf("unexpected epub record: type=%q media=%q container=%q", epubRec.Type, epubRec.MediaType, epubRec.Container)
	}
	if epubRec.Name != "Foundation" || epubRec.Extra.Overview != "Galactic Empire saga." {
		t.Fatalf("unexpected epub metadata: name=%q overview=%q", epubRec.Name, epubRec.Extra.Overview)
	}
	if img, imgErr := repo.GetImageByItemAndType(ctx, epubRec.ID, "Primary", 0); imgErr != nil || img == nil {
		t.Fatalf("expected Primary cover image for EPUB, got err=%v", imgErr)
	}

	// Verify CBZ item + extracted Primary cover
	cbzRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, cbzPath)
	if err != nil || cbzRec == nil {
		t.Fatalf("find cbz: %v", err)
	}
	if cbzRec.Type != "Book" || cbzRec.Container != "cbz" || cbzRec.Name != "Akira Vol1" {
		t.Fatalf("unexpected cbz record: %+v", cbzRec)
	}
	if img, imgErr := repo.GetImageByItemAndType(ctx, cbzRec.ID, "Primary", 0); imgErr != nil || img == nil {
		t.Fatalf("expected Primary cover image for CBZ, got err=%v", imgErr)
	}

	// Verify PDF item
	pdfRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, pdfPath)
	if err != nil || pdfRec == nil {
		t.Fatalf("find pdf: %v", err)
	}
	if pdfRec.Type != "Book" || pdfRec.Container != "pdf" || pdfRec.Name != "Design Patterns" {
		t.Fatalf("unexpected pdf record: %+v", pdfRec)
	}

	// Verify M4B AudioBook item with chapters, duration, and attached cover art
	m4bRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, m4bPath)
	if err != nil || m4bRec == nil {
		t.Fatalf("find m4b: %v", err)
	}
	if m4bRec.Type != "AudioBook" || m4bRec.MediaType != "Audio" || m4bRec.Container != "m4b" {
		t.Fatalf("unexpected m4b record: type=%q media=%q container=%q", m4bRec.Type, m4bRec.MediaType, m4bRec.Container)
	}
	if m4bRec.RuntimeTicks == nil || *m4bRec.RuntimeTicks <= 0 {
		t.Fatalf("expected RuntimeTicks populated from ffprobe, got %v", m4bRec.RuntimeTicks)
	}
	if len(m4bRec.Extra.Chapters) != 2 || m4bRec.Extra.Chapters[0].Name != "Chapter 1: Caladan" {
		t.Fatalf("expected 2 chapters on AudioBook, got %+v", m4bRec.Extra.Chapters)
	}
	if img, imgErr := repo.GetImageByItemAndType(ctx, m4bRec.ID, "Primary", 0); imgErr != nil || img == nil {
		t.Fatalf("expected attached cover image for AudioBook, got err=%v", imgErr)
	}

	// Rescan should skip unchanged files
	stats2, err := sc.ScanLibrary(ctx, lib.ID)
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if stats2.ItemsAdded != 0 {
		t.Fatalf("expected 0 items added on unchanged rescan, got %d", stats2.ItemsAdded)
	}

	// Incremental ScanPath on a newly added EPUB
	epub2Path := filepath.Join(booksDir, "second.epub")
	createMinimalEPUBFixture(t, epub2Path)
	spStats, err := sc.ScanPath(ctx, lib.ID, epub2Path)
	if err != nil {
		t.Fatalf("ScanPath epub: %v", err)
	}
	if spStats.ItemsAdded != 1 {
		t.Fatalf("ScanPath ItemsAdded = %d, want 1", spStats.ItemsAdded)
	}
}

func TestScanMoviesLibraryIgnoresBooksAndMusicScansM4BAsAudioBook(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "mixed_test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(filepath.Join(tmp, "data"))

	movieDir := filepath.Join(tmp, "movies")
	musicDir := filepath.Join(tmp, "music")
	_ = os.MkdirAll(movieDir, 0o755)
	_ = os.MkdirAll(musicDir, 0o755)

	createMinimalEPUBFixture(t, filepath.Join(movieDir, "ignored.epub"))
	if err := os.WriteFile(filepath.Join(musicDir, "story.m4b"), []byte("m4b"), 0o644); err != nil {
		t.Fatal(err)
	}

	movieLib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{movieDir})
	if err != nil {
		t.Fatal(err)
	}
	musicLib, err := repo.CreateLibrary(ctx, "Music", "music", []string{musicDir})
	if err != nil {
		t.Fatal(err)
	}

	sc := New(repo, plugins.NewRegistry(), eventbus.New(), cfg)
	sc.SetProber(NewDisabledProber())

	mStats, err := sc.ScanLibrary(ctx, movieLib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mStats.ItemsAdded != 0 {
		t.Fatalf("movies library should ignore .epub, got ItemsAdded=%d", mStats.ItemsAdded)
	}

	muStats, err := sc.ScanLibrary(ctx, musicLib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if muStats.ItemsAdded != 1 {
		t.Fatalf("music library should scan .m4b, got ItemsAdded=%d", muStats.ItemsAdded)
	}
	m4bRec, err := repo.FindItemByMediaSourcePath(ctx, musicLib.ID, filepath.Join(musicDir, "story.m4b"))
	if err != nil || m4bRec == nil || m4bRec.Type != "AudioBook" {
		t.Fatalf("expected AudioBook in music library for .m4b, got rec=%+v err=%v", m4bRec, err)
	}
}

func TestSaveBookCoverImageExtensionAllowlist(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "cover_ext.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	cfg := config.Default(filepath.Join(tmp, "data"))
	sc := New(repo, plugins.NewRegistry(), eventbus.New(), cfg)

	pngBytes := makeBookTestPNG(t)

	// Disallowed extensions (.svg, .html, .exe, empty) must be rejected
	for _, badExt := range []string{".svg", ".html", ".xhtml", ".exe", "", "jpg"} {
		if sc.saveBookCoverImage(ctx, "item-bad", pngBytes, badExt) {
			t.Errorf("expected saveBookCoverImage to reject ext %q", badExt)
		}
	}

	// .jpeg should normalize to .jpg and succeed
	if !sc.saveBookCoverImage(ctx, "item-jpeg", pngBytes, ".jpeg") {
		t.Fatalf("expected saveBookCoverImage to accept .jpeg")
	}
	if _, err := os.Stat(filepath.Join(sc.imageStorageDir(), "item-jpeg", "primary.jpg")); err != nil {
		t.Fatalf("expected primary.jpg written for .jpeg cover: %v", err)
	}
}
