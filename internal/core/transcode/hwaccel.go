package transcode

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// checkFileFn verifies whether a hardware device path or glob pattern exists on the host.
// It returns sorted matching paths when found, or nil otherwise. Injectable for unit tests.
var checkFileFn = defaultCheckFile

// probeEncoderFn executes a minimal 1-frame 64x64 nullsrc encode to verify that a candidate
// hardware encoder's underlying driver/device actually works on this host. Injectable for unit tests.
var probeEncoderFn = defaultProbeEncoder

func defaultProbeEncoder(ctx context.Context, ffmpegPath, encoder, vaapiDevice string) bool {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	tCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var args []string
	switch {
	case strings.HasSuffix(encoder, "_vaapi"):
		dev := strings.TrimSpace(vaapiDevice)
		if dev == "" {
			dev = "/dev/dri/renderD128"
		}
		args = []string{
			"-hide_banner", "-loglevel", "error",
			"-vaapi_device", dev,
			"-f", "lavfi", "-i", "nullsrc=s=64x64:d=0.1",
			"-vf", "format=nv12,hwupload",
			"-frames:v", "1", "-c:v", encoder,
			"-f", "null", "-",
		}
	case strings.HasSuffix(encoder, "_qsv"), strings.HasSuffix(encoder, "_rkmpp"):
		args = []string{
			"-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "nullsrc=s=64x64:d=0.1",
			"-pix_fmt", "nv12",
			"-frames:v", "1", "-c:v", encoder,
			"-f", "null", "-",
		}
	default:
		args = []string{
			"-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "nullsrc=s=64x64:d=0.1",
			"-pix_fmt", "yuv420p",
			"-frames:v", "1", "-c:v", encoder,
			"-f", "null", "-",
		}
	}
	cmd := exec.CommandContext(tCtx, ffmpegPath, args...)
	return cmd.Run() == nil
}

func defaultCheckFile(pattern string) []string {
	if strings.ContainsAny(pattern, "*?[") {
		matches, err := filepath.Glob(pattern)
		if err != nil || len(matches) == 0 {
			return nil
		}
		sort.Strings(matches)
		return matches
	}
	if _, err := os.Stat(pattern); err == nil {
		return []string{pattern}
	}
	return nil
}

// CodecInfo mirrors Emby's /Encoding/CodecInformation/Video entry structure.
type CodecInfo struct {
	Name                  string   `json:"Name"`
	CodecType             string   `json:"CodecType"` // VideoEncoder / VideoDecoder
	ShortName             string   `json:"ShortName"`
	VideoMediaType        string   `json:"VideoMediaType"` // h264 / hevc
	Direction             string   `json:"Direction"`      // Encoder / Decoder
	FrameworkCodec        string   `json:"FrameworkCodec"`
	IsHardwareCodec       bool     `json:"IsHardwareCodec"`
	SecondaryFramework    string   `json:"SecondaryFramework,omitempty"` // VideoToolbox / NVENC / QSV / VAAPI / AMF
	TonemapFilter         string   `json:"TonemapFilter,omitempty"`
	SupportedColorFormats []string `json:"SupportedColorFormats,omitempty"`
	MinWidth              int      `json:"MinWidth,omitempty"`
	MaxWidth              int      `json:"MaxWidth,omitempty"`
	MinHeight             int      `json:"MinHeight,omitempty"`
	MaxHeight             int      `json:"MaxHeight,omitempty"`
	IsEnabledByDefault    bool     `json:"IsEnabledByDefault"`
}

