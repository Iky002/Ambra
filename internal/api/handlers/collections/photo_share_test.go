package collections

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func makeSharedTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestPhotoShares_FullLifecycle_Security_AndPublicAccess(t *testing.T) {
	h, mux, _, repo, userRepo, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	alice, _ := authSvc.CreateUser(ctx, "alice", "alice123", false)
	bob, _ := authSvc.CreateUser(ctx, "bob", "bob12345", false)

	photoDir := t.TempDir()
	restrictedDir := t.TempDir()
	photoLib, err := repo.CreateLibrary(ctx, "Alice Photos", "photos", []string{photoDir})
	if err != nil {
		t.Fatal(err)
	}
	restrictedLib, err := repo.CreateLibrary(ctx, "Private Photos", "photos", []string{restrictedDir})
	if err != nil {
		t.Fatal(err)
	}

	// Alice has access only to photoLib; Bob has access to photoLib too
	alice.Policy.EnableAllFolders = false
	alice.Policy.EnabledFolders = []string{photoLib.ID}
	if err := userRepo.UpdateUserPolicy(ctx, alice.ID, alice.Policy); err != nil {
		t.Fatal(err)
	}
	bob.Policy.EnableAllFolders = false
	bob.Policy.EnabledFolders = []string{photoLib.ID}
	if err := userRepo.UpdateUserPolicy(ctx, bob.ID, bob.Policy); err != nil {
		t.Fatal(err)
	}

	adminTok, _ := authSvc.AuthenticateByName(ctx, "admin", "admin123", "", auth.ClientInfo{DeviceID: "d1"})
	aliceTok, _ := authSvc.AuthenticateByName(ctx, "alice", "alice123", "", auth.ClientInfo{DeviceID: "d2"})
	bobTok, _ := authSvc.AuthenticateByName(ctx, "bob", "bob12345", "", auth.ClientInfo{DeviceID: "d3"})

	jpgBytes := makeSharedTestJPEG(t, 64, 48)
	photo1Path := filepath.Join(photoDir, "sunset.jpg")
	photo2Path := filepath.Join(photoDir, "mountain.jpg")
	secretPath := filepath.Join(restrictedDir, "secret.jpg")
	for _, p := range []string{photo1Path, photo2Path, secretPath} {
		if err := os.WriteFile(p, jpgBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	photo1 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: photoLib.ID, ParentID: photoLib.ID,
		Type: "Photo", MediaType: "Photo", Name: "Sunset", Path: photo1Path,
		Extra: sqlite.ItemExtra{
			ProviderIDs: map[string]string{
				"exif_orientation": "6",
				"exif_lat":         "37.774900",
				"exif_lon":         "-122.419400",
			},
		},
	}
	photo2 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: photoLib.ID, ParentID: photoLib.ID,
		Type: "Photo", MediaType: "Photo", Name: "Mountain", Path: photo2Path,
	}
	secretPhoto := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: restrictedLib.ID, ParentID: restrictedLib.ID,
		Type: "Photo", MediaType: "Photo", Name: "Secret", Path: secretPath,
	}
	for _, it := range []*sqlite.ItemRecord{photo1, photo2, secretPhoto} {
		if err := repo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
		if err := repo.UpsertImage(ctx, &sqlite.ImageRecord{
			ItemID: it.ID, ImageType: "Primary", ImageIndex: 0, Path: it.Path, Tag: "t-" + it.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Validation & RBAC on POST /api/photo-shares
	if rec := doAuthJSON(t, mux, "", http.MethodPost, "/api/photo-shares", map[string]any{"ItemIds": []string{photo1.ID}}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated POST, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"Name": "Empty"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when ItemIds and ParentId both empty, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"ItemIds": []string{photo1.ID}, "ExpiresHours": -1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative ExpiresHours, got %d", rec.Code)
	}
	// Alice cannot share restricted item or restricted library
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"ItemIds": []string{secretPhoto.ID}}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 sharing restricted item, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"ParentId": restrictedLib.ID}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 sharing restricted library, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"ItemIds": []string{"nonexistent"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent item, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"ParentId": "nonexistent"}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent parent, got %d", rec.Code)
	}
	// Password > 72 bytes -> 400
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds":  []string{photo1.ID},
		"Password": strings.Repeat("a", 73),
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for password > 72 bytes, got %d", rec.Code)
	}

	// 2. Alice creates a password-protected share for photo1
	createRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"Name":         "Vacation 2026",
		"ItemIds":      []string{photo1.ID},
		"ExpiresHours": 24,
		"Password":     "s3cr3t!",
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("POST create photo share: %d %s", createRec.Code, createRec.Body.String())
	}
	if strings.Contains(createRec.Body.String(), "PasswordHash") || strings.Contains(createRec.Body.String(), "$2a$") {
		t.Fatalf("response must never expose PasswordHash: %s", createRec.Body.String())
	}
	var share1 PhotoShareView
	_ = json.Unmarshal(createRec.Body.Bytes(), &share1)
	if len(share1.Token) != 24 || !share1.HasPassword || share1.ExpiresAt == 0 {
		t.Fatalf("unexpected created share: %+v", share1)
	}

	// 3. Bob creates an unprotected share for photoLib (ParentId)
	createRec2 := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ParentId": photoLib.ID,
	})
	if createRec2.Code != http.StatusOK {
		t.Fatalf("POST create parent share: %d %s", createRec2.Code, createRec2.Body.String())
	}
	var share2 PhotoShareView
	_ = json.Unmarshal(createRec2.Body.Bytes(), &share2)
	if share2.HasPassword || share2.Name != "Shared Photos" {
		t.Fatalf("unexpected share2: %+v", share2)
	}

	// 4. GET /api/photo-shares: Alice sees only her share; Admin sees both
	aliceList := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodGet, "/api/photo-shares", nil)
	var aliceListRes dto.QueryResult[PhotoShareView]
	_ = json.Unmarshal(aliceList.Body.Bytes(), &aliceListRes)
	if aliceListRes.TotalRecordCount != 1 || aliceListRes.Items[0].Token != share1.Token {
		t.Fatalf("expected Alice to see only her share, got %+v", aliceListRes)
	}

	adminList := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodGet, "/api/photo-shares", nil)
	var adminListRes dto.QueryResult[PhotoShareView]
	_ = json.Unmarshal(adminList.Body.Bytes(), &adminListRes)
	if adminListRes.TotalRecordCount != 2 {
		t.Fatalf("expected Admin to see 2 shares, got %d", adminListRes.TotalRecordCount)
	}

	// 5. Public GET /api/share/{Token} (NO auth header!)
	// Password-protected without password -> 401 {"RequiresPassword":true}
	pubNoPw := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+share1.Token, nil)
	if pubNoPw.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without password, got %d %s", pubNoPw.Code, pubNoPw.Body.String())
	}
	var reqPwResp map[string]bool
	_ = json.Unmarshal(pubNoPw.Body.Bytes(), &reqPwResp)
	if !reqPwResp["RequiresPassword"] {
		t.Fatalf("expected RequiresPassword=true, got %s", pubNoPw.Body.String())
	}

	// Wrong password -> 401
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+share1.Token+"?password=wrong", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong password, got %d", rec.Code)
	}

	// Correct password via ?password= query param -> 200 with sanitized items & hydrated EXIF
	pubOK := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+share1.Token+"?password=s3cr3t!", nil)
	if pubOK.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid ?password=, got %d %s", pubOK.Code, pubOK.Body.String())
	}
	var pubResp publicPhotoShareResponse
	_ = json.Unmarshal(pubOK.Body.Bytes(), &pubResp)
	if pubResp.TotalRecordCount != 1 || len(pubResp.Items) != 1 || pubResp.Items[0].Id != photo1.ID {
		t.Fatalf("unexpected public share items: %+v", pubResp)
	}
	if pubResp.Items[0].Path != "" {
		t.Errorf("public share must never expose filesystem Path, got %q", pubResp.Items[0].Path)
	}
	if pubResp.Items[0].Orientation != 6 || pubResp.Items[0].Latitude == nil || pubResp.Items[0].Longitude == nil {
		t.Errorf("expected photo EXIF hydrated on public share, got orient=%d lat=%v lon=%v", pubResp.Items[0].Orientation, pubResp.Items[0].Latitude, pubResp.Items[0].Longitude)
	}

	// Correct password via X-Share-Password header on image endpoint -> 200 JPEG
	imgReq := httptest.NewRequest(http.MethodGet, "/api/share/"+share1.Token+"/image/"+photo1.ID, nil)
	imgReq.Header.Set("X-Share-Password", "s3cr3t!")
	imgRec := httptest.NewRecorder()
	mux.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK {
		t.Fatalf("expected 200 streaming shared image, got %d %s", imgRec.Code, imgRec.Body.String())
	}
	if imgRec.Header().Get("Content-Type") != "image/jpeg" || imgRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("unexpected image headers: ct=%q nosniff=%q", imgRec.Header().Get("Content-Type"), imgRec.Header().Get("X-Content-Type-Options"))
	}
	if !bytes.Equal(imgRec.Body.Bytes(), jpgBytes) {
		t.Errorf("streamed image bytes mismatch")
	}

	// Requesting photo2 (NOT in share1) -> 404
	notInShareReq := httptest.NewRequest(http.MethodGet, "/api/share/"+share1.Token+"/image/"+photo2.ID, nil)
	notInShareReq.Header.Set("X-Share-Password", "s3cr3t!")
	notInShareRec := httptest.NewRecorder()
	mux.ServeHTTP(notInShareRec, notInShareReq)
	if notInShareRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for item not belonging to share, got %d", notInShareRec.Code)
	}

	// 6. ParentId share (share2, no password) lists both photo1 and photo2 and streams photo2
	pub2Rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+share2.Token, nil)
	if pub2Rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for unprotected parent share, got %d %s", pub2Rec.Code, pub2Rec.Body.String())
	}
	var pub2Resp publicPhotoShareResponse
	_ = json.Unmarshal(pub2Rec.Body.Bytes(), &pub2Resp)
	if pub2Resp.TotalRecordCount != 2 {
		t.Fatalf("expected 2 photos in parent share, got %d", pub2Resp.TotalRecordCount)
	}
	img2Rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+share2.Token+"/image/"+photo2.ID, nil)
	if img2Rec.Code != http.StatusOK {
		t.Fatalf("expected 200 streaming child photo from parent share, got %d", img2Rec.Code)
	}

	// 7. Expired share -> 410 Gone
	shares, err := h.loadPhotoShares(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range shares {
		if shares[i].Token == share2.Token {
			shares[i].ExpiresAt = time.Now().Unix() - 60
		}
	}
	if err := h.savePhotoShares(ctx, shares); err != nil {
		t.Fatal(err)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+share2.Token, nil); rec.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone for expired share, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+share2.Token+"/image/"+photo2.ID, nil); rec.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone for expired share image, got %d", rec.Code)
	}

	// 8. DELETE /api/photo-shares/{Token}: Bob cannot delete Alice's share (403); Alice or Admin can (204)
	if rec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodDelete, "/api/photo-shares/"+share1.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob deleting Alice's share, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodDelete, "/api/photo-shares/"+share1.Token, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for Alice deleting her share, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodDelete, "/api/photo-shares/"+share2.Token, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for Admin deleting Bob's share, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodDelete, "/api/photo-shares/"+share2.Token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting already-deleted share, got %d", rec.Code)
	}
}

