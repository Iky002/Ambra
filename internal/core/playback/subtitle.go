package playback

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

const (
	maxSubtitleFileSize       = 16 << 20  // 16 MiB for text subtitles
	MaxBitmapSubtitleFileSize = 128 << 20 // 128 MiB for binary bitmap subtitles (e.g. Blu-ray PGS .sup)
	maxSubtitleLineSize       = 4 * 1024 * 1024
)

// IsBitmapSubtitleExt reports whether the extension (with or without leading dot) is a binary bitmap subtitle format.
func IsBitmapSubtitleExt(ext string) bool {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), ".")) {
	case "sup", "pgssub":
		return true
	default:
		return false
	}
}

func subtitleMaxSizeForPath(filePath string) int64 {
	if IsBitmapSubtitleExt(filepath.Ext(filePath)) {
		return MaxBitmapSubtitleFileSize
	}
	return maxSubtitleFileSize
}

func readLimitedSubtitleFile(filePath string) ([]byte, error) {
	maxSize := subtitleMaxSizeForPath(filePath)
	fi, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("subtitle file is not a regular file")
	}
	if fi.Size() > maxSize {
		return nil, fmt.Errorf("subtitle file exceeds maximum size of %d bytes", maxSize)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fStat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fStat.Mode().IsRegular() {
		return nil, fmt.Errorf("subtitle file is not a regular file")
	}
	if fStat.Size() > maxSize {
		return nil, fmt.Errorf("subtitle file exceeds maximum size of %d bytes", maxSize)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxSize {
		return nil, fmt.Errorf("subtitle file exceeds maximum size of %d bytes", maxSize)
	}
	return raw, nil
}

// SubtitleTrackEvent matches Emby's .js subtitle JSON format.
type SubtitleTrackEvent struct {
	ID                 string `json:"Id"`
	Text               string `json:"Text"`
	StartPositionTicks int64  `json:"StartPositionTicks"`
	EndPositionTicks   int64  `json:"EndPositionTicks"`
}

type SubtitleTrackInfo struct {
	TrackEvents []SubtitleTrackEvent `json:"TrackEvents"`
}

var (
	// Matches both HH:MM:SS[.,]mmm and short WebVTT MM:SS[.,]mmm timestamps.
	reSRTTime = regexp.MustCompile(`(?:(\d{1,2}):)?(\d{2}):(\d{2})[,.](\d{3})\s*-->\s*(?:(\d{1,2}):)?(\d{2}):(\d{2})[,.](\d{3})`)
	reASSTags = regexp.MustCompile(`\{[^}]*\}`)
)

const vttHLSTimestampMapLine = "X-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000"

// InjectVTTTimestampMap ensures a WebVTT payload includes the RFC 8216 X-TIMESTAMP-MAP header
// immediately after the WEBVTT signature line for HLS subtitle synchronization.
func InjectVTTTimestampMap(vtt []byte) []byte {
	text := string(vtt)
	hasBOM := strings.HasPrefix(text, "\xef\xbb\xbf")
	trimmed := strings.TrimPrefix(text, "\xef\xbb\xbf")
	normalized := strings.ReplaceAll(trimmed, "\r\n", "\n")
	head := normalized
	if len(head) > 512 {
		head = head[:512]
	}
	if strings.Contains(head, "X-TIMESTAMP-MAP") {
		return vtt
	}
	var out strings.Builder
	if hasBOM {
		out.WriteString("\xef\xbb\xbf")
	}
	if idx := strings.IndexByte(normalized, '\n'); idx >= 0 && strings.HasPrefix(strings.TrimSpace(normalized[:idx]), "WEBVTT") {
		out.WriteString(normalized[:idx])
		out.WriteByte('\n')
		out.WriteString(vttHLSTimestampMapLine)
		out.WriteString(normalized[idx:])
		return []byte(out.String())
	}
	if strings.HasPrefix(strings.TrimSpace(normalized), "WEBVTT") {
		out.WriteString(normalized)
		out.WriteByte('\n')
		out.WriteString(vttHLSTimestampMapLine)
		out.WriteString("\n\n")
		return []byte(out.String())
	}
	out.WriteString("WEBVTT\n")
	out.WriteString(vttHLSTimestampMapLine)
	out.WriteString("\n\n")
	out.WriteString(normalized)
	return []byte(out.String())
}

// ServeSubtitle loads a subtitle file from disk and converts it on the fly if targetFormat differs.
// Supports passthrough (.ass/.ssa/.sup/.srt/.vtt), SRT/ASS -> WebVTT, and Emby .js JSON.
func ServeSubtitle(filePath, targetFormat string, startPositionTicks int64) (string, []byte, error) {
	return ServeSubtitleWithVTTTimeMap(filePath, targetFormat, startPositionTicks, false)
}

func isTextSubtitleExt(ext string) bool {
	switch ext {
	case "srt", "ass", "ssa", "vtt", "webvtt", "sub":
		return true
	default:
		return false
	}
}

// ServeSubtitleWithVTTTimeMap loads and converts a subtitle file, optionally injecting
// X-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000 when serving WebVTT for HLS playback.
func ServeSubtitleWithVTTTimeMap(filePath, targetFormat string, startPositionTicks int64, addVttTimeMap bool) (string, []byte, error) {
	raw, err := readLimitedSubtitleFile(filePath)
	if err != nil {
		return "", nil, err
	}

	srcExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(filePath), "."))
	dst := strings.ToLower(strings.TrimPrefix(targetFormat, "."))
	if dst == "" {
		dst = srcExt
	}

	if isTextSubtitleExt(srcExt) {
		raw = DecodeSubtitleToUTF8(raw, inferSubtitleLangHintFromPath(filePath))
	}

	// Passthrough when source and target formats match (and no time offset requested)
	if dst == srcExt && startPositionTicks == 0 {
		if addVttTimeMap && (dst == "vtt" || dst == "webvtt") {
			return subtitleContentType(dst), InjectVTTTimestampMap(raw), nil
		}
		return subtitleContentType(dst), raw, nil
	}
	// Binary PGS (.sup / pgssub) is served verbatim; converting text subtitles to PGS is unsupported.
	if srcExt == "sup" || srcExt == "pgssub" {
		return "application/octet-stream", raw, nil
	}
	if dst == "sup" || dst == "pgssub" {
		return "", nil, fmt.Errorf("cannot convert %q subtitle to binary PGS (%s)", srcExt, dst)
	}
	// ASS/SSA -> ASS/SSA: passthrough if no offset, else shift Dialogue timestamps in-place
	if (srcExt == "ass" || srcExt == "ssa") && (dst == "ass" || dst == "ssa") {
		if startPositionTicks <= 0 {
			return subtitleContentType(dst), raw, nil
		}
		shifted, err := shiftASS(string(raw), startPositionTicks)
		if err != nil {
			return "", nil, err
		}
		return subtitleContentType(dst), []byte(shifted), nil
	}

	// Parse cues from SRT / VTT / ASS for conversion to VTT, SRT, or Emby .js
	var events []SubtitleTrackEvent
	switch srcExt {
	case "srt", "vtt":
		events = parseSRTOrVTT(string(raw), startPositionTicks)
	case "ass", "ssa":
		events, err = parseASS(string(raw), startPositionTicks)
		if err != nil {
			return "", nil, err
		}
	default:
		return subtitleContentType(srcExt), raw, nil
	}

	switch dst {
	case "vtt", "webvtt":
		rendered := []byte(renderWebVTT(events))
		if addVttTimeMap {
			rendered = InjectVTTTimestampMap(rendered)
		}
		return "text/vtt; charset=utf-8", rendered, nil
	case "srt", "subrip":
		return "application/x-subrip; charset=utf-8", []byte(renderSRT(events)), nil
	case "js", "json":
		data, err := json.Marshal(SubtitleTrackInfo{TrackEvents: events})
		return "application/json; charset=utf-8", data, err
	default:
		return subtitleContentType(srcExt), raw, nil
	}
}

