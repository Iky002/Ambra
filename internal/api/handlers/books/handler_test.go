package books

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	corebooks "github.com/ambra-media/ambra/internal/core/books"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type ctxUserKey struct{}

func makeTinyPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: r, G: g, B: b, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func writeZip(t *testing.T, dest string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(dest)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

type bookTestEnv struct {
	st          *sqlite.Store
	repo        *sqlite.LibraryRepo
	users       *sqlite.UserRepo
	mux         *http.ServeMux
	handler     *Handler
	lib         *sqlite.LibraryRecord
	adminUser   *sqlite.UserRecord
	normalUser  *sqlite.UserRecord
	blockedUser *sqlite.UserRecord
	kidUser     *sqlite.UserRecord
	epubItem    *sqlite.ItemRecord
	cbzItem     *sqlite.ItemRecord
	pdfItem     *sqlite.ItemRecord
	movieItem   *sqlite.ItemRecord
	missingItem *sqlite.ItemRecord
	coverPNG    []byte
	page1PNG    []byte
	page2PNG    []byte
}

func setupBookTestEnv(t *testing.T) *bookTestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()

	st, err := sqlite.Open(filepath.Join(tmp, "books_handler.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	repo := sqlite.NewLibraryRepo(st)
	users := sqlite.NewUserRepo(st)

	booksDir := filepath.Join(tmp, "books")
	_ = os.MkdirAll(booksDir, 0o755)
	lib, err := repo.CreateLibrary(ctx, "Books", "books", []string{booksDir})
	if err != nil {
		t.Fatalf("create library: %v", err)
	}

	adminUser := &sqlite.UserRecord{
		ID:           guid.New(),
		Name:         "admin",
		PasswordHash: "hash",
		IsAdmin:      true,
		Policy:       dto.UserPolicy{IsAdministrator: true, EnableAllFolders: true},
	}
	if err := users.CreateUser(ctx, adminUser); err != nil {
		t.Fatal(err)
	}
	normalUser := &sqlite.UserRecord{
		ID:           guid.New(),
		Name:         "reader",
		PasswordHash: "hash",
		Policy:       dto.UserPolicy{EnableAllFolders: true},
	}
	if err := users.CreateUser(ctx, normalUser); err != nil {
		t.Fatal(err)
	}
	blockedUser := &sqlite.UserRecord{
		ID:           guid.New(),
		Name:         "blocked",
		PasswordHash: "hash",
		Policy:       dto.UserPolicy{EnableAllFolders: false, EnabledFolders: []string{"other-lib-id"}},
	}
	if err := users.CreateUser(ctx, blockedUser); err != nil {
		t.Fatal(err)
	}

	maxPG := 7
	kidUser := &sqlite.UserRecord{
		ID:           guid.New(),
		Name:         "kid",
		PasswordHash: "hash",
		Policy:       dto.UserPolicy{EnableAllFolders: true, MaxParentalRating: &maxPG},
	}
	if err := users.CreateUser(ctx, kidUser); err != nil {
		t.Fatal(err)
	}

	coverPNG := makeTinyPNG(t, 200, 100, 50)
	page1PNG := makeTinyPNG(t, 10, 20, 30)
	page2PNG := makeTinyPNG(t, 40, 50, 60)

	epubPath := filepath.Join(booksDir, "dune.epub")
	writeZip(t, epubPath, map[string][]byte{
		"META-INF/container.xml": []byte(`<container><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`),
		"OEBPS/content.opf": []byte(`<package><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
			<dc:title>Dune</dc:title><dc:creator>Frank Herbert</dc:creator><dc:description>Arrakis.</dc:description>
		</metadata><manifest>
			<item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>
			<item id="img1" href="images/map.png" media-type="image/png"/>
			<item id="ch1" href="text/ch1.xhtml" media-type="application/xhtml+xml"/>
		</manifest><spine><itemref idref="ch1"/></spine></package>`),
		"OEBPS/nav.xhtml":      []byte(`<html><body><nav epub:type="toc"><ol><li><a href="text/ch1.xhtml">Chapter One</a></li></ol></nav></body></html>`),
		"OEBPS/images/map.png": coverPNG,
		"OEBPS/styles/book.css": []byte(`body { font-family: serif; }`),
		"OEBPS/evil.svg":       []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"OEBPS/evil.js":        []byte(`alert(1);`),
		"OEBPS/text/ch1.xhtml": []byte(`<html><body><script>evil()</script><p onclick="x()">Hello Arrakis</p><img src="../images/map.png"/></body></html>`),
	})

	cbzPath := filepath.Join(booksDir, "comic.cbz")
	writeZip(t, cbzPath, map[string][]byte{
		"page1.png": page1PNG,
		"page2.png": page2PNG,
	})

	pdfPath := filepath.Join(booksDir, "manual.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4\n1 0 obj << /Type /Pages /Count 4 >> endobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	upsert := func(typ, mediaType, name, container, path, rating string) *sqlite.ItemRecord {
		rec := &sqlite.ItemRecord{
			ID:             guid.New(),
			LibraryID:      lib.ID,
			ParentID:       lib.ID,
			Type:           typ,
			MediaType:      mediaType,
			Name:           name,
			SortName:       strings.ToLower(name),
			Container:      container,
			Path:           path,
			OfficialRating: rating,
			Etag:           guid.New()[:8],
		}
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatalf("upsert %s: %v", name, err)
		}
		return rec
	}

	epubItem := upsert("Book", "Book", "Dune", "epub", epubPath, "R")
	cbzItem := upsert("Book", "Book", "Comic", "cbz", cbzPath, "G")
	pdfItem := upsert("Book", "Book", "Manual", "pdf", pdfPath, "")
	movieItem := upsert("Movie", "Video", "Some Movie", "mkv", pdfPath, "")
	missingItem := upsert("Book", "Book", "Missing", "epub", filepath.Join(booksDir, "gone.epub"), "")

	h := New(repo, users, st)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{
		UserIDFromCtx: func(ctx context.Context) string {
			if v, ok := ctx.Value(ctxUserKey{}).(string); ok {
				return v
			}
			return ""
		},
	})

	return &bookTestEnv{
		st:          st,
		repo:        repo,
		users:       users,
		mux:         mux,
		handler:     h,
		lib:         lib,
		adminUser:   adminUser,
		normalUser:  normalUser,
		blockedUser: blockedUser,
		kidUser:     kidUser,
		epubItem:    epubItem,
		cbzItem:     cbzItem,
		pdfItem:     pdfItem,
		movieItem:   movieItem,
		missingItem: missingItem,
		coverPNG:    coverPNG,
		page1PNG:    page1PNG,
		page2PNG:    page2PNG,
	}
}

