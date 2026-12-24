package audio

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestAudioBookPhotoRejectionFMP4Version7StartTimeShiftFFmpeg502AndLogRedaction(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.LocalNetworkSubnets = []string{"203.0.113.0/24"}
	st, err := sqlite.Open(filepath.Join(tmp, "audio_hardening.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	lib, err := libRepo.CreateLibrary(ctx, "Mixed", "music", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}

	bookPath := filepath.Join(tmp, "novel.epub")
	photoPath := filepath.Join(tmp, "pic.jpg")
	songPath := filepath.Join(tmp, "track.flac")
	for _, f := range []string{bookPath, photoPath, songPath} {
		if err := os.WriteFile(f, []byte("MEDIA-BYTES"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rtTicks := int64(120 * 10_000_000) // 120s
	bookItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Book", MediaType: "Book", Name: "Novel", Path: bookPath}
	photoItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Photo", MediaType: "Photo", Name: "Pic", Path: photoPath}
	songItem := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Audio", MediaType: "Audio", Name: "Track", Path: songPath, RuntimeTicks: &rtTicks}
	for _, it := range []*sqlite.ItemRecord{bookItem, photoItem, songItem} {
		if err := libRepo.UpsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}

	adminUser := &sqlite.UserRecord{ID: guid.New(), Name: "adm", IsAdmin: true, Policy: sqlite.DefaultUserPolicy(true)}
	if err := userRepo.CreateUser(ctx, adminUser); err != nil {
		t.Fatal(err)
	}

	mgr := transcode.NewManager(cfg)
	h := New(libRepo, cfg)
	h.SetUserRepo(userRepo)
	h.SetTranscodeManager(mgr)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. Book and Photo rejected in handleUniversal (403).
	for _, id := range []string{bookItem.ID, photoItem.ID} {
		req := httptest.NewRequest(http.MethodGet, "/Audio/"+id+"/universal", nil)
		req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: adminUser}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for Book/Photo item %s in /universal, got %d: %s", id, rec.Code, rec.Body.String())
		}
	}

	// 2. fMP4 audio HLS master and media playlists emit #EXT-X-VERSION:7, and StartTimeTicks > 0 reduces media segments.
	reqMaster := httptest.NewRequest(http.MethodGet, "/Audio/"+songItem.ID+"/master.m3u8?PlaySessionId=ps-fmp4&SegmentContainer=mp4", nil)
	reqMaster = reqMaster.WithContext(middleware.WithAuthContext(reqMaster.Context(), &middleware.AuthContext{User: adminUser}))
	recMaster := httptest.NewRecorder()
	mux.ServeHTTP(recMaster, reqMaster)
	if recMaster.Code != http.StatusOK || !strings.Contains(recMaster.Body.String(), "#EXT-X-VERSION:7") {
		t.Fatalf("expected #EXT-X-VERSION:7 in fMP4 audio master playlist, got %d:\n%s", recMaster.Code, recMaster.Body.String())
	}

	reqMedia0 := httptest.NewRequest(http.MethodGet, "/Audio/"+songItem.ID+"/main.m3u8?PlaySessionId=ps-shift0&SegmentContainer=mp4&SegmentLength=6", nil)
	reqMedia0 = reqMedia0.WithContext(middleware.WithAuthContext(reqMedia0.Context(), &middleware.AuthContext{User: adminUser}))
	recMedia0 := httptest.NewRecorder()
	mux.ServeHTTP(recMedia0, reqMedia0)
	if recMedia0.Code != http.StatusOK || !strings.Contains(recMedia0.Body.String(), "#EXT-X-VERSION:7") {
		t.Fatalf("expected #EXT-X-VERSION:7 in fMP4 audio media playlist, got %d:\n%s", recMedia0.Code, recMedia0.Body.String())
	}

	reqMediaShift := httptest.NewRequest(http.MethodGet, "/Audio/"+songItem.ID+"/main.m3u8?PlaySessionId=ps-shift60&SegmentContainer=mp4&SegmentLength=6&StartTimeTicks=600000000", nil)
	reqMediaShift = reqMediaShift.WithContext(middleware.WithAuthContext(reqMediaShift.Context(), &middleware.AuthContext{User: adminUser}))
	recMediaShift := httptest.NewRecorder()
	mux.ServeHTTP(recMediaShift, reqMediaShift)
	if recMediaShift.Code != http.StatusOK {
		t.Fatalf("shifted audio media playlist status=%d", recMediaShift.Code)
	}
	if c0, cShift := strings.Count(recMedia0.Body.String(), "#EXTINF:"), strings.Count(recMediaShift.Body.String(), "#EXTINF:"); c0 != 20 || cShift != 10 {
		t.Fatalf("expected 20 segments at 0s and 10 segments at 60s shift, got c0=%d cShift=%d", c0, cShift)
	}

	// 3. FFmpeg exiting with 0 stdout bytes returns 502 Bad Gateway instead of 200 OK.
	failFF := filepath.Join(tmp, "fail-ffmpeg.sh")
	if err := os.WriteFile(failFF, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = failFF
	rec502 := httptest.NewRecorder()
	reqTC := httptest.NewRequest(http.MethodGet, "/Audio/"+songItem.ID+"/universal?TranscodingProtocol=http&AudioCodec=mp3", nil)
	reqTC = reqTC.WithContext(middleware.WithAuthContext(reqTC.Context(), &middleware.AuthContext{User: adminUser}))
	h.streamTranscodeAudioWithHeaders(rec502, reqTC, songPath, nil, "mp3", "mp3", 128_000, 0, 2, 48_000)
	if rec502.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when FFmpeg exits with 0 stdout bytes, got %d", rec502.Code)
	}

	// 4. redactAudioLogURL strips credentials, query params, and fragments.
	redacted := redactAudioLogURL("https://user:secretpass@stream.example.com:8443/live/audio.mp3?api_key=TOPSECRET#frag")
	if strings.Contains(redacted, "secretpass") || strings.Contains(redacted, "TOPSECRET") || strings.Contains(redacted, "frag") {
		t.Fatalf("expected credentials/query/fragment redacted, got %q", redacted)
	}
	if redacted != "https://stream.example.com:8443/redacted" {
		t.Fatalf("unexpected redacted URL: %q", redacted)
	}
}
