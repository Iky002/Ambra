package books

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
)

type epubContainer struct {
	Rootfiles []epubRootfile `xml:"rootfiles>rootfile"`
}

type epubRootfile struct {
	FullPath  string `xml:"full-path,attr"`
	MediaType string `xml:"media-type,attr"`
}

type epubPackage struct {
	Metadata epubOPFMetadata `xml:"metadata"`
	Manifest []epubManifest  `xml:"manifest>item"`
	Spine    epubSpine       `xml:"spine"`
}

type epubOPFMetadata struct {
	Titles       []string   `xml:"title"`
	Creators     []string   `xml:"creator"`
	Descriptions []string   `xml:"description"`
	Languages    []string   `xml:"language"`
	Metas        []epubMeta `xml:"meta"`
}

type epubMeta struct {
	Name     string `xml:"name,attr"`
	Content  string `xml:"content,attr"`
	Property string `xml:"property,attr"`
	Value    string `xml:",chardata"`
}

type epubManifest struct {
	ID         string `xml:"id,attr"`
	Href       string `xml:"href,attr"`
	MediaType  string `xml:"media-type,attr"`
	Properties string `xml:"properties,attr"`
}

type epubSpine struct {
	Toc      string        `xml:"toc,attr"`
	ItemRefs []epubItemRef `xml:"itemref"`
}

type epubItemRef struct {
	IDRef string `xml:"idref,attr"`
}

type epubNCX struct {
	NavPoints []epubNavPoint `xml:"navMap>navPoint"`
}

type epubNavPoint struct {
	Label     string         `xml:"navLabel>text"`
	Content   epubNCXContent `xml:"content"`
	NavPoints []epubNavPoint `xml:"navPoint"`
}

type epubNCXContent struct {
	Src string `xml:"src,attr"`
}

type parsedEPUB struct {
	opfDir      string
	pkg         epubPackage
	manifestMap map[string]epubManifest
	fileIndex   map[string]*zip.File
	chapters    []ChapterInfo
}

func openAndParseEPUB(zr *zip.ReadCloser) (*parsedEPUB, error) {
	fileIndex := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		norm := normalizeZipEntryPath(f.Name)
		if norm != "" {
			fileIndex[norm] = f
		}
	}

	containerFile, ok := fileIndex["META-INF/container.xml"]
	if !ok {
		return nil, fmt.Errorf("%w: missing META-INF/container.xml", ErrInvalidBook)
	}
	containerBytes, err := readZipFileCapped(containerFile, MaxEPUBResourceBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: read container.xml: %v", ErrInvalidBook, err)
	}

	var container epubContainer
	if err := xml.Unmarshal(containerBytes, &container); err != nil {
		return nil, fmt.Errorf("%w: parse container.xml: %v", ErrInvalidBook, err)
	}

	opfPath := ""
	for _, rf := range container.Rootfiles {
		p := normalizeZipEntryPath(rf.FullPath)
		if p != "" {
			opfPath = p
			break
		}
	}
	if opfPath == "" {
		return nil, fmt.Errorf("%w: container.xml has no rootfile full-path", ErrInvalidBook)
	}

	opfFile, ok := fileIndex[opfPath]
	if !ok {
		return nil, fmt.Errorf("%w: missing OPF %q", ErrInvalidBook, opfPath)
	}
	opfBytes, err := readZipFileCapped(opfFile, MaxEPUBResourceBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: read OPF: %v", ErrInvalidBook, err)
	}

	var pkg epubPackage
	if err := xml.Unmarshal(opfBytes, &pkg); err != nil {
		return nil, fmt.Errorf("%w: parse OPF: %v", ErrInvalidBook, err)
	}

	opfDir := path.Dir(opfPath)
	if opfDir == "." {
		opfDir = ""
	}

	manifestMap := make(map[string]epubManifest, len(pkg.Manifest))
	for _, item := range pkg.Manifest {
		if item.ID != "" {
			manifestMap[item.ID] = item
		}
	}

	tocTitles := extractEPUBTocTitles(fileIndex, opfDir, &pkg, manifestMap)

	chapters := make([]ChapterInfo, 0, len(pkg.Spine.ItemRefs))
	for _, ref := range pkg.Spine.ItemRefs {
		item, exists := manifestMap[ref.IDRef]
		if !exists || strings.TrimSpace(item.Href) == "" {
			continue
		}
		resolved := resolveZipPath(opfDir, item.Href)
		if resolved == "" {
			continue
		}
		idx := len(chapters)
		title := tocTitles[resolved]
		if title == "" {
			title = fmt.Sprintf("Chapter %d", idx+1)
		}
		chapters = append(chapters, ChapterInfo{
			Index: idx,
			Title: title,
			Href:  resolved,
		})
	}

	return &parsedEPUB{
		opfDir:      opfDir,
		pkg:         pkg,
		manifestMap: manifestMap,
		fileIndex:   fileIndex,
		chapters:    chapters,
	}, nil
}

