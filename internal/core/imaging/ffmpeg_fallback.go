package imaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"strings"
)

// IsFFmpegFallbackImage reports whether the image path, content type, or magic bytes
// correspond to a format (HEIC/HEIF/AVIF) that Go's stdlib image.Decode cannot decode
// natively and should be transcoded to JPEG via FFmpeg.
func IsFFmpegFallbackImage(path, contentType string, data []byte) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".heic", ".heif", ".avif":
		return true
	}
	baseCT := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch baseCT {
	case "image/heic", "image/heif", "image/avif":
		return true
	}
	return isISOBMFFImageMagic(data)
}

func isISOBMFFImageMagic(data []byte) bool {
	if len(data) < 12 || string(data[4:8]) != "ftyp" {
		return false
	}
	switch string(data[8:12]) {
	case "heic", "heix", "hevc", "hevx", "heif", "mif1", "msf1", "avif", "avis":
		return true
	default:
		return false
	}
}

// TranscodeToJPEG invokes FFmpeg to decode a single frame from path (e.g., HEIC/HEIF/AVIF)
// and emit a browser-compatible JPEG preview.
func TranscodeToJPEG(ctx context.Context, path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("imaging: empty path for ffmpeg fallback")
	}
	ffmpegBin, err := resolveFFmpegBinary()
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tCtx, cancel := context.WithTimeout(ctx, webpDecodeTimeout)
	defer cancel()

	cmd := exec.CommandContext(
		tCtx,
		ffmpegBin,
		"-nostdin",
		"-hide_banner",
		"-loglevel", "error",
		"-protocol_whitelist", "file",
		"-i", path,
		"-frames:v", "1",
		"-pix_fmt", "yuvj420p",
		"-q:v", "2",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"-",
	)
	stdout := &boundedStdoutBuffer{
		maxBytes: maxWebPIntermediatePNGBytes,
		cancel:   cancel,
	}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if stdout.exceeded {
		return nil, fmt.Errorf("imaging: ffmpeg jpeg output exceeds %d bytes", maxWebPIntermediatePNGBytes)
	}
	if runErr != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("imaging: ffmpeg jpeg fallback failed (%s): %w", errMsg, runErr)
		}
		return nil, fmt.Errorf("imaging: ffmpeg jpeg fallback failed: %w", runErr)
	}

	jpegBytes := stdout.buf.Bytes()
	if len(jpegBytes) == 0 {
		return nil, errors.New("imaging: ffmpeg jpeg fallback produced empty output")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegBytes))
	if err != nil {
		return nil, fmt.Errorf("imaging: decode ffmpeg jpeg config: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxSourcePixels {
		return nil, fmt.Errorf("imaging: ffmpeg jpeg dimensions %dx%d exceed safety limit", cfg.Width, cfg.Height)
	}
	return jpegBytes, nil
}
