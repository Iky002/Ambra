package dlna

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func TestDLNAModeScopedTokensBoundedSemaphoreAndSharedRangeSlot(t *testing.T) {
	tmp := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmp, "dlna.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	libDir := filepath.Join(tmp, "media")
	_ = os.MkdirAll(libDir, 0o755)
	vidPath := filepath.Join(libDir, "sample.avi")
	_ = os.WriteFile(vidPath, []byte("0123456789abcdefghijklmnopqrstuvwxyz"), 0o644)

	ctx := context.Background()
	libRepo := sqlite.NewLibraryRepo(store)
	lib, err := libRepo.CreateLibrary(ctx, "Movies", "movies", []string{libDir})
	if err != nil {
		t.Fatal(err)
	}
	item := &sqlite.ItemRecord{
		LibraryID: lib.ID,
		Type:      "Movie",
		MediaType: "Video",
		Name:      "Sample AVI",
		Path:      vidPath,
		Container: "avi",
	}
	if err := libRepo.UpsertItem(ctx, item); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(tmp)
	cfg.EnableDLNA = true
	h := New(cfg, libRepo, store)
	mgr := transcode.NewManager(cfg, transcode.WithCapabilities(transcode.SoftwareOnlyCapabilities()))
	defer mgr.Close()
	h.SetTranscodeManager(mgr)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, AuthFuncs{})

	exp := time.Now().UTC().Add(time.Hour).Unix()
	expStr := strconv.FormatInt(exp, 10)

	// 1. Direct token cannot be upgraded to transcode=1.
	directSig := h.signStreamToken(item.ID, exp)
	req := httptest.NewRequest(http.MethodGet, "/Dlna/srv-1/stream/"+item.ID+"?exp="+expStr+"&sig="+directSig+"&transcode=1", nil)
	req.RemoteAddr = "192.168.1.50:12345"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when direct token used with transcode=1, got %d", rec.Code)
	}

	// 2. Bounded transcodeSem enforces concurrency even when SimultaneousStreamLimit == 0.
	cfg.SimultaneousStreamLimit = 0
	for i := 0; i < cap(h.transcodeSem); i++ {
		h.transcodeSem <- struct{}{}
	}
	tcSig := h.signStreamTokenForMode(item.ID, exp, true)
	reqSat := httptest.NewRequest(http.MethodGet, "/Dlna/srv-1/stream/"+item.ID+"?exp="+expStr+"&sig="+tcSig+"&transcode=1", nil)
	reqSat.RemoteAddr = "192.168.1.50:12345"
	recSat := httptest.NewRecorder()
	mux.ServeHTTP(recSat, reqSat)
	if recSat.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when transcodeSem saturated, got %d", recSat.Code)
	}
	for i := 0; i < cap(h.transcodeSem); i++ {
		<-h.transcodeSem
	}

	// 3. Overlapping direct Range requests from the same LAN IP share 1 SimultaneousStreamLimit slot.
	cfg.SimultaneousStreamLimit = 1
	r1 := httptest.NewRequest(http.MethodGet, "/Dlna/srv-1/stream/"+item.ID+"?exp="+expStr+"&sig="+directSig, nil)
	r1.RemoteAddr = "192.168.1.50:12345"
	rel1, ok1 := h.acquireDLNAStreamSlot(r1, item.ID, false)
	if !ok1 {
		t.Fatal("expected first direct slot acquisition to succeed")
	}
	defer rel1()

	r2 := httptest.NewRequest(http.MethodGet, "/Dlna/srv-1/stream/"+item.ID+"?exp="+expStr+"&sig="+directSig, nil)
	r2.RemoteAddr = "192.168.1.50:54321"
	rel2, ok2 := h.acquireDLNAStreamSlot(r2, item.ID, false)
	if !ok2 {
		t.Fatal("expected overlapping Range request from same LAN IP & item to share 1 slot")
	}
	rel2()

	rOther := httptest.NewRequest(http.MethodGet, "/Dlna/srv-1/stream/"+item.ID+"?exp="+expStr+"&sig="+directSig, nil)
	rOther.RemoteAddr = "192.168.1.99:54321"
	if rel3, ok3 := h.acquireDLNAStreamSlot(rOther, item.ID, false); ok3 {
		rel3()
		t.Fatal("expected different LAN IP to be blocked when SimultaneousStreamLimit=1 is occupied")
	}
}

