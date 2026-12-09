package subtitles

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	defaultHTTPTimeout       = 15 * time.Second
	defaultBrowserUserAgent  = "Mozilla/5.0 (compatible; Ambra/1.0)"
	maxSubtitleDownloadBytes = 5 << 20 // 5 MiB
	maxAPIResponseBytes      = 2 << 20 // 2 MiB
	maxZipEntries            = 64
	maxRedirectHops          = 5

	openSubtitlesChunkBytes  = 64 * 1024
	openSubtitlesMinFileSize = 128 * 1024
)

var (
	errUnsupportedArchive = errors.New("unsupported binary archive format")
	errNoSubtitleInZip    = errors.New("zip archive contains no supported subtitle files")

	sensitiveRedirectHeaders = []string{
		"Authorization",
		"Proxy-Authorization",
		"Cookie",
		"Cookie2",
		"Api-Key",
		"X-Api-Key",
		"Client-Key",
		"trakt-api-key",
		"X-Emby-Token",
		"X-MediaBrowser-Token",
		"X-Emby-Authorization",
		"Referer",
	}

	reHTMLTag        = regexp.MustCompile(`(?s)<[^>]*>`)
	reMultiSpace     = regexp.MustCompile(`\s+`)
	reMicroDVDHeader = regexp.MustCompile(`^\{\d+\}\{\d+\}`)
	reSafeTokenID    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reSeasonEpisode  = regexp.MustCompile(`(?i)s0*(\d{1,2})[\s._-]*e0*(\d{1,4})(?:\D|$)`)
	reXEpisode       = regexp.MustCompile(`(?i)(?:^|\D)0*(\d{1,2})x0*(\d{1,4})(?:\D|$)`)
	reEpisodeOnly    = regexp.MustCompile(`(?i)(?:ep?0*(\d{1,4})|第0*(\d{1,4})[集話话]|\[0*(\d{1,4})\])(?:\D|$)`)
)

type redactedSentinelErr struct {
	msg      string
	sentinel error
}

func (e *redactedSentinelErr) Error() string { return e.msg }
func (e *redactedSentinelErr) Unwrap() error { return e.sentinel }

func redactSecretError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	orig := err.Error()
	msg := orig
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if esc := url.QueryEscape(s); esc != "" && esc != s {
			msg = strings.ReplaceAll(msg, esc, "REDACTED")
		}
		msg = strings.ReplaceAll(msg, s, "REDACTED")
	}
	if msg == orig {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return &redactedSentinelErr{msg: msg, sentinel: context.Canceled}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &redactedSentinelErr{msg: msg, sentinel: context.DeadlineExceeded}
	}
	return errors.New(msg)
}

func isSameOriginNoDowngrade(baseRaw, targetRaw string) bool {
	baseURL, err1 := url.Parse(strings.TrimSpace(baseRaw))
	targetURL, err2 := url.Parse(strings.TrimSpace(targetRaw))
	if err1 != nil || err2 != nil || baseURL.Host == "" || targetURL.Host == "" {
		return false
	}
	if !strings.EqualFold(baseURL.Scheme, "http") && !strings.EqualFold(baseURL.Scheme, "https") {
		return false
	}
	if !strings.EqualFold(targetURL.Scheme, "http") && !strings.EqualFold(targetURL.Scheme, "https") {
		return false
	}
	return strings.EqualFold(targetURL.Host, baseURL.Host) &&
		!(strings.EqualFold(baseURL.Scheme, "https") && !strings.EqualFold(targetURL.Scheme, "https"))
}

func baseURLOriginChanged(oldRaw, newRaw string) bool {
	if urlHostLower(oldRaw) != urlHostLower(newRaw) {
		return true
	}
	oldU, err1 := url.Parse(strings.TrimSpace(oldRaw))
	newU, err2 := url.Parse(strings.TrimSpace(newRaw))
	if err1 == nil && err2 == nil && strings.EqualFold(oldU.Scheme, "https") && !strings.EqualFold(newU.Scheme, "https") {
		return true
	}
	return false
}

// newSafeSubtitleClient creates an SSRF-safe HTTP client that blocks private/loopback IPs
// and strips sensitive credentials when redirected across hosts.
func newSafeSubtitleClient(timeout time.Duration) *http.Client {
	base := netutil.NewSafeHTTPClient(timeout, false)
	return wrapSubtitleHTTPClient(base, false)
}