// HWCapabilities summarizes detected FFmpeg hardware acceleration and encoder capabilities.
type HWCapabilities struct {
	FFmpegAvailable      bool            `json:"FFmpegAvailable"`
	Platform             string          `json:"Platform"`
	AvailableHWAccels    []string        `json:"AvailableHWAccels"`
	AvailableEncoders    map[string]bool `json:"AvailableEncoders"`
	Filters              map[string]bool `json:"Filters,omitempty"`
	PreferredHWAccel     string          `json:"PreferredHWAccel"`
	PreferredH264Encoder string          `json:"PreferredH264Encoder"`
	PreferredHEVCEncoder string          `json:"PreferredHEVCEncoder"`
	PreferredAV1Encoder  string          `json:"PreferredAV1Encoder,omitempty"`
	VAAPIDevice          string          `json:"VAAPIDevice,omitempty"`
	DoviStripBSF         string          `json:"DoviStripBSF,omitempty"`
	Codecs               []CodecInfo     `json:"Codecs"`
	ProbedAt             time.Time       `json:"ProbedAt"`
}

// HasFilter reports whether the named FFmpeg video/tonemap filter is available.
func (c *HWCapabilities) HasFilter(name string) bool {
	if c == nil || len(c.Filters) == 0 {
		return false
	}
	return c.Filters[strings.ToLower(strings.TrimSpace(name))]
}

// SoftwareOnlyCapabilities returns a software-only HWCapabilities (libx264 / libx265 / libsvtav1)
// used as a safe fallback when hardware encoders are unavailable or fail at runtime.
func SoftwareOnlyCapabilities() *HWCapabilities {
	caps := BuildHWCapabilities(nil, map[string]bool{"libx264": true, "libx265": true, "libsvtav1": true}, runtime.GOOS)
	caps.FFmpegAvailable = true
	return caps
}

// SelectVideoEncoder chooses the best available encoder for the requested target codec ("h264", "hevc", or "av1").
func (c *HWCapabilities) SelectVideoEncoder(targetCodec string) string {
	switch strings.ToLower(strings.TrimSpace(targetCodec)) {
	case "hevc", "h265":
		if c != nil && c.PreferredHEVCEncoder != "" {
			return c.PreferredHEVCEncoder
		}
		return "libx265"
	case "av1", "av01":
		if c != nil && c.PreferredAV1Encoder != "" {
			return c.PreferredAV1Encoder
		}
		return "libsvtav1"
	default:
		if c != nil && c.PreferredH264Encoder != "" {
			return c.PreferredH264Encoder
		}
		return "libx264"
	}
}

// TonemapFilterForEncoder returns the HDR-to-SDR tonemap filter chain for the selected encoder.
func (c *HWCapabilities) TonemapFilterForEncoder(encoder string) string {
	if c != nil {
		for _, ci := range c.Codecs {
			if strings.EqualFold(ci.ShortName, encoder) && strings.TrimSpace(ci.TonemapFilter) != "" {
				return ci.TonemapFilter
			}
		}
	}
	return "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p"
}

func normalizeHWModeBackend(rawMode string) (accel, suffix string, explicit bool) {
	switch strings.ToLower(strings.TrimSpace(rawMode)) {
	case "vaapi":
		return "vaapi", "_vaapi", true
	case "qsv":
		return "qsv", "_qsv", true
	case "nvenc", "cuda", "nvdec":
		return "cuda", "_nvenc", true
	case "videotoolbox", "vt":
		return "videotoolbox", "_videotoolbox", true
	case "amf", "d3d11va", "dxva2":
		return "d3d11va", "_amf", true
	case "rkmpp":
		return "rkmpp", "_rkmpp", true
	default:
		return "", "", false
	}
}