func subtitleContentType(ext string) string {
	switch strings.ToLower(ext) {
	case "vtt", "webvtt":
		return "text/vtt; charset=utf-8"
	case "srt":
		return "application/x-subrip; charset=utf-8"
	case "ass", "ssa":
		return "text/x-ssa; charset=utf-8"
	case "js", "json":
		return "application/json; charset=utf-8"
	case "sup", "pgssub":
		return "application/octet-stream"
	default:
		return "text/plain; charset=utf-8"
	}
}

func parseSRTOrVTT(content string, offsetTicks int64) []SubtitleTrackEvent {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")

	var events []SubtitleTrackEvent
	seq := 1
	inCue := false
	var startMs, endMs int64
	var textLines []string

	flushCue := func() {
		if !inCue {
			return
		}
		inCue = false
		if len(textLines) == 0 {
			return
		}
		startTicks := startMs*10_000 - offsetTicks
		endTicks := endMs*10_000 - offsetTicks
		text := strings.Join(textLines, "\n")
		textLines = textLines[:0]
		if endTicks <= 0 {
			return
		}
		if startTicks < 0 {
			startTicks = 0
		}
		events = append(events, SubtitleTrackEvent{
			ID:                 strconv.Itoa(seq),
			Text:               text,
			StartPositionTicks: startTicks,
			EndPositionTicks:   endTicks,
		})
		seq++
	}

	for _, rawLine := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			flushCue()
			continue
		}
		if !inCue {
			if m := reSRTTime.FindStringSubmatch(trimmed); m != nil {
				startMs = hmsmsToMs(m[1], m[2], m[3], m[4])
				endMs = hmsmsToMs(m[5], m[6], m[7], m[8])
				inCue = true
				textLines = textLines[:0]
			}
			continue
		}
		// If a malformed file omits a blank line between cues and starts a new timestamp directly:
		if m := reSRTTime.FindStringSubmatch(trimmed); m != nil {
			flushCue()
			startMs = hmsmsToMs(m[1], m[2], m[3], m[4])
			endMs = hmsmsToMs(m[5], m[6], m[7], m[8])
			inCue = true
			textLines = textLines[:0]
			continue
		}
		textLines = append(textLines, rawLine)
	}
	flushCue()
	return events
}

