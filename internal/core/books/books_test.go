package books

import (
	"archive/zip"
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeTinyPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	c := color.RGBA{R: r, G: g, B: b, A: 255}
	img.Set(0, 0, c)
	img.Set(1, 0, c)
	img.Set(0, 1, c)
	img.Set(1, 1, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func writeZipFixture(t *testing.T, dest string, files map[string][]byte) {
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
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
}

func TestInspectAndReadEPUB_FullFeatures(t *testing.T) {
	dir := t.TempDir()
	epubPath := filepath.Join(dir, "dune_book.epub")
	coverPNG := makeTinyPNG(t, 200, 120, 40)
	figPNG := makeTinyPNG(t, 10, 20, 30)

	containerXML := `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`

	contentOPF := `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>Dune</dc:title>
    <dc:creator>Frank Herbert</dc:creator>
    <dc:description>&lt;p&gt;Desert planet Arrakis.&lt;/p&gt;</dc:description>
    <dc:language>en</dc:language>
    <meta name="cover" content="cover-img"/>
  </metadata>
  <manifest>
    <item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/>
    <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>
    <item id="cover-img" href="images/cover.png" media-type="image/png"/>
    <item id="fig1" href="images/fig 1.png" media-type="image/png"/>
    <item id="ch1" href="text/ch1.xhtml" media-type="application/xhtml+xml"/>
    <item id="ch2" href="text/ch2.xhtml" media-type="application/xhtml+xml"/>
    <item id="ch3" href="text/ch3.xhtml" media-type="application/xhtml+xml"/>
  </manifest>
  <spine toc="ncx">
    <itemref idref="ch1"/>
    <itemref idref="ch2"/>
    <itemref idref="ch3"/>
    <itemref idref="missing-id"/>
  </spine>
</package>`

	navXHTML := `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">
<body>
  <nav epub:type="toc">
    <ol>
      <li><a href="text/ch1.xhtml#top"><span>Book One: Dune</span></a></li>
    </ol>
  </nav>
</body>
</html>`

	tocNCX := `<?xml version="1.0" encoding="UTF-8"?>
<ncx xmlns="http://www.daisy.org/z3986/2005/ncx/" version="2005-1">
  <navMap>
    <navPoint id="np1">
      <navLabel><text>Book One NCX</text></navLabel>
      <content src="text/ch1.xhtml"/>
      <navPoint id="np2">
        <navLabel><text>Book Two: Muad'Dib</text></navLabel>
        <content src="text/ch2.xhtml#sec1"/>
      </navPoint>
    </navPoint>
  </navMap>
</ncx>`

	ch1XHTML := `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
<head><title>Ch1</title><style>body { color: red; }</style></head>
<body>
  <h1 onclick="alert(1)" onmouseover='evil()' onload=bad()>Beginning</h1>
  <script>alert('xss')</script>
  <iframe src="https://evil.example"></iframe>
  <object data="evil.swf"></object>
  <embed src="evil.swf"/>
  <form action="javascript:steal()"><input type="text"/></form>
  <p>A beginning is the time for taking the most delicate care.</p>
  <img src="../images/fig%201.png" alt="Figure"/>
  <a href="javascript:alert(2)">Bad Link</a>
  <a href="../images/cover.png">View Cover</a>
  <a href="https://example.com/ref">External</a>
  <svg><image xlink:href="../images/cover.png"/></svg>
</body>
</html>`

	ch2XHTML := `<p>Plain body without html wrapper</p>`
	ch3XHTML := `<html><body><p>Fallback chapter title</p></body></html>`

	writeZipFixture(t, epubPath, map[string][]byte{
		"META-INF/container.xml": []byte(containerXML),
		"OEBPS/content.opf":      []byte(contentOPF),
		"OEBPS/nav.xhtml":        []byte(navXHTML),
		"OEBPS/toc.ncx":          []byte(tocNCX),
		"OEBPS/images/cover.png": coverPNG,
		"OEBPS/images/fig 1.png": figPNG,
		"OEBPS/text/ch1.xhtml":   []byte(ch1XHTML),
		"OEBPS/text/ch2.xhtml":   []byte(ch2XHTML),
		"OEBPS/text/ch3.xhtml":   []byte(ch3XHTML),
	})

	meta, err := Inspect(epubPath)
	if err != nil {
		t.Fatalf("Inspect epub: %v", err)
	}
	if meta.Format != "epub" {
		t.Fatalf("format = %q, want epub", meta.Format)
	}
	if meta.Title != "Dune" {
		t.Fatalf("title = %q, want Dune", meta.Title)
	}
	if meta.Author != "Frank Herbert" {
		t.Fatalf("author = %q, want Frank Herbert", meta.Author)
	}
	if meta.Overview != "Desert planet Arrakis." {
		t.Fatalf("overview = %q", meta.Overview)
	}
	if meta.Language != "en" {
		t.Fatalf("language = %q, want en", meta.Language)
	}
	if meta.PageCount != 3 || len(meta.Chapters) != 3 {
		t.Fatalf("chapters len = %d, page_count = %d, want 3", len(meta.Chapters), meta.PageCount)
	}
	if meta.Chapters[0].Title != "Book One: Dune" {
		t.Fatalf("ch0 title = %q, want Book One: Dune (EPUB3 nav)", meta.Chapters[0].Title)
	}
	if meta.Chapters[1].Title != "Book Two: Muad'Dib" {
		t.Fatalf("ch1 title = %q, want Book Two: Muad'Dib (NCX)", meta.Chapters[1].Title)
	}
	if meta.Chapters[2].Title != "Chapter 3" {
		t.Fatalf("ch2 title = %q, want Chapter 3 (fallback)", meta.Chapters[2].Title)
	}
	if !bytes.Equal(meta.CoverBytes, coverPNG) || meta.CoverExt != ".png" {
		t.Fatalf("cover mismatch: len=%d ext=%q", len(meta.CoverBytes), meta.CoverExt)
	}

	title, sanitized, err := ReadChapterHTML(epubPath, 0, "/Books/book-1/Resource/")
	if err != nil {
		t.Fatalf("ReadChapterHTML(0): %v", err)
	}
	if title != "Book One: Dune" {
		t.Fatalf("title = %q", title)
	}
	for _, forbidden := range []string{"<script", "<iframe", "<object", "<embed", "<form", "onclick=", "onmouseover=", "onload=", "javascript:"} {
		if strings.Contains(strings.ToLower(sanitized), forbidden) {
			t.Errorf("sanitized HTML still contains forbidden %q: %s", forbidden, sanitized)
		}
	}
	if !strings.Contains(sanitized, `src="/Books/book-1/Resource/OEBPS/images/fig%201.png"`) {
		t.Errorf("expected rewritten img src, got: %s", sanitized)
	}
	if !strings.Contains(sanitized, `href="/Books/book-1/Resource/OEBPS/images/cover.png"`) {
		t.Errorf("expected rewritten image href, got: %s", sanitized)
	}
	if strings.Contains(strings.ToLower(sanitized), "<svg") || strings.Contains(strings.ToLower(sanitized), "xlink:href") {
		t.Errorf("expected svg subtree to be dropped, got: %s", sanitized)
	}
	if !strings.Contains(sanitized, `href="https://example.com/ref"`) {
		t.Errorf("expected external href preserved, got: %s", sanitized)
	}

	// Chapter without <body> wrapper
	_, ch2HTML, err := ReadChapterHTML(epubPath, 1, "/Books/book-1/Resource/")
	if err != nil || !strings.Contains(ch2HTML, "Plain body") {
		t.Fatalf("ReadChapterHTML(1) = %q, err=%v", ch2HTML, err)
	}

	// Out of range chapter
	if _, _, err := ReadChapterHTML(epubPath, -1, "/"); !errors.Is(err, ErrChapterOutOfRange) {
		t.Fatalf("expected ErrChapterOutOfRange for -1, got %v", err)
	}
	if _, _, err := ReadChapterHTML(epubPath, 99, "/"); !errors.Is(err, ErrChapterOutOfRange) {
		t.Fatalf("expected ErrChapterOutOfRange for 99, got %v", err)
	}

	// ReadResource valid + traversal rejection
	resData, ct, err := ReadResource(epubPath, "OEBPS/images/fig%201.png")
	if err != nil {
		t.Fatalf("ReadResource valid: %v", err)
	}
	if !bytes.Equal(resData, figPNG) || ct != "image/png" {
		t.Fatalf("resource mismatch: len=%d ct=%q", len(resData), ct)
	}
	for _, badPath := range []string{"", "../secret", "OEBPS/../../etc/passwd", "OEBPS/%2e%2e/secret", "foo\\bar.png", "a\x00b"} {
		if _, _, err := ReadResource(epubPath, badPath); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("ReadResource(%q) err = %v, want ErrInvalidPath", badPath, err)
		}
	}
	if _, _, err := ReadResource(epubPath, "OEBPS/does-not-exist.png"); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("expected ErrResourceNotFound, got %v", err)
	}
}