func (e *bookTestEnv) doReq(method, target, userID string, body string) *httptest.ResponseRecorder {
	var bodyReader *strings.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	} else {
		bodyReader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, bodyReader)
	if userID != "" {
		req = req.WithContext(context.WithValue(req.Context(), ctxUserKey{}, userID))
	}
	rr := httptest.NewRecorder()
	e.mux.ServeHTTP(rr, req)
	return rr
}

func TestBookManifestPageResourceFileAndProgress(t *testing.T) {
	env := setupBookTestEnv(t)

	// 1. EPUB Manifest (no progress yet)
	rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", env.normalUser.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("EPUB manifest status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var manifest ManifestResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if manifest.Format != "epub" || manifest.Title != "Dune" || manifest.Author != "Frank Herbert" || len(manifest.Chapters) != 1 || manifest.Chapters[0].Title != "Chapter One" {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	if manifest.Progress != nil {
		t.Fatalf("expected nil progress initially, got %+v", manifest.Progress)
	}

	// 2. EPUB Page 0 (sanitized HTML with rewritten resource URL)
	rr = env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Page/0", env.normalUser.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("EPUB page 0 status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var pageResp PageHTMLResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &pageResp); err != nil {
		t.Fatal(err)
	}
	if pageResp.Index != 0 || pageResp.Title != "Chapter One" {
		t.Fatalf("unexpected pageResp: %+v", pageResp)
	}
	if strings.Contains(pageResp.HTML, "<script") || strings.Contains(pageResp.HTML, "onclick") {
		t.Fatalf("XSS not stripped: %s", pageResp.HTML)
	}
	wantSrc := `/Books/` + env.epubItem.ID + `/Resource/OEBPS/images/map.png`
	if !strings.Contains(pageResp.HTML, wantSrc) {
		t.Fatalf("expected rewritten resource URL %q in %s", wantSrc, pageResp.HTML)
	}

	// Out of range & invalid index
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Page/99", env.normalUser.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for out-of-range epub chapter, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Page/abc", env.normalUser.ID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-numeric page index, got %d", rr.Code)
	}

	// 3. EPUB Resource streaming + MIME allowlist + traversal rejection
	rr = env.doReq(http.MethodGet, wantSrc, env.normalUser.ID, "")
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rr.Body.Bytes(), env.coverPNG) {
		t.Fatalf("resource response: code=%d ct=%q len=%d", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Len())
	}
	if rr.Header().Get("Cache-Control") != "private, max-age=3600" {
		t.Fatalf("unexpected Cache-Control: %q", rr.Header().Get("Cache-Control"))
	}
	if rr.Header().Get("X-Content-Type-Options") != "nosniff" || rr.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("missing resource security headers: nosniff=%q csp=%q", rr.Header().Get("X-Content-Type-Options"), rr.Header().Get("Content-Security-Policy"))
	}
	// CSS resource is allowed
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Resource/OEBPS/styles/book.css", env.normalUser.ID, ""); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for CSS resource, got %d", rr.Code)
	}
	// Active content resources (.xhtml, .opf, .svg, .js) MUST be rejected with 403
	for _, blockedRes := range []string{
		"OEBPS/text/ch1.xhtml",
		"OEBPS/content.opf",
		"OEBPS/evil.svg",
		"OEBPS/evil.js",
	} {
		if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Resource/"+blockedRes, env.normalUser.ID, ""); rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for active resource %q, got %d", blockedRes, rr.Code)
		}
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Resource/OEBPS/%2e%2e/secret", env.normalUser.ID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal resource, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Resource/OEBPS/missing.png", env.normalUser.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing resource, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.cbzItem.ID+"/Resource/page1.png", env.normalUser.ID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for resource on CBZ, got %d", rr.Code)
	}

	// 4. CBZ Page streaming
	rr = env.doReq(http.MethodGet, "/Books/"+env.cbzItem.ID+"/Page/1", env.normalUser.ID, "")
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rr.Body.Bytes(), env.page2PNG) {
		t.Fatalf("CBZ page 1: code=%d ct=%q len=%d", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Len())
	}
	if rr.Header().Get("X-Content-Type-Options") != "nosniff" || rr.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("missing CBZ page security headers: nosniff=%q csp=%q", rr.Header().Get("X-Content-Type-Options"), rr.Header().Get("Content-Security-Policy"))
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.cbzItem.ID+"/Page/5", env.normalUser.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for out-of-range CBZ page, got %d", rr.Code)
	}

	// 5. PDF Page rejected (400), inline PDF File streamed (200) even without EnableContentDownloading
	if rr := env.doReq(http.MethodGet, "/Books/"+env.pdfItem.ID+"/Page/0", env.normalUser.ID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for PDF /Page/0, got %d", rr.Code)
	}
	rr = env.doReq(http.MethodGet, "/Books/"+env.pdfItem.ID+"/File", env.normalUser.ID, "")
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "application/pdf" || !strings.Contains(rr.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("PDF file: code=%d ct=%q disp=%q", rr.Code, rr.Header().Get("Content-Type"), rr.Header().Get("Content-Disposition"))
	}
	if rr.Header().Get("X-Content-Type-Options") != "nosniff" || rr.Header().Get("Content-Security-Policy") != "default-src 'none'; frame-ancestors 'self'" {
		t.Fatalf("unexpected PDF security headers: nosniff=%q csp=%q", rr.Header().Get("X-Content-Type-Options"), rr.Header().Get("Content-Security-Policy"))
	}
	if !strings.HasPrefix(rr.Body.String(), "%PDF-1.4") {
		t.Fatalf("unexpected PDF file body: %q", rr.Body.String())
	}

	// Non-admin without EnableContentDownloading rejected for EPUB/CBZ/download=1
	if rr := env.doReq(http.MethodGet, "/Books/"+env.pdfItem.ID+"/File?download=1", env.normalUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for PDF ?download=1 without EnableContentDownloading, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/File", env.normalUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for EPUB /File without EnableContentDownloading, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.cbzItem.ID+"/File", env.normalUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for CBZ /File without EnableContentDownloading, got %d", rr.Code)
	}

	// Admin allowed to download EPUB, CBZ, and PDF?download=1 with sandbox CSP
	rr = env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/File", env.adminUser.ID, "")
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "application/epub+zip" || rr.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("EPUB file: code=%d ct=%q csp=%q", rr.Code, rr.Header().Get("Content-Type"), rr.Header().Get("Content-Security-Policy"))
	}
	rr = env.doReq(http.MethodGet, "/Books/"+env.cbzItem.ID+"/File", env.adminUser.ID, "")
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "application/vnd.comicbook+zip" {
		t.Fatalf("CBZ file: code=%d ct=%q", rr.Code, rr.Header().Get("Content-Type"))
	}
	rr = env.doReq(http.MethodGet, "/Books/"+env.pdfItem.ID+"/File?download=1", env.adminUser.ID, "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Header().Get("Content-Disposition"), "attachment") || rr.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("PDF ?download=1: code=%d disp=%q csp=%q", rr.Code, rr.Header().Get("Content-Disposition"), rr.Header().Get("Content-Security-Policy"))
	}

	// 6. Progress POST -> persisted in Manifest & user_item_data
	rr = env.doReq(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", env.normalUser.ID, `{"location":"ch1:42","page_index":0,"percent":0.35}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST progress status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var progWrap struct {
		Progress BookProgress `json:"progress"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &progWrap); err != nil {
		t.Fatal(err)
	}
	if progWrap.Progress.Location != "ch1:42" || progWrap.Progress.Percent != 0.35 || progWrap.Progress.UpdatedAt <= 0 {
		t.Fatalf("unexpected progress response: %+v", progWrap.Progress)
	}

	// Verify Manifest returns saved progress
	rr = env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", env.normalUser.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatal(rr.Code)
	}
	manifest = ManifestResponse{}
	_ = json.Unmarshal(rr.Body.Bytes(), &manifest)
	if manifest.Progress == nil || manifest.Progress.Location != "ch1:42" || manifest.Progress.Percent != 0.35 {
		t.Fatalf("expected persisted progress in manifest, got %+v", manifest.Progress)
	}

	// Verify user_item_data has non-zero playback_position_ticks and Played=false
	ud, err := env.users.GetUserItemData(context.Background(), env.normalUser.ID, env.epubItem.ID)
	if err != nil || ud == nil || ud.PlaybackPositionTicks <= 0 || ud.Played {
		t.Fatalf("expected in-progress user_item_data, got %+v err=%v", ud, err)
	}

	// Mark completed when percent >= 0.98
	rr = env.doReq(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", env.normalUser.ID, `{"location":"end","page_index":0,"percent":0.99}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST completed progress status = %d", rr.Code)
	}
	ud, err = env.users.GetUserItemData(context.Background(), env.normalUser.ID, env.epubItem.ID)
	if err != nil || ud == nil || !ud.Played {
		t.Fatalf("expected Played=true when percent >= 0.98, got %+v err=%v", ud, err)
	}

	// Invalid progress payloads
	if rr := env.doReq(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", env.normalUser.ID, `{bad`); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", env.normalUser.ID, `{"page_index":-1,"percent":0.5}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative page_index, got %d", rr.Code)
	}
}

func TestBookAccessControlAndErrors(t *testing.T) {
	env := setupBookTestEnv(t)

	// Unauthenticated
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", rr.Code)
	}

	// Blocked library access
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", env.blockedUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for user without library access, got %d", rr.Code)
	}

	// Parental rating blocked (R-rated book for PG kid user)
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", env.kidUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for kid accessing R-rated book, got %d", rr.Code)
	}
	// Kid allowed to access G-rated CBZ
	if rr := env.doReq(http.MethodGet, "/Books/"+env.cbzItem.ID+"/Manifest", env.kidUser.ID, ""); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for kid accessing G-rated book, got %d", rr.Code)
	}

	// Admin allowed via middleware.AuthContext
	req := httptest.NewRequest(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{
		User: env.adminUser,
	}))
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin auth context, got %d", rr.Code)
	}

	// Non-Book item rejected
	if rr := env.doReq(http.MethodGet, "/Books/"+env.movieItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-Book item, got %d", rr.Code)
	}

	// Non-existent item -> 404
	if rr := env.doReq(http.MethodGet, "/Books/"+guid.New()+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown item, got %d", rr.Code)
	}

	// Book missing on disk -> 404
	if rr := env.doReq(http.MethodGet, "/Books/"+env.missingItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing file on disk, got %d", rr.Code)
	}
}

func TestBookHandlerEdgeCasesAndCoverage(t *testing.T) {
	env := setupBookTestEnv(t)
	ctx := context.Background()

	// 1. Nil repo -> 503
	nilRepoHandler := New(nil, nil, nil)
	nilMux := http.NewServeMux()
	nilRepoHandler.RegisterRoutes(nilMux, AuthFuncs{})
	rr := httptest.NewRecorder()
	nilMux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/Books/abc/Manifest", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for nil repo, got %d", rr.Code)
	}

	// 2. AuthContext with non-admin user (and API key admin)
	req := httptest.NewRequest(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{
		User: env.normalUser,
	}))
	rr = httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for AuthContext normalUser, got %d", rr.Code)
	}

	reqAPI := httptest.NewRequest(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", nil)
	reqAPI = reqAPI.WithContext(middleware.WithAuthContext(reqAPI.Context(), &middleware.AuthContext{
		IsAPIKey: true,
	}))
	rr = httptest.NewRecorder()
	env.mux.ServeHTTP(rr, reqAPI)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for API key AuthContext, got %d", rr.Code)
	}

	// Unknown user ID via UserIDFromCtx -> 403
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", guid.New(), ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unknown user ID, got %d", rr.Code)
	}

	// 3. Empty path & directory path on disk -> 404
	emptyPathItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: env.lib.ID, ParentID: env.lib.ID,
		Type: "Book", MediaType: "Book", Name: "EmptyPath", SortName: "emptypath",
		Container: "epub", Path: "", Etag: "e1",
	}
	_ = env.repo.UpsertItem(ctx, emptyPathItem)
	if rr := env.doReq(http.MethodGet, "/Books/"+emptyPathItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for empty path, got %d", rr.Code)
	}

	dirItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: env.lib.ID, ParentID: env.lib.ID,
		Type: "Book", MediaType: "Book", Name: "DirBook", SortName: "dirbook",
		Container: "epub", Path: t.TempDir(), Etag: "e2",
	}
	_ = env.repo.UpsertItem(ctx, dirItem)
	if rr := env.doReq(http.MethodGet, "/Books/"+dirItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for directory path, got %d", rr.Code)
	}

	// 4. Corrupted EPUB & unsupported format (inside library root)
	booksDir := filepath.Dir(env.epubItem.Path)
	badPath := filepath.Join(booksDir, "corrupt.epub")
	_ = os.WriteFile(badPath, []byte("not-a-zip"), 0o644)
	badItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: env.lib.ID, ParentID: env.lib.ID,
		Type: "Book", MediaType: "Book", Name: "", SortName: "corrupt",
		Container: "epub", Path: badPath, Etag: "e3",
		Extra: sqlite.ItemExtra{Artists: []string{"Fallback Author"}},
	}
	_ = env.repo.UpsertItem(ctx, badItem)
	if rr := env.doReq(http.MethodGet, "/Books/"+badItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for corrupt epub manifest, got %d", rr.Code)
	}

	txtPath := filepath.Join(booksDir, "note.txt")
	_ = os.WriteFile(txtPath, []byte("hello"), 0o644)
	txtItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: env.lib.ID, ParentID: env.lib.ID,
		Type: "Book", MediaType: "Book", Name: "Note", SortName: "note",
		Container: "txt", Path: txtPath, Etag: "e4",
	}
	_ = env.repo.UpsertItem(ctx, txtItem)
	if rr := env.doReq(http.MethodGet, "/Books/"+txtItem.ID+"/Page/0", env.adminUser.ID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported book format page, got %d", rr.Code)
	}

	// 5. Progress clamping (<0, >1, tiny positive) and corrupt stored progress JSON
	if rr := env.doReq(http.MethodPost, "/Books/"+env.cbzItem.ID+"/Progress", env.normalUser.ID, `{"location":"0","page_index":0,"percent":-0.5}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for clamped negative percent, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodPost, "/Books/"+env.cbzItem.ID+"/Progress", env.normalUser.ID, `{"location":"0","page_index":0,"percent":0.00001}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for tiny positive percent, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodPost, "/Books/"+env.cbzItem.ID+"/Progress", env.normalUser.ID, `{"location":"end","page_index":1,"percent":1.5}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for clamped >1 percent, got %d", rr.Code)
	}

	// Corrupt JSON in server_config -> loadProgress returns nil gracefully
	_, _ = env.st.Writer.ExecContext(ctx,
		`INSERT OR REPLACE INTO server_config(key, value_json, updated_at) VALUES(?, ?, 1)`,
		progressConfigKey(env.normalUser.ID, env.pdfItem.ID), "{not-json",
	)
	if p := env.handler.loadProgress(ctx, env.normalUser.ID, env.pdfItem.ID); p != nil {
		t.Fatalf("expected nil progress for corrupt JSON, got %+v", p)
	}

	// Nil store -> saveProgress returns error -> 500 on POST /Progress
	noStoreHandler := New(env.repo, nil, nil)
	noStoreMux := http.NewServeMux()
	noStoreHandler.RegisterRoutes(noStoreMux, AuthFuncs{
		UserIDFromCtx: func(ctx context.Context) string {
			if v, ok := ctx.Value(ctxUserKey{}).(string); ok {
				return v
			}
			return ""
		},
	})
	reqNoStore := httptest.NewRequest(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", strings.NewReader(`{"location":"1","page_index":0,"percent":0.2}`))
	reqNoStore = reqNoStore.WithContext(context.WithValue(reqNoStore.Context(), ctxUserKey{}, env.normalUser.ID))
	rr = httptest.NewRecorder()
	noStoreMux.ServeHTTP(rr, reqNoStore)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when store is nil, got %d", rr.Code)
	}

	// Progress without userID when users == nil -> 401
	rr = httptest.NewRecorder()
	noStoreMux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", strings.NewReader(`{"percent":0.1}`)))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for progress without userID, got %d", rr.Code)
	}

	// Direct helper coverage
	if contentTypeForBookFormat("unknown") != "application/octet-stream" {
		t.Error("expected octet-stream fallback")
	}
	if sanitizeDispositionFilename("   ") != "book" {
		t.Error("expected book fallback filename")
	}
	if detectBookFormat(&sqlite.ItemRecord{Path: "/tmp/noext", Container: "EPUB"}) != "epub" {
		t.Error("expected Container fallback in detectBookFormat")
	}
	rrErr := httptest.NewRecorder()
	writeBookError(rrErr, os.ErrPermission)
	if rrErr.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 for generic error, got %d", rrErr.Code)
	}
}