// wrapSubtitleHTTPClient returns a shallow copy of c whose CheckRedirect strips
// Authorization / Api-Key / Cookie / Referer headers on cross-origin or scheme-downgrade
// redirects across all hops, blocks cross-origin body redirects, and validates redirect
// targets against SSRF when customClient is false.
func wrapSubtitleHTTPClient(c *http.Client, customClient bool) *http.Client {
	cp := *c
	prevCheck := c.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirectHops {
			return fmt.Errorf("stopped after %d redirects", maxRedirectHops)
		}
		if req.URL == nil {
			return errors.New("redirect target url is nil")
		}
		scheme := strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("blocked redirect target scheme %q", req.URL.Scheme)
		}
		crossOriginOrDowngrade := false
		schemeDowngrade := false
		for _, hop := range via {
			if hop == nil || hop.URL == nil {
				continue
			}
			if !strings.EqualFold(hop.URL.Host, req.URL.Host) {
				crossOriginOrDowngrade = true
			}
			if strings.EqualFold(hop.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				crossOriginOrDowngrade = true
				schemeDowngrade = true
			}
		}
		if crossOriginOrDowngrade {
			if req.Header != nil {
				for _, hdr := range sensitiveRedirectHeaders {
					req.Header.Del(hdr)
				}
			}
			if req.Body != nil || req.GetBody != nil {
				return errors.New("cross-origin redirect with request body denied")
			}
		}
		if schemeDowngrade {
			return errors.New("blocked redirect downgrade from https to http")
		}
		if !customClient {
			if err := netutil.ValidateRemoteURL(req.URL.String(), false); err != nil {
				return fmt.Errorf("blocked unsafe redirect target: %w", err)
			}
		}
		if prevCheck != nil {
			return prevCheck(req, via)
		}
		return nil
	}
	return &cp
}

func validateConfigurableBaseURL(providerName, raw, currentBaseURL string, customClient bool) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s: invalid base_url %q: must use http or https scheme with host", providerName, raw)
	}
	if trimmed != currentBaseURL {
		if err := netutil.ValidateRemoteURL(trimmed, customClient); err != nil {
			var dnsErr *net.DNSError
			if !errors.As(err, &dnsErr) {
				return "", fmt.Errorf("%s: unsafe base_url %q: %w", providerName, raw, err)
			}
		}
	}
	return trimmed, nil
}

// ValidateDownloadURL validates a dynamic remote URL before fetching it.
func ValidateDownloadURL(rawURL string, customClient bool) error {
	return netutil.ValidateRemoteURL(rawURL, customClient)
}

func resolveRelativeURL(baseRaw, refRaw string) (string, error) {
	refRaw = strings.TrimSpace(html.UnescapeString(refRaw))
	if refRaw == "" {
		return "", errors.New("empty url reference")
	}
	baseURL, err := url.Parse(strings.TrimSpace(baseRaw))
	if err != nil {
		return "", fmt.Errorf("invalid base url: %w", err)
	}
	refURL, err := url.Parse(refRaw)
	if err != nil {
		return "", fmt.Errorf("invalid reference url: %w", err)
	}
	resolved := baseURL.ResolveReference(refURL)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", resolved.Scheme)
	}
	if resolved.Host == "" {
		return "", errors.New("empty resolved url host")
	}
	return resolved.String(), nil
}

func readBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeds %d bytes limit", maxBytes)
	}
	return data, nil
}

func filenameFromResponse(resp *http.Response, fallbackURL string) string {
	if resp != nil {
		if cd := strings.TrimSpace(resp.Header.Get("Content-Disposition")); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil {
				if fn := strings.TrimSpace(params["filename"]); fn != "" {
					return filepath.Base(strings.ReplaceAll(fn, "\\", "/"))
				}
			}
		}
		if resp.Request != nil && resp.Request.URL != nil {
			if base := path.Base(resp.Request.URL.Path); base != "" && base != "/" && base != "." {
				return base
			}
		}
	}
	if u, err := url.Parse(fallbackURL); err == nil {
		if base := path.Base(u.Path); base != "" && base != "/" && base != "." {
			return base
		}
	}
	return ""
}

