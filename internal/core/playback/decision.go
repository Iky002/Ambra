package playback

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

// ErrPlaybackForbidden is returned when a non-administrator user has EnableMediaPlayback disabled.
var ErrPlaybackForbidden = errors.New("media playback is disabled for this user")

// PlayMethod enumerates the 5-tier playback decision outcomes.
type PlayMethod string

const (
	PlayMethodSTRM302      PlayMethod = "STRM302"
	PlayMethodDirectPlay   PlayMethod = "DirectPlay"
	PlayMethodClientWASM   PlayMethod = "ClientWASM"
	PlayMethodDirectStream PlayMethod = "DirectStream"
	PlayMethodTranscode    PlayMethod = "Transcode"
)

type DirectPlayProfile struct {
	Container  string `json:"Container"`
	AudioCodec string `json:"AudioCodec"`
	VideoCodec string `json:"VideoCodec"`
	Type       string `json:"Type"`
}

type ProfileCondition struct {
	Condition  string `json:"Condition"` // Equals / NotEquals / LessThanEqual / GreaterThanEqual / EqualsAny
	Property   string `json:"Property"`  // VideoBitDepth / VideoProfile / VideoLevel / VideoRangeType / AudioChannels / Width / Height
	Value      string `json:"Value"`
	IsRequired bool   `json:"IsRequired"`
}

type CodecProfile struct {
	Type            string             `json:"Type"` // Video / VideoAudio / Audio
	Codec           string             `json:"Codec"`
	Container       string             `json:"Container"`
	Conditions      []ProfileCondition `json:"Conditions"`
	ApplyConditions []ProfileCondition `json:"ApplyConditions,omitempty"`
}

type ContainerProfile struct {
	Type       string             `json:"Type"` // Video / Audio
	Container  string             `json:"Container"`
	Conditions []ProfileCondition `json:"Conditions"`
}

type SubtitleProfile struct {
	Format string `json:"Format"`
	Method string `json:"Method"` // External / Embed / Encode / Hls / Drop
}

type TranscodingProfile struct {
	Container  string `json:"Container"`
	Type       string `json:"Type"`
	VideoCodec string `json:"VideoCodec"`
	AudioCodec string `json:"AudioCodec"`
	Protocol   string `json:"Protocol"`
}

type DeviceProfile struct {
	Name                string               `json:"Name"`
	MaxStreamingBitrate int                  `json:"MaxStreamingBitrate"`
	SupportsClientWASM  bool                 `json:"SupportsClientWasm"`
	DirectPlayProfiles  []DirectPlayProfile  `json:"DirectPlayProfiles"`
	CodecProfiles       []CodecProfile       `json:"CodecProfiles"`
	ContainerProfiles   []ContainerProfile   `json:"ContainerProfiles"`
	SubtitleProfiles    []SubtitleProfile    `json:"SubtitleProfiles"`
	TranscodingProfiles []TranscodingProfile `json:"TranscodingProfiles"`
}

