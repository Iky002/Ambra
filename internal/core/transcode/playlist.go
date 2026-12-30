package transcode

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

const (
	// TicksPerSecond is the Emby/.NET tick resolution (10,000,000 ticks = 1 second).
	TicksPerSecond = 10_000_000
	// DefaultSegmentDuration is the default HLS segment duration in seconds.
	DefaultSegmentDuration = 6
	// maxPlaylistSegments caps generated virtual HLS playlist segments to prevent unbounded allocation.
	maxPlaylistSegments = 100_000
)

// SubtitleTrackInfo describes a WebVTT subtitle track exposed in an HLS master playlist.
type SubtitleTrackInfo struct {
	Index     int
	Language  string
	Title     string
	IsDefault bool
	IsForced  bool
	URI       string
}

// PlaylistParams configures virtual HLS master/media playlist generation.
type PlaylistParams struct {
	ItemID           string
	PlaylistID       string // default "main"
	DurationTicks    int64
	DurationSec      float64 // if > 0 overrides DurationTicks
	SegmentDuration  int     // seconds, default 6
	SegmentContainer string  // "ts" (default), "mp4", "m4s"
	Bandwidth        int     // bits/sec for master.m3u8
	Width            int
	Height           int
	VideoCodec       string
	AudioCodec       string
	Query            url.Values // preserved query parameters for child playlist / segment URLs
	Subtitles        []SubtitleTrackInfo
	IsLive           bool // emit live/event media playlist without VOD or ENDLIST
}

// SegmentDurations computes the exact segment count N = ceil(D / S) and per-segment durations.
// Each segment except the last has duration S; the last segment has the exact remainder.
func SegmentDurations(durationSec float64, segDur int) []float64 {
	if segDur <= 0 {
		segDur = DefaultSegmentDuration
	}
	if math.IsNaN(durationSec) || math.IsInf(durationSec, 0) || durationSec <= 0 {
		return nil
	}
	s := float64(segDur)
	countFloat := math.Ceil(durationSec / s)
	if countFloat <= 0 {
		return nil
	}
	count := int(countFloat)
	if countFloat > maxPlaylistSegments {
		count = maxPlaylistSegments
		durationSec = float64(maxPlaylistSegments) * s
	}
	out := make([]float64, 0, count)
	remaining := durationSec
	for i := 0; i < count; i++ {
		if i < count-1 {
			out = append(out, s)
			remaining -= s
		} else {
			if remaining < 0.001 {
				// Avoid emitting a near-zero trailing segment due to floating point drift
				if len(out) > 0 {
					break
				}
				remaining = s
			}
			out = append(out, math.Round(remaining*1_000_000)/1_000_000)
		}
	}
	return out
}

