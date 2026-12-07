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
	Orientation  int
	Latitude     *float64
	Longitude    *float64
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

// maxISOBMFFMetaBytes caps in-memory reads of an ISOBMFF meta box at 2 MiB.
const maxISOBMFFMetaBytes = 2 << 20

// ExtractImageEXIF reads at most maxEXIFFileRead bytes from path and extracts
// image dimensions (JPEG/PNG/GIF via stdlib plus pure-Go WebP fallback) and
// JPEG APP1 / ISOBMFF (HEIC/AVIF) EXIF metadata (IFD0 + ExifIFD + GPS) without external dependencies.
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
	if len(header) >= 12 && string(header[4:8]) == "ftyp" {
		out := &PhotoEXIF{}
		if !parseISOBMFFEXIF(f, out) {
			if idx := bytes.Index(header, []byte("Exif\x00\x00")); idx >= 0 && idx+6 < len(header) {
				parseTIFFEXIF(header[idx+6:], out)
			}
		}
		return out, nil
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
	} else if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		if !parseISOBMFFEXIF(bytes.NewReader(data), out) {
			if idx := bytes.Index(data, []byte("Exif\x00\x00")); idx >= 0 && idx+6 < len(data) {
				parseTIFFEXIF(data[idx+6:], out)
			}
		}
	}
	return out
}

type isobmffExtent struct {
	offset uint64
	length uint64
}

func parseISOBMFFEXIF(rs io.ReadSeeker, out *PhotoEXIF) bool {
	if rs == nil || out == nil {
		return false
	}
	fileSize, err := rs.Seek(0, io.SeekEnd)
	if err != nil || fileSize < 12 {
		return false
	}
	var pos int64
	var hdr [16]byte
	for boxes := 0; boxes < 256 && pos+8 <= fileSize; boxes++ {
		if _, err := rs.Seek(pos, io.SeekStart); err != nil {
			return false
		}
		if _, err := io.ReadFull(rs, hdr[:8]); err != nil {
			return false
		}
		boxSize := uint64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		hdrLen := int64(8)
		if boxSize == 1 {
			if pos+16 > fileSize {
				return false
			}
			if _, err := io.ReadFull(rs, hdr[8:16]); err != nil {
				return false
			}
			boxSize = binary.BigEndian.Uint64(hdr[8:16])
			hdrLen = 16
		} else if boxSize == 0 {
			boxSize = uint64(fileSize - pos)
		}
		if boxSize < uint64(hdrLen) || boxSize > uint64(fileSize-pos) {
			return false
		}
		if boxType == "meta" {
			payloadSize := int64(boxSize) - hdrLen
			if payloadSize > 4 && payloadSize <= maxISOBMFFMetaBytes {
				metaBuf := make([]byte, payloadSize)
				if _, err := io.ReadFull(rs, metaBuf); err == nil {
					if parseISOBMFFMeta(metaBuf, rs, fileSize, out) {
						return true
					}
				}
			}
		}
		pos += int64(boxSize)
	}
	return false
}

func parseISOBMFFMeta(meta []byte, rs io.ReadSeeker, fileSize int64, out *PhotoEXIF) bool {
	if len(meta) <= 4 {
		return false
	}
	var iinfData, ilocData, idatData []byte
	pos := 4 // skip FullBox version (1) + flags (3)
	for pos+8 <= len(meta) {
		boxType, payload, next, ok := readISOBMFFChildBox(meta, pos)
		if !ok {
			break
		}
		switch boxType {
		case "iinf":
			iinfData = payload
		case "iloc":
			ilocData = payload
		case "idat":
			idatData = payload
		}
		pos = next
	}
	if len(iinfData) == 0 || len(ilocData) == 0 {
		return false
	}
	exifID, ok := findISOBMFFExifItemID(iinfData)
	if !ok {
		return false
	}
	method, extents, ok := findISOBMFFItemLocations(ilocData, exifID)
	if !ok || len(extents) == 0 {
		return false
	}

	var exifBuf bytes.Buffer
	remaining := uint64(maxEXIFFileRead)
	switch method {
	case 0: // file offset
		for _, ext := range extents {
			if ext.length == 0 || remaining == 0 {
				continue
			}
			toRead := ext.length
			if toRead > remaining {
				toRead = remaining
			}
			if ext.offset > uint64(fileSize) || toRead > uint64(fileSize)-ext.offset {
				return false
			}
			if _, err := rs.Seek(int64(ext.offset), io.SeekStart); err != nil {
				return false
			}
			chunk := make([]byte, toRead)
			if _, err := io.ReadFull(rs, chunk); err != nil {
				return false
			}
			exifBuf.Write(chunk)
			remaining -= toRead
		}
	case 1: // idat offset
		for _, ext := range extents {
			if ext.length == 0 || remaining == 0 {
				continue
			}
			toRead := ext.length
			if toRead > remaining {
				toRead = remaining
			}
			if ext.offset > uint64(len(idatData)) || toRead > uint64(len(idatData))-ext.offset {
				return false
			}
			exifBuf.Write(idatData[ext.offset : ext.offset+toRead])
			remaining -= toRead
		}
	default:
		return false
	}

	payload := exifBuf.Bytes()
	if len(payload) < 4 {
		return false
	}
	// ISO/IEC 23008-12 Annex A.2.1: 4-byte exif_tiff_header_offset precedes the TIFF header
	// (0 means TIFF header II*\0 or MM\0* starts immediately at byte 4; 6 skips "Exif\x00\x00").
	tiffOff := binary.BigEndian.Uint32(payload[0:4])
	start := uint64(4) + uint64(tiffOff)
	if start+8 > uint64(len(payload)) {
		return false
	}
	parseTIFFEXIF(payload[start:], out)
	return true
}

