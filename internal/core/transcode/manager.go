package transcode

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

// ErrSessionClosed is returned when operations are attempted on a destroyed transcode session.
var ErrSessionClosed = errors.New("transcode session closed")

const (
	defaultIdleTimeout             = 60 * time.Second
	defaultCleanupTick             = 15 * time.Second
	defaultSeekThreshold           = 3
	defaultPollInterval            = 50 * time.Millisecond
	defaultSegmentWaitTimeout      = 90 * time.Second
	defaultLivePlaylistWaitTimeout = 2 * time.Second
	defaultMaxSessions             = 16
	defaultMaxSessionsPerUser      = 4
	maxStderrBytes                 = 64 * 1024
	maxRemoteSubtitleBytes         = int64(16 << 20) // 16 MiB
	remoteSubtitleDownloadTimeout  = 15 * time.Second
	defaultHTTPUserAgent           = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	softwareTonemapFilter          = "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p"
	qsvSoftwareTonemapFilter       = "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=nv12"
)

type safeRingBuffer struct {
	mu      sync.Mutex
	data    []byte
	max     int
	onWrite func([]byte)
}

func newSafeRingBuffer(maxBytes int) *safeRingBuffer {
	return &safeRingBuffer{max: maxBytes}
}

func (b *safeRingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	cb := b.onWrite
	if b.max > 0 {
		if len(p) >= b.max {
			b.data = append(b.data[:0], p[len(p)-b.max:]...)
		} else {
			total := len(b.data) + len(p)
			if total > b.max {
				drop := total - b.max
				copy(b.data, b.data[drop:])
				b.data = b.data[:len(b.data)-drop]
			}
			b.data = append(b.data, p...)
		}
	}
	b.mu.Unlock()
	if cb != nil && len(p) > 0 {
		cb(p)
	}
	return len(p), nil
}

