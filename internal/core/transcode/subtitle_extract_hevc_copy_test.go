package transcode

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
)

func TestSubtitleExtractTimeoutAndLowOverheadArgs(t *testing.T) {
	if defaultSubtitleExtractTimeout < 5*time.Minute {
		t.Fatalf("defaultSubtitleExtractTimeout = %v, want >= 5m for large Blu-ray MKVs", defaultSubtitleExtractTimeout)
	}

	args := BuildSubtitleExtractArgs("/media/bluray.mkv", 9, "sup", "/tmp/out.sup")
	joined := strings.Join(args, " ")
	for _, want := range []string{"-vn", "-an", "-dn", "-threads 1", "-map 0:9", "-c:s copy"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildSubtitleExtractArgs missing %q in %q", want, joined)
		}
	}
	if idxIn, idxVN := slices.Index(args, "-i"), slices.Index(args, "-vn"); idxIn < 0 || idxVN < idxIn {
		t.Fatalf("expected -vn after -i, got %v", args)
	}
}

func TestBuildFFmpegArgsHEVCCopyFMP4AddsHvc1Tag(t *testing.T) {
	caps := SoftwareOnlyCapabilities()

	hevcFmp4 := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/hevc_movie.mkv",
		VideoCodec:       "copy",
		SourceVideoCodec: "hevc",
		AudioCodec:       "aac",
		AudioBitrate:     192000,
		AudioChannels:    2,
		SegmentContainer: "m4s",
		SegmentDuration:  6,
	}, 0, "/tmp/hls", caps)
	joined := strings.Join(hevcFmp4, " ")
	if !strings.Contains(joined, "-c:v copy") || !strings.Contains(joined, "-tag:v hvc1") {
		t.Fatalf("expected -c:v copy and -tag:v hvc1 for HEVC fMP4 copy, got: %s", joined)
	}

	// TS container or H.264 source should not emit -tag:v hvc1
	hevcTS := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/hevc_movie.mkv",
		VideoCodec:       "copy",
		SourceVideoCodec: "hevc",
		AudioCodec:       "aac",
		AudioBitrate:     192000,
		AudioChannels:    2,
		SegmentContainer: "ts",
		SegmentDuration:  6,
	}, 0, "/tmp/hls", caps)
	if strings.Contains(strings.Join(hevcTS, " "), "-tag:v hvc1") {
		t.Fatalf("unexpected -tag:v hvc1 for ts container: %v", hevcTS)
	}

	h264Fmp4 := BuildFFmpegArgs(SessionParams{
		InputPath:        "/media/h264_movie.mkv",
		VideoCodec:       "copy",
		SourceVideoCodec: "h264",
		AudioCodec:       "aac",
		AudioBitrate:     192000,
		AudioChannels:    2,
		SegmentContainer: "m4s",
		SegmentDuration:  6,
	}, 0, "/tmp/hls", caps)
	if strings.Contains(strings.Join(h264Fmp4, " "), "-tag:v hvc1") {
		t.Fatalf("unexpected -tag:v hvc1 for h264 copy: %v", h264Fmp4)
	}
}

func TestExtractSubtitleAsyncPendingThenReady(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg.sh")
	script := "#!/bin/sh\n" +
		"sleep 0.2\n" +
		"out=\"\"\n" +
		"for arg in \"$@\"; do out=\"$arg\"; done\n" +
		"printf 'PG\\x00\\x00\\x00\\x01' > \"$out\"\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg

	ext := NewExtractor(cfg)
	ctx := context.Background()

	// 1. Short waitTimeout returns pending=true while background FFmpeg keeps running.
	p, pending, err := ext.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-async", "ms-1", 4, "sup", 40*time.Millisecond)
	if err != nil {
		t.Fatalf("ExtractSubtitleAsync unexpected error: %v", err)
	}
	if !pending || p != "" {
		t.Fatalf("expected pending=true and empty path on slow extraction, got pending=%v path=%q", pending, p)
	}

	// 2. Follow-up poll waits on the same singleflight job and returns the extracted cached .sup path.
	p2, pending2, err := ext.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-async", "ms-1", 4, "sup", 3*time.Second)
	if err != nil {
		t.Fatalf("second ExtractSubtitleAsync failed: %v", err)
	}
	if pending2 || p2 == "" {
		t.Fatalf("expected pending=false with valid path, got pending=%v path=%q", pending2, p2)
	}
	raw, err := os.ReadFile(p2)
	if err != nil || !strings.HasPrefix(string(raw), "PG") {
		t.Fatalf("unexpected extracted .sup content: err=%v data=%q", err, raw)
	}

	// 3. Subsequent call hits cache immediately without spawning FFmpeg.
	p3, pending3, err := ext.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-async", "ms-1", 4, "sup", 1*time.Millisecond)
	if err != nil || pending3 || p3 != p2 {
		t.Fatalf("expected immediate cache hit, got path=%q pending=%v err=%v", p3, pending3, err)
	}
}

