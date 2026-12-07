package books

import (
	"html"
	"path"
	"strings"
)

// dangerousContainerTags are completely dropped along with all inner content until their matching closing tag.
var dangerousContainerTags = map[string]bool{
	"script":   true,
	"style":    true,
	"svg":      true,
	"math":     true,
	"iframe":   true,
	"object":   true,
	"embed":    true,
	"form":     true,
	"template": true,
	"textarea": true,
	"title":    true,
	"head":     true,
	"noscript": true,
	"applet":   true,
}

// voidDangerousTags are dangerous elements that are void in HTML (no closing tag).
var voidDangerousTags = map[string]bool{
	"embed": true,
}

// allowedHTMLTags is the strict allowlist of safe HTML tags emitted by the EPUB sanitizer.
var allowedHTMLTags = map[string]bool{
	"p": true, "div": true, "span": true, "br": true, "hr": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"blockquote": true, "pre": true, "code": true,
	"em": true, "strong": true, "b": true, "i": true, "u": true, "s": true,
	"sub": true, "sup": true, "small": true, "mark": true,
	"ul": true, "ol": true, "li": true, "dl": true, "dt": true, "dd": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true,
	"tr": true, "th": true, "td": true, "caption": true,
	"figure": true, "figcaption": true,
	"section": true, "article": true, "aside": true,
	"header": true, "footer": true, "nav": true,
	"a": true, "img": true,
	"ruby": true, "rt": true, "rp": true,
	"abbr": true, "cite": true, "q": true,
}

// voidAllowedTags are allowlisted HTML void elements that never emit a closing tag.
var voidAllowedTags = map[string]bool{
	"br":  true,
	"hr":  true,
	"img": true,
}

// commonAllowedAttrs are permitted on any allowlisted HTML element.
var commonAllowedAttrs = map[string]bool{
	"id":    true,
	"class": true,
	"title": true,
	"lang":  true,
	"dir":   true,
}

type htmlAttr struct {
	name string
	val  string
}

// sanitizeAndRewriteEPUBHTML parses HTML with a zero-dependency byte-by-byte tokenizer,
// drops dangerous container subtrees, emits only strictly allowlisted tags and attributes,
// rewrites relative resource URLs to resourceURLPrefix + resolvedZipPath, and re-escapes
// all emitted attribute values inside double quotes.
func sanitizeAndRewriteEPUBHTML(body, chapterDir, resourceURLPrefix string) string {
	prefix := ""
	if resourceURLPrefix != "" {
		prefix = strings.TrimRight(resourceURLPrefix, "/") + "/"
	}

	var out strings.Builder
	out.Grow(len(body))

	dropTag := ""
	dropDepth := 0

	i := 0
	n := len(body)
	for i < n {
		if body[i] != '<' {
			start := i
			for i < n && body[i] != '<' {
				i++
			}
			if dropTag == "" {
				writeEscapedText(&out, body[start:i])
			}
			continue
		}

		// HTML comment: <!-- ... -->
		if strings.HasPrefix(body[i:], "<!--") {
			if end := strings.Index(body[i+4:], "-->"); end >= 0 {
				i = i + 4 + end + 3
			} else {
				i = n
			}
			continue
		}

		// CDATA section: <![CDATA[ ... ]]>
		if strings.HasPrefix(body[i:], "<![CDATA[") {
			if end := strings.Index(body[i+9:], "]]>"); end >= 0 {
				i = i + 9 + end + 3
			} else {
				i = n
			}
			continue
		}

		// DOCTYPE, declarations, or processing instructions: <!...> or <?...>
		if i+1 < n && (body[i+1] == '!' || body[i+1] == '?') {
			j := i + 2
			for j < n && body[j] != '>' {
				j++
			}
			if j < n {
				j++
			}
			i = j
			continue
		}

		// Closing tag: </tagname ...>
		if i+1 < n && body[i+1] == '/' {
			j := i + 2
			for j < n && isHTMLSpace(body[j]) {
				j++
			}
			nameStart := j
			for j < n && isHTMLTagNameChar(body[j]) {
				j++
			}
			tagName := strings.ToLower(body[nameStart:j])
			for j < n && body[j] != '>' {
				j++
			}
			if j < n {
				j++
			}
			i = j

			if dropTag != "" {
				if tagName == dropTag {
					dropDepth--
					if dropDepth <= 0 {
						dropTag = ""
						dropDepth = 0
					}
				}
				continue
			}
			if allowedHTMLTags[tagName] && !voidAllowedTags[tagName] {
				out.WriteString("</")
				out.WriteString(tagName)
				out.WriteByte('>')
			}
			continue
		}

		// Opening tag: <tagname ...>
		if i+1 < n && isASCIIAlpha(body[i+1]) {
			j := i + 1
			for j < n && isHTMLTagNameChar(body[j]) {
				j++
			}
			tagName := strings.ToLower(body[i+1 : j])

			attrs, selfClosing, nextIdx := parseHTMLTagAttrs(body, j)
			i = nextIdx

			if dropTag != "" {
				if tagName == dropTag && !selfClosing && !voidDangerousTags[tagName] {
					dropDepth++
				}
				continue
			}

			if dangerousContainerTags[tagName] {
				if !selfClosing && !voidDangerousTags[tagName] {
					dropTag = tagName
					dropDepth = 1
				}
				continue
			}

			if !allowedHTMLTags[tagName] {
				continue
			}

			out.WriteByte('<')
			out.WriteString(tagName)
			emitSanitizedAttrs(&out, tagName, attrs, chapterDir, prefix)
			out.WriteByte('>')
			continue
		}

		// Stray '<' not starting a valid tag: escape as text when not inside a dropped subtree.
		if dropTag == "" {
			out.WriteString("&lt;")
		}
		i++
	}

	return strings.TrimSpace(out.String())
}