func (b *safeRingBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

// parseFFmpegFPS extracts the last "fps=<num>" value from an FFmpeg stderr chunk.
func parseFFmpegFPS(chunk []byte) (float64, bool) {
	s := string(chunk)
	idx := strings.LastIndex(s, "fps=")
	if idx < 0 {
		return 0, false
	}
	rest := s[idx+4:]
	i := 0
	for i < len(rest) && rest[i] == ' ' {
		i++
	}
	start := i
	seenDot := false
	for i < len(rest) {
		ch := rest[i]
		if ch >= '0' && ch <= '9' {
			i++
			continue
		}
		if ch == '.' && !seenDot {
			seenDot = true
			i++
			continue
		}
		break
	}
	if i == start {
		return 0, false
	}
	v, err := strconv.ParseFloat(rest[start:i], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

const (
	MaxVideoBitrate    = 200_000_000 // 200 Mbps cap prevents vBitrate*2 32-bit int overflow
	MaxAudioBitrate    = 1_536_000   // 1.536 Mbps cap
	MaxAudioChannels   = 8
	MaxSegmentDuration = 60
	MaxVideoDimension  = 16384
)

// SessionParams holds all parameters required to run a dynamic HLS FFmpeg transcode session.
type SessionParams struct {
	PlaySessionID         string
	DeviceID              string
	UserID                string
	ItemID                string
	MediaSourceID         string
	InputPath             string
	VideoCodec            string // "copy" for DirectStream, "h264"/"hevc" for Transcode
	AudioCodec            string // whitelist: aac, mp3, opus, ac3, eac3, flac, copy
	VideoBitrate          int    // bits/sec (e.g. 4000000)
	AudioBitrate          int    // bits/sec (e.g. 192000)
	AudioChannels         int    // default 2
	SourceAudioChannels   int    // optional source audio channel count (triggers surround pan downmix when > 2 -> 2)
	MaxWidth              int
	MaxHeight             int
	StartTimeTicks        int64 // optional initial seek offset in 100ns ticks
	AudioStreamIndex      *int
	SubtitleStreamIndex   *int
	SubtitleRelativeIndex int    // 0-based index among embedded subtitle streams (for FFmpeg subtitles filter :si=)
	SubtitleMethod        string // "Encode" for burn-in
	SubtitleCodec         string // e.g. "ass", "srt", "pgssub", "dvd_subtitle"
	SubtitlePath          string // external subtitle path when IsExternal
	IsHDR                 bool   // true when source video is HDR (enables tonemap filter when transcoding)
	SourceVideoCodec      string // optional source video codec (e.g. "hevc", "h264", "av1")
	VideoRangeType        string // optional Emby/Jellyfin range type: DOVI, DOVIWithHDR10, HDR10Plus, HDR10, HLG, SDR
	StripDolbyVision      bool   // when true with VideoCodec=="copy" and HEVC dual-layer DV, injects -bsf:v <caps.DoviStripBSF> for DirectStream HDR10 fallback
	SegmentDuration       int    // seconds, default 6
	SegmentContainer      string // "ts" (default), "mp4", "m4s"
	DurationSec           float64
	InputHeaders          map[string]string // optional upstream HTTP headers (Cookie/Referer/User-Agent/Authorization)
	SoftwareCRF           int               // optional x264/x265 CRF override (1..51)
	SoftwarePreset        string            // optional x264/x265 preset override
	DisableToneMapping    bool              // disables HDR tonemapping when true
	ToneMappingMode       string            // optional tonemap mode override (auto/software/hardware/...)
	ToneMappingAlgorithm  string            // optional tonemap algorithm override
	ToneMappingPeak       float64           // optional tonemap peak npl override
	ToneMappingDesat      float64           // optional tonemap desaturation override
	ToneMappingParam      float64           // optional tonemap algorithm parameter override
	FMP4InitFilename      string            // optional custom fMP4 init filename inside outDir
	AudioOnly             bool              // true for audio-only HLS (-vn)
	DisallowPrivateLAN    bool              // when true, remote HTTP(S) inputs/subtitles disallow private/LAN IPs
	AllowLoopback         bool              // when true, allowlisted loopback remote HTTP(S) inputs are permitted
	SubtitleAllowLoopback bool              // when true, allowlisted loopback remote HTTP(S) subtitles are permitted
	DisableHWAccel        bool              // when true, force software encoding even if HW accel is available
	IsLive                bool              // true for unbounded live streams (e.g. Live TV)
}

var allowedVideoCodecs = map[string]bool{
	"copy": true,
	"h264": true,
	"hevc": true,
	"h265": true,
	"av1":  true,
	"av01": true,
	"none": true,
}

func (p *SessionParams) normalize() {
	if p.SegmentDuration <= 0 {
		p.SegmentDuration = DefaultSegmentDuration
	} else if p.SegmentDuration > MaxSegmentDuration {
		p.SegmentDuration = MaxSegmentDuration
	}
	p.SegmentContainer = normalizeSegmentExt(p.SegmentContainer)
	vc := strings.ToLower(strings.TrimSpace(p.VideoCodec))
	if vc == "av01" {
		vc = "av1"
	}
	if !allowedVideoCodecs[vc] {
		vc = "h264"
	}
	p.VideoCodec = vc
	if p.VideoCodec == "av1" && (p.SegmentContainer == "" || p.SegmentContainer == "ts") {
		p.SegmentContainer = "m4s"
	}
	switch strings.ToLower(strings.TrimSpace(p.AudioCodec)) {
	case "aac", "mp3", "opus", "ac3", "eac3", "flac", "copy":
		p.AudioCodec = strings.ToLower(strings.TrimSpace(p.AudioCodec))
	default:
		p.AudioCodec = "aac"
	}
	if p.VideoBitrate > MaxVideoBitrate {
		p.VideoBitrate = MaxVideoBitrate
	}
	if p.AudioBitrate <= 0 {
		p.AudioBitrate = 192_000
	} else if p.AudioBitrate > MaxAudioBitrate {
		p.AudioBitrate = MaxAudioBitrate
	}
	if p.AudioChannels <= 0 {
		p.AudioChannels = 2
	} else if p.AudioChannels > MaxAudioChannels {
		p.AudioChannels = MaxAudioChannels
	}
	if p.SourceAudioChannels < 0 {
		p.SourceAudioChannels = 0
	}
	if p.MaxWidth < 0 {
		p.MaxWidth = 0
	} else if p.MaxWidth > MaxVideoDimension {
		p.MaxWidth = MaxVideoDimension
	}
	if p.MaxHeight < 0 {
		p.MaxHeight = 0
	} else if p.MaxHeight > MaxVideoDimension {
		p.MaxHeight = MaxVideoDimension
	}
	if p.StartTimeTicks < 0 {
		p.StartTimeTicks = 0
	}
}

func formatFFmpegSeekSeconds(sec float64) string {
	rounded := math.Round(sec*1000) / 1000
	if rounded == math.Trunc(rounded) {
		return strconv.FormatInt(int64(rounded), 10)
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

// SessionSnapshot is a read-only view of an active transcoding session.
type SessionSnapshot struct {
	Key           string    `json:"Key"`
	PlaySessionID string    `json:"PlaySessionId"`
	DeviceID      string    `json:"DeviceId"`
	ItemID        string    `json:"ItemId"`
	StartSegment  int       `json:"StartSegment"`
	Running       bool      `json:"Running"`
	LastAccess    time.Time `json:"LastAccess"`
	WorkDir       string    `json:"WorkDir"`
}

func hwAccelForEncoder(encoder string) string {
	switch {
	case strings.HasSuffix(encoder, "_vaapi"):
		return "vaapi"
	case strings.HasSuffix(encoder, "_qsv"):
		return "qsv"
	case strings.HasSuffix(encoder, "_nvenc"):
		return "cuda"
	case strings.HasSuffix(encoder, "_videotoolbox"):
		return "videotoolbox"
	case strings.HasSuffix(encoder, "_rkmpp"):
		return "rkmpp"
	default:
		return ""
	}
}

func isHDRSource(params SessionParams) bool {
	if params.IsHDR {
		return true
	}
	vrt := strings.ToUpper(strings.TrimSpace(params.VideoRangeType))
	return strings.HasPrefix(vrt, "DOVI") || vrt == "HDR10" || vrt == "HDR10PLUS" || vrt == "HLG"
}

func isHEVCSourceCodec(codec string) bool {
	srcCodec := strings.ToLower(strings.TrimSpace(codec))
	return strings.Contains(srcCodec, "hevc") ||
		strings.Contains(srcCodec, "h265") ||
		strings.HasPrefix(srcCodec, "hvc1") ||
		strings.HasPrefix(srcCodec, "hev1")
}

func shouldStripDolbyVision(params SessionParams) bool {
	if !params.StripDolbyVision {
		return false
	}
	if !isHEVCSourceCodec(params.SourceVideoCodec) {
		return false
	}
	vrt := strings.ToUpper(strings.TrimSpace(params.VideoRangeType))
	switch vrt {
	case "DOVIWITHHDR10", "DOVIWITHHDR10PLUS", "DOVIWITHHLG", "DOVIWITHSDR":
		return true
	default:
		return false
	}
}

func normalizeVAAPITonemapAlgorithm(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hable", "mobius", "reinhard", "clip", "bt2390":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func buildScaleFilter(maxW, maxH int, hwScale string) string {
	if hwScale != "" {
		switch {
		case maxW > 0 && maxH > 0:
			if hwScale == "scale_vaapi" {
				return fmt.Sprintf("scale_vaapi=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2", maxW, maxH)
			}
			return fmt.Sprintf("%s=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease", hwScale, maxW, maxH)
		case maxW > 0:
			return fmt.Sprintf("%s=w='min(%d,iw)':h=-2", hwScale, maxW)
		case maxH > 0:
			return fmt.Sprintf("%s=w=-2:h='min(%d,ih)'", hwScale, maxH)
		}
		return ""
	}
	switch {
	case maxW > 0 && maxH > 0:
		return fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2", maxW, maxH)
	case maxW > 0:
		return fmt.Sprintf("scale='min(%d,iw)':-2", maxW)
	case maxH > 0:
		return fmt.Sprintf("scale=-2:'min(%d,ih)'", maxH)
	}
	return ""
}

// BuildFFmpegArgs constructs the FFmpeg command-line arguments for a dynamic HLS session.
// It supports both DirectStream (-c:v copy) and full Transcode (hardware or software encoder),
// with -ss seeking, -start_number, and atomic temp_file segment writing.
func BuildFFmpegArgs(params SessionParams, startSeg int, outDir string, caps *HWCapabilities) []string {
	params.normalize()
	if startSeg < 0 {
		startSeg = 0
	}
	segDur := params.SegmentDuration
	startOffsetSec := float64(startSeg * segDur)
	if params.StartTimeTicks > 0 {
		startOffsetSec += float64(params.StartTimeTicks) / float64(TicksPerSecond)
	}
	if params.IsLive {
		startSeg = 0
		startOffsetSec = 0
	}
	hasStartSeek := !params.IsLive && startOffsetSec > 0
	startSeekArg := formatFFmpegSeekSeconds(startOffsetSec)
	ext := params.SegmentContainer

	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-stats",
		"-y",
	}

	inputPath := strings.TrimSpace(params.InputPath)
	isRemoteHTTP := isHTTPInput(inputPath)
	if !isRemoteHTTP && inputPath != "" {
		if abs, err := filepath.Abs(inputPath); err == nil {
			inputPath = abs
		}
	}

	subPath := strings.TrimSpace(params.SubtitlePath)
	if subPath != "" && !isHTTPInput(subPath) {
		if abs, err := filepath.Abs(subPath); err == nil {
			subPath = abs
		}
	}

	burnIn := strings.EqualFold(strings.TrimSpace(params.SubtitleMethod), "Encode") &&
		(subPath != "" || (params.SubtitleStreamIndex != nil && *params.SubtitleStreamIndex >= 0))
	if burnIn && (hasControlChars(subPath) || (subPath == "" && hasControlChars(inputPath))) {
		burnIn = false
	}
	isBitmapSub := burnIn && isBitmapSubtitleCodec(params.SubtitleCodec) &&
		subPath == "" &&
		params.SubtitleStreamIndex != nil && *params.SubtitleStreamIndex >= 0
	// Never pass raw http(s):// URLs into FFmpeg's subtitles= filter (bypasses -max_redirects 0).
	if burnIn && !isBitmapSub && (isHTTPInput(subPath) || (subPath == "" && isHTTPInput(inputPath))) {
		burnIn = false
	}
	isAudioOnly := params.AudioOnly || strings.EqualFold(strings.TrimSpace(params.VideoCodec), "none")
	if isAudioOnly {
		burnIn = false
		isBitmapSub = false
	}
	textBurnInSeek := burnIn && !isBitmapSub && hasStartSeek

	isVideoCopy := !isAudioOnly && strings.EqualFold(params.VideoCodec, "copy") && !burnIn
	var encoder string
	var hwAccel string
	if !isAudioOnly && !isVideoCopy {
		effectiveCaps := caps
		if params.DisableHWAccel {
			effectiveCaps = SoftwareOnlyCapabilities()
		}
		caps = effectiveCaps
		vCodec := params.VideoCodec
		if strings.EqualFold(vCodec, "copy") {
			vCodec = "h264"
		}
		encoder = caps.SelectVideoEncoder(vCodec)
		hwAccel = hwAccelForEncoder(encoder)
	}

	// Determine HDR tone-mapping and scaling strategy before emitting input -hwaccel flags.
	needsTonemap := !isAudioOnly && !isVideoCopy && isHDRSource(params) && !params.DisableToneMapping
	needsScale := !isAudioOnly && !isVideoCopy && (params.MaxWidth > 0 || params.MaxHeight > 0)
	var tonemapFilter string
	var hwTonemap bool
	if needsTonemap {
		tmAlgo := normalizeTonemapAlgorithm(params.ToneMappingAlgorithm)
		forceSoftwareTM := strings.EqualFold(strings.TrimSpace(params.ToneMappingMode), "software")
		isDVProfile5 := strings.EqualFold(strings.TrimSpace(params.VideoRangeType), "DOVI")
		switch {
		case isDVProfile5 && caps.HasFilter("libplacebo"):
			tonemapFilter = fmt.Sprintf("libplacebo=tonemapping=%s:peak_detect=true:colorspace=bt709:color_primaries=bt709:color_trc=bt709:format=yuv420p", tmAlgo)
			hwTonemap = false
		case !forceSoftwareTM && !burnIn && hwAccel == "vaapi" && caps.HasFilter("tonemap_vaapi"):
			vaTM := "tonemap_vaapi=format=nv12:matrix=bt709:primaries=bt709:transfer=bt709"
			if vaAlg := normalizeVAAPITonemapAlgorithm(params.ToneMappingAlgorithm); vaAlg != "" {
				vaTM += ":tonemap=" + vaAlg
			}
			tonemapFilter = vaTM
			hwTonemap = true
		case !forceSoftwareTM && !burnIn && hwAccel == "qsv" && caps.HasFilter("vpp_qsv"):
			tonemapFilter = "vpp_qsv=tonemap=1:format=nv12"
			hwTonemap = true
		case !forceSoftwareTM && !burnIn && hwAccel == "cuda" && caps.HasFilter("tonemap_cuda"):
			tonemapFilter = fmt.Sprintf("tonemap_cuda=format=nv12:tonemap=%s", tmAlgo)
			hwTonemap = true
		default:
			pixFmt := "yuv420p"
			if hwAccel == "qsv" || hwAccel == "rkmpp" {
				pixFmt = "nv12"
			}
			tonemapFilter = buildSoftwareTonemapFilterWithParams(params.ToneMappingAlgorithm, params.ToneMappingPeak, params.ToneMappingDesat, params.ToneMappingParam, pixFmt)
			hwTonemap = false
		}
	}

	var hwScaleFilter string
	if needsScale && !burnIn && (!needsTonemap || hwTonemap) {
		switch {
		case hwAccel == "vaapi" && caps.HasFilter("scale_vaapi"):
			hwScaleFilter = "scale_vaapi"
		case hwAccel == "qsv" && caps.HasFilter("scale_qsv"):
			hwScaleFilter = "scale_qsv"
		case hwAccel == "cuda" && caps.HasFilter("scale_cuda"):
			hwScaleFilter = "scale_cuda"
		case hwAccel == "rkmpp" && caps.HasFilter("scale_rkrga"):
			hwScaleFilter = "scale_rkrga"
		}
	}

	needsCPUFilter := burnIn || (needsTonemap && !hwTonemap) || (needsScale && hwScaleFilter == "")
	if needsTonemap && hwTonemap && needsCPUFilter && (hwAccel == "cuda" || hwAccel == "qsv") {
		pixFmt := "yuv420p"
		if hwAccel == "qsv" {
			pixFmt = "nv12"
		}
		tonemapFilter = buildSoftwareTonemapFilterWithParams(params.ToneMappingAlgorithm, params.ToneMappingPeak, params.ToneMappingDesat, params.ToneMappingParam, pixFmt)
		hwTonemap = false
	}
	hwSurfacePipeline := !isAudioOnly && !isVideoCopy && hwAccel != "" && hwAccel != "videotoolbox" && !needsCPUFilter

	// Emit hardware decoding input flags before -i.
	if !isAudioOnly && !isVideoCopy && hwAccel != "" {
		switch hwAccel {
		case "vaapi":
			vaapiDev := "/dev/dri/renderD128"
			if caps != nil && caps.VAAPIDevice != "" {
				vaapiDev = caps.VAAPIDevice
			}
			args = append(args, "-vaapi_device", vaapiDev)
			if !burnIn {
				args = append(args, "-hwaccel", "vaapi", "-hwaccel_device", vaapiDev)
				if hwSurfacePipeline {
					args = append(args, "-hwaccel_output_format", "vaapi")
				}
			}
		case "qsv":
			if !burnIn {
				args = append(args, "-hwaccel", "qsv")
				if hwSurfacePipeline {
					args = append(args, "-hwaccel_output_format", "qsv")
				}
			}
		case "cuda":
			if !burnIn {
				args = append(args, "-hwaccel", "cuda")
				if hwSurfacePipeline {
					args = append(args, "-hwaccel_output_format", "cuda")
				}
			}
		case "videotoolbox":
			if !burnIn {
				args = append(args, "-hwaccel", "videotoolbox")
			}
		case "rkmpp":
			if !burnIn {
				args = append(args, "-hwaccel", "rkmpp")
				if hwSurfacePipeline {
					args = append(args, "-hwaccel_output_format", "drm_prime")
				}
			}
		}
	}

	// Restrict FFmpeg input protocols explicitly before -ss/-i.
	if !isRemoteHTTP {
		args = append(args, "-protocol_whitelist", localProtocolWhitelist)
	}

	// Fast input seek when starting from a non-zero segment or StartTimeTicks offset.
	// For text subtitle burn-in with seek, preserve input timestamps (-copyts) so libass aligns cues,
	// then trim accurately with output-side -ss.
	if hasStartSeek {
		args = append(args, "-ss", startSeekArg)
		if textBurnInSeek {
			args = append(args, "-copyts")
		}
	}

	// Resilient HTTP(S) input flags for remote STRM / Alist / cloud drive URLs.
	// Disable FFmpeg HTTP redirect following so redirects cannot pivot to cloud metadata or disallowed schemes.
	if isRemoteHTTP {
		args = append(args,
			"-protocol_whitelist", "http,https,tcp,tls,crypto",
			"-max_redirects", "0",
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "5",
			"-rw_timeout", "15000000",
			"-user_agent", defaultHTTPUserAgent,
		)
	}

	args = append(args, "-i", inputPath)

	if textBurnInSeek {
		args = append(args, "-ss", startSeekArg)
	}

	// Build video filter parts for tonemapping, subtitle burn-in, scaling, and hardware upload.
	var vfParts []string
	var bitmapPreFilters []string
	var bitmapPostFilters []string
	if !isAudioOnly && !isVideoCopy {
		if isBitmapSub {
			if needsTonemap && tonemapFilter != "" {
				bitmapPreFilters = append(bitmapPreFilters, tonemapFilter)
			}
			if needsScale {
				if sf := buildScaleFilter(params.MaxWidth, params.MaxHeight, ""); sf != "" {
					bitmapPreFilters = append(bitmapPreFilters, sf)
				}
			}
			if hwAccel == "vaapi" {
				bitmapPostFilters = append(bitmapPostFilters, "format=nv12,hwupload")
			}
		} else {
			if needsTonemap && !hwTonemap && tonemapFilter != "" {
				vfParts = append(vfParts, tonemapFilter)
			}
			if burnIn {
				if subPath != "" {
					if escaped, err := escapeFFmpegFilterPath(subPath); err == nil {
						vfParts = append(vfParts, fmt.Sprintf("subtitles='%s'", escaped))
					}
				} else if params.SubtitleStreamIndex != nil && *params.SubtitleStreamIndex >= 0 {
					si := params.SubtitleRelativeIndex
					if si < 0 {
						si = 0
					}
					if escaped, err := escapeFFmpegFilterPath(inputPath); err == nil {
						vfParts = append(vfParts, fmt.Sprintf("subtitles='%s':si=%d", escaped, si))
					}
				}
			}
			if hwSurfacePipeline {
				if needsTonemap && hwTonemap && tonemapFilter != "" {
					vfParts = append(vfParts, tonemapFilter)
				}
				if needsScale {
					if sf := buildScaleFilter(params.MaxWidth, params.MaxHeight, hwScaleFilter); sf != "" {
						vfParts = append(vfParts, sf)
					}
				}
			} else {
				if needsScale {
					if sf := buildScaleFilter(params.MaxWidth, params.MaxHeight, ""); sf != "" {
						vfParts = append(vfParts, sf)
					}
				}
				if hwAccel == "vaapi" {
					if needsTonemap && hwTonemap && tonemapFilter != "" {
						vfParts = append(vfParts, "format=p010,hwupload", tonemapFilter)
					} else {
						vfParts = append(vfParts, "format=nv12,hwupload")
					}
				}
			}
		}
	}

	// Stream mapping: video (or bitmap subtitle overlay) + selected (or first) audio stream; disable muxed subtitle tracks.
	if isAudioOnly {
		if params.AudioStreamIndex != nil && *params.AudioStreamIndex >= 0 {
			args = append(args, "-map", fmt.Sprintf("0:%d", *params.AudioStreamIndex))
		} else {
			args = append(args, "-map", "0:a:0")
		}
		args = append(args, "-vn", "-sn")
	} else {
		if isBitmapSub {
			var filterGraph string
			if len(bitmapPreFilters) > 0 {
				filterGraph = fmt.Sprintf("[0:v:0]%s[vbase];[0:%d][vbase]scale2ref[sub][vbase];[vbase][sub]overlay=eof_action=pass",
					strings.Join(bitmapPreFilters, ","), *params.SubtitleStreamIndex)
			} else {
				filterGraph = fmt.Sprintf("[0:%d][0:v:0]scale2ref[sub][vbase];[vbase][sub]overlay=eof_action=pass",
					*params.SubtitleStreamIndex)
			}
			if len(bitmapPostFilters) > 0 {
				filterGraph += "," + strings.Join(bitmapPostFilters, ",")
			}
			filterGraph += "[v]"
			args = append(args, "-filter_complex", filterGraph, "-map", "[v]")
		} else {
			args = append(args, "-map", "0:v:0")
		}
		if params.AudioStreamIndex != nil && *params.AudioStreamIndex >= 0 {
			args = append(args, "-map", fmt.Sprintf("0:%d?", *params.AudioStreamIndex))
		} else {
			args = append(args, "-map", "0:a:0?")
		}
		args = append(args, "-sn")

		// Video encoding: DirectStream (-c:v copy) vs Transcode
		if isVideoCopy {
			args = append(args, "-c:v", "copy")
			if (ext == "mp4" || ext == "m4s") && isHEVCSourceCodec(params.SourceVideoCodec) {
				args = append(args, "-tag:v", "hvc1")
			}
			if shouldStripDolbyVision(params) && caps != nil && strings.TrimSpace(caps.DoviStripBSF) != "" {
				args = append(args, "-bsf:v", strings.TrimSpace(caps.DoviStripBSF))
			}
		} else {
			args = append(args, "-c:v", encoder)

			if !isBitmapSub && len(vfParts) > 0 {
				args = append(args, "-vf", strings.Join(vfParts, ","))
			}

			useCRF := false
			// Pixel format & encoder presets
			switch {
			case strings.HasPrefix(encoder, "libx"):
				preset := normalizeX264Preset(params.SoftwarePreset)
				args = append(args, "-preset", preset, "-pix_fmt", "yuv420p")
				if params.SoftwareCRF > 0 && params.SoftwareCRF <= 51 {
					args = append(args, "-crf", strconv.Itoa(params.SoftwareCRF))
					useCRF = true
				}
			case encoder == "libsvtav1":
				// Omit -crf because -b:v is always set below; SVT-AV1 treats CRF + VBR as conflicting flags.
				args = append(args, "-preset", "8", "-pix_fmt", "yuv420p")
			case strings.HasSuffix(encoder, "_videotoolbox"):
				args = append(args, "-pix_fmt", "yuv420p")
			case strings.HasSuffix(encoder, "_nvenc"):
				args = append(args, "-preset", "p4")
				if !hwSurfacePipeline {
					args = append(args, "-pix_fmt", "yuv420p")
				}
			case strings.HasSuffix(encoder, "_qsv"), strings.HasSuffix(encoder, "_rkmpp"):
				if strings.HasSuffix(encoder, "_qsv") && strings.HasPrefix(encoder, "av1_") {
					args = append(args, "-preset", "medium")
				}
				if !hwSurfacePipeline {
					args = append(args, "-pix_fmt", "nv12")
				}
			case strings.HasSuffix(encoder, "_amf"):
				args = append(args, "-quality", "balanced", "-pix_fmt", "yuv420p")
			}

			vBitrate := params.VideoBitrate
			if vBitrate <= 0 {
				vBitrate = 4_000_000
			} else if vBitrate > MaxVideoBitrate {
				vBitrate = MaxVideoBitrate
			}
			keyframeExpr := fmt.Sprintf("expr:gte(t,n_forced*%d)", segDur)
			if textBurnInSeek && hasStartSeek {
				keyframeExpr = fmt.Sprintf("expr:gte(t-%s,n_forced*%d)", startSeekArg, segDur)
			}
			if !useCRF {
				args = append(args, "-b:v", strconv.Itoa(vBitrate))
			}
			args = append(args,
				"-maxrate", strconv.Itoa(vBitrate),
				"-bufsize", strconv.Itoa(vBitrate*2),
				"-force_key_frames", keyframeExpr,
			)
		}
	}

	// Audio encoding
	if strings.EqualFold(params.AudioCodec, "copy") {
		args = append(args, "-c:a", "copy")
	} else {
		aCodec := strings.ToLower(params.AudioCodec)
		switch aCodec {
		case "mp3":
			aCodec = "libmp3lame"
		case "opus":
			aCodec = "libopus"
		}
		args = append(args,
			"-c:a", aCodec,
			"-b:a", strconv.Itoa(params.AudioBitrate),
			"-ac", strconv.Itoa(params.AudioChannels),
		)
		if params.AudioChannels == 2 && params.SourceAudioChannels > 2 {
			args = append(args, "-af", "pan=stereo|FL<1.0*FL+0.707*FC+0.707*BL+0.707*SL|FR<1.0*FR+0.707*FC+0.707*BR+0.707*SR")
		}
	}

	// HLS muxer configuration
	segPattern := filepath.Join(outDir, fmt.Sprintf("seg_%%d.%s", ext))
	playlistPath := filepath.Join(outDir, "live.m3u8")

	hlsFlags := "temp_file"
	if params.IsLive {
		hlsFlags = "temp_file+independent_segments"
	}

	args = append(args,
		"-f", "hls",
		"-hls_time", strconv.Itoa(segDur),
		"-hls_list_size", "0",
		"-hls_playlist_type", "event",
		"-start_number", strconv.Itoa(startSeg),
		"-hls_flags", hlsFlags,
	)
	if ext == "mp4" || ext == "m4s" {
		initName := filepath.Base(strings.TrimSpace(params.FMP4InitFilename))
		if initName == "" || initName == "." || initName == "/" {
			initName = "init.mp4"
		}
		args = append(args, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", initName)
	}
	if hasStartSeek && ext == "ts" && !textBurnInSeek {
		args = append(args, "-output_ts_offset", startSeekArg)
	}
	args = append(args,
		"-hls_segment_filename", segPattern,
		playlistPath,
	)
	return args
}

// ManagerOption customizes Manager behavior.
type ManagerOption func(*Manager)

// WithIdleTimeout configures how long an idle transcoding session stays alive before cleanup.
func WithIdleTimeout(d time.Duration) ManagerOption {
	return func(m *Manager) {
		if d > 0 {
			m.idleTimeout = d
		}
	}
}

// WithCleanupInterval configures the background cleanup ticker interval.
func WithCleanupInterval(d time.Duration) ManagerOption {
	return func(m *Manager) {
		if d > 0 {
			m.cleanupInterval = d
		}
	}
}

// WithCapabilities injects pre-probed hardware capabilities (useful in tests).
func WithCapabilities(caps *HWCapabilities) ManagerOption {
	return func(m *Manager) {
		m.detector.SetCapabilities(caps)
	}
}

// WithMaxSessions configures the maximum number of concurrent transcoding sessions.
func WithMaxSessions(maxSessions int) ManagerOption {
	return func(m *Manager) {
		if maxSessions > 0 {
			m.maxSessions = maxSessions
		}
	}
}

// WithMaxSessionsPerUser configures the maximum number of concurrent transcoding sessions per user.
func WithMaxSessionsPerUser(maxPerUser int) ManagerOption {
	return func(m *Manager) {
		if maxPerUser > 0 {
			m.maxSessionsPerUser = maxPerUser
		}
	}
}

// WithMaxCacheBytes configures the total disk byte cap across all transcode session working directories.
func WithMaxCacheBytes(maxBytes int64) ManagerOption {
	return func(m *Manager) {
		if maxBytes > 0 {
			m.maxCacheBytes = maxBytes
		}
	}
}

// WithThrottleConfig configures lead-buffer process throttling parameters.
func WithThrottleConfig(enabled bool, bufferSec, hysteresisSec int) ManagerOption {
	return func(m *Manager) {
		m.encOpts.EnableThrottling = enabled
		if bufferSec > 0 {
			m.encOpts.ThrottleBufferSize = bufferSec
		}
		if hysteresisSec >= 0 {
			m.encOpts.ThrottleHysteresis = hysteresisSec
		}
		m.throttleOverridden = true
	}
}

// WithHTTPClient overrides the HTTP client used for remote loopback proxies and subtitle fetches (primarily for tests).
func WithHTTPClient(client *http.Client) ManagerOption {
	return func(m *Manager) {
		if client != nil {
			m.httpClient = client
		}
	}
}

type reservedSlotEntry struct {
	refs   int
	userID string
}

// Manager orchestrates active FFmpeg dynamic HLS transcoding sessions.
type Manager struct {
	cfg                     *config.Config
	detector                *HardwareDetector
	httpClient              *http.Client
	idleTimeout             time.Duration
	cleanupInterval         time.Duration
	livePlaylistWaitTimeout time.Duration
	maxSessions             int
	maxSessionsPerUser      int
	maxCacheBytes           int64
	allowTestLocalSubtitles bool

	encMu              sync.RWMutex
	store              *sqlite.Store
	encOpts            EncodingOptions
	encLoadedFromStore bool
	throttleOverridden bool

	mu                    sync.Mutex
	sessions              map[string]*transcodeSession
	reservedSlots         map[string]*reservedSlotEntry
	externalStreams       int
	externalStreamsByUser map[string]int
	closed                bool

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewManager initializes the transcoding Manager and starts its idle-session reaper.
func NewManager(cfg *config.Config, opts ...ManagerOption) *Manager {
	ffmpegPath := "ffmpeg"
	if cfg != nil {
		if fp := cfg.Snapshot().FFmpegPath; fp != "" {
			ffmpegPath = fp
		}
	}
	m := &Manager{
		cfg:                     cfg,
		detector:                NewHardwareDetector(ffmpegPath),
		idleTimeout:             defaultIdleTimeout,
		cleanupInterval:         defaultCleanupTick,
		livePlaylistWaitTimeout: defaultLivePlaylistWaitTimeout,
		maxSessions:             defaultMaxSessions,
		maxSessionsPerUser:      defaultMaxSessionsPerUser,
		maxCacheBytes:           defaultMaxTranscodeCacheSize,
		encOpts:                 DefaultEncodingOptions(),
		sessions:                make(map[string]*transcodeSession),
		reservedSlots:           make(map[string]*reservedSlotEntry),
		externalStreamsByUser:   make(map[string]int),
		stopCh:                  make(chan struct{}),
	}
	for _, opt := range opts {
		opt(m)
	}

	m.wg.Add(1)
	go m.reaperLoop()
	return m
}

// Capabilities returns the cached hardware acceleration capabilities (or software-only when
// hardware acceleration/encoding is disabled in /Encoding/FfmpegOptions).
func (m *Manager) Capabilities(ctx context.Context) *HWCapabilities {
	opts := m.EncodingOptionsSnapshot()
	if !opts.isHardwareAllowed() {
		return SoftwareOnlyCapabilities()
	}
	return m.detector.Detect(ctx).WithPreferredMode(opts.HardwareAccelerationMode)
}

// HasSession reports whether a live session with the given key already exists.
func (m *Manager) HasSession(key string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[key]
	return ok && sess != nil && !sess.isDestroyed()
}

// ActiveSessionCount returns the number of currently tracked transcode sessions.
func (m *Manager) ActiveSessionCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

func (m *Manager) activeCountsLocked(userID string) (totalCount, userCount int) {
	uid := strings.TrimSpace(userID)
	seenLogical := make(map[string]struct{}, len(m.sessions)+len(m.reservedSlots))
	for k, s := range m.sessions {
		if s == nil || s.isDestroyed() {
			continue
		}
		logicalKey := StripABRPlaySessionSuffix(k)
		if _, dup := seenLogical[logicalKey]; dup {
			continue
		}
		seenLogical[logicalKey] = struct{}{}
		totalCount++
		if uid != "" && strings.TrimSpace(s.params.UserID) == uid {
			userCount++
		}
	}
	for k, entry := range m.reservedSlots {
		if entry == nil || entry.refs <= 0 {
			continue
		}
		logicalKey := StripABRPlaySessionSuffix(k)
		if _, dup := seenLogical[logicalKey]; dup {
			continue
		}
		if sess, ok := m.sessions[k]; ok && sess != nil && !sess.isDestroyed() {
			continue
		}
		seenLogical[logicalKey] = struct{}{}
		totalCount++
		if uid != "" && entry.userID == uid {
			userCount++
		}
	}
	if m.externalStreams > 0 {
		totalCount += m.externalStreams
	}
	if uid != "" && m.externalStreamsByUser != nil {
		if uc := m.externalStreamsByUser[uid]; uc > 0 {
			userCount += uc
		}
	}
	return totalCount, userCount
}

// TotalActiveTranscodes returns the combined count of active HLS sessions, pending reserved session slots,
// and external stream transcodes (e.g. Audio / DirectStream).
func (m *Manager) TotalActiveTranscodes() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	total, _ := m.activeCountsLocked("")
	return total
}

// ActiveTranscodesForUser returns the combined count of active HLS sessions, pending reserved session slots,
// and external stream deliveries attributed to userID.
func (m *Manager) ActiveTranscodesForUser(userID string) int {
	if m == nil {
		return 0
	}
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, userCount := m.activeCountsLocked(uid)
	return userCount
}

// RegisterExternalStreamForUser registers an external active stream (e.g. direct stream or pipe transcode)
// attributed to userID and returns a release function that decrements the counters once.
func (m *Manager) RegisterExternalStreamForUser(userID string) (release func()) {
	noop := func() {}
	if m == nil {
		return noop
	}
	uid := strings.TrimSpace(userID)
	m.mu.Lock()
	m.externalStreams++
	if uid != "" {
		if m.externalStreamsByUser == nil {
			m.externalStreamsByUser = make(map[string]int)
		}
		m.externalStreamsByUser[uid]++
	}
	m.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if m.externalStreams > 0 {
				m.externalStreams--
			}
			if uid != "" && m.externalStreamsByUser != nil {
				if m.externalStreamsByUser[uid] <= 1 {
					delete(m.externalStreamsByUser, uid)
				} else {
					m.externalStreamsByUser[uid]--
				}
			}
			m.mu.Unlock()
		})
	}
}

// TryAcquireStreamSlotForUser checks both global and per-user SimultaneousStreamLimit atomically
// across HLS sessions, in-flight session reservations, and external stream deliveries.
// globalLimit is enforced against TOTAL cross-user active streams, while userLimit is enforced
// ONLY against userID's own active streams (when userID is non-empty).
// When sessionKey is non-empty, existing or already-reserved sessions (including ABR rung variants
// belonging to the same logical PlaySessionId) pass without consuming an extra slot.
// When sessionKey is empty, an external slot attributed to userID is reserved until release() is called.
func (m *Manager) TryAcquireStreamSlotForUser(sessionKey, userID string, globalLimit, userLimit int) (release func(), ok bool) {
	noop := func() {}
	if m == nil || (globalLimit <= 0 && userLimit <= 0) {
		return noop, true
	}
	uid := strings.TrimSpace(userID)
	m.mu.Lock()
	defer m.mu.Unlock()

	if sessionKey != "" {
		slotKey := StripABRPlaySessionSuffix(sessionKey)
		if sess, exists := m.sessions[sessionKey]; exists && sess != nil && !sess.isDestroyed() {
			return noop, true
		}
		for k, sess := range m.sessions {
			if sess != nil && !sess.isDestroyed() && StripABRPlaySessionSuffix(k) == slotKey {
				return noop, true
			}
		}
		if m.reservedSlots == nil {
			m.reservedSlots = make(map[string]*reservedSlotEntry)
		}
		if entry := m.reservedSlots[slotKey]; entry != nil && entry.refs > 0 {
			entry.refs++
			if entry.userID == "" && uid != "" {
				entry.userID = uid
			}
			var once sync.Once
			return func() {
				once.Do(func() {
					m.mu.Lock()
					if e := m.reservedSlots[slotKey]; e != nil {
						if e.refs <= 1 {
							delete(m.reservedSlots, slotKey)
						} else {
							e.refs--
						}
					}
					m.mu.Unlock()
				})
			}, true
		}
		totalCount, userCount := m.activeCountsLocked(uid)
		if globalLimit > 0 && totalCount >= globalLimit {
			return nil, false
		}
		if userLimit > 0 {
			if uid != "" {
				if userCount >= userLimit {
					return nil, false
				}
			} else if totalCount >= userLimit {
				return nil, false
			}
		}
		m.reservedSlots[slotKey] = &reservedSlotEntry{refs: 1, userID: uid}
		var once sync.Once
		return func() {
			once.Do(func() {
				m.mu.Lock()
				if e := m.reservedSlots[slotKey]; e != nil {
					if e.refs <= 1 {
						delete(m.reservedSlots, slotKey)
					} else {
						e.refs--
					}
				}
				m.mu.Unlock()
			})
		}, true
	}

	totalCount, userCount := m.activeCountsLocked(uid)
	if globalLimit > 0 && totalCount >= globalLimit {
		return nil, false
	}
	if userLimit > 0 {
		if uid != "" {
			if userCount >= userLimit {
				return nil, false
			}
		} else if totalCount >= userLimit {
			return nil, false
		}
	}
	m.externalStreams++
	if uid != "" {
		if m.externalStreamsByUser == nil {
			m.externalStreamsByUser = make(map[string]int)
		}
		m.externalStreamsByUser[uid]++
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if m.externalStreams > 0 {
				m.externalStreams--
			}
			if uid != "" && m.externalStreamsByUser != nil {
				if m.externalStreamsByUser[uid] <= 1 {
					delete(m.externalStreamsByUser, uid)
				} else {
					m.externalStreamsByUser[uid]--
				}
			}
			m.mu.Unlock()
		})
	}, true
}