type assEventFormat struct {
	startIdx   int
	endIdx     int
	textIdx    int
	fieldCount int
}

func defaultASSEventFormat() assEventFormat {
	return assEventFormat{startIdx: 1, endIdx: 2, textIdx: 9, fieldCount: 10}
}

func parseASSEventFormat(line string) (assEventFormat, bool) {
	body := strings.TrimSpace(strings.TrimPrefix(line, "Format:"))
	if body == "" {
		return assEventFormat{}, false
	}
	cols := strings.Split(body, ",")
	fmtSpec := assEventFormat{startIdx: -1, endIdx: -1, textIdx: -1, fieldCount: len(cols)}
	for i, c := range cols {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "start":
			fmtSpec.startIdx = i
		case "end":
			fmtSpec.endIdx = i
		case "text":
			fmtSpec.textIdx = i
		}
	}
	if fmtSpec.startIdx < 0 || fmtSpec.endIdx < 0 || fmtSpec.textIdx < 0 {
		return assEventFormat{}, false
	}
	return fmtSpec, true
}

func parseASS(content string, offsetTicks int64) ([]SubtitleTrackEvent, error) {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 0, 64*1024), maxSubtitleLineSize)
	var events []SubtitleTrackEvent
	seq := 1
	inEvents := false
	evFmt := defaultASSEventFormat()

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEvents = strings.EqualFold(line, "[Events]")
			continue
		}
		if inEvents && strings.HasPrefix(line, "Format:") {
			if parsed, ok := parseASSEventFormat(line); ok {
				evFmt = parsed
			}
			continue
		}
		if !strings.HasPrefix(line, "Dialogue:") {
			continue
		}
		body := strings.TrimSpace(strings.TrimPrefix(line, "Dialogue:"))
		parts := strings.SplitN(body, ",", evFmt.fieldCount)
		if len(parts) < evFmt.fieldCount {
			continue
		}
		startMs := parseASSTimeMs(parts[evFmt.startIdx])
		endMs := parseASSTimeMs(parts[evFmt.endIdx])
		startTicks := startMs*10_000 - offsetTicks
		endTicks := endMs*10_000 - offsetTicks
		if endTicks <= 0 {
			continue
		}
		if startTicks < 0 {
			startTicks = 0
		}
		text := reASSTags.ReplaceAllString(parts[evFmt.textIdx], "")
		text = strings.ReplaceAll(text, `\N`, "\n")
		text = strings.ReplaceAll(text, `\n`, "\n")
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		events = append(events, SubtitleTrackEvent{
			ID:                 strconv.Itoa(seq),
			Text:               text,
			StartPositionTicks: startTicks,
			EndPositionTicks:   endTicks,
		})
		seq++
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan ASS subtitle: %w", err)
	}
	return events, nil
}

