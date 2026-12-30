package hls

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

func TestHLSMasterPlaylistEmitsSourceCodecOnVideoCopy(t *testing.T) {
	tmp := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmp, "hls_hevc_copy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	repo := sqlite.NewLibraryRepo(st)
	userRepo := sqlite.NewUserRepo(st)
	cfg := config.Default(tmp)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()

	lib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	mkvPath := filepath.Join(tmp, "hevc_bluray.mkv")
	if err := os.WriteFile(mkvPath, []byte("fake-mkv"), 0o644); err != nil {
		t.Fatal(err)
	}

	item := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID,
		Type: "Movie", MediaType: "Video", Name: "HEVC Movie", Path: mkvPath,
	}
	if err := repo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceMediaSourcesAndStreams(ctx, item.ID, []sqlite.MediaSourceRecord{{
		ID: "ms-hevc-1", ItemID: item.ID, Name: "hevc_bluray.mkv", Path: mkvPath, Container: "mkv",
		Streams: []sqlite.MediaStreamRecord{
			{StreamIndex: 0, StreamType: "Video", Codec: "hvc1", Width: 1920, Height: 1080},
			{StreamIndex: 1, StreamType: "Audio", Codec: "ac3", Channels: 6},
			{StreamIndex: 2, StreamType: "Subtitle", Codec: "subrip"},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	admin := &sqlite.UserRecord{
		ID: guid.New(), Name: "admin", IsAdmin: true,
		Policy: sqlite.DefaultUserPolicy(true), Config: sqlite.DefaultUserConfig(),
	}
	if err := userRepo.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}

	h := New(repo, mgr, cfg)
	h.SetUserRepo(userRepo)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	// 1. DirectStream VideoCodec=copy on hvc1 source -> emits HEVC CODECS and HLS v7
	req := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/master.m3u8?MediaSourceId=ms-hevc-1&VideoCodec=copy&SegmentContainer=m4s", nil)
	req = req.WithContext(middleware.WithAuthContext(req.Context(), &middleware.AuthContext{User: admin}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("master.m3u8 expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "#EXT-X-VERSION:7") {
		t.Fatalf("expected #EXT-X-VERSION:7 for m4s fMP4, got:\n%s", body)
	}
	if !strings.Contains(body, `CODECS="hvc1.1.6.L120.90,mp4a.40.2"`) {
		t.Fatalf("expected HEVC CODECS attribute when VideoCodec=copy on hvc1 source, got:\n%s", body)
	}

	// 2. Subtitle burn-in (SubtitleMethod=Encode) overrides VideoCodec=copy to H.264 -> CODECS must be avc1, not hvc1
	reqBurn := httptest.NewRequest(http.MethodGet, "/Videos/"+item.ID+"/master.m3u8?MediaSourceId=ms-hevc-1&VideoCodec=copy&SubtitleStreamIndex=2&SubtitleMethod=Encode", nil)
	reqBurn = reqBurn.WithContext(middleware.WithAuthContext(reqBurn.Context(), &middleware.AuthContext{User: admin}))
	recBurn := httptest.NewRecorder()
	mux.ServeHTTP(recBurn, reqBurn)
	if recBurn.Code != http.StatusOK {
		t.Fatalf("burn-in master.m3u8 expected 200, got %d body=%s", recBurn.Code, recBurn.Body.String())
	}
	if !strings.Contains(recBurn.Body.String(), `CODECS="avc1.640028,mp4a.40.2"`) {
		t.Fatalf("expected H.264 CODECS during SubtitleMethod=Encode burn-in, got:\n%s", recBurn.Body.String())
	}
}