// TryAcquireStreamSlot checks SimultaneousStreamLimit atomically across HLS sessions, in-flight session
// reservations, and external stream transcodes/deliveries.
// When existingSessionKey is non-empty (HLS), existing or already-reserved sessions pass without consuming
// an extra slot; brand-new session keys atomically reserve a slot until release() is called (or the session
// becomes active in m.sessions, where it is counted once).
// When existingSessionKey is empty (pipe transcodes / direct streams), an external slot is reserved until release() is called.
func (m *Manager) TryAcquireStreamSlot(limit int, existingSessionKey string) (release func(), allowed bool) {
	return m.TryAcquireStreamSlotForUser(existingSessionKey, "", limit, 0)
}

// SessionKey derives a stable, user- and media-scoped session map key so that
// colliding PlaySessionIDs across users or media sources cannot share a session.
func SessionKey(p SessionParams) string {
	user := strings.TrimSpace(p.UserID)
	item := strings.TrimSpace(p.ItemID)
	ms := strings.TrimSpace(p.MediaSourceID)
	ps := strings.TrimSpace(p.PlaySessionID)
	dev := strings.TrimSpace(p.DeviceID)
	if ps != "" {
		return user + ":" + item + ":" + ms + ":" + ps
	}
	if dev != "" {
		return user + ":" + dev + ":" + item + ":" + ms
	}
	return user + ":" + item + ":" + ms
}

