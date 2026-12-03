package scanner

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// maxEXIFFileRead caps header reads for image dimension & EXIF parsing at 256 KiB
// so multi-megabyte photos are never loaded into memory during library scans.
const maxEXIFFileRead = 256 << 10

const maxTIFFIFDEntries = 512

// PhotoEXIF holds dimensions and camera EXIF metadata extracted from a local photo.
type PhotoEXIF struct {
	Width        int
	Height       int
	DateTaken    *time.Time
	CameraMake   string
	CameraModel  string
	ISO          int
	ExposureTime string
	FNumber      string
	FocalLength  string
}

// Summary formats a concise human-readable EXIF summary string, e.g.:
// "Apple iPhone 15 Pro · f/1.8 · 1/120s · ISO 100 · 4032x3024".
func (p *PhotoEXIF) Summary() string {
	if p == nil {
		return ""
	}
	var parts []string
	cam := p.cameraDisplayName()
	if cam != "" {
		parts = append(parts, cam)
	}
	if p.FNumber != "" {
		parts = append(parts, p.FNumber)
	}
	if p.ExposureTime != "" {
		parts = append(parts, p.ExposureTime)
	}
	if p.FocalLength != "" {
		parts = append(parts, p.FocalLength)
	}
	if p.ISO > 0 {
		parts = append(parts, fmt.Sprintf("ISO %d", p.ISO))
	}
	if p.Width > 0 && p.Height > 0 {
		parts = append(parts, fmt.Sprintf("%dx%d", p.Width, p.Height))
	}
	return strings.Join(parts, " · ")
}

// Tags returns concise taxonomy tags derived from camera metadata.
func (p *PhotoEXIF) Tags() []string {
	if p == nil {
		return nil
	}
	var tags []string
	seen := make(map[string]struct{})
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		key := strings.ToLower(v)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		tags = append(tags, v)
	}
	add(p.CameraMake)
	add(p.CameraModel)
	return tags
}

func (p *PhotoEXIF) cameraDisplayName() string {
	mk := strings.TrimSpace(p.CameraMake)
	md := strings.TrimSpace(p.CameraModel)
	switch {
	case mk == "" && md == "":
		return ""
	case mk == "":
		return md
	case md == "":
		return mk
	case strings.HasPrefix(strings.ToLower(md), strings.ToLower(mk)):
		return md
	default:
		return mk + " " + md
	}
}

// ExtractImageEXIF reads at most maxEXIFFileRead bytes from path and extracts
// image dimensions (JPEG/PNG/GIF via stdlib plus pure-Go WebP fallback) and
// JPEG APP1 EXIF metadata (IFD0 + ExifIFD) without external dependencies.
func ExtractImageEXIF(path string) (*PhotoEXIF, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	header, err := io.ReadAll(io.LimitReader(f, maxEXIFFileRead))
	if err != nil {
		return nil, err
	}
	return parseImageEXIFBytes(header), nil
}

func parseImageEXIFBytes(data []byte) *PhotoEXIF {
	out := &PhotoEXIF{}
	if len(data) == 0 {
		return out
	}

	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		out.Width = cfg.Width
		out.Height = cfg.Height
	} else if w, h, ok := parseWebPDimensions(data); ok {
		out.Width = w
		out.Height = h
	}

	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8 {
		parseJPEGEXIF(data, out)
	}
	return out
}

// parseWebPDimensions extracts width/height from RIFF/WEBP VP8X, VP8L, or VP8 headers.
func parseWebPDimensions(data []byte) (int, int, bool) {
	if len(data) < 30 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8X":
		w := 1 + (int(data[24]) | int(data[25])<<8 | int(data[26])<<16)
		h := 1 + (int(data[27]) | int(data[28])<<8 | int(data[29])<<16)
		if w > 0 && h > 0 {
			return w, h, true
		}
	case "VP8L":
		if data[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(data[21:25])
		w := int(bits&0x3FFF) + 1
		h := int((bits>>14)&0x3FFF) + 1
		if w > 0 && h > 0 {
			return w, h, true
		}
	case "VP8 ":
		if data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
			w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3FFF)
			h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3FFF)
			if w > 0 && h > 0 {
				return w, h, true
			}
		}
	}
	return 0, 0, false
}