// ExtractAndDecodeSubtitle inspects raw downloaded payload (plain text, .zip, or .gz),
// rejects unsupported RAR/7z archives, selects the best matching subtitle file,
// normalizes character encoding to clean UTF-8, and infers format & language.
func ExtractAndDecodeSubtitle(raw []byte, fileNameHint, episodeHint, langHint string) (content []byte, format, lang string, err error) {
	if len(raw) == 0 {
		return nil, "", "", errors.New("empty subtitle payload")
	}
	if int64(len(raw)) > maxSubtitleDownloadBytes {
		return nil, "", "", fmt.Errorf("subtitle payload exceeds %d bytes limit", maxSubtitleDownloadBytes)
	}

	extracted, chosenName, err := unpackSubtitlePayload(raw, fileNameHint, episodeHint, langHint)
	if err != nil {
		return nil, "", "", err
	}
	if len(extracted) == 0 {
		return nil, "", "", errors.New("extracted subtitle content is empty")
	}

	effectiveLangHint := langHint
	if detected := inferLanguageFromFilename(chosenName); detected != "" && (effectiveLangHint == "" || effectiveLangHint == "und") {
		effectiveLangHint = detected
	}
	utf8Bytes := DecodeSubtitleToUTF8(extracted, effectiveLangHint)
	if len(bytes.TrimSpace(utf8Bytes)) == 0 {
		return nil, "", "", errors.New("decoded subtitle content is empty")
	}

	format = InferSubtitleFormat(firstNonEmpty(chosenName, fileNameHint), utf8Bytes)
	lang = NormalizeSubtitleLanguage(firstNonEmpty(inferLanguageFromFilename(chosenName), langHint))
	return utf8Bytes, format, lang, nil
}

func unpackSubtitlePayload(raw []byte, fileNameHint, episodeHint, langHint string) ([]byte, string, error) {
	// Reject unsupported RAR and 7z binary archives explicitly.
	if bytes.HasPrefix(raw, []byte("Rar!")) {
		return nil, "", fmt.Errorf("%w: RAR archive is not supported", errUnsupportedArchive)
	}
	if bytes.HasPrefix(raw, []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}) {
		return nil, "", fmt.Errorf("%w: 7z archive is not supported", errUnsupportedArchive)
	}

	// GZIP (.gz)
	if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		gzr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, "", fmt.Errorf("invalid gzip subtitle archive: %w", err)
		}
		decompressed, readErr := readBounded(gzr, maxSubtitleDownloadBytes)
		_ = gzr.Close()
		if readErr != nil {
			return nil, "", fmt.Errorf("decompress gzip subtitle: %w", readErr)
		}
		innerHint := strings.TrimSuffix(fileNameHint, ".gz")
		if strings.EqualFold(filepath.Ext(fileNameHint), ".gz") {
			innerHint = fileNameHint[:len(fileNameHint)-3]
		}
		// Handle nested .zip inside .gz or reject nested RAR/7z safely.
		if bytes.HasPrefix(decompressed, []byte("PK\x03\x04")) ||
			bytes.HasPrefix(decompressed, []byte("Rar!")) ||
			bytes.HasPrefix(decompressed, []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}) {
			return unpackSubtitlePayload(decompressed, innerHint, episodeHint, langHint)
		}
		return decompressed, innerHint, nil
	}

	// ZIP (.zip)
	if bytes.HasPrefix(raw, []byte("PK\x03\x04")) || bytes.HasPrefix(raw, []byte("PK\x05\x06")) {
		return extractBestSubtitleFromZip(raw, episodeHint, langHint)
	}

	return raw, fileNameHint, nil
}

type zipCandidate struct {
	file  *zip.File
	base  string
	score int
	index int
}