func TestInspectEPUB_CoverDetectionFallbacks(t *testing.T) {
	dir := t.TempDir()
	coverPNG := makeTinyPNG(t, 1, 2, 3)

	// Case 1: properties="cover-image"
	epub1 := filepath.Join(dir, "prop_cover.epub")
	writeZipFixture(t, epub1, map[string][]byte{
		"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`),
		"content.opf": []byte(`<package><metadata></metadata><manifest>
			<item id="c" href="art.png" media-type="image/png" properties="cover-image"/>
			<item id="ch1" href="ch1.xhtml" media-type="application/xhtml+xml"/>
		</manifest><spine><itemref idref="ch1"/></spine></package>`),
		"art.png":   coverPNG,
		"ch1.xhtml": []byte(`<body>hi</body>`),
	})
	m1, err := Inspect(epub1)
	if err != nil {
		t.Fatalf("Inspect prop_cover: %v", err)
	}
	if m1.Title != "prop cover" {
		t.Fatalf("fallback title = %q, want 'prop cover'", m1.Title)
	}
	if !bytes.Equal(m1.CoverBytes, coverPNG) {
		t.Fatalf("expected cover via properties=cover-image")
	}

	// Case 2: id contains "cover"
	epub2 := filepath.Join(dir, "id_cover.epub")
	writeZipFixture(t, epub2, map[string][]byte{
		"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`),
		"content.opf": []byte(`<package><metadata></metadata><manifest>
			<item id="book-cover-art" href="front.jpeg" media-type="image/jpeg"/>
		</manifest><spine></spine></package>`),
		"front.jpeg": []byte{0xFF, 0xD8, 0xFF, 0xE0},
	})
	m2, err := Inspect(epub2)
	if err != nil {
		t.Fatalf("Inspect id_cover: %v", err)
	}
	if len(m2.CoverBytes) != 4 || m2.CoverExt != ".jpg" {
		t.Fatalf("expected cover via id heuristic, got len=%d ext=%q", len(m2.CoverBytes), m2.CoverExt)
	}
}