func readISOBMFFChildBox(buf []byte, pos int) (string, []byte, int, bool) {
	if pos < 0 || pos+8 > len(buf) {
		return "", nil, 0, false
	}
	size := uint64(binary.BigEndian.Uint32(buf[pos : pos+4]))
	boxType := string(buf[pos+4 : pos+8])
	hdrLen := 8
	if size == 1 {
		if pos+16 > len(buf) {
			return "", nil, 0, false
		}
		size = binary.BigEndian.Uint64(buf[pos+8 : pos+16])
		hdrLen = 16
	} else if size == 0 {
		size = uint64(len(buf) - pos)
	}
	if size < uint64(hdrLen) || size > uint64(len(buf)-pos) {
		return "", nil, 0, false
	}
	end := pos + int(size)
	return boxType, buf[pos+hdrLen : end], end, true
}

func findISOBMFFExifItemID(iinf []byte) (uint32, bool) {
	if len(iinf) < 6 {
		return 0, false
	}
	version := iinf[0]
	var count uint32
	pos := 4
	if version == 0 {
		count = uint32(binary.BigEndian.Uint16(iinf[4:6]))
		pos = 6
	} else {
		if len(iinf) < 8 {
			return 0, false
		}
		count = binary.BigEndian.Uint32(iinf[4:8])
		pos = 8
	}
	if count > 4096 {
		count = 4096
	}
	for i := uint32(0); i < count && pos+8 <= len(iinf); i++ {
		boxType, payload, next, ok := readISOBMFFChildBox(iinf, pos)
		if !ok {
			break
		}
		pos = next
		if boxType != "infe" || len(payload) < 4 {
			continue
		}
		infeVer := payload[0]
		switch infeVer {
		case 2:
			if len(payload) >= 12 && string(payload[8:12]) == "Exif" {
				return uint32(binary.BigEndian.Uint16(payload[4:6])), true
			}
		case 3:
			if len(payload) >= 14 && string(payload[10:14]) == "Exif" {
				return binary.BigEndian.Uint32(payload[4:8]), true
			}
		}
	}
	return 0, false
}

func findISOBMFFItemLocations(iloc []byte, targetID uint32) (uint16, []isobmffExtent, bool) {
	if len(iloc) < 8 {
		return 0, nil, false
	}
	version := iloc[0]
	offsetSize := int(iloc[4] >> 4)
	lengthSize := int(iloc[4] & 0x0F)
	baseOffsetSize := int(iloc[5] >> 4)
	indexSize := 0
	if version == 1 || version == 2 {
		indexSize = int(iloc[5] & 0x0F)
	}
	if !isValidISOBMFFFieldSize(offsetSize) || !isValidISOBMFFFieldSize(lengthSize) ||
		!isValidISOBMFFFieldSize(baseOffsetSize) || !isValidISOBMFFFieldSize(indexSize) {
		return 0, nil, false
	}

	pos := 6
	var itemCount uint32
	if version < 2 {
		itemCount = uint32(binary.BigEndian.Uint16(iloc[pos : pos+2]))
		pos += 2
	} else {
		if len(iloc) < pos+4 {
			return 0, nil, false
		}
		itemCount = binary.BigEndian.Uint32(iloc[pos : pos+4])
		pos += 4
	}
	if itemCount > 4096 {
		itemCount = 4096
	}

	for i := uint32(0); i < itemCount; i++ {
		var itemID uint32
		if version < 2 {
			if pos+2 > len(iloc) {
				return 0, nil, false
			}
			itemID = uint32(binary.BigEndian.Uint16(iloc[pos : pos+2]))
			pos += 2
		} else {
			if pos+4 > len(iloc) {
				return 0, nil, false
			}
			itemID = binary.BigEndian.Uint32(iloc[pos : pos+4])
			pos += 4
		}

		var method uint16
		if version == 1 || version == 2 {
			if pos+2 > len(iloc) {
				return 0, nil, false
			}
			method = binary.BigEndian.Uint16(iloc[pos:pos+2]) & 0x000F
			pos += 2
		}
		if pos+2 > len(iloc) {
			return 0, nil, false
		}
		dataRefIdx := binary.BigEndian.Uint16(iloc[pos : pos+2])
		pos += 2

		baseOffset, ok := readISOBMFFUint(iloc, &pos, baseOffsetSize)
		if !ok || pos+2 > len(iloc) {
			return 0, nil, false
		}
		extentCount := int(binary.BigEndian.Uint16(iloc[pos : pos+2]))
		pos += 2

		var extents []isobmffExtent
		matched := itemID == targetID && dataRefIdx == 0 && (method == 0 || method == 1)
		if matched && extentCount > 0 {
			extents = make([]isobmffExtent, 0, extentCount)
		}
		for e := 0; e < extentCount; e++ {
			if indexSize > 0 {
				if _, ok := readISOBMFFUint(iloc, &pos, indexSize); !ok {
					return 0, nil, false
				}
			}
			extOff, ok1 := readISOBMFFUint(iloc, &pos, offsetSize)
			extLen, ok2 := readISOBMFFUint(iloc, &pos, lengthSize)
			if !ok1 || !ok2 {
				return 0, nil, false
			}
			if matched {
				extents = append(extents, isobmffExtent{
					offset: baseOffset + extOff,
					length: extLen,
				})
			}
		}
		if matched && len(extents) > 0 {
			return method, extents, true
		}
	}
	return 0, nil, false
}

