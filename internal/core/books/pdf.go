package books

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"html"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const maxPDFScanBytes = 32 << 20 // 32 MiB cap for lightweight page-count scan

var (
	rePDFPagesCount = regexp.MustCompile(`/Type\s*/Pages\b[\s\S]{0,512}?/Count\s+(\d+)`)
	rePDFCountPages = regexp.MustCompile(`/Count\s+(\d+)[\s\S]{0,512}?/Type\s*/Pages\b`)
	rePDFPageObj    = regexp.MustCompile(`/Type\s*/Page(?:[^a-zA-Z]|$)`)
	rePDFInfoRef    = regexp.MustCompile(`/Info\s+(\d+)\s+(\d+)\s+R\b`)
	reXMLTag        = regexp.MustCompile(`<[^>]+>`)
	reXMPTitle      = regexp.MustCompile(`(?is)<dc:title\b[^>]*>([\s\S]*?)</dc:title>`)
	reXMPCreator    = regexp.MustCompile(`(?is)<dc:creator\b[^>]*>([\s\S]*?)</dc:creator>`)
	reXMPDesc       = regexp.MustCompile(`(?is)<dc:description\b[^>]*>([\s\S]*?)</dc:description>`)
	reXMPRdfLi      = regexp.MustCompile(`(?is)<rdf:li\b[^>]*>([\s\S]*?)</rdf:li>`)
)

func inspectPDF(filePath string) (*BookMetadata, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var header [8]byte
	n, err := io.ReadFull(f, header[:5])
	if err != nil || n < 5 || !bytes.Equal(header[:5], []byte("%PDF-")) {
		return nil, fmt.Errorf("%w: missing %%PDF- header", ErrInvalidBook)
	}

	// Read up to maxPDFScanBytes for lightweight page count and metadata heuristics.
	rest, err := io.ReadAll(io.LimitReader(f, maxPDFScanBytes))
	if err != nil {
		return nil, err
	}
	data := append(header[:n], rest...)

	pageCount := estimatePDFPageCount(data)
	title, author, subject := extractPDFMetadata(data)
	if title == "" {
		title = cleanTitleFromFilename(filePath)
	}

	return &BookMetadata{
		Format:    "pdf",
		Title:     title,
		Author:    author,
		Overview:  subject,
		PageCount: pageCount,
		Chapters:  []ChapterInfo{},
	}, nil
}

// estimatePDFPageCount uses a lightweight pure-Go heuristic over uncompressed PDF dictionaries.
// Returns 0 gracefully if compressed object streams hide page objects.
func estimatePDFPageCount(data []byte) int {
	maxCount := 0
	for _, re := range []*regexp.Regexp{rePDFPagesCount, rePDFCountPages} {
		for _, m := range re.FindAllSubmatch(data, -1) {
			if len(m) >= 2 {
				if v, err := strconv.Atoi(string(m[1])); err == nil && v > maxCount {
					maxCount = v
				}
			}
		}
	}
	if maxCount > 0 {
		return maxCount
	}
	return len(rePDFPageObj.FindAllIndex(data, -1))
}

func extractPDFMetadata(data []byte) (title, author, subject string) {
	infoScope := findPDFInfoObject(data)
	if len(infoScope) == 0 {
		infoScope = data
	}

	title = extractPDFDictString(infoScope, "/Title")
	author = extractPDFDictString(infoScope, "/Author")
	subject = extractPDFDictString(infoScope, "/Subject")

	if title == "" {
		title = extractXMPField(data, reXMPTitle, false)
	}
	if author == "" {
		author = extractXMPField(data, reXMPCreator, true)
	}
	if subject == "" {
		subject = extractXMPField(data, reXMPDesc, false)
	}

	return title, author, subject
}

// findPDFInfoObject locates the indirect object referenced by /Info N G R when present.
func findPDFInfoObject(data []byte) []byte {
	matches := rePDFInfoRef.FindAllSubmatch(data, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		m := matches[i]
		if len(m) < 3 {
			continue
		}
		objRe := regexp.MustCompile(`(?:^|[\r\n\s])` + string(m[1]) + `\s+` + string(m[2]) + `\s+obj\b`)
		loc := objRe.FindIndex(data)
		if loc == nil {
			continue
		}
		start := loc[1]
		endRel := bytes.Index(data[start:], []byte("endobj"))
		if endRel < 0 {
			limit := len(data) - start
			if limit > 64*1024 {
				limit = 64 * 1024
			}
			return data[start : start+limit]
		}
		return data[start : start+endRel]
	}
	return nil
}