func TestInspectAndReadCBZ(t *testing.T) {
	dir := t.TempDir()
	cbzPath := filepath.Join(dir, "One_Piece_Vol1.cbz")
	p1 := makeTinyPNG(t, 1, 1, 1)
	p2 := makeTinyPNG(t, 2, 2, 2)
	p10 := makeTinyPNG(t, 10, 10, 10)

	writeZipFixture(t, cbzPath, map[string][]byte{
		"__MACOSX/page1.png": []byte("junk"),
		".DS_Store":          []byte("junk"),
		"notes.txt":          []byte("ignore"),
		"page10.png":         p10,
		"page2.png":          p2,
		"page1.png":          p1,
	})

	meta, err := Inspect(cbzPath)
	if err != nil {
		t.Fatalf("Inspect cbz: %v", err)
	}
	if meta.Format != "cbz" || meta.Title != "One Piece Vol1" || meta.PageCount != 3 {
		t.Fatalf("unexpected cbz meta: %+v", meta)
	}
	if !bytes.Equal(meta.CoverBytes, p1) || meta.CoverExt != ".png" {
		t.Fatalf("expected page1.png as cover")
	}

	got0, ct0, err := ReadPage(cbzPath, 0)
	if err != nil || !bytes.Equal(got0, p1) || ct0 != "image/png" {
		t.Fatalf("ReadPage(0): ct=%q err=%v", ct0, err)
	}
	got1, _, err := ReadPage(cbzPath, 1)
	if err != nil || !bytes.Equal(got1, p2) {
		t.Fatalf("ReadPage(1) should be page2.png (natural sort before page10.png): err=%v", err)
	}
	got2, _, err := ReadPage(cbzPath, 2)
	if err != nil || !bytes.Equal(got2, p10) {
		t.Fatalf("ReadPage(2) should be page10.png: err=%v", err)
	}
	if _, _, err := ReadPage(cbzPath, -1); !errors.Is(err, ErrPageOutOfRange) {
		t.Fatalf("expected ErrPageOutOfRange for -1, got %v", err)
	}
	if _, _, err := ReadPage(cbzPath, 3); !errors.Is(err, ErrPageOutOfRange) {
		t.Fatalf("expected ErrPageOutOfRange for 3, got %v", err)
	}
}

func TestInspectPDF(t *testing.T) {
	dir := t.TempDir()

	// Valid PDF with /Type /Pages /Count 5
	pdf1 := filepath.Join(dir, "Go_Programming.pdf")
	content1 := "%PDF-1.4\n1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n2 0 obj << /Type /Pages /Kids [3 0 R] /Count 5 >> endobj\n3 0 obj << /Type /Page >> endobj\n%%EOF\n"
	if err := os.WriteFile(pdf1, []byte(content1), 0o644); err != nil {
		t.Fatal(err)
	}
	m1, err := Inspect(pdf1)
	if err != nil {
		t.Fatalf("Inspect pdf1: %v", err)
	}
	if m1.Format != "pdf" || m1.Title != "Go Programming" || m1.PageCount != 5 {
		t.Fatalf("unexpected pdf1 meta: %+v", m1)
	}

	// Valid PDF without /Count, relying on /Type /Page counting
	pdf2 := filepath.Join(dir, "Scanned.pdf")
	content2 := "%PDF-1.7\n1 0 obj << /Type /Pages >> endobj\n2 0 obj << /Type /Page >> endobj\n3 0 obj << /Type /Page /Parent 1 0 R >> endobj\n"
	if err := os.WriteFile(pdf2, []byte(content2), 0o644); err != nil {
		t.Fatal(err)
	}
	m2, err := Inspect(pdf2)
	if err != nil {
		t.Fatalf("Inspect pdf2: %v", err)
	}
	if m2.PageCount != 2 {
		t.Fatalf("pdf2 page count = %d, want 2", m2.PageCount)
	}

	// Invalid PDF header
	badPDF := filepath.Join(dir, "not_a_pdf.pdf")
	if err := os.WriteFile(badPDF, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(badPDF); !errors.Is(err, ErrInvalidBook) {
		t.Fatalf("expected ErrInvalidBook for bad PDF, got %v", err)
	}

	// Unsupported extension
	if _, err := Inspect(filepath.Join(dir, "readme.txt")); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected ErrUnsupportedFormat, got %v", err)
	}
}

