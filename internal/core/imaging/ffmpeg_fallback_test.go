package imaging

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func makeTestJPEGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func writeFakeFFmpegJPEGScript(t *testing.T, dir, outJPEGPath, argsLogPath string, exitCode int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell mock ffmpeg script requires unix")
	}
	scriptPath := filepath.Join(dir, "fake-ffmpeg.sh")
	var body string
	if exitCode != 0 {
		body = "#!/bin/sh\necho 'mock decode failure' >&2\nexit " + string(rune('0'+exitCode)) + "\n"
	} else {
		body = "#!/bin/sh\n"
		if argsLogPath != "" {
			body += "printf '%s\\n' \"$*\" > '" + argsLogPath + "'\n"
		}
		if outJPEGPath != "" {
			body += "cat '" + outJPEGPath + "'\n"
		}
		body += "exit 0\n"
	}
	if err := os.WriteFile(scriptPath, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg script: %v", err)
	}
	return scriptPath
}

func TestIsFFmpegFallbackImage(t *testing.T) {
	heicMagic := append([]byte{0, 0, 0, 24}, []byte("ftypheic0000")...)
	avifMagic := append([]byte{0, 0, 0, 24}, []byte("ftypavif0000")...)
	mp4Magic := append([]byte{0, 0, 0, 24}, []byte("ftypisom0000")...)

	cases := []struct {
		name string
		path string
		ct   string
		data []byte
		want bool
	}{
		{"heic ext", "/photos/IMG_001.HEIC", "", nil, true},
		{"heif ext", "/photos/IMG_002.heif", "", nil, true},
		{"avif ext", "/photos/IMG_003.avif", "", nil, true},
		{"heic ct", "/photos/noext", "image/heic", nil, true},
		{"heif ct", "/photos/noext", "image/heif; charset=binary", nil, true},
		{"avif ct", "/photos/noext", "image/avif", nil, true},
		{"heic magic", "/photos/noext", "", heicMagic, true},
		{"avif magic", "/photos/noext", "", avifMagic, true},
		{"jpeg", "/photos/a.jpg", "image/jpeg", []byte{0xFF, 0xD8, 0xFF}, false},
		{"mp4 magic", "/videos/a.mp4", "video/mp4", mp4Magic, false},
		{"short data", "", "", []byte("abc"), false},
	}
	for _, tc := range cases {
		if got := IsFFmpegFallbackImage(tc.path, tc.ct, tc.data); got != tc.want {
			t.Errorf("%s: IsFFmpegFallbackImage=%v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTranscodeToJPEG_AndServiceHEICFallback(t *testing.T) {
	tmp := t.TempDir()
	sampleJPEG := makeTestJPEGBytes(t, 200, 120)
	sampleJPEGPath := filepath.Join(tmp, "out.jpg")
	if err := os.WriteFile(sampleJPEGPath, sampleJPEG, 0o600); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(tmp, "args.txt")
	fakeFFmpeg := writeFakeFFmpegJPEGScript(t, tmp, sampleJPEGPath, argsLog, 0)

	t.Cleanup(func() { SetFFmpegPath("") })
	SetFFmpegPath(fakeFFmpeg)

	// Create synthetic .heic, .heif, .avif files (valid ISOBMFF ftyp header, unreadable by stdlib image.Decode)
	heicPath := filepath.Join(tmp, "photo.heic")
	heifPath := filepath.Join(tmp, "photo.heif")
	avifPath := filepath.Join(tmp, "photo.avif")
	if err := os.WriteFile(heicPath, append([]byte{0, 0, 0, 24}, []byte("ftypheic0000")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(heifPath, append([]byte{0, 0, 0, 24}, []byte("ftypheif0000")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(avifPath, append([]byte{0, 0, 0, 24}, []byte("ftypavif0000")...), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Direct TranscodeToJPEG verifies exact FFmpeg flags.
	out, err := TranscodeToJPEG(context.Background(), heicPath)
	if err != nil {
		t.Fatalf("TranscodeToJPEG failed: %v", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 200 || cfg.Height != 120 {
		t.Fatalf("decoded JPEG config=(%dx%d, %v), want 200x120", cfg.Width, cfg.Height, err)
	}
	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	argLine := string(rawArgs)
	for _, flag := range []string{"-protocol_whitelist file", "-i " + heicPath, "-frames:v 1", "-pix_fmt yuvj420p", "-q:v 2", "-f image2pipe", "-vcodec mjpeg", "-"} {
		if !strings.Contains(argLine, flag) {
			t.Errorf("expected ffmpeg args %q to contain %q", argLine, flag)
		}
	}

	// 2. Service GetImage (original) and GetImageWithOptions (resized + disk cache) for HEIC/HEIF/AVIF.
	store, err := sqlite.Open(filepath.Join(tmp, "img.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := sqlite.NewLibraryRepo(store)
	ctx := context.Background()

	svc := New(repo).WithCacheDir(filepath.Join(tmp, "cache")).WithFFmpegPath(fakeFFmpeg).WithMaxConcurrency(2)

	for _, tc := range []struct {
		id   string
		path string
	}{
		{"item-heic", heicPath},
		{"item-heif", heifPath},
		{"item-avif", avifPath},
	} {
		if err := repo.UpsertImage(ctx, &sqlite.ImageRecord{
			ItemID:     tc.id,
			ImageType:  "Primary",
			ImageIndex: 0,
			Path:       tc.path,
			Tag:        "tag-" + tc.id,
		}); err != nil {
			t.Fatal(err)
		}

		// Original request -> transcoded to JPEG so browsers can render it and persisted in disk cache
		origPayload, err := svc.GetImage(ctx, tc.id, "Primary", 0)
		if err != nil {
			t.Fatalf("%s GetImage: %v", tc.id, err)
		}
		if origPayload.ContentType != "image/jpeg" {
			t.Errorf("%s orig ContentType=%q, want image/jpeg", tc.id, origPayload.ContentType)
		}

		// Resized request -> transcoded + resized to 100x60 JPEG and cached
		resizedPayload, err := svc.GetImageWithOptions(ctx, tc.id, "Primary", 0, Options{MaxWidth: 100})
		if err != nil {
			t.Fatalf("%s GetImageWithOptions: %v", tc.id, err)
		}
		if resizedPayload.ContentType != "image/jpeg" {
			t.Errorf("%s resized ContentType=%q, want image/jpeg", tc.id, resizedPayload.ContentType)
		}
		rcfg, err := jpeg.DecodeConfig(bytes.NewReader(resizedPayload.Data))
		if err != nil || rcfg.Width != 100 || rcfg.Height != 60 {
			t.Errorf("%s resized dims=(%dx%d, %v), want 100x60", tc.id, rcfg.Width, rcfg.Height, err)
		}
	}

	// 3. Second original-size GetImage must hit disk cache without invoking FFmpeg again
	failFFmpeg := writeFakeFFmpegJPEGScript(t, t.TempDir(), "", "", 1)
	SetFFmpegPath(failFFmpeg)
	cachedOrig, err := svc.GetImage(ctx, "item-heic", "Primary", 0)
	if err != nil {
		t.Fatalf("expected original HEIC fallback disk cache hit, got err: %v", err)
	}
	if cachedOrig.ContentType != "image/jpeg" || len(cachedOrig.Data) == 0 {
		t.Fatalf("unexpected cached original HEIC payload: ct=%q len=%d", cachedOrig.ContentType, len(cachedOrig.Data))
	}

	// 4. Non-HEIC extension with HEIC magic bytes populates & hits the inside-singleflight disk cache
	magicPath := filepath.Join(tmp, "photo.bin")
	if err := os.WriteFile(magicPath, append([]byte{0, 0, 0, 24}, []byte("ftypheic0000")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertImage(ctx, &sqlite.ImageRecord{
		ItemID:     "item-magic",
		ImageType:  "Primary",
		ImageIndex: 0,
		Path:       magicPath,
		Tag:        "tag-magic",
	}); err != nil {
		t.Fatal(err)
	}
	SetFFmpegPath(fakeFFmpeg)
	if _, err := svc.GetImage(ctx, "item-magic", "Primary", 0); err != nil {
		t.Fatalf("magic-byte HEIC GetImage: %v", err)
	}
	SetFFmpegPath(failFFmpeg)
	if cachedMagic, err := svc.GetImage(ctx, "item-magic", "Primary", 0); err != nil || cachedMagic.ContentType != "image/jpeg" {
		t.Fatalf("expected magic-byte HEIC disk cache hit, got (%v, %v)", cachedMagic, err)
	}
}

func TestTranscodeToJPEG_ErrorCases(t *testing.T) {
	tmp := t.TempDir()
	t.Cleanup(func() { SetFFmpegPath("") })

	// Empty path
	if _, err := TranscodeToJPEG(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty path")
	}

	// FFmpeg exits non-zero
	failFFmpeg := writeFakeFFmpegJPEGScript(t, tmp, "", "", 1)
	SetFFmpegPath(failFFmpeg)
	heicPath := filepath.Join(tmp, "bad.heic")
	_ = os.WriteFile(heicPath, append([]byte{0, 0, 0, 24}, []byte("ftypheic0000")...), 0o600)
	if _, err := TranscodeToJPEG(context.Background(), heicPath); err == nil {
		t.Fatal("expected error when ffmpeg exits non-zero")
	}

	// FFmpeg produces empty output
	emptyFFmpeg := writeFakeFFmpegJPEGScript(t, tmp, "", "", 0)
	SetFFmpegPath(emptyFFmpeg)
	if _, err := TranscodeToJPEG(context.Background(), heicPath); err == nil {
		t.Fatal("expected error when ffmpeg produces empty output")
	}

	// FFmpeg produces invalid JPEG bytes
	corruptPath := filepath.Join(tmp, "corrupt.bin")
	_ = os.WriteFile(corruptPath, []byte("not-a-jpeg"), 0o600)
	corruptFFmpeg := writeFakeFFmpegJPEGScript(t, tmp, corruptPath, "", 0)
	SetFFmpegPath(corruptFFmpeg)
	if _, err := TranscodeToJPEG(context.Background(), heicPath); err == nil {
		t.Fatal("expected error when ffmpeg produces invalid JPEG")
	}

	// Service.GetImage & GetImageWithOptions propagate FFmpeg fallback errors
	store, err := sqlite.Open(filepath.Join(tmp, "err.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := sqlite.NewLibraryRepo(store)
	ctx := context.Background()
	_ = repo.UpsertImage(ctx, &sqlite.ImageRecord{
		ItemID:     "bad-heic",
		ImageType:  "Primary",
		ImageIndex: 0,
		Path:       heicPath,
		Tag:        "t1",
	})
	svc := New(repo).WithCacheDir(filepath.Join(tmp, "cache")).WithFFmpegPath(failFFmpeg)
	if _, err := svc.GetImage(ctx, "bad-heic", "Primary", 0); err == nil {
		t.Fatal("expected Service.GetImage error when ffmpeg fails on HEIC")
	}
	if _, err := svc.GetImageWithOptions(ctx, "bad-heic", "Primary", 0, Options{MaxWidth: 100}); err == nil {
		t.Fatal("expected Service.GetImageWithOptions error when ffmpeg fails on HEIC")
	}
}