func shiftASS(content string, offsetTicks int64) (string, error) {
	hasBOM := strings.HasPrefix(content, "\xef\xbb\xbf")
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 0, 64*1024), maxSubtitleLineSize)
	var b strings.Builder
	if hasBOM {
		b.WriteString("\xef\xbb\xbf")
	}
	inEvents := false
	evFmt := defaultASSEventFormat()
	for sc.Scan() {
		rawLine := sc.Text()
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inEvents = strings.EqualFold(trimmed, "[Events]")
			b.WriteString(rawLine)
			b.WriteByte('\n')
			continue
		}
		if inEvents && strings.HasPrefix(trimmed, "Format:") {
			if parsed, ok := parseASSEventFormat(trimmed); ok {
				evFmt = parsed
			}
			b.WriteString(rawLine)
			b.WriteByte('\n')
			continue
		}
		if !strings.HasPrefix(trimmed, "Dialogue:") {
			b.WriteString(rawLine)
			b.WriteByte('\n')
			continue
		}
		body := strings.TrimSpace(strings.TrimPrefix(trimmed, "Dialogue:"))
		parts := strings.SplitN(body, ",", evFmt.fieldCount)
		if len(parts) < evFmt.fieldCount {
			b.WriteString(rawLine)
			b.WriteByte('\n')
			continue
		}
		startMs := parseASSTimeMs(parts[evFmt.startIdx])
		endMs := parseASSTimeMs(parts[evFmt.endIdx])
		startTicks := startMs*10_000 - offsetTicks
		endTicks := endMs*10_000 - offsetTicks
		if endTicks <= 0 {
			continue
		}
		if startTicks < 0 {
			startTicks = 0
		}
		parts[evFmt.startIdx] = formatASSTime(startTicks / 10_000)
		parts[evFmt.endIdx] = formatASSTime(endTicks / 10_000)
		b.WriteString("Dialogue: ")
		b.WriteString(strings.Join(parts, ","))
		b.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("scan ASS subtitle: %w", err)
	}
	return b.String(), nil
}

func formatASSTime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	cs := (ms % 1000) / 10
	sec := (ms / 1000) % 60
	min := (ms / 60000) % 60
	hour := ms / 3600000
	return fmt.Sprintf("%d:%02d:%02d.%02d", hour, min, sec, cs)
}

func renderWebVTT(events []SubtitleTrackEvent) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, ev := range events {
		b.WriteString(formatVTTTime(ev.StartPositionTicks / 10_000))
		b.WriteString(" --> ")
		b.WriteString(formatVTTTime(ev.EndPositionTicks / 10_000))
		b.WriteString("\n")
		b.WriteString(ev.Text)
		b.WriteString("\n\n")
	}
	return b.String()
}

func renderSRT(events []SubtitleTrackEvent) string {
	var b strings.Builder
	for i, ev := range events {
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteByte('\n')
		b.WriteString(formatSRTTime(ev.StartPositionTicks / 10_000))
		b.WriteString(" --> ")
		b.WriteString(formatSRTTime(ev.EndPositionTicks / 10_000))
		b.WriteByte('\n')
		b.WriteString(ev.Text)
		b.WriteString("\n\n")
	}
	return b.String()
}