func TestBuildSubtitleStreamExtractArgs(t *testing.T) {
	args := BuildSubtitleStreamExtractArgs("/media/bluray.mkv", 9)
	joined := strings.Join(args, " ")
	for _, want := range []string{"-vn", "-an", "-dn", "-threads 1", "-map 0:9", "-c:s copy", "-f sup", "pipe:1"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildSubtitleStreamExtractArgs missing %q in %q", want, joined)
		}
	}
	if idxIn, idxVN := slices.Index(args, "-i"), slices.Index(args, "-vn"); idxIn < 0 || idxVN < idxIn {
		t.Fatalf("expected -vn after -i, got %v", args)
	}
}

func TestStreamSubtitlePGSProgressiveSharedAndCached(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	countFile := filepath.Join(tmp, "invocations.txt")
	fakeFFmpeg := filepath.Join(tmp, "fake-ffmpeg-stream.sh")
	script := "#!/bin/sh\n" +
		"echo x >> \"" + countFile + "\"\n" +
		"printf 'PG\\000\\000\\000\\001\\000\\000\\000\\000\\200\\000\\000'\n" +
		"sleep 0.15\n" +
		"printf 'PG\\000\\000\\000\\002\\000\\000\\000\\000\\200\\000\\000'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "movie.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	ext := NewExtractor(cfg)
	ctx := context.Background()

	wantPayload := "PG\x00\x00\x00\x01\x00\x00\x00\x00\x80\x00\x00PG\x00\x00\x00\x02\x00\x00\x00\x00\x80\x00\x00"

	type streamResult struct {
		data          []byte
		firstChunkAt  time.Time
		finishedAt    time.Time
		cachedPath    string
		streamed      bool
		pending       bool
		err           error
	}
	runReader := func() streamResult {
		var r streamResult
		r.cachedPath, r.streamed, r.pending, r.err = ext.StreamSubtitlePGS(
			ctx, mediaFile, nil, false, "item-stream", "ms-1", 4, 256<<20, 3*time.Second,
			func(chunk []byte) error {
				if r.firstChunkAt.IsZero() {
					r.firstChunkAt = time.Now()
				}
				r.data = append(r.data, chunk...)
				return nil
			},
		)
		r.finishedAt = time.Now()
		return r
	}

	resCh := make(chan streamResult, 2)
	go func() { resCh <- runReader() }()
	// Slight stagger so second reader joins the active job while producer is mid-stream
	time.Sleep(20 * time.Millisecond)
	go func() { resCh <- runReader() }()

	r1 := <-resCh
	r2 := <-resCh
	for i, r := range []streamResult{r1, r2} {
		if r.err != nil {
			t.Fatalf("reader %d error: %v", i+1, r.err)
		}
		if r.pending {
			t.Fatalf("reader %d unexpectedly returned pending=true", i+1)
		}
		if !r.streamed {
			t.Fatalf("reader %d expected streamed=true", i+1)
		}
		if string(r.data) != wantPayload {
			t.Fatalf("reader %d payload mismatch: got %x, want %x", i+1, r.data, wantPayload)
		}
		if r.finishedAt.Sub(r.firstChunkAt) < 50*time.Millisecond {
			t.Fatalf("reader %d did not receive first chunk progressively before stream finished (delta=%v)", i+1, r.finishedAt.Sub(r.firstChunkAt))
		}
	}

	// Verify FFmpeg was spawned only once for both concurrent readers
	invRaw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(invRaw)), "\n"); len(lines) != 1 {
		t.Fatalf("expected 1 ffmpeg spawn for concurrent readers, got %d", len(lines))
	}

	// Wait briefly if producer rename is finishing, then verify cache hit without spawning ffmpeg again
	var cachedPath string
	var streamed, pending bool
	for range 20 {
		cachedPath, streamed, pending, err = ext.StreamSubtitlePGS(
			ctx, mediaFile, nil, false, "item-stream", "ms-1", 4, 256<<20, 1*time.Second,
			func(chunk []byte) error {
				t.Fatalf("cache hit must not invoke onChunk")
				return nil
			},
		)
		if err == nil && !streamed && !pending && cachedPath != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil || streamed || pending || cachedPath == "" {
		t.Fatalf("expected cache hit after progressive stream, got path=%q streamed=%v pending=%v err=%v", cachedPath, streamed, pending, err)
	}
	cachedBytes, err := os.ReadFile(cachedPath)
	if err != nil || string(cachedBytes) != wantPayload {
		t.Fatalf("unexpected cached .sup bytes: err=%v got=%x", err, cachedBytes)
	}
}