type PlaybackInfoRequest struct {
	UserID              string         `json:"UserId"`
	MediaSourceID       string         `json:"MediaSourceId"`
	MaxStreamingBitrate int            `json:"MaxStreamingBitrate"`
	MaxWidth            int            `json:"MaxWidth"`
	MaxHeight           int            `json:"MaxHeight"`
	StartTimeTicks      int64          `json:"StartTimeTicks"`
	AudioStreamIndex    *int           `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int           `json:"SubtitleStreamIndex"`
	EnableDirectPlay    *bool          `json:"EnableDirectPlay"`
	EnableDirectStream  *bool          `json:"EnableDirectStream"`
	EnableTranscoding   *bool          `json:"EnableTranscoding"`
	DeviceProfile       *DeviceProfile `json:"DeviceProfile"`
}

// DecisionDetail exposes the selected PlayMethod for testing/observability alongside the Emby DTO.
type DecisionDetail struct {
	MediaSourceID string
	PlayMethod    PlayMethod
	RedirectURL   string
	Reason        string
}

type Engine struct {
	repo     *sqlite.LibraryRepo
	userRepo *sqlite.UserRepo
	registry *plugins.Registry
	cfg      *config.Config
}

func New(repo *sqlite.LibraryRepo, registry *plugins.Registry, cfg *config.Config) *Engine {
	return &Engine{
		repo:     repo,
		registry: registry,
		cfg:      cfg,
	}
}

// SetUserRepo attaches a UserRepo so playback decisions honor per-user UserConfiguration
// and per-item remembered audio/subtitle stream selections.
func (e *Engine) SetUserRepo(r *sqlite.UserRepo) {
	e.userRepo = r
}

// Config returns the underlying server configuration attached to this Engine.
func (e *Engine) Config() *config.Config {
	if e == nil {
		return nil
	}
	return e.cfg
}

// ResolveStream runs registered StreamResolvers (e.g. STRM 302) against a media path.
func (e *Engine) ResolveStream(ctx context.Context, rawPath string) (*plugins.StreamResolveResult, error) {
	if e.registry == nil {
		return nil, nil
	}
	for _, r := range e.registry.StreamResolvers() {
		res, err := r.ResolveStream(ctx, rawPath)
		if err != nil {
			continue
		}
		if res != nil && res.URL != "" {
			return res, nil
		}
	}
	return nil, nil
}

// Decide evaluates the 5-tier playback strategy for all (or the requested) MediaSources of an item.
func (e *Engine) Decide(ctx context.Context, itemID string, req PlaybackInfoRequest) (*dto.PlaybackInfoResponse, []DecisionDetail, error) {
	var userCfg *dto.UserConfiguration
	var userPol *dto.UserPolicy
	var userIsAdmin bool
	var userData *sqlite.UserItemDataRecord
	if e.userRepo != nil && strings.TrimSpace(req.UserID) != "" {
		if u, uErr := e.userRepo.GetUserByID(ctx, req.UserID); uErr == nil && u != nil {
			if !u.IsAdmin && !u.Policy.IsAdministrator && !u.Policy.EnableMediaPlayback {
				return nil, nil, ErrPlaybackForbidden
			}
			cfgCopy := u.Config
			userCfg = &cfgCopy
			polCopy := u.Policy
			userPol = &polCopy
			userIsAdmin = u.IsAdmin || u.Policy.IsAdministrator
		}
	}

	itemID = guid.Normalize(itemID)
	item, err := e.repo.GetItemRecordByID(ctx, itemID)
	if err != nil {
		return nil, nil, err
	}
	sources, err := e.repo.GetMediaSourcesByItemID(ctx, itemID)
	if err != nil {
		return nil, nil, err
	}
	if len(sources) == 0 && item.Path != "" {
		sources = []sqlite.MediaSourceRecord{{
			ID:                   item.ID,
			ItemID:               item.ID,
			Name:                 item.Name,
			Path:                 item.Path,
			Protocol:             "File",
			Container:            item.Container,
			IsRemote:             item.IsStrm,
			SupportsDirectPlay:   true,
			SupportsDirectStream: true,
			SupportsTranscoding:  true,
		}}
	}

	if e.userRepo != nil && strings.TrimSpace(req.UserID) != "" {
		if ud, udErr := e.userRepo.GetUserItemData(ctx, req.UserID, item.ID); udErr == nil && ud != nil {
			userData = ud
		}
	}
	serverDefaultLang := ""
	if e.cfg != nil {
		serverDefaultLang = e.cfg.Snapshot().TMDBLanguage
	}

	sessionID := guid.New()
	var outSources []dto.MediaSourceInfo
	var details []DecisionDetail

	for _, src := range sources {
		if req.MediaSourceID != "" && !strings.EqualFold(guid.Normalize(req.MediaSourceID), guid.Normalize(src.ID)) {
			continue
		}
		msDTO, detail := e.decideOne(ctx, item, src, req, sessionID, userCfg, userPol, userIsAdmin, userData, serverDefaultLang)
		outSources = append(outSources, msDTO)
		details = append(details, detail)
	}

	if len(outSources) > 1 {
		order := make([]int, len(outSources))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(i, j int) bool {
			return playMethodSortRank(details[order[i]].PlayMethod) < playMethodSortRank(details[order[j]].PlayMethod)
		})
		sortedSources := make([]dto.MediaSourceInfo, len(outSources))
		sortedDetails := make([]DecisionDetail, len(details))
		for i, idx := range order {
			sortedSources[i] = outSources[idx]
			sortedDetails[i] = details[idx]
		}
		outSources = sortedSources
		details = sortedDetails
	}

	if outSources == nil {
		outSources = []dto.MediaSourceInfo{}
	}
	return &dto.PlaybackInfoResponse{
		MediaSources:  outSources,
		PlaySessionId: sessionID,
	}, details, nil
}

func playMethodSortRank(m PlayMethod) int {
	switch m {
	case PlayMethodSTRM302, PlayMethodDirectPlay, PlayMethodClientWASM:
		return 1
	case PlayMethodDirectStream:
		return 2
	case PlayMethodTranscode:
		return 3
	default:
		return 4
	}
}

func (e *Engine) decideOne(
	ctx context.Context,
	item *sqlite.ItemRecord,
	src sqlite.MediaSourceRecord,
	req PlaybackInfoRequest,
	sessionID string,
	userCfg *dto.UserConfiguration,
	userPol *dto.UserPolicy,
	userIsAdmin bool,
	userData *sqlite.UserItemDataRecord,
	serverDefaultLang string,
) (dto.MediaSourceInfo, DecisionDetail) {
	msDTO := sqlite.MediaSourceRecordsToDTO([]sqlite.MediaSourceRecord{src})[0]
	msDTO.Type = "Default"
	ApplyTrackSelection(&msDTO, userCfg, userData, serverDefaultLang)
	isAudio := strings.EqualFold(item.Type, "Audio") || strings.EqualFold(item.MediaType, "Audio")

	// Extract primary video/audio/subtitle streams & codecs using unified default track selection
	var videoCodec, audioCodec string
	var selectedAudioCodec, defaultAudioCodec, firstAudioCodec string
	var videoStream *dto.MediaStream
	var selectedAudioStream, defaultAudioStream, firstAudioStream *dto.MediaStream
	var videoWidth, videoHeight int
	var selectedSub *dto.MediaStream
	for i := range msDTO.MediaStreams {
		st := &msDTO.MediaStreams[i]
		switch st.Type {
		case "Video":
			if videoStream == nil {
				videoStream = st
			}
			if videoCodec == "" {
				videoCodec = strings.ToLower(st.Codec)
			}
			if videoWidth == 0 && st.Width > 0 {
				videoWidth = st.Width
			}
			if videoHeight == 0 && st.Height > 0 {
				videoHeight = st.Height
			}
		case "Audio":
			codecLower := strings.ToLower(st.Codec)
			if firstAudioCodec == "" {
				firstAudioCodec = codecLower
				firstAudioStream = st
			}
			if req.AudioStreamIndex != nil && st.Index == *req.AudioStreamIndex {
				selectedAudioCodec = codecLower
				selectedAudioStream = st
			}
			if msDTO.DefaultAudioStreamIndex != nil && st.Index == *msDTO.DefaultAudioStreamIndex {
				defaultAudioCodec = codecLower
				defaultAudioStream = st
			}
		case "Subtitle":
			if req.SubtitleStreamIndex != nil {
				if st.Index == *req.SubtitleStreamIndex {
					selectedSub = st
				}
			} else if msDTO.DefaultSubtitleStreamIndex != nil && st.Index == *msDTO.DefaultSubtitleStreamIndex {
				selectedSub = st
			}
		}
	}
	var audioStream *dto.MediaStream
	if selectedAudioCodec != "" {
		audioCodec = selectedAudioCodec
		audioStream = selectedAudioStream
	} else if defaultAudioCodec != "" {
		audioCodec = defaultAudioCodec
		audioStream = defaultAudioStream
	} else {
		audioCodec = firstAudioCodec
		audioStream = firstAudioStream
	}

	// Assign subtitle delivery method and DeliveryUrl for every subtitle stream
	subtitleNeedsBurnIn := false
	for i := range msDTO.MediaStreams {
		st := &msDTO.MediaStreams[i]
		if st.Type != "Subtitle" {
			continue
		}
		method := decideSubtitleDeliveryMethod(st, req.DeviceProfile)
		st.DeliveryMethod = method
		if strings.EqualFold(method, "External") {
			ext := subtitleStreamFormatForProfile(st.Codec, req.DeviceProfile)
			st.DeliveryUrl = fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/Stream.%s", item.ID, msDTO.Id, st.Index, ext)
		}
		if selectedSub != nil && st.Index == selectedSub.Index && strings.EqualFold(method, "Encode") {
			subtitleNeedsBurnIn = true
		}
	}

	// Resolve .strm stream metadata first, then evaluate client compatibility/bitrate/headers
	// BEFORE deciding whether STRM 302 direct redirect is safe & compatible.
	var resolved *plugins.StreamResolveResult
	if item.IsStrm || strings.HasSuffix(strings.ToLower(src.Path), ".strm") {
		if res, err := e.ResolveStream(ctx, src.Path); err == nil && res != nil && strings.TrimSpace(res.URL) != "" {
			resolved = res
		}
	}

	effectiveContainer := strings.TrimSpace(src.Container)
	if strings.EqualFold(effectiveContainer, "strm") {
		effectiveContainer = ""
	}
	if effectiveContainer == "" && resolved != nil {
		if u, err := url.Parse(strings.TrimSpace(resolved.URL)); err == nil {
			effectiveContainer = sanitizeContainerExt(filepath.Ext(u.Path))
		}
	}
	needsHeaderInjection := resolved != nil && len(resolved.Headers) > 0
	canSTRM302 := resolved != nil && resolved.Is302 && !needsHeaderInjection

	allowDirectPlay := req.EnableDirectPlay == nil || *req.EnableDirectPlay
	allowDirectStream := req.EnableDirectStream == nil || *req.EnableDirectStream
	allowTranscoding := req.EnableTranscoding == nil || *req.EnableTranscoding
	allowAudioTranscode := userPol == nil || userIsAdmin || userPol.EnableAudioPlaybackTranscoding
	allowVideoTranscode := userPol == nil || userIsAdmin || userPol.EnableVideoPlaybackTranscoding
	allowRemux := userPol == nil || userIsAdmin || userPol.EnablePlaybackRemuxing

	maxBitrate := req.MaxStreamingBitrate
	if maxBitrate == 0 && req.DeviceProfile != nil {
		maxBitrate = req.DeviceProfile.MaxStreamingBitrate
	}
	bitrateOK := maxBitrate <= 0 || src.Bitrate <= 0 || src.Bitrate <= maxBitrate

	if isAudio {
		audioDirectPlayOK, audioReasons := checkAudioProfileCompatibility(effectiveContainer, audioCodec, audioStream, req.DeviceProfile)
		if !bitrateOK {
			audioReasons = appendUniqueReason(audioReasons, "ContainerBitrateExceedsLimit")
		}
		if allowDirectPlay && bitrateOK && audioDirectPlayOK {
			if canSTRM302 {
				msDTO.Protocol = "Http"
				msDTO.Path = resolved.URL
				msDTO.IsRemote = true
				msDTO.SupportsDirectPlay = true
				msDTO.SupportsDirectStream = true
				msDTO.SupportsTranscoding = false
				msDTO.DirectStreamUrl = buildDirectStreamURL("Audio", item.ID, src.Container, msDTO.Id, sessionID)
				return msDTO, DecisionDetail{
					MediaSourceID: msDTO.Id,
					PlayMethod:    PlayMethodSTRM302,
					RedirectURL:   resolved.URL,
					Reason:        "STRM 302 direct redirect enabled",
				}
			}
			msDTO.SupportsDirectPlay = true
			msDTO.SupportsDirectStream = true
			msDTO.SupportsTranscoding = allowTranscoding && allowAudioTranscode
			dsURL := buildDirectStreamURL("Audio", item.ID, src.Container, msDTO.Id, sessionID)
			if resolved != nil {
				msDTO.Protocol = "Http"
				msDTO.IsRemote = true
				dsURL += "&proxy=true"
			}
			msDTO.DirectStreamUrl = dsURL
			return msDTO, DecisionDetail{
				MediaSourceID: msDTO.Id,
				PlayMethod:    PlayMethodDirectPlay,
				Reason:        "Native audio direct play",
			}
		}
		if !allowTranscoding || !allowAudioTranscode {
			msDTO.SupportsDirectPlay = false
			msDTO.SupportsDirectStream = false
			msDTO.SupportsTranscoding = false
			msDTO.TranscodingUrl = ""
			reason := "Transcoding disabled by request"
			if !allowAudioTranscode {
				reason = "Audio transcoding disabled by user policy"
			}
			return msDTO, DecisionDetail{
				MediaSourceID: msDTO.Id,
				PlayMethod:    "",
				Reason:        reason,
			}
		}
		if len(audioReasons) == 0 {
			audioReasons = appendUniqueReason(audioReasons, "DirectPlayError")
		}
		tcSubProto, tcContainer, _, tcAudioCodec := selectTranscodingProfile(req.DeviceProfile, "Audio")
		msDTO.SupportsDirectPlay = false
		msDTO.SupportsDirectStream = false
		msDTO.SupportsTranscoding = true
		msDTO.TranscodingSubProtocol = tcSubProto
		msDTO.TranscodingContainer = tcContainer
		msDTO.TranscodeReasons = audioReasons
		audioTC := fmt.Sprintf("/Audio/%s/universal?MediaSourceId=%s&AudioCodec=%s&PlaySessionId=%s", item.ID, msDTO.Id, tcAudioCodec, sessionID)
		if maxBitrate > 0 {
			audioTC += fmt.Sprintf("&MaxStreamingBitrate=%d", maxBitrate)
		}
		if req.StartTimeTicks > 0 {
			audioTC += fmt.Sprintf("&StartTimeTicks=%d", req.StartTimeTicks)
		}
		msDTO.TranscodingUrl = audioTC
		return msDTO, DecisionDetail{
			MediaSourceID: msDTO.Id,
			PlayMethod:    PlayMethodTranscode,
			Reason:        "Server audio transcode",
		}
	}

	directPlayOK, videoOK, transcodeReasons := checkProfileCompatibility(effectiveContainer, videoCodec, audioCodec, videoStream, audioStream, req.DeviceProfile)
	if !bitrateOK {
		transcodeReasons = appendUniqueReason(transcodeReasons, "ContainerBitrateExceedsLimit")
	}
	resOK := true
	if req.MaxWidth > 0 && videoWidth > req.MaxWidth {
		resOK = false
	}
	if req.MaxHeight > 0 && videoHeight > req.MaxHeight {
		resOK = false
	}
	if subtitleNeedsBurnIn {
		transcodeReasons = appendUniqueReason(transcodeReasons, "SubtitleCodecNotSupported")
	}
	wasmOK := supportsClientWASM(req.DeviceProfile)

	// Tier 1: STRM 302 DirectPlay (only when client supports DirectPlay and no custom upstream headers are needed)
	if allowDirectPlay && bitrateOK && resOK && !subtitleNeedsBurnIn && (directPlayOK || wasmOK) && canSTRM302 {
		msDTO.Protocol = "Http"
		msDTO.Path = resolved.URL
		msDTO.IsRemote = true
		msDTO.SupportsDirectPlay = true
		msDTO.SupportsDirectStream = true
		msDTO.SupportsTranscoding = false
		msDTO.DirectStreamUrl = buildDirectStreamURL("Videos", item.ID, src.Container, msDTO.Id, sessionID)
		return msDTO, DecisionDetail{
			MediaSourceID: msDTO.Id,
			PlayMethod:    PlayMethodSTRM302,
			RedirectURL:   resolved.URL,
			Reason:        "STRM 302 direct redirect enabled",
		}
	}

	// Tier 2: Native DirectPlay
	if allowDirectPlay && bitrateOK && resOK && directPlayOK && !subtitleNeedsBurnIn {
		msDTO.SupportsDirectPlay = true
		msDTO.SupportsDirectStream = true
		msDTO.SupportsTranscoding = allowTranscoding && allowVideoTranscode
		dsURL := buildDirectStreamURL("Videos", item.ID, src.Container, msDTO.Id, sessionID)
		if resolved != nil {
			msDTO.Protocol = "Http"
			msDTO.IsRemote = true
			dsURL += "&proxy=true"
		}
		msDTO.DirectStreamUrl = dsURL
		return msDTO, DecisionDetail{
			MediaSourceID: msDTO.Id,
			PlayMethod:    PlayMethodDirectPlay,
			Reason:        "Native container/codec/subtitle direct play",
		}
	}

	// Tier 3: Client WASM Enhanced DirectPlay (e.g. Ambra Web ffmpeg.wasm + WebCodecs + JASSUB/PGS)
	if allowDirectPlay && bitrateOK && resOK && !subtitleNeedsBurnIn && wasmOK {
		msDTO.SupportsDirectPlay = true
		msDTO.SupportsDirectStream = true
		msDTO.SupportsTranscoding = allowTranscoding && allowVideoTranscode
		dsURL := buildDirectStreamURL("Videos", item.ID, src.Container, msDTO.Id, sessionID)
		if resolved != nil {
			msDTO.Protocol = "Http"
			msDTO.IsRemote = true
			dsURL += "&proxy=true"
		}
		msDTO.DirectStreamUrl = dsURL
		return msDTO, DecisionDetail{
			MediaSourceID: msDTO.Id,
			PlayMethod:    PlayMethodClientWASM,
			Reason:        "Client WASM remux/decode direct stream",
		}
	}

	if len(transcodeReasons) == 0 {
		transcodeReasons = appendUniqueReason(transcodeReasons, "DirectPlayError")
	}
	tcSubProto, tcContainer, tcVideoCodec, tcAudioCodec := selectTranscodingProfile(req.DeviceProfile, "Video")
	audioCopyOK := isHLSCopyCompatibleAudioCodec(audioCodec, tcContainer, audioStream, req.DeviceProfile)
	dsAudioCodec := tcAudioCodec
	if audioCopyOK {
		dsAudioCodec = "copy"
	}
	canDirectStreamAudio := audioCopyOK || allowAudioTranscode

	// Tier 4: Server DirectStream (video codec compatible, remux container or transcode audio only)
	if allowDirectStream && allowRemux && bitrateOK && resOK && videoOK && !subtitleNeedsBurnIn && canDirectStreamAudio {
		msDTO.SupportsDirectPlay = false
		msDTO.SupportsDirectStream = true
		msDTO.SupportsTranscoding = allowTranscoding && allowVideoTranscode && canDirectStreamAudio
		msDTO.TranscodingSubProtocol = tcSubProto
		msDTO.TranscodingContainer = tcContainer
		msDTO.TranscodeReasons = transcodeReasons
		baseURL := fmt.Sprintf("/Videos/%s/master.m3u8?MediaSourceId=%s&PlaySessionId=%s&VideoCodec=copy&AudioCodec=%s", item.ID, msDTO.Id, sessionID, dsAudioCodec)
		if tcContainer == "mp4" {
			baseURL += "&SegmentContainer=mp4"
		}
		msDTO.TranscodingUrl = appendTranscodeQueryParams(baseURL, req, msDTO.DefaultAudioStreamIndex, maxBitrate)
		reason := "Video codec copy with server remux/audio transcode"
		if audioCopyOK {
			reason = "Video and audio codec copy with server container remux"
		}
		return msDTO, DecisionDetail{
			MediaSourceID: msDTO.Id,
			PlayMethod:    PlayMethodDirectStream,
			Reason:        reason,
		}
	}

	// Tier 5: Server Transcode (full HLS transcoding)
	if !allowTranscoding || !allowVideoTranscode || !canDirectStreamAudio {
		msDTO.SupportsDirectPlay = false
		msDTO.SupportsDirectStream = false
		msDTO.SupportsTranscoding = false
		msDTO.TranscodingUrl = ""
		reason := "Transcoding disabled by request"
		if !canDirectStreamAudio {
			reason = "Audio transcoding disabled by user policy"
		} else if !allowVideoTranscode {
			reason = "Video transcoding disabled by user policy"
		}
		return msDTO, DecisionDetail{
			MediaSourceID: msDTO.Id,
			PlayMethod:    "",
			Reason:        reason,
		}
	}
	msDTO.SupportsDirectPlay = false
	msDTO.SupportsDirectStream = false
	msDTO.SupportsTranscoding = true
	msDTO.TranscodingSubProtocol = tcSubProto
	msDTO.TranscodingContainer = tcContainer
	msDTO.TranscodeReasons = transcodeReasons
	baseURL := fmt.Sprintf("/Videos/%s/master.m3u8?MediaSourceId=%s&PlaySessionId=%s&VideoCodec=%s&AudioCodec=%s", item.ID, msDTO.Id, sessionID, tcVideoCodec, dsAudioCodec)
	if tcContainer == "mp4" {
		baseURL += "&SegmentContainer=mp4"
	}
	transcodingURL := appendTranscodeQueryParams(baseURL, req, msDTO.DefaultAudioStreamIndex, maxBitrate)
	if subtitleNeedsBurnIn && selectedSub != nil {
		transcodingURL += fmt.Sprintf("&SubtitleStreamIndex=%d&SubtitleMethod=Encode", selectedSub.Index)
	}
	msDTO.TranscodingUrl = transcodingURL
	reason := "Full server HLS transcode"
	if subtitleNeedsBurnIn {
		reason = "Subtitle burn-in requested by client profile"
	} else if !resOK {
		reason = "Video resolution exceeds requested MaxWidth/MaxHeight"
	}
	return msDTO, DecisionDetail{
		MediaSourceID: msDTO.Id,
		PlayMethod:    PlayMethodTranscode,
		Reason:        reason,
	}
}

func isHLSCopyCompatibleAudioCodec(audioCodec, tcContainer string, audioSt *dto.MediaStream, profile *DeviceProfile) bool {
	audioCodec = strings.ToLower(strings.TrimSpace(audioCodec))
	if audioCodec == "" {
		return audioSt == nil
	}
	switch audioCodec {
	case "aac", "mp3", "ac3", "eac3":
	default:
		return false
	}
	if profile == nil {
		return audioCodec == "aac" || audioCodec == "mp3"
	}
	_, audioCodecOK, _ := evaluateCodecProfiles("Video", tcContainer, "", audioCodec, nil, audioSt, profile.CodecProfiles)
	if !audioCodecOK {
		return false
	}
	hasVideoTP := false
	for _, tp := range profile.TranscodingProfiles {
		if tp.Type != "" && !strings.EqualFold(tp.Type, "Video") {
			continue
		}
		if strings.TrimSpace(tp.AudioCodec) != "" {
			hasVideoTP = true
			if csvContains(tp.AudioCodec, audioCodec) {
				return true
			}
		}
	}
	if hasVideoTP {
		return false
	}
	hasVideoDP := false
	for _, dp := range profile.DirectPlayProfiles {
		if dp.Type != "" && !strings.EqualFold(dp.Type, "Video") {
			continue
		}
		hasVideoDP = true
		if dp.AudioCodec == "" || csvContains(dp.AudioCodec, audioCodec) {
			return true
		}
	}
	if hasVideoDP {
		return false
	}
	return audioCodec == "aac" || audioCodec == "mp3"
}

func sanitizeContainerExt(container string) string {
	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(container), "."))
	if ext == "" || ext == "strm" || len(ext) > 16 {
		return ""
	}
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return ""
		}
	}
	return ext
}

func buildDirectStreamURL(kind, itemID, container, mediaSourceID, sessionID string) string {
	if ext := sanitizeContainerExt(container); ext != "" {
		return fmt.Sprintf("/%s/%s/stream.%s?Static=true&MediaSourceId=%s&PlaySessionId=%s", kind, itemID, ext, mediaSourceID, sessionID)
	}
	return fmt.Sprintf("/%s/%s/stream?Static=true&MediaSourceId=%s&PlaySessionId=%s", kind, itemID, mediaSourceID, sessionID)
}

func appendTranscodeQueryParams(baseURL string, req PlaybackInfoRequest, defaultAudioIdx *int, maxBitrate int) string {
	const (
		defaultAudioBitrate = 192_000
		minVideoBitrate     = 256_000
	)
	out := baseURL
	audioIdx := req.AudioStreamIndex
	if audioIdx == nil {
		audioIdx = defaultAudioIdx
	}
	if audioIdx != nil && *audioIdx >= 0 {
		out += fmt.Sprintf("&AudioStreamIndex=%d", *audioIdx)
	}
	if maxBitrate > 0 {
		videoBitrate := maxBitrate - defaultAudioBitrate
		if videoBitrate < minVideoBitrate {
			videoBitrate = minVideoBitrate
		}
		out += fmt.Sprintf("&VideoBitrate=%d", videoBitrate)
	}
	if req.MaxWidth > 0 {
		out += fmt.Sprintf("&MaxWidth=%d", req.MaxWidth)
	}
	if req.MaxHeight > 0 {
		out += fmt.Sprintf("&MaxHeight=%d", req.MaxHeight)
	}
	if req.StartTimeTicks > 0 {
		out += fmt.Sprintf("&StartTimeTicks=%d", req.StartTimeTicks)
	}
	return out
}

func appendUniqueReason(reasons []string, reason string) []string {
	if reason == "" {
		return reasons
	}
	for _, r := range reasons {
		if r == reason {
			return reasons
		}
	}
	return append(reasons, reason)
}

func firstCSVToken(csv string) string {
	for _, part := range strings.Split(csv, ",") {
		p := strings.TrimSpace(part)
		if p != "" && p != "*" {
			return strings.ToLower(p)
		}
	}
	return ""
}

func selectTranscodingProfile(profile *DeviceProfile, mediaType string) (subProtocol, container, videoCodec, audioCodec string) {
	subProtocol = "hls"
	container = "ts"
	videoCodec = "h264"
	audioCodec = "aac"
	if profile == nil || len(profile.TranscodingProfiles) == 0 {
		return subProtocol, container, videoCodec, audioCodec
	}
	for _, tp := range profile.TranscodingProfiles {
		if tp.Type != "" && !strings.EqualFold(tp.Type, mediaType) {
			continue
		}
		if p := strings.ToLower(strings.TrimSpace(tp.Protocol)); p != "" {
			subProtocol = p
		}
		if rawC := strings.ToLower(strings.TrimSpace(tp.Container)); rawC != "" {
			if strings.Contains(rawC, "fmp4") || strings.Contains(rawC, "mp4") {
				container = "mp4"
			} else if tok := firstCSVToken(rawC); tok != "" {
				container = tok
			}
		}
		if vc := firstCSVToken(tp.VideoCodec); vc != "" {
			videoCodec = vc
		}
		if ac := firstCSVToken(tp.AudioCodec); ac != "" {
			audioCodec = ac
		}
		break
	}
	return subProtocol, container, videoCodec, audioCodec
}

func checkAudioProfileCompatibility(container, audioCodec string, audioSt *dto.MediaStream, profile *DeviceProfile) (bool, []string) {
	if profile == nil {
		return true, nil
	}
	container = strings.ToLower(container)
	audioCodec = strings.ToLower(audioCodec)

	var reasons []string
	dpOK := true
	if len(profile.DirectPlayProfiles) > 0 {
		dpOK = false
		anyContainerMatch := false
		anyAudioMatch := false
		for _, dp := range profile.DirectPlayProfiles {
			if dp.Type != "" && !strings.EqualFold(dp.Type, "Audio") {
				continue
			}
			cMatch := dp.Container == "" || csvContains(dp.Container, container)
			aMatch := dp.AudioCodec == "" || audioCodec == "" || csvContains(dp.AudioCodec, audioCodec)
			if cMatch {
				anyContainerMatch = true
			}
			if aMatch {
				anyAudioMatch = true
			}
			if cMatch && aMatch {
				dpOK = true
				break
			}
		}
		if !dpOK {
			if !anyContainerMatch {
				reasons = appendUniqueReason(reasons, "ContainerNotSupported")
			}
			if !anyAudioMatch {
				reasons = appendUniqueReason(reasons, "AudioCodecNotSupported")
			}
		}
	}

	containerOK, cReasons := evaluateContainerProfiles("Audio", container, nil, audioSt, profile.ContainerProfiles)
	for _, r := range cReasons {
		reasons = appendUniqueReason(reasons, r)
	}
	_, audioCodecOK, acReasons := evaluateCodecProfiles("Audio", container, "", audioCodec, nil, audioSt, profile.CodecProfiles)
	for _, r := range acReasons {
		reasons = appendUniqueReason(reasons, r)
	}

	return dpOK && containerOK && audioCodecOK, reasons
}

func checkProfileCompatibility(container, videoCodec, audioCodec string, videoSt, audioSt *dto.MediaStream, profile *DeviceProfile) (directPlayOK, videoOK bool, reasons []string) {
	if profile == nil {
		// No DeviceProfile provided -> trust client can DirectPlay
		return true, true, nil
	}
	container = strings.ToLower(container)
	videoCodec = strings.ToLower(videoCodec)
	audioCodec = strings.ToLower(audioCodec)

	dpDirectPlayOK := true
	dpVideoOK := true
	if len(profile.DirectPlayProfiles) > 0 {
		dpDirectPlayOK = false
		dpVideoOK = false
		anyContainerMatch := false
		anyVideoMatch := false
		anyAudioMatch := false
		for _, dp := range profile.DirectPlayProfiles {
			if dp.Type != "" && !strings.EqualFold(dp.Type, "Video") {
				continue
			}
			cMatch := dp.Container == "" || csvContains(dp.Container, container)
			vMatch := dp.VideoCodec == "" || videoCodec == "" || csvContains(dp.VideoCodec, videoCodec)
			aMatch := dp.AudioCodec == "" || audioCodec == "" || csvContains(dp.AudioCodec, audioCodec)
			if cMatch {
				anyContainerMatch = true
			}
			if vMatch {
				anyVideoMatch = true
				dpVideoOK = true
			}
			if aMatch {
				anyAudioMatch = true
			}
			if cMatch && vMatch && aMatch {
				dpDirectPlayOK = true
				dpVideoOK = true
				break
			}
		}
		if !dpDirectPlayOK {
			if !anyContainerMatch {
				reasons = appendUniqueReason(reasons, "ContainerNotSupported")
			}
			if !anyVideoMatch {
				reasons = appendUniqueReason(reasons, "VideoCodecNotSupported")
			}
			if !anyAudioMatch {
				reasons = appendUniqueReason(reasons, "AudioCodecNotSupported")
			}
		}
	}

	containerOK, cReasons := evaluateContainerProfiles("Video", container, videoSt, audioSt, profile.ContainerProfiles)
	for _, r := range cReasons {
		reasons = appendUniqueReason(reasons, r)
	}

	videoCodecOK, audioCodecOK, codecReasons := evaluateCodecProfiles("Video", container, videoCodec, audioCodec, videoSt, audioSt, profile.CodecProfiles)
	for _, r := range codecReasons {
		reasons = appendUniqueReason(reasons, r)
	}

	directPlayOK = dpDirectPlayOK && containerOK && videoCodecOK && audioCodecOK
	videoOK = dpVideoOK && videoCodecOK
	return directPlayOK, videoOK, reasons
}

func evaluateContainerProfiles(mediaType, container string, videoSt, audioSt *dto.MediaStream, profiles []ContainerProfile) (bool, []string) {
	if len(profiles) == 0 {
		return true, nil
	}
	ok := true
	var reasons []string
	for _, cp := range profiles {
		if cp.Type != "" && !strings.EqualFold(cp.Type, mediaType) {
			continue
		}
		if cp.Container != "" && !csvContains(cp.Container, container) {
			continue
		}
		condOK, condReasons := evaluateProfileConditions(cp.Conditions, videoSt, audioSt)
		if !condOK {
			ok = false
			reasons = appendUniqueReason(reasons, "ContainerNotSupported")
			for _, r := range condReasons {
				reasons = appendUniqueReason(reasons, r)
			}
		}
	}
	return ok, reasons
}

func evaluateCodecProfiles(mediaType, container, videoCodec, audioCodec string, videoSt, audioSt *dto.MediaStream, profiles []CodecProfile) (videoOK, audioOK bool, reasons []string) {
	videoOK = true
	audioOK = true
	if len(profiles) == 0 {
		return true, true, nil
	}
	for _, cp := range profiles {
		if cp.Container != "" && !csvContains(cp.Container, container) {
			continue
		}
		if len(cp.ApplyConditions) > 0 {
			applies, _ := evaluateProfileConditions(cp.ApplyConditions, videoSt, audioSt)
			if !applies {
				continue
			}
		}
		cpType := strings.ToLower(strings.TrimSpace(cp.Type))
		switch cpType {
		case "video":
			if !strings.EqualFold(mediaType, "Video") {
				continue
			}
			if cp.Codec != "" && videoCodec != "" && !csvContains(cp.Codec, videoCodec) {
				continue
			}
			condOK, condReasons := evaluateProfileConditions(cp.Conditions, videoSt, audioSt)
			if !condOK {
				videoOK = false
				for _, r := range condReasons {
					reasons = appendUniqueReason(reasons, r)
				}
			}
		case "videoaudio", "audio":
			if cp.Codec != "" && audioCodec != "" && !csvContains(cp.Codec, audioCodec) {
				continue
			}
			condOK, condReasons := evaluateProfileConditions(cp.Conditions, videoSt, audioSt)
			if !condOK {
				audioOK = false
				for _, r := range condReasons {
					reasons = appendUniqueReason(reasons, r)
				}
			}
		}
	}
	return videoOK, audioOK, reasons
}

func evaluateProfileConditions(conds []ProfileCondition, videoSt, audioSt *dto.MediaStream) (bool, []string) {
	allOK := true
	var reasons []string
	for _, cond := range conds {
		propKey := strings.ToLower(strings.TrimSpace(cond.Property))
		actualStr, actualNum, isNum, present := extractStreamProperty(propKey, videoSt, audioSt)
		if !present {
			if cond.IsRequired {
				allOK = false
				reasons = appendUniqueReason(reasons, reasonForConditionProperty(propKey))
			}
			continue
		}
		if !matchProfileCondition(cond.Condition, cond.Value, actualStr, actualNum, isNum) {
			allOK = false
			reasons = appendUniqueReason(reasons, reasonForConditionProperty(propKey))
		}
	}
	return allOK, reasons
}

func extractStreamProperty(propKey string, videoSt, audioSt *dto.MediaStream) (strVal string, numVal float64, isNum, present bool) {
	switch propKey {
	case "videobitdepth":
		if videoSt != nil && videoSt.BitDepth > 0 {
			return strconv.Itoa(videoSt.BitDepth), float64(videoSt.BitDepth), true, true
		}
	case "videoprofile":
		if videoSt != nil && strings.TrimSpace(videoSt.Profile) != "" {
			return strings.TrimSpace(videoSt.Profile), 0, false, true
		}
	case "videolevel":
		if videoSt != nil && videoSt.Level != nil {
			return strconv.FormatFloat(*videoSt.Level, 'f', -1, 64), *videoSt.Level, true, true
		}
	case "videorangetype":
		if videoSt != nil {
			if vrt := strings.TrimSpace(videoSt.VideoRangeType); vrt != "" {
				return vrt, 0, false, true
			}
			if vr := strings.TrimSpace(videoSt.VideoRange); vr != "" {
				switch strings.ToLower(vr) {
				case "dolbyvision", "dovi":
					return "DOVI", 0, false, true
				default:
					return vr, 0, false, true
				}
			}
		}
	case "audiochannels":
		if audioSt != nil && audioSt.Channels > 0 {
			return strconv.Itoa(audioSt.Channels), float64(audioSt.Channels), true, true
		}
	case "width":
		if videoSt != nil && videoSt.Width > 0 {
			return strconv.Itoa(videoSt.Width), float64(videoSt.Width), true, true
		}
	case "height":
		if videoSt != nil && videoSt.Height > 0 {
			return strconv.Itoa(videoSt.Height), float64(videoSt.Height), true, true
		}
	}
	return "", 0, false, false
}

func matchProfileCondition(op, expectedRaw, actualStr string, actualNum float64, isNum bool) bool {
	opLower := strings.ToLower(strings.TrimSpace(op))
	expected := strings.TrimSpace(expectedRaw)
	switch opLower {
	case "equals", "equalsany":
		if strings.ContainsAny(expected, "|,") {
			for _, tok := range strings.FieldsFunc(expected, func(r rune) bool { return r == '|' || r == ',' }) {
				if matchEquals(strings.TrimSpace(tok), actualStr, actualNum, isNum) {
					return true
				}
			}
			return false
		}
		return matchEquals(expected, actualStr, actualNum, isNum)
	case "notequals":
		if strings.ContainsAny(expected, "|,") {
			for _, tok := range strings.FieldsFunc(expected, func(r rune) bool { return r == '|' || r == ',' }) {
				if matchEquals(strings.TrimSpace(tok), actualStr, actualNum, isNum) {
					return false
				}
			}
			return true
		}
		return !matchEquals(expected, actualStr, actualNum, isNum)
	case "lessthanequal":
		expNum, err := strconv.ParseFloat(expected, 64)
		if !isNum || err != nil {
			return false
		}
		return actualNum <= expNum
	case "greaterthanequal":
		expNum, err := strconv.ParseFloat(expected, 64)
		if !isNum || err != nil {
			return false
		}
		return actualNum >= expNum
	default:
		return true
	}
}

func matchEquals(expected, actualStr string, actualNum float64, isNum bool) bool {
	if isNum {
		if expNum, err := strconv.ParseFloat(expected, 64); err == nil {
			return actualNum == expNum
		}
	}
	return strings.EqualFold(expected, actualStr)
}

func reasonForConditionProperty(propKey string) string {
	switch propKey {
	case "videobitdepth":
		return "VideoBitDepthNotSupported"
	case "videoprofile":
		return "VideoProfileNotSupported"
	case "videolevel":
		return "VideoLevelNotSupported"
	case "videorangetype":
		return "VideoRangeTypeNotSupported"
	case "audiochannels":
		return "AudioChannelsNotSupported"
	default:
		return "DirectPlayError"
	}
}

func isNativeNonWebClient(lowerName string) bool {
	for _, kw := range []string{
		"ios", "iphone", "ipad", "android", "tvos",
		"apple tv", "appletv", "android tv", "androidtv",
		"roku", "firetv", "kodi", "infuse", "mpv", "vlc", "swiftfin", " tv",
	} {
		if strings.Contains(lowerName, kw) {
			return true
		}
	}
	return strings.HasSuffix(lowerName, "tv")
}

func isWebBrowserProfile(profile *DeviceProfile) bool {
	if profile == nil {
		return false
	}
	lowerName := strings.ToLower(strings.TrimSpace(profile.Name))
	if lowerName == "" || isNativeNonWebClient(lowerName) {
		return false
	}
	return strings.Contains(lowerName, "web") ||
		strings.Contains(lowerName, "browser") ||
		strings.Contains(lowerName, "chrome") ||
		strings.Contains(lowerName, "safari") ||
		strings.Contains(lowerName, "firefox") ||
		strings.Contains(lowerName, "edge")
}

func supportsClientWASM(profile *DeviceProfile) bool {
	if profile == nil {
		return false
	}
	lowerName := strings.ToLower(strings.TrimSpace(profile.Name))
	if isNativeNonWebClient(lowerName) {
		return false
	}
	if profile.SupportsClientWASM {
		return true
	}
	if lowerName == "" {
		return false
	}
	return strings.Contains(lowerName, "ambra web") ||
		strings.Contains(lowerName, "wasm")
}

func profileSupportsExternalFormat(profile *DeviceProfile, normalizedCodec string) bool {
	if profile == nil {
		return false
	}
	for _, sp := range profile.SubtitleProfiles {
		if normalizeSubCodec(sp.Format) == normalizedCodec && (sp.Method == "" || strings.EqualFold(sp.Method, "External")) {
			return true
		}
	}
	return false
}

// subtitleStreamFormatForProfile selects the delivery extension for External subtitles.
// HTML5 browsers cannot natively parse .srt in <track>, so external SRT subtitles are served
// via Stream.vtt (on-the-fly WebVTT conversion) when the client is a Web browser or prefers VTT.
func subtitleStreamFormatForProfile(codec string, profile *DeviceProfile) string {
	ext := subtitleStreamFormat(codec)
	if ext == "srt" && profile != nil {
		if isWebBrowserProfile(profile) || (profileSupportsExternalFormat(profile, "vtt") && !profileSupportsExternalFormat(profile, "subrip")) {
			return "vtt"
		}
	}
	return ext
}

func normalizeSubtitleDeliveryMethod(method string) string {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "", "external":
		return "External"
	case "embed":
		return "Embed"
	case "encode":
		return "Encode"
	case "hls":
		return "Hls"
	case "drop":
		return "Drop"
	default:
		return strings.TrimSpace(method)
	}
}

// decideSubtitleDeliveryMethod inspects DeviceProfile.SubtitleProfiles so that clients declaring
// ass/ssa/pgssub as External (e.g. JASSUB / PGS Canvas) NEVER trigger video transcoding.
func decideSubtitleDeliveryMethod(st *dto.MediaStream, profile *DeviceProfile) string {
	codec := normalizeSubCodec(st.Codec)
	if profile == nil || len(profile.SubtitleProfiles) == 0 {
		if st.IsExternal {
			return "External"
		}
		return "Embed"
	}

	for _, sp := range profile.SubtitleProfiles {
		if normalizeSubCodec(sp.Format) == codec {
			method := normalizeSubtitleDeliveryMethod(sp.Method)
			// Prefer External for external subtitle files when client declares External or Embed
			if st.IsExternal && strings.EqualFold(method, "Embed") {
				return "External"
			}
			return method
		}
	}

	// Text subtitles (srt/vtt) can always be delivered as External VTT if client supports vtt
	if codec == "subrip" || codec == "vtt" {
		for _, sp := range profile.SubtitleProfiles {
			if normalizeSubCodec(sp.Format) == "vtt" && strings.EqualFold(sp.Method, "External") {
				return "External"
			}
		}
	}

	// Fallback: if client has a strict SubtitleProfiles list and explicitly omits bitmap or styled subtitles, burn in
	if codec == "pgssub" || codec == "dvdsub" || codec == "dvbsub" || codec == "ass" || codec == "ssa" {
		return "Encode"
	}
	return "External"
}

func normalizeSubCodec(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "srt", "subrip":
		return "subrip"
	case "vtt", "webvtt":
		return "vtt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	case "sup", "pgs", "pgssub", "hdmv_pgs_subtitle":
		return "pgssub"
	case "dvd_subtitle", "dvdsub", "vobsub":
		return "dvdsub"
	case "dvb_subtitle", "dvbsub":
		return "dvbsub"
	default:
		return strings.ToLower(strings.TrimSpace(c))
	}
}

func subtitleStreamFormat(codec string) string {
	switch normalizeSubCodec(codec) {
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	case "pgssub":
		return "sup"
	case "vtt":
		return "vtt"
	default:
		return "srt"
	}
}

func csvContains(csv, target string) bool {
	if target == "" {
		return true
	}
	for _, part := range strings.Split(csv, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "*" || p == target {
			return true
		}
	}
	return false
}
