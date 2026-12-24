package hls

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestHLSRBACAndLiveStreamOwnership(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_rbac.db"))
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

	dirA := filepath.Join(tmp, "a")
	dirB := filepath.Join(tmp, "b")
	_ = os.MkdirAll(dirA, 0o755)
	_ = os.MkdirAll(dirB, 0o755)
	libAllowed, _ := repo.CreateLibrary(ctx, "Allowed", "movies", []string{dirA})
	libForbidden, _ := repo.CreateLibrary(ctx, "Forbidden", "movies", []string{dirB})

	allowedPath := filepath.Join(dirA, "a.mkv")
	forbiddenPath := filepath.Join(dirB, "b.mkv")
	_ = os.WriteFile(allowedPath, []byte("MKV-A"), 0o644)
	_ = os.WriteFile(forbiddenPath, []byte("MKV-B"), 0o644)

	allowedItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libAllowed.ID, ParentID: libAllowed.ID,
		Type: "Movie", MediaType: "Video", Name: "AllowedMovie", Path: allowedPath,
	}
	forbiddenItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: libForbidden.ID, ParentID: libForbidden.ID,
		Type: "Movie", MediaType: "Video", Name: "SecretMovie", Path: forbiddenPath,
	}
	_ = repo.UpsertItem(ctx, allowedItem)
	_ = repo.UpsertItem(ctx, forbiddenItem)
	_ = repo.UpsertMediaSourceAndStreams(ctx, forbiddenItem.ID, sqlite.MediaSourceRecord{
		ID: forbiddenItem.ID, ItemID: forbiddenItem.ID, Path: forbiddenItem.Path, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "h264", Width: 1920, Height: 1080},
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "srt", Language: "eng"},
		},
	})

	polA := sqlite.DefaultUserPolicy(false)
	polA.EnableAllFolders = false
	polA.EnabledFolders = []string{libAllowed.ID}
	polA.EnableVideoPlaybackTranscoding = true
	userA := &sqlite.UserRecord{ID: guid.New(), Name: "userA", Policy: polA, Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, userA)

	userB := &sqlite.UserRecord{ID: guid.New(), Name: "userB", Policy: polA, Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, userB)

	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, admin)

	h := New(repo, mgr, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doReq := func(user *sqlite.UserRecord, method, target string, body []byte) *httptest.ResponseRecorder {
		var r *http.Request
		if body != nil {
			r = httptest.NewRequest(method, target, bytes.NewReader(body))
		} else {
			r = httptest.NewRequest(method, target, nil)
		}
		if user != nil {
			r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: user}))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}

	// Forbidden library item must return 403 on all HLS & LiveStream endpoints.
	for _, path := range []string{
		"/Videos/" + forbiddenItem.ID + "/master.m3u8",
		"/Videos/" + forbiddenItem.ID + "/main.m3u8",
		"/Videos/" + forbiddenItem.ID + "/live.m3u8",
		"/Videos/" + forbiddenItem.ID + "/hls1/main/0.ts",
		"/Videos/" + forbiddenItem.ID + "/" + forbiddenItem.ID + "/Subtitles/2/subtitles.m3u8",
	} {
		rec := doReq(userA, http.MethodGet, path, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s as restricted user: got %d, want 403", path, rec.Code)
		}
	}

	openForbiddenBody, _ := json.Marshal(map[string]any{"ItemId": forbiddenItem.ID})
	if rec := doReq(userA, http.MethodPost, "/LiveStreams/Open", openForbiddenBody); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /LiveStreams/Open forbidden item: got %d, want 403", rec.Code)
	}

	// Allowed library item master.m3u8 succeeds WITHOUT pre-allocating a transcode slot.
	rec := doReq(userA, http.MethodGet, "/Videos/"+allowedItem.ID+"/master.m3u8?DeviceId=devA&PlaySessionId=psA", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET master.m3u8 allowed item: got %d, want 200", rec.Code)
	}
	if len(mgr.ActiveSessions()) != 0 {
		t.Fatalf("expected master.m3u8 not to allocate transcode session, got %d", len(mgr.ActiveSessions()))
	}

	// main.m3u8 registers the session with UserID.
	rec = doReq(userA, http.MethodGet, "/Videos/"+allowedItem.ID+"/main.m3u8?DeviceId=devA&PlaySessionId=psA", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET main.m3u8 allowed item: got %d, want 200", rec.Code)
	}
	if len(mgr.ActiveSessions()) != 1 {
		t.Fatalf("expected 1 active session after main.m3u8, got %d", len(mgr.ActiveSessions()))
	}

	// userB cannot kill userA's active encoding.
	_ = doReq(userB, http.MethodDelete, "/Videos/ActiveEncodings?DeviceId=devA&PlaySessionId=psA", nil)
	if len(mgr.ActiveSessions()) != 1 {
		t.Fatalf("userB should not be able to kill userA's session")
	}
	// userA can kill own active encoding.
	_ = doReq(userA, http.MethodDelete, "/Videos/ActiveEncodings?DeviceId=devA&PlaySessionId=psA", nil)
	if len(mgr.ActiveSessions()) != 0 {
		t.Fatalf("userA should be able to kill own session")
	}

	// LiveStream ownership checks.
	openAllowedBody, _ := json.Marshal(map[string]any{"ItemId": allowedItem.ID, "PlaySessionId": "ls-ps-1"})
	openRec := doReq(userA, http.MethodPost, "/LiveStreams/Open", openAllowedBody)
	if openRec.Code != http.StatusOK {
		t.Fatalf("POST /LiveStreams/Open allowed: got %d", openRec.Code)
	}
	var openResp struct {
		LiveStreamId string `json:"LiveStreamId"`
	}
	_ = json.Unmarshal(openRec.Body.Bytes(), &openResp)
	if openResp.LiveStreamId == "" {
		t.Fatalf("expected non-empty LiveStreamId")
	}

	// userB gets 403 on MediaInfo and Close.
	if rec := doReq(userB, http.MethodPost, "/LiveStreams/MediaInfo?LiveStreamId="+openResp.LiveStreamId, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("userB MediaInfo: got %d, want 403", rec.Code)
	}
	if rec := doReq(userB, http.MethodPost, "/LiveStreams/Close?LiveStreamId="+openResp.LiveStreamId, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("userB Close: got %d, want 403", rec.Code)
	}
	// Owner gets 200 on MediaInfo.
	if rec := doReq(userA, http.MethodPost, "/LiveStreams/MediaInfo?LiveStreamId="+openResp.LiveStreamId, nil); rec.Code != http.StatusOK {
		t.Fatalf("owner MediaInfo: got %d, want 200", rec.Code)
	}
	// Admin can close userA's live stream.
	if rec := doReq(admin, http.MethodPost, "/LiveStreams/Close?LiveStreamId="+openResp.LiveStreamId, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("admin Close: got %d, want 204", rec.Code)
	}
}

