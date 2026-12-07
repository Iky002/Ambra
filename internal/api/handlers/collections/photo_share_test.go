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

	// 2. readSafeSharedImageFile symlink & non-regular checks
	dir := t.TempDir()
	outsideDir := t.TempDir()
	jpgBytes := makeSharedTestJPEG(t, 8, 8)
	insideFile := filepath.Join(dir, "inside.jpg")
	outsideFile := filepath.Join(outsideDir, "outside.jpg")
	_ = os.WriteFile(insideFile, jpgBytes, 0o600)
	_ = os.WriteFile(outsideFile, jpgBytes, 0o600)

	// Directory -> error
	if _, err := readSafeSharedImageFile(dir); err == nil {
		t.Error("expected error reading directory as image")
	}
	// Missing file -> error
	if _, err := readSafeSharedImageFile(filepath.Join(dir, "missing.jpg")); err == nil {
		t.Error("expected error reading missing file")
	}
	if runtime.GOOS != "windows" {
		// Safe in-dir symlink -> ok
		safeLink := filepath.Join(dir, "link.jpg")
		if err := os.Symlink(insideFile, safeLink); err == nil {
			if data, err := readSafeSharedImageFile(safeLink); err != nil || !bytes.Equal(data, jpgBytes) {
				t.Errorf("expected safe symlink read to succeed, err=%v", err)
			}
		}
		// Escaping symlink -> error
		escapeLink := filepath.Join(dir, "escape.jpg")
		if err := os.Symlink(outsideFile, escapeLink); err == nil {
			if _, err := readSafeSharedImageFile(escapeLink); err == nil {
				t.Error("expected escaping symlink to be rejected")
			}
		}
		// Symlink to directory -> error
		dirLink := filepath.Join(dir, "dirlink")
		subDir := filepath.Join(dir, "sub")
		_ = os.MkdirAll(subDir, 0o700)
		if err := os.Symlink(subDir, dirLink); err == nil {
			if _, err := readSafeSharedImageFile(dirLink); err == nil {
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
	_, _ = h.resolveSharedPhotoItems(ctx, &photoShareRecord{
		ItemIDs:  []string{"deleted-id", childPhoto.ID},
		ParentID: folder.ID,
	})
}