func parseHTMLTagAttrs(s string, j int) ([]htmlAttr, bool, int) {
	n := len(s)
	var attrs []htmlAttr
	selfClosing := false

	for j < n {
		for j < n && isHTMLSpace(s[j]) {
			j++
		}
		if j >= n {
			break
		}
		if s[j] == '>' {
			j++
			break
		}
		if s[j] == '/' {
			if j+1 < n && s[j+1] == '>' {
				selfClosing = true
				j += 2
				break
			}
			// Slash used as an attribute separator (e.g., <img/onerror=alert(1)>).
			j++
			continue
		}

		nameStart := j
		for j < n && !isHTMLSpace(s[j]) && s[j] != '=' && s[j] != '>' && s[j] != '/' {
			j++
		}
		if j == nameStart {
			j++
			continue
		}
		attrName := strings.ToLower(s[nameStart:j])

		for j < n && isHTMLSpace(s[j]) {
			j++
		}

		attrVal := ""
		if j < n && s[j] == '=' {
			j++
			for j < n && isHTMLSpace(s[j]) {
				j++
			}
			if j < n && (s[j] == '"' || s[j] == '\'' || s[j] == '`') {
				q := s[j]
				j++
				valStart := j
				for j < n && s[j] != q {
					j++
				}
				attrVal = s[valStart:j]
				if j < n && s[j] == q {
					j++
				}
			} else {
				valStart := j
				for j < n && !isHTMLSpace(s[j]) && s[j] != '>' {
					if s[j] == '/' && j+1 < n && s[j+1] == '>' {
						break
					}
					j++
				}
				attrVal = s[valStart:j]
			}
		}

		attrs = append(attrs, htmlAttr{name: attrName, val: attrVal})
	}

	return attrs, selfClosing, j
}

func emitSanitizedAttrs(out *strings.Builder, tagName string, attrs []htmlAttr, chapterDir, prefix string) {
	if len(attrs) == 0 {
		return
	}
	seen := make(map[string]bool, len(attrs))
	for _, a := range attrs {
		if a.name == "" || seen[a.name] || strings.HasPrefix(a.name, "on") || a.name == "style" {
			continue
		}

		val, ok := sanitizeAttrValue(tagName, a.name, a.val, chapterDir, prefix)
		if !ok {
			continue
		}
		seen[a.name] = true
		out.WriteByte(' ')
		out.WriteString(a.name)
		out.WriteString(`="`)
		out.WriteString(html.EscapeString(val))
		out.WriteByte('"')
	}
}