func extractBestSubtitleFromZip(raw []byte, episodeHint, langHint string) ([]byte, string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, "", fmt.Errorf("invalid zip archive: %w", err)
	}

	var candidates []zipCandidate
	var sawOversized bool
	limit := len(zr.File)
	if limit > maxZipEntries {
		limit = maxZipEntries
	}

	for i := 0; i < limit; i++ {
		zf := zr.File[i]
		if zf.FileInfo().IsDir() {
			continue
		}
		normPath := strings.ReplaceAll(zf.Name, "\\", "/")
		if shouldSkipArchiveEntry(normPath) {
			continue
		}
		base := path.Base(normPath)
		base = filepath.Base(base)
		if base == "" || base == "." || base == ".." || strings.HasPrefix(base, ".") {
			continue
		}
		if !isSupportedSubtitleFilename(base) {
			continue
		}
		if zf.UncompressedSize64 > maxSubtitleDownloadBytes {
			sawOversized = true
			continue
		}
		candidates = append(candidates, zipCandidate{
			file:  zf,
			base:  base,
			score: ScoreSubtitleFilename(base, episodeHint, langHint),
			index: i,
		})
	}

	if len(candidates) == 0 {
		if sawOversized {
			return nil, "", fmt.Errorf("subtitle entry in zip exceeds %d bytes limit", maxSubtitleDownloadBytes)
		}
		return nil, "", errNoSubtitleInZip
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].index < candidates[j].index
	})

	var lastErr error
	for _, cand := range candidates {
		rc, openErr := cand.file.Open()
		if openErr != nil {
			lastErr = openErr
			continue
		}
		data, readErr := readBounded(rc, maxSubtitleDownloadBytes)
		_ = rc.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		return data, cand.base, nil
	}
	if lastErr != nil {
		return nil, "", fmt.Errorf("extract subtitle from zip: %w", lastErr)
	}
	return nil, "", errNoSubtitleInZip
}

func shouldSkipArchiveEntry(normPath string) bool {
	if normPath == "" {
		return true
	}
	parts := strings.Split(normPath, "/")
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." || strings.EqualFold(part, "__MACOSX") || strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

func isSupportedSubtitleFilename(name string) bool {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(strings.TrimSpace(name)), "."))
	switch ext {
	case "ass", "ssa", "srt", "vtt", "sub":
		return true
	default:
		return false
	}
}

// ScoreSubtitleFilename scores a candidate subtitle filename using episode match (highest),
// language/script match, and format preference (.ass > .ssa > .srt > .vtt > .sub).
func ScoreSubtitleFilename(name, episodeHint, langHint string) int {
	score := 0
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(strings.TrimSpace(name)), "."))
	switch ext {
	case "ass":
		score += 50
	case "ssa":
		score += 40
	case "srt":
		score += 30
	case "vtt":
		score += 20
	case "sub":
		score += 10
	}

	if wantS, wantE, hasEp := parseEpisodeNumbers(episodeHint); hasEp && wantE > 0 {
		gotS, gotE, gotHasEp := parseEpisodeNumbers(name)
		if gotHasEp {
			if gotE == wantE && (wantS == 0 || gotS == 0 || gotS == wantS) {
				score += 1000
				if wantS > 0 && gotS == wantS {
					score += 100
				}
			} else {
				score -= 500
			}
		}
	}

	low := strings.ToLower(name)
	hasBilingual := containsAny(low, "双语", "雙語", "bilingual", "chs&eng", "chs_eng", "chs.eng", "cht&eng", "cht_eng", "cht.eng", "zh&en", "中英")
	hasCHS := containsAny(low, "chs", ".sc.", "_sc.", "-sc.", "[sc]", "gb", "简体", "简中", "简英", "zh-cn", "zh_cn", "zh-hans", "hans")
	hasCHT := containsAny(low, "cht", ".tc.", "_tc.", "-tc.", "[tc]", "big5", "繁体", "繁體", "繁中", "繁英", "zh-tw", "zh_tw", "zh-hk", "zh-hant", "hant")
	hasENG := containsAny(low, ".eng.", "_eng.", "-eng.", "[eng]", ".en.", "_en.", "-en.", "[en]", "en-us", "en-gb", "english", "英文")

	targetLang := NormalizeSubtitleLanguage(langHint)
	switch targetLang {
	case "zh-CN":
		if hasCHS {
			score += 200
		}
		if hasBilingual {
			score += 150
		}
		if hasCHT && !hasCHS {
			score -= 40
		}
	case "zh-TW":
		if hasCHT {
			score += 200
		}
		if hasBilingual {
			score += 150
		}
		if hasCHS && !hasCHT {
			score -= 40
		}
	case "en":
		if hasENG {
			score += 200
		}
		if hasBilingual {
			score += 80
		}
	default:
		if hasBilingual {
			score += 120
		} else if hasCHS || hasCHT {
			score += 80
		}
	}

	return score
}