// LogicalSessionKey derives a stream-slot key for p that strips any ABR rung suffix
// ("-abr-<height>p-<bitrate>") so switching quality rungs within the same playback
// shares a single SimultaneousStreamLimit slot.
func LogicalSessionKey(p SessionParams) string {
	return StripABRPlaySessionSuffix(SessionKey(p))
}

func validateSessionPaths(params SessionParams, requireInput bool) error {
	return validateSessionPathsWithClient(params, requireInput, nil)
}

func validateSessionPathsWithClient(params SessionParams, requireInput bool, client *http.Client) error {
	inputPath := strings.TrimSpace(params.InputPath)
	if requireInput && inputPath == "" {
		return errors.New("input path is empty")
	}
	if hasControlChars(params.InputPath) || hasControlChars(params.SubtitlePath) {
		return errors.New("invalid control character in media or subtitle path")
	}
	validateInputURL := netutil.ValidateRemoteURLNoLoopback
	if client != nil || params.AllowLoopback {
		validateInputURL = netutil.ValidateRemoteURL
	}
	validateSubURL := netutil.ValidateRemoteURLNoLoopback
	if client != nil || params.SubtitleAllowLoopback {
		validateSubURL = netutil.ValidateRemoteURL
	}
	allowPrivateLAN := !params.DisallowPrivateLAN
	if isHTTPInput(inputPath) {
		if err := validateInputURL(inputPath, allowPrivateLAN); err != nil {
			return fmt.Errorf("invalid remote input url: %w", err)
		}
	} else if inputPath != "" {
		if strings.EqualFold(filepath.Ext(inputPath), ".strm") {
			return errors.New("unresolved strm files are disallowed as transcode input paths")
		}
		if _, lerr := os.Lstat(inputPath); lerr == nil {
			realIn, evalErr := filepath.EvalSymlinks(inputPath)
			if evalErr != nil {
				return fmt.Errorf("resolve input path: %w", evalErr)
			}
			if strings.EqualFold(filepath.Ext(realIn), ".strm") {
				return errors.New("strm symlink targets are disallowed as transcode input paths")
			}
			fi, stErr := os.Stat(realIn)
			if stErr != nil || fi.IsDir() || !fi.Mode().IsRegular() {
				return errors.New("transcode input path is not a regular file")
			}
		}
	}
	subPath := strings.TrimSpace(params.SubtitlePath)
	if subPath != "" {
		if isHTTPInput(subPath) {
			if err := validateSubURL(subPath, allowPrivateLAN); err != nil {
				return fmt.Errorf("invalid remote subtitle url: %w", err)
			}
		} else if strings.EqualFold(filepath.Ext(subPath), ".strm") {
			return errors.New("strm files are disallowed as subtitle paths")
		}
	}
	return nil
}

// GetLiveMediaPlaylist starts or reuses the live HLS transcode session at segment 0, waits briefly
// for FFmpeg's live media playlist to contain at least one segment, rewrites segment filenames
// with segmentBaseURL, and strips #EXT-X-ENDLIST. If FFmpeg cannot produce the playlist within the
// brief startup window (e.g. cold startup or missing ffmpeg in unit tests), it returns a minimal
// 1-segment live fallback playlist rather than pre-declaring hundreds of fake future segments.
func (m *Manager) GetLiveMediaPlaylist(ctx context.Context, params SessionParams, segmentBaseURL string) (string, error) {
	return m.GetLiveMediaPlaylistWithQuery(ctx, params, segmentBaseURL, nil)
}

// GetLiveMediaPlaylistWithQuery behaves like GetLiveMediaPlaylist and appends query parameters
// to each rewritten segment and init URI.
func (m *Manager) GetLiveMediaPlaylistWithQuery(ctx context.Context, params SessionParams, segmentBaseURL string, query url.Values) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	params.IsLive = true
	params = m.applyEncodingOptionsToParams(params)
	params.normalize()
	if err := validateSessionPathsWithClient(params, true, m.httpClient); err != nil {
		return "", err
	}

	sess, err := m.getOrCreateSession(params)
	if err != nil {
		return "", err
	}
	return sess.getLiveMediaPlaylist(ctx, segmentBaseURL, query, func() *HWCapabilities {
		if params.DisableHWAccel {
			return SoftwareOnlyCapabilities()
		}
		return m.Capabilities(ctx)
	})
}

// GetSegment returns the on-disk path of the requested HLS segment, starting or seeking
// the FFmpeg process as needed and waiting for the segment file to be atomically written.
func (m *Manager) GetSegment(ctx context.Context, params SessionParams, segIndex int) (string, error) {
	if segIndex < 0 {
		return "", errors.New("segment index must be non-negative")
	}
	params = m.applyEncodingOptionsToParams(params)
	params.normalize()
	if err := validateSessionPathsWithClient(params, true, m.httpClient); err != nil {
		return "", err
	}

	sess, err := m.getOrCreateSession(params)
	if err != nil {
		return "", err
	}
	segPath, err := sess.getSegment(ctx, segIndex, func() *HWCapabilities {
		if params.DisableHWAccel {
			return SoftwareOnlyCapabilities()
		}
		return m.Capabilities(ctx)
	})
	if err == nil && m.maxCacheBytes > 0 {
		m.EnforceCacheBytesLimit()
	}
	return segPath, err
}

// GetInitSegment ensures the fMP4 transcode session is running and waits for workDir/init.mp4 to be ready.
func (m *Manager) GetInitSegment(ctx context.Context, params SessionParams) (string, error) {
	params = m.applyEncodingOptionsToParams(params)
	params.normalize()
	if err := validateSessionPathsWithClient(params, true, m.httpClient); err != nil {
		return "", err
	}

	sess, err := m.getOrCreateSession(params)
	if err != nil {
		return "", err
	}
	return sess.getInitSegment(ctx, func() *HWCapabilities {
		if params.DisableHWAccel {
			return SoftwareOnlyCapabilities()
		}
		return m.Capabilities(ctx)
	})
}

func intPtrEqual(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func headersDiffer(a, b map[string]string) bool {
	if len(a) != len(b) {
		return true
	}
	for k, v := range a {
		if b[k] != v {
			return true
		}
	}
	return false
}

func sessionParamsDiffer(a, b SessionParams) bool {
	return strings.TrimSpace(a.UserID) != strings.TrimSpace(b.UserID) ||
		strings.TrimSpace(a.ItemID) != strings.TrimSpace(b.ItemID) ||
		strings.TrimSpace(a.MediaSourceID) != strings.TrimSpace(b.MediaSourceID) ||
		strings.TrimSpace(a.InputPath) != strings.TrimSpace(b.InputPath) ||
		a.VideoBitrate != b.VideoBitrate ||
		a.AudioBitrate != b.AudioBitrate ||
		a.AudioChannels != b.AudioChannels ||
		a.SourceAudioChannels != b.SourceAudioChannels ||
		a.MaxWidth != b.MaxWidth ||
		a.MaxHeight != b.MaxHeight ||
		a.StartTimeTicks != b.StartTimeTicks ||
		a.IsHDR != b.IsHDR ||
		!strings.EqualFold(strings.TrimSpace(a.SourceVideoCodec), strings.TrimSpace(b.SourceVideoCodec)) ||
		!strings.EqualFold(strings.TrimSpace(a.VideoRangeType), strings.TrimSpace(b.VideoRangeType)) ||
		a.StripDolbyVision != b.StripDolbyVision ||
		a.SubtitleRelativeIndex != b.SubtitleRelativeIndex ||
		a.SegmentDuration != b.SegmentDuration ||
		a.SoftwareCRF != b.SoftwareCRF ||
		a.SoftwarePreset != b.SoftwarePreset ||
		a.DisableToneMapping != b.DisableToneMapping ||
		a.ToneMappingMode != b.ToneMappingMode ||
		a.ToneMappingAlgorithm != b.ToneMappingAlgorithm ||
		a.ToneMappingPeak != b.ToneMappingPeak ||
		a.ToneMappingDesat != b.ToneMappingDesat ||
		a.ToneMappingParam != b.ToneMappingParam ||
		a.AudioOnly != b.AudioOnly ||
		a.DisallowPrivateLAN != b.DisallowPrivateLAN ||
		a.AllowLoopback != b.AllowLoopback ||
		a.SubtitleAllowLoopback != b.SubtitleAllowLoopback ||
		a.DisableHWAccel != b.DisableHWAccel ||
		a.IsLive != b.IsLive ||
		headersDiffer(a.InputHeaders, b.InputHeaders) ||
		!strings.EqualFold(strings.TrimSpace(a.SegmentContainer), strings.TrimSpace(b.SegmentContainer)) ||
		!strings.EqualFold(strings.TrimSpace(a.VideoCodec), strings.TrimSpace(b.VideoCodec)) ||
		!strings.EqualFold(strings.TrimSpace(a.AudioCodec), strings.TrimSpace(b.AudioCodec)) ||
		!intPtrEqual(a.AudioStreamIndex, b.AudioStreamIndex) ||
		!intPtrEqual(a.SubtitleStreamIndex, b.SubtitleStreamIndex) ||
		!strings.EqualFold(strings.TrimSpace(a.SubtitleMethod), strings.TrimSpace(b.SubtitleMethod)) ||
		!strings.EqualFold(strings.TrimSpace(a.SubtitleCodec), strings.TrimSpace(b.SubtitleCodec)) ||
		strings.TrimSpace(a.SubtitlePath) != strings.TrimSpace(b.SubtitlePath)
}

func sessionQuotaOwner(p SessionParams) string {
	if u := strings.TrimSpace(p.UserID); u != "" {
		return "user:" + u
	}
	if d := strings.TrimSpace(p.DeviceID); d != "" {
		return "device:" + d
	}
	return "__anonymous__"
}

func (m *Manager) getOrCreateSession(params SessionParams) (*transcodeSession, error) {
	key := SessionKey(params)

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errors.New("transcode manager is closed")
		}
		if existing, ok := m.sessions[key]; ok {
			if !existing.isDestroyed() && !sessionParamsDiffer(existing.params, params) {
				existing.touch()
				m.mu.Unlock()
				return existing, nil
			}
			delete(m.sessions, key)
			m.mu.Unlock()
			existing.destroy()
			continue
		}

		// Enforce per-user (or per-device / __anonymous__ bucket when UserID is empty)
		// session quota first so no single principal can exhaust global slots.
		var evicted []*transcodeSession
		if m.maxSessionsPerUser > 0 {
			owner := sessionQuotaOwner(params)
			for {
				ownerCount := 0
				var oldestKey string
				var oldestSess *transcodeSession
				var oldestTime time.Time
				for k, s := range m.sessions {
					if sessionQuotaOwner(s.params) != owner {
						continue
					}
					ownerCount++
					t := s.lastAccessTime()
					if oldestSess == nil || t.Before(oldestTime) {
						oldestKey = k
						oldestSess = s
						oldestTime = t
					}
				}
				if ownerCount < m.maxSessionsPerUser || oldestSess == nil {
					break
				}
				delete(m.sessions, oldestKey)
				evicted = append(evicted, oldestSess)
			}
		}

		// Evict least-recently-used sessions if still at global capacity.
		if m.maxSessions > 0 && len(m.sessions) >= m.maxSessions {
			for len(m.sessions) >= m.maxSessions {
				var oldestKey string
				var oldestSess *transcodeSession
				var oldestTime time.Time
				for k, s := range m.sessions {
					t := s.lastAccessTime()
					if oldestSess == nil || t.Before(oldestTime) {
						oldestKey = k
						oldestSess = s
						oldestTime = t
					}
				}
				if oldestSess == nil {
					break
				}
				delete(m.sessions, oldestKey)
				evicted = append(evicted, oldestSess)
			}
		}

		baseDir := m.effectiveTranscodeBaseDir()
		if err := os.MkdirAll(baseDir, 0o700); err != nil {
			m.mu.Unlock()
			for _, ev := range evicted {
				ev.destroy()
			}
			return nil, fmt.Errorf("create transcode base dir: %w", err)
		}
		safeKey := sanitizePathSegment(key)
		if len(safeKey) > 80 {
			safeKey = safeKey[:80]
		}
		workDir, err := os.MkdirTemp(baseDir, safeKey+"-*")
		if err != nil {
			m.mu.Unlock()
			for _, ev := range evicted {
				ev.destroy()
			}
			return nil, fmt.Errorf("create transcode dir: %w", err)
		}

		ffmpegPath := "ffmpeg"
		if m.cfg != nil {
			if fp := m.cfg.Snapshot().FFmpegPath; fp != "" {
				ffmpegPath = fp
			}
		}

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		sess := &transcodeSession{
			mgr:              m,
			key:              key,
			ffmpegPath:       ffmpegPath,
			params:           params,
			workDir:          workDir,
			sessionCtx:       sessionCtx,
			sessionCancel:    sessionCancel,
			startSeg:         -1,
			lastRequestedSeg: 0,
		}
		sess.lastAccess.Store(time.Now().UnixNano())
		m.sessions[key] = sess
		m.mu.Unlock()

		for _, ev := range evicted {
			ev.destroy()
		}
		return sess, nil
	}
}