func TestBookHandlerAdditionalCoverage(t *testing.T) {
	env := setupBookTestEnv(t)
	ctx := context.Background()

	// Empty rec.Name + rec.Extra.Artists fallback on valid CBZ manifest
	noNameCBZ := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: env.lib.ID, ParentID: env.lib.ID,
		Type: "Book", MediaType: "Book", Name: "", SortName: "noname",
		Container: "cbz", Path: env.cbzItem.Path, Etag: "e5",
		Extra: sqlite.ItemExtra{Artists: []string{"Manga Author"}},
	}
	_ = env.repo.UpsertItem(ctx, noNameCBZ)
	rr := env.doReq(http.MethodGet, "/Books/"+noNameCBZ.ID+"/Manifest", env.adminUser.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	var m ManifestResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &m)
	if m.Title == "" || m.Author != "Manga Author" {
		t.Fatalf("expected fallback title and author, got %+v", m)
	}

	// AuthContext with non-admin user when h.users == nil (uses ac.User.Policy directly)
	noUsersHandler := New(env.repo, nil, env.st)
	noUsersMux := http.NewServeMux()
	noUsersHandler.RegisterRoutes(noUsersMux, AuthFuncs{})
	req := httptest.NewRequest(http.MethodGet, "/Books/"+env.cbzItem.ID+"/Manifest", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{
		User: env.normalUser,
	}))
	rr = httptest.NewRecorder()
	noUsersMux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for AuthContext without UserRepo, got %d", rr.Code)
	}

	// Direct handleManifest with empty Id path param -> 400
	rr = httptest.NewRecorder()
	env.handler.handleManifest(rr, httptest.NewRequest(http.MethodGet, "/Books//Manifest", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty Id, got %d", rr.Code)
	}

	// writeBookError for ErrResourceTooLarge -> 413
	rr = httptest.NewRecorder()
	writeBookError(rr, corebooks.ErrResourceTooLarge)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for ErrResourceTooLarge, got %d", rr.Code)
	}

	// loadProgress when store is nil -> nil
	if p := New(env.repo, nil, nil).loadProgress(ctx, env.normalUser.ID, env.cbzItem.ID); p != nil {
		t.Fatalf("expected nil progress when store is nil")
	}
}