func inspectEPUB(filePath string) (*BookMetadata, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidBook, err)
	}
	defer zr.Close()

	parsed, err := openAndParseEPUB(zr)
	if err != nil {
		return nil, err
	}

	title := firstNonEmpty(parsed.pkg.Metadata.Titles)
	if title == "" {
		title = cleanTitleFromFilename(filePath)
	}
	author := strings.Join(nonEmptyTrimmed(parsed.pkg.Metadata.Creators), ", ")
	overview := stripHTMLTags(firstNonEmpty(parsed.pkg.Metadata.Descriptions))
	lang := firstNonEmpty(parsed.pkg.Metadata.Languages)

	meta := &BookMetadata{
		Format:    "epub",
		Title:     title,
		Author:    author,
		Overview:  overview,
		Language:  lang,
		PageCount: len(parsed.chapters),
		Chapters:  parsed.chapters,
	}

	if coverItem, ok := findEPUBCoverItem(&parsed.pkg, parsed.manifestMap); ok {
		coverPath := resolveZipPath(parsed.opfDir, coverItem.Href)
		if coverFile, exists := parsed.fileIndex[coverPath]; exists {
			if data, readErr := readZipFileCapped(coverFile, MaxCoverBytes); readErr == nil && len(data) > 0 {
				meta.CoverBytes = data
				ext := extForImageMediaType(coverItem.MediaType)
				if ext == "" {
					ext = strings.ToLower(path.Ext(coverPath))
					if ext == ".jpeg" {
						ext = ".jpg"
					}
				}
				if ext == "" {
					ext = ".jpg"
				}
				meta.CoverExt = ext
			}
		}
	}

	return meta, nil
}

// ReadChapterHTML extracts and sanitizes the HTML body of the 0-indexed chapter in an EPUB,
// rewriting relative image/resource references to resourceURLPrefix + resolvedZipPath.
func ReadChapterHTML(filePath string, index int, resourceURLPrefix string) (string, string, error) {
	if index < 0 {
		return "", "", ErrChapterOutOfRange
	}
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrInvalidBook, err)
	}
	defer zr.Close()

	parsed, err := openAndParseEPUB(zr)
	if err != nil {
		return "", "", err
	}
	if index >= len(parsed.chapters) {
		return "", "", ErrChapterOutOfRange
	}

	ch := parsed.chapters[index]
	zf, ok := parsed.fileIndex[ch.Href]
	if !ok {
		return "", "", fmt.Errorf("%w: chapter %q", ErrResourceNotFound, ch.Href)
	}
	raw, err := readZipFileCapped(zf, MaxEPUBResourceBytes)
	if err != nil {
		return "", "", err
	}

	body := extractHTMLBody(string(raw))
	chapterDir := path.Dir(ch.Href)
	if chapterDir == "." {
		chapterDir = ""
	}
	sanitized := sanitizeAndRewriteEPUBHTML(body, chapterDir, resourceURLPrefix)
	return ch.Title, sanitized, nil
}