func sanitizeAttrValue(tagName, attrName, rawVal, chapterDir, prefix string) (string, bool) {
	unescaped := html.UnescapeString(rawVal)

	if commonAllowedAttrs[attrName] {
		return unescaped, true
	}

	switch tagName {
	case "a":
		if attrName == "href" {
			return sanitizeHrefValue(unescaped, chapterDir, prefix)
		}
	case "img":
		switch attrName {
		case "src":
			return sanitizeImgSrcValue(unescaped, chapterDir, prefix)
		case "alt", "width", "height":
			return unescaped, true
		}
	case "td", "th":
		if attrName == "colspan" || attrName == "rowspan" {
			return unescaped, true
		}
	}
	return "", false
}

func sanitizeHrefValue(val, chapterDir, prefix string) (string, bool) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", false
	}
	norm := normalizeSchemeCheck(trimmed)
	if strings.HasPrefix(trimmed, "#") {
		return trimmed, true
	}
	if strings.HasPrefix(norm, "http://") || strings.HasPrefix(norm, "https://") || strings.HasPrefix(norm, "mailto:") {
		return trimmed, true
	}
	if strings.HasPrefix(trimmed, "/Books/") {
		return trimmed, true
	}
	// Reject any other explicit URI scheme (javascript:, vbscript:, data:, etc.) or protocol-relative URLs.
	if hasURIScheme(norm) || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/") {
		return "", false
	}
	// Relative href: only rewrite safe raster image links to the EPUB resource endpoint.
	if prefix != "" {
		ext := strings.ToLower(path.Ext(stripURLFragment(trimmed)))
		if isComicImageExt(ext) {
			if resolved := resolveZipPath(chapterDir, trimmed); resolved != "" {
				return prefix + escapeZipPathForURL(resolved), true
			}
		}
	}
	return "", false
}

func sanitizeImgSrcValue(val, chapterDir, prefix string) (string, bool) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", false
	}
	norm := normalizeSchemeCheck(trimmed)
	if strings.HasPrefix(norm, "data:") {
		if isSafeRasterDataURI(norm) {
			return trimmed, true
		}
		return "", false
	}
	if strings.HasPrefix(norm, "http://") || strings.HasPrefix(norm, "https://") {
		return trimmed, true
	}
	if strings.HasPrefix(trimmed, "/Books/") {
		return trimmed, true
	}
	if hasURIScheme(norm) || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/") {
		return "", false
	}
	if prefix == "" {
		return "", false
	}
	resolved := resolveZipPath(chapterDir, trimmed)
	if resolved == "" {
		return "", false
	}
	return prefix + escapeZipPathForURL(resolved), true
}

func normalizeSchemeCheck(s string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if r <= 0x20 {
			return -1
		}
		return r
	}, s))
}

func hasURIScheme(norm string) bool {
	for i := 0; i < len(norm); i++ {
		switch norm[i] {
		case ':':
			return true
		case '/', '?', '#':
			return false
		}
	}
	return false
}

func isSafeRasterDataURI(norm string) bool {
	for _, allowedPrefix := range []string{
		"data:image/png;base64,",
		"data:image/jpeg;base64,",
		"data:image/jpg;base64,",
		"data:image/gif;base64,",
		"data:image/webp;base64,",
		"data:image/avif;base64,",
	} {
		if strings.HasPrefix(norm, allowedPrefix) {
			return true
		}
	}
	return false
}

func writeEscapedText(out *strings.Builder, text string) {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '<':
			out.WriteString("&lt;")
		case '>':
			out.WriteString("&gt;")
		default:
			out.WriteByte(text[i])
		}
	}
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isHTMLTagNameChar(b byte) bool {
	return isASCIIAlpha(b) || isASCIIDigit(b) || b == '-' || b == ':'
}
