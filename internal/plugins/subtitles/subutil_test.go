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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

func TestComputeOpenSubtitlesHash(t *testing.T) {
	dir := t.TempDir()

	// 1. Empty / URL / .strm / missing / directory / small file (< 128 KiB)
	if _, _, ok := ComputeOpenSubtitlesHash(""); ok {
		t.Fatal("expected false for empty path")
	}
	if _, _, ok := ComputeOpenSubtitlesHash("https://example.com/movie.mkv"); ok {
		t.Fatal("expected false for HTTP URL")
	}
	if _, _, ok := ComputeOpenSubtitlesHash(filepath.Join(dir, "missing.mkv")); ok {
		t.Fatal("expected false for missing file")
	}
	if _, _, ok := ComputeOpenSubtitlesHash(dir); ok {
		t.Fatal("expected false for directory")
	}

	smallPath := filepath.Join(dir, "small.mkv")
	if err := os.WriteFile(smallPath, bytes.Repeat([]byte{0x01}, 64*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ComputeOpenSubtitlesHash(smallPath); ok {
		t.Fatal("expected false for file < 128 KiB")
	}

	strmPath := filepath.Join(dir, "remote.strm")
	if err := os.WriteFile(strmPath, bytes.Repeat([]byte("a"), 140*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ComputeOpenSubtitlesHash(strmPath); ok {
		t.Fatal("expected false for .strm file")
	}

	// 2. Valid regular file >= 128 KiB with deterministic head & tail words
	const totalSize = 200 * 1024
	data := make([]byte, totalSize)
	for i := 0; i < openSubtitlesChunkBytes; i += 8 {
		binary.LittleEndian.PutUint64(data[i:i+8], uint64(i+1))
	}
	tailStart := totalSize - openSubtitlesChunkBytes
	for i := 0; i < openSubtitlesChunkBytes; i += 8 {
		binary.LittleEndian.PutUint64(data[tailStart+i:tailStart+i+8], uint64(2*i+3))
	}

	var expected uint64 = totalSize
	for i := 0; i < openSubtitlesChunkBytes; i += 8 {
		expected += uint64(i + 1)
		expected += uint64(2*i + 3)
	}

	moviePath := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(moviePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	gotHash, gotSize, ok := ComputeOpenSubtitlesHash(moviePath)
	if !ok || gotSize != totalSize {
		t.Fatalf("ComputeOpenSubtitlesHash failed: ok=%v size=%d", ok, gotSize)
	}
	wantHash := fmt.Sprintf("%016x", expected)
	if gotHash != wantHash {
		t.Fatalf("hash mismatch: got %s, want %s", gotHash, wantHash)
	}
}

func TestDecodeSubtitleToUTF8(t *testing.T) {
	if got := DecodeSubtitleToUTF8(nil, ""); got != nil {
		t.Fatalf("expected nil for empty input, got %v", got)
	}

	sampleSRT := "1\n00:00:01,000 --> 00:00:03,000\n你好，世界！中英双语字幕测试。\n"

	// UTF-8 without BOM
	if got := string(DecodeSubtitleToUTF8([]byte(sampleSRT), "")); got != sampleSRT {
		t.Fatalf("UTF-8 passthrough mismatch: %q", got)
	}

	// UTF-8 with BOM
	withBOM := append([]byte{0xEF, 0xBB, 0xBF}, []byte(sampleSRT)...)
	if got := DecodeSubtitleToUTF8(withBOM, ""); bytes.HasPrefix(got, []byte{0xEF, 0xBB, 0xBF}) || string(got) != sampleSRT {
		t.Fatalf("UTF-8 BOM not stripped cleanly: %q", string(got))
	}

	// UTF-16LE with BOM & without BOM
	u16LEBOM, err := unicode.UTF16(unicode.LittleEndian, unicode.ExpectBOM).NewEncoder().Bytes([]byte(sampleSRT))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(DecodeSubtitleToUTF8(u16LEBOM, "")); got != sampleSRT {
		t.Fatalf("UTF-16LE BOM decode mismatch: %q", got)
	}
	u16LERaw, err := unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewEncoder().Bytes([]byte(sampleSRT))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(DecodeSubtitleToUTF8(u16LERaw, "")); got != sampleSRT {
		t.Fatalf("UTF-16LE BOM-less decode mismatch: %q", got)
	}

	// UTF-16BE with BOM & without BOM
	u16BEBOM, err := unicode.UTF16(unicode.BigEndian, unicode.ExpectBOM).NewEncoder().Bytes([]byte(sampleSRT))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(DecodeSubtitleToUTF8(u16BEBOM, "")); got != sampleSRT {
		t.Fatalf("UTF-16BE BOM decode mismatch: %q", got)
	}
	u16BERaw, err := unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewEncoder().Bytes([]byte(sampleSRT))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(DecodeSubtitleToUTF8(u16BERaw, "")); got != sampleSRT {
		t.Fatalf("UTF-16BE BOM-less decode mismatch: %q", got)
	}

	// GB18030 / GBK Simplified Chinese
	gbBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(sampleSRT))
	if err != nil {
		t.Fatal(err)
	}
	if utf8.Valid(gbBytes) {
		t.Fatal("expected GB18030 bytes to be non-UTF8")
	}
	if got := string(DecodeSubtitleToUTF8(gbBytes, "zh-CN")); got != sampleSRT {
		t.Fatalf("GB18030 with zh-CN hint mismatch: %q", got)
	}
	if got := string(DecodeSubtitleToUTF8(gbBytes, "")); got != sampleSRT {
		t.Fatalf("GB18030 heuristic without hint mismatch: %q", got)
	}

	// Big5 Traditional Chinese
	tradSRT := "1\n00:00:01,000 --> 00:00:04,000\n歡迎觀看繁體中文字幕測試，我們一起學習語言！謝謝大家。\n"
	big5Bytes, err := traditionalchinese.Big5.NewEncoder().Bytes([]byte(tradSRT))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(DecodeSubtitleToUTF8(big5Bytes, "zh-TW")); got != tradSRT {
		t.Fatalf("Big5 with zh-TW hint mismatch: got %q, want %q", got, tradSRT)
	}
	if got := string(DecodeSubtitleToUTF8(big5Bytes, "")); got != tradSRT {
		t.Fatalf("Big5 heuristic without hint mismatch: got %q, want %q", got, tradSRT)
	}
}

func makeZipBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		if strings.HasSuffix(name, "/") {
			if _, err := zw.Create(name); err != nil {
				t.Fatal(err)
			}
			continue
		}
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeGzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractAndDecodeSubtitleArchives(t *testing.T) {
	gbEnc := simplifiedchinese.GB18030.NewEncoder()
	ep2ChsAss, _ := gbEnc.Bytes([]byte("[Script Info]\nScriptType: v4.00+\n\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,第二集简体特效字幕\n"))
	ep2ChtAss, _ := traditionalchinese.Big5.NewEncoder().Bytes([]byte("[Script Info]\nScriptType: v4.00+\n\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,第二集繁體特效字幕，歡迎觀看我們的節目\n"))
	ep2Srt := []byte("1\n00:00:01,000 --> 00:00:03,000\nEpisode 2 plain SRT\n")
	ep1Ass := []byte("[Script Info]\nScriptType: v4.00+\nDialogue: Episode 1\n")

	zipPkg := makeZipBytes(t, map[string][]byte{
		"subs/":                                nil,
		"__MACOSX/._Show.S01E02.chs.ass":       []byte("junk"),
		"subs/.hidden.S01E02.ass":              []byte("hidden"),
		"../traversal/Show.S01E02.ass":         []byte("traversal"),
		"subs/readme.txt":                      []byte("readme"),
		"subs/Show.S01E01.chs&eng.ass":         ep1Ass,
		"subs/Show.S01E02.chs.srt":             ep2Srt,
		"subs/Show.S01E02.chs&eng.ass":         ep2ChsAss,
		"subs/Show.S01E02.cht.ass":             ep2ChtAss,
	})

	// 1. Select S01E02 Simplified Chinese .ass over S01E01 and .srt
	content, format, lang, err := ExtractAndDecodeSubtitle(zipPkg, "pack.zip", "S01E02", "zh-CN")
	if err != nil {
		t.Fatalf("ExtractAndDecodeSubtitle zip zh-CN failed: %v", err)
	}
	if format != "ass" || lang != "zh-CN" || !strings.Contains(string(content), "第二集简体特效字幕") {
		t.Fatalf("unexpected zip selection: format=%s lang=%s content=%q", format, lang, string(content))
	}

	// 2. Select S01E02 Traditional Chinese .ass when langHint is zh-TW
	contentTW, formatTW, langTW, err := ExtractAndDecodeSubtitle(zipPkg, "pack.zip", "S01E02", "zh-TW")
	if err != nil {
		t.Fatalf("ExtractAndDecodeSubtitle zip zh-TW failed: %v", err)
	}
	if formatTW != "ass" || langTW != "zh-TW" || !strings.Contains(string(contentTW), "第二集繁體特效字幕") {
		t.Fatalf("unexpected zip zh-TW selection: format=%s lang=%s content=%q", formatTW, langTW, string(contentTW))
	}

	// 3. GZIP compressed GB18030 .srt
	gbSRT, _ := gbEnc.Bytes([]byte("1\n00:00:01,000 --> 00:00:02,000\n压缩包字幕测试\n"))
	gzBytes := makeGzipBytes(t, gbSRT)
	gzContent, gzFmt, gzLang, err := ExtractAndDecodeSubtitle(gzBytes, "Movie.chs.srt.gz", "", "")
	if err != nil {
		t.Fatalf("gzip extract failed: %v", err)
	}
	if gzFmt != "srt" || gzLang != "zh-CN" || !strings.Contains(string(gzContent), "压缩包字幕测试") {
		t.Fatalf("unexpected gzip result: fmt=%s lang=%s body=%q", gzFmt, gzLang, string(gzContent))
	}

	// 4. Nested .zip inside .gz
	nestedGz := makeGzipBytes(t, zipPkg)
	nContent, nFmt, _, err := ExtractAndDecodeSubtitle(nestedGz, "pack.zip.gz", "S01E02", "zh-CN")
	if err != nil || nFmt != "ass" || !strings.Contains(string(nContent), "第二集简体特效字幕") {
		t.Fatalf("nested zip.gz failed: err=%v fmt=%s", err, nFmt)
	}

	// 5. Reject RAR and 7z binary archives cleanly
	if _, _, _, err := ExtractAndDecodeSubtitle([]byte("Rar!\x1a\x07\x00binarygarbage"), "sub.rar", "", "zh-CN"); !errors.Is(err, errUnsupportedArchive) {
		t.Fatalf("expected errUnsupportedArchive for RAR, got %v", err)
	}
	if _, _, _, err := ExtractAndDecodeSubtitle([]byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c, 0x00, 0x02}, "sub.7z", "", "zh-CN"); !errors.Is(err, errUnsupportedArchive) {
		t.Fatalf("expected errUnsupportedArchive for 7z, got %v", err)
	}

	// 6. Reject empty, oversized, corrupt archives, zip without subtitles, and zip-bomb (> 5 MiB uncompressed)
	if _, _, _, err := ExtractAndDecodeSubtitle(nil, "a.srt", "", ""); err == nil {
		t.Fatal("expected error for empty payload")
	}
	if _, _, _, err := ExtractAndDecodeSubtitle(bytes.Repeat([]byte("a"), maxSubtitleDownloadBytes+1), "a.srt", "", ""); err == nil {
		t.Fatal("expected error for payload > 5 MiB")
	}
	if _, _, _, err := ExtractAndDecodeSubtitle([]byte("PK\x03\x04corrupt"), "bad.zip", "", ""); err == nil {
		t.Fatal("expected error for corrupt zip")
	}
	if _, _, _, err := ExtractAndDecodeSubtitle([]byte{0x1f, 0x8b, 0x08, 0x00, 0xff}, "bad.gz", "", ""); err == nil {
		t.Fatal("expected error for corrupt gzip")
	}
	noSubZip := makeZipBytes(t, map[string][]byte{"readme.nfo": []byte("hello")})
	if _, _, _, err := ExtractAndDecodeSubtitle(noSubZip, "nosub.zip", "", ""); !errors.Is(err, errNoSubtitleInZip) {
		t.Fatalf("expected errNoSubtitleInZip, got %v", err)
	}

	// Zip bomb: highly compressible > 5 MiB entry inside tiny < 50 KiB zip
	bombZip := makeZipBytes(t, map[string][]byte{
		"bomb.srt": bytes.Repeat([]byte("A"), maxSubtitleDownloadBytes+1024),
	})
	if len(bombZip) >= maxSubtitleDownloadBytes {
		t.Fatalf("compressed bomb unexpectedly large: %d", len(bombZip))
	}
	if _, _, _, err := ExtractAndDecodeSubtitle(bombZip, "bomb.zip", "", ""); err == nil {
		t.Fatal("expected zip bomb > 5 MiB uncompressed to be rejected")
	}

	// Zip entry cap (> 64 entries): entry #70 should be ignored if first 64 have no subtitles
	var manyBuf bytes.Buffer
	mzw := zip.NewWriter(&manyBuf)
	for i := 0; i < maxZipEntries+5; i++ {
		name := fmt.Sprintf("note_%03d.txt", i)
		if i == maxZipEntries+2 {
			name = "late_entry.srt"
		}
		fw, _ := mzw.Create(name)
		_, _ = fw.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nLate\n"))
	}
	_ = mzw.Close()
	if _, _, _, err := ExtractAndDecodeSubtitle(manyBuf.Bytes(), "many.zip", "", ""); !errors.Is(err, errNoSubtitleInZip) {
		t.Fatalf("expected entry beyond maxZipEntries cap to be ignored, got %v", err)
	}
}

func TestFormatLanguageAndEpisodeHelpers(t *testing.T) {
	// InferSubtitleFormat by filename, bare format, and content sniffing
	formatCases := []struct {
		name    string
		content string
		want    string
	}{
		{"movie.ASS", "", "ass"},
		{"movie.ssa", "", "ssa"},
		{"movie.SRT.gz", "", "srt"},
		{"movie.webvtt", "", "vtt"},
		{"movie.sub", "", "sub"},
		{".vtt", "", "vtt"},
		{"ssa", "", "ssa"},
		{"sub", "", "sub"},
		{"unknown.bin", "[Script Info]\nScriptType: v4.00+\n", "ass"},
		{"unknown.bin", "[Script Info]\n[V4 Styles]\n", "ssa"},
		{"unknown.bin", "WEBVTT\n\n00:01.000 --> 00:02.000\nHi", "vtt"},
		{"unknown.bin", "{1}{25}MicroDVD subtitle line", "sub"},
		{"unknown.bin", "1\n00:00:01,000 --> 00:00:02,000\nHello", "srt"},
		{"unknown.bin", "just plain text lines", "srt"},
	}
	for _, tc := range formatCases {
		if got := InferSubtitleFormat(tc.name, []byte(tc.content)); got != tc.want {
			t.Errorf("InferSubtitleFormat(%q, %q) = %q, want %q", tc.name, tc.content, got, tc.want)
		}
	}

	// Language normalization, ISO-639-2, and OpenSubtitles codes
	langCases := []struct {
		raw   string
		norm  string
		iso3  string
		osAPI string
	}{
		{"chi", "zh-CN", "chi", "zh-cn,zh-tw"},
		{"zh-CN", "zh-CN", "chi", "zh-cn"},
		{"chs", "zh-CN", "chi", "zh-cn"},
		{"简英双语", "zh-CN", "chi", "zh-cn"},
		{"zh-TW", "zh-TW", "chi", "zh-tw"},
		{"cht", "zh-TW", "chi", "zh-tw"},
		{"繁體中文", "zh-TW", "chi", "zh-tw"},
		{"eng", "en", "eng", "en"},
		{"en-US", "en", "eng", "en"},
		{"jpn", "ja", "jpn", "ja"},
		{"kor", "ko", "kor", "ko"},
		{"fre", "fr", "fre", "fr"},
		{"ger", "de", "ger", "de"},
		{"spa", "es", "spa", "es"},
		{"rus", "ru", "rus", "ru"},
		{"", "und", "und", ""},
		{"ita", "ita", "ita", "ita"},
	}
	for _, tc := range langCases {
		if got := NormalizeSubtitleLanguage(tc.raw); got != tc.norm {
			t.Errorf("NormalizeSubtitleLanguage(%q) = %q, want %q", tc.raw, got, tc.norm)
		}
		if got := ThreeLetterISOLanguage(tc.raw); got != tc.iso3 {
			t.Errorf("ThreeLetterISOLanguage(%q) = %q, want %q", tc.raw, got, tc.iso3)
		}
		if got := OpenSubtitlesLanguageCode(tc.raw); got != tc.osAPI {
			t.Errorf("OpenSubtitlesLanguageCode(%q) = %q, want %q", tc.raw, got, tc.osAPI)
		}
	}

	// Episode parsing variations
	for _, epTC := range []struct {
		in   string
		s, e int
	}{
		{"Show.S02E05.1080p.ass", 2, 5},
		{"Show.2x05.srt", 2, 5},
		{"Show.EP05.ass", 0, 5},
		{"动画 第05集 简体.ass", 0, 5},
		{"[SubGroup][05][1080p].ass", 0, 5},
	} {
		gs, ge, ok := parseEpisodeNumbers(epTC.in)
		if !ok || gs != epTC.s || ge != epTC.e {
			t.Errorf("parseEpisodeNumbers(%q) = (%d,%d,%v), want (%d,%d,true)", epTC.in, gs, ge, ok, epTC.s, epTC.e)
		}
	}

	// Score English preference & config map type conversions
	if ScoreSubtitleFilename("Movie.eng.srt", "", "en") <= ScoreSubtitleFilename("Movie.chs.srt", "", "en") {
		t.Fatal("expected English subtitle to score higher when langHint=en")
	}
	cfg := map[string]any{
		"b_str": "true",
		"i64":   int64(42),
		"f64":   float64(19),
		"jnum":  json.Number("77"),
		"snum":  "88",
	}
	if b, ok := getBool(cfg, "b_str"); !ok || !b {
		t.Fatalf("getBool string failed: %v %v", b, ok)
	}
	for _, k := range []string{"i64", "f64", "jnum", "snum"} {
		if _, ok := getInt(cfg, k); !ok {
			t.Fatalf("getInt(%s) failed", k)
		}
	}

	// Provider ID encode/decode
	enc := encodeProviderSubID("os", "9988", "S01E02", "zh-CN", "ass")
	if strings.ContainsAny(enc, ":/ ") {
		t.Fatalf("encoded ID contains unsafe URL characters: %q", enc)
	}
	id, ep, lg, fm, ok := decodeProviderSubID("ambra.builtin.opensubtitles", "os", "ambra.builtin.opensubtitles:"+enc)
	if !ok || id != "9988" || ep != "S01E02" || lg != "zh-CN" || fm != "ass" {
		t.Fatalf("decodeProviderSubID mismatch: %s %s %s %s %v", id, ep, lg, fm, ok)
	}
	if _, _, _, _, ok := decodeProviderSubID("ambra.builtin.opensubtitles", "os", "assrt~9988~~zh-CN~ass"); ok {
		t.Fatal("expected mismatched provider tag to be rejected")
	}
}

func TestSSRFSafeClientAndRedirectHeaderStripping(t *testing.T) {
	// 1. SSRF validation blocks private/loopback/metadata URLs when customClient=false
	for _, unsafeURL := range []string{
		"http://127.0.0.1:8080/api",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.168.1.10/sub.srt",
		"ftp://example.com/sub.srt",
		"http:///no-host",
	} {
		if _, err := validateConfigurableBaseURL("test", unsafeURL, "https://api.example.com", false); err == nil {
			t.Errorf("expected validateConfigurableBaseURL to reject %q", unsafeURL)
		}
		if err := ValidateDownloadURL(unsafeURL, false); err == nil {
			t.Errorf("expected ValidateDownloadURL to reject %q", unsafeURL)
		}
	}

	// 2. Cross-host redirect strips Authorization, Api-Key, X-Api-Key, and Cookie headers
	var targetGotHeaders http.Header
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetGotHeaders = r.Header.Clone()
		w.Header().Set("Content-Disposition", `attachment; filename="redirected.chs.srt"`)
		_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nOK\n"))
	}))
	defer targetSrv.Close()

	var originGotHeaders http.Header
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/same-host" {
			http.Redirect(w, r, "/same-host-dest", http.StatusFound)
			return
		}
		if r.URL.Path == "/same-host-dest" {
			originGotHeaders = r.Header.Clone()
			_, _ = w.Write([]byte("same"))
			return
		}
		http.Redirect(w, r, targetSrv.URL+"/file.zip", http.StatusFound)
	}))
	defer originSrv.Close()

	client := wrapSubtitleHTTPClient(originSrv.Client(), true)

	// Cross-host redirect
	body, resp, err := doBoundedGet(context.Background(), client, originSrv.URL+"/start", map[string]string{
		"Authorization": "Bearer secret-jwt",
		"Api-Key":       "secret-api-key",
		"X-Api-Key":     "secret-x-key",
		"Cookie":        "sid=secret-cookie",
	}, maxAPIResponseBytes)
	if err != nil {
		t.Fatalf("cross-host redirect failed: %v", err)
	}
	if !strings.Contains(string(body), "OK") {
		t.Fatalf("unexpected body: %q", string(body))
	}
	if fn := filenameFromResponse(resp, originSrv.URL); fn != "redirected.chs.srt" {
		t.Fatalf("expected Content-Disposition filename, got %q", fn)
	}
	for _, hdr := range []string{"Authorization", "Api-Key", "X-Api-Key", "Cookie"} {
		if got := targetGotHeaders.Get(hdr); got != "" {
			t.Errorf("leaked sensitive header %s=%q across cross-host redirect", hdr, got)
		}
	}

	// Same-host redirect keeps headers
	_, _, err = doBoundedGet(context.Background(), client, originSrv.URL+"/same-host", map[string]string{
		"Api-Key": "keep-same-host",
	}, maxAPIResponseBytes)
	if err != nil || originGotHeaders.Get("Api-Key") != "keep-same-host" {
		t.Fatalf("expected same-host redirect to retain Api-Key, err=%v got=%q", err, originGotHeaders.Get("Api-Key"))
	}

	// Production safe client rejects loopback dial/redirect
	prodClient := newSafeSubtitleClient(2 * time.Second)
	if _, _, err := doBoundedGet(context.Background(), prodClient, originSrv.URL+"/start", nil, 1024); err == nil {
		t.Fatal("expected production safe client to block loopback connection")
	}

	// HTTPS -> HTTP downgrade check in CheckRedirect
	prevReq, _ := http.NewRequest(http.MethodGet, "https://example.com/a", nil)
	nextReq, _ := http.NewRequest(http.MethodGet, "http://example.com/b", nil)
	if err := client.CheckRedirect(nextReq, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected CheckRedirect to block https -> http downgrade")
	}
	if _, err := resolveRelativeURL("https://example.com/a", "javascript:alert(1)"); err == nil {
		t.Fatal("expected resolveRelativeURL to reject javascript: scheme")
	}
	u, _ := url.Parse("https://example.com/sub/test.ass")
	if fn := filenameFromResponse(&http.Response{Request: &http.Request{URL: u}}, ""); fn != "test.ass" {
		t.Fatalf("expected filename test.ass, got %q", fn)
	}
}