func formatSRTTime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	rem := ms % 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, rem)
}

func hmsmsToMs(h, m, s, ms string) int64 {
	hh, _ := strconv.ParseInt(h, 10, 64)
	mm, _ := strconv.ParseInt(m, 10, 64)
	ss, _ := strconv.ParseInt(s, 10, 64)
	msVal, _ := strconv.ParseInt(ms, 10, 64)
	return ((hh*60+mm)*60+ss)*1000 + msVal
}

func parseASSTimeMs(s string) int64 {
	// Format: H:MM:SS.c / H:MM:SS.cc / H:MM:SS.mmm
	s = strings.TrimSpace(s)
	dot := strings.IndexAny(s, ".,")
	var fracMs int64
	hms := s
	if dot != -1 {
		fracStr := strings.TrimSpace(s[dot+1:])
		hms = s[:dot]
		if len(fracStr) > 3 {
			fracStr = fracStr[:3]
		}
		if v, err := strconv.ParseInt(fracStr, 10, 64); err == nil && v > 0 {
			switch len(fracStr) {
			case 1:
				fracMs = v * 100
			case 2:
				fracMs = v * 10
			default:
				fracMs = v
			}
		}
	}
	parts := strings.Split(hms, ":")
	if len(parts) != 3 {
		return 0
	}
	hh, _ := strconv.ParseInt(parts[0], 10, 64)
	mm, _ := strconv.ParseInt(parts[1], 10, 64)
	ss, _ := strconv.ParseInt(parts[2], 10, 64)
	return ((hh*60+mm)*60+ss)*1000 + fracMs
}

func formatVTTTime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	rem := ms % 1000
	return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, rem)
}

// DecodeSubtitleToUTF8 converts raw subtitle bytes (UTF-8 with/without BOM,
// UTF-16LE/BE with/without BOM, GB18030/GBK/GB2312, or Big5) to clean UTF-8 without BOM.
func DecodeSubtitleToUTF8(raw []byte, langHint string) []byte {
	if len(raw) == 0 {
		return nil
	}

	// 1. UTF-8 BOM
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		trimmed := raw[3:]
		if utf8.Valid(trimmed) {
			return trimmed
		}
		raw = trimmed
	}

	// 2. UTF-16LE / UTF-16BE with BOM
	if bytes.HasPrefix(raw, []byte{0xFF, 0xFE}) {
		if out, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder().Bytes(raw); err == nil {
			return stripUTF8BOM(out)
		}
	}
	if bytes.HasPrefix(raw, []byte{0xFE, 0xFF}) {
		if out, err := unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder().Bytes(raw); err == nil {
			return stripUTF8BOM(out)
		}
	}

	// 3. BOM-less UTF-16LE / UTF-16BE heuristic (alternating NUL bytes on ASCII cues)
	if endian, isUTF16 := detectBOMLessUTF16(raw); isUTF16 {
		if out, err := unicode.UTF16(endian, unicode.IgnoreBOM).NewDecoder().Bytes(raw); err == nil {
			return stripUTF8BOM(out)
		}
	}

	// 4. Clean UTF-8
	if utf8.Valid(raw) {
		return raw
	}

	// 5. CJK GB18030 vs Big5 decoding
	gbOut, gbErr := simplifiedchinese.GB18030.NewDecoder().Bytes(raw)
	big5Out, big5Err := traditionalchinese.Big5.NewDecoder().Bytes(raw)

	isTrad := isTraditionalChineseHint(langHint)
	if isTrad && big5Err == nil && countReplacementRunes(big5Out) == 0 {
		return stripUTF8BOM(big5Out)
	}

	if gbErr == nil && big5Err == nil {
		gbScore := scoreDecodedCJK(gbOut)
		big5Score := scoreDecodedCJK(big5Out)
		if isTrad {
			big5Score += 15
		} else if isSimplifiedChineseHint(langHint) {
			gbScore += 15
		} else {
			gbScore += 2
		}
		if big5Score > gbScore {
			return stripUTF8BOM(big5Out)
		}
		return stripUTF8BOM(gbOut)
	}
	if gbErr == nil {
		return stripUTF8BOM(gbOut)
	}
	if big5Err == nil {
		return stripUTF8BOM(big5Out)
	}

	return bytes.ToValidUTF8(raw, []byte("\ufffd"))
}