// WithPreferredMode returns a cloned HWCapabilities that prioritizes the explicitly requested
// hardware acceleration backend (vaapi, qsv, nvenc, videotoolbox, amf, rkmpp) when available.
// If mode is empty/auto or the requested backend is unavailable, it returns c unchanged.
func (c *HWCapabilities) WithPreferredMode(mode string) *HWCapabilities {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "none", "off", "disabled", "0", "false", "software":
		return SoftwareOnlyCapabilities()
	}
	if c == nil {
		return nil
	}
	targetAccel, suffix, explicit := normalizeHWModeBackend(mode)
	if !explicit {
		return c
	}

	var matchH264, matchHEVC, matchAV1 string
	for _, ci := range c.Codecs {
		if !ci.IsHardwareCodec {
			continue
		}
		sn := strings.ToLower(strings.TrimSpace(ci.ShortName))
		if !strings.HasSuffix(sn, suffix) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(ci.VideoMediaType)) {
		case "h264":
			if matchH264 == "" {
				matchH264 = ci.ShortName
			}
		case "hevc", "h265":
			if matchHEVC == "" {
				matchHEVC = ci.ShortName
			}
		case "av1", "av01":
			if matchAV1 == "" {
				matchAV1 = ci.ShortName
			}
		}
	}
	// Fallback to AvailableEncoders if Codecs was not populated (e.g., synthetic caps in tests).
	if matchH264 == "" && c.AvailableEncoders["h264"+suffix] {
		matchH264 = "h264" + suffix
	}
	if matchHEVC == "" && c.AvailableEncoders["hevc"+suffix] {
		matchHEVC = "hevc" + suffix
	}
	if matchAV1 == "" && c.AvailableEncoders["av1"+suffix] {
		matchAV1 = "av1" + suffix
	}

	if matchH264 == "" && matchHEVC == "" && matchAV1 == "" {
		return c
	}

	clone := *c
	clone.PreferredHWAccel = targetAccel
	if matchH264 != "" {
		clone.PreferredH264Encoder = matchH264
	} else {
		clone.PreferredH264Encoder = "libx264"
	}
	if matchHEVC != "" {
		clone.PreferredHEVCEncoder = matchHEVC
	} else {
		clone.PreferredHEVCEncoder = "libx265"
	}
	if matchAV1 != "" {
		clone.PreferredAV1Encoder = matchAV1
	} else {
		clone.PreferredAV1Encoder = "libsvtav1"
	}

	if len(c.Codecs) > 0 {
		reordered := make([]CodecInfo, 0, len(c.Codecs))
		for _, ci := range c.Codecs {
			if ci.IsHardwareCodec && strings.HasSuffix(strings.ToLower(strings.TrimSpace(ci.ShortName)), suffix) {
				reordered = append(reordered, ci)
			}
		}
		for _, ci := range c.Codecs {
			if !(ci.IsHardwareCodec && strings.HasSuffix(strings.ToLower(strings.TrimSpace(ci.ShortName)), suffix)) {
				reordered = append(reordered, ci)
			}
		}
		clone.Codecs = reordered
	}
	return &clone
}

// HardwareDetector probes and caches local FFmpeg hardware acceleration capabilities.
type HardwareDetector struct {
	ffmpegPath string
	mu         sync.RWMutex
	cached     *HWCapabilities
}

// NewHardwareDetector creates a detector using the given ffmpeg executable path.
func NewHardwareDetector(ffmpegPath string) *HardwareDetector {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	return &HardwareDetector{ffmpegPath: ffmpegPath}
}

// Detect returns cached hardware capabilities, probing FFmpeg on first call.
// Transient errors or caller context cancellation are not permanently cached.
func (d *HardwareDetector) Detect(ctx context.Context) *HWCapabilities {
	d.mu.RLock()
	if d.cached != nil {
		caps := d.cached
		d.mu.RUnlock()
		return caps
	}
	d.mu.RUnlock()

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cached != nil {
		return d.cached
	}
	caps := ProbeHardware(context.WithoutCancel(ctx), d.ffmpegPath)
	if caps != nil && caps.FFmpegAvailable {
		d.cached = caps
	}
	return caps
}

// SetCapabilities injects capabilities directly (useful for tests or manual overrides).
func (d *HardwareDetector) SetCapabilities(caps *HWCapabilities) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cached = caps
}

var probeStepTimeout = 3 * time.Second

