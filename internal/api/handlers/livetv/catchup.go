package livetv

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
)

const defaultCatchupDays = 7

var catchupPlaceholderRe = regexp.MustCompile(`\$\{([^}]+)\}`)

var catchupDateReplacer = strings.NewReplacer(
	"yyyy", "2006",
	"YYYY", "2006",
	"yy", "06",
	"YY", "06",
	"MM", "01",
	"dd", "02",
	"DD", "02",
	"HH", "15",
	"mm", "04",
	"ss", "05",
)

func formatCatchupTime(t time.Time, pattern string) string {
	mode := ""
	if idx := strings.LastIndex(pattern, ":"); idx > 0 {
		suffix := strings.ToLower(strings.TrimSpace(pattern[idx+1:]))
		if suffix == "utc" || suffix == "local" {
			mode = suffix
			pattern = pattern[:idx]
		}
	}
	switch mode {
	case "utc":
		t = t.UTC()
	case "local":
		t = t.Local()
	}
	goLayout := catchupDateReplacer.Replace(pattern)
	return t.Format(goLayout)
}

func expandCatchupTemplate(tmpl string, start, end, now time.Time) string {
	startUnix := start.UTC().Unix()
	endUnix := end.UTC().Unix()
	nowUnix := now.UTC().Unix()
	durSec := int64(end.Sub(start).Seconds())
	if durSec < 0 {
		durSec = 0
	}
	offsetSec := int64(now.Sub(start).Seconds())
	if offsetSec < 0 {
		offsetSec = 0
	}

	return catchupPlaceholderRe.ReplaceAllStringFunc(tmpl, func(match string) string {
		inner := match[2 : len(match)-1]
		switch strings.ToLower(inner) {
		case "start", "utc":
			return strconv.FormatInt(startUnix, 10)
		case "end", "utcend":
			return strconv.FormatInt(endUnix, 10)
		case "timestamp", "lutc":
			return strconv.FormatInt(nowUnix, 10)
		case "duration":
			return strconv.FormatInt(durSec, 10)
		case "offset":
			return strconv.FormatInt(offsetSec, 10)
		}
		if strings.HasPrefix(inner, "(b)") {
			return formatCatchupTime(start, inner[3:])
		}
		if strings.HasPrefix(inner, "(e)") {
			return formatCatchupTime(end, inner[3:])
		}
		if strings.HasPrefix(inner, "(bu)") {
			return formatCatchupTime(start.UTC(), inner[4:])
		}
		if strings.HasPrefix(inner, "(eu)") {
			return formatCatchupTime(end.UTC(), inner[4:])
		}
		return match
	})
}

func joinCatchupSuffix(baseURL, suffix string) string {
	if suffix == "" {
		return baseURL
	}
	if strings.HasPrefix(suffix, "?") && strings.Contains(baseURL, "?") {
		return baseURL + "&" + suffix[1:]
	}
	return baseURL + suffix
}

// BuildCatchupURL resolves the upstream catchup URL for ch given start, end, and current time.
// Supports "default", "append", and "shift" catchup modes and common IPTV placeholders.
func BuildCatchupURL(ch *ChannelInfo, start, end, now time.Time) (string, error) {
	if ch == nil {
		return "", errors.New("channel is required")
	}
	mode := strings.ToLower(strings.TrimSpace(ch.Catchup))
	source := strings.TrimSpace(ch.CatchupSource)
	streamURL := strings.TrimSpace(ch.StreamUrl)

	if mode == "" && source == "" {
		return "", errors.New("catchup is not enabled for this channel")
	}
	if mode == "" {
		if strings.HasPrefix(strings.ToLower(source), "http://") || strings.HasPrefix(strings.ToLower(source), "https://") {
			mode = "default"
		} else {
			mode = "append"
		}
	}

	switch mode {
	case "default":
		if source == "" {
			return "", errors.New("catchup-source is required for default catchup mode")
		}
		return expandCatchupTemplate(source, start, end, now), nil

	case "append":
		if streamURL == "" {
			return "", errors.New("channel stream url is required for append catchup mode")
		}
		if source == "" {
			return "", errors.New("catchup-source is required for append catchup mode")
		}
		expanded := expandCatchupTemplate(source, start, end, now)
		return joinCatchupSuffix(streamURL, expanded), nil

	case "shift":
		if source != "" {
			expanded := expandCatchupTemplate(source, start, end, now)
			lower := strings.ToLower(expanded)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				return expanded, nil
			}
			if streamURL == "" {
				return "", errors.New("channel stream url is required for shift catchup mode")
			}
			return joinCatchupSuffix(streamURL, expanded), nil
		}
		if streamURL == "" {
			return "", errors.New("channel stream url is required for shift catchup mode")
		}
		suffix := expandCatchupTemplate("?utc=${start}&lutc=${timestamp}", start, end, now)
		return joinCatchupSuffix(streamURL, suffix), nil

	default:
		return "", fmt.Errorf("unsupported catchup mode %q", ch.Catchup)
	}
}

