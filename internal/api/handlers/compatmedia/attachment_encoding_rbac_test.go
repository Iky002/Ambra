package compatmedia

import (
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
	"runtime"
	"syscall"
	"testing"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestCompatMediaItemFileSubtitleAttachmentRBAC(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "cm_item_rbac.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)

	dirAllowed := filepath.Join(tmp, "a")
	dirForbidden := filepath.Join(tmp, "b")
	_ = os.MkdirAll(dirAllowed, 0o755)
	_ = os.MkdirAll(dirForbidden, 0o755)
	libAllowed, _ := repo.CreateLibrary(ctx, "Allowed", "movies", []string{dirAllowed})
	libForbidden, _ := repo.CreateLibrary(ctx, "Forbidden", "movies", []string{dirForbidden})

	secretFile := filepath.Join(dirForbidden, "secret.mkv")
	_ = os.WriteFile(secretFile, []byte("secret-video"), 0o644)
	secretSub := filepath.Join(dirForbidden, "secret.srt")
	_ = os.WriteFile(secretSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nSecret\n"), 0o644)

	secretItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libForbidden.ID, ParentID: libForbidden.ID,
		Type: "Movie", MediaType: "Video", Name: "Secret", Path: secretFile,
	}
	_ = repo.UpsertItem(ctx, secretItem)
	_ = repo.UpsertMediaSourceAndStreams(ctx, secretItem.ID, sqlite.MediaSourceRecord{
		ID: secretItem.ID, ItemID: secretItem.ID, Path: secretFile, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: secretSub},
		},
	})

	pol := sqlite.DefaultUserPolicy(false)
	pol.EnableAllFolders = false
	pol.EnabledFolders = []string{libAllowed.ID}
	restricted := &sqlite.UserRecord{ID: guid.New(), Name: "restricted", Policy: pol, Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, restricted)

	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, admin)

	h := New(repo, nil, imaging.New(repo), plugins.NewRegistry(), store, cfg)
	h.SetUserRepo(userRepo)
	router := h.BuildRouter(AuthFuncs{})

	getAs := func(u *sqlite.UserRecord, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	endpoints := []string{
		"/Items/" + secretItem.ID + "/File",
		"/Items/" + secretItem.ID + "/" + secretItem.ID + "/Subtitles/2/Stream.vtt",
		"/Videos/" + secretItem.ID + "/" + secretItem.ID + "/Attachments",
		"/Videos/" + secretItem.ID + "/" + secretItem.ID + "/Attachments/0",
	}
	for _, ep := range endpoints {
		rec := getAs(restricted, ep)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s as restricted: got %d, want 403", ep, rec.Code)
		}
	}

	// Admin can access file and subtitle.
	if rec := getAs(admin, "/Items/"+secretItem.ID+"/File"); rec.Code != http.StatusOK {
		t.Fatalf("admin GET /File: got %d, want 200", rec.Code)
	}
	if rec := getAs(admin, "/Items/"+secretItem.ID+"/"+secretItem.ID+"/Subtitles/2/Stream.vtt"); rec.Code != http.StatusOK {
		t.Fatalf("admin GET subtitle: got %d, want 200", rec.Code)
	}
}

