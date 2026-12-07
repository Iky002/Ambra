package scanner

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type testTIFFEntry struct {
	tag   uint16
	typ   uint16
	count uint32
	val   []byte // raw bytes; if <= 4 bytes stored inline, else appended to data area
}

func buildTestTIFF(bo binary.ByteOrder, ifd0 []testTIFFEntry, exifIFD []testTIFFEntry) []byte {
	// Header: 8 bytes (byte order + 42 + IFD0 offset=8)
	buf := make([]byte, 8)
	if bo == binary.LittleEndian {
		copy(buf[0:2], "II")
	} else {
		copy(buf[0:2], "MM")
	}
	bo.PutUint16(buf[2:4], 42)
	bo.PutUint32(buf[4:8], 8)

	hasExif := len(exifIFD) > 0
	ifd0Count := len(ifd0)
	if hasExif {
		ifd0Count++
	}
	ifd0Size := 2 + ifd0Count*12 + 4
	dataStart := 8 + ifd0Size

	exifIFDOffset := 0
	if hasExif {
		exifIFDOffset = dataStart
		exifIFDSize := 2 + len(exifIFD)*12 + 4
		dataStart += exifIFDSize
	}

	out := make([]byte, dataStart)
	copy(out[:8], buf)

	writeIFD := func(offset int, entries []testTIFFEntry, extraExifPtr int) {
		count := len(entries)
		if extraExifPtr > 0 {
			count++
		}
		bo.PutUint16(out[offset:offset+2], uint16(count))
		pos := offset + 2
		for _, e := range entries {
			bo.PutUint16(out[pos:pos+2], e.tag)
			bo.PutUint16(out[pos+2:pos+4], e.typ)
			bo.PutUint32(out[pos+4:pos+8], e.count)
			if len(e.val) <= 4 {
				copy(out[pos+8:pos+12], e.val)
			} else {
				valOff := uint32(len(out))
				bo.PutUint32(out[pos+8:pos+12], valOff)
				out = append(out, e.val...)
			}
			pos += 12
		}
		if extraExifPtr > 0 {
			bo.PutUint16(out[pos:pos+2], 0x8769)
			bo.PutUint16(out[pos+2:pos+4], 4)
			bo.PutUint32(out[pos+4:pos+8], 1)
			bo.PutUint32(out[pos+8:pos+12], uint32(extraExifPtr))
		}
	}

	writeIFD(8, ifd0, exifIFDOffset)
	if hasExif {
		writeIFD(exifIFDOffset, exifIFD, 0)
	}
	return out
}

func makeJPEGWithEXIF(t *testing.T, w, h int, tiff []byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 120, G: 200, B: 80, A: 255})
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := jpegBuf.Bytes()
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xD8 {
		t.Fatalf("unexpected jpeg header")
	}
	if len(tiff) == 0 {
		return raw
	}
	app1Payload := append([]byte("Exif\x00\x00"), tiff...)
	segLen := uint16(len(app1Payload) + 2)
	var out bytes.Buffer
	out.Write(raw[:2]) // SOI
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, segLen)
	out.Write(app1Payload)
	out.Write(raw[2:])
	return out.Bytes()
}

func encodeRational(bo binary.ByteOrder, num, den uint32) []byte {
	b := make([]byte, 8)
	bo.PutUint32(b[0:4], num)
	bo.PutUint32(b[4:8], den)
	return b
}

func encodeUint16(bo binary.ByteOrder, v uint16) []byte {
	b := make([]byte, 4)
	bo.PutUint16(b[0:2], v)
	return b
}

func encodeUint32(bo binary.ByteOrder, v uint32) []byte {
	b := make([]byte, 4)
	bo.PutUint32(b[0:4], v)
	return b
}