// RegisterSession pre-registers a session without starting FFmpeg yet (e.g., on master.m3u8).
func (m *Manager) RegisterSession(params SessionParams) (*SessionSnapshot, error) {
	params = m.applyEncodingOptionsToParams(params)
	params.normalize()
	if err := validateSessionPathsWithClient(params, false, m.httpClient); err != nil {
		return nil, err
	}
	sess, err := m.getOrCreateSession(params)
	if err != nil {
		return nil, err
	}
	snap := sess.snapshot()
	return &snap, nil
}

// TouchSession refreshes the idle timestamp of an active transcoding session by SessionKey.
func (m *Manager) TouchSession(key string) bool {
	if m == nil || key == "" {
		return false
	}
	m.mu.Lock()
	sess, ok := m.sessions[key]
	if ok && sess != nil && !sess.isDestroyed() {
		sess.touch()
		m.mu.Unlock()
		return true
	}
	m.mu.Unlock()
	return false
}

// StopSessionsScoped stops active transcoding sessions matching playSessionID or deviceID
// with strict caller authorization:
//   - If isAdmin is true, any session matching playSessionID or deviceID is stopped.
//   - If isAdmin is false, only sessions explicitly owned by userID (s.params.UserID != "" && s.params.UserID == userID)
//     are eligible (API-key / unowned sessions and other users' sessions are never stopped).
func (m *Manager) StopSessionsScoped(userID, playSessionID, deviceID string, isAdmin bool) int {
	userID = strings.TrimSpace(userID)
	playSessionID = strings.TrimSpace(playSessionID)
	deviceID = strings.TrimSpace(deviceID)
	if playSessionID == "" && deviceID == "" {
		return 0
	}
	if !isAdmin && userID == "" {
		return 0
	}

	var toStop []*transcodeSession
	m.mu.Lock()
	for key, sess := range m.sessions {
		if !isAdmin {
			owner := strings.TrimSpace(sess.params.UserID)
			if owner == "" || owner != userID {
				continue
			}
		}
		match := false
		if playSessionID != "" && (sess.params.PlaySessionID == playSessionID || key == playSessionID || matchesPlaySessionID(sess.params.PlaySessionID, playSessionID)) {
			match = true
		} else if deviceID != "" && sess.params.DeviceID == deviceID {
			match = true
		}
		if !match {
			continue
		}
		toStop = append(toStop, sess)
		delete(m.sessions, key)
	}
	m.mu.Unlock()

	for _, sess := range toStop {
		sess.destroy()
	}
	return len(toStop)
}

// StopByDevice stops and cleans up all active transcoding sessions matching playSessionID or deviceID.
// Returns the number of sessions stopped.
func (m *Manager) StopByDevice(deviceID, playSessionID string) int {
	return m.StopByDeviceForUser(deviceID, playSessionID, "", true)
}

// StopByDeviceForUser stops and cleans up active transcoding sessions matching playSessionID or deviceID
// with strict caller authorization by delegating to StopSessionsScoped.
// Returns the number of sessions stopped.
func (m *Manager) StopByDeviceForUser(deviceID, playSessionID, callerUserID string, isAdmin bool) int {
	return m.StopSessionsScoped(callerUserID, playSessionID, deviceID, isAdmin)
}

// ActiveSessions returns snapshots of all currently tracked transcoding sessions.
func (m *Manager) ActiveSessions() []SessionSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SessionSnapshot, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s.snapshot())
	}
	return out
}

// ActiveTranscodingInfo returns live transcoding telemetry for an active session matching
// playSessionID and/or deviceID, or nil if no matching session is active.
func (m *Manager) ActiveTranscodingInfo(deviceID, playSessionID string) *dto.TranscodingInfo {
	if m == nil {
		return nil
	}
	dev := strings.TrimSpace(deviceID)
	psID := strings.TrimSpace(playSessionID)
	if dev == "" && psID == "" {
		return nil
	}

	m.mu.Lock()
	var matched *transcodeSession
	var bestAccess int64 = -1
	var matchedExact bool
	for _, s := range m.sessions {
		if psID != "" {
			if dev != "" && s.params.DeviceID != "" && s.params.DeviceID != dev {
				continue
			}
			isExact := s.params.PlaySessionID == psID
			if !isExact && !matchesPlaySessionID(s.params.PlaySessionID, psID) {
				continue
			}
			la := s.lastAccess.Load()
			if matched == nil || (isExact && !matchedExact) || (isExact == matchedExact && la > bestAccess) {
				matched = s
				bestAccess = la
				matchedExact = isExact
			}
			continue
		}
		if dev != "" && s.params.DeviceID == dev {
			la := s.lastAccess.Load()
			if matched == nil || la > bestAccess {
				matched = s
				bestAccess = la
			}
		}
	}
	m.mu.Unlock()

	if matched == nil {
		return nil
	}

	matched.mu.Lock()
	if matched.destroyed {
		matched.mu.Unlock()
		return nil
	}
	params := matched.params
	hwAccel := matched.hwAccelType
	matched.mu.Unlock()

	fps := math.Float64frombits(matched.fpsBits.Load())
	isVideoDirect := !params.AudioOnly &&
		strings.EqualFold(params.VideoCodec, "copy") &&
		!strings.EqualFold(strings.TrimSpace(params.SubtitleMethod), "Encode")
	isAudioDirect := strings.EqualFold(params.AudioCodec, "copy")

	videoCodec := params.VideoCodec
	bitrate := params.AudioBitrate
	if params.AudioOnly {
		videoCodec = ""
	} else {
		if !isVideoDirect && strings.EqualFold(videoCodec, "copy") {
			videoCodec = "h264"
		}
		vBitrate := params.VideoBitrate
		if !isVideoDirect && vBitrate <= 0 {
			vBitrate = 4_000_000
		}
		bitrate += vBitrate
	}
	if hwAccel == "" {
		hwAccel = "none"
	}

	return &dto.TranscodingInfo{
		VideoCodec:               videoCodec,
		AudioCodec:               params.AudioCodec,
		Container:                params.SegmentContainer,
		IsVideoDirect:            isVideoDirect,
		IsAudioDirect:            isAudioDirect,
		Bitrate:                  bitrate,
		Framerate:                fps,
		Width:                    params.MaxWidth,
		Height:                   params.MaxHeight,
		AudioChannels:            params.AudioChannels,
		HardwareAccelerationType: hwAccel,
		TranscodeReasons:         buildTranscodeReasons(params, isVideoDirect, isAudioDirect),
	}
}

func buildTranscodeReasons(params SessionParams, isVideoDirect, isAudioDirect bool) []string {
	var reasons []string
	if strings.EqualFold(strings.TrimSpace(params.SubtitleMethod), "Encode") {
		reasons = append(reasons, "SubtitleCodecNotSupported")
	}
	if !params.AudioOnly && !isVideoDirect {
		reasons = append(reasons, "VideoCodecNotSupported")
	}
	if !isAudioDirect {
		reasons = append(reasons, "AudioCodecNotSupported")
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "ContainerNotSupported")
	}
	return reasons
}

// ActiveWorkDirs returns the working directories of all currently active transcoding sessions.
func (m *Manager) ActiveWorkDirs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.sessions))
	for _, s := range m.sessions {
		if s.workDir != "" {
			out = append(out, s.workDir)
		}
	}
	return out
}

// Close gracefully terminates all active FFmpeg processes and stops the reaper goroutine.
func (m *Manager) Close() {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})
	m.wg.Wait()

	m.mu.Lock()
	m.closed = true
	all := make([]*transcodeSession, 0, len(m.sessions))
	for k, s := range m.sessions {
		all = append(all, s)
		delete(m.sessions, k)
	}
	m.mu.Unlock()

	for _, s := range all {
		s.destroy()
	}
}

func (m *Manager) reaperLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(m.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.reapIdleSessions(time.Now())
			m.EnforceCacheBytesLimit()
		}
	}
}

// EnforceCacheBytesLimit enforces maxCacheBytes across all active transcode session directories,
// pruning already-played old segments first and evicting least-recently-used sessions if still over limit.
func (m *Manager) EnforceCacheBytesLimit() {
	if m == nil || m.maxCacheBytes <= 0 {
		return
	}
	type segCandidate struct {
		path    string
		size    int64
		segIdx  int
		modTime time.Time
	}
	type sessUsage struct {
		key        string
		sess       *transcodeSession
		lastAccess time.Time
		bytes      int64
	}

	m.mu.Lock()
	snapshotList := make([]sessUsage, 0, len(m.sessions))
	for k, s := range m.sessions {
		snapshotList = append(snapshotList, sessUsage{
			key:        k,
			sess:       s,
			lastAccess: s.lastAccessTime(),
		})
	}
	m.mu.Unlock()
	if len(snapshotList) == 0 {
		return
	}

	var (
		totalBytes int64
		oldSegs    []segCandidate
	)
	for i := range snapshotList {
		su := &snapshotList[i]
		su.sess.mu.Lock()
		workDir := su.sess.workDir
		lastReq := su.sess.lastRequestedSeg
		ext := su.sess.params.SegmentContainer
		su.sess.mu.Unlock()
		if workDir == "" {
			continue
		}
		suffix := "." + ext
		_ = filepath.WalkDir(workDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, statErr := d.Info()
			if statErr != nil || info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			sz := info.Size()
			totalBytes += sz
			su.bytes += sz

			name := d.Name()
			if strings.HasPrefix(name, "seg_") && strings.HasSuffix(name, suffix) {
				numStr := strings.TrimSuffix(strings.TrimPrefix(name, "seg_"), suffix)
				if idx, convErr := strconv.Atoi(numStr); convErr == nil && idx < lastReq-2 {
					oldSegs = append(oldSegs, segCandidate{
						path:    p,
						size:    sz,
						segIdx:  idx,
						modTime: info.ModTime(),
					})
				}
			}
			return nil
		})
	}

	if totalBytes <= m.maxCacheBytes {
		return
	}

	// Stage 1: delete already-played historical segments (idx < lastRequestedSeg - 2) oldest first.
	sort.Slice(oldSegs, func(i, j int) bool {
		if !oldSegs[i].modTime.Equal(oldSegs[j].modTime) {
			return oldSegs[i].modTime.Before(oldSegs[j].modTime)
		}
		return oldSegs[i].segIdx < oldSegs[j].segIdx
	})
	for _, seg := range oldSegs {
		if totalBytes <= m.maxCacheBytes {
			return
		}
		if err := os.Remove(seg.path); err == nil {
			totalBytes -= seg.size
		}
	}
	if totalBytes <= m.maxCacheBytes {
		return
	}

	// Stage 2: evict least-recently-used sessions (keeping the single most recently accessed session alive).
	sort.Slice(snapshotList, func(i, j int) bool {
		return snapshotList[i].lastAccess.Before(snapshotList[j].lastAccess)
	})
	var toDestroy []*transcodeSession
	m.mu.Lock()
	for i := 0; i < len(snapshotList)-1 && totalBytes > m.maxCacheBytes; i++ {
		cand := snapshotList[i]
		if cur, ok := m.sessions[cand.key]; ok && cur == cand.sess {
			delete(m.sessions, cand.key)
			toDestroy = append(toDestroy, cur)
			totalBytes -= cand.bytes
		}
	}
	m.mu.Unlock()
	for _, s := range toDestroy {
		s.destroy()
	}
}

func (m *Manager) reapIdleSessions(now time.Time) int {
	var expired []*transcodeSession
	m.mu.Lock()
	for k, s := range m.sessions {
		if now.Sub(s.lastAccessTime()) > m.idleTimeout {
			expired = append(expired, s)
			delete(m.sessions, k)
		}
	}
	m.mu.Unlock()

	for _, s := range expired {
		s.destroy()
	}
	return len(expired)
}

type transcodeSession struct {
	mgr                *Manager
	key                string
	ffmpegPath         string
	params             SessionParams
	workDir            string
	segmentWaitTimeout time.Duration
	sessionCtx         context.Context
	sessionCancel      context.CancelFunc

	mu               sync.Mutex
	cmd              *exec.Cmd
	inputProxy       *LoopbackStreamProxy
	cancel           context.CancelFunc
	doneCh           chan struct{}
	lastErr          error
	stderrBuf        *safeRingBuffer
	startSeg         int
	lastRequestedSeg int
	throttled        bool
	procGen          int
	activeInitGen    string
	running          bool
	destroyed        bool
	usingHW          bool
	hwAccelType      string
	forceSoftware    bool
	lastAccess       atomic.Int64
	fpsBits          atomic.Uint64
}

func (s *transcodeSession) isDestroyed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.destroyed
}

func (s *transcodeSession) IsThrottled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.throttled
}

func (s *transcodeSession) initSegmentPath() string {
	return filepath.Join(s.workDir, "init.mp4")
}