func parseJPEGEXIF(data []byte, out *PhotoEXIF) {
	pos := 2
	for pos+2 <= len(data) {
		for pos < len(data) && data[pos] != 0xFF {
			pos++
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			return
		}
		marker := data[pos]
		pos++

		// EOI (0xD9) or SOS (0xDA): stop scanning metadata segments.
		if marker == 0xD9 || marker == 0xDA {
			return
		}
		// Standalone markers without length payload.
		if marker == 0x00 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD8) {
			continue
		}
		if pos+2 > len(data) {
			return
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			return
		}
		payload := data[pos+2 : pos+segLen]
		pos += segLen

		if marker == 0xE1 && len(payload) >= 6 && bytes.Equal(payload[:6], []byte("Exif\x00\x00")) {
			parseTIFFEXIF(payload[6:], out)
			return
		}
	}
}

func parseTIFFEXIF(tiff []byte, out *PhotoEXIF) {
	if len(tiff) < 8 {
		return
	}
	var bo binary.ByteOrder
	switch {
	case tiff[0] == 'I' && tiff[1] == 'I':
		bo = binary.LittleEndian
	case tiff[0] == 'M' && tiff[1] == 'M':
		bo = binary.BigEndian
	default:
		return
	}
	if bo.Uint16(tiff[2:4]) != 42 {
		return
	}
	ifd0Off := int(bo.Uint32(tiff[4:8]))
	if ifd0Off < 8 || ifd0Off+2 > len(tiff) {
		return
	}

	var fallbackDate *time.Time
	var exifIFDOff int

	parseIFD(tiff, bo, ifd0Off, func(tag, typ uint16, count uint32, valField []byte) {
		switch tag {
		case 0x010F: // Make
			if s := readTIFFASCII(tiff, bo, typ, count, valField); s != "" {
				out.CameraMake = s
			}
		case 0x0110: // Model
			if s := readTIFFASCII(tiff, bo, typ, count, valField); s != "" {
				out.CameraModel = s
			}
		case 0x0132: // DateTime
			if s := readTIFFASCII(tiff, bo, typ, count, valField); s != "" {
				if t, ok := parseEXIFDateTime(s); ok {
					fallbackDate = &t
				}
			}
		case 0x8769: // ExifIFDPointer
			if off, ok := readTIFFUint32(tiff, bo, typ, count, valField); ok {
				exifIFDOff = int(off)
			}
		}
	})

	if exifIFDOff >= 8 && exifIFDOff+2 <= len(tiff) {
		parseIFD(tiff, bo, exifIFDOff, func(tag, typ uint16, count uint32, valField []byte) {
			switch tag {
			case 0x9003: // DateTimeOriginal
				if s := readTIFFASCII(tiff, bo, typ, count, valField); s != "" {
					if t, ok := parseEXIFDateTime(s); ok {
						out.DateTaken = &t
					}
				}
			case 0x8827: // ISOSpeedRatings / PhotographicSensitivity
				if v, ok := readTIFFUint32(tiff, bo, typ, count, valField); ok && v > 0 {
					out.ISO = int(v)
				}
			case 0x829A: // ExposureTime
				if num, den, ok := readTIFFRational(tiff, bo, typ, count, valField); ok {
					out.ExposureTime = formatExposureTime(num, den)
				}
			case 0x829D: // FNumber
				if num, den, ok := readTIFFRational(tiff, bo, typ, count, valField); ok {
					out.FNumber = formatFNumber(num, den)
				}
			case 0x920A: // FocalLength
				if num, den, ok := readTIFFRational(tiff, bo, typ, count, valField); ok {
					out.FocalLength = formatFocalLength(num, den)
				}
			}
		})
	}

	if out.DateTaken == nil && fallbackDate != nil {
		out.DateTaken = fallbackDate
	}
}