// ReadResource reads an embedded resource from an EPUB archive after strictly validating relPath.
func ReadResource(filePath string, relPath string) ([]byte, string, error) {
	cleaned, err := validateResourceRelPath(relPath)
	if err != nil {
		return nil, "", err
	}

	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalidBook, err)
	}
	defer zr.Close()

	var target *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if normalizeZipEntryPath(f.Name) == cleaned {
			target = f
			break
		}
	}
	if target == nil {
		return nil, "", ErrResourceNotFound
	}

	data, err := readZipFileCapped(target, MaxEPUBResourceBytes)
	if err != nil {
		return nil, "", err
	}
	ct := contentTypeForExt(path.Ext(cleaned))
	if ct == "application/octet-stream" && len(data) > 0 {
		ct = http.DetectContentType(data)
	}
	return data, ct, nil
}

func validateResourceRelPath(relPath string) (string, error) {
	if strings.ContainsRune(relPath, '\x00') || strings.Contains(relPath, "\\") {
		return "", ErrInvalidPath
	}
	unescaped, err := url.PathUnescape(relPath)
	if err != nil {
		return "", ErrInvalidPath
	}
	if strings.ContainsRune(unescaped, '\x00') || strings.Contains(unescaped, "\\") {
		return "", ErrInvalidPath
	}
	trimmed := strings.TrimPrefix(unescaped, "/")
	if trimmed == "" {
		return "", ErrInvalidPath
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", ErrInvalidPath
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", ErrInvalidPath
	}
	return cleaned, nil
}

func findEPUBCoverItem(pkg *epubPackage, manifestMap map[string]epubManifest) (epubManifest, bool) {
	// 1. <meta name="cover" content="cover-id"/>
	for _, m := range pkg.Metadata.Metas {
		if strings.EqualFold(strings.TrimSpace(m.Name), "cover") {
			ref := strings.TrimSpace(m.Content)
			if ref == "" {
				continue
			}
			if item, ok := manifestMap[ref]; ok {
				return item, true
			}
			for _, item := range pkg.Manifest {
				if strings.EqualFold(item.Href, ref) {
					return item, true
				}
			}
		}
	}
	// 2. EPUB3 properties="cover-image"
	for _, item := range pkg.Manifest {
		if hasSpaceToken(item.Properties, "cover-image") {
			return item, true
		}
	}
	// 3. Fallback: image manifest item with "cover" in id or href
	for _, item := range pkg.Manifest {
		if !strings.HasPrefix(strings.ToLower(item.MediaType), "image/") {
			continue
		}
		if strings.Contains(strings.ToLower(item.ID), "cover") || strings.Contains(strings.ToLower(item.Href), "cover") {
			return item, true
		}
	}
	return epubManifest{}, false
}

func extractEPUBTocTitles(
	fileIndex map[string]*zip.File,
	opfDir string,
	pkg *epubPackage,
	manifestMap map[string]epubManifest,
) map[string]string {
	titles := make(map[string]string)

	// 1. Prefer EPUB3 nav document (properties="nav")
	for _, item := range pkg.Manifest {
		if hasSpaceToken(item.Properties, "nav") {
			navPath := resolveZipPath(opfDir, item.Href)
			if zf, ok := fileIndex[navPath]; ok {
				if data, err := readZipFileCapped(zf, MaxEPUBResourceBytes); err == nil {
					navDir := path.Dir(navPath)
					if navDir == "." {
						navDir = ""
					}
					parseEPUB3Nav(data, navDir, titles)
				}
			}
			break
		}
	}

	// 2. Fallback / supplement with NCX (toc.ncx)
	var ncxItem *epubManifest
	if pkg.Spine.Toc != "" {
		if item, ok := manifestMap[pkg.Spine.Toc]; ok {
			cp := item
			ncxItem = &cp
		}
	}
	if ncxItem == nil {
		for _, item := range pkg.Manifest {
			if strings.EqualFold(strings.TrimSpace(item.MediaType), "application/x-dtbncx+xml") {
				cp := item
				ncxItem = &cp
				break
			}
		}
	}
	if ncxItem != nil {
		ncxPath := resolveZipPath(opfDir, ncxItem.Href)
		if zf, ok := fileIndex[ncxPath]; ok {
			if data, err := readZipFileCapped(zf, MaxEPUBResourceBytes); err == nil {
				var ncx epubNCX
				if xml.Unmarshal(data, &ncx) == nil {
					ncxDir := path.Dir(ncxPath)
					if ncxDir == "." {
						ncxDir = ""
					}
					collectNCXNavPoints(ncx.NavPoints, ncxDir, titles)
				}
			}
		}
	}

	return titles
}