func TestNaturalLessAndHelpers(t *testing.T) {
	if !naturalLess("page2.jpg", "page10.jpg") {
		t.Error("expected page2.jpg < page10.jpg")
	}
	if !naturalLess("ch1/p1.png", "ch1/p01.png") {
		t.Error("expected p1.png < p01.png")
	}
	if naturalLess("page10.jpg", "page2.jpg") {
		t.Error("expected !(page10.jpg < page2.jpg)")
	}
	if contentTypeForExt(".webp") != "image/webp" || contentTypeForExt(".woff2") != "font/woff2" || contentTypeForExt(".unknown") != "application/octet-stream" {
		t.Error("unexpected contentTypeForExt result")
	}
	if extForImageMediaType("image/webp; charset=binary") != ".webp" || extForImageMediaType("text/plain") != "" {
		t.Error("unexpected extForImageMediaType result")
	}
}

func TestBookErrorPathsAndCoverage(t *testing.T) {
	dir := t.TempDir()

	// Missing files
	if _, err := Inspect(filepath.Join(dir, "missing.pdf")); err == nil {
		t.Error("expected error for missing pdf")
	}
	if _, err := Inspect(filepath.Join(dir, "missing.cbz")); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for missing cbz, got %v", err)
	}
	if _, _, err := ReadPage(filepath.Join(dir, "missing.cbz"), 0); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for ReadPage on missing cbz, got %v", err)
	}
	if _, err := Inspect(filepath.Join(dir, "missing.epub")); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for missing epub, got %v", err)
	}
	if _, _, err := ReadChapterHTML(filepath.Join(dir, "missing.epub"), 0, "/"); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for ReadChapterHTML on missing epub, got %v", err)
	}
	if _, _, err := ReadResource(filepath.Join(dir, "missing.epub"), "a.png"); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for ReadResource on missing epub, got %v", err)
	}

	// EPUB missing container.xml
	noContainer := filepath.Join(dir, "no_container.epub")
	writeZipFixture(t, noContainer, map[string][]byte{"a.txt": []byte("hi")})
	if _, err := Inspect(noContainer); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for missing container.xml, got %v", err)
	}

	// EPUB invalid container XML
	badContainer := filepath.Join(dir, "bad_container.epub")
	writeZipFixture(t, badContainer, map[string][]byte{"META-INF/container.xml": []byte("<broken")})
	if _, err := Inspect(badContainer); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for bad container XML, got %v", err)
	}

	// EPUB empty rootfile
	emptyRoot := filepath.Join(dir, "empty_root.epub")
	writeZipFixture(t, emptyRoot, map[string][]byte{"META-INF/container.xml": []byte("<container><rootfiles></rootfiles></container>")})
	if _, err := Inspect(emptyRoot); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for empty rootfiles, got %v", err)
	}

	// EPUB missing OPF
	missingOPF := filepath.Join(dir, "missing_opf.epub")
	writeZipFixture(t, missingOPF, map[string][]byte{"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`)})
	if _, err := Inspect(missingOPF); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for missing OPF, got %v", err)
	}

	// EPUB invalid OPF XML
	badOPF := filepath.Join(dir, "bad_opf.epub")
	writeZipFixture(t, badOPF, map[string][]byte{
		"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`),
		"content.opf":            []byte(`<package><broken`),
	})
	if _, err := Inspect(badOPF); !errors.Is(err, ErrInvalidBook) {
		t.Errorf("expected ErrInvalidBook for bad OPF XML, got %v", err)
	}

	// EPUB with meta cover by href, NCX by media-type (no spine toc attr), nav without type="toc", and missing chapter file
	metaHrefEPUB := filepath.Join(dir, "meta_href.epub")
	writeZipFixture(t, metaHrefEPUB, map[string][]byte{
		"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`),
		"content.opf": []byte(`<package><metadata><meta name="cover" content="c.jpeg"/></metadata>
			<manifest>
				<item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>
				<item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/>
				<item id="img" href="c.jpeg" media-type="application/octet-stream"/>
				<item id="ch1" href="ch1.xhtml" media-type="application/xhtml+xml"/>
				<item id="ch2" href="missing_ch.xhtml" media-type="application/xhtml+xml"/>
			</manifest>
			<spine><itemref idref="ch1"/><itemref idref="ch2"/></spine></package>`),
		"nav.xhtml": []byte(`<html><body><nav><ol><li><a href="ch1.xhtml">Nav Ch1</a></li></ol></nav></body></html>`),
		"toc.ncx":   []byte(`<ncx><navMap><navPoint><navLabel><text>NCX Ch2</text></navLabel><content src="missing_ch.xhtml"/></navPoint></navMap></ncx>`),
		"c.jpeg":    []byte{0xFF, 0xD8, 0xFF},
		"ch1.xhtml": []byte(`<body><a href="vbscript:evil()">x</a><img src="data:image/png;base64,AA=="/></body>`),
	})
	m, err := Inspect(metaHrefEPUB)
	if err != nil {
		t.Fatalf("Inspect meta_href: %v", err)
	}
	if m.CoverExt != ".jpg" || len(m.CoverBytes) != 3 {
		t.Fatalf("expected cover via href match with .jpg ext, got ext=%q len=%d", m.CoverExt, len(m.CoverBytes))
	}
	if len(m.Chapters) != 2 || m.Chapters[0].Title != "Nav Ch1" || m.Chapters[1].Title != "NCX Ch2" {
		t.Fatalf("unexpected chapters: %+v", m.Chapters)
	}
	_, html1, err := ReadChapterHTML(metaHrefEPUB, 0, "/res/")
	if err != nil || strings.Contains(html1, "vbscript:") || !strings.Contains(html1, "data:image/png") {
		t.Fatalf("unexpected ch1 html: %q err=%v", html1, err)
	}
	if _, _, err := ReadChapterHTML(metaHrefEPUB, 1, "/res/"); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("expected ErrResourceNotFound for missing chapter file, got %v", err)
	}

	// CBZ with directory entry and .jpeg cover + uppercase natural sort
	cbzDir := filepath.Join(dir, "with_dir.cbz")
	f, err := os.Create(cbzDir)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	_, _ = zw.Create("pages/")
	w1, _ := zw.Create("pages/Page10.JPEG")
	_, _ = w1.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0})
	w2, _ := zw.Create("pages/page2.jpeg")
	_, _ = w2.Write([]byte{0xFF, 0xD8, 0xFF, 0xE1})
	_ = zw.Close()
	_ = f.Close()

	cm, err := Inspect(cbzDir)
	if err != nil || cm.PageCount != 2 || cm.CoverExt != ".jpg" {
		t.Fatalf("unexpected cbz with_dir: %+v err=%v", cm, err)
	}

	// Exercise all contentTypeForExt, extForImageMediaType, cleanTitleFromFilename, naturalLess branches
	exts := []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".svg", ".css", ".xhtml", ".html", ".xml", ".woff", ".woff2", ".ttf", ".otf", ".pdf", ".epub", ".cbz", ".bin"}
	for _, e := range exts {
		if contentTypeForExt(e) == "" {
			t.Errorf("empty content type for %s", e)
		}
	}
	mts := []string{"image/jpeg", "image/png", "image/webp", "image/gif", "image/avif", "application/pdf"}
	for _, mt := range mts {
		_ = extForImageMediaType(mt)
	}
	if cleanTitleFromFilename("/tmp/.epub") != "Untitled" {
		t.Errorf("expected Untitled, got %q", cleanTitleFromFilename("/tmp/.epub"))
	}
	if !naturalLess("A", "b") || !naturalLess("a", "ab") || naturalLess("a", "a") {
		t.Error("unexpected naturalLess edge case")
	}
}