func TestSubutilAdditionalEdgeBranches(t *testing.T) {
	// 1. wrapSubtitleHTTPClient edge checks (max redirects, nil URL, bad scheme, prevCheck)
	prevCalled := false
	customBase := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			prevCalled = true
			return nil
		},
	}
	wrapped := wrapSubtitleHTTPClient(customBase, true)
	manyVia := make([]*http.Request, maxRedirectHops)
	validReq, _ := http.NewRequest(http.MethodGet, "https://example.com/ok", nil)
	if err := wrapped.CheckRedirect(validReq, manyVia); err == nil {
		t.Fatal("expected maxRedirectHops error")
	}
	if err := wrapped.CheckRedirect(&http.Request{URL: nil}, nil); err == nil {
		t.Fatal("expected nil URL redirect error")
	}
	ftpReq, _ := http.NewRequest(http.MethodGet, "ftp://example.com/file", nil)
	if err := wrapped.CheckRedirect(ftpReq, nil); err == nil {
		t.Fatal("expected ftp scheme redirect error")
	}
	if err := wrapped.CheckRedirect(validReq, nil); err != nil || !prevCalled {
		t.Fatalf("expected prevCheck delegation, err=%v prevCalled=%v", err, prevCalled)
	}
	nonCustomWrapped := wrapSubtitleHTTPClient(&http.Client{}, false)
	loopReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/a", nil)
	if err := nonCustomWrapped.CheckRedirect(loopReq, nil); err == nil {
		t.Fatal("expected SSRF block in non-custom CheckRedirect")
	}

	// 2. resolveRelativeURL & filenameFromResponse fallbacks
	if _, err := resolveRelativeURL("https://example.com", "   "); err == nil {
		t.Fatal("expected empty ref error")
	}
	if _, err := resolveRelativeURL("://bad-base", "/sub.srt"); err == nil {
		t.Fatal("expected invalid base url error")
	}
	if _, err := resolveRelativeURL("https://example.com", "://bad-ref"); err == nil {
		t.Fatal("expected invalid ref url error")
	}
	if fn := filenameFromResponse(nil, "https://example.com/dl/fallback.ass"); fn != "fallback.ass" {
		t.Fatalf("expected fallback.ass, got %q", fn)
	}
	if fn := filenameFromResponse(nil, ""); fn != "" {
		t.Fatalf("expected empty filename, got %q", fn)
	}

	// 3. Zip whitespace-only skip & inferLanguageFromFilename for eng/jpn/kor
	wsZip := makeZipBytes(t, map[string][]byte{
		"a.S01E02.chs.ass": []byte("   \n\t  "),
		"b.S01E02.kor.vtt": []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\n안녕하세요\n"),
	})
	decBytes, decFmt, decLang, err := ExtractAndDecodeSubtitle(wsZip, "ws.zip", "S01E02", "")
	if err != nil || decFmt != "vtt" || decLang != "ko" || !strings.Contains(string(decBytes), "안녕하세요") {
		t.Fatalf("unexpected wsZip fallback result: err=%v fmt=%s lang=%s", err, decFmt, decLang)
	}
	if _, _, _, err := ExtractAndDecodeSubtitle([]byte("   \n "), "empty.srt", "", ""); err == nil {
		t.Fatal("expected error for whitespace-only plain subtitle")
	}
	if got := inferLanguageFromFilename("Movie.eng.srt"); got != "en" {
		t.Fatalf("expected en, got %q", got)
	}
	if got := inferLanguageFromFilename("Anime.jpn.ass"); got != "ja" {
		t.Fatalf("expected ja, got %q", got)
	}
	if !shouldSkipArchiveEntry("") {
		t.Fatal("expected empty archive path to be skipped")
	}

	// 4. ScoreSubtitleFilename format & language branches + formatEpisodeQueryToken
	_ = ScoreSubtitleFilename("a.ssa", "", "")
	_ = ScoreSubtitleFilename("a.vtt", "", "")
	_ = ScoreSubtitleFilename("a.sub", "", "")
	_ = ScoreSubtitleFilename("a.chs&eng.srt", "", "")
	_ = ScoreSubtitleFilename("a.chs.srt", "", "")
	_ = ScoreSubtitleFilename("a.cht.srt", "", "zh-CN")
	_ = ScoreSubtitleFilename("a.chs.srt", "", "zh-TW")
	_ = ScoreSubtitleFilename("a.chs&eng.srt", "", "en")

	// 5. UTF-8 BOM followed by GB18030 bytes & replacement rune counting
	gbText, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("简体字测试，包含GBK专有编码如：镕、啰、囧"))
	bomPlusGB := append([]byte{0xEF, 0xBB, 0xBF}, gbText...)
	if got := string(DecodeSubtitleToUTF8(bomPlusGB, "zh-TW")); !strings.Contains(got, "简体字测试") {
		t.Fatalf("expected GB18030 fallback when Big5 produces replacement runes, got %q", got)
	}
	if n := countReplacementRunes([]byte("abc\ufffdd")); n != 1 {
		t.Fatalf("expected 1 replacement rune, got %d", n)
	}

	// 6. Language / ID / helper edge cases
	if got := NormalizeSubtitleLanguage("custom 中英字幕组"); got != "zh-CN" {
		t.Fatalf("expected zh-CN, got %q", got)
	}
	if got := NormalizeSubtitleLanguage("pure english sub"); got != "en" {
		t.Fatalf("expected en, got %q", got)
	}
	if got := NormalizeSubtitleLanguage("???未知符号"); got != "und" {
		t.Fatalf("expected und, got %q", got)
	}
	if got := ThreeLetterISOLanguage("pl"); got != "" {
		t.Fatalf("expected empty 3-letter code for 2-char unknown code, got %q", got)
	}
	if _, _, _, _, ok := decodeProviderSubID("ambra.builtin.assrt", "assrt", ""); ok {
		t.Fatal("expected empty subtitleID rejected")
	}
	if _, _, _, _, ok := decodeProviderSubID("ambra.builtin.assrt", "assrt", "other.plugin:123"); ok {
		t.Fatal("expected mismatched plugin prefix rejected")
	}
	if got := urlHostLower("://bad"); got != "" {
		t.Fatalf("expected empty host for malformed url, got %q", got)
	}
	if got := firstNonEmpty("", "   "); got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
	if got := lookupProviderID(nil, "imdb"); got != "" {
		t.Fatalf("expected empty lookup on nil map, got %q", got)
	}
	if got := lookupProviderID(map[string]string{"tvdb": "12"}, "imdb"); got != "" {
		t.Fatalf("expected empty lookup on missing key, got %q", got)
	}
}