func TestCompatMediaActiveEncodingsDeleteOwnership(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "cm_enc_rbac.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	userA := &sqlite.UserRecord{ID: guid.New(), Name: "userA", Policy: sqlite.DefaultUserPolicy(false), Config: sqlite.DefaultUserConfig()}
	userB := &sqlite.UserRecord{ID: guid.New(), Name: "userB", Policy: sqlite.DefaultUserPolicy(false), Config: sqlite.DefaultUserConfig()}
	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, userA)
	_ = userRepo.CreateUser(ctx, userB)
	_ = userRepo.CreateUser(ctx, admin)

	h := New(repo, nil, imaging.New(repo), plugins.NewRegistry(), store, cfg)
	h.SetUserRepo(userRepo)
	h.SetTranscodeManager(mgr)
	router := h.BuildRouter(AuthFuncs{})

	_, _ = mgr.RegisterSession(transcode.SessionParams{
		UserID: userA.ID, DeviceID: "dev-a", PlaySessionID: "ps-a", ItemID: "i1", MediaSourceID: "m1", InputPath: filepath.Join(tmp, "a.mkv"),
	})

	postAs := func(u *sqlite.UserRecord, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: u}))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// userB cannot stop userA's session.
	if rec := postAs(userB, "/Videos/ActiveEncodings/Delete?DeviceId=dev-a&PlaySessionId=ps-a"); rec.Code != http.StatusNoContent {
		t.Fatalf("got %d, want 204", rec.Code)
	}
	if len(mgr.ActiveSessions()) != 1 {
		t.Fatalf("userB should not have stopped userA's session")
	}

	// admin can stop userA's session.
	if rec := postAs(admin, "/Videos/ActiveEncodings/Delete?DeviceId=dev-a&PlaySessionId=ps-a"); rec.Code != http.StatusNoContent {
		t.Fatalf("got %d, want 204", rec.Code)
	}
	if len(mgr.ActiveSessions()) != 0 {
		t.Fatalf("admin should have stopped userA's session")
	}
}

