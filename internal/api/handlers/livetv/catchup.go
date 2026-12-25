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

const (
	defaultCatchupDays = 7
	maxCatchupDuration = 24 * time.Hour
)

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

type catchupCandidate struct {
	ch              *ChannelInfo
	catchupURL      string
	allowPrivateLAN bool
}

func isCatchupTranscodeRequested(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	v := strings.TrimSpace(r.URL.Query().Get("catchup"))
	return v == "1" || strings.EqualFold(v, "true")
}

func (h *Handler) parseAndValidateCatchupRequest(r *http.Request, ch *ChannelInfo) (catchupURL string, start, end, now time.Time, allowPrivateLAN bool, errMsg string) {
	if strings.TrimSpace(ch.Catchup) == "" && strings.TrimSpace(ch.CatchupSource) == "" {
		return "", time.Time{}, time.Time{}, time.Time{}, false, "catchup is not enabled for this channel"
	}

	q := r.URL.Query()
	rawStart := strings.TrimSpace(q.Get("start"))
	if rawStart == "" {
		return "", time.Time{}, time.Time{}, time.Time{}, false, "start parameter is required"
	}
	var err error
	start, err = parseCatchupTimestamp(rawStart)
	if err != nil {
		return "", time.Time{}, time.Time{}, time.Time{}, false, fmt.Sprintf("invalid start parameter: %v", err)
	}

	now = h.nowUTC()
	if rawEnd := strings.TrimSpace(q.Get("end")); rawEnd != "" {
		end, err = parseCatchupTimestamp(rawEnd)
		if err != nil {
			return "", time.Time{}, time.Time{}, time.Time{}, false, fmt.Sprintf("invalid end parameter: %v", err)
		}
	} else {
		end = now
	}
	if !end.After(start) {
		return "", time.Time{}, time.Time{}, time.Time{}, false, "end must be after start"
	}
	if end.After(now.Add(5 * time.Minute)) {
		return "", time.Time{}, time.Time{}, time.Time{}, false, "catchup end time cannot be in the future"
	}
	if end.Sub(start) > maxCatchupDuration {
		return "", time.Time{}, time.Time{}, time.Time{}, false, "catchup duration cannot exceed 24 hours"
	}

	catchupDays := ch.CatchupDays
	if catchupDays <= 0 {
		catchupDays = defaultCatchupDays
	}
	earliest := now.Add(-time.Duration(catchupDays) * 24 * time.Hour)
	if start.Before(earliest) {
		return "", time.Time{}, time.Time{}, time.Time{}, false, fmt.Sprintf("requested catchup start is older than %d-day retention window", catchupDays)
	}
	if start.After(now.Add(5 * time.Minute)) {
		return "", time.Time{}, time.Time{}, time.Time{}, false, "catchup start time cannot be in the future"
	}

	catchupURL, err = BuildCatchupURL(ch, start, end, now)
	if err != nil {
		return "", time.Time{}, time.Time{}, time.Time{}, false, err.Error()
	}

	allowPrivateLAN = h.channelAllowsPrivateLANForChannel(ch)
	if err := h.validateStreamURL(catchupURL, allowPrivateLAN); err != nil {
		slog.Warn("livetv: unsafe catchup stream url", "channel_id", ch.Id, "host", redactStreamURLHost(catchupURL))
		return "", time.Time{}, time.Time{}, time.Time{}, false, "unsafe catchup stream url"
	}
	return catchupURL, start, end, now, allowPrivateLAN, ""
}

func (h *Handler) catchupCandidates(ch *ChannelInfo, primaryURL string, primaryAllowLAN bool, start, end, now time.Time) []catchupCandidate {
	cands := []catchupCandidate{{
		ch:              ch,
		catchupURL:      primaryURL,
		allowPrivateLAN: primaryAllowLAN,
	}}
	for _, alt := range h.findAlternateTunerChannels(ch) {
		if strings.TrimSpace(alt.Catchup) == "" && strings.TrimSpace(alt.CatchupSource) == "" {
			continue
		}
		altCopy := alt
		altURL, err := BuildCatchupURL(&altCopy, start, end, now)
		if err != nil {
			continue
		}
		altAllowLAN := h.channelAllowsPrivateLANForChannel(&altCopy)
		if h.validateStreamURL(altURL, altAllowLAN) != nil {
			continue
		}
		cands = append(cands, catchupCandidate{
			ch:              &altCopy,
			catchupURL:      altURL,
			allowPrivateLAN: altAllowLAN,
		})
	}
	return cands
}