func TestBookSecurityHardeningAndPurgeUser(t *testing.T) {
	env := setupBookTestEnv(t)
	ctx := context.Background()
	booksDir := filepath.Dir(env.epubItem.Path)

	// 1. Symlink escape outside library root -> 403 Forbidden
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.pdf")
	if err := os.WriteFile(outsideSecret, []byte("%PDF-1.4\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(booksDir, "escape.pdf")
	if err := os.Symlink(outsideSecret, symlinkPath); err != nil {
		t.Fatal(err)
	}
	escapeItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: env.lib.ID, ParentID: env.lib.ID,
		Type: "Book", MediaType: "Book", Name: "Escape", SortName: "escape",
		Container: "pdf", Path: symlinkPath, Etag: "esc1",
	}
	if err := env.repo.UpsertItem(ctx, escapeItem); err != nil {
		t.Fatal(err)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+escapeItem.ID+"/File", env.adminUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for symlink escape outside library root, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+escapeItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for symlink escape on Manifest, got %d", rr.Code)
	}

	// 2. Non-admin WITH EnableContentDownloading: true is allowed to download EPUB, CBZ, and PDF?download=1
	dlUser := &sqlite.UserRecord{
		ID:           guid.New(),
		Name:         "downloader",
		PasswordHash: "hash",
		Policy:       dto.UserPolicy{EnableAllFolders: true, EnableContentDownloading: true},
	}
	if err := env.users.CreateUser(ctx, dlUser); err != nil {
		t.Fatal(err)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/File", dlUser.ID, ""); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for EnableContentDownloading user on EPUB /File, got %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.pdfItem.ID+"/File?download=true", dlUser.ID, ""); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for EnableContentDownloading user on PDF ?download=true, got %d", rr.Code)
	}

	// 3. Progress percent 0..100 compatibility normalization + >100 clamping
	rr := env.doReq(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", env.normalUser.ID, `{"location":"ch1:50","page_index":0,"percent":50}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST percent=50 status = %d", rr.Code)
	}
	var progWrap struct {
		Progress BookProgress `json:"progress"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &progWrap); err != nil {
		t.Fatal(err)
	}
	if progWrap.Progress.Percent != 0.5 {
		t.Fatalf("expected percent=50 normalized to 0.5, got %v", progWrap.Progress.Percent)
	}

	rr = env.doReq(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", env.normalUser.ID, `{"location":"ch1:150","page_index":0,"percent":150}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST percent=150 status = %d", rr.Code)
	}
	progWrap = struct {
		Progress BookProgress `json:"progress"`
	}{}
	_ = json.Unmarshal(rr.Body.Bytes(), &progWrap)
	if progWrap.Progress.Percent != 1 {
		t.Fatalf("expected percent=150 clamped to 1, got %v", progWrap.Progress.Percent)
	}

	// 4. PurgeUser deletes only the target user's book_progress rows
	_ = env.doReq(http.MethodPost, "/Books/"+env.cbzItem.ID+"/Progress", env.normalUser.ID, `{"location":"p1","page_index":1,"percent":0.5}`)
	_ = env.doReq(http.MethodPost, "/Books/"+env.epubItem.ID+"/Progress", dlUser.ID, `{"location":"p0","page_index":0,"percent":0.25}`)

	env.handler.PurgeUser(ctx, env.normalUser.ID)
	if p := env.handler.loadProgress(ctx, env.normalUser.ID, env.epubItem.ID); p != nil {
		t.Fatalf("expected normalUser epub progress purged, got %+v", p)
	}
	if p := env.handler.loadProgress(ctx, env.normalUser.ID, env.cbzItem.ID); p != nil {
		t.Fatalf("expected normalUser cbz progress purged, got %+v", p)
	}
	if p := env.handler.loadProgress(ctx, dlUser.ID, env.epubItem.ID); p == nil {
		t.Fatalf("expected dlUser progress preserved after purging normalUser")
	}
	// PurgeUser with nil store / empty userID is a safe no-op
	New(nil, nil, nil).PurgeUser(ctx, env.normalUser.ID)
	env.handler.PurgeUser(ctx, "")

	// 5. Manifest cache hit on repeated requests
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusOK {
		t.Fatalf("first manifest status = %d", rr.Code)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+env.epubItem.ID+"/Manifest", env.adminUser.ID, ""); rr.Code != http.StatusOK {
		t.Fatalf("cached manifest status = %d", rr.Code)
	}
}