func TestStreamSubtitlePGSPendingOnSlowFirstByte(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	countFile := filepath.Join(tmp, "invocations.txt")
	fakeFFmpeg := filepath.Join(tmp, "slow-stream.sh")
	script := "#!/bin/sh\n" +
		"echo x >> \"" + countFile + "\"\n" +
		"sleep 0.22\n" +
		"printf 'PG\\000\\000\\000\\011\\000\\000\\000\\000\\200\\000\\000'\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(tmp, "slow.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.FFmpegPath = fakeFFmpeg
	ext := NewExtractor(cfg)
	ctx := context.Background()

	// 1. Short firstByteWait yields pending=true while FFmpeg continues in background
	cachedPath, streamed, pending, err := ext.StreamSubtitlePGS(
		ctx, mediaFile, nil, false, "item-slow", "ms-1", 2, 256<<20, 40*time.Millisecond,
		func(chunk []byte) error { return nil },
	)
	if err != nil || streamed || !pending || cachedPath != "" {
		t.Fatalf("expected pending=true on slow first byte, got path=%q streamed=%v pending=%v err=%v", cachedPath, streamed, pending, err)
	}

	// 2. Follow-up call joins the same producer and receives full payload
	var got []byte
	cachedPath2, streamed2, pending2, err := ext.StreamSubtitlePGS(
		ctx, mediaFile, nil, false, "item-slow", "ms-1", 2, 256<<20, 3*time.Second,
		func(chunk []byte) error {
			got = append(got, chunk...)
			return nil
		},
	)
	if err != nil || pending2 {
		t.Fatalf("follow-up StreamSubtitlePGS failed: err=%v pending=%v", err, pending2)
	}
	if streamed2 {
		if !strings.HasPrefix(string(got), "PG") {
			t.Fatalf("unexpected streamed bytes: %x", got)
		}
	} else if cachedPath2 == "" {
		t.Fatalf("expected either streamed bytes or cachedPath")
	}

	invRaw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(invRaw)), "\n"); len(lines) != 1 {
		t.Fatalf("expected single shared ffmpeg invocation, got %d", len(lines))
	}
}

func TestBuildSubtitleStreamExtractArgsHTTPInput(t *testing.T) {
	args := BuildSubtitleStreamExtractArgs("https://cdn.example.com/movie.mkv", 3)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-max_redirects 0") {
		t.Fatalf("expected -max_redirects 0 for HTTP input, got: %s", joined)
	}
	if !strings.Contains(joined, "-f sup pipe:1") {
		t.Fatalf("expected -f sup pipe:1, got: %s", joined)
	}
}