// BuildMasterPlaylist generates an HLS master.m3u8 pointing to main.m3u8.
func BuildMasterPlaylist(p PlaylistParams) string {
	bw := p.Bandwidth
	if bw <= 0 {
		bw = 4_000_000
	}
	codecs := hlsCodecsAttr(p.VideoCodec, p.AudioCodec)

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	if ext := normalizeSegmentExt(p.SegmentContainer); ext == "mp4" || ext == "m4s" {
		b.WriteString("#EXT-X-VERSION:7\n")
	} else {
		b.WriteString("#EXT-X-VERSION:3\n")
	}
	for _, sub := range p.Subtitles {
		name := strings.TrimSpace(sub.Title)
		if name == "" {
			name = strings.TrimSpace(sub.Language)
		}
		if name == "" {
			name = fmt.Sprintf("Track %d", sub.Index)
		}
		lang := strings.TrimSpace(sub.Language)
		if lang == "" {
			lang = "und"
		}
		defVal := "NO"
		if sub.IsDefault {
			defVal = "YES"
		}
		forcedVal := "NO"
		if sub.IsForced {
			forcedVal = "YES"
		}
		b.WriteString(fmt.Sprintf(
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"%s\",LANGUAGE=\"%s\",DEFAULT=%s,AUTOSELECT=YES,FORCED=%s,URI=\"%s\"\n",
			sanitizeHLSAttr(name),
			sanitizeHLSAttr(lang),
			defVal,
			forcedVal,
			sanitizeHLSAttr(sub.URI),
		))
	}
	b.WriteString(fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d", bw))
	if p.Width > 0 && p.Height > 0 {
		b.WriteString(fmt.Sprintf(",RESOLUTION=%dx%d", p.Width, p.Height))
	}
	if codecs != "" {
		b.WriteString(fmt.Sprintf(",CODECS=\"%s\"", codecs))
	}
	if len(p.Subtitles) > 0 {
		b.WriteString(",SUBTITLES=\"subs\"")
	}
	b.WriteByte('\n')

	target := "main.m3u8"
	if q := encodeQuery(p.Query); q != "" {
		target += "?" + q
	}
	b.WriteString(target)
	b.WriteByte('\n')
	return b.String()
}

// ABRVariant describes a single quality rung in a multi-variant HLS master playlist.
type ABRVariant struct {
	Bandwidth int
	Width     int
	Height    int
	Codecs    string
	URI       string
}

type abrRung struct {
	width           int
	height          int
	bitrate         int
	requireExplicit bool // only include when sourceHeight is known and >= height
}

var standardABRRungs = []abrRung{
	{width: 3840, height: 2160, bitrate: 20_000_000, requireExplicit: true},
	{width: 1920, height: 1080, bitrate: 8_000_000},
	{width: 1280, height: 720, bitrate: 4_000_000},
	{width: 854, height: 480, bitrate: 1_500_000},
}

// BuildABRVariants generates a descending multi-variant ABR ladder (e.g. 1080p 8Mbps, 720p 4Mbps, 480p 1.5Mbps),
// strictly clamped to fit within the source bounding box and <= maxBitrate (never upscaling; always returning at least 1 rung).
func BuildABRVariants(sourceWidth, sourceHeight, maxBitrate, audioBitrate int, videoCodec, audioCodec string, baseQuery url.Values) []ABRVariant {
	if audioBitrate < 0 {
		audioBitrate = 0
	}
	basePlaySessionID := queryGetFold(baseQuery, "playsessionid")
	codecs := hlsCodecsAttr(videoCodec, audioCodec)
	makeVariant := func(w, h, bitrate int) ABRVariant {
		q := cloneQueryWithout(baseQuery,
			"maxwidth", "maxheight", "videobitrate", "abr", "enableadaptivebitrate", "playsessionid",
		)
		if w > 0 {
			q.Set("MaxWidth", strconv.Itoa(w))
		}
		if h > 0 {
			q.Set("MaxHeight", strconv.Itoa(h))
		}
		if bitrate > 0 {
			q.Set("VideoBitRate", strconv.Itoa(bitrate))
		}
		if basePlaySessionID != "" {
			q.Set("PlaySessionId", fmt.Sprintf("%s-abr-%dp-%d", basePlaySessionID, h, bitrate))
		} else {
			q.Set("PlaySessionId", fmt.Sprintf("abr-%dp-%d", h, bitrate))
		}
		uri := "main.m3u8"
		if enc := encodeQuery(q); enc != "" {
			uri += "?" + enc
		}
		return ABRVariant{
			Bandwidth: bitrate + audioBitrate,
			Width:     w,
			Height:    h,
			Codecs:    codecs,
			URI:       uri,
		}
	}

	variants := make([]ABRVariant, 0, len(standardABRRungs))
	for _, r := range standardABRRungs {
		if r.requireExplicit && sourceHeight < r.height && sourceWidth < r.width {
			continue
		}
		if (sourceHeight > 0 || sourceWidth > 0) && r.height > sourceHeight && r.width > sourceWidth {
			continue
		}
		if maxBitrate > 0 && r.bitrate > maxBitrate {
			continue
		}
		w, h := computeRungDimensions(sourceWidth, sourceHeight, r.width, r.height)
		variants = append(variants, makeVariant(w, h, r.bitrate))
	}

	if len(variants) == 0 {
		h := 480
		if sourceHeight > 0 && sourceHeight < h {
			h = sourceHeight
		}
		w, fh := computeRungDimensions(sourceWidth, sourceHeight, 854, h)
		bitrate := 1_500_000
		if maxBitrate > 0 && maxBitrate < bitrate {
			bitrate = maxBitrate
		}
		variants = append(variants, makeVariant(w, fh, bitrate))
	}

	return variants
}

func queryGetFold(q url.Values, lowerKey string) string {
	for k, vals := range q {
		if strings.EqualFold(k, lowerKey) {
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// StripABRPlaySessionSuffix removes a trailing "-abr-<height>p-<bitrate>" variant suffix
// appended by BuildABRVariants, preserving the base play session ID (or session key prefix).
func StripABRPlaySessionSuffix(psID string) string {
	s := strings.TrimSpace(psID)
	idx := strings.LastIndex(s, "-abr-")
	if idx <= 0 {
		return s
	}
	rest := s[idx+len("-abr-"):]
	pIdx := strings.Index(rest, "p-")
	if pIdx <= 0 || pIdx+2 >= len(rest) {
		return s
	}
	if !isAllASCIIDigits(rest[:pIdx]) || !isAllASCIIDigits(rest[pIdx+2:]) {
		return s
	}
	if s[idx-1] == ':' {
		return s
	}
	return s[:idx]
}

func splitPlaySessionUserPrefix(psID string) (prefix, tail string) {
	if idx := strings.IndexByte(psID, ':'); idx > 0 && idx+1 < len(psID) {
		return psID[:idx], psID[idx+1:]
	}
	return "", psID
}

// LogicalPlaySessionID returns the canonical logical PlaySessionId by stripping any
// leading "<userID>:" scope prefix and any trailing "-abr-<height>p-<bitrate>" suffix.
func LogicalPlaySessionID(psID string) string {
	s := StripABRPlaySessionSuffix(strings.TrimSpace(psID))
	_, tail := splitPlaySessionUserPrefix(s)
	return StripABRPlaySessionSuffix(tail)
}

// matchesPlaySessionID reports whether sessionPS and queryPS refer to the same logical play session.
// It matches exact strings, ABR rung variants of the same logical session, and user-scoped vs raw
// PlaySessionIDs, while never matching two differently-prefixed user-scoped IDs.
func matchesPlaySessionID(sessionPS, queryPS string) bool {
	s := strings.TrimSpace(sessionPS)
	q := strings.TrimSpace(queryPS)
	if s == "" || q == "" {
		return false
	}
	if s == q {
		return true
	}
	sBase := StripABRPlaySessionSuffix(s)
	qBase := StripABRPlaySessionSuffix(q)
	if sBase == qBase {
		return true
	}
	sPref, sTail := splitPlaySessionUserPrefix(sBase)
	qPref, qTail := splitPlaySessionUserPrefix(qBase)
	if sPref != "" && qPref != "" && sPref != qPref {
		return false
	}
	return sTail != "" && sTail == qTail
}

func computeRungDimensions(sourceWidth, sourceHeight, boxWidth, boxHeight int) (int, int) {
	if sourceWidth > 0 && sourceHeight > 0 && boxWidth > 0 && boxHeight > 0 {
		scaleW := float64(boxWidth) / float64(sourceWidth)
		scaleH := float64(boxHeight) / float64(sourceHeight)
		scale := math.Min(scaleW, scaleH)
		if scale > 1.0 {
			scale = 1.0
		}
		w := int(math.Round(float64(sourceWidth)*scale/2.0)) * 2
		h := int(math.Round(float64(sourceHeight)*scale/2.0)) * 2
		if w < 2 {
			w = 2
		}
		if h < 2 {
			h = 2
		}
		return w, h
	}
	return boxWidth, boxHeight
}

func cloneQueryWithout(raw url.Values, stripLower ...string) url.Values {
	out := make(url.Values, len(raw)+3)
	strip := make(map[string]bool, len(stripLower))
	for _, k := range stripLower {
		strip[k] = true
	}
	for k, vals := range raw {
		if strip[strings.ToLower(k)] {
			continue
		}
		out[k] = append([]string(nil), vals...)
	}
	return out
}

// BuildABRMasterPlaylist generates a multi-variant HLS master playlist from the given ABR variants.
func BuildABRMasterPlaylist(variants []ABRVariant) string {
	return BuildABRMasterPlaylistWithOptions(variants, "", nil)
}

// BuildABRMasterPlaylistWithOptions generates a multi-variant HLS master playlist with optional
// fMP4 version header and WebVTT subtitle media tracks.
func BuildABRMasterPlaylistWithOptions(variants []ABRVariant, segmentContainer string, subtitles []SubtitleTrackInfo) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	if ext := normalizeSegmentExt(segmentContainer); ext == "mp4" || ext == "m4s" {
		b.WriteString("#EXT-X-VERSION:7\n")
	} else {
		b.WriteString("#EXT-X-VERSION:3\n")
	}
	writeSubtitleMediaTracks(&b, subtitles)
	for _, v := range variants {
		uri := strings.TrimSpace(v.URI)
		if uri == "" {
			continue
		}
		bw := v.Bandwidth
		if bw <= 0 {
			bw = 1_500_000
		}
		b.WriteString(fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d", bw))
		if v.Width > 0 && v.Height > 0 {
			b.WriteString(fmt.Sprintf(",RESOLUTION=%dx%d", v.Width, v.Height))
		}
		if c := strings.TrimSpace(v.Codecs); c != "" {
			b.WriteString(fmt.Sprintf(",CODECS=\"%s\"", sanitizeHLSAttr(c)))
		}
		if len(subtitles) > 0 {
			b.WriteString(",SUBTITLES=\"subs\"")
		}
		b.WriteByte('\n')
		b.WriteString(uri)
		b.WriteByte('\n')
	}
	return b.String()
}

func writeSubtitleMediaTracks(b *strings.Builder, subtitles []SubtitleTrackInfo) {
	for _, sub := range subtitles {
		name := strings.TrimSpace(sub.Title)
		if name == "" {
			name = strings.TrimSpace(sub.Language)
		}
		if name == "" {
			name = fmt.Sprintf("Track %d", sub.Index)
		}
		lang := strings.TrimSpace(sub.Language)
		if lang == "" {
			lang = "und"
		}
		defVal := "NO"
		if sub.IsDefault {
			defVal = "YES"
		}
		forcedVal := "NO"
		if sub.IsForced {
			forcedVal = "YES"
		}
		b.WriteString(fmt.Sprintf(
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"%s\",LANGUAGE=\"%s\",DEFAULT=%s,AUTOSELECT=YES,FORCED=%s,URI=\"%s\"\n",
			sanitizeHLSAttr(name),
			sanitizeHLSAttr(lang),
			defVal,
			forcedVal,
			sanitizeHLSAttr(sub.URI),
		))
	}
}

// BuildSubtitlePlaylist generates a valid VOD WebVTT HLS subtitle playlist.
func BuildSubtitlePlaylist(durationSec float64, vttURI string) string {
	if durationSec <= 0 {
		durationSec = float64(DefaultSegmentDuration)
	}
	targetDur := int(math.Ceil(durationSec))
	if targetDur < 1 {
		targetDur = 1
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:3\n")
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", targetDur))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString(fmt.Sprintf("#EXTINF:%.6f,\n", durationSec))
	b.WriteString(vttURI)
	b.WriteByte('\n')
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

func sanitizeHLSAttr(s string) string {
	s = strings.ReplaceAll(s, `"`, `'`)
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}

// BuildMediaPlaylist generates a complete virtual VOD M3U8 playlist (#EXT-X-ENDLIST)
// so clients can seek immediately to any timestamp without waiting for full transcoding.
// When p.IsLive is true, it delegates to BuildLiveMediaPlaylist (EVENT playlist without VOD or ENDLIST).
func BuildMediaPlaylist(p PlaylistParams) string {
	if p.IsLive {
		return BuildLiveMediaPlaylist(p)
	}
	return buildMediaPlaylist(p, false)
}

// BuildLiveMediaPlaylist generates an HLS EVENT media playlist without #EXT-X-PLAYLIST-TYPE:VOD
// or #EXT-X-ENDLIST so live transcode sessions are not truncated by players.
func BuildLiveMediaPlaylist(p PlaylistParams) string {
	return buildMediaPlaylist(p, true)
}

func buildMediaPlaylist(p PlaylistParams, isLive bool) string {
	segDur := p.SegmentDuration
	if segDur <= 0 {
		segDur = DefaultSegmentDuration
	}
	playlistID := p.PlaylistID
	if playlistID == "" {
		playlistID = "main"
	}
	ext := normalizeSegmentExt(p.SegmentContainer)

	durSec := p.DurationSec
	if durSec <= 0 && p.DurationTicks > 0 {
		durSec = float64(p.DurationTicks) / float64(TicksPerSecond)
	}
	// Live streams must never pre-declare fake future segments from a placeholder duration.
	// Fallback for live or unknown duration (e.g., unprobed media): 1 initial segment.
	if isLive || durSec <= 0 {
		durSec = float64(segDur)
	}

	durs := SegmentDurations(durSec, segDur)
	queryStr := encodeQuery(p.Query)

	isFMP4 := ext == "mp4" || ext == "m4s"

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	if isFMP4 {
		b.WriteString("#EXT-X-VERSION:7\n")
	} else {
		b.WriteString("#EXT-X-VERSION:3\n")
	}
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", segDur))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	if isLive {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
	} else {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	}
	if isFMP4 {
		initURL := fmt.Sprintf("hls1/%s/init.mp4", playlistID)
		if queryStr != "" {
			initURL += "?" + queryStr
		}
		b.WriteString(fmt.Sprintf("#EXT-X-MAP:URI=\"%s\"\n", initURL))
	}

	for idx, d := range durs {
		b.WriteString(fmt.Sprintf("#EXTINF:%.6f,\n", d))
		segURL := fmt.Sprintf("hls1/%s/%d.%s", playlistID, idx, ext)
		if queryStr != "" {
			segURL += "?" + queryStr
		}
		b.WriteString(segURL)
		b.WriteByte('\n')
	}

	if !isLive {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}

// RewriteLiveMediaPlaylist rewrites an FFmpeg-generated live HLS media playlist so that
// segment filenames and fMP4 init URIs are prefixed with segmentBaseURL (plus optional query),
// #EXT-X-ENDLIST is stripped, and VOD playlist types are normalized to EVENT.
func RewriteLiveMediaPlaylist(rawPlaylist, segmentBaseURL string, query url.Values) string {
	queryStr := encodeQuery(query)
	lines := strings.Split(strings.ReplaceAll(rawPlaylist, "\r\n", "\n"), "\n")
	var b strings.Builder
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.EqualFold(line, "#EXT-X-ENDLIST") {
			continue
		}
		if strings.EqualFold(line, "#EXT-X-PLAYLIST-TYPE:VOD") {
			b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			b.WriteString(rewriteEXTXMapURI(line, segmentBaseURL, queryStr))
			b.WriteByte('\n')
			continue
		}
		if strings.HasPrefix(line, "#") {
			b.WriteString(line)
			b.WriteByte('\n')
			continue
		}
		segFile := line
		if qIdx := strings.IndexByte(segFile, '?'); qIdx >= 0 {
			segFile = segFile[:qIdx]
		}
		if slashIdx := strings.LastIndexAny(segFile, `/\`); slashIdx >= 0 {
			segFile = segFile[slashIdx+1:]
		}
		if segFile == "" || segFile == "." || segFile == ".." {
			continue
		}
		target := segmentBaseURL + segFile
		if queryStr != "" {
			target += "?" + queryStr
		}
		b.WriteString(target)
		b.WriteByte('\n')
	}
	return b.String()
}

func rewriteEXTXMapURI(line, segmentBaseURL, queryStr string) string {
	const prefix = `URI="`
	idx := strings.Index(line, prefix)
	if idx < 0 {
		return line
	}
	rest := line[idx+len(prefix):]
	endIdx := strings.IndexByte(rest, '"')
	if endIdx < 0 {
		return line
	}
	uri := rest[:endIdx]
	if qIdx := strings.IndexByte(uri, '?'); qIdx >= 0 {
		uri = uri[:qIdx]
	}
	if slashIdx := strings.LastIndexAny(uri, `/\`); slashIdx >= 0 {
		uri = uri[slashIdx+1:]
	}
	if strings.HasPrefix(uri, "init_gen_") && strings.HasSuffix(uri, ".mp4") {
		uri = "init.mp4"
	}
	target := segmentBaseURL + uri
	if queryStr != "" {
		target += "?" + queryStr
	}
	return line[:idx+len(prefix)] + sanitizeHLSAttr(target) + rest[endIdx:]
}

func hlsCodecsAttr(videoCodec, audioCodec string) string {
	a := "mp4a.40.2"
	switch strings.ToLower(strings.TrimSpace(audioCodec)) {
	case "ac3":
		a = "ac-3"
	case "eac3":
		a = "ec-3"
	case "mp3":
		a = "mp4a.40.34"
	case "opus":
		a = "opus"
	case "flac":
		a = "fLaC"
	}
	vc := strings.ToLower(strings.TrimSpace(videoCodec))
	if vc == "none" {
		return a
	}
	v := "avc1.640028"
	switch {
	case vc == "hevc" || vc == "h265" || strings.HasPrefix(vc, "hvc1") || strings.HasPrefix(vc, "hev1"):
		v = "hvc1.1.6.L120.90"
	case vc == "av1" || vc == "av01":
		v = "av01.0.08M.08"
	}
	return v + "," + a
}

func normalizeSegmentExt(container string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(container), ".")) {
	case "mp4", "fmp4":
		return "mp4"
	case "m4s":
		return "m4s"
	default:
		return "ts"
	}
}

func encodeQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	return q.Encode()
}

// ParseSegmentID parses a segment filename like "12.ts", "seg_12.ts", or "0.m4s" into index and ext.
func ParseSegmentID(raw string) (int, string, error) {
	raw = strings.TrimSpace(raw)
	dot := strings.LastIndexByte(raw, '.')
	if dot <= 0 || dot == len(raw)-1 {
		return 0, "", fmt.Errorf("invalid segment filename: %q", raw)
	}
	name := raw[:dot]
	ext := strings.ToLower(raw[dot+1:])
	name = strings.TrimPrefix(name, "seg_")
	idx, err := strconv.Atoi(name)
	if err != nil || idx < 0 {
		return 0, "", fmt.Errorf("invalid segment index in %q", raw)
	}
	return idx, ext, nil
}