func stripUTF8BOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

func detectBOMLessUTF16(raw []byte) (unicode.Endianness, bool) {
	if len(raw) < 4 || bytes.IndexByte(raw, 0) < 0 {
		return unicode.LittleEndian, false
	}
	sampleLen := len(raw)
	if sampleLen > 512 {
		sampleLen = 512
	}
	sampleLen &^= 1
	if sampleLen < 4 {
		return unicode.LittleEndian, false
	}
	evenZeros, oddZeros := 0, 0
	pairs := sampleLen / 2
	for i := 0; i < sampleLen; i += 2 {
		if raw[i] == 0 {
			evenZeros++
		}
		if raw[i+1] == 0 {
			oddZeros++
		}
	}
	threshold := pairs / 4
	if threshold < 2 {
		threshold = 2
	}
	if oddZeros >= threshold && evenZeros == 0 {
		return unicode.LittleEndian, true
	}
	if evenZeros >= threshold && oddZeros == 0 {
		return unicode.BigEndian, true
	}
	return unicode.LittleEndian, false
}

const frequentCJKRunes = "的一是不了人我在有他这這個們们中来來上大为為和国國地到以说說时時要就出会會可也你对對生能而子那得于於着著下自之年过過发發后後作里裡用道行所然家种種事成方多经經么麼去法学學如都同现現当當没沒动動面起看定天分还還进進好小部其些主样樣理心她本前开開但因只从從想实實日知世界字幕繁體简体中文語言欢迎歡迎谢謝请請嗎吗呢吧啊，。！？、"

func scoreDecodedCJK(b []byte) int {
	score := 0
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		b = b[size:]
		switch {
		case r == utf8.RuneError:
			score -= 100
		case r >= 0xE000 && r <= 0xF8FF:
			score -= 35
		case r >= 0x0080 && r <= 0x009F:
			score -= 30
		case strings.ContainsRune(frequentCJKRunes, r):
			score += 5
		case r >= 0x4E00 && r <= 0x9FFF:
			score += 1
		}
	}
	return score
}

func countReplacementRunes(b []byte) int {
	cnt := 0
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		b = b[size:]
		if r == utf8.RuneError {
			cnt++
		}
	}
	return cnt
}

func inferSubtitleLangHintFromPath(filePath string) string {
	low := strings.ToLower(filepath.Base(filePath))
	for _, tok := range []string{"cht", ".tc.", "_tc.", "-tc.", "big5", "繁体", "繁體", "zh-tw", "zh_tw", "zh-hk", "zh_hk", "hant"} {
		if strings.Contains(low, tok) {
			return "zh-TW"
		}
	}
	for _, tok := range []string{"chs", ".sc.", "_sc.", "-sc.", "gbk", "gb2312", "gb18030", "简体", "簡體", "zh-cn", "zh_cn", "hans"} {
		if strings.Contains(low, tok) {
			return "zh-CN"
		}
	}
	return ""
}

func isTraditionalChineseHint(hint string) bool {
	h := strings.ToLower(strings.TrimSpace(hint))
	return strings.Contains(h, "tw") || strings.Contains(h, "hk") || strings.Contains(h, "hant") || strings.Contains(h, "cht") || strings.Contains(h, "big5")
}

func isSimplifiedChineseHint(hint string) bool {
	h := strings.ToLower(strings.TrimSpace(hint))
	return strings.Contains(h, "cn") || strings.Contains(h, "sg") || strings.Contains(h, "hans") || strings.Contains(h, "chs") || strings.Contains(h, "gb")
}