// ProbeHardware runs `ffmpeg -hwaccels`, `ffmpeg -encoders`, and `ffmpeg -filters` to detect available acceleration.
func ProbeHardware(ctx context.Context, ffmpegPath string) *HWCapabilities {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}

	runStep := func(args ...string) (string, error) {
		stepCtx, cancel := context.WithTimeout(ctx, probeStepTimeout)
		defer cancel()
		return runFFmpegOutput(stepCtx, ffmpegPath, args...)
	}

	hwOut, err1 := runStep("-hide_banner", "-hwaccels")
	encOut, err2 := runStep("-hide_banner", "-encoders")

	if err1 != nil && err2 != nil {
		caps := BuildHWCapabilities(nil, nil, runtime.GOOS)
		caps.FFmpegAvailable = false
		return caps
	}

	var filters map[string]bool
	if fltOut, err3 := runStep("-hide_banner", "-filters"); err3 == nil {
		filters = ParseFilters(fltOut)
	}

	accels := ParseHWAccels(hwOut)
	encoders := ParseEncoders(encOut)
	caps := BuildHWCapabilities(accels, encoders, runtime.GOOS)

	// Verify candidate hardware encoders with a 1-frame 64x64 nullsrc self-check so broken
	// GPU drivers downgrade immediately at probe time instead of crashing every first playback.
	// Each encoder probe receives an independent timeout budget so one hanging driver cannot
	// exhaust the deadline for subsequent healthy encoders or BSF probes.
	if probeEncoderFn != nil {
		var failedHW []string
		for _, ci := range caps.Codecs {
			if !ci.IsHardwareCodec {
				continue
			}
			encCtx, encCancel := context.WithTimeout(ctx, probeStepTimeout)
			ok := probeEncoderFn(encCtx, ffmpegPath, ci.ShortName, caps.VAAPIDevice)
			encCancel()
			if !ok {
				failedHW = append(failedHW, ci.ShortName)
			}
		}
		if len(failedHW) > 0 {
			filtered := make(map[string]bool, len(encoders))
			for k, v := range encoders {
				filtered[k] = v
			}
			for _, bad := range failedHW {
				delete(filtered, strings.ToLower(bad))
			}
			caps = BuildHWCapabilities(accels, filtered, runtime.GOOS)
		}
	}

	if len(filters) > 0 {
		caps.Filters = filters
	}
	caps.DoviStripBSF = probeDoviStripBSF(ctx, ffmpegPath)
	caps.FFmpegAvailable = true
	return caps
}

// ParseBitStreamFilters parses the output of `ffmpeg -hide_banner -bsfs` into a lowercase set of BSF names.
func ParseBitStreamFilters(output string) map[string]bool {
	bsfs := make(map[string]bool)
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasSuffix(line, ":") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 1 {
			bsfs[strings.ToLower(fields[0])] = true
		}
	}
	return bsfs
}

func probeDoviStripBSF(ctx context.Context, ffmpegPath string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	bsfCtx, bsfCancel := context.WithTimeout(ctx, probeStepTimeout)
	bsfOut, err := runFFmpegOutput(bsfCtx, ffmpegPath, "-hide_banner", "-bsfs")
	bsfCancel()
	if err != nil {
		return ""
	}
	bsfs := ParseBitStreamFilters(bsfOut)
	if bsfs["dovi_rpu"] {
		return "dovi_rpu=strip=1"
	}
	if bsfs["hevc_metadata"] {
		helpCtx, helpCancel := context.WithTimeout(ctx, probeStepTimeout)
		helpOut, helpErr := runFFmpegOutput(helpCtx, ffmpegPath, "-hide_banner", "-h", "bsf=hevc_metadata")
		helpCancel()
		if helpErr == nil && strings.Contains(strings.ToLower(helpOut), "remove_dovi") {
			return "hevc_metadata=remove_dovi=1"
		}
	}
	return ""
}

func runFFmpegOutput(ctx context.Context, ffmpegPath string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

// ParseHWAccels parses the output of `ffmpeg -hwaccels`.
func ParseHWAccels(output string) []string {
	var accels []string
	seen := make(map[string]struct{})
	inList := false
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "hardware acceleration methods") {
			inList = true
			continue
		}
		if !inList {
			continue
		}
		if _, ok := seen[lower]; ok {
			continue
		}
		seen[lower] = struct{}{}
		accels = append(accels, lower)
	}
	return accels
}