func TestBuildDLNAFFmpegArgsHWAccelerationAndFallback(t *testing.T) {
	join := func(args []string) string {
		out := ""
		for i, a := range args {
			if i > 0 {
				out += " "
			}
			out += a
		}
		return out
	}
	contains := func(haystack, needle string) bool {
		return len(needle) == 0 || (len(haystack) >= len(needle) && func() bool {
			for i := 0; i <= len(haystack)-len(needle); i++ {
				if haystack[i:i+len(needle)] == needle {
					return true
				}
			}
			return false
		}())
	}

	// 1. nil capabilities -> software libx264 fallback
	sw := join(buildDLNAFFmpegArgs("/media/movie.mkv", false, nil))
	if !contains(sw, "-c:v libx264 -preset veryfast -pix_fmt yuv420p") {
		t.Fatalf("expected libx264 fallback, got: %s", sw)
	}

	// 2. Audio ignores HW capabilities
	aud := join(buildDLNAFFmpegArgs("/media/song.flac", true, &transcode.HWCapabilities{PreferredH264Encoder: "h264_nvenc"}))
	if !contains(aud, "-vn -c:a libmp3lame") || contains(aud, "nvenc") {
		t.Fatalf("expected audio-only mp3 args, got: %s", aud)
	}

	// 3. VAAPI hardware acceleration (with and without scale_vaapi)
	vaapi := join(buildDLNAFFmpegArgs("/media/movie.mkv", false, &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		VAAPIDevice:          "/dev/dri/renderD129",
	}))
	if !contains(vaapi, "-vaapi_device /dev/dri/renderD129") || !contains(vaapi, "-hwaccel_output_format vaapi") || !contains(vaapi, "-c:v h264_vaapi") || !contains(vaapi, "-vf format=nv12|vaapi,hwupload,scale_vaapi=format=nv12") {
		t.Fatalf("expected VAAPI args with 8-bit surface normalization, got: %s", vaapi)
	}
	vaapiNoScale := join(buildDLNAFFmpegArgs("/media/movie.mkv", false, &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		Filters:              map[string]bool{"other": true},
	}))
	if !contains(vaapiNoScale, "-vf format=nv12|vaapi,hwupload") || contains(vaapiNoScale, "scale_vaapi") {
		t.Fatalf("expected VAAPI args without scale_vaapi when filter unavailable, got: %s", vaapiNoScale)
	}

	// 4. NVENC hardware acceleration (and HTTP input)
	nvenc := join(buildDLNAFFmpegArgs("http://127.0.0.1:8080/live.ts", false, &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_nvenc",
	}))
	if !contains(nvenc, "-hwaccel cuda -hwaccel_output_format cuda") || !contains(nvenc, "-c:v h264_nvenc -preset p4") || !contains(nvenc, "-vf scale_cuda=format=nv12") || !contains(nvenc, "-max_redirects 0") {
		t.Fatalf("expected NVENC + HTTP + scale_cuda args, got: %s", nvenc)
	}

	// 5. QSV (vpp_qsv and scale_qsv), VideoToolbox, RKMPP, and AMF/default hardware encoders
	qsv := join(buildDLNAFFmpegArgs("/media/m.mkv", false, &transcode.HWCapabilities{PreferredH264Encoder: "h264_qsv"}))
	if !contains(qsv, "-hwaccel qsv -hwaccel_output_format qsv") || !contains(qsv, "-c:v h264_qsv") || !contains(qsv, "-vf vpp_qsv=format=nv12") {
		t.Fatalf("expected QSV args with vpp_qsv=format=nv12, got: %s", qsv)
	}
	qsvScale := join(buildDLNAFFmpegArgs("/media/m.mkv", false, &transcode.HWCapabilities{
		PreferredH264Encoder: "h264_qsv",
		Filters:              map[string]bool{"scale_qsv": true},
	}))
	if !contains(qsvScale, "-vf scale_qsv=format=nv12") {
		t.Fatalf("expected QSV args with scale_qsv=format=nv12, got: %s", qsvScale)
	}
	vt := join(buildDLNAFFmpegArgs("/media/m.mkv", false, &transcode.HWCapabilities{PreferredH264Encoder: "h264_videotoolbox"}))
	if !contains(vt, "-hwaccel videotoolbox") || !contains(vt, "-c:v h264_videotoolbox -pix_fmt yuv420p") {
		t.Fatalf("expected VideoToolbox args, got: %s", vt)
	}
	rkmpp := join(buildDLNAFFmpegArgs("/media/m.mkv", false, &transcode.HWCapabilities{PreferredH264Encoder: "h264_rkmpp"}))
	if !contains(rkmpp, "-hwaccel rkmpp -hwaccel_output_format drm_prime") || !contains(rkmpp, "-c:v h264_rkmpp") {
		t.Fatalf("expected RKMPP args, got: %s", rkmpp)
	}
	amf := join(buildDLNAFFmpegArgs("/media/m.mkv", false, &transcode.HWCapabilities{PreferredH264Encoder: "h264_amf"}))
	if !contains(amf, "-c:v h264_amf -pix_fmt yuv420p") {
		t.Fatalf("expected AMF args, got: %s", amf)
	}
}