func parseCatchupTimestamp(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
		if sec <= 0 {
			return time.Time{}, errors.New("timestamp must be positive")
		}
		return time.Unix(sec, 0).UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q: expected RFC3339 or Unix seconds", raw)
}

func (h *Handler) handleChannelCatchup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("Id")
	ch, ok := h.GetChannelByID(id)
	if !ok {
		httpx.Error(w, http.StatusNotFound, "channel not found")
		return
	}
	if ch.Disabled {
		httpx.Error(w, http.StatusForbidden, "channel is disabled")
		return
	}
	if !h.isCallerRemoteAllowed(r) {
		httpx.Error(w, http.StatusForbidden, "Remote access is disabled")
		return
	}
	if strings.TrimSpace(ch.Catchup) == "" && strings.TrimSpace(ch.CatchupSource) == "" {
		httpx.Error(w, http.StatusBadRequest, "catchup is not enabled for this channel")
		return
	}

	q := r.URL.Query()
	rawStart := strings.TrimSpace(q.Get("start"))
	if rawStart == "" {
		httpx.Error(w, http.StatusBadRequest, "start parameter is required")
		return
	}
	start, err := parseCatchupTimestamp(rawStart)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("invalid start parameter: %v", err))
		return
	}

	now := h.nowUTC()
	var end time.Time
	if rawEnd := strings.TrimSpace(q.Get("end")); rawEnd != "" {
		end, err = parseCatchupTimestamp(rawEnd)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("invalid end parameter: %v", err))
			return
		}
	} else {
		end = now
	}
	if !end.After(start) {
		httpx.Error(w, http.StatusBadRequest, "end must be after start")
		return
	}

	catchupDays := ch.CatchupDays
	if catchupDays <= 0 {
		catchupDays = defaultCatchupDays
	}
	earliest := now.Add(-time.Duration(catchupDays) * 24 * time.Hour)
	if start.Before(earliest) {
		httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("requested catchup start is older than %d-day retention window", catchupDays))
		return
	}
	if start.After(now.Add(5 * time.Minute)) {
		httpx.Error(w, http.StatusBadRequest, "catchup start time cannot be in the future")
		return
	}

	catchupURL, err := BuildCatchupURL(ch, start, end, now)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}

	allowPrivateLAN := h.channelAllowsPrivateLANForChannel(ch)
	if err := h.validateStreamURL(catchupURL, allowPrivateLAN); err != nil {
		slog.Warn("livetv: unsafe catchup stream url", "channel_id", ch.Id, "host", redactStreamURLHost(catchupURL))
		httpx.Error(w, http.StatusBadRequest, "unsafe catchup stream url")
		return
	}

	if isTranscodeRequested(r) {
		h.handleCatchupTranscode(w, r, ch, catchupURL, start, end, allowPrivateLAN)
		return
	}

	// Enforce TunerCount across active LiveTV streams and DVR recordings.
	releaseTuner := func() {}
	if r.Method != http.MethodHead {
		leaseID := "catchup:" + ch.Id + ":" + guid.New()
		resolvedCh, rel, acquired := h.acquireChannelTunerLease(ch, func(c *ChannelInfo) string {
			return leaseID
		}, 0, false)
		if !acquired {
			httpx.Error(w, http.StatusTooManyRequests, "all tuner slots are currently in use")
			return
		}
		releaseTuner = rel
		if resolvedCh != nil && resolvedCh.Id != ch.Id && (strings.TrimSpace(resolvedCh.Catchup) != "" || strings.TrimSpace(resolvedCh.CatchupSource) != "") {
			if altURL, altErr := BuildCatchupURL(resolvedCh, start, end, now); altErr == nil {
				altAllowLAN := h.channelAllowsPrivateLANForChannel(resolvedCh)
				if h.validateStreamURL(altURL, altAllowLAN) == nil {
					catchupURL = altURL
					allowPrivateLAN = altAllowLAN
					ch = resolvedCh
				}
			}
		}
	}
	defer releaseTuner()

	var streamUID string
	if callerID, _, hasAuth := h.callerAuthInfo(r); hasAuth && callerID != "" {
		streamUID = guid.Normalize(callerID)
	}
	streamTH := h.callerStreamTokenHash(r)
	h.proxyDirectCatchupStream(w, r, ch.Id, catchupURL, allowPrivateLAN, now.Unix(), streamUID, streamTH)
}