// ParseEncoders parses the output of `ffmpeg -encoders` and returns a set of encoder names.
func ParseEncoders(output string) map[string]bool {
	encoders := make(map[string]bool)
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if len(line) < 8 {
			continue
		}
		// FFmpeg encoder lines start with 6 flag chars, e.g. " V..... libx264 ..."
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		flags := fields[0]
		if len(flags) != 6 {
			continue
		}
		// First flag is V (video), A (audio), or S (subtitle)
		if flags[0] != 'V' && flags[0] != 'A' && flags[0] != 'S' {
			continue
		}
		name := strings.ToLower(fields[1])
		encoders[name] = true
	}
	return encoders
}

var trackedFFmpegFilters = map[string]bool{
	"libplacebo":     true,
	"tonemap_vaapi":  true,
	"vpp_qsv":        true,
	"tonemap_cuda":   true,
	"tonemap_opencl": true,
	"zscale":         true,
	"tonemap":        true,
	"scale_vaapi":    true,
	"scale_qsv":      true,
	"scale_cuda":     true,
	"scale_rkrga":    true,
}

// ParseFilters parses the output of `ffmpeg -hide_banner -filters` and returns
// the subset of tracked hardware/tonemap/scale filters that are available.
func ParseFilters(output string) map[string]bool {
	filters := make(map[string]bool)
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if len(line) < 6 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		flags := fields[0]
		if len(flags) != 3 || !strings.Contains(fields[2], "->") {
			continue
		}
		name := strings.ToLower(fields[1])
		if trackedFFmpegFilters[name] {
			filters[name] = true
		}
	}
	return filters
}

type hwCandidate struct {
	accel     string
	framework string
	h264Enc   string
	hevcEnc   string
	av1Enc    string
	tonemap   string
	onlyOS    string // optional GOOS filter
}

var hwCandidates = []hwCandidate{
	{
		accel:     "videotoolbox",
		framework: "VideoToolbox",
		h264Enc:   "h264_videotoolbox",
		hevcEnc:   "hevc_videotoolbox",
		tonemap:   "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p",
		onlyOS:    "darwin",
	},
	{
		accel:     "cuda",
		framework: "NVENC",
		h264Enc:   "h264_nvenc",
		hevcEnc:   "hevc_nvenc",
		av1Enc:    "av1_nvenc",
		tonemap:   "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p",
	},
	{
		accel:     "qsv",
		framework: "QSV",
		h264Enc:   "h264_qsv",
		hevcEnc:   "hevc_qsv",
		av1Enc:    "av1_qsv",
		tonemap:   "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=nv12",
	},
	{
		accel:     "vaapi",
		framework: "VAAPI",
		h264Enc:   "h264_vaapi",
		hevcEnc:   "hevc_vaapi",
		av1Enc:    "av1_vaapi",
		tonemap:   "tonemap_vaapi=format=nv12:matrix=bt709:primaries=bt709:transfer=bt709",
	},
	{
		accel:     "rkmpp",
		framework: "RKMPP",
		h264Enc:   "h264_rkmpp",
		hevcEnc:   "hevc_rkmpp",
		tonemap:   "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=nv12",
		onlyOS:    "linux",
	},
	{
		accel:     "d3d11va",
		framework: "AMF",
		h264Enc:   "h264_amf",
		hevcEnc:   "hevc_amf",
		av1Enc:    "av1_amf",
		tonemap:   "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p",
		onlyOS:    "windows",
	},
}