func TestBuildSessionParamsSubtitleBurnIn(t *testing.T) {
	tmp := t.TempDir()
	vidFile := filepath.Join(tmp, "movie.mkv")
	assFile := filepath.Join(tmp, "movie.zh.ass")
	_ = os.WriteFile(vidFile, []byte("MKV"), 0o644)
	_ = os.WriteFile(assFile, []byte("[Script Info]\n"), 0o644)
	realAss, _ := filepath.EvalSymlinks(assFile)

	h := New(nil, nil, nil)
	h.allowTestLocalPaths = true
	item := &sqlite.ItemRecord{ID: "item1", Path: vidFile}
	src := &sqlite.MediaSourceRecord{
		ID:   "ms1",
		Path: vidFile,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 3, StreamType: "Subtitle", Codec: "ass", IsExternal: true, Path: assFile},
			{StreamIndex: 4, StreamType: "Subtitle", Codec: "pgssub", IsExternal: false},
		},
	}

	r := httptest.NewRequest(http.MethodGet, "/Videos/item1/master.m3u8?SubtitleStreamIndex=3&SubtitleMethod=Encode", nil)
	r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{
		User: &sqlite.UserRecord{ID: "user-123"},
	}))
	p := h.buildSessionParams(r, item, src, httpx.ParseQuery(r))
	if p.UserID != "user123" {
		t.Fatalf("UserID = %q, want user123", p.UserID)
	}
	if p.SubtitleStreamIndex == nil || *p.SubtitleStreamIndex != 3 {
		t.Fatalf("SubtitleStreamIndex = %v, want 3", p.SubtitleStreamIndex)
	}
	if p.SubtitleMethod != "Encode" || p.SubtitleCodec != "ass" || p.SubtitlePath != filepath.Clean(realAss) {
		t.Fatalf("unexpected subtitle params: %+v", p)
	}

	r2 := httptest.NewRequest(http.MethodGet, "/Videos/item1/master.m3u8?SubtitleStreamIndex=4&SubtitleMethod=Encode", nil)
	p2 := h.buildSessionParams(r2, item, src, httpx.ParseQuery(r2))
	if p2.SubtitleCodec != "pgssub" || p2.SubtitlePath != "" || p2.SubtitleRelativeIndex != 0 {
		t.Fatalf("unexpected embedded subtitle params: %+v", p2)
	}
}