func TestExtractImageEXIF_LittleAndBigEndian(t *testing.T) {
	dir := t.TempDir()

	// 1. Little-Endian JPEG with full IFD0 + ExifIFD
	le := binary.LittleEndian
	tiffLE := buildTestTIFF(le,
		[]testTIFFEntry{
			{tag: 0x010F, typ: 2, count: 6, val: []byte("Apple\x00")},
			{tag: 0x0110, typ: 2, count: 14, val: []byte("iPhone 15 Pro\x00")},
			{tag: 0x0132, typ: 2, count: 20, val: []byte("2020:01:01 00:00:00\x00")},
		},
		[]testTIFFEntry{
			{tag: 0x9003, typ: 2, count: 20, val: []byte("2024:08:15 14:30:25\x00")},
			{tag: 0x8827, typ: 3, count: 1, val: encodeUint16(le, 100)},
			{tag: 0x829A, typ: 5, count: 1, val: encodeRational(le, 1, 120)},
			{tag: 0x829D, typ: 5, count: 1, val: encodeRational(le, 18, 10)},
			{tag: 0x920A, typ: 5, count: 1, val: encodeRational(le, 240, 10)},
		},
	)
	jpgLEPath := filepath.Join(dir, "le.jpg")
	if err := os.WriteFile(jpgLEPath, makeJPEGWithEXIF(t, 64, 48, tiffLE), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := ExtractImageEXIF(jpgLEPath)
	if err != nil {
		t.Fatalf("ExtractImageEXIF LE: %v", err)
	}
	if got.Width != 64 || got.Height != 48 {
		t.Fatalf("dims = %dx%d, want 64x48", got.Width, got.Height)
	}
	if got.CameraMake != "Apple" || got.CameraModel != "iPhone 15 Pro" {
		t.Fatalf("camera = %q / %q", got.CameraMake, got.CameraModel)
	}
	if got.ISO != 100 || got.ExposureTime != "1/120s" || got.FNumber != "f/1.8" || got.FocalLength != "24mm" {
		t.Fatalf("exposure metadata mismatch: %+v", got)
	}
	wantTime := time.Date(2024, 8, 15, 14, 30, 25, 0, time.UTC)
	if got.DateTaken == nil || !got.DateTaken.Equal(wantTime) {
		t.Fatalf("DateTaken = %v, want %v", got.DateTaken, wantTime)
	}
	summary := got.Summary()
	for _, want := range []string{"Apple iPhone 15 Pro", "f/1.8", "1/120s", "24mm", "ISO 100", "64x48"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q missing %q", summary, want)
		}
	}
	tags := got.Tags()
	if len(tags) != 2 || tags[0] != "Apple" || tags[1] != "iPhone 15 Pro" {
		t.Fatalf("tags = %v, want [Apple iPhone 15 Pro]", tags)
	}

	// 2. Big-Endian JPEG with fallback DateTime (0x0132), deduplicated camera prefix,
	// LONG ISO, exposure >= 1s, and large trailing padding exceeding maxEXIFFileRead.
	be := binary.BigEndian
	tiffBE := buildTestTIFF(be,
		[]testTIFFEntry{
			{tag: 0x010F, typ: 2, count: 6, val: []byte("Canon\x00")},
			{tag: 0x0110, typ: 2, count: 13, val: []byte("Canon EOS R5\x00")},
			{tag: 0x0132, typ: 2, count: 20, val: []byte("2023:11:02 09:05:00\x00")},
		},
		[]testTIFFEntry{
			{tag: 0x8827, typ: 4, count: 1, val: encodeUint32(be, 800)},
			{tag: 0x829A, typ: 5, count: 1, val: encodeRational(be, 3, 2)},
			{tag: 0x829D, typ: 5, count: 1, val: encodeRational(be, 20, 10)},
			{tag: 0x920A, typ: 5, count: 1, val: encodeRational(be, 505, 10)},
		},
	)
	bigJPG := append(makeJPEGWithEXIF(t, 100, 80, tiffBE), bytes.Repeat([]byte{0x00}, maxEXIFFileRead+1024)...)
	jpgBEPath := filepath.Join(dir, "be_large.jpg")
	if err := os.WriteFile(jpgBEPath, bigJPG, 0o644); err != nil {
		t.Fatal(err)
	}

	gotBE, err := ExtractImageEXIF(jpgBEPath)
	if err != nil {
		t.Fatalf("ExtractImageEXIF BE: %v", err)
	}
	if gotBE.Width != 100 || gotBE.Height != 80 {
		t.Fatalf("BE dims = %dx%d, want 100x80", gotBE.Width, gotBE.Height)
	}
	if gotBE.ISO != 800 || gotBE.ExposureTime != "1.5s" || gotBE.FNumber != "f/2" || gotBE.FocalLength != "50.5mm" {
		t.Fatalf("BE exposure metadata mismatch: %+v", gotBE)
	}
	if gotBE.DateTaken == nil || gotBE.DateTaken.Year() != 2023 {
		t.Fatalf("BE DateTaken = %v, want 2023 fallback", gotBE.DateTaken)
	}
	if strings.Contains(gotBE.Summary(), "Canon Canon") {
		t.Fatalf("expected deduplicated camera name, got %q", gotBE.Summary())
	}

	// 3. Inline <=4-byte ASCII Make/Model
	tiffInline := buildTestTIFF(le,
		[]testTIFFEntry{
			{tag: 0x010F, typ: 2, count: 4, val: []byte("Fuji")},
		},
		[]testTIFFEntry{
			{tag: 0x829A, typ: 5, count: 1, val: encodeRational(le, 9, 10)}, // rounds to 1s
		},
	)
	inlinePath := filepath.Join(dir, "inline.jpg")
	if err := os.WriteFile(inlinePath, makeJPEGWithEXIF(t, 32, 32, tiffInline), 0o644); err != nil {
		t.Fatal(err)
	}
	gotInline, err := ExtractImageEXIF(inlinePath)
	if err != nil || gotInline.CameraMake != "Fuji" || gotInline.ExposureTime != "1s" {
		t.Fatalf("inline exif = %+v err=%v", gotInline, err)
	}
}