func (h *Handler) buildCatchupTranscodeParams(r *http.Request, ch *ChannelInfo, catchupURL string, start, end time.Time, allowPrivateLAN bool) (transcode.SessionParams, url.Values) {
	params, childQ := h.buildChannelTranscodeParams(r, ch)
	params.ItemID = "livetv-catchup-" + ch.Id
	params.InputPath = catchupURL
	params.DisallowPrivateLAN = !allowPrivateLAN
	params.IsLive = false
	if dur := end.Sub(start).Seconds(); dur > 0 {
		params.DurationSec = dur
	}
	childQ.Set("catchup", "1")
	childQ.Set("start", strconv.FormatInt(start.UTC().Unix(), 10))
	childQ.Set("end", strconv.FormatInt(end.UTC().Unix(), 10))
	return params, childQ
}

func (h *Handler) prepareCatchupTranscodeSession(w http.ResponseWriter, r *http.Request, ch *ChannelInfo, catchupURL string, start, end, now time.Time, allowPrivateLAN bool) (*ChannelInfo, transcode.SessionParams, url.Values, func(), bool) {
	if r != nil && r.Method == http.MethodHead {
		params, childQ := h.buildCatchupTranscodeParams(r, ch, catchupURL, start, end, allowPrivateLAN)
		return ch, params, childQ, func() {}, true
	}
	leaseTTL := h.leaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLiveStreamLeaseTTL
	}
	cands := h.catchupCandidates(ch, catchupURL, allowPrivateLAN, start, end, now)
	for _, cand := range cands {
		params, childQ := h.buildCatchupTranscodeParams(r, cand.ch, cand.catchupURL, start, end, cand.allowPrivateLAN)
		sessKey := transcode.SessionKey(params)
		releaseSlot := func() {}
		if slotUID, globalLimit, userLimit := h.streamLimitsForRequest(r, params.UserID); globalLimit > 0 || userLimit > 0 {
			rel, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser(sessKey, slotUID, globalLimit, userLimit)
			if !allowed {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return nil, transcode.SessionParams{}, nil, nil, false
			}
			releaseSlot = rel
		}
		if _, acquired := h.tryAcquireTunerLease(cand.ch.TunerHostId, "catchup-transcode:"+sessKey, leaseTTL, false); acquired {
			h.transcodeMgr.TouchSession(sessKey)
			return cand.ch, params, childQ, releaseSlot, true
		}
		releaseSlot()
	}
	httpx.Error(w, http.StatusTooManyRequests, "all tuner slots are currently in use")
	return nil, transcode.SessionParams{}, nil, nil, false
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

	catchupURL, start, end, now, allowPrivateLAN, errMsg := h.parseAndValidateCatchupRequest(r, ch)
	if errMsg != "" {
		httpx.Error(w, http.StatusBadRequest, errMsg)
		return
	}

	if isTranscodeRequested(r) {
		h.handleCatchupTranscode(w, r, ch, catchupURL, start, end, now, allowPrivateLAN)
		return
	}

	var streamUID string
	if callerID, _, hasAuth := h.callerAuthInfo(r); hasAuth && callerID != "" {
		streamUID = guid.Normalize(callerID)
	}
	streamTH := h.callerStreamTokenHash(r)
	sessionIAT := now.Unix()
	leaseTTL := h.leaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLiveStreamLeaseTTL
	}

	// Enforce TunerCount across active LiveTV streams and DVR recordings.
	// Only fail over to alternate channels that have valid catchup config and URL.
	// For HLS catchup URLs, acquire a sliding TTL "hls:" tuner lease matching signed sub-target refreshes.
	releaseTuner := func() {}
	var promoteTunerLease func() bool
	if r.Method != http.MethodHead {
		cands := h.catchupCandidates(ch, catchupURL, allowPrivateLAN, start, end, now)
		acquired := false
		for _, cand := range cands {
			if isHLSStreamURLForHub(cand.catchupURL) {
				hlsKey := "hls:" + cand.ch.Id + ":" + streamUID + ":" + strconv.FormatInt(sessionIAT, 10)
				if _, ok := h.tryAcquireTunerLease(cand.ch.TunerHostId, hlsKey, leaseTTL, false); ok {
					ch = cand.ch
					catchupURL = cand.catchupURL
					allowPrivateLAN = cand.allowPrivateLAN
					releaseTuner = func() {}
					promoteTunerLease = nil
					acquired = true
					break
				}
			} else {
				leaseID := "catchup:" + cand.ch.Id + ":" + guid.New()
				if rel, ok := h.tryAcquireTunerLease(cand.ch.TunerHostId, leaseID, 0, false); ok {
					ch = cand.ch
					catchupURL = cand.catchupURL
					allowPrivateLAN = cand.allowPrivateLAN
					releaseTuner = rel
					tunerHostID := cand.ch.TunerHostId
					candChID := cand.ch.Id
					syncLeaseKey := leaseID
					promoteTunerLease = func() bool {
						hlsKey := "hls:" + candChID + ":" + streamUID + ":" + strconv.FormatInt(sessionIAT, 10)
						if !h.promoteTunerLeaseToTTL(tunerHostID, syncLeaseKey, hlsKey, leaseTTL) {
							return false
						}
						releaseTuner = func() {}
						return true
					}
					acquired = true
					break
				}
			}
		}
		if !acquired {
			httpx.Error(w, http.StatusTooManyRequests, "all tuner slots are currently in use")
			return
		}
	}
	defer func() { releaseTuner() }()

	h.proxyDirectCatchupStream(w, r, ch.Id, catchupURL, allowPrivateLAN, sessionIAT, streamUID, streamTH, promoteTunerLease)
}