func TestBuildSessionParamsSubtitleRelativeIndexAndBitrate(t *testing.T) {
	tmp := t.TempDir()
	vidFile := filepath.Join(tmp, "movie.mkv")
	srtFile := filepath.Join(tmp, "movie.en.srt")
	_ = os.WriteFile(vidFile, []byte("MKV"), 0o644)
	_ = os.WriteFile(srtFile, []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o644)

	h := New(nil, nil, nil)
	item := &sqlite.ItemRecord{ID: "item1", Path: vidFile}
	src := &sqlite.MediaSourceRecord{
		ID:   "ms1",
		Path: vidFile,
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "h264"},
			{StreamIndex: 1, StreamType: "Audio", Codec: "aac"},
			{StreamIndex: 2, StreamType: "Audio", Codec: "ac3"},
			{StreamIndex: 3, StreamType: "Subtitle", Codec: "srt", IsExternal: true, Path: srtFile},
			{StreamIndex: 4, StreamType: "Subtitle", Codec: "srt", IsExternal: false},
			{StreamIndex: 5, StreamType: "Subtitle", Codec: "ass", IsExternal: false},
		},
	}

	// Embedded subtitle at global index 4 is 0-th embedded subtitle (external index 3 is skipped).
	r0 := httptest.NewRequest(http.MethodGet, "/Videos/item1/master.m3u8?SubtitleStreamIndex=4&SubtitleMethod=Encode&MaxStreamingBitrate=2000000", nil)
	p0 := h.buildSessionParams(r0, item, src, httpx.ParseQuery(r0))
	if p0.SubtitleRelativeIndex != 0 {
		t.Fatalf("SubtitleRelativeIndex for stream 4 = %d, want 0", p0.SubtitleRelativeIndex)
	}
	if p0.VideoBitrate != 2_000_000-192_000 {
		t.Fatalf("VideoBitrate = %d, want %d", p0.VideoBitrate, 2_000_000-192_000)
	}

	// Embedded subtitle at global index 5 is 1-st embedded subtitle.
	r1 := httptest.NewRequest(http.MethodGet, "/Videos/item1/master.m3u8?SubtitleStreamIndex=5&SubtitleMethod=Encode&MaxStreamingBitrate=300000", nil)
	p1 := h.buildSessionParams(r1, item, src, httpx.ParseQuery(r1))
	if p1.SubtitleRelativeIndex != 1 {
		t.Fatalf("SubtitleRelativeIndex for stream 5 = %d, want 1", p1.SubtitleRelativeIndex)
	}
	if p1.VideoBitrate != 256_000 {
		t.Fatalf("VideoBitrate floor = %d, want 256000", p1.VideoBitrate)
	}
}