func (h *Handler) handleCatchupTranscode(w http.ResponseWriter, r *http.Request, ch *ChannelInfo, catchupURL string, start, end time.Time, allowPrivateLAN bool) {
	if !h.canCallerTranscodeVideo(r) {
		httpx.Error(w, http.StatusForbidden, "Video transcoding is disabled for this user")
		return
	}
	if h.transcodeMgr == nil {
		httpx.Error(w, http.StatusNotFound, "transcoding is not available")
		return
	}

	params, childQ := h.buildChannelTranscodeParams(r, ch)
	params.ItemID = "livetv-catchup-" + ch.Id
	params.InputPath = catchupURL
	params.DisallowPrivateLAN = !allowPrivateLAN
	if dur := end.Sub(start).Seconds(); dur > 0 {
		params.DurationSec = dur
	}

	sessKey := transcode.SessionKey(params)
	releaseSlot := func() {}
	if h.cfg != nil {
		if limit := h.cfg.Snapshot().SimultaneousStreamLimit; limit > 0 {
			rel, allowed := h.transcodeMgr.TryAcquireStreamSlot(limit, sessKey)
			if !allowed {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
			releaseSlot = rel
		}
	}
	defer releaseSlot()

	leaseTTL := h.leaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLiveStreamLeaseTTL
	}
	if _, _, acquired := h.acquireChannelTunerLease(ch, func(_ *ChannelInfo) string {
		return "catchup-transcode:" + sessKey
	}, leaseTTL, false); !acquired {
		httpx.Error(w, http.StatusTooManyRequests, "all tuner slots are currently in use")
		return
	}

	h.transcodeMgr.TouchSession(sessKey)
	h.serveTranscodedChannelHLSMasterWithParams(w, ch, params, childQ, true)
}

func (h *Handler) proxyDirectCatchupStream(w http.ResponseWriter, r *http.Request, channelID, catchupURL string, allowPrivateLAN bool, sessionIAT int64, streamUID, streamTH string) {
	if r == nil || r.Method != http.MethodHead {
		if isHLSStreamURLForHub(catchupURL) {
			if !h.touchOrAcquireLiveStreamLease(r, channelID, sessionIAT, streamUID) {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
		} else {
			releaseSlot, allowed := h.tryAcquireLiveStreamSlot(r, channelID)
			if !allowed {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
			defer releaseSlot()
		}
	}

	ua := h.channelUserAgent(channelID)
	client, closeClient := h.acquireStreamHTTPClient(allowPrivateLAN)
	defer closeClient()

	idleTimeout := defaultStreamIdleTimeout
	if h.streamHub != nil {
		idleTimeout, _ = h.streamHub.getTimings()
	}

	upCtx, cancelUp := context.WithCancel(r.Context())
	defer cancelUp()
	watchdog := newIdleWatchdog(idleTimeout, cancelUp)
	defer watchdog.Stop()

	req, err := http.NewRequestWithContext(upCtx, http.MethodGet, catchupURL, nil)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid catchup stream url")
		return
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}

	resp, err := client.Do(req)
	if err != nil {
		if r.Context().Err() != nil && !watchdog.TimedOut() {
			return
		}
		httpx.Error(w, http.StatusBadGateway, "upstream catchup stream error")
		return
	}
	defer resp.Body.Close()
	watchdog.Touch()

	if resp.StatusCode >= 400 {
		httpx.Error(w, http.StatusBadGateway, fmt.Sprintf("upstream catchup stream returned status %d", resp.StatusCode))
		return
	}

	originURL, _ := url.Parse(catchupURL)
	baseURL := req.URL
	if resp.Request != nil && resp.Request.URL != nil {
		baseURL = resp.Request.URL
	}

	ct := resp.Header.Get("Content-Type")
	bodyReader := &watchdogReader{r: resp.Body, wd: watchdog}
	br := bufio.NewReaderSize(bodyReader, streamReadChunkBytes)

	isHLSResp := isHLSPlaylistResponse(ct, baseURL)
	sniffedHLS := false
	if !isHLSResp && (r == nil || r.Method != http.MethodHead) {
		sniffed, sniffErr := sniffEXTM3UPrefix(br)
		if sniffErr != nil && !errors.Is(sniffErr, io.EOF) {
			httpx.Error(w, http.StatusBadGateway, "upstream catchup stream error")
			return
		}
		if sniffed {
			isHLSResp = true
			sniffedHLS = true
		}
	}

	if isHLSResp {
		raw, rErr := io.ReadAll(io.LimitReader(br, maxHLSPlaylistBytes+1))
		if rErr != nil {
			httpx.Error(w, http.StatusBadGateway, "upstream catchup playlist read error")
			return
		}
		if len(raw) > maxHLSPlaylistBytes {
			httpx.Error(w, http.StatusBadGateway, "upstream HLS playlist exceeds 2 MiB limit")
			return
		}
		proxyBase := computeHLSProxyBase(r, channelID)
		rewritten := h.rewriteHLSPlaylistWithSessionUserAndTH(string(raw), originURL, baseURL, channelID, proxyBase, "", allowPrivateLAN, sessionIAT, 0, streamUID, streamTH)
		safeCT := "application/vnd.apple.mpegurl"
		if !sniffedHLS {
			safeCT = sanitizeLiveTVProxyContentType(ct, "application/vnd.apple.mpegurl")
		}
		w.Header().Set("Content-Type", safeCT)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Cache-Control", "no-cache, no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rewritten)
		return
	}

	safeCT := sanitizeLiveTVProxyContentType(ct, "video/mp2t")
	w.Header().Set("Content-Type", safeCT)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.WriteHeader(http.StatusOK)

	var dst io.Writer = w
	if f, ok := w.(http.Flusher); ok {
		dst = flushWriter{w: w, f: f}
	}
	_, _ = io.Copy(dst, br)
}