func parseEpisodeNumbers(s string) (season, episode int, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, false
	}
	if m := reSeasonEpisode.FindStringSubmatch(s); len(m) == 3 {
		sn, _ := strconv.Atoi(m[1])
		ep, _ := strconv.Atoi(m[2])
		if ep > 0 {
			return sn, ep, true
		}
	}
	if m := reXEpisode.FindStringSubmatch(s); len(m) == 3 {
		sn, _ := strconv.Atoi(m[1])
		ep, _ := strconv.Atoi(m[2])
		if ep > 0 {
			return sn, ep, true
		}
	}
	if m := reEpisodeOnly.FindStringSubmatch(s); len(m) == 4 {
		for _, grp := range m[1:] {
			if grp != "" {
				if ep, err := strconv.Atoi(grp); err == nil && ep > 0 {
					return 0, ep, true
				}
			}
		}
	}
	return 0, 0, false
}

func formatEpisodeQueryToken(q plugins.SubtitleSearchQuery) string {
	if !strings.EqualFold(q.ItemType, "Episode") && q.SeasonNumber <= 0 && q.EpisodeNumber <= 0 {
		return ""
	}
	if q.SeasonNumber > 0 && q.EpisodeNumber > 0 {
		return fmt.Sprintf("S%02dE%02d", q.SeasonNumber, q.EpisodeNumber)
	}
	if q.EpisodeNumber > 0 {
		return fmt.Sprintf("E%02d", q.EpisodeNumber)
	}
	return ""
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
	sampleLen &^= 1 // even byte count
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
		case r >= 0xE000 && r <= 0xF8FF: // Private Use Area (common false decode of Big5 as GB18030)
			score -= 35
		case r >= 0x0080 && r <= 0x009F: // C1 control codes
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

// InferSubtitleFormat returns a lowercase subtitle format strictly within
// compatmedia's allowed set ("srt", "ass", "ssa", "vtt", "sub").
func InferSubtitleFormat(fileName string, content []byte) string {
	cleaned := strings.ToLower(strings.TrimSpace(fileName))
	cleaned = strings.TrimSuffix(cleaned, ".gz")
	switch strings.TrimPrefix(cleaned, ".") {
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	case "srt":
		return "srt"
	case "vtt", "webvtt":
		return "vtt"
	case "sub":
		return "sub"
	}

	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(cleaned), "."))
	switch ext {
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	case "srt":
		return "srt"
	case "vtt", "webvtt":
		return "vtt"
	case "sub":
		return "sub"
	}

	if len(content) > 0 {
		sample := content
		if len(sample) > 4096 {
			sample = sample[:4096]
		}
		text := strings.TrimSpace(string(stripUTF8BOM(sample)))
		lowText := strings.ToLower(text)
		if strings.Contains(lowText, "[script info]") {
			if strings.Contains(lowText, "[v4 styles]") && !strings.Contains(lowText, "v4.00+") {
				return "ssa"
			}
			return "ass"
		}
		if strings.HasPrefix(lowText, "webvtt") {
			return "vtt"
		}
		if reMicroDVDHeader.MatchString(text) {
			return "sub"
		}
		if strings.Contains(text, "-->") {
			return "srt"
		}
	}

	return "srt"
}

func inferLanguageFromFilename(name string) string {
	low := strings.ToLower(name)
	switch {
	case containsAny(low, "cht", ".tc.", "_tc.", "-tc.", "[tc]", "big5", "繁体", "繁體", "繁中", "繁英", "zh-tw", "zh_tw", "zh-hk", "zh-hant", "hant"):
		return "zh-TW"
	case containsAny(low, "chs", ".sc.", "_sc.", "-sc.", "[sc]", "gb", "简体", "简中", "简英", "双语", "雙語", "中英", "zh-cn", "zh_cn", "zh-hans", "hans"):
		return "zh-CN"
	case containsAny(low, ".eng.", "_eng.", "-eng.", "[eng]", ".en.", "_en.", "-en.", "[en]", "en-us", "en-gb", "english"):
		return "en"
	case containsAny(low, ".jpn.", "_jpn.", ".ja.", "_ja.", "日文", "日语"):
		return "ja"
	case containsAny(low, ".kor.", "_kor.", ".ko.", "_ko.", "韩文", "韩语"):
		return "ko"
	default:
		return ""
	}
}