func TestExtractImageEXIF_PNG_GIF_WebP_AndMalformed(t *testing.T) {
	dir := t.TempDir()

	// PNG
	pngPath := filepath.Join(dir, "sample.png")
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 120, 90)))
	_ = os.WriteFile(pngPath, pngBuf.Bytes(), 0o644)
	gotPNG, err := ExtractImageEXIF(pngPath)
	if err != nil || gotPNG.Width != 120 || gotPNG.Height != 90 {
		t.Fatalf("PNG exif = %+v err=%v", gotPNG, err)
	}

	// GIF
	gifPath := filepath.Join(dir, "sample.gif")
	var gifBuf bytes.Buffer
	pal := image.NewPaletted(image.Rect(0, 0, 44, 33), color.Palette{color.Black, color.White})
	_ = gif.Encode(&gifBuf, pal, nil)
	_ = os.WriteFile(gifPath, gifBuf.Bytes(), 0o644)
	gotGIF, err := ExtractImageEXIF(gifPath)
	if err != nil || gotGIF.Width != 44 || gotGIF.Height != 33 {
		t.Fatalf("GIF exif = %+v err=%v", gotGIF, err)
	}

	// WebP VP8X
	vp8x := make([]byte, 30)
	copy(vp8x[0:4], "RIFF")
	copy(vp8x[8:12], "WEBP")
	copy(vp8x[12:16], "VP8X")
	// width = 800 (799 = 0x031F), height = 600 (599 = 0x0257)
	vp8x[24], vp8x[25], vp8x[26] = 0x1F, 0x03, 0x00
	vp8x[27], vp8x[28], vp8x[29] = 0x57, 0x02, 0x00
	if got := parseImageEXIFBytes(vp8x); got.Width != 800 || got.Height != 600 {
		t.Fatalf("VP8X dims = %dx%d, want 800x600", got.Width, got.Height)
	}

	// WebP VP8L
	vp8l := make([]byte, 30)
	copy(vp8l[0:4], "RIFF")
	copy(vp8l[8:12], "WEBP")
	copy(vp8l[12:16], "VP8L")
	vp8l[20] = 0x2f
	bits := uint32(319) | (uint32(239) << 14) // 320x240
	binary.LittleEndian.PutUint32(vp8l[21:25], bits)
	if got := parseImageEXIFBytes(vp8l); got.Width != 320 || got.Height != 240 {
		t.Fatalf("VP8L dims = %dx%d, want 320x240", got.Width, got.Height)
	}
	// Invalid VP8L signature byte
	vp8lBad := append([]byte(nil), vp8l...)
	vp8lBad[20] = 0x00
	if got := parseImageEXIFBytes(vp8lBad); got.Width != 0 || got.Height != 0 {
		t.Fatalf("expected 0x0 for invalid VP8L, got %dx%d", got.Width, got.Height)
	}

	// WebP VP8 (lossy)
	vp8 := make([]byte, 30)
	copy(vp8[0:4], "RIFF")
	copy(vp8[8:12], "WEBP")
	copy(vp8[12:16], "VP8 ")
	vp8[23], vp8[24], vp8[25] = 0x9d, 0x01, 0x2a
	binary.LittleEndian.PutUint16(vp8[26:28], 640)
	binary.LittleEndian.PutUint16(vp8[28:30], 480)
	if got := parseImageEXIFBytes(vp8); got.Width != 640 || got.Height != 480 {
		t.Fatalf("VP8 dims = %dx%d, want 640x480", got.Width, got.Height)
	}

	// Malformed & edge cases must never panic
	if _, err := ExtractImageEXIF(filepath.Join(dir, "does-not-exist.jpg")); err == nil {
		t.Fatalf("expected error for missing file")
	}
	if got := parseImageEXIFBytes(nil); got.Width != 0 || got.Summary() != "" {
		t.Fatalf("empty bytes should yield empty PhotoEXIF")
	}
	var nilEXIF *PhotoEXIF
	if nilEXIF.Summary() != "" || nilEXIF.Tags() != nil {
		t.Fatalf("nil PhotoEXIF methods should return empty")
	}
	if (&PhotoEXIF{CameraModel: "OnlyModel"}).cameraDisplayName() != "OnlyModel" {
		t.Fatalf("expected OnlyModel")
	}
	if (&PhotoEXIF{CameraMake: "OnlyMake"}).cameraDisplayName() != "OnlyMake" {
		t.Fatalf("expected OnlyMake")
	}
	if (&PhotoEXIF{CameraMake: "Sony", CameraModel: "sony"}).Tags()[0] != "Sony" || len((&PhotoEXIF{CameraMake: "Sony", CameraModel: "sony"}).Tags()) != 1 {
		t.Fatalf("expected case-insensitive deduplicated tags")
	}

	// Corrupt TIFFs: bad byte order, bad magic, out-of-bounds IFD offset, huge entry count, zero-denom rational, bad date
	corruptCases := [][]byte{
		[]byte("short"),
		[]byte("XX\x2a\x00\x08\x00\x00\x00"),
		[]byte("II\x99\x00\x08\x00\x00\x00"),
		[]byte("II\x2a\x00\xFF\xFF\x00\x00"),
		[]byte("II\x2a\x00\x08\x00\x00\x00\xFF\x0F\x00\x00"), // huge entry count, truncated
	}
	for _, c := range corruptCases {
		out := &PhotoEXIF{}
		parseTIFFEXIF(c, out)
	}
	// Corrupt JPEG marker lengths / standalone markers / invalid date / zero-denom rational
	badJPEGs := [][]byte{
		{0xFF, 0xD8, 0xFF, 0x01, 0xFF, 0xE1, 0x00, 0x01},       // segLen < 2
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0xFF, 0x01, 0x02},       // segLen past EOF
		{0xFF, 0xD8, 0x00, 0xFF, 0xFF, 0xDA, 0x00, 0x02, 0x00}, // SOS stops scan
		{0xFF, 0xD8, 0xFF, 0xE2},                               // truncated length
	}
	for _, bj := range badJPEGs {
		parseJPEGEXIF(bj, &PhotoEXIF{})
	}
	if _, ok := parseEXIFDateTime("0000:00:00 00:00:00"); ok {
		t.Fatalf("expected zero date to be rejected")
	}
	if _, ok := parseEXIFDateTime("not-a-date"); ok {
		t.Fatalf("expected invalid date to be rejected")
	}
	if formatExposureTime(0, 10) != "" || formatFNumber(10, 0) != "" || formatFocalLength(0, 10) != "" {
		t.Fatalf("expected empty format for zero numerator/denominator")
	}
	if _, ok := readTIFFUint32(nil, binary.LittleEndian, 9, 1, []byte{1, 2, 3, 4}); ok {
		t.Fatalf("expected unsupported TIFF uint type to fail")
	}
	if _, ok := readTIFFUint32(nil, binary.LittleEndian, 3, 0, []byte{1, 2, 3, 4}); ok {
		t.Fatalf("expected count==0 to fail")
	}
	if _, ok := readTIFFUint32(nil, binary.LittleEndian, 3, 1, []byte{1, 2}); ok {
		t.Fatalf("expected short valField to fail")
	}

	// Out-of-line SHORT (count > 2) and LONG (count > 1) dereferencing + bounds checks
	tiffBuf := make([]byte, 20)
	binary.LittleEndian.PutUint16(tiffBuf[12:14], 1600)
	binary.LittleEndian.PutUint32(tiffBuf[16:20], 3200)
	if v, ok := readTIFFUint32(tiffBuf, binary.LittleEndian, 3, 3, encodeUint32(binary.LittleEndian, 12)); !ok || v != 1600 {
		t.Fatalf("out-of-line SHORT = (%d, %v), want (1600, true)", v, ok)
	}
	if _, ok := readTIFFUint32(tiffBuf, binary.LittleEndian, 3, 3, encodeUint32(binary.LittleEndian, 19)); ok {
		t.Fatalf("expected out-of-bounds SHORT offset to fail")
	}
	if v, ok := readTIFFUint32(tiffBuf, binary.LittleEndian, 4, 2, encodeUint32(binary.LittleEndian, 16)); !ok || v != 3200 {
		t.Fatalf("out-of-line LONG = (%d, %v), want (3200, true)", v, ok)
	}
	if _, ok := readTIFFUint32(tiffBuf, binary.LittleEndian, 4, 2, encodeUint32(binary.LittleEndian, 18)); ok {
		t.Fatalf("expected out-of-bounds LONG offset to fail")
	}

	// End-to-end EXIF with out-of-line multi-element SHORT ISO tag (count=3, 6 bytes)
	multiISO := make([]byte, 6)
	binary.LittleEndian.PutUint16(multiISO[0:2], 640)
	binary.LittleEndian.PutUint16(multiISO[2:4], 800)
	binary.LittleEndian.PutUint16(multiISO[4:6], 1000)
	tiffMultiISO := buildTestTIFF(binary.LittleEndian, nil, []testTIFFEntry{
		{tag: 0x8827, typ: 3, count: 3, val: multiISO},
	})
	outMultiISO := &PhotoEXIF{}
	parseTIFFEXIF(tiffMultiISO, outMultiISO)
	if outMultiISO.ISO != 640 {
		t.Fatalf("out-of-line EXIF ISO = %d, want 640", outMultiISO.ISO)
	}

	if _, _, ok := readTIFFRational(make([]byte, 16), binary.LittleEndian, 5, 1, encodeUint32(binary.LittleEndian, 100)); ok {
		t.Fatalf("expected out-of-bounds rational offset to fail")
	}
	zeroDen := make([]byte, 16)
	binary.LittleEndian.PutUint32(zeroDen[8:12], 1)
	binary.LittleEndian.PutUint32(zeroDen[12:16], 0)
	if _, _, ok := readTIFFRational(zeroDen, binary.LittleEndian, 5, 1, encodeUint32(binary.LittleEndian, 8)); ok {
		t.Fatalf("expected zero-denominator rational to fail")
	}
}