func isMP4InitComplete(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() || fi.Size() < 16 {
		return false
	}
	fileSize := fi.Size()
	var (
		offset  int64
		hasFtyp bool
		hasMoov bool
		hdr     [16]byte
	)
	for offset+8 <= fileSize {
		if _, err := f.ReadAt(hdr[:8], offset); err != nil {
			return false
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		if boxSize == 1 {
			if offset+16 > fileSize {
				return false
			}
			if _, err := f.ReadAt(hdr[8:16], offset+8); err != nil {
				return false
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
		} else if boxSize == 0 {
			return false
		}
		if boxSize < 8 || offset+boxSize > fileSize {
			return false
		}
		switch boxType {
		case "ftyp", "styp":
			hasFtyp = true
		case "moov":
			hasMoov = true
		}
		offset += boxSize
		if hasFtyp && hasMoov {
			return true
		}
	}
	return false
}

func (s *transcodeSession) tryPromoteStagedInit() {
	s.mu.Lock()
	genName := s.activeInitGen
	workDir := s.workDir
	running := s.running
	startSeg := s.startSeg
	s.mu.Unlock()

	if genName == "" || workDir == "" {
		return
	}
	genPath := filepath.Join(workDir, genName)
	if !fileReady(genPath) {
		return
	}
	firstSegReady := startSeg >= 0 && fileReady(s.segmentPath(startSeg))
	if !running || firstSegReady || isMP4InitComplete(genPath) {
		_ = os.Rename(genPath, filepath.Join(workDir, "init.mp4"))
	}
}

func (s *transcodeSession) touch() {
	s.lastAccess.Store(time.Now().UnixNano())
}

func (s *transcodeSession) lastAccessTime() time.Time {
	ns := s.lastAccess.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (s *transcodeSession) snapshot() SessionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SessionSnapshot{
		Key:           s.key,
		PlaySessionID: s.params.PlaySessionID,
		DeviceID:      s.params.DeviceID,
		ItemID:        s.params.ItemID,
		StartSegment:  s.startSeg,
		Running:       s.running,
		LastAccess:    s.lastAccessTime(),
		WorkDir:       s.workDir,
	}
}

func (s *transcodeSession) segmentPath(segIndex int) string {
	return filepath.Join(s.workDir, fmt.Sprintf("seg_%d.%s", segIndex, s.params.SegmentContainer))
}

// highestReadySegmentLocked scans contiguous ready segments starting from s.startSeg
// and stops immediately at the first missing/unready segment gap (H-10).
func (s *transcodeSession) highestReadySegmentLocked() int {
	if s.startSeg < 0 {
		return -1
	}
	cur := s.startSeg
	for {
		if !fileReady(s.segmentPath(cur)) {
			return cur - 1
		}
		cur++
	}
}

func (s *transcodeSession) onSegmentRequested(segIndex int) {
	var encOpts EncodingOptions
	if s.mgr != nil {
		encOpts = s.mgr.EncodingOptionsSnapshot()
	} else {
		encOpts = DefaultEncodingOptions()
	}
	s.touch()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRequestedSeg = segIndex
	if s.throttled && s.running && s.cmd != nil {
		segDur := s.params.SegmentDuration
		if segDur <= 0 {
			segDur = DefaultSegmentDuration
		}
		head := s.highestReadySegmentLocked()
		leadSec := (head - segIndex) * segDur
		resumeThresh := encOpts.ThrottleBufferSize - encOpts.ThrottleHysteresis
		if resumeThresh < 0 {
			resumeThresh = 0
		}
		if !encOpts.EnableThrottling || segIndex < s.startSeg || segIndex > head || leadSec <= resumeThresh {
			_ = resumeProcess(s.cmd)
			s.throttled = false
		}
	}
}

func (s *transcodeSession) evaluateThrottle(encOpts EncodingOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.destroyed || !s.running || s.cmd == nil {
		return
	}
	if !encOpts.EnableThrottling || encOpts.ThrottleBufferSize <= 0 {
		if s.throttled {
			_ = resumeProcess(s.cmd)
			s.throttled = false
		}
		return
	}
	segDur := s.params.SegmentDuration
	if segDur <= 0 {
		segDur = DefaultSegmentDuration
	}
	head := s.highestReadySegmentLocked()
	if head < s.startSeg {
		return
	}
	leadSec := (head - s.lastRequestedSeg) * segDur
	if !s.throttled {
		if leadSec > encOpts.ThrottleBufferSize {
			if suspendProcess(s.cmd) == nil {
				s.throttled = true
			}
		}
	} else {
		resumeThresh := encOpts.ThrottleBufferSize - encOpts.ThrottleHysteresis
		if resumeThresh < 0 {
			resumeThresh = 0
		}
		if leadSec <= resumeThresh {
			_ = resumeProcess(s.cmd)
			s.throttled = false
		}
	}
}

func (s *transcodeSession) throttleMonitorLoop(doneCh <-chan struct{}) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-doneCh:
			return
		case <-ticker.C:
			s.tryPromoteStagedInit()
			if s.mgr != nil {
				s.evaluateThrottle(s.mgr.EncodingOptionsSnapshot())
			}
		}
	}
}

func (s *transcodeSession) readLivePlaylistFile() (string, bool) {
	if s == nil || s.workDir == "" {
		return "", false
	}
	for _, name := range []string{"live.m3u8", "index.m3u8"} {
		p := filepath.Join(s.workDir, name)
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 {
			continue
		}
		text := string(data)
		if strings.Contains(text, "#EXTINF:") {
			return text, true
		}
	}
	return "", false
}

func buildMinimalLiveFallbackPlaylist(params SessionParams, segmentBaseURL string, query url.Values) string {
	segDur := params.SegmentDuration
	if segDur <= 0 {
		segDur = DefaultSegmentDuration
	}
	ext := normalizeSegmentExt(params.SegmentContainer)
	isFMP4 := ext == "mp4" || ext == "m4s"
	queryStr := encodeQuery(query)

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	if isFMP4 {
		b.WriteString("#EXT-X-VERSION:7\n")
	} else {
		b.WriteString("#EXT-X-VERSION:3\n")
	}
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", segDur))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
	if isFMP4 {
		initURL := segmentBaseURL + "init.mp4"
		if queryStr != "" {
			initURL += "?" + queryStr
		}
		b.WriteString(fmt.Sprintf("#EXT-X-MAP:URI=\"%s\"\n", initURL))
	}
	b.WriteString(fmt.Sprintf("#EXTINF:%.6f,\n", float64(segDur)))
	segURL := segmentBaseURL + fmt.Sprintf("0.%s", ext)
	if queryStr != "" {
		segURL += "?" + queryStr
	}
	b.WriteString(segURL)
	b.WriteByte('\n')
	return b.String()
}

func (s *transcodeSession) getLiveMediaPlaylist(ctx context.Context, segmentBaseURL string, query url.Values, getCaps func() *HWCapabilities) (string, error) {
	if s.isDestroyed() {
		return "", ErrSessionClosed
	}
	s.touch()

	var (
		caps       *HWCapabilities
		capsLoaded bool
	)
	s.mu.Lock()
	for {
		if s.destroyed {
			s.mu.Unlock()
			return "", ErrSessionClosed
		}
		if s.running {
			if raw, ok := s.readLivePlaylistFile(); ok {
				s.mu.Unlock()
				return RewriteLiveMediaPlaylist(raw, segmentBaseURL, query), nil
			}
		}
		if !s.running {
			if s.cmd != nil || s.doneCh != nil {
				s.stopProcessLocked()
				continue
			}
			if !capsLoaded {
				s.mu.Unlock()
				if getCaps != nil {
					caps = getCaps()
				}
				capsLoaded = true
				s.mu.Lock()
				continue
			}
			if err := s.startProcessUnlockRelock(ctx, 0, caps); err != nil {
				if errors.Is(err, errStartSuperseded) {
					continue
				}
				if errors.Is(err, ErrSessionClosed) || ctx.Err() != nil {
					s.mu.Unlock()
					return "", err
				}
				fallback := buildMinimalLiveFallbackPlaylist(s.params, segmentBaseURL, query)
				s.mu.Unlock()
				return fallback, nil
			}
		}
		break
	}
	if s.destroyed {
		s.mu.Unlock()
		return "", ErrSessionClosed
	}
	doneCh := s.doneCh
	paramsSnap := s.params
	s.mu.Unlock()

	if doneCh == nil {
		return buildMinimalLiveFallbackPlaylist(paramsSnap, segmentBaseURL, query), nil
	}

	waitTimeout := defaultLivePlaylistWaitTimeout
	if s.mgr != nil && s.mgr.livePlaylistWaitTimeout > 0 {
		waitTimeout = s.mgr.livePlaylistWaitTimeout
	}
	ticker := time.NewTicker(defaultPollInterval)
	defer ticker.Stop()
	waitTimer := time.NewTimer(waitTimeout)
	defer waitTimer.Stop()

	retriedSoftware := false
	for {
		if raw, ok := s.readLivePlaylistFile(); ok {
			s.touch()
			return RewriteLiveMediaPlaylist(raw, segmentBaseURL, query), nil
		}
		if s.isDestroyed() {
			return "", ErrSessionClosed
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-waitTimer.C:
			if raw, ok := s.readLivePlaylistFile(); ok {
				s.touch()
				return RewriteLiveMediaPlaylist(raw, segmentBaseURL, query), nil
			}
			return buildMinimalLiveFallbackPlaylist(paramsSnap, segmentBaseURL, query), nil
		case <-doneCh:
			if raw, ok := s.readLivePlaylistFile(); ok {
				s.touch()
				return RewriteLiveMediaPlaylist(raw, segmentBaseURL, query), nil
			}
			s.mu.Lock()
			if s.destroyed {
				s.mu.Unlock()
				return "", ErrSessionClosed
			}
			if s.doneCh != doneCh && s.doneCh != nil {
				doneCh = s.doneCh
				s.mu.Unlock()
				continue
			}
			if s.lastErr != nil && s.usingHW && !retriedSoftware {
				retriedSoftware = true
				s.forceSoftware = true
				s.stopProcessLocked()
				if s.destroyed {
					s.mu.Unlock()
					return "", ErrSessionClosed
				}
				if s.running && s.doneCh != nil && s.doneCh != doneCh {
					doneCh = s.doneCh
					s.mu.Unlock()
					continue
				}
				if err := s.startProcessUnlockRelock(ctx, 0, SoftwareOnlyCapabilities()); err == nil && s.doneCh != nil {
					doneCh = s.doneCh
					s.mu.Unlock()
					continue
				} else if errors.Is(err, errStartSuperseded) && !s.destroyed && s.doneCh != nil {
					doneCh = s.doneCh
					s.mu.Unlock()
					continue
				}
			}
			s.mu.Unlock()
			return buildMinimalLiveFallbackPlaylist(paramsSnap, segmentBaseURL, query), nil
		case <-ticker.C:
			if s.isDestroyed() {
				return "", ErrSessionClosed
			}
			s.touch()
		}
	}
}

func (s *transcodeSession) getSegment(ctx context.Context, segIndex int, getCaps func() *HWCapabilities) (string, error) {
	if s.isDestroyed() {
		return "", ErrSessionClosed
	}
	s.onSegmentRequested(segIndex)
	targetPath := s.segmentPath(segIndex)

	// Fast path: segment already written on disk (atomic via -hls_flags temp_file)
	if fileReady(targetPath) {
		return targetPath, nil
	}

	var (
		caps       *HWCapabilities
		capsLoaded bool
	)
	s.mu.Lock()
	for {
		if s.destroyed {
			s.mu.Unlock()
			return "", ErrSessionClosed
		}
		// Re-check under lock (including after stopProcessLocked releases/re-acquires s.mu)
		if fileReady(targetPath) {
			s.mu.Unlock()
			return targetPath, nil
		}

		needRestart := !s.running
		if !needRestart && !s.params.IsLive {
			head := s.highestReadySegmentLocked()
			if head < s.startSeg {
				head = s.startSeg
			}
			// Seek detected: requested segment is before current start or far ahead of current head
			if segIndex < s.startSeg || segIndex > head+defaultSeekThreshold {
				needRestart = true
			}
		}

		if !needRestart {
			break
		}
		if s.running || s.cmd != nil || s.doneCh != nil {
			s.stopProcessLocked()
			// Re-evaluate after re-acquiring lock so two goroutines never spawn dual FFmpeg processes
			// and destroy() during stopProcessLocked is honored immediately.
			continue
		}
		if !capsLoaded {
			s.mu.Unlock()
			if getCaps != nil {
				caps = getCaps()
			}
			capsLoaded = true
			s.mu.Lock()
			continue
		}
		startAt := segIndex
		if s.params.IsLive {
			startAt = 0
		}
		if err := s.startProcessUnlockRelock(ctx, startAt, caps); err != nil {
			if errors.Is(err, errStartSuperseded) {
				continue
			}
			s.mu.Unlock()
			return "", err
		}
		break
	}
	if s.destroyed {
		s.mu.Unlock()
		return "", ErrSessionClosed
	}
	doneCh := s.doneCh
	s.mu.Unlock()
	if doneCh == nil {
		return "", ErrSessionClosed
	}

	return s.waitForFile(ctx, targetPath, segIndex, fmt.Sprintf("segment %d", segIndex), doneCh)
}

func (s *transcodeSession) getInitSegment(ctx context.Context, getCaps func() *HWCapabilities) (string, error) {
	if s.isDestroyed() {
		return "", ErrSessionClosed
	}
	s.touch()
	targetPath := s.initSegmentPath()

	if fileReady(targetPath) {
		return targetPath, nil
	}

	var (
		caps       *HWCapabilities
		capsLoaded bool
	)
	s.mu.Lock()
	for {
		if s.destroyed {
			s.mu.Unlock()
			return "", ErrSessionClosed
		}
		if fileReady(targetPath) {
			s.mu.Unlock()
			return targetPath, nil
		}
		if !s.running {
			if s.cmd != nil || s.doneCh != nil {
				s.stopProcessLocked()
				continue
			}
			if !capsLoaded {
				s.mu.Unlock()
				if getCaps != nil {
					caps = getCaps()
				}
				capsLoaded = true
				s.mu.Lock()
				continue
			}
			if err := s.startProcessUnlockRelock(ctx, 0, caps); err != nil {
				if errors.Is(err, errStartSuperseded) {
					continue
				}
				s.mu.Unlock()
				return "", err
			}
		}
		break
	}
	if s.destroyed {
		s.mu.Unlock()
		return "", ErrSessionClosed
	}
	doneCh := s.doneCh
	s.mu.Unlock()
	if doneCh == nil {
		return "", ErrSessionClosed
	}

	return s.waitForFile(ctx, targetPath, 0, "init.mp4", doneCh)
}