func isValidISOBMFFFieldSize(n int) bool {
	return n == 0 || n == 4 || n == 8
}

func readISOBMFFUint(buf []byte, pos *int, size int) (uint64, bool) {
	if *pos+size > len(buf) {
		return 0, false
	}
	var v uint64
	switch size {
	case 0:
		return 0, true
	case 4:
		v = uint64(binary.BigEndian.Uint32(buf[*pos : *pos+4]))
	case 8:
		v = binary.BigEndian.Uint64(buf[*pos : *pos+8])
	default:
		return 0, false
	}
	*pos += size
	return v, true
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
	var gpsIFDOff int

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
		case 0x0112: // Orientation
			if v, ok := readTIFFUint32(tiff, bo, typ, count, valField); ok && v >= 1 && v <= 8 {
				out.Orientation = int(v)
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
		case 0x8825: // GPSInfoIFDPointer
			if off, ok := readTIFFUint32(tiff, bo, typ, count, valField); ok {
				gpsIFDOff = int(off)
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

	if gpsIFDOff >= 8 && gpsIFDOff+2 <= len(tiff) {
		parseGPSIFD(tiff, bo, gpsIFDOff, out)
	}

	if out.DateTaken == nil && fallbackDate != nil {
		out.DateTaken = fallbackDate
	}
}

func parseGPSIFD(tiff []byte, bo binary.ByteOrder, offset int, out *PhotoEXIF) {
	var latRef, lonRef string
	var latDMS, lonDMS []float64
	var hasLat, hasLon bool

	parseIFD(tiff, bo, offset, func(tag, typ uint16, count uint32, valField []byte) {
		switch tag {
		case 0x0001: // GPSLatitudeRef ("N" or "S")
			latRef = strings.ToUpper(strings.TrimSpace(readTIFFASCII(tiff, bo, typ, count, valField)))
		case 0x0002: // GPSLatitude (3 RATIONALs: deg, min, sec)
			if vals, ok := readTIFFRationalSlice(tiff, bo, typ, count, valField, 3); ok {
				latDMS = vals
				hasLat = true
			}
		case 0x0003: // GPSLongitudeRef ("E" or "W")
			lonRef = strings.ToUpper(strings.TrimSpace(readTIFFASCII(tiff, bo, typ, count, valField)))
		case 0x0004: // GPSLongitude (3 RATIONALs: deg, min, sec)
			if vals, ok := readTIFFRationalSlice(tiff, bo, typ, count, valField, 3); ok {
				lonDMS = vals
				hasLon = true
			}
		}
	})

	if hasLat && (latRef == "" || latRef == "N" || latRef == "S") {
		lat := dmsToDecimal(latDMS[0], latDMS[1], latDMS[2], latRef == "S")
		if !math.IsNaN(lat) && !math.IsInf(lat, 0) && lat >= -90 && lat <= 90 {
			out.Latitude = &lat
		}
	}
	if hasLon && (lonRef == "" || lonRef == "E" || lonRef == "W") {
		lon := dmsToDecimal(lonDMS[0], lonDMS[1], lonDMS[2], lonRef == "W")
		if !math.IsNaN(lon) && !math.IsInf(lon, 0) && lon >= -180 && lon <= 180 {
			out.Longitude = &lon
		}
	}
}

func dmsToDecimal(deg, min, sec float64, negative bool) float64 {
	v := deg + min/60.0 + sec/3600.0
	if negative {
		v = -v
	}
	return v
}

func readTIFFRationalSlice(tiff []byte, bo binary.ByteOrder, typ uint16, count uint32, valField []byte, expected int) ([]float64, bool) {
	if typ != 5 || expected <= 0 || count < uint32(expected) {
		return nil, false
	}
	off := bo.Uint32(valField)
	if uint64(off)+uint64(expected)*8 > uint64(len(tiff)) {
		return nil, false
	}
	vals := make([]float64, expected)
	for i := 0; i < expected; i++ {
		base := int(off) + i*8
		num := bo.Uint32(tiff[base : base+4])
		den := bo.Uint32(tiff[base+4 : base+8])
		if den == 0 {
			return nil, false
		}
		vals[i] = float64(num) / float64(den)
	}
	return vals, true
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