func (h *Handler) handleCatchupTranscode(w http.ResponseWriter, r *http.Request, ch *ChannelInfo, catchupURL string, start, end, now time.Time, allowPrivateLAN bool) {
	if isAudioOnlyLiveRequest(r) {
		if !h.canCallerTranscodeAudio(r) {
			httpx.Error(w, http.StatusForbidden, "Audio transcoding is disabled for this user")
			return
		}
	} else {
		if !h.canCallerTranscodeVideo(r) {
			httpx.Error(w, http.StatusForbidden, "Video transcoding is disabled for this user")
			return
		}
		if !h.canCallerTranscodeAudio(r) && isExplicitAudioTranscodeRequest(r) {
			httpx.Error(w, http.StatusForbidden, "Audio transcoding is disabled for this user")
			return
		}
	}
	if h.transcodeMgr == nil {
		httpx.Error(w, http.StatusNotFound, "transcoding is not available")
		return
	}

	resolvedCh, params, childQ, releaseSlot, ok := h.prepareCatchupTranscodeSession(w, r, ch, catchupURL, start, end, now, allowPrivateLAN)
	if !ok {
		return
	}
	defer releaseSlot()

	h.serveTranscodedChannelHLSMasterWithParams(w, r, resolvedCh, params, childQ, true)
}

func (h *Handler) proxyDirectCatchupStream(w http.ResponseWriter, r *http.Request, channelID, catchupURL string, allowPrivateLAN bool, sessionIAT int64, streamUID, streamTH string, promoteTunerLease func() bool) {
	isHLSURL := isHLSStreamURLForHub(catchupURL)
	releaseStreamSlot := func() {}
	if r == nil || r.Method != http.MethodHead {
		if isHLSURL {
			if !h.touchOrAcquireLiveStreamLease(r, channelID, sessionIAT, streamUID) {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
		} else {
			rel, allowed := h.tryAcquireLiveStreamSlot(r, channelID)
			if !allowed {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
			releaseStreamSlot = rel
			defer func() { releaseStreamSlot() }()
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
		if r == nil || r.Method != http.MethodHead {
			if promoteTunerLease != nil {
				if !promoteTunerLease() {
					httpx.Error(w, http.StatusTooManyRequests, "all tuner slots are currently in use")
					return
				}
			}
			if !isHLSURL {
				releaseStreamSlot()
				releaseStreamSlot = func() {}
				if !h.touchOrAcquireLiveStreamLease(r, channelID, sessionIAT, streamUID) {
					httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
					return
				}
			}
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