func isTraditionalChineseHint(raw string) bool {
	low := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "_", "-"))
	return containsAny(low, "zh-tw", "zhtw", "zh-hk", "zhhk", "zh-hant", "hant", "cht", "big5", "繁体", "繁體", "繁中", "繁英") || low == "tc" || low == "zht"
}

func isSimplifiedChineseHint(raw string) bool {
	low := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "_", "-"))
	return containsAny(low, "zh-cn", "zhcn", "zh-sg", "zh-hans", "hans", "chs", "gb", "简体", "简中", "简英") || low == "sc" || low == "zhs"
}

// NormalizeSubtitleLanguage normalizes diverse language tags and Chinese descriptions
// to clean canonical language tags ("zh-CN", "zh-TW", "en", "ja", "ko", etc.).
func NormalizeSubtitleLanguage(raw string) string {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "_", "-"))
	if s == "" || s == "und" || s == "unknown" || s == "all" {
		return "und"
	}
	if isTraditionalChineseHint(s) {
		return "zh-TW"
	}
	if isSimplifiedChineseHint(s) {
		return "zh-CN"
	}
	switch s {
	case "chi", "zho", "zh", "cn", "chinese", "中文", "中字", "双语", "雙語", "中英", "中英双语":
		return "zh-CN"
	case "eng", "en", "en-us", "en-gb", "en-au", "english", "英文", "英语":
		return "en"
	case "jpn", "ja", "ja-jp", "jp", "japanese", "日文", "日语", "中日":
		return "ja"
	case "kor", "ko", "ko-kr", "kr", "korean", "韩文", "韩语", "中韩":
		return "ko"
	case "fre", "fra", "fr", "fr-fr", "fr-ca", "french", "法文", "法语":
		return "fr"
	case "ger", "deu", "de", "de-de", "german", "德文", "德语":
		return "de"
	case "spa", "es", "es-es", "es-la", "es-mx", "spanish", "西文", "西班牙语":
		return "es"
	case "rus", "ru", "ru-ru", "russian", "俄文", "俄语":
		return "ru"
	}
	if containsAny(s, "双语", "雙語", "中英", "中字", "中文") {
		return "zh-CN"
	}
	if containsAny(s, "英文", "英语", "english") {
		return "en"
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
			return "und"
		}
	}
	return s
}

// ThreeLetterISOLanguage returns the ISO-639-2 3-letter language code for Emby compatibility.
func ThreeLetterISOLanguage(raw string) string {
	norm := NormalizeSubtitleLanguage(raw)
	switch norm {
	case "zh-CN", "zh-TW":
		return "chi"
	case "en":
		return "eng"
	case "ja":
		return "jpn"
	case "ko":
		return "kor"
	case "fr":
		return "fre"
	case "de":
		return "ger"
	case "es":
		return "spa"
	case "ru":
		return "rus"
	case "und":
		return "und"
	default:
		if len(norm) == 3 {
			return norm
		}
		return ""
	}
}

// OpenSubtitlesLanguageCode maps an Ambra/Emby language query to OpenSubtitles REST API v1 codes.
func OpenSubtitlesLanguageCode(raw string) string {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "_", "-"))
	switch s {
	case "", "und", "all":
		return ""
	case "chi", "zho", "zh":
		return "zh-cn,zh-tw"
	}
	norm := NormalizeSubtitleLanguage(raw)
	switch norm {
	case "zh-CN":
		return "zh-cn"
	case "zh-TW":
		return "zh-tw"
	case "und":
		return ""
	default:
		return strings.ToLower(norm)
	}
}