// BuildHWCapabilities constructs HWCapabilities and Emby CodecInfo entries from parsed FFmpeg outputs.
func BuildHWCapabilities(accels []string, encoders map[string]bool, goos string) *HWCapabilities {
	if encoders == nil {
		encoders = map[string]bool{}
	}
	accelSet := make(map[string]bool, len(accels))
	for _, a := range accels {
		accelSet[strings.ToLower(a)] = true
	}

	caps := &HWCapabilities{
		Platform:             goos,
		AvailableHWAccels:    accels,
		AvailableEncoders:    encoders,
		PreferredH264Encoder: "libx264",
		PreferredHEVCEncoder: "libx265",
		ProbedAt:             time.Now().UTC(),
	}
	if caps.AvailableHWAccels == nil {
		caps.AvailableHWAccels = []string{}
	}

	type av1Candidate struct {
		accel   string
		encoder string
	}
	var hwAV1Candidates []av1Candidate

	// Register hardware encoders in priority order
	for _, cand := range hwCandidates {
		if cand.onlyOS != "" && cand.onlyOS != goos {
			continue
		}
		if goos == "linux" {
			switch cand.accel {
			case "vaapi", "qsv":
				nodes := checkFileFn("/dev/dri/renderD*")
				if len(nodes) == 0 {
					continue
				}
				if caps.VAAPIDevice == "" {
					caps.VAAPIDevice = nodes[0]
				}
			case "cuda":
				if len(checkFileFn("/dev/nvidia0")) == 0 && len(checkFileFn("/dev/nvidiactl")) == 0 {
					continue
				}
			case "rkmpp":
				if len(checkFileFn("/dev/mpp_service")) == 0 && len(checkFileFn("/dev/rga")) == 0 {
					continue
				}
			}
		}
		hasAccel := accelSet[cand.accel] ||
			(cand.accel == "cuda" && accelSet["nvdec"]) ||
			(cand.accel == "rkmpp" && accelSet["drm"]) ||
			(cand.framework == "AMF" && (accelSet["amf"] || accelSet["dxva2"]))
		hasH264 := encoders[cand.h264Enc]
		hasHEVC := encoders[cand.hevcEnc]
		hasAV1 := cand.av1Enc != "" && encoders[cand.av1Enc]

		// Require encoder to exist; for videotoolbox/nvenc/qsv/vaapi also accept if encoder is present when accel matches
		if hasH264 && (hasAccel || len(accels) == 0) {
			if caps.PreferredHWAccel == "" {
				caps.PreferredHWAccel = cand.accel
			}
			if caps.PreferredH264Encoder == "libx264" {
				caps.PreferredH264Encoder = cand.h264Enc
			}
			caps.Codecs = append(caps.Codecs, CodecInfo{
				Name:                  cand.framework + " H.264",
				CodecType:             "VideoEncoder",
				ShortName:             cand.h264Enc,
				VideoMediaType:        "h264",
				Direction:             "Encoder",
				FrameworkCodec:        cand.h264Enc,
				IsHardwareCodec:       true,
				SecondaryFramework:    cand.framework,
				TonemapFilter:         cand.tonemap,
				SupportedColorFormats: []string{"nv12", "yuv420p"},
				MinWidth:              64,
				MaxWidth:              4096,
				MinHeight:             64,
				MaxHeight:             2160,
				IsEnabledByDefault:    true,
			})
		}
		if hasHEVC && (hasAccel || len(accels) == 0) {
			if caps.PreferredHWAccel == "" {
				caps.PreferredHWAccel = cand.accel
			}
			if caps.PreferredHEVCEncoder == "libx265" {
				caps.PreferredHEVCEncoder = cand.hevcEnc
			}
			caps.Codecs = append(caps.Codecs, CodecInfo{
				Name:                  cand.framework + " H.265 (HEVC)",
				CodecType:             "VideoEncoder",
				ShortName:             cand.hevcEnc,
				VideoMediaType:        "hevc",
				Direction:             "Encoder",
				FrameworkCodec:        cand.hevcEnc,
				IsHardwareCodec:       true,
				SecondaryFramework:    cand.framework,
				TonemapFilter:         cand.tonemap,
				SupportedColorFormats: []string{"nv12", "p010le", "yuv420p"},
				MinWidth:              64,
				MaxWidth:              7680,
				MinHeight:             64,
				MaxHeight:             4320,
				IsEnabledByDefault:    true,
			})
		}
		if hasAV1 && (hasAccel || len(accels) == 0) {
			if caps.PreferredHWAccel == "" {
				caps.PreferredHWAccel = cand.accel
			}
			hwAV1Candidates = append(hwAV1Candidates, av1Candidate{
				accel:   cand.accel,
				encoder: cand.av1Enc,
			})
			caps.Codecs = append(caps.Codecs, CodecInfo{
				Name:                  cand.framework + " AV1",
				CodecType:             "VideoEncoder",
				ShortName:             cand.av1Enc,
				VideoMediaType:        "av1",
				Direction:             "Encoder",
				FrameworkCodec:        cand.av1Enc,
				IsHardwareCodec:       true,
				SecondaryFramework:    cand.framework,
				TonemapFilter:         cand.tonemap,
				SupportedColorFormats: []string{"nv12", "p010le", "yuv420p"},
				MinWidth:              64,
				MaxWidth:              7680,
				MinHeight:             64,
				MaxHeight:             4320,
				IsEnabledByDefault:    true,
			})
		}
	}

	// Select PreferredAV1Encoder: prioritize HW AV1 matching active PreferredHWAccel -> libsvtav1.
	for _, c := range hwAV1Candidates {
		if c.accel == caps.PreferredHWAccel {
			caps.PreferredAV1Encoder = c.encoder
			break
		}
	}
	if caps.PreferredAV1Encoder == "" && len(hwAV1Candidates) > 0 && caps.PreferredHWAccel == "" {
		caps.PreferredAV1Encoder = hwAV1Candidates[0].encoder
	}
	if caps.PreferredAV1Encoder == "" && (len(encoders) == 0 || encoders["libsvtav1"]) {
		caps.PreferredAV1Encoder = "libsvtav1"
	}

	// Always register software fallback encoders (libx264 / libx265 / libsvtav1)
	if len(encoders) == 0 || encoders["libx264"] {
		caps.Codecs = append(caps.Codecs, CodecInfo{
			Name:                  "x264 Software",
			CodecType:             "VideoEncoder",
			ShortName:             "libx264",
			VideoMediaType:        "h264",
			Direction:             "Encoder",
			FrameworkCodec:        "libx264",
			IsHardwareCodec:       false,
			TonemapFilter:         "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p",
			SupportedColorFormats: []string{"yuv420p"},
			MinWidth:              64,
			MaxWidth:              4096,
			MinHeight:             64,
			MaxHeight:             2160,
			IsEnabledByDefault:    true,
		})
	}
	if len(encoders) == 0 || encoders["libx265"] {
		caps.Codecs = append(caps.Codecs, CodecInfo{
			Name:                  "x265 Software",
			CodecType:             "VideoEncoder",
			ShortName:             "libx265",
			VideoMediaType:        "hevc",
			Direction:             "Encoder",
			FrameworkCodec:        "libx265",
			IsHardwareCodec:       false,
			TonemapFilter:         "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p",
			SupportedColorFormats: []string{"yuv420p", "yuv420p10le"},
			MinWidth:              64,
			MaxWidth:              7680,
			MinHeight:             64,
			MaxHeight:             4320,
			IsEnabledByDefault:    false,
		})
	}
	if len(encoders) == 0 || encoders["libsvtav1"] {
		caps.Codecs = append(caps.Codecs, CodecInfo{
			Name:                  "SVT-AV1 Software",
			CodecType:             "VideoEncoder",
			ShortName:             "libsvtav1",
			VideoMediaType:        "av1",
			Direction:             "Encoder",
			FrameworkCodec:        "libsvtav1",
			IsHardwareCodec:       false,
			TonemapFilter:         "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=yuv420p",
			SupportedColorFormats: []string{"yuv420p", "yuv420p10le"},
			MinWidth:              64,
			MaxWidth:              7680,
			MinHeight:             64,
			MaxHeight:             4320,
			IsEnabledByDefault:    false,
		})
	}

	return caps
}