func TestSanitizeEPUBHTML_XSSBypassesAndAllowlist(t *testing.T) {
	prefix := "/Books/b1/Resource/"
	cases := []struct {
		name      string
		input     string
		mustHave  []string
		forbidden []string
	}{
		{
			name:      "no space before onerror",
			input:     `<img src="x.png"onerror="alert(1)">`,
			mustHave:  []string{`<img src="/Books/b1/Resource/ch/x.png">`},
			forbidden: []string{"onerror", "alert"},
		},
		{
			name:      "slash separator onerror",
			input:     `<img/onerror=alert(1)>`,
			mustHave:  []string{`<img>`},
			forbidden: []string{"onerror", "alert"},
		},
		{
			name:      "svg slash onload",
			input:     `<svg/onload=alert(1)><p>after</p>`,
			forbidden: []string{"svg", "onload", "alert"},
		},
		{
			name:      "unquoted javascript href",
			input:     `<a href=javascript:alert(1)>click</a>`,
			mustHave:  []string{`<a>click</a>`},
			forbidden: []string{"javascript", "alert"},
		},
		{
			name:      "gt inside quoted title with onclick",
			input:     `<p title=">" onclick="alert(1)" style="color:red">hello</p>`,
			mustHave:  []string{`<p title="&gt;">hello</p>`},
			forbidden: []string{"onclick", "alert", "style"},
		},
		{
			name:      "svg data uri blocked",
			input:     `<img src="data:image/svg+xml;base64,PHN2Zz4=" alt="bad">`,
			mustHave:  []string{`<img alt="bad">`},
			forbidden: []string{"data:image/svg", "src="},
		},
		{
			name:      "html data uri blocked",
			input:     `<img src="data:text/html,<script>alert(1)</script>">`,
			mustHave:  []string{`<img>`},
			forbidden: []string{"data:text/html", "script", "alert"},
		},
		{
			name:      "safe raster data uri preserved",
			input:     `<img src="data:image/webp;base64,AA==" width="10" height="20" alt="ok">`,
			mustHave:  []string{`src="data:image/webp;base64,AA=="`, `width="10"`, `height="20"`, `alt="ok"`},
			forbidden: []string{},
		},
		{
			name:      "nested scr<script>ipt",
			input:     `<scr<script>ipt>alert(1)</script>`,
			forbidden: []string{"<script", "</script"},
		},
		{
			name:      "nested dangerous containers",
			input:     `<script>var x="<script>inner</script>";</script><style>body{}</style><math><mtext>m</mtext></math><template><p>t</p></template><textarea>ta</textarea><title>tt</title><head><meta/></head><noscript>ns</noscript><applet>ap</applet><p>safe</p>`,
			mustHave:  []string{`<p>safe</p>`},
			forbidden: []string{"script", "style", "math", "template", "textarea", "title", "head", "noscript", "applet", "inner"},
		},
		{
			name:      "comments doctype pi cdata and stray lt",
			input:     `<!DOCTYPE html><?xml version="1.0"?><!-- secret --><![CDATA[cdata]]><p>a < b > c</p>`,
			mustHave:  []string{`<p>a &lt; b &gt; c</p>`},
			forbidden: []string{"DOCTYPE", "xml", "secret", "cdata"},
		},
		{
			name:      "unclosed comment and cdata",
			input:     `<p>ok</p><!-- unclosed`,
			mustHave:  []string{`<p>ok</p>`},
			forbidden: []string{"unclosed"},
		},
		{
			name:      "unclosed cdata",
			input:     `<p>ok</p><![CDATA[unclosed`,
			mustHave:  []string{`<p>ok</p>`},
			forbidden: []string{"unclosed"},
		},
		{
			name:      "backtick attrs table colspan rowspan and allowed links",
			input:     `<table id="t1" id="dup"><tr class='r1'><td colspan="2" rowspan=` + "`3`" + ` data-x="drop"><a href="#sec1">anchor</a><a href="mailto:a@b.c">mail</a><a href="/Books/b1/Resource/a.png">res</a><a href="//evil.com">proto</a><a href="">empty</a><a href="chapter2.xhtml">rel</a></td></tr></table>`,
			mustHave:  []string{`<table id="t1">`, `<tr class="r1">`, `<td colspan="2" rowspan="3">`, `href="#sec1"`, `href="mailto:a@b.c"`, `href="/Books/b1/Resource/a.png"`},
			forbidden: []string{"data-x", "evil.com", "chapter2.xhtml", "dup"},
		},
		{
			name:      "img external, rewritten, protocol-relative, void closing tag, and unknown tag",
			input:     `<font><img src="https://example.com/a.png"/><img src="/Books/b1/Resource/b.png"/><img src="//evil.com/c.png"/><img src=""/><img src="../../../etc/passwd"/></img></br><br/></font>`,
			mustHave:  []string{`src="https://example.com/a.png"`, `src="/Books/b1/Resource/b.png"`, `<br>`},
			forbidden: []string{"<font", "</font", "evil.com", "etc/passwd", "</img>", "</br>"},
		},
		{
			name:      "boolean and malformed attrs",
			input:     `<p id = "x" dir = 'ltr' lang = en = stray-eq></p>`,
			mustHave:  []string{`id="x"`, `dir="ltr"`, `lang="en"`},
			forbidden: []string{"stray-eq"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeAndRewriteEPUBHTML(tc.input, "ch", prefix)
			for _, want := range tc.mustHave {
				if !strings.Contains(got, want) {
					t.Errorf("got %q, missing expected %q", got, want)
				}
			}
			lower := strings.ToLower(got)
			for _, bad := range tc.forbidden {
				if strings.Contains(lower, strings.ToLower(bad)) {
					t.Errorf("got %q, unexpectedly contains %q", got, bad)
				}
			}
		})
	}

	// Empty prefix drops relative img src
	if got := sanitizeAndRewriteEPUBHTML(`<img src="local.png">`, "ch", ""); got != "<img>" {
		t.Errorf("expected relative img src dropped when prefix is empty, got %q", got)
	}
}