func TestBooksFailClosedAndResourceExtPrecheck(t *testing.T) {
	env := setupBookTestEnv(t)
	ctx := context.Background()

	// 1. Missing library must fail closed with 403 even for admin.
	orphanPath := filepath.Join(env.lib.Paths[0], "orphan.pdf")
	if err := os.WriteFile(orphanPath, []byte("%PDF-1.4\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	orphanItem := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: "nonexistent-library-id",
		ParentID:  "nonexistent-library-id",
		Type:      "Book",
		MediaType: "Book",
		Name:      "Orphan Book",
		Path:      orphanPath,
		Container: "pdf",
	}
	if err := env.repo.UpsertItem(ctx, orphanItem); err != nil {
		t.Fatal(err)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+orphanItem.ID+"/File", env.adminUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 fail-closed when book library is missing, got %d (%s)", rr.Code, rr.Body.String())
	}

	// 2. Disallowed extension in handleResource must be rejected with 403 BEFORE opening/decompressing the EPUB zip.
	corruptEpubPath := filepath.Join(env.lib.Paths[0], "corrupt.epub")
	if err := os.WriteFile(corruptEpubPath, []byte("not-a-valid-zip-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptItem := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: env.lib.ID,
		ParentID:  env.lib.ID,
		Type:      "Book",
		MediaType: "Book",
		Name:      "Corrupt EPUB",
		Path:      corruptEpubPath,
		Container: "epub",
	}
	if err := env.repo.UpsertItem(ctx, corruptItem); err != nil {
		t.Fatal(err)
	}
	// Because .js is disallowed, handleResource must return 403 before touching the zip (which would return 400).
	if rr := env.doReq(http.MethodGet, "/Books/"+corruptItem.ID+"/Resource/OEBPS/payload.js", env.normalUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 pre-decompression rejection for .js resource on corrupt epub, got %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestBooksEmptyLibraryIDPathContainment(t *testing.T) {
	env := setupBookTestEnv(t)
	ctx := context.Background()

	// 1. Book with LibraryID == "" pointing OUTSIDE all registered libraries must be rejected with 403 (even for admin).
	outsideDir := t.TempDir()
	outsidePath := filepath.Join(outsideDir, "secret.pdf")
	if err := os.WriteFile(outsidePath, []byte("%PDF-1.4\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideBook := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: "",
		ParentID:  "",
		Type:      "Book",
		MediaType: "Book",
		Name:      "Outside Book",
		Path:      outsidePath,
		Container: "pdf",
	}
	if err := env.repo.UpsertItem(ctx, outsideBook); err != nil {
		t.Fatal(err)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+outsideBook.ID+"/File", env.adminUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for book with empty LibraryID outside all libraries, got %d (%s)", rr.Code, rr.Body.String())
	}

	// 2. Book with LibraryID == "" pointing INSIDE a registered library is allowed.
	insidePath := filepath.Join(env.lib.Paths[0], "unlinked-inside.pdf")
	if err := os.WriteFile(insidePath, []byte("%PDF-1.4\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	insideBook := &sqlite.ItemRecord{
		ID:        guid.New(),
		LibraryID: "",
		ParentID:  "",
		Type:      "Book",
		MediaType: "Book",
		Name:      "Inside Book",
		Path:      insidePath,
		Container: "pdf",
	}
	if err := env.repo.UpsertItem(ctx, insideBook); err != nil {
		t.Fatal(err)
	}
	if rr := env.doReq(http.MethodGet, "/Books/"+insideBook.ID+"/File", env.adminUser.ID, ""); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin on empty-LibraryID book inside registered library, got %d (%s)", rr.Code, rr.Body.String())
	}
	// 3. Non-admin without access to that library must still be denied (403).
	if rr := env.doReq(http.MethodGet, "/Books/"+insideBook.ID+"/File", env.blockedUser.ID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for library-restricted user on empty-LibraryID book inside forbidden library, got %d (%s)", rr.Code, rr.Body.String())
	}
}