func TestPhotoShares_CapAndHEICFallback(t *testing.T) {
	h, mux, _, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	adminTok, _ := authSvc.AuthenticateByName(ctx, "admin", "admin123", "", auth.ClientInfo{DeviceID: "d1"})

	photoDir := t.TempDir()
	photoLib, err := repo.CreateLibrary(ctx, "Photos", "photos", []string{photoDir})
	if err != nil {
		t.Fatal(err)
	}
	heicPath := filepath.Join(photoDir, "iphone.heic")
	if err := os.WriteFile(heicPath, append([]byte{0, 0, 0, 24}, []byte("ftypheic0000")...), 0o600); err != nil {
		t.Fatal(err)
	}
	heicItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: photoLib.ID, ParentID: photoLib.ID,
		Type: "Photo", MediaType: "Photo", Name: "iPhone Photo", Path: heicPath,
	}
	if err := repo.UpsertItem(ctx, heicItem); err != nil {
		t.Fatal(err)
	}

	// Test HEIC fallback streaming on public share image endpoint
	if runtime.GOOS != "windows" {
		sampleJPEG := makeSharedTestJPEG(t, 40, 30)
		samplePath := filepath.Join(photoDir, "sample.jpg")
		_ = os.WriteFile(samplePath, sampleJPEG, 0o600)
		fakeFFmpeg := filepath.Join(photoDir, "fake-ffmpeg.sh")
		_ = os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\ncat '"+samplePath+"'\n"), 0o755)
		t.Cleanup(func() { imaging.SetFFmpegPath("") })
		imaging.SetFFmpegPath(fakeFFmpeg)

		cRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
			"ItemIds": []string{heicItem.ID},
		})
		if cRec.Code != http.StatusOK {
			t.Fatalf("create HEIC share: %d %s", cRec.Code, cRec.Body.String())
		}
		var sh PhotoShareView
		_ = json.Unmarshal(cRec.Body.Bytes(), &sh)

		imgRec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+sh.Token+"/image/"+heicItem.ID, nil)
		if imgRec.Code != http.StatusOK || imgRec.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("expected 200 image/jpeg for shared HEIC photo, got %d ct=%q", imgRec.Code, imgRec.Header().Get("Content-Type"))
		}
	}

	// Test 500-share cap
	full := make([]photoShareRecord, maxPhotoShares)
	for i := range full {
		full[i] = photoShareRecord{Token: guid.New()[:24], Name: "S"}
	}
	if err := h.savePhotoShares(ctx, full); err != nil {
		t.Fatal(err)
	}
	capRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": []string{heicItem.ID},
	})
	if capRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when exceeding 500 photo shares cap, got %d", capRec.Code)
	}
}