// ComputeOpenSubtitlesHash calculates the 64-bit OpenSubtitles MovieHash for local regular media files >= 128 KiB.
func ComputeOpenSubtitlesHash(mediaPath string) (hash string, fileSize int64, ok bool) {
	trimmed := strings.TrimSpace(mediaPath)
	if trimmed == "" {
		return "", 0, false
	}
	low := strings.ToLower(trimmed)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") || strings.EqualFold(filepath.Ext(trimmed), ".strm") {
		return "", 0, false
	}
	lfi, err := os.Lstat(trimmed)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() || lfi.Size() < openSubtitlesMinFileSize {
		return "", 0, false
	}

	f, err := os.Open(trimmed)
	if err != nil {
		return "", 0, false
	}
	defer f.Close()

	sfi, err := f.Stat()
	if err != nil || !sfi.Mode().IsRegular() || sfi.Size() < openSubtitlesMinFileSize {
		return "", 0, false
	}
	size := sfi.Size()

	buf := make([]byte, openSubtitlesChunkBytes)
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, openSubtitlesChunkBytes), buf); err != nil {
		return "", 0, false
	}
	sum := uint64(size)
	for i := 0; i < openSubtitlesChunkBytes; i += 8 {
		sum += binary.LittleEndian.Uint64(buf[i : i+8])
	}

	if _, err := io.ReadFull(io.NewSectionReader(f, size-openSubtitlesChunkBytes, openSubtitlesChunkBytes), buf); err != nil {
		return "", 0, false
	}
	for i := 0; i < openSubtitlesChunkBytes; i += 8 {
		sum += binary.LittleEndian.Uint64(buf[i : i+8])
	}

	return fmt.Sprintf("%016x", sum), size, true
}

// encodeProviderSubID encodes URL-path-safe metadata tokens without ':' or '/' characters.
func encodeProviderSubID(tag, rawID, epToken, lang, format string) string {
	cleanToken := func(v string) string {
		var b strings.Builder
		for _, r := range strings.TrimSpace(v) {
			if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	return strings.Join([]string{
		cleanToken(tag),
		cleanToken(rawID),
		cleanToken(epToken),
		cleanToken(lang),
		cleanToken(format),
	}, "~")
}

func decodeProviderSubID(expectedPluginID, expectedTag, subtitleID string) (rawID, epHint, langHint, fmtHint string, ok bool) {
	s := strings.TrimSpace(subtitleID)
	if s == "" {
		return "", "", "", "", false
	}
	if idx := strings.IndexByte(s, ':'); idx > 0 {
		prefix := s[:idx]
		if !strings.EqualFold(prefix, expectedPluginID) && !strings.EqualFold(prefix, expectedTag) {
			return "", "", "", "", false
		}
		s = strings.TrimSpace(s[idx+1:])
	}
	if strings.Contains(s, "~") {
		parts := strings.Split(s, "~")
		if len(parts) < 2 || !strings.EqualFold(parts[0], expectedTag) {
			return "", "", "", "", false
		}
		rawID = parts[1]
		if len(parts) > 2 {
			epHint = parts[2]
		}
		if len(parts) > 3 {
			langHint = parts[3]
		}
		if len(parts) > 4 {
			fmtHint = parts[4]
		}
		return rawID, epHint, langHint, fmtHint, rawID != ""
	}
	return s, "", "", "", true
}

func stripHTMLText(raw string) string {
	noTags := reHTMLTag.ReplaceAllString(raw, " ")
	unescaped := html.UnescapeString(noTags)
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(unescaped, " "))
}

func urlHostLower(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Host))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func lookupProviderID(ids map[string]string, keys ...string) string {
	if len(ids) == 0 {
		return ""
	}
	for _, want := range keys {
		for k, v := range ids {
			if strings.EqualFold(strings.TrimSpace(k), want) {
				if tv := strings.TrimSpace(v); tv != "" {
					return tv
				}
			}
		}
	}
	return ""
}

func getString(cfg map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if raw, exists := cfg[k]; exists {
			if s, ok := raw.(string); ok {
				return s, true
			}
		}
	}
	return "", false
}

func getBool(cfg map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if raw, exists := cfg[k]; exists {
			switch v := raw.(type) {
			case bool:
				return v, true
			case string:
				if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
					return b, true
				}
			}
		}
	}
	return false, false
}

func getInt(cfg map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		if raw, exists := cfg[k]; exists {
			switch v := raw.(type) {
			case int:
				return v, true
			case int64:
				return int(v), true
			case float64:
				return int(v), true
			case json.Number:
				if i, err := v.Int64(); err == nil {
					return int(i), true
				}
			case string:
				if i, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					return i, true
				}
			}
		}
	}
	return 0, false
}

func doBoundedGet(ctx context.Context, client *http.Client, targetURL string, headers map[string]string, maxBytes int64) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, readErr := readBounded(resp.Body, maxBytes)
	if readErr != nil {
		return nil, resp, readErr
	}
	return body, resp, nil
}