func TestOriginDowngradeSymlinkHashMultiHopRedirectAndSecretRedaction(t *testing.T) {
	// 1. ComputeOpenSubtitlesHash MUST reject symlinks via os.Lstat even when pointing to a valid >=128 KiB regular file
	dir := t.TempDir()
	realMovie := filepath.Join(dir, "real_movie.mkv")
	if err := os.WriteFile(realMovie, bytes.Repeat([]byte{0x42}, 150*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ComputeOpenSubtitlesHash(realMovie); !ok {
		t.Fatal("expected regular file hash to succeed")
	}
	symMovie := filepath.Join(dir, "sym_movie.mkv")
	if err := os.Symlink(realMovie, symMovie); err == nil {
		if _, _, ok := ComputeOpenSubtitlesHash(symMovie); ok {
			t.Fatal("expected ComputeOpenSubtitlesHash to reject symlink via os.Lstat")
		}
	}

	// 2. isSameOriginNoDowngrade checks
	for _, tc := range []struct {
		base, target string
		want         bool
	}{
		{"https://subhd.tv", "https://subhd.tv/a/123", true},
		{"https://SUBHD.TV:443", "https://subhd.tv:443/down/1.zip", true},
		{"http://mirror.local:8080", "http://mirror.local:8080/search", true},
		{"http://mirror.local:8080", "https://mirror.local:8080/search", true},
		{"https://subhd.tv", "http://subhd.tv/down/1.zip", false},
		{"https://subhd.tv", "https://oss.cdn.example.com/1.zip", false},
		{"https://subhd.tv:443", "https://subhd.tv:8443/1.zip", false},
		{"", "https://subhd.tv/a", false},
		{"https://subhd.tv", "ftp://subhd.tv/a", false},
	} {
		if got := isSameOriginNoDowngrade(tc.base, tc.target); got != tc.want {
			t.Fatalf("isSameOriginNoDowngrade(%q, %q) = %v, want %v", tc.base, tc.target, got, tc.want)
		}
	}

	// 3. redactSecretError redacts raw + url.QueryEscape(secret) and preserves context sentinels
	if redactSecretError(nil, "sec") != nil {
		t.Fatal("expected nil for nil error")
	}
	rawSec := "tok+sec/99=?&x"
	escSec := url.QueryEscape(rawSec)
	wrappedCancel := fmt.Errorf("Get \"https://api.assrt.net/v1/sub/search?token=%s\" (auth=%s): %w", escSec, rawSec, context.Canceled)
	redacted := redactSecretError(wrappedCancel, "", rawSec)
	if strings.Contains(redacted.Error(), rawSec) || strings.Contains(redacted.Error(), escSec) || !strings.Contains(redacted.Error(), "REDACTED") {
		t.Fatalf("expected raw and query-escaped secret redacted, got %q", redacted.Error())
	}
	if !errors.Is(redacted, context.Canceled) {
		t.Fatal("expected context.Canceled sentinel preserved")
	}
	wrappedDL := fmt.Errorf("url?token=%s: %w", rawSec, context.DeadlineExceeded)
	if !errors.Is(redactSecretError(wrappedDL, rawSec), context.DeadlineExceeded) {
		t.Fatal("expected context.DeadlineExceeded sentinel preserved")
	}

	// 4. Multi-hop cross-origin redirect strips sensitive headers + Referer, and denies 307/308 body redirects
	var landedHeaders http.Header
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop1" {
			http.Redirect(w, r, "/hop2", http.StatusFound)
			return
		}
		landedHeaders = r.Header.Clone()
		_, _ = w.Write([]byte("ok"))
	}))
	defer cdnSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login307" {
			http.Redirect(w, r, cdnSrv.URL+"/hop2", http.StatusTemporaryRedirect)
			return
		}
		http.Redirect(w, r, cdnSrv.URL+"/hop1", http.StatusFound)
	}))
	defer originSrv.Close()

	client := wrapSubtitleHTTPClient(originSrv.Client(), true)
	headers := make(map[string]string, len(sensitiveRedirectHeaders))
	for _, h := range sensitiveRedirectHeaders {
		headers[h] = "secret-" + h
	}
	if _, _, err := doBoundedGet(context.Background(), client, originSrv.URL+"/go", headers, 1024); err != nil {
		t.Fatalf("multi-hop subtitle redirect failed: %v", err)
	}
	for _, h := range sensitiveRedirectHeaders {
		if got := landedHeaders.Get(h); got != "" {
			t.Fatalf("expected header %s stripped across multi-hop redirect, got %q", h, got)
		}
	}

	postReq, _ := http.NewRequest(http.MethodPost, originSrv.URL+"/login307", strings.NewReader(`{"username":"u","password":"p"}`))
	if resp, err := client.Do(postReq); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected 307 cross-origin POST redirect with body to be rejected")
	} else if !strings.Contains(err.Error(), "cross-origin redirect with request body denied") {
		t.Fatalf("unexpected error: %v", err)
	}
}