func TestInspectWithoutCoverAndCoverAllowlist(t *testing.T) {
	dir := t.TempDir()
	coverPNG := makeTinyPNG(t, 1, 2, 3)

	// Valid EPUB with PNG cover -> InspectWithoutCover skips cover
	epubPNG := filepath.Join(dir, "with_png.epub")
	writeZipFixture(t, epubPNG, map[string][]byte{
		"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`),
		"content.opf": []byte(`<package><metadata><meta name="cover" content="c"/></metadata><manifest>
			<item id="c" href="cover.png" media-type="image/png"/>
			<item id="ch1" href="ch1.xhtml" media-type="application/xhtml+xml"/>
		</manifest><spine><itemref idref="ch1"/></spine></package>`),
		"cover.png": coverPNG,
		"ch1.xhtml": []byte(`<body>hi</body>`),
	})
	mNoCover, err := InspectWithoutCover(epubPNG)
	if err != nil {
		t.Fatalf("InspectWithoutCover epub: %v", err)
	}
	if len(mNoCover.CoverBytes) != 0 || mNoCover.CoverExt != "" {
		t.Fatalf("expected no cover bytes from InspectWithoutCover, got len=%d ext=%q", len(mNoCover.CoverBytes), mNoCover.CoverExt)
	}

	// CBZ InspectWithoutCover skips cover
	cbzPath := filepath.Join(dir, "comic.cbz")
	writeZipFixture(t, cbzPath, map[string][]byte{"p1.png": coverPNG})
	cNoCover, err := InspectWithoutCover(cbzPath)
	if err != nil {
		t.Fatalf("InspectWithoutCover cbz: %v", err)
	}
	if cNoCover.PageCount != 1 || len(cNoCover.CoverBytes) != 0 {
		t.Fatalf("expected cbz page_count=1 and no cover bytes, got %+v", cNoCover)
	}

	// EPUB with SVG cover -> cover MUST be dropped
	epubSVG := filepath.Join(dir, "svg_cover.epub")
	writeZipFixture(t, epubSVG, map[string][]byte{
		"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`),
		"content.opf": []byte(`<package><metadata><meta name="cover" content="c"/></metadata><manifest>
			<item id="c" href="cover.svg" media-type="image/svg+xml"/>
		</manifest><spine></spine></package>`),
		"cover.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
	})
	mSVG, err := Inspect(epubSVG)
	if err != nil {
		t.Fatalf("Inspect svg_cover: %v", err)
	}
	if len(mSVG.CoverBytes) != 0 || mSVG.CoverExt != "" {
		t.Fatalf("expected SVG cover to be dropped, got len=%d ext=%q", len(mSVG.CoverBytes), mSVG.CoverExt)
	}

	// Resource & cover allowlist helpers
	if !IsAllowedCoverExt(".jpg") || !IsAllowedCoverExt(".avif") || IsAllowedCoverExt(".svg") || IsAllowedCoverExt(".html") {
		t.Error("unexpected IsAllowedCoverExt result")
	}
	if !IsAllowedResourceExt(".png") || !IsAllowedResourceExt(".woff2") || !IsAllowedResourceExt(".css") ||
		IsAllowedResourceExt(".svg") || IsAllowedResourceExt(".html") || IsAllowedResourceExt(".xhtml") || IsAllowedResourceExt(".js") {
		t.Error("unexpected IsAllowedResourceExt result")
	}
	if !IsAllowedResourceContentType("image/png") || !IsAllowedResourceContentType("text/css; charset=utf-8") || !IsAllowedResourceContentType("font/woff2") ||
		IsAllowedResourceContentType("image/svg+xml") || IsAllowedResourceContentType("application/xhtml+xml; charset=utf-8") || IsAllowedResourceContentType("application/javascript") {
		t.Error("unexpected IsAllowedResourceContentType result")
	}
	if contentTypeForExt(".js") != "application/javascript; charset=utf-8" {
		t.Errorf("unexpected contentTypeForExt(.js): %q", contentTypeForExt(".js"))
	}
}