func TestPhotoLibraryScanning_EXIF_Sidecars_AndScanPath(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	cfg := config.Default(t.TempDir())
	repo := sqlite.NewLibraryRepo(store)
	sc := New(repo, nil, nil, cfg)

	root := t.TempDir()

	// 1. Photo with EXIF metadata
	le := binary.LittleEndian
	tiff := buildTestTIFF(le,
		[]testTIFFEntry{
			{tag: 0x010F, typ: 2, count: 6, val: []byte("Apple\x00")},
			{tag: 0x0110, typ: 2, count: 14, val: []byte("iPhone 15 Pro\x00")},
		},
		[]testTIFFEntry{
			{tag: 0x9003, typ: 2, count: 20, val: []byte("2024:07:04 18:15:00\x00")},
			{tag: 0x8827, typ: 3, count: 1, val: encodeUint16(le, 64)},
			{tag: 0x829A, typ: 5, count: 1, val: encodeRational(le, 1, 250)},
			{tag: 0x829D, typ: 5, count: 1, val: encodeRational(le, 18, 10)},
		},
	)
	photoWithEXIF := filepath.Join(root, "IMG_0001.jpg")
	if err := os.WriteFile(photoWithEXIF, makeJPEGWithEXIF(t, 80, 60, tiff), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. PNG without EXIF (should fall back to file ModTime)
	photoNoEXIF := filepath.Join(root, "vacation.png")
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 50, 50)))
	if err := os.WriteFile(photoNoEXIF, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	modTime := time.Date(2022, 5, 10, 12, 0, 0, 0, time.UTC)
	_ = os.Chtimes(photoNoEXIF, modTime, modTime)

	// 3. Subdir with a home video + sidecar artwork (poster.jpg, backdrop.jpg) -> sidecars MUST be skipped!
	vidDir := filepath.Join(root, "BirthdayClip")
	_ = os.MkdirAll(vidDir, 0o755)
	_ = os.WriteFile(filepath.Join(vidDir, "clip.mp4"), []byte("fake-mp4-data"), 0o644)
	_ = os.WriteFile(filepath.Join(vidDir, "poster.jpg"), makeJPEGWithEXIF(t, 40, 60, nil), 0o644)
	_ = os.WriteFile(filepath.Join(vidDir, "backdrop.jpg"), makeJPEGWithEXIF(t, 80, 45, nil), 0o644)

	// 4. Subdir with NO sibling video, containing poster.jpg -> MUST be indexed as a Photo!
	noVidDir := filepath.Join(root, "AlbumOnly")
	_ = os.MkdirAll(noVidDir, 0o755)
	standalonePoster := filepath.Join(noVidDir, "poster.jpg")
	_ = os.WriteFile(standalonePoster, makeJPEGWithEXIF(t, 30, 30, nil), 0o644)

	lib, err := repo.CreateLibrary(ctx, "Family Photos", "homevideos", []string{root})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	stats, err := sc.ScanLibraryProgressive(ctx, lib.ID)
	if err != nil {
		t.Fatalf("ScanLibraryProgressive: %v", err)
	}
	if stats.Errors != 0 {
		t.Fatalf("unexpected scan errors: %+v", stats)
	}

	// Verify EXIF photo indexed properly
	rec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, photoWithEXIF)
	if err != nil || rec == nil {
		t.Fatalf("EXIF photo not indexed: %v", err)
	}
	if rec.Type != "Photo" || rec.MediaType != "Photo" || rec.IsFolder {
		t.Fatalf("unexpected photo record type: Type=%q MediaType=%q IsFolder=%v", rec.Type, rec.MediaType, rec.IsFolder)
	}
	if rec.ProductionYear == nil || *rec.ProductionYear != 2024 {
		t.Fatalf("ProductionYear = %v, want 2024", rec.ProductionYear)
	}
	wantPremiere := time.Date(2024, 7, 4, 18, 15, 0, 0, time.UTC).Unix()
	if rec.PremiereDate == nil || *rec.PremiereDate != wantPremiere {
		t.Fatalf("PremiereDate = %v, want %d", rec.PremiereDate, wantPremiere)
	}
	if !strings.Contains(rec.Extra.Overview, "Apple iPhone 15 Pro") || !strings.Contains(rec.Extra.Overview, "f/1.8") || !strings.Contains(rec.Extra.Overview, "1/250s") || !strings.Contains(rec.Extra.Overview, "ISO 64") || !strings.Contains(rec.Extra.Overview, "80x60") {
		t.Fatalf("unexpected EXIF overview: %q", rec.Extra.Overview)
	}
	if rec.Extra.PrimaryImageAspectRatio == nil || *rec.Extra.PrimaryImageAspectRatio < 1.3 {
		t.Fatalf("expected aspect ratio ~1.33, got %v", rec.Extra.PrimaryImageAspectRatio)
	}
	_, _, tags, err := repo.GetTaxonomiesByItemID(ctx, rec.ID)
	if err != nil || len(tags) < 2 {
		t.Fatalf("expected camera tags on photo, got %v err=%v", tags, err)
	}
	img, err := repo.GetImageByItemAndType(ctx, rec.ID, "Primary", 0)
	if err != nil || img == nil || img.Path != photoWithEXIF || img.Width != 80 || img.Height != 60 {
		t.Fatalf("Primary image not registered to self: %+v err=%v", img, err)
	}

	// Verify PNG fallback to ModTime
	recPNG, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, photoNoEXIF)
	if err != nil || recPNG == nil {
		t.Fatalf("PNG photo not indexed: %v", err)
	}
	if recPNG.ProductionYear == nil || *recPNG.ProductionYear != 2022 {
		t.Fatalf("PNG ProductionYear = %v, want 2022", recPNG.ProductionYear)
	}

	// Verify sidecar artwork alongside clip.mp4 was NOT indexed as standalone Photo
	if sidecar, _ := repo.FindItemByMediaSourcePath(ctx, lib.ID, filepath.Join(vidDir, "poster.jpg")); sidecar != nil {
		t.Fatalf("sidecar poster.jpg next to video should NOT be indexed as Photo")
	}
	if sidecar, _ := repo.FindItemByMediaSourcePath(ctx, lib.ID, filepath.Join(vidDir, "backdrop.jpg")); sidecar != nil {
		t.Fatalf("sidecar backdrop.jpg next to video should NOT be indexed as Photo")
	}

	// Verify poster.jpg WITHOUT sibling video WAS indexed as Photo
	if standalone, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, standalonePoster); err != nil || standalone == nil {
		t.Fatalf("standalone poster.jpg without sibling video should be indexed as Photo: %v", err)
	}

	// Rescan unchanged should be a no-op
	rescanStats, err := sc.ScanLibraryProgressive(ctx, lib.ID)
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if rescanStats.ItemsAdded != 0 {
		t.Fatalf("expected 0 items added on unchanged rescan, got %d", rescanStats.ItemsAdded)
	}

	// Incremental ScanPath on a newly added photo in a "photos" library
	newPhoto := filepath.Join(root, "IMG_0002.jpg")
	if err := os.WriteFile(newPhoto, makeJPEGWithEXIF(t, 40, 40, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	incStats, err := sc.ScanPath(ctx, lib.ID, newPhoto)
	if err != nil || incStats.ItemsAdded != 1 {
		t.Fatalf("ScanPath new photo: stats=%+v err=%v", incStats, err)
	}

	// Movies library must NOT index photos
	movieRoot := t.TempDir()
	_ = os.WriteFile(filepath.Join(movieRoot, "random.jpg"), makeJPEGWithEXIF(t, 32, 32, nil), 0o644)
	movieLib, err := repo.CreateLibrary(ctx, "Movies", "movies", []string{movieRoot})
	if err != nil {
		t.Fatalf("CreateLibrary movies: %v", err)
	}
	movieStats, err := sc.ScanLibraryProgressive(ctx, movieLib.ID)
	if err != nil || movieStats.ItemsAdded != 0 {
		t.Fatalf("movies library should not index photos: stats=%+v err=%v", movieStats, err)
	}
	if isPhotoLibrary(nil) {
		t.Fatalf("isPhotoLibrary(nil) should be false")
	}
	if isSidecarArtworkForSiblingVideo(filepath.Join(t.TempDir(), "nonexistent", "poster.jpg")) {
		t.Fatalf("isSidecarArtworkForSiblingVideo on missing dir should be false")
	}
}

func buildTestTIFFWithGPS(bo binary.ByteOrder, ifd0 []testTIFFEntry, exifIFD []testTIFFEntry, gpsIFD []testTIFFEntry) []byte {
	buf := make([]byte, 8)
	if bo == binary.LittleEndian {
		copy(buf[0:2], "II")
	} else {
		copy(buf[0:2], "MM")
	}
	bo.PutUint16(buf[2:4], 42)
	bo.PutUint32(buf[4:8], 8)

	hasExif := len(exifIFD) > 0
	hasGPS := len(gpsIFD) > 0
	ifd0Count := len(ifd0)
	if hasExif {
		ifd0Count++
	}
	if hasGPS {
		ifd0Count++
	}
	dataStart := 8 + (2 + ifd0Count*12 + 4)

	exifOff := 0
	if hasExif {
		exifOff = dataStart
		dataStart += 2 + len(exifIFD)*12 + 4
	}
	gpsOff := 0
	if hasGPS {
		gpsOff = dataStart
		dataStart += 2 + len(gpsIFD)*12 + 4
	}

	out := make([]byte, dataStart)
	copy(out[:8], buf)

	writeIFD := func(offset int, entries []testTIFFEntry, extraExifPtr, extraGPSPtr int) {
		count := len(entries)
		if extraExifPtr > 0 {
			count++
		}
		if extraGPSPtr > 0 {
			count++
		}
		bo.PutUint16(out[offset:offset+2], uint16(count))
		pos := offset + 2
		for _, e := range entries {
			bo.PutUint16(out[pos:pos+2], e.tag)
			bo.PutUint16(out[pos+2:pos+4], e.typ)
			bo.PutUint32(out[pos+4:pos+8], e.count)
			if len(e.val) <= 4 {
				copy(out[pos+8:pos+12], e.val)
			} else {
				valOff := uint32(len(out))
				bo.PutUint32(out[pos+8:pos+12], valOff)
				out = append(out, e.val...)
			}
			pos += 12
		}
		if extraExifPtr > 0 {
			bo.PutUint16(out[pos:pos+2], 0x8769)
			bo.PutUint16(out[pos+2:pos+4], 4)
			bo.PutUint32(out[pos+4:pos+8], 1)
			bo.PutUint32(out[pos+8:pos+12], uint32(extraExifPtr))
			pos += 12
		}
		if extraGPSPtr > 0 {
			bo.PutUint16(out[pos:pos+2], 0x8825)
			bo.PutUint16(out[pos+2:pos+4], 4)
			bo.PutUint32(out[pos+4:pos+8], 1)
			bo.PutUint32(out[pos+8:pos+12], uint32(extraGPSPtr))
		}
	}

	writeIFD(8, ifd0, exifOff, gpsOff)
	if hasExif {
		writeIFD(exifOff, exifIFD, 0, 0)
	}
	if hasGPS {
		writeIFD(gpsOff, gpsIFD, 0, 0)
	}
	return out
}

func encodeDMSRationals(bo binary.ByteOrder, degNum, degDen, minNum, minDen, secNum, secDen uint32) []byte {
	var b []byte
	b = append(b, encodeRational(bo, degNum, degDen)...)
	b = append(b, encodeRational(bo, minNum, minDen)...)
	b = append(b, encodeRational(bo, secNum, secDen)...)
	return b
}

func TestIsImageFile_HEIC_HEIF_AVIF(t *testing.T) {
	for _, p := range []string{"a.heic", "B.HEIC", "c.heif", "D.HEIF", "e.avif", "F.AVIF", "g.jpg", "h.png", "i.webp", "j.gif"} {
		if !IsImageFile(p) {
			t.Errorf("IsImageFile(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"a.mp4", "b.mkv", "c.txt"} {
		if IsImageFile(p) {
			t.Errorf("IsImageFile(%q) = true, want false", p)
		}
	}
}

func TestExtractImageEXIF_OrientationAndGPS(t *testing.T) {
	dir := t.TempDir()

	// 1. Little-Endian JPEG: Orientation=6, GPS = 37°46'29.64" N, 122°25'9.84" W (San Francisco)
	le := binary.LittleEndian
	tiffLE := buildTestTIFFWithGPS(le,
		[]testTIFFEntry{
			{tag: 0x010F, typ: 2, count: 6, val: []byte("Apple\x00")},
			{tag: 0x0112, typ: 3, count: 1, val: encodeUint16(le, 6)},
		},
		nil,
		[]testTIFFEntry{
			{tag: 0x0001, typ: 2, count: 2, val: []byte("N\x00")},
			{tag: 0x0002, typ: 5, count: 3, val: encodeDMSRationals(le, 37, 1, 46, 1, 2964, 100)},
			{tag: 0x0003, typ: 2, count: 2, val: []byte("W\x00")},
			{tag: 0x0004, typ: 5, count: 3, val: encodeDMSRationals(le, 122, 1, 25, 1, 984, 100)},
		},
	)
	sfPath := filepath.Join(dir, "sf.jpg")
	if err := os.WriteFile(sfPath, makeJPEGWithEXIF(t, 80, 60, tiffLE), 0o644); err != nil {
		t.Fatal(err)
	}
	exifSF, err := ExtractImageEXIF(sfPath)
	if err != nil {
		t.Fatalf("ExtractImageEXIF sf: %v", err)
	}
	if exifSF.Orientation != 6 {
		t.Fatalf("Orientation=%d, want 6", exifSF.Orientation)
	}
	if exifSF.Latitude == nil || exifSF.Longitude == nil {
		t.Fatalf("expected non-nil Latitude/Longitude, got lat=%v lon=%v", exifSF.Latitude, exifSF.Longitude)
	}
	wantLat := 37.0 + 46.0/60.0 + 29.64/3600.0
	wantLon := -(122.0 + 25.0/60.0 + 9.84/3600.0)
	if diff := *exifSF.Latitude - wantLat; diff < -1e-6 || diff > 1e-6 {
		t.Errorf("Latitude=%.6f, want %.6f", *exifSF.Latitude, wantLat)
	}
	if diff := *exifSF.Longitude - wantLon; diff < -1e-6 || diff > 1e-6 {
		t.Errorf("Longitude=%.6f, want %.6f", *exifSF.Longitude, wantLon)
	}

	// 2. Big-Endian ISOBMFF (.heic) with embedded Exif\x00\x00: Orientation=3, GPS = 33°52'7.68" S, 151°12'33.48" E (Sydney)
	be := binary.BigEndian
	tiffBE := buildTestTIFFWithGPS(be,
		[]testTIFFEntry{
			{tag: 0x0112, typ: 3, count: 1, val: encodeUint16(be, 3)},
		},
		nil,
		[]testTIFFEntry{
			{tag: 0x0001, typ: 2, count: 2, val: []byte("S\x00")},
			{tag: 0x0002, typ: 5, count: 3, val: encodeDMSRationals(be, 33, 1, 52, 1, 768, 100)},
			{tag: 0x0003, typ: 2, count: 2, val: []byte("E\x00")},
			{tag: 0x0004, typ: 5, count: 3, val: encodeDMSRationals(be, 151, 1, 12, 1, 3348, 100)},
		},
	)
	heicBytes := append([]byte{0, 0, 0, 24}, []byte("ftypheic0000\x00\x00\x00\x00")...)
	heicBytes = append(heicBytes, []byte("Exif\x00\x00")...)
	heicBytes = append(heicBytes, tiffBE...)
	sydneyPath := filepath.Join(dir, "sydney.heic")
	if err := os.WriteFile(sydneyPath, heicBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	exifSyd, err := ExtractImageEXIF(sydneyPath)
	if err != nil {
		t.Fatalf("ExtractImageEXIF heic: %v", err)
	}
	if exifSyd.Orientation != 3 {
		t.Fatalf("HEIC Orientation=%d, want 3", exifSyd.Orientation)
	}
	if exifSyd.Latitude == nil || *exifSyd.Latitude > -33.8 || *exifSyd.Latitude < -33.9 {
		t.Errorf("HEIC Latitude=%v, want ~-33.8688", exifSyd.Latitude)
	}
	if exifSyd.Longitude == nil || *exifSyd.Longitude < 151.2 || *exifSyd.Longitude > 151.3 {
		t.Errorf("HEIC Longitude=%v, want ~151.2093", exifSyd.Longitude)
	}

	// 3. Edge cases: invalid orientation (9), zero denominator GPS, out-of-range GPS
	badTIFF := buildTestTIFFWithGPS(le,
		[]testTIFFEntry{
			{tag: 0x0112, typ: 3, count: 1, val: encodeUint16(le, 9)},
		},
		nil,
		[]testTIFFEntry{
			{tag: 0x0001, typ: 2, count: 2, val: []byte("N\x00")},
			{tag: 0x0002, typ: 5, count: 3, val: encodeDMSRationals(le, 10, 0, 0, 1, 0, 1)}, // den=0
			{tag: 0x0003, typ: 2, count: 2, val: []byte("E\x00")},
			{tag: 0x0004, typ: 5, count: 3, val: encodeDMSRationals(le, 200, 1, 0, 1, 0, 1)}, // > 180
		},
	)
	badExif := parseImageEXIFBytes(makeJPEGWithEXIF(t, 16, 16, badTIFF))
	if badExif.Orientation != 0 || badExif.Latitude != nil || badExif.Longitude != nil {
		t.Fatalf("expected invalid orientation/GPS to be ignored, got %+v", badExif)
	}

	// 4. Progressive scanner persists exif_orientation, exif_lat, exif_lon in ProviderIDs for JPEG & HEIC/AVIF
	ctx := context.Background()
	cfg := config.Default(t.TempDir())
	store, err := sqlite.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := sqlite.NewLibraryRepo(store)
	sc := New(repo, nil, nil, cfg)

	photoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(photoRoot, "sf.jpg"), makeJPEGWithEXIF(t, 80, 60, tiffLE), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoRoot, "sydney.heic"), heicBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoRoot, "sample.avif"), append([]byte{0, 0, 0, 24}, []byte("ftypavif0000")...), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := repo.CreateLibrary(ctx, "Photos", "photos", []string{photoRoot})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := sc.ScanLibraryProgressive(ctx, lib.ID)
	if err != nil {
		t.Fatalf("ScanLibraryProgressive: %v", err)
	}
	if stats.ItemsAdded != 3 {
		t.Fatalf("expected 3 photos added (jpg + heic + avif), got %d", stats.ItemsAdded)
	}
	sfRec, err := repo.FindItemByMediaSourcePath(ctx, lib.ID, filepath.Join(photoRoot, "sf.jpg"))
	if err != nil || sfRec == nil {
		t.Fatalf("FindItemByMediaSourcePath sf.jpg: %v", err)
	}
	if sfRec.Extra.ProviderIDs["exif_orientation"] != "6" {
		t.Errorf("exif_orientation=%q, want 6", sfRec.Extra.ProviderIDs["exif_orientation"])
	}
	// sf.jpg is 80x60 with Orientation=6 (90° CW), so display aspect ratio must be swapped to 60/80 = 0.75
	if sfRec.Extra.PrimaryImageAspectRatio == nil || math.Abs(*sfRec.Extra.PrimaryImageAspectRatio-0.75) > 0.001 {
		t.Errorf("PrimaryImageAspectRatio=%v, want 0.75 for 80x60 Orientation=6", sfRec.Extra.PrimaryImageAspectRatio)
	}
	if !strings.HasPrefix(sfRec.Extra.ProviderIDs["exif_lat"], "37.77") {
		t.Errorf("exif_lat=%q, want prefix 37.77", sfRec.Extra.ProviderIDs["exif_lat"])
	}
	if !strings.HasPrefix(sfRec.Extra.ProviderIDs["exif_lon"], "-122.41") {
		t.Errorf("exif_lon=%q, want prefix -122.41", sfRec.Extra.ProviderIDs["exif_lon"])
	}
}

func makeISOBMFFBox(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func makeFullBox(boxType string, version byte, flags [3]byte, payload []byte) []byte {
	body := make([]byte, 4+len(payload))
	body[0] = version
	copy(body[1:4], flags[:])
	copy(body[4:], payload)
	return makeISOBMFFBox(boxType, body)
}

func TestISOBMFFEXIFBoxParser(t *testing.T) {
	le := binary.LittleEndian
	tiffLE := buildTestTIFFWithGPS(le,
		[]testTIFFEntry{
			{tag: 0x010F, typ: 2, count: 6, val: []byte("Apple\x00")},
			{tag: 0x0110, typ: 2, count: 14, val: []byte("iPhone 16 Pro\x00")},
			{tag: 0x0112, typ: 3, count: 1, val: encodeUint16(le, 8)},
		},
		nil,
		[]testTIFFEntry{
			{tag: 0x0001, typ: 2, count: 2, val: []byte("N\x00")},
			{tag: 0x0002, typ: 5, count: 3, val: encodeDMSRationals(le, 35, 1, 41, 1, 22, 1)},
			{tag: 0x0003, typ: 2, count: 2, val: []byte("E\x00")},
			{tag: 0x0004, typ: 5, count: 3, val: encodeDMSRationals(le, 139, 1, 41, 1, 30, 1)},
		},
	)

	// 1. HEIC file where Exif payload lives past 256 KiB (after a 300 KiB mdat) AND exif_tiff_header_offset == 0 (no "Exif\x00\x00")
	ftyp := makeISOBMFFBox("ftyp", []byte("heic\x00\x00\x00\x00mif1heic"))

	// Build infe v2 (item_ID=2, protection=0, item_type="Exif")
	infePayload := make([]byte, 8)
	binary.BigEndian.PutUint16(infePayload[0:2], 2)
	copy(infePayload[4:8], "Exif")
	infe := makeFullBox("infe", 2, [3]byte{}, infePayload)
	iinfPayload := make([]byte, 2+len(infe))
	binary.BigEndian.PutUint16(iinfPayload[0:2], 1)
	copy(iinfPayload[2:], infe)
	iinf := makeFullBox("iinf", 0, [3]byte{}, iinfPayload)

	// Exif item payload with 4-byte exif_tiff_header_offset == 0 followed immediately by TIFF II*\0
	exifItemPayload := make([]byte, 4+len(tiffLE))
	binary.BigEndian.PutUint32(exifItemPayload[0:4], 0)
	copy(exifItemPayload[4:], tiffLE)

	// Build placeholder iloc (v0: offset_size=4, length_size=4, base_offset_size=0) to compute exact file offset
	buildIloc := func(fileOff, length uint32) []byte {
		p := make([]byte, 2+2+2+2+2+2+4+4)
		p[0] = 0x44 // offset_size=4, length_size=4
		p[1] = 0x00 // base_offset_size=0
		binary.BigEndian.PutUint16(p[2:4], 1)  // item_count=1
		binary.BigEndian.PutUint16(p[4:6], 2)  // item_ID=2
		binary.BigEndian.PutUint16(p[6:8], 0)  // data_reference_index=0
		binary.BigEndian.PutUint16(p[8:10], 1) // extent_count=1
		binary.BigEndian.PutUint32(p[10:14], fileOff)
		binary.BigEndian.PutUint32(p[14:18], length)
		return makeFullBox("iloc", 0, [3]byte{}, p[:18])
	}

	mdatPadding := make([]byte, 300<<10) // 300 KiB (> 256 KiB header read cap!)
	mdat := makeISOBMFFBox("mdat", append(mdatPadding, exifItemPayload...))
	metaDummy := makeFullBox("meta", 0, [3]byte{}, append(append([]byte(nil), iinf...), buildIloc(0, 0)...))
	exifFileOffset := uint32(len(ftyp) + len(metaDummy) + 8 + len(mdatPadding))
	metaReal := makeFullBox("meta", 0, [3]byte{}, append(append([]byte(nil), iinf...), buildIloc(exifFileOffset, uint32(len(exifItemPayload)))...))

	var heicPast256K bytes.Buffer
	heicPast256K.Write(ftyp)
	heicPast256K.Write(metaReal)
	heicPast256K.Write(mdat)

	heicPath := filepath.Join(t.TempDir(), "large.heic")
	if err := os.WriteFile(heicPath, heicPast256K.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	gotLarge, err := ExtractImageEXIF(heicPath)
	if err != nil {
		t.Fatalf("ExtractImageEXIF(large.heic): %v", err)
	}
	if gotLarge.CameraMake != "Apple" || gotLarge.CameraModel != "iPhone 16 Pro" || gotLarge.Orientation != 8 {
		t.Fatalf("ISOBMFF EXIF past 256 KiB mismatch: %+v", gotLarge)
	}
	if gotLarge.Latitude == nil || math.Abs(*gotLarge.Latitude-35.6894) > 0.01 {
		t.Fatalf("ISOBMFF GPS lat mismatch: %v", gotLarge.Latitude)
	}

	// 2. AVIF with infe v3, iloc v2 (construction_method=1 idat), and exif_tiff_header_offset == 6 ("Exif\x00\x00")
	ftypAvif := makeISOBMFFBox("ftyp", []byte("avif\x00\x00\x00\x00mif1avif"))
	infeV3Payload := make([]byte, 10)
	binary.BigEndian.PutUint32(infeV3Payload[0:4], 7) // item_ID=7
	copy(infeV3Payload[6:10], "Exif")
	infeV3 := makeFullBox("infe", 3, [3]byte{}, infeV3Payload)
	iinfV1Payload := make([]byte, 4+len(infeV3))
	binary.BigEndian.PutUint32(iinfV1Payload[0:4], 1)
	copy(iinfV1Payload[4:], infeV3)
	iinfV1 := makeFullBox("iinf", 1, [3]byte{}, iinfV1Payload)

	exifWithPrefix := make([]byte, 4+6+len(tiffLE))
	binary.BigEndian.PutUint32(exifWithPrefix[0:4], 6)
	copy(exifWithPrefix[4:10], "Exif\x00\x00")
	copy(exifWithPrefix[10:], tiffLE)
	idat := makeISOBMFFBox("idat", exifWithPrefix)

	// iloc v2: offset_size=4, length_size=4, base_offset_size=4, index_size=0; item_count(4), item_ID(4), method(2)=1, data_ref(2)=0, base_offset(4)=0, extent_count(2)=1, off(4)=0, len(4)
	ilocV2Body := make([]byte, 2+4+4+2+2+4+2+4+4)
	ilocV2Body[0] = 0x44
	ilocV2Body[1] = 0x40
	binary.BigEndian.PutUint32(ilocV2Body[2:6], 1)    // item_count=1
	binary.BigEndian.PutUint32(ilocV2Body[6:10], 7)   // item_ID=7
	binary.BigEndian.PutUint16(ilocV2Body[10:12], 1)  // construction_method=1 (idat)
	binary.BigEndian.PutUint16(ilocV2Body[12:14], 0)  // data_ref=0
	binary.BigEndian.PutUint32(ilocV2Body[14:18], 0)  // base_offset=0
	binary.BigEndian.PutUint16(ilocV2Body[18:20], 1)  // extent_count=1
	binary.BigEndian.PutUint32(ilocV2Body[20:24], 0)  // extent_offset=0
	binary.BigEndian.PutUint32(ilocV2Body[24:28], uint32(len(exifWithPrefix)))
	ilocV2 := makeFullBox("iloc", 2, [3]byte{}, ilocV2Body)

	metaAvif := makeFullBox("meta", 0, [3]byte{}, append(append(append([]byte(nil), iinfV1...), ilocV2...), idat...))
	avifBytes := append(ftypAvif, metaAvif...)
	gotAvif := parseImageEXIFBytes(avifBytes)
	if gotAvif.CameraMake != "Apple" || gotAvif.Orientation != 8 {
		t.Fatalf("AVIF idat/v2 EXIF mismatch: %+v", gotAvif)
	}

	// 3. Malformed ISOBMFF inputs must return false cleanly without panicking
	if parseISOBMFFEXIF(nil, nil) {
		t.Fatal("expected false for nil reader/out")
	}
	if parseISOBMFFEXIF(bytes.NewReader([]byte("short")), &PhotoEXIF{}) {
		t.Fatal("expected false for short input")
	}
}