var (
	reNavBlock  = regexp.MustCompile(`(?is)<nav\b[^>]*>.*?</nav>`)
	reNavAnchor = regexp.MustCompile(`(?is)<a\b[^>]*href\s*=\s*(?:"([^"]*)"|'([^']*)')[^>]*>(.*?)</a>`)
)

func parseEPUB3Nav(data []byte, navDir string, out map[string]string) {
	src := string(data)
	navBlocks := reNavBlock.FindAllString(src, -1)
	selected := ""
	for _, blk := range navBlocks {
		if strings.Contains(strings.ToLower(blk), `type="toc"`) || strings.Contains(strings.ToLower(blk), `type='toc'`) {
			selected = blk
			break
		}
	}
	if selected == "" && len(navBlocks) > 0 {
		selected = navBlocks[0]
	}
	if selected == "" {
		return
	}
	for _, m := range reNavAnchor.FindAllStringSubmatch(selected, -1) {
		href := m[1]
		if href == "" {
			href = m[2]
		}
		label := strings.TrimSpace(html.UnescapeString(stripHTMLTags(m[3])))
		if href == "" || label == "" {
			continue
		}
		target := resolveZipPath(navDir, stripURLFragment(href))
		if target != "" {
			if _, exists := out[target]; !exists {
				out[target] = label
			}
		}
	}
}

func collectNCXNavPoints(points []epubNavPoint, ncxDir string, out map[string]string) {
	for _, np := range points {
		label := strings.TrimSpace(np.Label)
		src := stripURLFragment(np.Content.Src)
		if label != "" && src != "" {
			target := resolveZipPath(ncxDir, src)
			if target != "" {
				if _, exists := out[target]; !exists {
					out[target] = label
				}
			}
		}
		if len(np.NavPoints) > 0 {
			collectNCXNavPoints(np.NavPoints, ncxDir, out)
		}
	}
}

func normalizeZipEntryPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