func parseIFD(tiff []byte, bo binary.ByteOrder, offset int, visit func(tag, typ uint16, count uint32, valField []byte)) {
	if offset < 0 || offset+2 > len(tiff) {
		return
	}
	numEntries := int(bo.Uint16(tiff[offset : offset+2]))
	if numEntries <= 0 {
		return
	}
	if numEntries > maxTIFFIFDEntries {
		numEntries = maxTIFFIFDEntries
	}
	pos := offset + 2
	for i := 0; i < numEntries; i++ {
		if pos+12 > len(tiff) {
			return
		}
		tag := bo.Uint16(tiff[pos : pos+2])
		typ := bo.Uint16(tiff[pos+2 : pos+4])
		count := bo.Uint32(tiff[pos+4 : pos+8])
		valField := tiff[pos+8 : pos+12]
		visit(tag, typ, count, valField)
		pos += 12
	}
}

func readTIFFASCII(tiff []byte, bo binary.ByteOrder, typ uint16, count uint32, valField []byte) string {
	// Type 2 = ASCII
	if typ != 2 || count == 0 || count > uint32(len(tiff)) {
		return ""
	}
	var raw []byte
	if count <= 4 {
		raw = valField[:count]
	} else {
		off := bo.Uint32(valField)
		if uint64(off)+uint64(count) > uint64(len(tiff)) {
			return ""
		}
		raw = tiff[off : off+count]
	}
	raw = bytes.TrimRight(raw, "\x00")
	return strings.TrimSpace(string(raw))
}

func readTIFFUint32(tiff []byte, bo binary.ByteOrder, typ uint16, count uint32, valField []byte) (uint32, bool) {
	if count == 0 || len(valField) < 4 {
		return 0, false
	}
	switch typ {
	case 3: // SHORT (uint16)
		if count > 2 {
			off := bo.Uint32(valField[:4])
			if uint64(off)+2 > uint64(len(tiff)) {
				return 0, false
			}
			return uint32(bo.Uint16(tiff[off : off+2])), true
		}
		return uint32(bo.Uint16(valField[:2])), true
	case 4: // LONG (uint32)
		if count > 1 {
			off := bo.Uint32(valField[:4])
			if uint64(off)+4 > uint64(len(tiff)) {
				return 0, false
			}
			return bo.Uint32(tiff[off : off+4]), true
		}
		return bo.Uint32(valField[:4]), true
	default:
		return 0, false
	}
}

func readTIFFRational(tiff []byte, bo binary.ByteOrder, typ uint16, count uint32, valField []byte) (uint32, uint32, bool) {
	// Type 5 = RATIONAL (two uint32s: numerator, denominator)
	if typ != 5 || count == 0 {
		return 0, 0, false
	}
	off := bo.Uint32(valField)
	if uint64(off)+8 > uint64(len(tiff)) {
		return 0, 0, false
	}
	num := bo.Uint32(tiff[off : off+4])
	den := bo.Uint32(tiff[off+4 : off+8])
	if den == 0 {
		return 0, 0, false
	}
	return num, den, true
}

func parseEXIFDateTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "0000:00:00") {
		return time.Time{}, false
	}
	t, err := time.Parse("2006:01:02 15:04:05", s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func formatExposureTime(num, den uint32) string {
	if num == 0 || den == 0 {
		return ""
	}
	if num >= den {
		sec := float64(num) / float64(den)
		return trimDecimalZero(strconv.FormatFloat(sec, 'f', 1, 64)) + "s"
	}
	inv := int(math.Round(float64(den) / float64(num)))
	if inv <= 1 {
		return "1s"
	}
	return fmt.Sprintf("1/%ds", inv)
}

func formatFNumber(num, den uint32) string {
	if num == 0 || den == 0 {
		return ""
	}
	val := float64(num) / float64(den)
	return "f/" + trimDecimalZero(strconv.FormatFloat(val, 'f', 1, 64))
}

func formatFocalLength(num, den uint32) string {
	if num == 0 || den == 0 {
		return ""
	}
	val := float64(num) / float64(den)
	return trimDecimalZero(strconv.FormatFloat(val, 'f', 1, 64)) + "mm"
}

func trimDecimalZero(s string) string {
	return strings.TrimSuffix(s, ".0")
}