func TestReadFirstLineURLBlocksMetadataAndLinkLocal(t *testing.T) {
	tmp := t.TempDir()
	blocked := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://169.254.0.1/secret",
		"http://[fe80::1]/stream.mkv",
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://METADATA.GOOGLE.INTERNAL./computeMetadata/v1/",
		"http://127.0.0.1:8096/secret",
		"http://[::1]:8096/secret",
		"http://localhost:8096/secret",
	}
	for _, u := range blocked {
		p := filepath.Join(tmp, "blocked.strm")
		if err := os.WriteFile(p, []byte(u+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := readFirstLineURL(p); got != "" {
			t.Fatalf("readFirstLineURL(%q) = %q, want empty string", u, got)
		}
	}
}

func TestHLSParentalControlEnforcement(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "hls_parental.db"))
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

	lib, _ := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})

	pgItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "PGMovie", OfficialRating: "PG",
		Path: filepath.Join(tmp, "pg.mkv"),
	}
	rItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "RMovie", OfficialRating: "R",
		Path: filepath.Join(tmp, "r.mkv"),
	}
	nsfwItem := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "NSFWMovie", OfficialRating: "PG",
		Path: filepath.Join(tmp, "nsfw.mkv"),
	}
	for _, it := range []*sqlite.ItemRecord{pgItem, rItem, nsfwItem} {
		_ = os.WriteFile(it.Path, []byte("MKV"), 0o644)
		_ = repo.UpsertItem(ctx, it)
	}
	_ = repo.ReplaceItemTaxonomies(ctx, nsfwItem.ID, "tag", []string{"NSFW"})

	maxRating := 7 // PG-13
	kidPolicy := sqlite.DefaultUserPolicy(false)
	kidPolicy.EnableAllFolders = true
	kidPolicy.EnableVideoPlaybackTranscoding = true
	kidPolicy.MaxParentalRating = &maxRating
	kidPolicy.BlockedTags = []string{"NSFW"}
	kid := &sqlite.UserRecord{ID: guid.New(), Name: "kid", Policy: kidPolicy, Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, kid)

	admin := &sqlite.UserRecord{ID: guid.New(), Name: "admin", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig()}
	_ = userRepo.CreateUser(ctx, admin)

	h := New(repo, mgr, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	doReq := func(user *sqlite.UserRecord, method, target string, body []byte) *httptest.ResponseRecorder {
		var r *http.Request
		if body != nil {
			r = httptest.NewRequest(method, target, bytes.NewReader(body))
		} else {
			r = httptest.NewRequest(method, target, nil)
		}
		r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: user}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}

	// Kid gets 403 on R-rated and NSFW-tagged items for master.m3u8, main.m3u8, LiveStreams/Open
	for _, id := range []string{rItem.ID, nsfwItem.ID} {
		for _, path := range []string{
			"/Videos/" + id + "/master.m3u8",
			"/Videos/" + id + "/main.m3u8",
		} {
			if rec := doReq(kid, http.MethodGet, path, nil); rec.Code != http.StatusForbidden {
				t.Fatalf("kid GET %s expected 403, got %d", path, rec.Code)
			}
		}
		openBody, _ := json.Marshal(map[string]any{"ItemId": id})
		if rec := doReq(kid, http.MethodPost, "/LiveStreams/Open", openBody); rec.Code != http.StatusForbidden {
			t.Fatalf("kid LiveStreams/Open for %s expected 403, got %d", id, rec.Code)
		}
	}

	// Kid gets 200 on PG item
	if rec := doReq(kid, http.MethodGet, "/Videos/"+pgItem.ID+"/master.m3u8", nil); rec.Code != http.StatusOK {
		t.Fatalf("kid GET PG master.m3u8 expected 200, got %d", rec.Code)
	}

	// Admin bypasses parental restrictions
	for _, id := range []string{rItem.ID, nsfwItem.ID} {
		if rec := doReq(admin, http.MethodGet, "/Videos/"+id+"/master.m3u8", nil); rec.Code != http.StatusOK {
			t.Fatalf("admin GET %s master.m3u8 expected 200, got %d", id, rec.Code)
		}
	}
}