func (s *transcodeSession) waitForFile(ctx context.Context, targetPath string, restartSeg int, label string, doneCh chan struct{}) (string, error) {
	ticker := time.NewTicker(defaultPollInterval)
	defer ticker.Stop()

	waitTimeout := s.segmentWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultSegmentWaitTimeout
	}
	waitTimer := time.NewTimer(waitTimeout)
	defer waitTimer.Stop()

	retriedSoftware := false
	for {
		if label == "init.mp4" {
			s.tryPromoteStagedInit()
		}
		if fileReady(targetPath) {
			s.touch()
			return targetPath, nil
		}
		if doneCh == nil || s.isDestroyed() {
			return "", ErrSessionClosed
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-waitTimer.C:
			return "", fmt.Errorf("timed out waiting for %s after %s", label, waitTimeout)
		case <-doneCh:
			if label == "init.mp4" {
				s.tryPromoteStagedInit()
			}
			// FFmpeg exited; check one final time if the file finished writing right before exit
			if fileReady(targetPath) {
				s.touch()
				return targetPath, nil
			}
			s.mu.Lock()
			if s.destroyed {
				s.mu.Unlock()
				return "", ErrSessionClosed
			}
			if s.doneCh != doneCh {
				// Another goroutine already restarted FFmpeg (e.g., HW->SW fallback or seek).
				if s.doneCh == nil {
					s.mu.Unlock()
					return "", ErrSessionClosed
				}
				if label != "init.mp4" && restartSeg < s.startSeg {
					restartedAt := s.startSeg
					s.mu.Unlock()
					return "", fmt.Errorf("transcode session restarted at segment %d before producing %s", restartedAt, label)
				}
				doneCh = s.doneCh
				s.mu.Unlock()
				continue
			}
			var errMsg string
			if s.stderrBuf != nil {
				errMsg = strings.TrimSpace(s.stderrBuf.String())
			}
			procErr := s.lastErr
			wasHW := s.usingHW
			if procErr != nil && wasHW && !retriedSoftware {
				retriedSoftware = true
				s.forceSoftware = true
				s.stopProcessLocked()
				if s.destroyed {
					s.mu.Unlock()
					return "", ErrSessionClosed
				}
				if s.running && s.doneCh != nil && s.doneCh != doneCh {
					doneCh = s.doneCh
					s.mu.Unlock()
					continue
				}
				fallbackStart := restartSeg
				if s.params.IsLive {
					fallbackStart = 0
				}
				if err := s.startProcessUnlockRelock(ctx, fallbackStart, SoftwareOnlyCapabilities()); err != nil {
					if errors.Is(err, errStartSuperseded) {
						if s.destroyed || s.doneCh == nil {
							s.mu.Unlock()
							return "", ErrSessionClosed
						}
						doneCh = s.doneCh
						s.mu.Unlock()
						continue
					}
					s.mu.Unlock()
					return "", err
				}
				doneCh = s.doneCh
				s.mu.Unlock()
				continue
			}
			s.mu.Unlock()
			if procErr != nil {
				return "", fmt.Errorf("ffmpeg exited before producing %s: %w (%s)", label, procErr, errMsg)
			}
			return "", fmt.Errorf("%s not produced by ffmpeg (%s)", label, errMsg)
		case <-ticker.C:
			if s.isDestroyed() {
				return "", ErrSessionClosed
			}
			s.touch()
		}
	}
}

func isHardwareEncoder(enc string) bool {
	if enc == "" || strings.EqualFold(enc, "copy") {
		return false
	}
	return !strings.HasPrefix(strings.ToLower(enc), "lib")
}

func safeBurnSubExt(subPath, subCodec string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(strings.TrimSpace(subPath)), "."))
	switch ext {
	case "srt", "ass", "ssa", "vtt":
		return "." + ext
	}
	switch strings.ToLower(strings.TrimSpace(subCodec)) {
	case "ass":
		return ".ass"
	case "ssa":
		return ".ssa"
	case "vtt", "webvtt":
		return ".vtt"
	default:
		return ".srt"
	}
}

func safeMediaExt(inputPath string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(strings.TrimSpace(inputPath)), "."))
	if ext != "" && len(ext) <= 8 {
		valid := true
		for _, r := range ext {
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
				valid = false
				break
			}
		}
		if valid {
			return "." + ext
		}
	}
	return ".mkv"
}

func needsBurnInStaging(p string) bool {
	return strings.ContainsAny(p, `'"[]():,;=\ `)
}

func isTranscodePathWithinDir(rootDir, targetFile string) bool {
	if rootDir == "" || targetFile == "" {
		return false
	}
	cleanRoot := filepath.Clean(rootDir)
	cleanTarget := filepath.Clean(targetFile)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func resolveTranscodeAllowedDir(rawDir string) string {
	rawDir = strings.TrimSpace(rawDir)
	if rawDir == "" {
		return ""
	}
	if realDir, err := filepath.EvalSymlinks(rawDir); err == nil {
		return filepath.Clean(realDir)
	}
	if absDir, err := filepath.Abs(rawDir); err == nil {
		return filepath.Clean(absDir)
	}
	return ""
}

func isAllowedTranscodeSubtitlePath(ctx context.Context, mgr *Manager, realSub, itemInputPath string) bool {
	if realSub == "" {
		return false
	}
	realSub = filepath.Clean(realSub)

	if ctx == nil {
		ctx = context.Background()
	}

	hasRegisteredLibs := false
	if mgr != nil {
		mgr.encMu.RLock()
		st := mgr.store
		mgr.encMu.RUnlock()
		if st != nil {
			if libs, err := sqlite.NewLibraryRepo(st).ListLibraries(ctx); err == nil && len(libs) > 0 {
				for _, lib := range libs {
					for _, rawRoot := range lib.Paths {
						if dir := resolveTranscodeAllowedDir(rawRoot); dir != "" {
							hasRegisteredLibs = true
							if isTranscodePathWithinDir(dir, realSub) {
								return true
							}
						}
					}
				}
			}
		}
	}

	cacheDirs := []string{filepath.Join(os.TempDir(), "ambra-subtitles")}
	if mgr != nil && mgr.cfg != nil {
		cacheDirs = append(cacheDirs, mgr.cfg.SubtitleCacheDir())
		if snap := mgr.cfg.Snapshot(); strings.TrimSpace(snap.DataDir) != "" {
			cacheDirs = append(cacheDirs, filepath.Join(snap.DataDir, "cache", "subtitles"))
		}
	}
	for _, cd := range cacheDirs {
		if dir := resolveTranscodeAllowedDir(cd); dir != "" && isTranscodePathWithinDir(dir, realSub) {
			return true
		}
	}

	if !hasRegisteredLibs {
		trimmedIn := strings.TrimSpace(itemInputPath)
		if trimmedIn != "" && !isHTTPInput(trimmedIn) {
			var mediaDir string
			if realIn, err := filepath.EvalSymlinks(trimmedIn); err == nil {
				mediaDir = filepath.Clean(filepath.Dir(realIn))
			} else if d := resolveTranscodeAllowedDir(filepath.Dir(trimmedIn)); d != "" {
				mediaDir = d
			}
			if mediaDir != "" && isTranscodePathWithinDir(mediaDir, realSub) {
				return true
			}
		} else if mgr != nil && mgr.allowTestLocalSubtitles {
			return true
		}
	}

	return false
}

func copyFileAtomic(src, dst string) error {
	if strings.EqualFold(filepath.Ext(strings.TrimSpace(src)), ".strm") {
		return fmt.Errorf("burn-in source %q cannot be a .strm file", src)
	}
	lfi, lerr := os.Lstat(src)
	if lerr != nil {
		return lerr
	}
	if lfi.Mode()&os.ModeSymlink == 0 && !lfi.Mode().IsRegular() {
		return fmt.Errorf("burn-in source %q is not a regular file", src)
	}
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	if strings.EqualFold(filepath.Ext(realSrc), ".strm") {
		return fmt.Errorf("burn-in source %q cannot resolve to a .strm file", src)
	}
	fi, err := os.Stat(realSrc)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("burn-in source %q is not a regular file", src)
	}
	in, err := os.Open(realSrc)
	if err != nil {
		return err
	}
	defer in.Close()
	if st, stErr := in.Stat(); stErr != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("burn-in source %q is not a regular file", src)
	}

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	written, err := io.Copy(out, io.LimitReader(in, maxRemoteSubtitleBytes+1))
	if err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if written > maxRemoteSubtitleBytes {
		_ = out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("burn-in source %q exceeds %d bytes", src, maxRemoteSubtitleBytes)
	}
	return out.Close()
}

var errStartSuperseded = errors.New("transcode start superseded")

func downloadRemoteSubtitleAtomic(rawURL, dst string, client *http.Client) error {
	return downloadRemoteSubtitleAtomicCtx(context.Background(), rawURL, dst, client)
}

func downloadRemoteSubtitleAtomicCtx(parentCtx context.Context, rawURL, dst string, client *http.Client) error {
	return downloadRemoteSubtitleAtomicWithPolicy(parentCtx, rawURL, dst, client, true)
}

func downloadRemoteSubtitleAtomicWithPolicy(parentCtx context.Context, rawURL, dst string, client *http.Client, allowPrivateLAN bool) error {
	return downloadRemoteSubtitleAtomicWithOpts(parentCtx, rawURL, dst, client, allowPrivateLAN, false)
}