func TestSubtitleAttachmentSymlinkFIFOPolicyEntityImagesAndRemoteAccess(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "cm_h02_h04_m08.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(store)
	userRepo := sqlite.NewUserRepo(store)
	cfg := config.Default(filepath.Join(tmp, "data"))

	dirAllowed := filepath.Join(tmp, "lib_allowed")
	dirForbidden := filepath.Join(tmp, "lib_forbidden")
	outsideDir := filepath.Join(tmp, "outside")
	for _, d := range []string{dirAllowed, dirForbidden, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	libAllowed, _ := repo.CreateLibrary(ctx, "Allowed", "movies", []string{dirAllowed})
	libForbidden, _ := repo.CreateLibrary(ctx, "Forbidden", "movies", []string{dirForbidden})

	// Valid PNG fixture for artwork tests.
	im := image.NewRGBA(image.Rect(0, 0, 4, 4))
	im.Set(0, 0, color.RGBA{R: 120, G: 80, B: 200, A: 255})
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, im)
	imgPath := filepath.Join(dirAllowed, "art.png")
	_ = os.WriteFile(imgPath, pngBuf.Bytes(), 0o644)

	validMKV := filepath.Join(dirAllowed, "ok.mkv")
	_ = os.WriteFile(validMKV, []byte("MKV-PAYLOAD"), 0o644)
	validSRT := filepath.Join(dirAllowed, "ok.srt")
	_ = os.WriteFile(validSRT, []byte("1\n00:00:01,000 --> 00:00:02,000\nSafe Sub\n"), 0o644)

	outsideSecret := filepath.Join(outsideDir, "outside.txt")
	_ = os.WriteFile(outsideSecret, []byte("OUTSIDE-SECRET"), 0o644)
	strmReal := filepath.Join(dirAllowed, "secret_target.strm")
	_ = os.WriteFile(strmReal, []byte("https://user:secret@example.com/live.m3u8\n"), 0o644)

	symOutsideVid := filepath.Join(dirAllowed, "escape_vid.mkv")
	_ = os.Symlink(outsideSecret, symOutsideVid)
	symStrmVid := filepath.Join(dirAllowed, "disguised_strm.mkv")
	_ = os.Symlink(strmReal, symStrmVid)
	symOutsideSub := filepath.Join(dirAllowed, "escape_sub.srt")
	_ = os.Symlink(outsideSecret, symOutsideSub)
	symStrmSub := filepath.Join(dirAllowed, "disguised_sub.srt")
	_ = os.Symlink(strmReal, symStrmSub)

	movOK := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Movie", MediaType: "Video", Name: "Allowed Movie", OfficialRating: "G", Path: validMKV,
	}
	movEscape := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Movie", MediaType: "Video", Name: "Escaped Symlink Movie", OfficialRating: "G", Path: symOutsideVid,
	}
	movStrmSym := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Movie", MediaType: "Video", Name: "Disguised Strm Movie", OfficialRating: "G", Path: symStrmVid,
	}
	movForbidden := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libForbidden.ID, ParentID: libForbidden.ID,
		Type: "Movie", MediaType: "Video", Name: "Forbidden Movie", OfficialRating: "G", Path: filepath.Join(dirForbidden, "f.mkv"),
	}
	for _, it := range []*sqlite.ItemRecord{movOK, movEscape, movStrmSym, movForbidden} {
		_ = repo.UpsertItem(ctx, it)
	}
	_ = repo.ReplaceMediaSourcesAndStreams(ctx, movOK.ID, []sqlite.MediaSourceRecord{{
		ID: movOK.ID, ItemID: movOK.ID, Path: validMKV, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{MediaSourceID: movOK.ID, ItemID: movOK.ID, StreamIndex: 1, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: validSRT},
			{MediaSourceID: movOK.ID, ItemID: movOK.ID, StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: symOutsideSub},
			{MediaSourceID: movOK.ID, ItemID: movOK.ID, StreamIndex: 3, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: symStrmSub},
		},
	}})
	for _, badMov := range []*sqlite.ItemRecord{movEscape, movStrmSym} {
		_ = repo.ReplaceMediaSourcesAndStreams(ctx, badMov.ID, []sqlite.MediaSourceRecord{{
			ID: badMov.ID, ItemID: badMov.ID, Path: badMov.Path, Container: "mkv",
			Streams: []sqlite.MediaStreamRecord{
				{MediaSourceID: badMov.ID, ItemID: badMov.ID, StreamIndex: 0, StreamType: "Subtitle", Codec: "srt", IsExternal: false},
			},
		}})
	}

	// Users: admin, noPlay (EnableMediaPlayback=false), scoped (EnabledFolders=[libAllowed], EnableContentDownloading=true, EnableRemoteAccess=false), bob.
	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	noPlayPol := sqlite.DefaultUserPolicy(false)
	noPlayPol.EnableMediaPlayback = false
	noPlay := &sqlite.UserRecord{ID: guid.New(), Name: "noplay", Policy: noPlayPol, Config: sqlite.DefaultUserConfig()}

	scopedPol := sqlite.DefaultUserPolicy(false)
	scopedPol.EnableAllFolders = false
	scopedPol.EnabledFolders = []string{libAllowed.ID}
	scopedPol.EnableContentDownloading = true
	scopedPol.EnableRemoteAccess = false
	scoped := &sqlite.UserRecord{ID: guid.New(), Name: "scoped", Policy: scopedPol, Config: sqlite.DefaultUserConfig()}

	bob := &sqlite.UserRecord{ID: guid.New(), Name: "bob", Policy: sqlite.DefaultUserPolicy(false), Config: sqlite.DefaultUserConfig()}
	for _, u := range []*sqlite.UserRecord{admin, noPlay, scoped, bob} {
		_ = userRepo.CreateUser(ctx, u)
	}

	h := New(repo, nil, imaging.New(repo).WithCacheDir(cfg.ImageCacheDir()), plugins.NewRegistry(), store, cfg)
	h.SetUserRepo(userRepo)
	router := h.BuildRouter(AuthFuncs{})

	reqAs := func(ac *middleware.AuthContext, remoteAddr, method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if remoteAddr != "" {
			req.RemoteAddr = remoteAddr
		} else {
			req.RemoteAddr = "127.0.0.1:45000"
		}
		if ac != nil {
			req = req.WithContext(middleware.WithAuthContext(req.Context(), ac))
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	adminAC := &middleware.AuthContext{User: admin}
	noPlayAC := &middleware.AuthContext{User: noPlay}
	scopedAC := &middleware.AuthContext{User: scoped}
	apiKeyAC := &middleware.AuthContext{IsAPIKey: true}

	// 1. [H-02] EnableMediaPlayback=false denied (403) on subtitle stream & video attachments; nosniff + CSP headers on subtitle & provider download!
	for _, ep := range []string{
		"/Items/" + movOK.ID + "/" + movOK.ID + "/Subtitles/1/Stream.vtt",
		"/Videos/" + movOK.ID + "/" + movOK.ID + "/Attachments",
		"/Videos/" + movOK.ID + "/" + movOK.ID + "/Attachments/0",
	} {
		if rec := reqAs(noPlayAC, "", http.MethodGet, ep); rec.Code != http.StatusForbidden {
			t.Fatalf("EnableMediaPlayback=false GET %s: got %d, want 403", ep, rec.Code)
		}
	}
	subOK := reqAs(scopedAC, "", http.MethodGet, "/Items/"+movOK.ID+"/"+movOK.ID+"/Subtitles/1/Stream.vtt")
	if subOK.Code != http.StatusOK ||
		subOK.Header().Get("X-Content-Type-Options") != "nosniff" ||
		subOK.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("expected 200 with nosniff + CSP on handleSubtitleStream, got %d headers=%v", subOK.Code, subOK.Header())
	}
	provOK := reqAs(adminAC, "", http.MethodGet, "/Providers/Subtitles/Subtitles/missing-sub")
	if provOK.Code != http.StatusOK ||
		provOK.Header().Get("X-Content-Type-Options") != "nosniff" ||
		provOK.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("expected 200 with nosniff + CSP on handleProviderSubtitleDownload, got %d headers=%v", provOK.Code, provOK.Header())
	}

	// External subtitle symlink escaping library roots (index 2) & .strm symlink target (index 3) -> 403!
	for _, idx := range []string{"2", "3"} {
		if rec := reqAs(adminAC, "", http.MethodGet, "/Items/"+movOK.ID+"/"+movOK.ID+"/Subtitles/"+idx+"/Stream.vtt"); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on bad external subtitle symlink index %s, got %d", idx, rec.Code)
		}
	}
	// Embedded subtitle & video attachments on symlink-escaped or .strm-symlinked local mediaPath -> 403!
	for _, badID := range []string{movEscape.ID, movStrmSym.ID} {
		for _, ep := range []string{
			"/Items/" + badID + "/" + badID + "/Subtitles/0/Stream.vtt",
			"/Videos/" + badID + "/" + badID + "/Attachments",
			"/Videos/" + badID + "/" + badID + "/Attachments/0",
			"/Items/" + badID + "/File",
		} {
			if rec := reqAs(adminAC, "", http.MethodGet, ep); rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 on %s for symlink escape / .strm target, got %d (%s)", ep, rec.Code, rec.Body.String())
			}
		}
	}

	// [H-02 & H-03] FIFO guard: never blocks on named pipe in handleItemFile, handleSubtitleStream, or attachment extraction!
	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(dirAllowed, "trap.mkv")
		if err := syscall.Mkfifo(fifoPath, 0o644); err == nil {
			fifoSub := filepath.Join(dirAllowed, "trap.srt")
			_ = syscall.Mkfifo(fifoSub, 0o644)
			movFIFO := &sqlite.ItemRecord{
				ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
				Type: "Movie", MediaType: "Video", Name: "FIFO Movie", OfficialRating: "G", Path: fifoPath,
			}
			_ = repo.UpsertItem(ctx, movFIFO)
			_ = repo.ReplaceMediaSourcesAndStreams(ctx, movFIFO.ID, []sqlite.MediaSourceRecord{{
				ID: movFIFO.ID, ItemID: movFIFO.ID, Path: fifoPath, Container: "mkv",
				Streams: []sqlite.MediaStreamRecord{
					{MediaSourceID: movFIFO.ID, ItemID: movFIFO.ID, StreamIndex: 0, StreamType: "Subtitle", Codec: "srt", IsExternal: false},
					{MediaSourceID: movFIFO.ID, ItemID: movFIFO.ID, StreamIndex: 1, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: fifoSub},
				},
			}})
			for _, ep := range []string{
				"/Items/" + movFIFO.ID + "/File",
				"/Items/" + movFIFO.ID + "/" + movFIFO.ID + "/Subtitles/0/Stream.vtt",
				"/Items/" + movFIFO.ID + "/" + movFIFO.ID + "/Subtitles/1/Stream.vtt",
				"/Videos/" + movFIFO.ID + "/" + movFIFO.ID + "/Attachments",
				"/Videos/" + movFIFO.ID + "/" + movFIFO.ID + "/Attachments/0",
			} {
				if rec := reqAs(adminAC, "", http.MethodGet, ep); rec.Code != http.StatusForbidden {
					t.Fatalf("FIFO %s expected immediate 403, got %d", ep, rec.Code)
				}
			}
		}
	}

	// 2. [H-04] Non-item entity artwork RBAC (libraries, people, taxonomies, taxonomy-backed artist) + missing ID -> 404!
	_ = repo.ReplaceItemPeople(ctx, movForbidden.ID, []sqlite.PersonInput{{Name: "Secret Director", Type: "Director"}})
	_ = repo.ReplaceItemTaxonomies(ctx, movForbidden.ID, "genre", []string{"SecretGenreArt"})
	_ = repo.ReplaceItemTaxonomies(ctx, movForbidden.ID, "artist", []string{"SecretTaxArtist"})
	_ = repo.ReplaceItemTaxonomies(ctx, movOK.ID, "genre", []string{"AllowedGenreArt"})

	var secretPersonID, secretGenreID, secretTaxArtistID, allowedGenreID string
	_ = store.Reader.QueryRowContext(ctx, `SELECT id FROM people WHERE LOWER(name) = 'secret director'`).Scan(&secretPersonID)
	_ = store.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE LOWER(name) = 'secretgenreart'`).Scan(&secretGenreID)
	_ = store.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE LOWER(name) = 'secrettaxartist'`).Scan(&secretTaxArtistID)
	_ = store.Reader.QueryRowContext(ctx, `SELECT id FROM taxonomies WHERE LOWER(name) = 'allowedgenreart'`).Scan(&allowedGenreID)

	for _, eid := range []string{libForbidden.ID, secretPersonID, secretGenreID, secretTaxArtistID, libAllowed.ID, allowedGenreID, movOK.ID} {
		_ = repo.UpsertImage(ctx, &sqlite.ImageRecord{ItemID: eid, ImageType: "Primary", ImageIndex: 0, Path: imgPath, Tag: "tag-" + eid[:6]})
	}

	for _, restrictedID := range []string{libForbidden.ID, secretPersonID, secretGenreID, secretTaxArtistID} {
		if rec := reqAs(scopedAC, "", http.MethodGet, "/Items/"+restrictedID+"/Images"); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 listing images for restricted entity %s, got %d", restrictedID, rec.Code)
		}
		if rec := reqAs(scopedAC, "", http.MethodGet, "/Items/"+restrictedID+"/Images/Primary/0/t/png/0/0/0/0"); rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 serving full image for restricted entity %s, got %d", restrictedID, rec.Code)
		}
	}
	// Taxonomy-only artist in restricted library -> 404 on /Artists/{Name}/Images/Primary for scoped non-admin!
	if rec := reqAs(scopedAC, "", http.MethodGet, "/Artists/SecretTaxArtist/Images/Primary"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on restricted taxonomy artist image, got %d", rec.Code)
	}
	// Nonexistent entity ID still returns 404 on full image route!
	if rec := reqAs(scopedAC, "", http.MethodGet, "/Items/"+guid.New()+"/Images/Primary/0/t/png/0/0/0/0"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on nonexistent ID image, got %d", rec.Code)
	}

	// 3. [M-08] BoxSet 'collections' exemption for folder-scoped user + WAN EnableRemoteAccess enforcement!
	boxAllowed, _ := repo.CreateCollection(ctx, "Allowed Box", "", []string{movOK.ID})
	boxForbidden, _ := repo.CreateCollection(ctx, "Forbidden Box", "", []string{movForbidden.ID})
	_ = repo.UpsertImage(ctx, &sqlite.ImageRecord{ItemID: boxAllowed.ID, ImageType: "Primary", ImageIndex: 0, Path: imgPath, Tag: "boxtag"})
	_ = repo.UpsertImage(ctx, &sqlite.ImageRecord{ItemID: boxForbidden.ID, ImageType: "Primary", ImageIndex: 0, Path: imgPath, Tag: "boxforb"})

	if rec := reqAs(scopedAC, "127.0.0.1:45000", http.MethodGet, "/Items/"+boxAllowed.ID+"/Images/Primary/0/boxtag/png/0/0/0/0"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on LAN for allowed BoxSet image, got %d", rec.Code)
	}
	if rec := reqAs(scopedAC, "127.0.0.1:45000", http.MethodGet, "/Items/"+boxForbidden.ID+"/Images/Primary/0/boxforb/png/0/0/0/0"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on forbidden BoxSet image, got %d", rec.Code)
	}

	// Per-user EnableRemoteAccess=false on scoped -> 403 on WAN ("8.8.8.8:12345"), 200 on LAN!
	if rec := reqAs(scopedAC, "8.8.8.8:12345", http.MethodGet, "/Items/"+movOK.ID+"/Images/Primary/0/tag-"+movOK.ID[:6]+"/png/0/0/0/0"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on WAN when user EnableRemoteAccess=false, got %d", rec.Code)
	}
	if rec := reqAs(scopedAC, "8.8.8.8:12345", http.MethodGet, "/Genres/AllowedGenreArt/Images/Primary"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on WAN entity image when user EnableRemoteAccess=false, got %d", rec.Code)
	}

	// Global EnableRemoteAccessGlobal=false -> blocks WAN user & anonymous ?tag=, while API key remains 200!
	cfg.Update(func(c *config.Config) {
		f := false
		c.EnableRemoteAccessGlobal = &f
	})
	t.Cleanup(func() {
		cfg.Update(func(c *config.Config) {
			tr := true
			c.EnableRemoteAccessGlobal = &tr
		})
	})
	if rec := reqAs(adminAC, "8.8.8.8:12345", http.MethodGet, "/Items/"+movOK.ID+"/Images/Primary/0/tag-"+movOK.ID[:6]+"/png/0/0/0/0"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on WAN user request when EnableRemoteAccessGlobal=false, got %d", rec.Code)
	}
	if rec := reqAs(nil, "8.8.8.8:12345", http.MethodGet, "/Items/"+movOK.ID+"/Images/Primary/0/tag-"+movOK.ID[:6]+"/png/0/0/0/0"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on WAN anonymous image request when EnableRemoteAccessGlobal=false, got %d", rec.Code)
	}
	if rec := reqAs(apiKeyAC, "8.8.8.8:12345", http.MethodGet, "/Items/"+movOK.ID+"/Images/Primary/0/tag-"+movOK.ID[:6]+"/png/0/0/0/0"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on WAN API key image request when EnableRemoteAccessGlobal=false, got %d", rec.Code)
	}

	// 4. [H-05] handlePersonCredits enforces private playlist horizontal RBAC!
	bobPrivPl, _ := repo.CreatePlaylist(ctx, "Bob Private Credit Pl", "Video", bob.ID, []string{movOK.ID})
	bobPubPl, _ := repo.CreatePlaylist(ctx, "Bob Public Credit Pl", "Video", bob.ID, []string{movOK.ID})
	_ = userRepo.SetServerConfig(ctx, "item_visibility_"+guid.Normalize(bobPubPl.ID), `{"IsPublic":true}`)
	_ = repo.ReplaceItemPeople(ctx, bobPrivPl.ID, []sqlite.PersonInput{{Name: "Playlist Star", Type: "Actor"}})
	_ = repo.ReplaceItemPeople(ctx, bobPubPl.ID, []sqlite.PersonInput{{Name: "Playlist Star", Type: "Actor"}})
	var starID string
	_ = store.Reader.QueryRowContext(ctx, `SELECT id FROM people WHERE LOWER(name) = 'playlist star'`).Scan(&starID)

	creditsRec := reqAs(scopedAC, "127.0.0.1:45000", http.MethodGet, "/Persons/"+starID+"/Credits")
	if creditsRec.Code != http.StatusOK {
		t.Fatalf("PersonCredits status=%d", creditsRec.Code)
	}
	var credits dto.QueryResult[dto.BaseItemDto]
	_ = json.Unmarshal(creditsRec.Body.Bytes(), &credits)
	if credits.TotalRecordCount != 1 || len(credits.Items) != 1 || guid.Normalize(credits.Items[0].Id) != guid.Normalize(bobPubPl.ID) {
		t.Fatalf("expected PersonCredits for scoped user to return only BobPublic, got %+v", credits)
	}
}