func TestStreamDLNATranscodeHWFallbackAnd502(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.EnableDLNA = true
	h := New(cfg, nil, nil)
	h.SetHWCapabilities(&transcode.HWCapabilities{
		PreferredH264Encoder: "h264_vaapi",
		VAAPIDevice:          "/dev/dri/renderD128",
	})

	mediaFile := filepath.Join(tmp, "video10bit.mkv")
	if err := os.WriteFile(mediaFile, []byte("FAKE10BIT"), 0o644); err != nil {
		t.Fatal(err)
	}
	item := &sqlite.ItemRecord{ID: guid.New(), Type: "Movie", MediaType: "Video", Path: mediaFile}

	// 1. HW ffmpeg fails before outputting bytes -> automatically retries with libx264 and streams 200.
	mockFallback := filepath.Join(tmp, "mock-dlna-fallback.sh")
	scriptFallback := `#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "h264_vaapi" ]; then
    exit 1
  fi
done
printf 'DLNA-SW-MPEGTS-DATA'
`
	if err := os.WriteFile(mockFallback, []byte(scriptFallback), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = mockFallback

	req := httptest.NewRequest(http.MethodGet, "/Dlna/test/stream/"+item.ID, nil)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	h.streamDLNATranscode(rec, req, item, mediaFile, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "DLNA-SW-MPEGTS-DATA" {
		t.Fatalf("expected 200 with SW fallback bytes, got %d body=%q", rec.Code, rec.Body.String())
	}

	// 2. Both HW and SW ffmpeg fail before producing bytes -> returns 502 Bad Gateway.
	mockFail := filepath.Join(tmp, "mock-dlna-fail.sh")
	if err := os.WriteFile(mockFail, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = mockFail

	recFail := httptest.NewRecorder()
	h.streamDLNATranscode(recFail, req, item, mediaFile, nil)
	if recFail.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when both HW and SW fail before output, got %d body=%q", recFail.Code, recFail.Body.String())
	}

	// 3. FFmpeg exits 0 with empty stdout (EOF without bytes) -> returns 502 Bad Gateway.
	mockEmpty := filepath.Join(tmp, "mock-dlna-empty.sh")
	if err := os.WriteFile(mockEmpty, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.FFmpegPath = mockEmpty

	recEmpty := httptest.NewRecorder()
	h.streamDLNATranscode(recEmpty, req, item, mediaFile, nil)
	if recEmpty.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on empty stdout EOF, got %d", recEmpty.Code)
	}
}