func downloadRemoteSubtitleAtomicWithOpts(parentCtx context.Context, rawURL, dst string, client *http.Client, allowPrivateLAN, allowLoopback bool) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if client == nil {
		if allowLoopback {
			if err := netutil.ValidateRemoteURL(rawURL, allowPrivateLAN); err != nil {
				return err
			}
			client = netutil.NewSafeHTTPClient(remoteSubtitleDownloadTimeout, allowPrivateLAN)
		} else {
			if err := netutil.ValidateRemoteURLNoLoopback(rawURL, allowPrivateLAN); err != nil {
				return err
			}
			client = netutil.NewSafeHTTPClientNoLoopback(remoteSubtitleDownloadTimeout, allowPrivateLAN)
		}
		defer client.CloseIdleConnections()
	} else if !allowPrivateLAN {
		if err := netutil.ValidateRemoteURL(rawURL, false); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(parentCtx, remoteSubtitleDownloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", defaultHTTPUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("remote subtitle HTTP status %d", resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(dst), ".burn-sub-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	written, err := io.Copy(tmpFile, io.LimitReader(resp.Body, maxRemoteSubtitleBytes+1))
	if err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if written <= 0 {
		return errors.New("remote subtitle response is empty")
	}
	if written > maxRemoteSubtitleBytes {
		return fmt.Errorf("remote subtitle exceeds %d bytes", maxRemoteSubtitleBytes)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func extractRemoteEmbeddedSubtitle(ffmpegPath, mediaURL string, headers map[string]string, streamIndex int, subCodec, dst string) error {
	return extractRemoteEmbeddedSubtitleCtx(context.Background(), ffmpegPath, mediaURL, headers, streamIndex, subCodec, dst)
}

func extractRemoteEmbeddedSubtitleCtx(parentCtx context.Context, ffmpegPath, mediaURL string, headers map[string]string, streamIndex int, subCodec, dst string) error {
	return extractRemoteEmbeddedSubtitleWithClient(parentCtx, ffmpegPath, mediaURL, headers, streamIndex, subCodec, dst, nil)
}

func extractRemoteEmbeddedSubtitleWithClient(parentCtx context.Context, ffmpegPath, mediaURL string, headers map[string]string, streamIndex int, subCodec, dst string, httpClient *http.Client) error {
	return extractRemoteEmbeddedSubtitleWithPolicy(parentCtx, ffmpegPath, mediaURL, headers, streamIndex, subCodec, dst, httpClient, true)
}

func extractRemoteEmbeddedSubtitleWithPolicy(parentCtx context.Context, ffmpegPath, mediaURL string, headers map[string]string, streamIndex int, subCodec, dst string, httpClient *http.Client, allowPrivateLAN bool) error {
	return extractRemoteEmbeddedSubtitleWithOpts(parentCtx, ffmpegPath, mediaURL, headers, streamIndex, subCodec, dst, httpClient, allowPrivateLAN, false)
}

func extractRemoteEmbeddedSubtitleWithOpts(parentCtx context.Context, ffmpegPath, mediaURL string, headers map[string]string, streamIndex int, subCodec, dst string, httpClient *http.Client, allowPrivateLAN, allowLoopback bool) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	if httpClient != nil || allowLoopback {
		if err := netutil.ValidateRemoteURL(mediaURL, allowPrivateLAN); err != nil {
			return err
		}
	} else {
		if err := netutil.ValidateRemoteURLNoLoopback(mediaURL, allowPrivateLAN); err != nil {
			return err
		}
	}
	ext := normalizeSubtitleExt(subCodec)
	tmpFile, err := os.CreateTemp(filepath.Dir(dst), ".burn-emb-*."+ext)
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	ffInput, closeProxy, err := startExtractorInputProxyWithPolicy(mediaURL, headers, httpClient, allowPrivateLAN, allowLoopback)
	if err != nil {
		return err
	}
	defer closeProxy()

	ctx, cancel := context.WithTimeout(parentCtx, defaultExtractTimeout)
	defer cancel()
	args := netutil.FilterFFmpegArgs(ffmpegPath, BuildSubtitleExtractArgs(ffInput, streamIndex, ext, tmpPath))
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	if err := cmd.Run(); err != nil {
		return err
	}
	if !fileReady(tmpPath) {
		return errors.New("extracted remote embedded subtitle is empty")
	}
	return os.Rename(tmpPath, dst)
}

// stageBurnInFiles stages external subtitle files (copy or safe HTTP download) or embedded-subtitle
// media files into workDir under safe alphanumeric filenames so FFmpeg's subtitles= filter never
// receives raw HTTP(S) URLs or chokes on special path characters.
func stageBurnInFiles(params SessionParams, workDir string) SessionParams {
	return stageBurnInFilesWithDeps(params, workDir, "ffmpeg", nil)
}

func stageBurnInFilesWithDeps(params SessionParams, workDir, ffmpegPath string, httpClient *http.Client) SessionParams {
	return stageBurnInFilesWithContext(context.Background(), params, workDir, ffmpegPath, httpClient)
}

func stageBurnInFilesWithContext(ctx context.Context, params SessionParams, workDir, ffmpegPath string, httpClient *http.Client) SessionParams {
	return stageBurnInFilesForManager(ctx, nil, params, workDir, ffmpegPath, httpClient)
}

func stageBurnInFilesForManager(ctx context.Context, mgr *Manager, params SessionParams, workDir, ffmpegPath string, httpClient *http.Client) SessionParams {
	if !strings.EqualFold(strings.TrimSpace(params.SubtitleMethod), "Encode") {
		return params
	}
	subPath := strings.TrimSpace(params.SubtitlePath)
	isBitmap := isBitmapSubtitleCodec(params.SubtitleCodec) &&
		subPath == "" &&
		params.SubtitleStreamIndex != nil && *params.SubtitleStreamIndex >= 0
	if isBitmap {
		return params
	}
	allowPrivateLAN := !params.DisallowPrivateLAN

	if subPath != "" {
		if isHTTPInput(subPath) {
			dst := filepath.Join(workDir, "burn_sub"+safeBurnSubExt(subPath, params.SubtitleCodec))
			if fileReady(dst) {
				params.SubtitlePath = dst
				return params
			}
			if err := downloadRemoteSubtitleAtomicWithOpts(ctx, subPath, dst, httpClient, allowPrivateLAN, params.SubtitleAllowLoopback); err == nil {
				params.SubtitlePath = dst
				return params
			}
			// Never pass raw HTTP(S) subtitle URL into FFmpeg's subtitles= filter.
			params.SubtitlePath = ""
			params.SubtitleMethod = ""
			return params
		}
		if strings.EqualFold(filepath.Ext(subPath), ".strm") {
			params.SubtitlePath = ""
			params.SubtitleMethod = ""
			return params
		}
		realSub, err := filepath.EvalSymlinks(subPath)
		if err != nil {
			params.SubtitlePath = ""
			params.SubtitleMethod = ""
			return params
		}
		realSub = filepath.Clean(realSub)
		if strings.EqualFold(filepath.Ext(realSub), ".strm") || !isAllowedTranscodeSubtitlePath(ctx, mgr, realSub, params.InputPath) {
			params.SubtitlePath = ""
			params.SubtitleMethod = ""
			return params
		}
		if fi, statErr := os.Stat(realSub); statErr == nil && !fi.IsDir() && fi.Mode().IsRegular() {
			dst := filepath.Join(workDir, "burn_sub"+safeBurnSubExt(realSub, params.SubtitleCodec))
			if err := copyFileAtomic(realSub, dst); err == nil {
				params.SubtitlePath = dst
				return params
			}
		}
		params.SubtitlePath = ""
		params.SubtitleMethod = ""
		return params
	}

	if params.SubtitleStreamIndex != nil && *params.SubtitleStreamIndex >= 0 {
		inputPath := strings.TrimSpace(params.InputPath)
		if isHTTPInput(inputPath) {
			dst := filepath.Join(workDir, "burn_sub"+safeBurnSubExt("", params.SubtitleCodec))
			if fileReady(dst) {
				params.SubtitlePath = dst
				return params
			}
			if err := extractRemoteEmbeddedSubtitleWithOpts(ctx, ffmpegPath, inputPath, params.InputHeaders, *params.SubtitleStreamIndex, params.SubtitleCodec, dst, httpClient, allowPrivateLAN, params.AllowLoopback); err == nil {
				params.SubtitlePath = dst
				return params
			}
			// Never pass raw HTTP(S) media URL into FFmpeg's subtitles= filter.
			params.SubtitleMethod = ""
			return params
		}
		if inputPath != "" && needsBurnInStaging(inputPath) {
			if realIn, err := filepath.EvalSymlinks(inputPath); err == nil {
				realIn = filepath.Clean(realIn)
				if fi, statErr := os.Stat(realIn); statErr == nil && fi.Mode().IsRegular() {
					linkPath := filepath.Join(workDir, "burn_input"+safeMediaExt(realIn))
					_ = os.Remove(linkPath)
					if err := os.Symlink(realIn, linkPath); err == nil {
						params.InputPath = linkPath
					} else if err := os.Link(realIn, linkPath); err == nil {
						params.InputPath = linkPath
					}
				}
			}
		}
	}
	return params
}

func (s *transcodeSession) mgrHTTPClient() *http.Client {
	if s != nil && s.mgr != nil {
		return s.mgr.httpClient
	}
	return nil
}

// startProcessUnlockRelock stages burn-in subtitles and starts any required LoopbackStreamProxy
// OUTSIDE s.mu so blocking network/disk I/O never stalls unrelated session operations, then
// re-acquires s.mu and verifies the session was neither destroyed nor superseded.
// Caller MUST hold s.mu on entry; s.mu is always held on return.
func (s *transcodeSession) startProcessUnlockRelock(ctx context.Context, startSeg int, caps *HWCapabilities) error {
	if s.destroyed {
		return ErrSessionClosed
	}
	expectedGen := s.procGen
	params := s.params
	workDir := s.workDir
	ffmpegPath := s.ffmpegPath
	sessCtx := s.sessionCtx
	mgr := s.mgr
	customClient := s.mgrHTTPClient()
	s.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	stageCtx, stageCancel := context.WithCancel(ctx)
	var stopSessWatch func() bool
	if sessCtx != nil {
		if sessCtx.Err() != nil {
			stageCancel()
		} else {
			stopSessWatch = context.AfterFunc(sessCtx, stageCancel)
		}
	}
	defer func() {
		if stopSessWatch != nil {
			stopSessWatch()
		}
		stageCancel()
	}()

	cleanupDestroyed := func() error {
		s.mu.Unlock()
		if workDir != "" {
			_ = os.RemoveAll(workDir)
		}
		s.mu.Lock()
		return ErrSessionClosed
	}

	if err := stageCtx.Err(); err != nil {
		s.mu.Lock()
		if s.destroyed {
			return ErrSessionClosed
		}
		return err
	}

	if err := os.MkdirAll(workDir, 0o755); err != nil {
		s.mu.Lock()
		if s.destroyed {
			return cleanupDestroyed()
		}
		return err
	}

	effectiveParams := stageBurnInFilesForManager(stageCtx, mgr, params, workDir, ffmpegPath, customClient)
	if err := stageCtx.Err(); err != nil {
		s.mu.Lock()
		if s.destroyed {
			return cleanupDestroyed()
		}
		return err
	}

	// Route ALL remote HTTP(S) inputs (including .m3u8 HLS manifests) through LoopbackStreamProxy (H-06).
	var streamProxy *LoopbackStreamProxy
	rawIn := strings.TrimSpace(effectiveParams.InputPath)
	if isHTTPInput(rawIn) {
		proxy, proxyErr := StartLoopbackStreamProxy(LoopbackProxyOptions{
			TargetURL:        rawIn,
			Headers:          effectiveParams.InputHeaders,
			AllowPrivateLAN:  !effectiveParams.DisallowPrivateLAN,
			DisallowLoopback: customClient == nil && !effectiveParams.AllowLoopback,
			Client:           customClient,
		})
		if proxyErr != nil {
			s.mu.Lock()
			if s.destroyed {
				return cleanupDestroyed()
			}
			return fmt.Errorf("start loopback stream proxy: %w", proxyErr)
		}
		streamProxy = proxy
		effectiveParams.InputPath = proxy.URL()
	}

	s.mu.Lock()
	if s.destroyed {
		if streamProxy != nil {
			_ = streamProxy.Close()
		}
		return cleanupDestroyed()
	}
	if s.procGen != expectedGen || s.running || s.cmd != nil || s.doneCh != nil {
		if streamProxy != nil {
			_ = streamProxy.Close()
		}
		return errStartSuperseded
	}
	return s.startProcessWithStagedLocked(startSeg, caps, effectiveParams, streamProxy)
}

func (s *transcodeSession) startProcessLocked(startSeg int, caps *HWCapabilities) error {
	if s.destroyed {
		return ErrSessionClosed
	}
	if err := os.MkdirAll(s.workDir, 0o755); err != nil {
		return err
	}
	customClient := s.mgrHTTPClient()
	effectiveParams := stageBurnInFilesForManager(context.Background(), s.mgr, s.params, s.workDir, s.ffmpegPath, customClient)
	var streamProxy *LoopbackStreamProxy
	rawIn := strings.TrimSpace(effectiveParams.InputPath)
	if isHTTPInput(rawIn) {
		proxy, proxyErr := StartLoopbackStreamProxy(LoopbackProxyOptions{
			TargetURL:        rawIn,
			Headers:          effectiveParams.InputHeaders,
			AllowPrivateLAN:  !effectiveParams.DisallowPrivateLAN,
			DisallowLoopback: customClient == nil && !effectiveParams.AllowLoopback,
			Client:           customClient,
		})
		if proxyErr != nil {
			return fmt.Errorf("start loopback stream proxy: %w", proxyErr)
		}
		streamProxy = proxy
		effectiveParams.InputPath = proxy.URL()
	}
	return s.startProcessWithStagedLocked(startSeg, caps, effectiveParams, streamProxy)
}

func (s *transcodeSession) startProcessWithStagedLocked(startSeg int, caps *HWCapabilities, effectiveParams SessionParams, streamProxy *LoopbackStreamProxy) error {
	if s.destroyed {
		if streamProxy != nil {
			_ = streamProxy.Close()
		}
		return ErrSessionClosed
	}
	s.procGen++
	ext := s.params.SegmentContainer
	suffix := "." + ext

	// Clean any stale .tmp files, old staged init_gen_*.mp4 files, stale playlists on live/segment-0 restarts,
	// and stale residual segments idx >= startSeg (H-10).
	if entries, err := os.ReadDir(s.workDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, ".tmp") || strings.HasPrefix(name, "init_gen_") {
				_ = os.Remove(filepath.Join(s.workDir, name))
				continue
			}
			if (startSeg == 0 || s.params.IsLive) && (name == "live.m3u8" || name == "index.m3u8") {
				_ = os.Remove(filepath.Join(s.workDir, name))
				continue
			}
			if strings.HasPrefix(name, "seg_") && strings.HasSuffix(name, suffix) {
				numStr := strings.TrimSuffix(strings.TrimPrefix(name, "seg_"), suffix)
				if idx, convErr := strconv.Atoi(numStr); convErr == nil && idx >= startSeg {
					_ = os.Remove(filepath.Join(s.workDir, name))
				}
			}
		}
	}

	effectiveCaps := caps
	if s.forceSoftware || s.params.DisableHWAccel || effectiveParams.DisableHWAccel {
		effectiveCaps = SoftwareOnlyCapabilities()
	}
	vCodec := s.params.VideoCodec
	if strings.EqualFold(vCodec, "copy") {
		vCodec = "h264"
	}
	usingHW := !s.params.AudioOnly && !strings.EqualFold(s.params.VideoCodec, "none") &&
		(!strings.EqualFold(s.params.VideoCodec, "copy") || strings.EqualFold(strings.TrimSpace(s.params.SubtitleMethod), "Encode")) &&
		isHardwareEncoder(effectiveCaps.SelectVideoEncoder(vCodec))

	// Avoid in-place O_TRUNC overwriting an active init.mp4 being read concurrently by clients (H-10).
	s.activeInitGen = ""
	if ext == "mp4" || ext == "m4s" {
		s.activeInitGen = fmt.Sprintf("init_gen_%d.mp4", s.procGen)
		effectiveParams.FMP4InitFilename = s.activeInitGen
	}

	args := netutil.FilterFFmpegArgs(s.ffmpegPath, BuildFFmpegArgs(effectiveParams, startSeg, s.workDir, effectiveCaps))
	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, s.ffmpegPath, args...)

	stderrBuf := newSafeRingBuffer(maxStderrBytes)
	stderrBuf.onWrite = func(p []byte) {
		if fps, ok := parseFFmpegFPS(p); ok {
			s.fpsBits.Store(math.Float64bits(fps))
		}
	}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		if streamProxy != nil {
			_ = streamProxy.Close()
		}
		cancel()
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	hwAccelType := "none"
	if usingHW && effectiveCaps != nil && strings.TrimSpace(effectiveCaps.PreferredHWAccel) != "" {
		hwAccelType = strings.TrimSpace(effectiveCaps.PreferredHWAccel)
	}

	doneCh := make(chan struct{})
	s.cmd = cmd
	s.inputProxy = streamProxy
	s.cancel = cancel
	s.doneCh = doneCh
	s.stderrBuf = stderrBuf
	s.startSeg = startSeg
	s.throttled = false
	s.running = true
	s.usingHW = usingHW
	s.hwAccelType = hwAccelType
	s.fpsBits.Store(0)
	s.lastErr = nil
	s.touch()

	go s.throttleMonitorLoop(doneCh)

	go func() {
		err := cmd.Wait()
		if streamProxy != nil {
			_ = streamProxy.Close()
		}
		s.mu.Lock()
		if s.cmd == cmd {
			s.running = false
			s.throttled = false
			s.lastErr = err
		}
		s.mu.Unlock()
		s.tryPromoteStagedInit()
		close(doneCh)
	}()

	return nil
}

func (s *transcodeSession) stopProcessLocked() {
	if s.throttled && s.cmd != nil {
		_ = resumeProcess(s.cmd)
		s.throttled = false
	}
	if s.inputProxy != nil {
		_ = s.inputProxy.Close()
		s.inputProxy = nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	doneCh := s.doneCh
	s.cmd = nil
	s.cancel = nil
	s.doneCh = nil
	s.running = false
	if doneCh != nil {
		// Release lock briefly while waiting for Wait() goroutine to finish
		s.mu.Unlock()
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
		}
		s.mu.Lock()
	}
}

func (s *transcodeSession) destroy() {
	s.mu.Lock()
	s.destroyed = true
	sessCancel := s.sessionCancel
	if sessCancel != nil {
		sessCancel()
	}
	s.stopProcessLocked()
	workDir := s.workDir
	s.mu.Unlock()
	if workDir != "" {
		_ = os.RemoveAll(workDir)
	}
}

func isHTTPInput(inputPath string) bool {
	lower := strings.ToLower(strings.TrimSpace(inputPath))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func isBitmapSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgssub", "pgs", "sup", "hdmv_pgs_subtitle", "dvd_subtitle", "dvdsub", "vobsub", "dvb_subtitle", "dvbsub":
		return true
	default:
		return false
	}
}

func hasControlChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

// escapeFFmpegFilterPath performs two-level FFmpeg filtergraph escaping for paths placed inside
// single quotes in subtitles='<escaped>'. In particular, single quotes must emit '\” so stage 1
// (avfilter_graph_parse2) produces \' and stage 2 (av_opt_set_from_string) unescapes it to '.
func escapeFFmpegFilterPath(p string) (string, error) {
	if hasControlChars(p) {
		return "", errors.New("path contains forbidden control character")
	}
	r := strings.NewReplacer(
		`\`, `\\`,
		`:`, `\:`,
		`'`, `'\\\''`,
		`[`, `\[`,
		`]`, `\]`,
		`,`, `\,`,
		`;`, `\;`,
		`=`, `\=`,
	)
	return r.Replace(p), nil
}

func fileReady(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

func sanitizePathSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}