func TestMaxZipEntriesCap(t *testing.T) {
	// Test listCBZImageEntries directly with MaxZipEntries+1 dummy entries
	many := make([]*zip.File, MaxZipEntries+1)
	if _, err := listCBZImageEntries(many); !errors.Is(err, ErrInvalidBook) {
		t.Fatalf("expected ErrInvalidBook for >MaxZipEntries CBZ entries, got %v", err)
	}

	// Build a zip with MaxZipEntries+1 empty entries to test EPUB openAndParseEPUB, ReadResource, and CBZ Inspect/ReadPage
	dir := t.TempDir()
	bombEPUB := filepath.Join(dir, "bomb.epub")
	f, err := os.Create(bombEPUB)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for i := 0; i <= MaxZipEntries; i++ {
		if _, err := zw.Create("f" + string(rune('a'+(i%26))) + "/" + string(rune('0'+(i%10))) + "/" + filepath.Base(dir) + "/" + strings.Repeat("x", 1) + "_" + string(rune(33+(i%90))) + "_" + strings.TrimSpace(filepath.Ext("a.txt"))); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if _, err := Inspect(bombEPUB); !errors.Is(err, ErrInvalidBook) {
		t.Fatalf("expected ErrInvalidBook for EPUB with >MaxZipEntries, got %v", err)
	}
	if _, _, err := ReadResource(bombEPUB, "a.png"); !errors.Is(err, ErrInvalidBook) {
		t.Fatalf("expected ErrInvalidBook for ReadResource with >MaxZipEntries, got %v", err)
	}

	bombCBZ := filepath.Join(dir, "bomb.cbz")
	if err := os.Link(bombEPUB, bombCBZ); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(bombCBZ); !errors.Is(err, ErrInvalidBook) {
		t.Fatalf("expected ErrInvalidBook for CBZ Inspect with >MaxZipEntries, got %v", err)
	}
	if _, _, err := ReadPage(bombCBZ, 0); !errors.Is(err, ErrInvalidBook) {
		t.Fatalf("expected ErrInvalidBook for CBZ ReadPage with >MaxZipEntries, got %v", err)
	}
}

func TestInspectPDF_MetadataExtractionAndFallbacks(t *testing.T) {
	dir := t.TempDir()

	// 1. Info dictionary literal strings with escaped parens and /Info object reference
	//    (also includes an outline /Title that must not override the Info dict /Title).
	pdfInfo := filepath.Join(dir, "ignored_filename.pdf")
	infoContent := "%PDF-1.5\n" +
		"1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n" +
		"2 0 obj << /Type /Pages /Count 12 >> endobj\n" +
		"3 0 obj << /Title (Chapter 1 Outline) >> endobj\n" +
		"4 0 obj << /Title (The Art of \\(Go\\) Programming) /Author (Alan Donovan & Brian Kernighan) /Subject (Idiomatic Go systems programming) >> endobj\n" +
		"trailer << /Root 1 0 R /Info 4 0 R >>\n%%EOF\n"
	if err := os.WriteFile(pdfInfo, []byte(infoContent), 0o644); err != nil {
		t.Fatalf("write pdfInfo: %v", err)
	}
	m1, err := Inspect(pdfInfo)
	if err != nil {
		t.Fatalf("Inspect pdfInfo: %v", err)
	}
	if m1.Title != "The Art of (Go) Programming" {
		t.Fatalf("title = %q, want %q", m1.Title, "The Art of (Go) Programming")
	}
	if m1.Author != "Alan Donovan & Brian Kernighan" {
		t.Fatalf("author = %q, want %q", m1.Author, "Alan Donovan & Brian Kernighan")
	}
	if m1.Overview != "Idiomatic Go systems programming" {
		t.Fatalf("overview = %q, want %q", m1.Overview, "Idiomatic Go systems programming")
	}
	if m1.PageCount != 12 {
		t.Fatalf("pageCount = %d, want 12", m1.PageCount)
	}

	// 2. Info dictionary UTF-16BE hex string (/Title <FEFF...>)
	pdfHex := filepath.Join(dir, "hex_fallback.pdf")
	hexContent := "%PDF-1.6\n" +
		"1 0 obj << /Type /Pages /Count 3 >> endobj\n" +
		"2 0 obj << /Title <FEFF00440075006E0065> /Author <FEFF004600720061006E006B> /Subject (Sci-Fi Classic) >> endobj\n" +
		"trailer << /Info 2 0 R >>\n%%EOF\n"
	if err := os.WriteFile(pdfHex, []byte(hexContent), 0o644); err != nil {
		t.Fatalf("write pdfHex: %v", err)
	}
	m2, err := Inspect(pdfHex)
	if err != nil {
		t.Fatalf("Inspect pdfHex: %v", err)
	}
	if m2.Title != "Dune" || m2.Author != "Frank" || m2.Overview != "Sci-Fi Classic" {
		t.Fatalf("unexpected UTF-16BE hex metadata: %+v", m2)
	}

	// 3. XMP <dc:title> and <dc:creator> fallback when Info dict is absent
	pdfXMP := filepath.Join(dir, "xmp_filename.pdf")
	xmpContent := "%PDF-1.7\n" +
		"1 0 obj << /Type /Pages /Count 7 >> endobj\n" +
		"2 0 obj << /Type /Metadata /Subtype /XML >> stream\n" +
		"<x:xmpmeta xmlns:x=\"adobe:ns:meta/\"><rdf:RDF xmlns:rdf=\"http://www.w3.org/1999/02/22-rdf-syntax-ns#\" xmlns:dc=\"http://purl.org/dc/elements/1.1/\">" +
		"<rdf:Description>" +
		"<dc:title><rdf:Alt><rdf:li xml:lang=\"x-default\">Neuromancer &amp; Sprawl</rdf:li></rdf:Alt></dc:title>" +
		"<dc:creator><rdf:Seq><rdf:li>William Gibson</rdf:li></rdf:Seq></dc:creator>" +
		"<dc:description><rdf:Alt><rdf:li>Cyberpunk novel</rdf:li></rdf:Alt></dc:description>" +
		"</rdf:Description></rdf:RDF></x:xmpmeta>\n" +
		"endstream endobj\n%%EOF\n"
	if err := os.WriteFile(pdfXMP, []byte(xmpContent), 0o644); err != nil {
		t.Fatalf("write pdfXMP: %v", err)
	}
	m3, err := Inspect(pdfXMP)
	if err != nil {
		t.Fatalf("Inspect pdfXMP: %v", err)
	}
	if m3.Title != "Neuromancer & Sprawl" || m3.Author != "William Gibson" || m3.Overview != "Cyberpunk novel" {
		t.Fatalf("unexpected XMP fallback metadata: %+v", m3)
	}

	// 4. Filename fallback when neither Info dict nor XMP metadata is present
	pdfPlain := filepath.Join(dir, "Clean_Fallback_Title.pdf")
	plainContent := "%PDF-1.4\n1 0 obj << /Type /Pages /Count 2 >> endobj\n%%EOF\n"
	if err := os.WriteFile(pdfPlain, []byte(plainContent), 0o644); err != nil {
		t.Fatalf("write pdfPlain: %v", err)
	}
	m4, err := Inspect(pdfPlain)
	if err != nil {
		t.Fatalf("Inspect pdfPlain: %v", err)
	}
	if m4.Title != "Clean Fallback Title" || m4.Author != "" || m4.Overview != "" {
		t.Fatalf("unexpected filename fallback metadata: %+v", m4)
	}
}