func TestPhotoShares_EdgeCasesAndSafety(t *testing.T) {
	h, mux, store, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	_, _ = authSvc.CreateUser(ctx, "admin", "admin123", true)
	adminTok, _ := authSvc.AuthenticateByName(ctx, "admin", "admin123", "", auth.ClientInfo{DeviceID: "d1"})

	// 1. sharedImageContentType coverage
	ctCases := map[string]string{
		"a.jpg":  "image/jpeg",
		"a.png":  "image/png",
		"a.webp": "image/webp",
		"a.gif":  "image/gif",
		"a.bmp":  "image/bmp",
		"a.avif": "image/avif",
		"a.heic": "image/heic",
		"a.heif": "image/heif",
	}
	for name, want := range ctCases {
		if got := sharedImageContentType(name, nil); got != want {
			t.Errorf("sharedImageContentType(%q)=%q, want %q", name, got, want)
		}
	}
	if got := sharedImageContentType("noext", makeSharedTestJPEG(t, 4, 4)); got != "image/jpeg" {
		t.Errorf("sniffed jpeg=%q, want image/jpeg", got)
	}
	if got := sharedImageContentType("noext", []byte("plain text")); got != "application/octet-stream" {
		t.Errorf("unknown bytes=%q, want application/octet-stream", got)
	}

	// 2. resolveSafeSharedImagePath symlink & non-regular checks
	dir := t.TempDir()
	outsideDir := t.TempDir()
	jpgBytes := makeSharedTestJPEG(t, 8, 8)
	insideFile := filepath.Join(dir, "inside.jpg")
	outsideFile := filepath.Join(outsideDir, "outside.jpg")
	_ = os.WriteFile(insideFile, jpgBytes, 0o600)
	_ = os.WriteFile(outsideFile, jpgBytes, 0o600)

	// Directory -> error
	if _, err := resolveSafeSharedImagePath(dir, []string{dir}); err == nil {
		t.Error("expected error resolving directory as image")
	}
	// Missing file -> error
	if _, err := resolveSafeSharedImagePath(filepath.Join(dir, "missing.jpg"), []string{dir}); err == nil {
		t.Error("expected error resolving missing file")
	}
	// File outside library root -> error
	if _, err := resolveSafeSharedImagePath(outsideFile, []string{dir}); err == nil {
		t.Error("expected error resolving file outside library root")
	}
	if runtime.GOOS != "windows" {
		// Safe in-dir symlink -> ok, returns canonical resolved path
		safeLink := filepath.Join(dir, "link.jpg")
		if err := os.Symlink(insideFile, safeLink); err == nil {
			expectedResolved, _ := filepath.EvalSymlinks(insideFile)
			if gotPath, err := resolveSafeSharedImagePath(safeLink, []string{dir}); err != nil || gotPath != expectedResolved {
				t.Errorf("expected safe symlink resolve to %q, got %q err=%v", expectedResolved, gotPath, err)
			}
		}
		// Escaping symlink -> error (both with libraryRoots and without)
		escapeLink := filepath.Join(dir, "escape.jpg")
		if err := os.Symlink(outsideFile, escapeLink); err == nil {
			if _, err := resolveSafeSharedImagePath(escapeLink, []string{dir}); err == nil {
				t.Error("expected escaping symlink to be rejected with libraryRoots")
			}
			if _, err := resolveSafeSharedImagePath(escapeLink, nil); err == nil {
				t.Error("expected escaping symlink to be rejected without libraryRoots")
			}
		}
		// Symlink to directory -> error
		dirLink := filepath.Join(dir, "dirlink")
		subDir := filepath.Join(dir, "sub")
		_ = os.MkdirAll(subDir, 0o700)
		if err := os.Symlink(subDir, dirLink); err == nil {
			if _, err := resolveSafeSharedImagePath(dirLink, []string{dir}); err == nil {
				t.Error("expected symlink to directory to be rejected")
			}
		}
	}

	// 3. Folder-item ParentId share + missing file on disk + unknown token (404) + HEAD request
	lib, _ := repo.CreateLibrary(ctx, "Photos", "photos", []string{dir})
	folder := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Folder", IsFolder: true, Name: "Trip",
	}
	childPhoto := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: folder.ID,
		Type: "Photo", MediaType: "Photo", Name: "Inside", Path: insideFile,
	}
	missingPhoto := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: folder.ID,
		Type: "Photo", MediaType: "Photo", Name: "Missing", Path: filepath.Join(dir, "gone.jpg"),
	}
	for _, it := range []*sqlite.ItemRecord{folder, childPhoto, missingPhoto} {
		_ = repo.UpsertItem(ctx, it)
	}

	cRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"Name":     "Folder Share",
		"ParentId": folder.ID,
	})
	if cRec.Code != http.StatusOK {
		t.Fatalf("create folder parent share: %d %s", cRec.Code, cRec.Body.String())
	}
	var sh PhotoShareView
	_ = json.Unmarshal(cRec.Body.Bytes(), &sh)

	// Unknown token -> 404
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/does-not-exist", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown share token, got %d", rec.Code)
	}
	// Public GET lists both child photos under folder
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+sh.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET folder share: %d %s", rec.Code, rec.Body.String())
	}
	// Missing file on disk -> 404
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+sh.Token+"/image/"+missingPhoto.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing image file on disk, got %d", rec.Code)
	}

	// Corrupt JSON in server_config falls back to empty shares list
	_, _ = store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`,
		photoSharesConfigKey, "{bad-json", time.Now().Unix(),
	)
	if list, err := h.loadPhotoShares(ctx); err != nil || len(list) != 0 {
		t.Fatalf("expected empty list on corrupt json, got %v err=%v", list, err)
	}

	// Unconfigured store returns 500 cleanly via HTTP
	hNoStore := New(repo, nil)
	noStoreMux := http.NewServeMux()
	hNoStore.RegisterRoutes(noStoreMux, AuthFuncs{
		UserIDFromCtx: func(context.Context) string { return "admin-id" },
	})
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodGet, "/api/photo-shares", nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on GET photo-shares with nil store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodPost, "/api/photo-shares", map[string]any{"ItemIds": []string{childPhoto.ID}}); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on POST photo-shares with nil store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodDelete, "/api/photo-shares/tok", nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on DELETE photo-shares with nil store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodGet, "/api/share/tok", nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on public GET share with nil store, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, noStoreMux, "", http.MethodGet, "/api/share/tok/image/item", nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on public GET share image with nil store, got %d", rec.Code)
	}
	if err := hNoStore.savePhotoShares(ctx, nil); err == nil {
		t.Error("expected error when store is nil")
	}
	if verifySharePassword("", "") != true {
		t.Error("empty hash should verify true")
	}

	// Unauth GET/DELETE and invalid JSON POST
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/photo-shares", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 unauth GET photo-shares, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodDelete, "/api/photo-shares/tok", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 unauth DELETE photo-shares, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 nil body POST photo-shares, got %d", rec.Code)
	}
	// Deduplicated ItemIds + empty string ignored
	dupRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": []string{"", childPhoto.ID, childPhoto.ID},
	})
	if dupRec.Code != http.StatusOK {
		t.Errorf("expected 200 with deduplicated ItemIds, got %d", dupRec.Code)
	}
	// Non-regular image path -> 500 on public share image endpoint
	dirPhoto := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "DirPath", Path: dir,
	}
	_ = repo.UpsertItem(ctx, dirPhoto)
	dirShareRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": []string{dirPhoto.ID},
	})
	var dirSh PhotoShareView
	_ = json.Unmarshal(dirShareRec.Body.Bytes(), &dirSh)
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+dirSh.Token+"/image/"+dirPhoto.ID, nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 reading directory as shared image, got %d", rec.Code)
	}
	// Photo with empty path -> 404
	emptyPathPhoto := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "NoPath", Path: "",
	}
	_ = repo.UpsertItem(ctx, emptyPathPhoto)
	epShareRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": []string{emptyPathPhoto.ID},
	})
	var epSh PhotoShareView
	_ = json.Unmarshal(epShareRec.Body.Bytes(), &epSh)
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+epSh.Token+"/image/"+emptyPathPhoto.ID, nil); rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for photo with empty path, got %d", rec.Code)
	}

	// Empty token / empty itemID helper guards
	if _, err := h.findPhotoShare(ctx, "   "); err == nil {
		t.Error("expected ErrNotFound for blank token")
	}
	if _, ok := h.isItemInShare(ctx, &photoShareRecord{}, ""); ok {
		t.Error("expected false for empty itemID in isItemInShare")
	}
	// Shared HEIC with failing FFmpeg -> 500
	if runtime.GOOS != "windows" {
		heicPath := filepath.Join(dir, "broken.heic")
		_ = os.WriteFile(heicPath, append([]byte{0, 0, 0, 24}, []byte("ftypheic0000")...), 0o600)
		brokenHeic := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
			Type: "Photo", MediaType: "Photo", Name: "Broken HEIC", Path: heicPath,
		}
		_ = repo.UpsertItem(ctx, brokenHeic)
		failFF := filepath.Join(dir, "fail-ffmpeg.sh")
		_ = os.WriteFile(failFF, []byte("#!/bin/sh\nexit 1\n"), 0o755)
		t.Cleanup(func() { imaging.SetFFmpegPath("") })
		imaging.SetFFmpegPath(failFF)
		bRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
			"ItemIds": []string{brokenHeic.ID},
		})
		var bSh PhotoShareView
		_ = json.Unmarshal(bRec.Body.Bytes(), &bSh)
		if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+bSh.Token+"/image/"+brokenHeic.ID, nil); rec.Code != http.StatusInternalServerError {
			t.Errorf("expected 500 when ffmpeg fails on shared HEIC, got %d", rec.Code)
		}
	}

	// Non-admin cannot share a Folder item inside a restricted library -> 403
	restrictedUser, _ := authSvc.CreateUser(ctx, "dave", "dave1234", false)
	restrictedUser.Policy.EnableAllFolders = false
	restrictedUser.Policy.EnabledFolders = []string{}
	_ = h.userRepo.UpdateUserPolicy(ctx, restrictedUser.ID, restrictedUser.Policy)
	daveTok, _ := authSvc.AuthenticateByName(ctx, "dave", "dave1234", "", auth.ClientInfo{DeviceID: "d9"})
	if rec := doAuthJSON(t, mux, daveTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ParentId": folder.ID,
	}); rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 sharing folder item in restricted library, got %d", rec.Code)
	}
	// Resolve shared photo items with duplicate item in both ItemIds and ParentId + deleted item
	adminUsers, _ := h.userRepo.ListUsers(ctx)
	var adminID string
	for _, u := range adminUsers {
		if u.IsAdmin {
			adminID = u.ID
			break
		}
	}
	_, _ = h.resolveSharedPhotoItems(ctx, &photoShareRecord{
		OwnerUserID: adminID,
		ItemIDs:     []string{"deleted-id", childPhoto.ID},
		ParentID:    folder.ID,
	})
}

func TestPhotoShares_OwnerPolicyParentalAndTagEnforcement(t *testing.T) {
	h, mux, _, repo, userRepo, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	kid, _ := authSvc.CreateUser(ctx, "kidshare", "kid12345", false)
	photoDir := t.TempDir()
	revokedDir := t.TempDir()
	photoLib, err := repo.CreateLibrary(ctx, "Kid Photos", "photos", []string{photoDir})
	if err != nil {
		t.Fatal(err)
	}
	revokedLib, err := repo.CreateLibrary(ctx, "Revoked Photos", "photos", []string{revokedDir})
	if err != nil {
		t.Fatal(err)
	}

	// Initially allow both libraries, max rating PG (5), block unrated Photo, block tag "private", allow tag "family"
	maxPR := 5
	kid.Policy.EnableAllFolders = false
	kid.Policy.EnabledFolders = []string{photoLib.ID, revokedLib.ID}
	kid.Policy.MaxParentalRating = &maxPR
	kid.Policy.BlockUnratedItems = []string{"Photo"}
	kid.Policy.BlockedTags = []string{"private"}
	kid.Policy.AllowedTags = []string{"family"}
	if err := userRepo.UpdateUserPolicy(ctx, kid.ID, kid.Policy); err != nil {
		t.Fatal(err)
	}
	kidTok, _ := authSvc.AuthenticateByName(ctx, "kidshare", "kid12345", "", auth.ClientInfo{DeviceID: "d1"})

	jpgBytes := makeSharedTestJPEG(t, 32, 32)
	makePhoto := func(libID, name, rating string, tags []string) *sqlite.ItemRecord {
		dir := photoDir
		if libID == revokedLib.ID {
			dir = revokedDir
		}
		p := filepath.Join(dir, name+".jpg")
		if err := os.WriteFile(p, jpgBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		rec := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: libID, ParentID: libID,
			Type: "Photo", MediaType: "Photo", Name: name, OfficialRating: rating, Path: p,
		}
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if len(tags) > 0 {
			if err := repo.ReplaceItemTaxonomies(ctx, rec.ID, "tag", tags); err != nil {
				t.Fatal(err)
			}
		}
		return rec
	}

	allowedPhoto := makePhoto(photoLib.ID, "allowed", "PG", []string{"family"})
	rRatedPhoto := makePhoto(photoLib.ID, "rrated", "R", []string{"family"})
	unratedPhoto := makePhoto(photoLib.ID, "unrated", "", []string{"family"})
	blockedTagPhoto := makePhoto(photoLib.ID, "blockedtag", "PG", []string{"family", "private"})
	missingAllowTagPhoto := makePhoto(photoLib.ID, "noallowtag", "PG", []string{"vacation"})
	revokedLibPhoto := makePhoto(revokedLib.ID, "revoked", "PG", []string{"family"})

	// Kid creates a ParentId share on photoLib
	cRec := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"Name":     "Kid Album",
		"ParentId": photoLib.ID,
	})
	if cRec.Code != http.StatusOK {
		t.Fatalf("create parent share: %d %s", cRec.Code, cRec.Body.String())
	}
	var parentShare PhotoShareView
	_ = json.Unmarshal(cRec.Body.Bytes(), &parentShare)

	// Kid also creates an ItemIds share containing revokedLibPhoto (before revocation)
	cRec2 := doAuthJSON(t, mux, kidTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"Name":    "Item Share",
		"ItemIds": []string{allowedPhoto.ID, revokedLibPhoto.ID},
	})
	if cRec2.Code != http.StatusOK {
		t.Fatalf("create item share: %d %s", cRec2.Code, cRec2.Body.String())
	}
	var itemShare PhotoShareView
	_ = json.Unmarshal(cRec2.Body.Bytes(), &itemShare)

	// Revoke revokedLib from kid's policy after share creation
	kid.Policy.EnabledFolders = []string{photoLib.ID}
	if err := userRepo.UpdateUserPolicy(ctx, kid.ID, kid.Policy); err != nil {
		t.Fatal(err)
	}

	// GET /api/share/{parentShare} must ONLY return allowedPhoto
	pubRec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+parentShare.Token, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("GET parent share: %d %s", pubRec.Code, pubRec.Body.String())
	}
	var pubResp publicPhotoShareResponse
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pubResp)
	if pubResp.TotalRecordCount != 1 || len(pubResp.Items) != 1 || pubResp.Items[0].Id != allowedPhoto.ID {
		t.Fatalf("expected only allowedPhoto in parent share, got total=%d items=%+v", pubResp.TotalRecordCount, pubResp.Items)
	}

	// Direct image requests via parentShare: allowed -> 200, all blocked photos -> 404
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+parentShare.Token+"/image/"+allowedPhoto.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowedPhoto, got %d", rec.Code)
	}
	for _, blocked := range []*sqlite.ItemRecord{rRatedPhoto, unratedPhoto, blockedTagPhoto, missingAllowTagPhoto, revokedLibPhoto} {
		if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+parentShare.Token+"/image/"+blocked.ID, nil); rec.Code != http.StatusNotFound {
			t.Errorf("expected 404 for policy-blocked photo %q via parent share, got %d", blocked.Name, rec.Code)
		}
	}

	// ItemIds share: revokedLibPhoto must be excluded from listing and 404 on image fetch
	pubItemRec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+itemShare.Token, nil)
	if pubItemRec.Code != http.StatusOK {
		t.Fatalf("GET item share: %d %s", pubItemRec.Code, pubItemRec.Body.String())
	}
	var pubItemResp publicPhotoShareResponse
	_ = json.Unmarshal(pubItemRec.Body.Bytes(), &pubItemResp)
	if pubItemResp.TotalRecordCount != 1 || pubItemResp.Items[0].Id != allowedPhoto.ID {
		t.Fatalf("expected only allowedPhoto after library revocation, got %+v", pubItemResp)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+itemShare.Token+"/image/"+revokedLibPhoto.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for revoked-library photo in ItemIds share, got %d", rec.Code)
	}

	// Fail closed in resolveSharedPhotoItems & isItemInShare when owner is missing or disabled
	if items, err := h.resolveSharedPhotoItems(ctx, &photoShareRecord{OwnerUserID: "missing-owner", ParentID: photoLib.ID}); err != nil || len(items) != 0 {
		t.Errorf("expected fail-closed empty items for missing owner, got len=%d err=%v", len(items), err)
	}
	if _, ok := h.isItemInShare(ctx, &photoShareRecord{OwnerUserID: "missing-owner", ItemIDs: []string{allowedPhoto.ID}}, allowedPhoto.ID); ok {
		t.Error("expected isItemInShare false for missing owner")
	}
}

func TestPhotoShares_PurgeUserAndDisabledOwner(t *testing.T) {
	h, mux, _, repo, userRepo, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	alice, _ := authSvc.CreateUser(ctx, "alice_purge", "alice123", false)
	_, _ = authSvc.CreateUser(ctx, "bob_purge", "bob12345", false)
	photoDir := t.TempDir()
	lib, _ := repo.CreateLibrary(ctx, "Shared", "photos", []string{photoDir})
	jpgPath := filepath.Join(photoDir, "p.jpg")
	_ = os.WriteFile(jpgPath, makeSharedTestJPEG(t, 16, 16), 0o600)
	photo := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "P", Path: jpgPath,
	}
	_ = repo.UpsertItem(ctx, photo)

	aliceTok, _ := authSvc.AuthenticateByName(ctx, "alice_purge", "alice123", "", auth.ClientInfo{DeviceID: "d1"})
	bobTok, _ := authSvc.AuthenticateByName(ctx, "bob_purge", "bob12345", "", auth.ClientInfo{DeviceID: "d2"})

	aRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"ItemIds": []string{photo.ID}})
	var aliceShare PhotoShareView
	_ = json.Unmarshal(aRec.Body.Bytes(), &aliceShare)
	bRec := doAuthJSON(t, mux, bobTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{"ItemIds": []string{photo.ID}})
	var bobShare PhotoShareView
	_ = json.Unmarshal(bRec.Body.Bytes(), &bobShare)

	// Disabling Alice immediately revokes public access to her share (404)
	alice.Policy.IsDisabled = true
	if err := userRepo.UpdateUserPolicy(ctx, alice.ID, alice.Policy); err != nil {
		t.Fatal(err)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+aliceShare.Token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled owner share, got %d", rec.Code)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+aliceShare.Token+"/image/"+photo.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled owner share image, got %d", rec.Code)
	}
	// Bob's share remains accessible
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+bobShare.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for Bob's share, got %d", rec.Code)
	}

	// Deleting Alice also revokes public access (404)
	if err := userRepo.DeleteUser(ctx, alice.ID); err != nil {
		t.Fatal(err)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+aliceShare.Token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for deleted owner share, got %d", rec.Code)
	}

	// PurgeUser removes Alice's shares while keeping Bob's intact
	h.PurgeUser(ctx, "")
	h.PurgeUser(ctx, "no-such-user")
	h.PurgeUser(ctx, alice.ID)
	remaining, err := h.loadPhotoShares(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].Token != bobShare.Token {
		t.Fatalf("expected only Bob's share remaining after PurgeUser, got %+v", remaining)
	}
}

func TestPhotoShares_RateLimitQuotaItemCapCookieAndStreaming(t *testing.T) {
	h, mux, _, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	alice, _ := authSvc.CreateUser(ctx, "alice_rl", "alice123", false)
	aliceTok, _ := authSvc.AuthenticateByName(ctx, "alice_rl", "alice123", "", auth.ClientInfo{DeviceID: "d1"})

	photoDir := t.TempDir()
	lib, _ := repo.CreateLibrary(ctx, "Photos", "photos", []string{photoDir})
	jpgBytes := makeSharedTestJPEG(t, 64, 48)
	jpgPath := filepath.Join(photoDir, "stream.jpg")
	_ = os.WriteFile(jpgPath, jpgBytes, 0o600)
	photo := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Photo", MediaType: "Photo", Name: "Stream", Path: jpgPath,
	}
	_ = repo.UpsertItem(ctx, photo)

	// 1. ItemIds cap (> 500 -> 400)
	tooManyIDs := make([]string, maxPhotoShareItems+1)
	for i := range tooManyIDs {
		tooManyIDs[i] = photo.ID
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": tooManyIDs,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for > %d ItemIds, got %d", maxPhotoShareItems, rec.Code)
	}

	// 2. Create password-protected share
	cRec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"Name":     "Secret Album",
		"ItemIds":  []string{photo.ID},
		"Password": "my-password",
	})
	if cRec.Code != http.StatusOK {
		t.Fatalf("create password share: %d %s", cRec.Code, cRec.Body.String())
	}
	var sh PhotoShareView
	_ = json.Unmarshal(cRec.Body.Bytes(), &sh)

	// 3. Validate GET /api/share/{Token} with X-Share-Password sets signed HttpOnly SameSite=Lax Path=/ cookie
	authReq := httptest.NewRequest(http.MethodGet, "/api/share/"+sh.Token, nil)
	authReq.Header.Set("X-Share-Password", "my-password")
	authReq.RemoteAddr = "198.51.100.10:12345"
	authRec := httptest.NewRecorder()
	mux.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with X-Share-Password, got %d", authRec.Code)
	}
	var shareCookie *http.Cookie
	wantCookieName := shareAuthCookieName(sh.Token)
	for _, c := range authRec.Result().Cookies() {
		if c.Name == wantCookieName {
			shareCookie = c
			break
		}
	}
	if shareCookie == nil || !shareCookie.HttpOnly || shareCookie.SameSite != http.SameSiteLaxMode || shareCookie.Path != "/" {
		t.Fatalf("expected signed HttpOnly SameSite=Lax Path=/ %s cookie, got %+v", wantCookieName, shareCookie)
	}

	// 4. Image request using ONLY the signed cookie (no password header/query) works + supports Range via http.ServeContent
	for i := 0; i < photoSharePwRateLimit+5; i++ {
		imgReq := httptest.NewRequest(http.MethodGet, "/api/share/"+sh.Token+"/image/"+photo.ID, nil)
		imgReq.AddCookie(shareCookie)
		imgReq.RemoteAddr = "198.51.100.10:12345"
		imgRec := httptest.NewRecorder()
		mux.ServeHTTP(imgRec, imgReq)
		if imgRec.Code != http.StatusOK || !bytes.Equal(imgRec.Body.Bytes(), jpgBytes) {
			t.Fatalf("cookie-authenticated image request %d failed: code=%d", i, imgRec.Code)
		}
	}

	// Range request proves http.ServeContent streaming from disk
	rangeReq := httptest.NewRequest(http.MethodGet, "/api/share/"+sh.Token+"/image/"+photo.ID, nil)
	rangeReq.AddCookie(shareCookie)
	rangeReq.Header.Set("Range", "bytes=0-9")
	rangeRec := httptest.NewRecorder()
	mux.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || len(rangeRec.Body.Bytes()) != 10 || !bytes.Equal(rangeRec.Body.Bytes(), jpgBytes[:10]) {
		t.Fatalf("expected 206 Partial Content with 10 bytes, got code=%d len=%d", rangeRec.Code, len(rangeRec.Body.Bytes()))
	}

	// Tampered cookie -> 401
	badCookieReq := httptest.NewRequest(http.MethodGet, "/api/share/"+sh.Token+"/image/"+photo.ID, nil)
	badCookieReq.AddCookie(&http.Cookie{Name: photoShareCookieName, Value: "9999999999.invalid-sig"})
	badCookieReq.RemoteAddr = "198.51.100.20:12345"
	badCookieRec := httptest.NewRecorder()
	mux.ServeHTTP(badCookieRec, badCookieReq)
	if badCookieRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered cookie, got %d", badCookieRec.Code)
	}

	// 5. Rate limiting on password verification (20/min per IP+token -> 21st returns 429)
	for i := 0; i < photoSharePwRateLimit; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/share/"+sh.Token, nil)
		req.Header.Set("X-Share-Password", "wrong")
		req.RemoteAddr = "198.51.100.99:5555"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	rlReq := httptest.NewRequest(http.MethodGet, "/api/share/"+sh.Token, nil)
	rlReq.Header.Set("X-Share-Password", "my-password")
	rlReq.RemoteAddr = "198.51.100.99:5555"
	rlRec := httptest.NewRecorder()
	mux.ServeHTTP(rlRec, rlReq)
	if rlRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 21st attempt from same IP, got %d", rlRec.Code)
	}

	// 6. Per-user quota (maxPhotoSharesPerUser = 50) & pruning expired shares before quota check
	seeded := make([]photoShareRecord, maxPhotoSharesPerUser)
	for i := range seeded {
		seeded[i] = photoShareRecord{Token: guid.New()[:24], Name: "S", OwnerUserID: alice.ID}
	}
	if err := h.savePhotoShares(ctx, seeded); err != nil {
		t.Fatal(err)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": []string{photo.ID},
	}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when exceeding per-user quota (%d), got %d", maxPhotoSharesPerUser, rec.Code)
	}

	// Expire one of Alice's shares -> pruning allows creating a new share
	seeded[0].ExpiresAt = time.Now().Unix() - 10
	if err := h.savePhotoShares(ctx, seeded); err != nil {
		t.Fatal(err)
	}
	if rec := doAuthJSON(t, mux, aliceTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": []string{photo.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after expired share pruned, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestPhotoShares_NonPhotoRejectedAndCanonicalPath(t *testing.T) {
	h, mux, _, repo, _, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	admin, _ := authSvc.CreateUser(ctx, "admin_np", "admin123", true)
	adminTok, _ := authSvc.AuthenticateByName(ctx, "admin_np", "admin123", "", auth.ClientInfo{DeviceID: "d1"})

	photoDir := t.TempDir()
	outsideDir := t.TempDir()
	lib, _ := repo.CreateLibrary(ctx, "Media", "photos", []string{photoDir})

	jpgBytes := makeSharedTestJPEG(t, 24, 24)
	realPhotoPath := filepath.Join(photoDir, "real.jpg")
	outsideSecret := filepath.Join(outsideDir, "secret.jpg")
	_ = os.WriteFile(realPhotoPath, jpgBytes, 0o600)
	_ = os.WriteFile(outsideSecret, jpgBytes, 0o600)

	movie := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "Not A Photo", Path: realPhotoPath,
	}
	_ = repo.UpsertItem(ctx, movie)

	// 1. POST /api/photo-shares with non-Photo item -> 400
	if rec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
		"ItemIds": []string{movie.ID},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 sharing non-Photo item, got %d", rec.Code)
	}

	// 2. Even if persisted directly, resolveSharedPhotoItems & isItemInShare exclude non-Photo items
	injectedToken := "injected-non-photo-tok12"
	_ = h.savePhotoShares(ctx, []photoShareRecord{{
		Token:       injectedToken,
		Name:        "Injected",
		OwnerUserID: admin.ID,
		ItemIDs:     []string{movie.ID},
	}})
	pubRec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+injectedToken, nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("GET injected share: %d", pubRec.Code)
	}
	var pubResp publicPhotoShareResponse
	_ = json.Unmarshal(pubRec.Body.Bytes(), &pubResp)
	if pubResp.TotalRecordCount != 0 || len(pubResp.Items) != 0 {
		t.Fatalf("expected non-Photo item filtered out of share, got %+v", pubResp)
	}
	if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+injectedToken+"/image/"+movie.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-Photo item image endpoint, got %d", rec.Code)
	}

	// 3. Symlink escaping library root is rejected on image endpoint, while in-root symlink streams resolved path
	if runtime.GOOS != "windows" {
		escapeLink := filepath.Join(photoDir, "escape.jpg")
		_ = os.Symlink(outsideSecret, escapeLink)
		escapePhoto := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
			Type: "Photo", MediaType: "Photo", Name: "Escape", Path: escapeLink,
		}
		_ = repo.UpsertItem(ctx, escapePhoto)

		safeLink := filepath.Join(photoDir, "safe_link.jpg")
		_ = os.Symlink(realPhotoPath, safeLink)
		safePhoto := &sqlite.ItemRecord{
			ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
			Type: "Photo", MediaType: "Photo", Name: "SafeLink", Path: safeLink,
		}
		_ = repo.UpsertItem(ctx, safePhoto)

		cRec := doAuthJSON(t, mux, adminTok.AccessToken, http.MethodPost, "/api/photo-shares", map[string]any{
			"ItemIds": []string{escapePhoto.ID, safePhoto.ID},
		})
		var sh PhotoShareView
		_ = json.Unmarshal(cRec.Body.Bytes(), &sh)

		if rec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+sh.Token+"/image/"+escapePhoto.ID, nil); rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 rejecting escaping symlink photo, got %d", rec.Code)
		}
		safeRec := doAuthJSON(t, mux, "", http.MethodGet, "/api/share/"+sh.Token+"/image/"+safePhoto.ID, nil)
		if safeRec.Code != http.StatusOK || !bytes.Equal(safeRec.Body.Bytes(), jpgBytes) {
			t.Fatalf("expected 200 streaming in-root symlink photo, got code=%d", safeRec.Code)
		}
	}
}

func TestPhotoShares_HelperEdgeBranches(t *testing.T) {
	h, _, _, _, userRepo, authSvc := setupWatchlistAndVisibilityTest(t)
	ctx := context.Background()

	// 1. resolveShareOwnerPolicy edge branches
	if _, ok := h.resolveShareOwnerPolicy(ctx, nil); ok {
		t.Error("expected false for nil share")
	}
	if _, ok := h.resolveShareOwnerPolicy(ctx, &photoShareRecord{OwnerUserID: ""}); ok {
		t.Error("expected false for empty OwnerUserID")
	}
	if pol, ok := (&Handler{}).resolveShareOwnerPolicy(ctx, &photoShareRecord{}); !ok || !pol.isAdmin {
		t.Error("expected admin fallback when userRepo is nil")
	}
	u, _ := authSvc.CreateUser(ctx, "nilrepo_user", "pass1234", false)
	u.Policy.EnableAllFolders = false
	u.Policy.EnabledFolders = []string{"lib-1", ""}
	_ = userRepo.UpdateUserPolicy(ctx, u.ID, u.Policy)
	hNilRepo := &Handler{userRepo: userRepo}
	if pol, ok := hNilRepo.resolveShareOwnerPolicy(ctx, &photoShareRecord{OwnerUserID: u.ID}); !ok || len(pol.allowedLibraries) != 1 {
		t.Errorf("expected 1 allowed library with nil repo fallback, got ok=%v libs=%v", ok, pol.allowedLibraries)
	}

	// 2. checkPhotoSharePasswordRateLimit window expiry & bucket cap pruning
	now := time.Now()
	rlH := &Handler{}
	if !rlH.checkPhotoSharePasswordRateLimit("10.0.0.1", "tok", now.Add(-2*time.Minute)) {
		t.Fatal("expected first attempt allowed")
	}
	if !rlH.checkPhotoSharePasswordRateLimit("10.0.0.1", "tok", now) {
		t.Fatal("expected attempt after window expiry allowed")
	}
	rlH.photoSharePwRates = make(map[string][]time.Time, photoShareRateMaxBuckets)
	for i := 0; i < photoShareRateMaxBuckets; i++ {
		ts := now
		if i == 0 {
			ts = now.Add(-2 * time.Minute) // expired bucket to be pruned
		}
		rlH.photoSharePwRates[guid.New()] = []time.Time{ts}
	}
	// Pruning frees 1 expired bucket so new key succeeds
	if !rlH.checkPhotoSharePasswordRateLimit("10.0.0.2", "tok", now) {
		t.Fatal("expected pruning of expired bucket to allow new key")
	}
	// Now all buckets are fresh -> new key is rejected
	if rlH.checkPhotoSharePasswordRateLimit("10.0.0.3", "tok", now) {
		t.Fatal("expected rejection when all rate-limit buckets are active")
	}

	// 3. sharePasswordHashPrefix & verifyShareAuthCookie edge cases
	if got := sharePasswordHashPrefix("short"); got != "short" {
		t.Errorf("expected short prefix unchanged, got %q", got)
	}
	sh := &photoShareRecord{Token: "tok123", PasswordHash: "short"}
	for _, val := range []string{"no-dot", "notanumber.sig", "1.sig", "9999999999.!!!bad-b64!!!"} {
		req := httptest.NewRequest(http.MethodGet, "/api/share/tok123", nil)
		req.AddCookie(&http.Cookie{Name: photoShareCookieName, Value: val})
		if h.verifyShareAuthCookie(req, sh, now.Unix()) {
			t.Errorf("expected cookie %q to be rejected", val)
		}
	}

	// 4. resolveSafeSharedImagePath with empty/missing library roots
	dir := t.TempDir()
	p := filepath.Join(dir, "img.jpg")
	_ = os.WriteFile(p, makeSharedTestJPEG(t, 4, 4), 0o600)
	if _, err := resolveSafeSharedImagePath(p, []string{"", filepath.Join(dir, "nonexistent"), dir}); err != nil {
		t.Errorf("expected valid path after skipping empty/nonexistent roots, got %v", err)
	}

	// 5. PurgeUser with nil context
	h.PurgeUser(nil, u.ID)
}