func TestStreamSubtitlePGSDeduplicatesWithAsyncAndSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	mediaFile := filepath.Join(tmp, "shared.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Direction A: StreamSubtitlePGS starts first; ExtractSubtitleAsync (timeout + join) and ExtractSubtitleWithOptions join the same job.
	countFileA := filepath.Join(tmp, "count-a.txt")
	fakeStreamFFmpeg := filepath.Join(tmp, "fake-dir-a.sh")
	scriptA := "#!/bin/sh\n" +
		"echo x >> \"" + countFileA + "\"\n" +
		"printf 'PG\\000\\000\\000\\001\\000\\000\\000\\000\\200\\000\\000'\n" +
		"sleep 0.25\n" +
		"printf 'PG\\000\\000\\000\\002\\000\\000\\000\\000\\200\\000\\000'\n"
	if err := os.WriteFile(fakeStreamFFmpeg, []byte(scriptA), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgA := config.Default(filepath.Join(tmp, "data-a"))
	cfgA.FFmpegPath = fakeStreamFFmpeg
	extA := NewExtractor(cfgA)
	ctx := context.Background()

	streamDone := make(chan error, 1)
	go func() {
		_, streamed, pending, err := extA.StreamSubtitlePGS(
			ctx, mediaFile, nil, false, "item-a", "ms-1", 4, 256<<20, 3*time.Second,
			func(chunk []byte) error { return nil },
		)
		if err != nil || !streamed || pending {
			streamDone <- err
			return
		}
		streamDone <- nil
	}()
	// Wait until StreamSubtitlePGS has registered the active job
	time.Sleep(40 * time.Millisecond)

	// ExtractSubtitleAsync with short wait returns pending=true via waitActivePgsStreamJob
	pShort, pendingShort, err := extA.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-a", "ms-1", 4, "sup", 30*time.Millisecond)
	if err != nil || !pendingShort || pShort != "" {
		t.Fatalf("expected pending=true joining active pgs stream, got path=%q pending=%v err=%v", pShort, pendingShort, err)
	}

	// Cancelled context joining active pgs stream returns context.Canceled
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := extA.ExtractSubtitleAsync(cancelCtx, mediaFile, nil, false, "item-a", "ms-1", 4, "sup", time.Second); err == nil {
		t.Fatalf("expected error on cancelled context")
	}

	// ExtractSubtitleWithOptions joins the same active pgs stream and returns the committed cache path
	syncPath, err := extA.ExtractSubtitleWithOptions(ctx, mediaFile, nil, false, "item-a", "ms-1", 4, "sup")
	if err != nil || syncPath == "" {
		t.Fatalf("ExtractSubtitleWithOptions joining active pgs stream failed: path=%q err=%v", syncPath, err)
	}
	if err := <-streamDone; err != nil {
		t.Fatalf("StreamSubtitlePGS error: %v", err)
	}
	if invRaw, err := os.ReadFile(countFileA); err != nil || len(strings.Split(strings.TrimSpace(string(invRaw)), "\n")) != 1 {
		t.Fatalf("expected 1 ffmpeg spawn for Direction A, err=%v raw=%q", err, invRaw)
	}

	// Direction B: ExtractSubtitleAsync starts first; StreamSubtitlePGS waits on activeSubExtracts instead of spawning a second FFmpeg.
	countFileB := filepath.Join(tmp, "count-b.txt")
	fakeAsyncFFmpeg := filepath.Join(tmp, "fake-dir-b.sh")
	scriptB := "#!/bin/sh\n" +
		"echo x >> \"" + countFileB + "\"\n" +
		"sleep 0.25\n" +
		"out=\"\"\n" +
		"for arg in \"$@\"; do out=\"$arg\"; done\n" +
		"printf 'PG\\000\\000\\000\\005\\000\\000\\000\\000\\200\\000\\000' > \"$out\"\n"
	if err := os.WriteFile(fakeAsyncFFmpeg, []byte(scriptB), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgB := config.Default(filepath.Join(tmp, "data-b"))
	cfgB.FFmpegPath = fakeAsyncFFmpeg
	extB := NewExtractor(cfgB)

	if _, pending, err := extB.ExtractSubtitleAsync(ctx, mediaFile, nil, false, "item-b", "ms-1", 6, "sup", 30*time.Millisecond); err != nil || !pending {
		t.Fatalf("expected initial ExtractSubtitleAsync pending=true, got pending=%v err=%v", pending, err)
	}
	// StreamSubtitlePGS with short firstByteWait hits activeSubExtracts timeout -> pending=true
	if _, streamed, pending, err := extB.StreamSubtitlePGS(ctx, mediaFile, nil, false, "item-b", "ms-1", 6, 256<<20, 30*time.Millisecond, func([]byte) error { return nil }); err != nil || streamed || !pending {
		t.Fatalf("expected pending=true on activeSubExtracts short wait, got streamed=%v pending=%v err=%v", streamed, pending, err)
	}
	// StreamSubtitlePGS with long wait completes and returns cachedPath without spawning a second FFmpeg
	cachedB, streamedB, pendingB, err := extB.StreamSubtitlePGS(ctx, mediaFile, nil, false, "item-b", "ms-1", 6, 256<<20, 3*time.Second, func([]byte) error { return nil })
	if err != nil || streamedB || pendingB || cachedB == "" {
		t.Fatalf("expected cachedPath after activeSubExtracts completes, got path=%q streamed=%v pending=%v err=%v", cachedB, streamedB, pendingB, err)
	}
	if invRaw, err := os.ReadFile(countFileB); err != nil || len(strings.Split(strings.TrimSpace(string(invRaw)), "\n")) != 1 {
		t.Fatalf("expected 1 ffmpeg spawn for Direction B, err=%v raw=%q", err, invRaw)
	}
}

func TestStreamSubtitlePGSErrorsMaxBytesAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ffmpeg requires unix")
	}
	tmp := t.TempDir()
	mediaFile := filepath.Join(tmp, "err.mkv")
	if err := os.WriteFile(mediaFile, []byte("mkv"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Empty stdout -> error, no cache file committed, temp file cleaned up
	emptyFFmpeg := filepath.Join(tmp, "empty.sh")
	if err := os.WriteFile(emptyFFmpeg, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg1 := config.Default(filepath.Join(tmp, "d1"))
	cfg1.FFmpegPath = emptyFFmpeg
	ext1 := NewExtractor(cfg1)
	if _, _, _, err := ext1.StreamSubtitlePGS(ctx, mediaFile, nil, false, "item-empty", "ms-1", 1, 256<<20, 2*time.Second, func([]byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty stream error, got %v", err)
	}

	// 2. Exceeds maxBytes -> error + reader cleanup removes temp file
	bigFFmpeg := filepath.Join(tmp, "big.sh")
	if err := os.WriteFile(bigFFmpeg, []byte("#!/bin/sh\nprintf 'PG12345678901234567890'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg2 := config.Default(filepath.Join(tmp, "d2"))
	cfg2.FFmpegPath = bigFFmpeg
	ext2 := NewExtractor(cfg2)
	if _, _, _, err := ext2.StreamSubtitlePGS(ctx, mediaFile, nil, false, "item-big", "ms-1", 1, 8, 2*time.Second, func([]byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "maximum size") {
		t.Fatalf("expected maxBytes error, got %v", err)
	}

	// 3. Delayed failure after caller got pending=true -> error cached in recentSubErrs and surfaced on follow-up poll
	failFFmpeg := filepath.Join(tmp, "fail.sh")
	if err := os.WriteFile(failFFmpeg, []byte("#!/bin/sh\nsleep 0.15\necho 'boom' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg3 := config.Default(filepath.Join(tmp, "d3"))
	cfg3.FFmpegPath = failFFmpeg
	ext3 := NewExtractor(cfg3)
	if _, _, pending, err := ext3.StreamSubtitlePGS(ctx, mediaFile, nil, false, "item-fail", "ms-1", 1, 256<<20, 30*time.Millisecond, func([]byte) error { return nil }); err != nil || !pending {
		t.Fatalf("expected initial pending=true before delayed fail, got pending=%v err=%v", pending, err)
	}
	time.Sleep(250 * time.Millisecond)
	if _, _, _, err := ext3.StreamSubtitlePGS(ctx, mediaFile, nil, false, "item-fail", "ms-1", 1, 256<<20, 2*time.Second, func([]byte) error { return nil }); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected cached recentSubErr 'boom' on follow-up poll, got %v", err)
	}

	// 4. Context cancellation during slow stream returns context.Canceled cleanly
	slowFFmpeg := filepath.Join(tmp, "slow-cancel.sh")
	if err := os.WriteFile(slowFFmpeg, []byte("#!/bin/sh\nsleep 0.4\nprintf 'PG1234'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg4 := config.Default(filepath.Join(tmp, "d4"))
	cfg4.FFmpegPath = slowFFmpeg
	ext4 := NewExtractor(cfg4)
	cancelCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, _, _, err := ext4.StreamSubtitlePGS(cancelCtx, mediaFile, nil, false, "item-cancel", "ms-1", 1, 256<<20, 2*time.Second, func([]byte) error { return nil }); err == nil {
		t.Fatalf("expected context deadline error during slow stream")
	}
}