func extractPDFDictString(data []byte, key string) string {
	keyBytes := []byte(key)
	offset := 0
	for offset < len(data) {
		idx := bytes.Index(data[offset:], keyBytes)
		if idx < 0 {
			return ""
		}
		pos := offset + idx + len(keyBytes)
		offset = pos

		// Ensure exact PDF name token boundary (e.g., /Title must not match /TitleFont).
		if pos < len(data) && !isPDFDelimiterOrWhitespace(data[pos]) {
			continue
		}

		// Skip whitespace between key and value.
		for pos < len(data) && isPDFWhitespace(data[pos]) {
			pos++
		}
		if pos >= len(data) {
			return ""
		}

		var raw []byte
		var ok bool
		switch data[pos] {
		case '(':
			raw, ok = parsePDFLiteralString(data[pos:])
		case '<':
			if pos+1 < len(data) && data[pos+1] != '<' {
				raw, ok = parsePDFHexString(data[pos:])
			}
		}
		if !ok {
			continue
		}
		if cleaned := cleanPDFText(decodePDFStringBytes(raw)); cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func isPDFWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == 0x00
}

func isPDFDelimiterOrWhitespace(b byte) bool {
	if isPDFWhitespace(b) {
		return true
	}
	switch b {
	case '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	default:
		return false
	}
}

func parsePDFLiteralString(data []byte) ([]byte, bool) {
	if len(data) == 0 || data[0] != '(' {
		return nil, false
	}
	var out []byte
	depth := 1
	for i := 1; i < len(data) && len(out) < 8192; i++ {
		b := data[i]
		if b == '\\' {
			i++
			if i >= len(data) {
				break
			}
			esc := data[i]
			switch esc {
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case '(', ')', '\\':
				out = append(out, esc)
			case '\r':
				if i+1 < len(data) && data[i+1] == '\n' {
					i++
				}
			case '\n':
				// line continuation
			default:
				if esc >= '0' && esc <= '7' {
					val := int(esc - '0')
					for k := 0; k < 2 && i+1 < len(data); k++ {
						next := data[i+1]
						if next < '0' || next > '7' {
							break
						}
						val = val*8 + int(next-'0')
						i++
					}
					out = append(out, byte(val&0xff))
				} else {
					out = append(out, esc)
				}
			}
			continue
		}
		if b == '(' {
			depth++
			out = append(out, b)
			continue
		}
		if b == ')' {
			depth--
			if depth == 0 {
				return out, true
			}
			out = append(out, b)
			continue
		}
		out = append(out, b)
	}
	return nil, false
}

func parsePDFHexString(data []byte) ([]byte, bool) {
	if len(data) < 2 || data[0] != '<' || data[1] == '<' {
		return nil, false
	}
	var hexBuf []byte
	for i := 1; i < len(data) && len(hexBuf) < 16384; i++ {
		b := data[i]
		if b == '>' {
			if len(hexBuf)%2 == 1 {
				hexBuf = append(hexBuf, '0')
			}
			out := make([]byte, len(hexBuf)/2)
			for j := 0; j < len(out); j++ {
				hi := hexVal(hexBuf[2*j])
				lo := hexVal(hexBuf[2*j+1])
				if hi < 0 || lo < 0 {
					return nil, false
				}
				out[j] = byte(hi<<4 | lo)
			}
			return out, true
		}
		if isPDFWhitespace(b) {
			continue
		}
		if hexVal(b) < 0 {
			return nil, false
		}
		hexBuf = append(hexBuf, b)
	}
	return nil, false
}

func hexVal(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10
	default:
		return -1
	}
}

func decodePDFStringBytes(raw []byte) string {
	if len(raw) >= 2 && raw[0] == 0xfe && raw[1] == 0xff {
		return decodeUTF16(raw[2:], binary.BigEndian)
	}
	if len(raw) >= 2 && raw[0] == 0xff && raw[1] == 0xfe {
		return decodeUTF16(raw[2:], binary.LittleEndian)
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	runes := make([]rune, len(raw))
	for i, b := range raw {
		runes[i] = rune(b)
	}
	return string(runes)
}

func decodeUTF16(b []byte, order binary.ByteOrder) string {
	n := len(b) / 2
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = order.Uint16(b[2*i : 2*i+2])
	}
	return string(utf16.Decode(u16))
}

func extractXMPField(data []byte, fieldRe *regexp.Regexp, joinAll bool) string {
	m := fieldRe.FindSubmatch(data)
	if len(m) < 2 {
		return ""
	}
	inner := m[1]
	liMatches := reXMPRdfLi.FindAllSubmatch(inner, -1)
	if len(liMatches) > 0 {
		var vals []string
		for _, li := range liMatches {
			if len(li) < 2 {
				continue
			}
			v := cleanPDFText(html.UnescapeString(reXMLTag.ReplaceAllString(string(li[1]), "")))
			if v == "" {
				continue
			}
			if !joinAll {
				return v
			}
			vals = append(vals, v)
		}
		return strings.Join(vals, ", ")
	}
	return cleanPDFText(html.UnescapeString(reXMLTag.ReplaceAllString(string(inner), "")))
}

func cleanPDFText(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.Join(strings.Fields(s), " ")
}