func resolveZipPath(baseDir, href string) string {
	href = strings.TrimSpace(stripURLFragment(href))
	if href == "" {
		return ""
	}
	if unescaped, err := url.PathUnescape(href); err == nil {
		href = unescaped
	}
	href = strings.ReplaceAll(href, "\\", "/")
	var joined string
	if strings.HasPrefix(href, "/") {
		joined = strings.TrimPrefix(href, "/")
	} else if baseDir != "" {
		joined = baseDir + "/" + href
	} else {
		joined = href
	}
	cleaned := path.Clean(joined)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

func stripURLFragment(raw string) string {
	if i := strings.IndexAny(raw, "#?"); i >= 0 {
		return raw[:i]
	}
	return raw
}

func hasSpaceToken(attr, token string) bool {
	for _, f := range strings.Fields(attr) {
		if strings.EqualFold(f, token) {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals []string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func nonEmptyTrimmed(vals []string) []string {
	var out []string
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

var (
	reBodyExtract      = regexp.MustCompile(`(?is)<body\b[^>]*>(.*?)</body>`)
	reDangerousPaired  = regexp.MustCompile(`(?is)<(script|iframe|object|embed|form|style|noscript|applet)\b[^>]*>.*?</\s*(?:script|iframe|object|embed|form|style|noscript|applet)\s*>`)
	reDangerousSingle  = regexp.MustCompile(`(?is)</?(?:script|iframe|object|embed|form|style|noscript|applet|meta|link|base)\b[^>]*>`)
	reEventAttrDouble  = regexp.MustCompile(`(?is)\s+on[a-z]+\s*=\s*"[^"]*"`)
	reEventAttrSingle  = regexp.MustCompile(`(?is)\s+on[a-z]+\s*=\s*'[^']*'`)
	reEventAttrUnquote = regexp.MustCompile(`(?is)\s+on[a-z]+\s*=\s*[^\s"'=<>` + "`" + `]+`)
	reTagWithAttrs     = regexp.MustCompile(`(?is)<([a-z][a-z0-9:-]*)\b([^>]*)>`)
	reAttrPair         = regexp.MustCompile(`(?is)((?:xlink:)?(?:src|href|action|formaction))\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	reAnyHTMLTag       = regexp.MustCompile(`(?is)<[^>]+>`)
	reMultiSpace       = regexp.MustCompile(`\s+`)
)

func extractHTMLBody(doc string) string {
	if m := reBodyExtract.FindStringSubmatch(doc); len(m) >= 2 {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(doc)
}

func stripHTMLTags(s string) string {
	if s == "" {
		return ""
	}
	noTags := reAnyHTMLTag.ReplaceAllString(s, " ")
	unescaped := html.UnescapeString(noTags)
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(unescaped, " "))
}

func sanitizeAndRewriteEPUBHTML(body, chapterDir, resourceURLPrefix string) string {
	out := body
	// Repeatedly strip paired dangerous tags to defeat simple nesting tricks.
	for i := 0; i < 3; i++ {
		next := reDangerousPaired.ReplaceAllString(out, "")
		if next == out {
			break
		}
		out = next
	}
	out = reDangerousSingle.ReplaceAllString(out, "")

	prefix := strings.TrimRight(resourceURLPrefix, "/") + "/"
	if resourceURLPrefix == "" {
		prefix = ""
	}

	out = reTagWithAttrs.ReplaceAllStringFunc(out, func(tag string) string {
		// Strip inline event handlers inside the opening tag.
		cleaned := reEventAttrDouble.ReplaceAllString(tag, "")
		cleaned = reEventAttrSingle.ReplaceAllString(cleaned, "")
		cleaned = reEventAttrUnquote.ReplaceAllString(cleaned, "")

		// Sanitize dangerous URI schemes and rewrite relative resource URLs.
		cleaned = reAttrPair.ReplaceAllStringFunc(cleaned, func(attr string) string {
			m := reAttrPair.FindStringSubmatch(attr)
			if len(m) < 4 {
				return attr
			}
			attrName := m[1]
			val := m[2]
			if val == "" && strings.Contains(attr, "'") {
				val = m[3]
			}
			trimmedVal := strings.TrimSpace(html.UnescapeString(val))
			lowerVal := strings.ToLower(strings.Map(func(r rune) rune {
				if r <= 0x20 {
					return -1
				}
				return r
			}, trimmedVal))

			if strings.HasPrefix(lowerVal, "javascript:") ||
				strings.HasPrefix(lowerVal, "vbscript:") ||
				strings.HasPrefix(lowerVal, "data:text/html") {
				return fmt.Sprintf(`%s="#"`, attrName)
			}

			if prefix == "" || trimmedVal == "" ||
				strings.HasPrefix(lowerVal, "http://") ||
				strings.HasPrefix(lowerVal, "https://") ||
				strings.HasPrefix(lowerVal, "data:") ||
				strings.HasPrefix(lowerVal, "mailto:") ||
				strings.HasPrefix(trimmedVal, "#") ||
				strings.HasPrefix(trimmedVal, "/") {
				return attr
			}

			lowerAttr := strings.ToLower(attrName)
			shouldRewrite := lowerAttr == "src" || lowerAttr == "xlink:href"
			if !shouldRewrite && lowerAttr == "href" {
				// Rewrite relative hrefs that point to image/media resources.
				ext := strings.ToLower(path.Ext(stripURLFragment(trimmedVal)))
				if isComicImageExt(ext) || ext == ".svg" {
					shouldRewrite = true
				}
			}
			if !shouldRewrite {
				return attr
			}

			resolved := resolveZipPath(chapterDir, trimmedVal)
			if resolved == "" {
				return fmt.Sprintf(`%s="#"`, attrName)
			}
			return fmt.Sprintf(`%s="%s"`, attrName, html.EscapeString(prefix+escapeZipPathForURL(resolved)))
		})
		return cleaned
	})

	return strings.TrimSpace(out)
}

func escapeZipPathForURL(zipPath string) string {
	parts := strings.Split(zipPath, "/")
	var buf bytes.Buffer
	for i, part := range parts {
		if i > 0 {
			buf.WriteByte('/')
		}
		buf.WriteString(url.PathEscape(part))
	}
	return buf.String()
}
