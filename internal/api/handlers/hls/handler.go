package hls

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

var (
	errHLSInputNotFound          = errors.New("hls local media file missing on disk")
	errHLSInputForbidden         = errors.New("hls local media file path forbidden")
	errHLSInputPermission        = errors.New("hls local media file permission denied")
	errHLSVideoTranscodeDisabled = errors.New("video playback transcoding is disabled for this user")
)

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

const (
	maxLiveStreams        = 256
	maxLiveStreamsPerUser = 16
	liveStreamTTL         = 4 * time.Hour
	maxHLSVideoBitrate    = 120_000_000
	maxHLSAudioBitrate    = 1_536_000
	maxHLSAudioChannels   = 8
	minHLSSegmentLength   = 2
	maxHLSSegmentLength   = 15
	lazyStrmProbeTimeout            = 8 * time.Second
	subtitleDeliveryEncodeConfigKey = "encoding:full_subtitle_delivery_encode"
)

// SubtitleDeliveryEncodePreference holds the persisted preference for /Encoding/FullSubtitleDeliveryEncode.
type SubtitleDeliveryEncodePreference struct {
	Enabled        bool      `json:"Enabled"`
	SubtitleMethod string    `json:"SubtitleMethod,omitempty"`
	SubtitleCodec  string    `json:"SubtitleCodec,omitempty"`
	AllowBurnIn    *bool     `json:"AllowBurnIn,omitempty"`
	DeviceId       string    `json:"DeviceId,omitempty"`
	UpdatedBy      string    `json:"UpdatedBy,omitempty"`
	UpdatedAt      time.Time `json:"UpdatedAt"`
}

type strmLoopbackAllowlister interface {
	IsAllowedLoopbackHost(rawURL string) bool
}

type strmLoopbackHostLister interface {
	AllowedLoopbackHosts() []string
}

type liveStreamEntry struct {
	LiveStreamID        string
	PlaySessionID       string
	UserID              string
	ItemID              string
	MaxStreamingBitrate int
	StartTimeTicks      int64
	AudioStreamIndex    *int
	SubtitleStreamIndex *int
	MediaSource         dto.MediaSourceInfo
	CreatedAt           time.Time
}

// Handler serves dynamic HLS playlists/segments, encoding capabilities/defaults, and LiveStreams APIs.
type Handler struct {
	repo                      *sqlite.LibraryRepo
	userRepo                  *sqlite.UserRepo
	mgr                       *transcode.Manager
	cfg                       *config.Config
	registry                  *plugins.Registry
	auth                      AuthFuncs
	streamResolver            func(ctx context.Context, rawPath string) (string, error)
	streamResolverWithHeaders func(ctx context.Context, rawPath string) (string, map[string]string, error)
	allowLoopbackStrm         bool
	allowTestLocalPaths       bool
	probeGroup                singleflight.Group
	probeFunc                 func(ctx context.Context, targetURL string) (*scanner.ProbeResult, error)

	liveMu      sync.RWMutex
	liveStreams map[string]*liveStreamEntry

	subPrefMu           sync.RWMutex
	subtitleDeliverySet bool
	subtitleDelivery    SubtitleDeliveryEncodePreference
}

// New constructs an HLS & Encoding API handler.
func New(repo *sqlite.LibraryRepo, mgr *transcode.Manager, cfg *config.Config) *Handler {
	return &Handler{
		repo:        repo,
		mgr:         mgr,
		cfg:         cfg,
		liveStreams: make(map[string]*liveStreamEntry),
	}
}

func (h *Handler) setAllowLoopbackStrmForTest(allow bool) {
	if h != nil {
		h.allowLoopbackStrm = allow
	}
}

// SetPluginRegistry attaches the plugin registry so STRM loopback allowlists can be consulted.
func (h *Handler) SetPluginRegistry(reg *plugins.Registry) {
	h.registry = reg
}

func (h *Handler) isAllowedStrmLoopback(targetURL string) bool {
	if h == nil || h.registry == nil {
		return false
	}
	p, ok := h.registry.Get("ambra.builtin.strm")
	if !ok || p == nil {
		return false
	}
	checker, ok := p.(strmLoopbackAllowlister)
	if !ok {
		return false
	}
	return checker.IsAllowedLoopbackHost(targetURL)
}

func (h *Handler) hasStrmLoopbackAllowlist() bool {
	if h == nil || h.registry == nil {
		return false
	}
	p, ok := h.registry.Get("ambra.builtin.strm")
	if !ok || p == nil {
		return false
	}
	lister, ok := p.(strmLoopbackHostLister)
	if !ok {
		return false
	}
	return len(lister.AllowedLoopbackHosts()) > 0
}

// SetUserRepo attaches a UserRepo for per-user library access control and ownership checks.
func (h *Handler) SetUserRepo(r *sqlite.UserRepo) {
	h.userRepo = r
}

// SetStreamResolver attaches a resolver (e.g. playback.Engine.ResolveStream) for .strm files.
func (h *Handler) SetStreamResolver(fn func(ctx context.Context, rawPath string) (string, error)) {
	h.streamResolver = fn
}

// SetStreamResolverWithHeaders attaches a resolver returning (targetURL, headers, err) for .strm files.
func (h *Handler) SetStreamResolverWithHeaders(fn func(ctx context.Context, rawPath string) (string, map[string]string, error)) {
	h.streamResolverWithHeaders = fn
}

func (h *Handler) callerIdentity(r *http.Request) (userID string, isAdmin bool) {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		return guid.Normalize(ac.UserID()), ac.IsAdmin()
	}
	if h.auth.UserIDFromCtx != nil {
		uid := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if uid != "" {
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), uid); err == nil && u != nil {
					return uid, u.IsAdmin || u.Policy.IsAdministrator
				}
			}
			return uid, false
		}
	}
	return "", false
}

func (h *Handler) isPlaylistPublic(ctx context.Context, playlistID string) bool {
	normID := guid.Normalize(playlistID)
	if normID == "" || h.userRepo == nil {
		return false
	}
	raw, err := h.userRepo.GetServerConfig(ctx, "item_visibility_"+normID)
	if err != nil || raw == "" {
		return false
	}
	var vis struct {
		IsPublic bool `json:"IsPublic"`
	}
	if err := json.Unmarshal([]byte(raw), &vis); err != nil {
		return false
	}
	return vis.IsPublic
}

func (h *Handler) canViewPlaylist(r *http.Request, playlistID, parentID string) bool {
	uid, isAdmin := h.callerIdentity(r)
	if isAdmin {
		return true
	}
	ownerID := guid.Normalize(parentID)
	if ownerID == "" || h.isPlaylistPublic(r.Context(), playlistID) {
		return true
	}
	return uid != "" && uid == ownerID
}

func (h *Handler) canAccessItem(r *http.Request, item *sqlite.ItemRecord) bool {
	if item == nil {
		return true
	}
	uid, isAdmin := h.callerIdentity(r)
	if isAdmin {
		return true
	}
	if h.userRepo == nil {
		if strings.EqualFold(item.Type, "Playlist") && uid != "" {
			if !h.canViewPlaylist(r, item.ID, item.ParentID) {
				return false
			}
		}
		if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.User != nil && !ac.IsAdmin() && h.repo != nil {
			pol := ac.User.Policy
			if !strings.EqualFold(item.Type, "Playlist") && item.LibraryID != "" && !h.repo.CanUserAccessLibrary(r.Context(), pol, item.LibraryID) {
				return false
			}
			blocked, err := h.repo.IsItemBlockedByPolicy(r.Context(), item, pol)
			return err == nil && !blocked
		}
		return true
	}
	if uid == "" {
		return false
	}
	u, err := h.userRepo.GetUserByID(r.Context(), uid)
	if err != nil || u == nil {
		return false
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return true
	}
	if strings.EqualFold(item.Type, "Playlist") {
		if !h.canViewPlaylist(r, item.ID, item.ParentID) {
			return false
		}
	} else if item.LibraryID != "" {
		if h.repo != nil {
			if !h.repo.CanUserAccessLibrary(r.Context(), u.Policy, item.LibraryID) {
				return false
			}
		} else if !u.Policy.EnableAllFolders {
			normLib := guid.Normalize(item.LibraryID)
			allowed := false
			for _, fid := range u.Policy.EnabledFolders {
				if guid.Normalize(fid) == normLib {
					allowed = true
					break
				}
			}
			if !allowed {
				return false
			}
		}
	}
	if h.repo != nil {
		blocked, err := h.repo.IsItemBlockedByPolicy(r.Context(), item, u.Policy)
		if err != nil || blocked {
			return false
		}
	}
	return true
}

func matchesUnratedType(itemType, mediaType string, blocked []string) bool {
	if strings.EqualFold(itemType, "CollectionFolder") || strings.EqualFold(itemType, "Folder") || strings.EqualFold(itemType, "UserView") {
		return false
	}
	for _, b := range blocked {
		t := strings.TrimSpace(b)
		if t == "" {
			continue
		}
		if t == "*" || strings.EqualFold(t, "All") || strings.EqualFold(t, itemType) || (mediaType != "" && strings.EqualFold(t, mediaType)) {
			return true
		}
		if strings.EqualFold(t, "Series") && (strings.EqualFold(itemType, "Season") || strings.EqualFold(itemType, "Episode")) {
			return true
		}
		if strings.EqualFold(t, "Music") && (strings.EqualFold(itemType, "Audio") || strings.EqualFold(itemType, "MusicAlbum") || strings.EqualFold(mediaType, "Audio")) {
			return true
		}
	}
	return false
}

func (h *Handler) callerPolicy(r *http.Request) (*dto.UserPolicy, bool) {
	uid, isAdmin := h.callerIdentity(r)
	if isAdmin {
		return nil, true
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.IsAPIKey {
		return nil, true
	}
	if h.userRepo != nil && uid != "" {
		if u, err := h.userRepo.GetUserByID(r.Context(), uid); err == nil && u != nil {
			if u.IsAdmin || u.Policy.IsAdministrator {
				return nil, true
			}
			pol := u.Policy
			return &pol, false
		}
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.User != nil {
		if ac.IsAdmin() {
			return nil, true
		}
		pol := ac.User.Policy
		return &pol, false
	}
	return nil, false
}

func (h *Handler) canPlayMedia(r *http.Request) bool {
	pol, isAdmin := h.callerPolicy(r)
	if isAdmin || pol == nil {
		return true
	}
	return pol.EnableMediaPlayback
}

func (h *Handler) authorizeAndAcquireHLS(w http.ResponseWriter, r *http.Request, item *sqlite.ItemRecord, params *transcode.SessionParams) (func(), bool) {
	noop := func() {}
	if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
		if !pol.EnableMediaPlayback {
			httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
			return nil, false
		}
		isAudio := params.AudioOnly ||
			strings.EqualFold(strings.TrimSpace(params.VideoCodec), "none") ||
			(item != nil && (strings.EqualFold(item.Type, "Audio") || strings.EqualFold(item.Type, "AudioBook") || strings.EqualFold(item.MediaType, "Audio")))
		if isAudio {
			if !pol.EnableAudioPlaybackTranscoding {
				httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
				return nil, false
			}
		} else {
			isRemuxOnly := strings.EqualFold(strings.TrimSpace(params.VideoCodec), "copy") &&
				!strings.EqualFold(strings.TrimSpace(params.SubtitleMethod), "Encode")
			if isRemuxOnly {
				if !pol.EnablePlaybackRemuxing && !pol.EnableVideoPlaybackTranscoding {
					httpx.Error(w, http.StatusForbidden, "playback remuxing and video transcoding are disabled for this user")
					return nil, false
				}
			} else if !pol.EnableVideoPlaybackTranscoding {
				httpx.Error(w, http.StatusForbidden, "video playback transcoding is disabled for this user")
				return nil, false
			}
			if !pol.EnableAudioPlaybackTranscoding {
				audioCodec := strings.TrimSpace(params.AudioCodec)
				if audioCodec == "" {
					params.AudioCodec = "copy"
				} else if !strings.EqualFold(audioCodec, "copy") {
					httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
					return nil, false
				}
			}
		}
	}
	if r.Method != http.MethodHead && h.mgr != nil {
		globalLimit := 0
		if h.cfg != nil {
			globalLimit = h.cfg.Snapshot().SimultaneousStreamLimit
		}
		userLimit := 0
		if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userLimit = pol.SimultaneousStreamLimit
		}
		if globalLimit > 0 || userLimit > 0 {
			callerID, _ := h.callerIdentity(r)
			if callerID == "" {
				callerID = params.UserID
			}
			release, ok := h.mgr.TryAcquireStreamSlotForUser(transcode.LogicalSessionKey(*params), callerID, globalLimit, userLimit)
			if !ok {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return nil, false
			}
			return release, true
		}
	}
	return noop, true
}

func effectiveStreamLimit(globalLimit, userLimit int) int {
	if globalLimit > 0 && userLimit > 0 {
		if userLimit < globalLimit {
			return userLimit
		}
		return globalLimit
	}
	if userLimit > 0 {
		return userLimit
	}
	return globalLimit
}

func effectiveRemoteBitrateLimit(globalLimit, userLimit int) int {
	if globalLimit > 0 && userLimit > 0 {
		if userLimit < globalLimit {
			return userLimit
		}
		return globalLimit
	}
	if userLimit > 0 {
		return userLimit
	}
	return globalLimit
}

func isRemoteClientRequest(r *http.Request, cfg *config.Config) bool {
	var subnets []string
	if cfg != nil {
		subnets = cfg.Snapshot().LocalNetworkSubnets
	}
	return !netutil.IsLocalOrSubnetRequest(r, subnets)
}

func writeHLSSourceError(w http.ResponseWriter, item *sqlite.ItemRecord, err error) {
	itemID := ""
	itemPath := ""
	if item != nil {
		itemID = item.ID
		itemPath = item.Path
	}
	switch {
	case errors.Is(err, errHLSInputPermission):
		logAndWritePermissionDenied(w, itemPath, err)
	case errors.Is(err, errHLSInputNotFound):
		httpx.Error(w, http.StatusNotFound, "media file missing on disk")
	case errors.Is(err, errHLSVideoTranscodeDisabled):
		httpx.Error(w, http.StatusForbidden, "video playback transcoding is disabled for this user")
	case errors.Is(err, errHLSInputForbidden):
		httpx.Error(w, http.StatusForbidden, "media file path is outside registered libraries or invalid")
	default:
		slog.Error("failed to resolve hls stream source", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusBadGateway, "failed to resolve stream url")
	}
}

func (h *Handler) resolveDeviceID(r *http.Request, q httpx.Query) string {
	queryDev := strings.TrimSpace(q.Get("DeviceId"))
	_, isAdmin := h.callerIdentity(r)
	if isAdmin && queryDev != "" {
		return queryDev
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
		if boundDev := strings.TrimSpace(ac.Client.DeviceID); boundDev != "" {
			return boundDev
		}
	}
	return queryDev
}

func scopePlaySessionID(playSessionID, callerUserID string, isAdmin bool) string {
	playSessionID = strings.TrimSpace(playSessionID)
	if playSessionID == "" || isAdmin || callerUserID == "" {
		return playSessionID
	}
	prefix := callerUserID + ":"
	if strings.HasPrefix(playSessionID, prefix) {
		return playSessionID
	}
	return prefix + playSessionID
}

// RegisterRoutes mounts all HLS, ActiveEncodings, Encoding, and LiveStreams endpoints on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, auth AuthFuncs) {
	h.auth = auth
	wrapAuth := auth.RequireAuth
	if wrapAuth == nil {
		wrapAuth = passthrough
	}
	wrapAdmin := auth.RequireAdmin
	if wrapAdmin == nil {
		wrapAdmin = wrapAuth
	}

	// Dynamic HLS Playlists & Segments (Go 1.22+ "GET" matches both GET and HEAD)
	mux.Handle("GET /Videos/{Id}/master.m3u8", wrapAuth(http.HandlerFunc(h.handleMasterPlaylist)))
	mux.Handle("GET /Videos/{Id}/main.m3u8", wrapAuth(http.HandlerFunc(h.handleMediaPlaylist)))
	mux.Handle("GET /Videos/{Id}/live.m3u8", wrapAuth(http.HandlerFunc(h.handleMediaPlaylist)))
	mux.Handle("GET /Videos/{Id}/hls1/{PlaylistId}/init.mp4", wrapAuth(http.HandlerFunc(h.handleInitSegment)))
	mux.Handle("GET /Videos/{Id}/hls/{PlaylistId}/init.mp4", wrapAuth(http.HandlerFunc(h.handleInitSegment)))
	mux.Handle("GET /Videos/{Id}/init.mp4", wrapAuth(http.HandlerFunc(h.handleInitSegment)))
	mux.Handle("GET /Videos/{Id}/hls1/{PlaylistId}/{Segment}", wrapAuth(http.HandlerFunc(h.handleSegment)))
	mux.Handle("GET /Videos/{Id}/hls/{PlaylistId}/{Segment}", wrapAuth(http.HandlerFunc(h.handleSegment)))
	mux.Handle("GET /Videos/{Id}/{MediaSourceId}/Subtitles/{Index}/subtitles.m3u8", wrapAuth(http.HandlerFunc(h.handleSubtitlePlaylist)))

	// Active Encodings Management
	mux.Handle("DELETE /Videos/ActiveEncodings", wrapAuth(http.HandlerFunc(h.handleDeleteActiveEncodings)))

	// Encoding Configuration & Hardware Codec Info
	mux.Handle("GET /Encoding/CodecInformation/Video", wrapAdmin(http.HandlerFunc(h.handleCodecInfoVideo)))
	mux.Handle("GET /Encoding/CodecConfiguration/Defaults", wrapAdmin(http.HandlerFunc(h.handleCodecConfigDefaults)))
	mux.Handle("POST /Encoding/FullSubtitleDeliveryEncode", wrapAdmin(http.HandlerFunc(h.handleFullSubtitleDeliveryEncode)))

	// LiveStreams
	mux.Handle("POST /LiveStreams/Open", wrapAuth(http.HandlerFunc(h.handleLiveStreamOpen)))
	mux.Handle("POST /LiveStreams/Close", wrapAuth(http.HandlerFunc(h.handleLiveStreamClose)))
	mux.Handle("POST /LiveStreams/MediaInfo", wrapAuth(http.HandlerFunc(h.handleLiveStreamMediaInfo)))
}

func (h *Handler) handleMasterPlaylist(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(r.PathValue("Id"))
	q := httpx.ParseQuery(r)

	item, src, err := h.resolveItemAndSource(r.Context(), itemID, q.Get("MediaSourceId"))
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "media item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve media item for master playlist", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve media item")
		return
	}
	if !h.canAccessItem(r, item) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	params, effectiveSrc, strmErr := h.buildSessionParamsCheckedWithSource(r, item, src, q)
	if strmErr != nil {
		writeHLSSourceError(w, item, strmErr)
		return
	}
	if h.mgr != nil {
		params = h.mgr.ApplyEncodingOptions(params)
	}
	promoteAV1SegmentContainer(&params)
	releaseSlot, ok := h.authorizeAndAcquireHLS(w, r, item, &params)
	if !ok {
		return
	}
	defer releaseSlot()

	width, height := extractVideoDimensions(effectiveSrc)
	if params.MaxWidth > 0 && (width == 0 || params.MaxWidth < width) {
		width = params.MaxWidth
	}
	if params.MaxHeight > 0 && (height == 0 || params.MaxHeight < height) {
		height = params.MaxHeight
	}
	bw := params.VideoBitrate + params.AudioBitrate
	if bw <= 0 {
		bw = 4_000_000
	}

	token := resolveRequestToken(r, q)
	preservedQuery := preserveQueryWithToken(r.URL.Query(), token)
	subtitles := extractTextSubtitles(item, effectiveSrc, token)

	var m3u8 string
	if isABREnabled(q) &&
		!strings.EqualFold(strings.TrimSpace(params.VideoCodec), "copy") &&
		!params.AudioOnly &&
		!strings.EqualFold(strings.TrimSpace(params.VideoCodec), "none") {
		if strings.TrimSpace(preservedQuery.Get("PlaySessionId")) == "" {
			preservedQuery.Set("PlaySessionId", guid.New())
		}
		variants := transcode.BuildABRVariants(width, height, params.VideoBitrate, params.AudioBitrate, params.VideoCodec, params.AudioCodec, preservedQuery)
		m3u8 = transcode.BuildABRMasterPlaylistWithOptions(variants, params.SegmentContainer, subtitles)
	} else {
		playlistVideoCodec := params.VideoCodec
		if strings.EqualFold(strings.TrimSpace(playlistVideoCodec), "copy") &&
			!strings.EqualFold(strings.TrimSpace(params.SubtitleMethod), "Encode") &&
			strings.TrimSpace(params.SourceVideoCodec) != "" {
			playlistVideoCodec = params.SourceVideoCodec
		}
		m3u8 = transcode.BuildMasterPlaylist(transcode.PlaylistParams{
			ItemID:           item.ID,
			DurationTicks:    resolveRuntimeTicks(item, effectiveSrc),
			SegmentDuration:  params.SegmentDuration,
			SegmentContainer: params.SegmentContainer,
			Bandwidth:        bw,
			Width:            width,
			Height:           height,
			VideoCodec:       playlistVideoCodec,
			AudioCodec:       params.AudioCodec,
			Query:            preservedQuery,
			Subtitles:        subtitles,
		})
	}

	w.Header().Set("Content-Type", "application/x-mpegURL; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(m3u8))
	}
}

func promoteAV1SegmentContainer(params *transcode.SessionParams) {
	if params == nil {
		return
	}
	vc := strings.ToLower(strings.TrimSpace(params.VideoCodec))
	sc := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(params.SegmentContainer), "."))
	if (vc == "av1" || vc == "av01") && (sc == "" || sc == "ts") {
		params.SegmentContainer = "m4s"
	}
}

func isABREnabled(q httpx.Query) bool {
	if b := q.Bool("abr"); b != nil && *b {
		return true
	}
	if b := q.Bool("EnableAdaptiveBitrate"); b != nil && *b {
		return true
	}
	return false
}

func (h *Handler) handleMediaPlaylist(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(r.PathValue("Id"))
	q := httpx.ParseQuery(r)

	item, src, err := h.resolveItemAndSource(r.Context(), itemID, q.Get("MediaSourceId"))
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "media item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve media item for master playlist", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve media item")
		return
	}
	if !h.canAccessItem(r, item) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	params, effectiveSrc, strmErr := h.buildSessionParamsCheckedWithSource(r, item, src, q)
	if strmErr != nil {
		writeHLSSourceError(w, item, strmErr)
		return
	}
	if h.mgr != nil {
		params = h.mgr.ApplyEncodingOptions(params)
	}
	promoteAV1SegmentContainer(&params)
	releaseSlot, ok := h.authorizeAndAcquireHLS(w, r, item, &params)
	if !ok {
		return
	}
	defer releaseSlot()
	if r.Method != http.MethodHead && h.mgr != nil {
		_, _ = h.mgr.RegisterSession(params)
	}

	token := resolveRequestToken(r, q)
	effectiveTicks := resolveRuntimeTicks(item, effectiveSrc)
	if effectiveTicks <= 0 && params.DurationSec > 0 {
		effectiveTicks = int64(params.DurationSec * float64(transcode.TicksPerSecond))
	}
	if params.StartTimeTicks > 0 && effectiveTicks > 0 {
		if params.StartTimeTicks < effectiveTicks {
			effectiveTicks -= params.StartTimeTicks
		} else {
			effectiveTicks = int64(params.SegmentDuration) * transcode.TicksPerSecond
		}
	}
	m3u8 := transcode.BuildMediaPlaylist(transcode.PlaylistParams{
		ItemID:           item.ID,
		PlaylistID:       "main",
		DurationTicks:    effectiveTicks,
		SegmentDuration:  params.SegmentDuration,
		SegmentContainer: params.SegmentContainer,
		Query:            preserveQueryWithToken(r.URL.Query(), token),
	})

	w.Header().Set("Content-Type", "application/x-mpegURL; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(m3u8))
	}
}

func (h *Handler) handleSubtitlePlaylist(w http.ResponseWriter, r *http.Request) {
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
		return
	}
	itemID := guid.Normalize(r.PathValue("Id"))
	msID := guid.Normalize(r.PathValue("MediaSourceId"))
	idx, err := strconv.Atoi(r.PathValue("Index"))
	if err != nil || idx < 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid subtitle index")
		return
	}

	item, src, err := h.resolveItemAndSource(r.Context(), itemID, msID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "media item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve media item for subtitle playlist", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve media item")
		return
	}
	if !h.canAccessItem(r, item) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	if !hasTextSubtitleStream(src, idx) {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}

	vttURI := "Stream.vtt"
	q := httpx.ParseQuery(r)
	addMap := true
	if b := q.Bool("addVttTimeMap"); b != nil {
		addMap = *b
	}
	token := resolveRequestToken(r, q)
	switch {
	case token != "" && addMap:
		vttURI += "?api_key=" + url.QueryEscape(token) + "&addVttTimeMap=true"
	case token != "":
		vttURI += "?api_key=" + url.QueryEscape(token)
	case addMap:
		vttURI += "?addVttTimeMap=true"
	}

	durSec := float64(resolveRuntimeTicks(item, src)) / float64(transcode.TicksPerSecond)
	m3u8 := transcode.BuildSubtitlePlaylist(durSec, vttURI)

	w.Header().Set("Content-Type", "application/x-mpegURL; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(m3u8))
	}
}

func hasTextSubtitleStream(src *sqlite.MediaSourceRecord, idx int) bool {
	if src == nil {
		return false
	}
	for _, st := range src.Streams {
		if st.StreamIndex == idx && strings.EqualFold(st.StreamType, "Subtitle") && isTextSubtitleCodec(st.Codec) {
			return true
		}
	}
	return false
}

func extractTextSubtitles(item *sqlite.ItemRecord, src *sqlite.MediaSourceRecord, apiKey string) []transcode.SubtitleTrackInfo {
	if item == nil || src == nil || len(src.Streams) == 0 {
		return nil
	}
	msID := src.ID
	if msID == "" {
		msID = item.ID
	}
	var out []transcode.SubtitleTrackInfo
	for _, st := range src.Streams {
		if !strings.EqualFold(st.StreamType, "Subtitle") || !isTextSubtitleCodec(st.Codec) {
			continue
		}
		uri := fmt.Sprintf("%s/Subtitles/%d/subtitles.m3u8", msID, st.StreamIndex)
		if apiKey != "" {
			uri += "?api_key=" + url.QueryEscape(apiKey)
		}
		title := strings.TrimSpace(st.DisplayTitle)
		if title == "" {
			title = strings.TrimSpace(st.Title)
		}
		if title == "" {
			title = strings.TrimSpace(st.Language)
		}
		out = append(out, transcode.SubtitleTrackInfo{
			Index:     st.StreamIndex,
			Language:  st.Language,
			Title:     title,
			IsDefault: st.IsDefault,
			IsForced:  st.IsForced,
			URI:       uri,
		})
	}
	return out
}

func isTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "vtt", "webvtt", "srt", "subrip", "ass", "ssa", "mov_text", "tx3g":
		return true
	default:
		return false
	}
}

func (h *Handler) handleSegment(w http.ResponseWriter, r *http.Request) {
	if h.mgr == nil {
		httpx.Error(w, http.StatusServiceUnavailable, "transcode manager unavailable")
		return
	}
	itemID := guid.Normalize(r.PathValue("Id"))
	segRaw := r.PathValue("Segment")
	segIdx, ext, err := transcode.ParseSegmentID(segRaw)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid segment id")
		return
	}
	switch ext {
	case "ts", "mp4", "m4s":
	default:
		httpx.Error(w, http.StatusBadRequest, "unsupported segment container: "+ext)
		return
	}

	q := httpx.ParseQuery(r)
	item, src, err := h.resolveItemAndSource(r.Context(), itemID, q.Get("MediaSourceId"))
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "media item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve media item for master playlist", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve media item")
		return
	}
	if !h.canAccessItem(r, item) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	params, strmErr := h.buildSessionParamsChecked(r, item, src, q)
	if strmErr != nil {
		writeHLSSourceError(w, item, strmErr)
		return
	}
	releaseSlot, ok := h.authorizeAndAcquireHLS(w, r, item, &params)
	if !ok {
		return
	}
	defer releaseSlot()
	if r.Method == http.MethodHead {
		switch ext {
		case "mp4", "m4s":
			w.Header().Set("Content-Type", "video/mp4")
		default:
			w.Header().Set("Content-Type", "video/mp2t")
		}
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.WriteHeader(http.StatusOK)
		return
	}
	params.SegmentContainer = ext

	segPath, err := h.mgr.GetSegment(r.Context(), params, segIdx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, params.InputPath, err)
			return
		}
		slog.Error("failed to generate hls segment", "item_id", itemID, "segment", segIdx, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to generate hls segment")
		return
	}

	switch ext {
	case "mp4", "m4s":
		w.Header().Set("Content-Type", "video/mp4")
	default:
		w.Header().Set("Content-Type", "video/mp2t")
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	serveHLSFile(w, r, segPath)
}

func (h *Handler) handleInitSegment(w http.ResponseWriter, r *http.Request) {
	if h.mgr == nil {
		httpx.Error(w, http.StatusServiceUnavailable, "transcode manager unavailable")
		return
	}
	itemID := guid.Normalize(r.PathValue("Id"))
	q := httpx.ParseQuery(r)
	item, src, err := h.resolveItemAndSource(r.Context(), itemID, q.Get("MediaSourceId"))
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "media item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve media item for init segment", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve media item")
		return
	}
	if !h.canAccessItem(r, item) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}

	params, strmErr := h.buildSessionParamsChecked(r, item, src, q)
	if strmErr != nil {
		writeHLSSourceError(w, item, strmErr)
		return
	}
	releaseSlot, ok := h.authorizeAndAcquireHLS(w, r, item, &params)
	if !ok {
		return
	}
	defer releaseSlot()
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.WriteHeader(http.StatusOK)
		return
	}
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(params.SegmentContainer), ".")) {
	case "mp4", "fmp4":
		params.SegmentContainer = "mp4"
	case "m4s":
		params.SegmentContainer = "m4s"
	default:
		params.SegmentContainer = "m4s"
	}

	initPath, err := h.mgr.GetInitSegment(r.Context(), params)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, params.InputPath, err)
			return
		}
		slog.Error("failed to generate hls init segment", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to generate hls init segment")
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	serveHLSFile(w, r, initPath)
}

func logAndWritePermissionDenied(w http.ResponseWriter, path string, err error) {
	slog.Error("permission denied reading media file",
		"path", path,
		"uid", os.Geteuid(),
		"gid", os.Getegid(),
		"error", err,
	)
	httpx.Error(w, http.StatusForbidden, "permission denied reading media file")
}

func serveHLSFile(w http.ResponseWriter, r *http.Request, filePath string) {
	f, err := os.Open(filePath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, filePath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "hls segment not found")
			return
		}
		slog.Error("failed to open hls segment", "path", filePath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to read hls segment")
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || stat.IsDir() {
		httpx.Error(w, http.StatusNotFound, "hls segment not found")
		return
	}
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
}

func (h *Handler) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	callerUserID, isAdmin := h.callerIdentity(r)
	rawPlaySessionID := strings.TrimSpace(q.Get("PlaySessionId"))
	rawDeviceID := strings.TrimSpace(q.Get("DeviceId"))
	deviceID := ""
	if rawPlaySessionID == "" || rawDeviceID != "" {
		deviceID = h.resolveDeviceID(r, q)
	}
	playSessionID := scopePlaySessionID(rawPlaySessionID, callerUserID, isAdmin)
	if h.mgr != nil {
		h.mgr.StopSessionsScoped(callerUserID, playSessionID, deviceID, isAdmin)
	}
	httpx.NoContent(w)
}

func (h *Handler) handleCodecInfoVideo(w http.ResponseWriter, r *http.Request) {
	var codecs []transcode.CodecInfo
	if h.mgr != nil {
		caps := h.mgr.Capabilities(r.Context())
		if caps != nil {
			codecs = caps.Codecs
		}
	}
	if codecs == nil {
		codecs = []transcode.CodecInfo{}
	}
	httpx.JSON(w, http.StatusOK, codecs)
}

// CodecConfigurationDefault represents an Emby /Encoding/CodecConfiguration/Defaults entry.
type CodecConfigurationDefault struct {
	CodecId            string `json:"CodecId"`
	IsEnabled          bool   `json:"IsEnabled"`
	Priority           int    `json:"Priority"`
	VideoMediaType     string `json:"VideoMediaType"`
	HardwareAccelType  string `json:"HardwareAccelType,omitempty"`
	ToneMappingMode    string `json:"ToneMappingMode,omitempty"`
	AllowHardwareAccel bool   `json:"AllowHardwareAccel"`
}

func (h *Handler) handleCodecConfigDefaults(w http.ResponseWriter, r *http.Request) {
	var defaults []CodecConfigurationDefault
	if h.mgr != nil {
		caps := h.mgr.Capabilities(r.Context())
		if caps != nil {
			for i, c := range caps.Codecs {
				defaults = append(defaults, CodecConfigurationDefault{
					CodecId:            c.ShortName,
					IsEnabled:          c.IsEnabledByDefault,
					Priority:           i + 1,
					VideoMediaType:     c.VideoMediaType,
					HardwareAccelType:  c.SecondaryFramework,
					ToneMappingMode:    "hable",
					AllowHardwareAccel: c.IsHardwareCodec,
				})
			}
		}
	}
	if defaults == nil {
		defaults = []CodecConfigurationDefault{}
	}
	httpx.JSON(w, http.StatusOK, defaults)
}

// GetSubtitleDeliveryEncodePreference returns the persisted subtitle delivery encoding preference.
func (h *Handler) GetSubtitleDeliveryEncodePreference(ctx context.Context) (SubtitleDeliveryEncodePreference, bool) {
	if h == nil {
		return SubtitleDeliveryEncodePreference{}, false
	}
	if h.userRepo != nil {
		if raw, err := h.userRepo.GetServerConfig(ctx, subtitleDeliveryEncodeConfigKey); err == nil && strings.TrimSpace(raw) != "" {
			var pref SubtitleDeliveryEncodePreference
			if json.Unmarshal([]byte(raw), &pref) == nil {
				return pref, true
			}
		}
	}
	h.subPrefMu.RLock()
	defer h.subPrefMu.RUnlock()
	if !h.subtitleDeliverySet {
		return SubtitleDeliveryEncodePreference{}, false
	}
	return h.subtitleDelivery, true
}

func (h *Handler) handleFullSubtitleDeliveryEncode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled                          *bool  `json:"Enabled"`
		EnableFullSubtitleDeliveryEncode *bool  `json:"EnableFullSubtitleDeliveryEncode"`
		SubtitleMethod                   string `json:"SubtitleMethod"`
		SubtitleCodec                    string `json:"SubtitleCodec"`
		AllowBurnIn                      *bool  `json:"AllowBurnIn"`
		DeviceId                         string `json:"DeviceId"`
	}
	if r.Body != nil {
		if err := httpx.DecodeJSONLimit(r, &body, 64<<10); err != nil && !errors.Is(err, io.EOF) {
			httpx.Error(w, http.StatusBadRequest, "invalid subtitle delivery encode payload")
			return
		}
	}

	q := httpx.ParseQuery(r)
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	} else if body.EnableFullSubtitleDeliveryEncode != nil {
		enabled = *body.EnableFullSubtitleDeliveryEncode
	} else if qv := strings.TrimSpace(q.Get("Enabled")); qv != "" {
		if parsed, err := strconv.ParseBool(qv); err == nil {
			enabled = parsed
		}
	}

	method := strings.TrimSpace(body.SubtitleMethod)
	if method == "" {
		method = strings.TrimSpace(q.Get("SubtitleMethod"))
	}
	codec := strings.TrimSpace(body.SubtitleCodec)
	if codec == "" {
		codec = strings.TrimSpace(q.Get("SubtitleCodec"))
	}
	deviceID := strings.TrimSpace(body.DeviceId)
	if deviceID == "" {
		deviceID = strings.TrimSpace(q.Get("DeviceId"))
	}
	if len([]rune(method)) > 64 || len([]rune(codec)) > 64 || len([]rune(deviceID)) > 128 {
		httpx.Error(w, http.StatusBadRequest, "subtitle delivery encode field exceeds maximum length")
		return
	}

	allowBurnIn := body.AllowBurnIn
	if allowBurnIn == nil {
		if qv := strings.TrimSpace(q.Get("AllowBurnIn")); qv != "" {
			if parsed, err := strconv.ParseBool(qv); err == nil {
				allowBurnIn = &parsed
			}
		}
	}

	updatedBy := ""
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
		updatedBy = guid.Normalize(ac.UserID())
	} else if h.auth.UserIDFromCtx != nil {
		updatedBy = guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}

	pref := SubtitleDeliveryEncodePreference{
		Enabled:        enabled,
		SubtitleMethod: method,
		SubtitleCodec:  codec,
		AllowBurnIn:    allowBurnIn,
		DeviceId:       deviceID,
		UpdatedBy:      updatedBy,
		UpdatedAt:      time.Now().UTC(),
	}

	if h.userRepo != nil {
		raw, err := json.Marshal(pref)
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, "failed to encode subtitle delivery preference")
			return
		}
		if err := h.userRepo.SetServerConfig(r.Context(), subtitleDeliveryEncodeConfigKey, string(raw)); err != nil {
			httpx.Error(w, http.StatusInternalServerError, "failed to persist subtitle delivery preference")
			return
		}
	}

	h.subPrefMu.Lock()
	h.subtitleDelivery = pref
	h.subtitleDeliverySet = true
	h.subPrefMu.Unlock()

	httpx.JSON(w, http.StatusOK, map[string]any{
		"Status":     "Accepted",
		"Message":    "Subtitle delivery encoding preference saved",
		"Preference": pref,
	})
}

type liveStreamOpenRequest struct {
	OpenToken           string `json:"OpenToken"`
	UserId              string `json:"UserId"`
	PlaySessionId       string `json:"PlaySessionId"`
	MaxStreamingBitrate int    `json:"MaxStreamingBitrate"`
	StartTimeTicks      int64  `json:"StartTimeTicks"`
	AudioStreamIndex    *int   `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int   `json:"SubtitleStreamIndex"`
	ItemId              string `json:"ItemId"`
	MediaSourceId       string `json:"MediaSourceId"`
	DirectPlayProtocols []string `json:"DirectPlayProtocols"`
}

type liveStreamOpenResponse struct {
	MediaSource dto.MediaSourceInfo `json:"MediaSource"`
}

func (h *Handler) handleLiveStreamOpen(w http.ResponseWriter, r *http.Request) {
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
		return
	}
	q := httpx.ParseQuery(r)
	var req liveStreamOpenRequest
	if r.Body != nil {
		_ = httpx.DecodeJSONLimit(r, &req, 0)
	}
	if req.OpenToken == "" {
		req.OpenToken = q.Get("OpenToken")
	}
	if req.ItemId == "" {
		req.ItemId = q.Get("ItemId")
	}
	if req.MediaSourceId == "" {
		req.MediaSourceId = q.Get("MediaSourceId")
	}
	if req.PlaySessionId == "" {
		req.PlaySessionId = q.Get("PlaySessionId")
	}
	if req.PlaySessionId == "" {
		req.PlaySessionId = guid.New()
	}
	if req.MaxStreamingBitrate <= 0 {
		req.MaxStreamingBitrate = q.Int("MaxStreamingBitrate", 0)
	}
	if req.StartTimeTicks <= 0 {
		req.StartTimeTicks = q.Int64("StartTimeTicks", 0)
	}
	if req.AudioStreamIndex == nil {
		if raw := strings.TrimSpace(q.Get("AudioStreamIndex")); raw != "" {
			if idx, err := strconv.Atoi(raw); err == nil {
				req.AudioStreamIndex = &idx
			}
		}
	}
	if req.SubtitleStreamIndex == nil {
		if raw := strings.TrimSpace(q.Get("SubtitleStreamIndex")); raw != "" {
			if idx, err := strconv.Atoi(raw); err == nil {
				req.SubtitleStreamIndex = &idx
			}
		}
	}

	req.ItemId = strings.TrimSpace(req.ItemId)
	req.OpenToken = strings.TrimSpace(req.OpenToken)
	if req.MaxStreamingBitrate < 0 {
		req.MaxStreamingBitrate = 0
	} else if req.MaxStreamingBitrate > maxHLSVideoBitrate {
		req.MaxStreamingBitrate = maxHLSVideoBitrate
	}
	if req.StartTimeTicks < 0 {
		req.StartTimeTicks = 0
	}

	liveID := guid.New()
	var msDTO dto.MediaSourceInfo
	var resolvedItem *sqlite.ItemRecord
	callerUserID, isAdmin := h.callerIdentity(r)
	scopedPlaySessionID := scopePlaySessionID(req.PlaySessionId, callerUserID, isAdmin)

	lookupID := req.ItemId
	fromOpenToken := false
	if lookupID == "" && req.OpenToken != "" {
		lookupID = req.OpenToken
		fromOpenToken = true
	}

	if lookupID != "" {
		if h.repo == nil {
			if fromOpenToken {
				httpx.Error(w, http.StatusBadRequest, "unsupported or unknown OpenToken")
				return
			}
		} else {
			item, src, err := h.resolveItemAndSource(r.Context(), guid.Normalize(lookupID), req.MediaSourceId)
			if errors.Is(err, sqlite.ErrNotFound) {
				if fromOpenToken {
					httpx.Error(w, http.StatusBadRequest, "unsupported or unknown OpenToken")
					return
				}
				httpx.Error(w, http.StatusNotFound, "media item not found")
				return
			}
			if err != nil {
				slog.Error("failed to resolve live stream item", "item_id", lookupID, "error", err)
				httpx.Error(w, http.StatusInternalServerError, "failed to resolve media item")
				return
			}
			if item != nil && !h.canAccessItem(r, item) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
			resolvedItem = item
			if item != nil {
				req.ItemId = item.ID
			}
			if src != nil {
				msDTO = sqlite.MediaSourceRecordsToDTO([]sqlite.MediaSourceRecord{*src})[0]
				msDTO.Type = "Default"
				if msDTO.Id == "" {
					msDTO.Id = item.ID
				}
			} else if item != nil {
				msDTO = dto.MediaSourceInfo{
					Id:                   item.ID,
					Name:                 item.Name,
					Path:                 item.Path,
					Protocol:             "File",
					Type:                 "Default",
					Container:            item.Container,
					SupportsDirectPlay:   true,
					SupportsDirectStream: true,
					SupportsTranscoding:  true,
					MediaStreams:         []dto.MediaStream{},
				}
			}
		}
	}

	if msDTO.Id == "" {
		msDTO = dto.MediaSourceInfo{
			Id:                   liveID,
			Name:                 "LiveStream",
			Protocol:             "Http",
			Type:                 "Default",
			IsInfiniteStream:     true,
			RequiresOpening:      true,
			RequiresClosing:      true,
			SupportsDirectPlay:   true,
			SupportsDirectStream: true,
			SupportsTranscoding:  true,
			MediaStreams:         []dto.MediaStream{},
		}
	}

	var userRemoteLimit int
	if pol, polAdmin := h.callerPolicy(r); !polAdmin && pol != nil {
		if !pol.EnableMediaPlayback {
			httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
			return
		}
		userRemoteLimit = pol.RemoteClientBitrateLimit
		if !pol.EnablePlaybackRemuxing {
			msDTO.SupportsDirectStream = false
		}
		isAudioItem := resolvedItem != nil && (strings.EqualFold(resolvedItem.Type, "Audio") ||
			strings.EqualFold(resolvedItem.Type, "AudioBook") ||
			strings.EqualFold(resolvedItem.MediaType, "Audio"))
		if isAudioItem {
			if !pol.EnableAudioPlaybackTranscoding {
				msDTO.SupportsTranscoding = false
			}
		} else {
			if !pol.EnableVideoPlaybackTranscoding {
				msDTO.SupportsTranscoding = false
			}
		}
	}

	effectiveBitrate := req.MaxStreamingBitrate
	if isRemoteClientRequest(r, h.cfg) {
		var globalRemote int
		if h.cfg != nil {
			globalRemote = h.cfg.Snapshot().RemoteClientBitrateLimit
		}
		if remoteCap := effectiveRemoteBitrateLimit(globalRemote, userRemoteLimit); remoteCap > 0 {
			if effectiveBitrate <= 0 || effectiveBitrate > remoteCap {
				effectiveBitrate = remoteCap
			}
		}
	}
	if effectiveBitrate > 0 && (msDTO.Bitrate <= 0 || effectiveBitrate < msDTO.Bitrate) {
		msDTO.Bitrate = effectiveBitrate
	}
	if req.AudioStreamIndex != nil && *req.AudioStreamIndex >= 0 {
		idx := *req.AudioStreamIndex
		msDTO.DefaultAudioStreamIndex = &idx
	}
	if req.SubtitleStreamIndex != nil && *req.SubtitleStreamIndex >= 0 {
		idx := *req.SubtitleStreamIndex
		msDTO.DefaultSubtitleStreamIndex = &idx
	}
	if resolvedItem != nil && msDTO.SupportsTranscoding && msDTO.TranscodingUrl == "" {
		tcQuery := url.Values{}
		if msDTO.Id != "" {
			tcQuery.Set("MediaSourceId", msDTO.Id)
		}
		tcQuery.Set("PlaySessionId", req.PlaySessionId)
		if effectiveBitrate > 0 {
			tcQuery.Set("VideoBitrate", strconv.Itoa(effectiveBitrate))
		}
		if req.AudioStreamIndex != nil && *req.AudioStreamIndex >= 0 {
			tcQuery.Set("AudioStreamIndex", strconv.Itoa(*req.AudioStreamIndex))
		}
		if req.SubtitleStreamIndex != nil && *req.SubtitleStreamIndex >= 0 {
			tcQuery.Set("SubtitleStreamIndex", strconv.Itoa(*req.SubtitleStreamIndex))
		}
		if req.StartTimeTicks > 0 {
			tcQuery.Set("StartTimeTicks", strconv.FormatInt(req.StartTimeTicks, 10))
		}
		msDTO.TranscodingUrl = fmt.Sprintf("/Videos/%s/master.m3u8?%s", resolvedItem.ID, tcQuery.Encode())
		msDTO.TranscodingSubProtocol = "hls"
		msDTO.TranscodingContainer = "ts"
	}

	now := time.Now().UTC()
	h.liveMu.Lock()
	h.pruneLiveStreamsLocked(now)
	if !isAdmin && callerUserID != "" {
		userCount := 0
		for _, existing := range h.liveStreams {
			if existing != nil && existing.UserID == callerUserID {
				userCount++
			}
		}
		if userCount >= maxLiveStreamsPerUser {
			h.liveMu.Unlock()
			httpx.Error(w, http.StatusTooManyRequests, "maximum number of active live streams per user reached")
			return
		}
	}
	h.liveStreams[liveID] = &liveStreamEntry{
		LiveStreamID:        liveID,
		PlaySessionID:       scopedPlaySessionID,
		UserID:              callerUserID,
		ItemID:              guid.Normalize(req.ItemId),
		MaxStreamingBitrate: effectiveBitrate,
		StartTimeTicks:      req.StartTimeTicks,
		AudioStreamIndex:    req.AudioStreamIndex,
		SubtitleStreamIndex: req.SubtitleStreamIndex,
		MediaSource:         msDTO,
		CreatedAt:           now,
	}
	h.liveMu.Unlock()

	respMS := h.sanitizeMediaSourceForCaller(r, msDTO)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"LiveStreamId": liveID,
		"MediaSource":  respMS,
	})
}

func (h *Handler) sanitizeMediaSourceForCaller(r *http.Request, ms dto.MediaSourceInfo) dto.MediaSourceInfo {
	uid, isAdmin := h.callerIdentity(r)
	hasAuth := uid != "" || isAdmin
	if !hasAuth {
		if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
			hasAuth = true
		}
	}
	if !hasAuth || isAdmin {
		return ms
	}
	if len(ms.MediaStreams) > 0 {
		ms.MediaStreams = append([]dto.MediaStream(nil), ms.MediaStreams...)
	}
	sources := []dto.MediaSourceInfo{ms}
	dto.SanitizeMediaSources(sources)
	return sources[0]
}

func (h *Handler) pruneLiveStreamsLocked(now time.Time) {
	cutoff := now.Add(-liveStreamTTL)
	for id, entry := range h.liveStreams {
		if entry == nil || entry.CreatedAt.Before(cutoff) {
			delete(h.liveStreams, id)
		}
	}
	for len(h.liveStreams) >= maxLiveStreams {
		var oldestID string
		var oldestTime time.Time
		for id, entry := range h.liveStreams {
			if oldestID == "" || entry.CreatedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = entry.CreatedAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(h.liveStreams, oldestID)
	}
}

type liveStreamCloseRequest struct {
	LiveStreamId string `json:"LiveStreamId"`
}

func (h *Handler) handleLiveStreamClose(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	liveID := q.Get("LiveStreamId")
	if liveID == "" && r.Body != nil {
		var req liveStreamCloseRequest
		_ = httpx.DecodeJSONLimit(r, &req, 0)
		liveID = req.LiveStreamId
	}

	callerUserID, isAdmin := h.callerIdentity(r)
	var playSessionID string
	if liveID != "" {
		h.liveMu.Lock()
		if entry, ok := h.liveStreams[liveID]; ok {
			if !isAdmin && (h.userRepo != nil || callerUserID != "" || entry.UserID != "") && (entry.UserID == "" || entry.UserID != callerUserID) {
				h.liveMu.Unlock()
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
			playSessionID = entry.PlaySessionID
			delete(h.liveStreams, liveID)
		}
		h.liveMu.Unlock()
	}
	if h.mgr != nil && playSessionID != "" {
		h.mgr.StopSessionsScoped(callerUserID, playSessionID, "", isAdmin)
	}
	httpx.NoContent(w)
}

func (h *Handler) handleLiveStreamMediaInfo(w http.ResponseWriter, r *http.Request) {
	q := httpx.ParseQuery(r)
	liveID := q.Get("LiveStreamId")
	if liveID == "" && r.Body != nil {
		var req liveStreamCloseRequest
		_ = httpx.DecodeJSONLimit(r, &req, 0)
		liveID = req.LiveStreamId
	}

	h.liveMu.RLock()
	entry, ok := h.liveStreams[liveID]
	h.liveMu.RUnlock()
	if !ok {
		httpx.Error(w, http.StatusNotFound, "live stream not found")
		return
	}
	callerUserID, isAdmin := h.callerIdentity(r)
	if !isAdmin && (h.userRepo != nil || callerUserID != "" || entry.UserID != "") && (entry.UserID == "" || entry.UserID != callerUserID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	httpx.JSON(w, http.StatusOK, liveStreamOpenResponse{MediaSource: h.sanitizeMediaSourceForCaller(r, entry.MediaSource)})
}

func (h *Handler) resolveItemAndSource(ctx context.Context, itemID, mediaSourceID string) (*sqlite.ItemRecord, *sqlite.MediaSourceRecord, error) {
	if h.repo == nil {
		return nil, nil, sqlite.ErrNotFound
	}
	item, err := h.repo.GetItemRecordByID(ctx, itemID)
	if err != nil {
		return nil, nil, err
	}
	sources, err := h.repo.GetMediaSourcesByItemID(ctx, itemID)
	if err != nil {
		return item, nil, err
	}
	if len(sources) > 0 {
		normMS := guid.Normalize(mediaSourceID)
		if normMS != "" {
			for i := range sources {
				if guid.Normalize(sources[i].ID) == normMS {
					return item, &sources[i], nil
				}
			}
		}
		return item, &sources[0], nil
	}
	return item, nil, nil
}

func isHLSPathWithinDir(rootDir, targetFile string) bool {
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

func resolveHLSAllowedDir(rawDir string) string {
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

func (h *Handler) isPathWithinRegisteredLibraries(ctx context.Context, realTarget string) bool {
	if realTarget == "" {
		return false
	}
	if h == nil || h.repo == nil {
		return h != nil && h.allowTestLocalPaths
	}
	libs, err := h.repo.ListLibraries(ctx)
	if err != nil {
		return false
	}
	cleanTarget := filepath.Clean(realTarget)
	hasRoots := false
	for _, lib := range libs {
		for _, rawRoot := range lib.Paths {
			dir := resolveHLSAllowedDir(rawRoot)
			if dir == "" {
				continue
			}
			hasRoots = true
			if isHLSPathWithinDir(dir, cleanTarget) {
				return true
			}
		}
	}
	if !hasRoots {
		return h.allowTestLocalPaths
	}
	return false
}

func (h *Handler) isAllowedSubtitlePath(ctx context.Context, realSub, itemMediaPath string) bool {
	if realSub == "" {
		return false
	}
	realSub = filepath.Clean(realSub)

	hasRegisteredLibs := false
	if h != nil && h.repo != nil {
		if libs, err := h.repo.ListLibraries(ctx); err == nil && len(libs) > 0 {
			for _, lib := range libs {
				for _, rawRoot := range lib.Paths {
					if dir := resolveHLSAllowedDir(rawRoot); dir != "" {
						hasRegisteredLibs = true
						if isHLSPathWithinDir(dir, realSub) {
							return true
						}
					}
				}
			}
		}
	}

	cacheDirs := []string{filepath.Join(os.TempDir(), "ambra-subtitles")}
	if h != nil && h.cfg != nil {
		cacheDirs = append(cacheDirs, h.cfg.SubtitleCacheDir())
		if snap := h.cfg.Snapshot(); strings.TrimSpace(snap.DataDir) != "" {
			cacheDirs = append(cacheDirs, filepath.Join(snap.DataDir, "cache", "subtitles"))
		}
	}
	for _, cd := range cacheDirs {
		if dir := resolveHLSAllowedDir(cd); dir != "" && isHLSPathWithinDir(dir, realSub) {
			return true
		}
	}

	if !hasRegisteredLibs && h != nil && h.allowTestLocalPaths {
		trimmedMedia := strings.TrimSpace(itemMediaPath)
		if trimmedMedia != "" && !isHTTPURL(trimmedMedia) {
			var mediaDir string
			if realMedia, err := filepath.EvalSymlinks(trimmedMedia); err == nil {
				mediaDir = filepath.Clean(filepath.Dir(realMedia))
			} else if d := resolveHLSAllowedDir(filepath.Dir(trimmedMedia)); d != "" {
				mediaDir = d
			}
			if mediaDir != "" && isHLSPathWithinDir(mediaDir, realSub) {
				return true
			}
		} else {
			return true
		}
	}

	return false
}

func (h *Handler) buildSessionParams(r *http.Request, item *sqlite.ItemRecord, src *sqlite.MediaSourceRecord, q httpx.Query) transcode.SessionParams {
	params, _ := h.buildSessionParamsChecked(r, item, src, q)
	return params
}

func (h *Handler) buildSessionParamsChecked(r *http.Request, item *sqlite.ItemRecord, src *sqlite.MediaSourceRecord, q httpx.Query) (transcode.SessionParams, error) {
	params, _, err := h.buildSessionParamsCheckedWithSource(r, item, src, q)
	return params, err
}

func (h *Handler) buildSessionParamsCheckedWithSource(r *http.Request, item *sqlite.ItemRecord, src *sqlite.MediaSourceRecord, q httpx.Query) (transcode.SessionParams, *sqlite.MediaSourceRecord, error) {
	inputPath := item.Path
	msID := item.ID
	if src != nil {
		if src.Path != "" {
			inputPath = src.Path
		}
		if src.ID != "" {
			msID = src.ID
		}
	}
	origMediaPath := inputPath
	allowLoopback := h != nil && h.allowLoopbackStrm
	sessionAllowLoopback := false
	sessionSubtitleAllowLoopback := false
	var strmErr error
	var inputHeaders map[string]string
	// Resolve .strm file to its target URL for FFmpeg input
	if strings.EqualFold(filepath.Ext(inputPath), ".strm") {
		var resolved string
		if realStrm, evalErr := filepath.EvalSymlinks(inputPath); evalErr != nil {
			if errors.Is(evalErr, os.ErrPermission) {
				strmErr = fmt.Errorf("%w: %w", errHLSInputPermission, evalErr)
			} else if os.IsNotExist(evalErr) && (h.streamResolverWithHeaders != nil || h.streamResolver != nil) {
				// Allow custom injected stream resolvers to handle virtual .strm paths and return 502 on failure.
			} else if !os.IsNotExist(evalErr) {
				strmErr = errHLSInputForbidden
			}
		} else {
			realStrm = filepath.Clean(realStrm)
			if !h.isPathWithinRegisteredLibraries(r.Context(), realStrm) {
				strmErr = errHLSInputForbidden
			} else if fi, stErr := os.Stat(realStrm); stErr != nil || fi.IsDir() || !fi.Mode().IsRegular() {
				strmErr = errHLSInputForbidden
			}
		}
		urlAllowLoopback := false
		if strmErr == nil {
			if h.streamResolverWithHeaders != nil {
				u, hdrs, err := h.streamResolverWithHeaders(r.Context(), inputPath)
				if err != nil {
					strmErr = err
				} else {
					resolved = strings.TrimSpace(u)
					inputHeaders = hdrs
				}
			} else if h.streamResolver != nil {
				u, err := h.streamResolver(r.Context(), inputPath)
				if err != nil {
					strmErr = err
				} else {
					resolved = strings.TrimSpace(u)
				}
			} else {
				resolved = readFirstLineURLWithOpts(inputPath, allowLoopback || h.hasStrmLoopbackAllowlist())
			}
			urlAllowLoopback = allowLoopback || h.isAllowedStrmLoopback(resolved)
			if strmErr == nil && resolved != "" && isSafeStrmURLWithOpts(resolved, urlAllowLoopback) {
				inputPath = resolved
				sessionAllowLoopback = urlAllowLoopback
			} else {
				inputPath = ""
				if strmErr == nil {
					strmErr = errors.New("invalid or blocked strm target url")
				}
			}
		} else {
			inputPath = ""
		}
		if strmErr == nil && isHTTPURL(inputPath) && src != nil && resolveRuntimeTicks(item, src) <= 0 {
			if probedSrc, _ := h.lazyProbeStrmSourceWithOpts(r.Context(), item, src, inputPath, inputHeaders, urlAllowLoopback); probedSrc != nil {
				src = probedSrc
			}
		}
	} else if isHTTPURL(inputPath) {
		urlAllowLoopback := allowLoopback || h.isAllowedStrmLoopback(inputPath)
		if !isSafeStrmURLWithOpts(inputPath, urlAllowLoopback) {
			inputPath = ""
			strmErr = errors.New("blocked upstream stream url")
		} else {
			sessionAllowLoopback = urlAllowLoopback
		}
	} else if strings.TrimSpace(inputPath) != "" {
		realIn, evalErr := filepath.EvalSymlinks(inputPath)
		if evalErr != nil {
			inputPath = ""
			if errors.Is(evalErr, os.ErrPermission) {
				strmErr = fmt.Errorf("%w: %w", errHLSInputPermission, evalErr)
			} else if os.IsNotExist(evalErr) {
				strmErr = errHLSInputNotFound
			} else {
				strmErr = errHLSInputForbidden
			}
		} else {
			realIn = filepath.Clean(realIn)
			if strings.EqualFold(filepath.Ext(realIn), ".strm") || !h.isPathWithinRegisteredLibraries(r.Context(), realIn) {
				inputPath = ""
				strmErr = errHLSInputForbidden
			} else if fi, stErr := os.Stat(realIn); stErr != nil || fi.IsDir() || !fi.Mode().IsRegular() {
				inputPath = ""
				if stErr != nil && errors.Is(stErr, os.ErrPermission) {
					strmErr = fmt.Errorf("%w: %w", errHLSInputPermission, stErr)
				} else {
					strmErr = errHLSInputForbidden
				}
			} else {
				inputPath = realIn
			}
		}
	}

	segDur := q.Int("SegmentLength", transcode.DefaultSegmentDuration)
	if segDur <= 0 {
		segDur = transcode.DefaultSegmentDuration
	}
	if segDur < minHLSSegmentLength {
		segDur = minHLSSegmentLength
	}
	if segDur > maxHLSSegmentLength {
		segDur = maxHLSSegmentLength
	}

	audioBitrate := q.Int("AudioBitrate", 192_000)
	if audioBitrate <= 0 {
		audioBitrate = 192_000
	}
	if audioBitrate > maxHLSAudioBitrate {
		audioBitrate = maxHLSAudioBitrate
	}
	maxStreamingBitrate := q.Int("MaxStreamingBitrate", 0)
	videoCodec := q.Get("VideoCodec")
	remoteLimit := 0
	isRemote := false
	{
		globalRemote := 0
		if h.cfg != nil {
			globalRemote = h.cfg.Snapshot().RemoteClientBitrateLimit
		}
		userRemote := 0
		if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userRemote = pol.RemoteClientBitrateLimit
		}
		remoteLimit = effectiveRemoteBitrateLimit(globalRemote, userRemote)
		if remoteLimit > 0 {
			isRemote = isRemoteClientRequest(r, h.cfg)
			if isRemote && (maxStreamingBitrate <= 0 || maxStreamingBitrate > remoteLimit) {
				maxStreamingBitrate = remoteLimit
			}
		}
	}
	srcBitrate := 0
	if src != nil {
		srcBitrate = src.Bitrate
	}
	isAudio := item != nil && (strings.EqualFold(item.Type, "Audio") || strings.EqualFold(item.Type, "AudioBook") || strings.EqualFold(item.MediaType, "Audio"))
	if remoteLimit > 0 && isRemote && !isAudio && (srcBitrate <= 0 || srcBitrate > remoteLimit) && strings.EqualFold(strings.TrimSpace(videoCodec), "copy") {
		if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil && !pol.EnableVideoPlaybackTranscoding {
			if strmErr == nil {
				strmErr = errHLSVideoTranscodeDisabled
			}
		} else {
			videoCodec = "h264"
		}
	}
	videoBitrate := q.Int("VideoBitrate", 0)
	if videoBitrate <= 0 && maxStreamingBitrate > 0 {
		videoBitrate = maxStreamingBitrate - audioBitrate
		if videoBitrate < 256_000 {
			videoBitrate = 256_000
		}
	} else if maxStreamingBitrate > 0 && videoBitrate+audioBitrate > maxStreamingBitrate {
		capped := maxStreamingBitrate - audioBitrate
		if capped < 256_000 {
			capped = 256_000
		}
		if capped < videoBitrate {
			videoBitrate = capped
		}
	}
	if videoBitrate > maxHLSVideoBitrate {
		videoBitrate = maxHLSVideoBitrate
	}

	audioCodec := sanitizeAudioCodec(q.Get("AudioCodec"))
	audioChannels := q.Int("TranscodingMaxAudioChannels", 2)
	if audioChannels <= 0 {
		audioChannels = 2
	}
	if audioChannels > maxHLSAudioChannels {
		audioChannels = maxHLSAudioChannels
	}

	var audioIdx *int
	if q.Has("AudioStreamIndex") {
		v := q.Int("AudioStreamIndex", -1)
		if v >= 0 {
			audioIdx = &v
		}
	}

	callerUserID, isAdmin := h.callerIdentity(r)
	deviceID := h.resolveDeviceID(r, q)

	var subIdx *int
	if q.Has("SubtitleStreamIndex") {
		v := q.Int("SubtitleStreamIndex", -1)
		if v >= 0 {
			subIdx = &v
		}
	}
	subMethod := strings.TrimSpace(q.Get("SubtitleMethod"))
	var subCodec, subPath string
	subRelIdx := 0
	selectedExternalSub := false
	if subIdx != nil && src != nil {
		embeddedSubIdx := 0
		for _, st := range src.Streams {
			if !strings.EqualFold(st.StreamType, "Subtitle") {
				continue
			}
			if st.StreamIndex == *subIdx {
				subCodec = st.Codec
				if st.IsExternal && strings.TrimSpace(st.Path) != "" {
					subPath = st.Path
					selectedExternalSub = true
				} else {
					subRelIdx = embeddedSubIdx
				}
				break
			}
			if !st.IsExternal {
				embeddedSubIdx++
			}
		}
	}

	if pref, hasPref := h.GetSubtitleDeliveryEncodePreference(r.Context()); hasPref {
		prefDevice := strings.TrimSpace(pref.DeviceId)
		prefCodec := strings.TrimSpace(pref.SubtitleCodec)
		deviceMatches := prefDevice == "" || strings.EqualFold(prefDevice, strings.TrimSpace(deviceID))
		codecMatches := prefCodec == "" || subCodec == "" || strings.EqualFold(prefCodec, strings.TrimSpace(subCodec))
		if deviceMatches && codecMatches {
			burnInDisabled := (pref.AllowBurnIn != nil && !*pref.AllowBurnIn) ||
				(!pref.Enabled && (pref.AllowBurnIn == nil || !*pref.AllowBurnIn))
			if burnInDisabled && strings.EqualFold(subMethod, "Encode") {
				subMethod = ""
			} else if subMethod == "" && subIdx != nil && pref.Enabled && (pref.AllowBurnIn == nil || *pref.AllowBurnIn) && strings.TrimSpace(pref.SubtitleMethod) != "" {
				subMethod = strings.TrimSpace(pref.SubtitleMethod)
			}
		}
	}

	if subPath != "" {
		if isHTTPURL(subPath) {
			subAllowLoopback := allowLoopback || h.isAllowedStrmLoopback(subPath)
			if !isSafeStrmURLWithOpts(subPath, subAllowLoopback) {
				subPath = ""
			} else if subAllowLoopback {
				sessionSubtitleAllowLoopback = true
			}
		} else {
			validLocalSub := false
			if !strings.EqualFold(filepath.Ext(subPath), ".strm") {
				if realSub, evalErr := filepath.EvalSymlinks(subPath); evalErr == nil {
					realSub = filepath.Clean(realSub)
					if !strings.EqualFold(filepath.Ext(realSub), ".strm") && h.isAllowedSubtitlePath(r.Context(), realSub, origMediaPath) {
						if fi, stErr := os.Stat(realSub); stErr == nil && !fi.IsDir() && fi.Mode().IsRegular() {
							subPath = realSub
							validLocalSub = true
						}
					}
				}
			}
			if !validLocalSub {
				subPath = ""
			}
		}
		if selectedExternalSub && subPath == "" && strings.EqualFold(subMethod, "Encode") {
			subMethod = ""
			subIdx = nil
		}
	}

	playSessionID := scopePlaySessionID(q.Get("PlaySessionId"), callerUserID, isAdmin)
	if !isAdmin && callerUserID != "" && playSessionID == "" {
		if deviceID != "" {
			playSessionID = callerUserID + ":" + deviceID + ":" + item.ID
		} else {
			playSessionID = callerUserID + ":" + item.ID + ":" + msID
		}
	}
	runtimeTicks := resolveRuntimeTicks(item, src)
	sourceVideoCodec := extractSourceVideoCodec(src)
	videoRangeType := extractVideoRangeType(src)
	stripDV := shouldStripDolbyVisionForHLSRequest(videoCodec, sourceVideoCodec, videoRangeType, q)
	return transcode.SessionParams{
		PlaySessionID:         playSessionID,
		DeviceID:              deviceID,
		UserID:                callerUserID,
		ItemID:                item.ID,
		MediaSourceID:         msID,
		InputPath:             inputPath,
		VideoCodec:            videoCodec,
		AudioCodec:            audioCodec,
		VideoBitrate:          videoBitrate,
		AudioBitrate:          audioBitrate,
		AudioChannels:         audioChannels,
		SourceAudioChannels:   extractSourceAudioChannels(src, audioIdx),
		MaxWidth:              q.Int("MaxWidth", 0),
		MaxHeight:             q.Int("MaxHeight", 0),
		StartTimeTicks:        q.Int64("StartTimeTicks", 0),
		AudioStreamIndex:      audioIdx,
		SubtitleStreamIndex:   subIdx,
		SubtitleRelativeIndex: subRelIdx,
		SubtitleMethod:        subMethod,
		SubtitleCodec:         subCodec,
		SubtitlePath:          subPath,
		IsHDR:                 extractVideoIsHDR(src),
		SourceVideoCodec:      sourceVideoCodec,
		VideoRangeType:        videoRangeType,
		StripDolbyVision:      stripDV,
		SegmentDuration:       segDur,
		SegmentContainer:      q.Get("SegmentContainer"),
		DurationSec:           float64(runtimeTicks) / float64(transcode.TicksPerSecond),
		InputHeaders:          inputHeaders,
		AllowLoopback:         sessionAllowLoopback,
		SubtitleAllowLoopback: sessionSubtitleAllowLoopback,
	}, src, strmErr
}

func extractSourceVideoCodec(src *sqlite.MediaSourceRecord) string {
	if src == nil {
		return ""
	}
	for _, st := range src.Streams {
		if strings.EqualFold(st.StreamType, "Video") {
			if c := strings.TrimSpace(st.Codec); c != "" {
				return c
			}
		}
	}
	return ""
}

func shouldStripDolbyVisionForHLSRequest(videoCodec, sourceVideoCodec, videoRangeType string, q httpx.Query) bool {
	if !strings.EqualFold(strings.TrimSpace(videoCodec), "copy") {
		return false
	}
	srcLower := strings.ToLower(strings.TrimSpace(sourceVideoCodec))
	if !strings.Contains(srcLower, "hevc") && !strings.Contains(srcLower, "h265") &&
		!strings.HasPrefix(srcLower, "hvc1") && !strings.HasPrefix(srcLower, "hev1") {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(videoRangeType)) {
	case "DOVIWITHHDR10", "DOVIWITHHDR10PLUS", "DOVIWITHHLG", "DOVIWITHSDR":
	default:
		return false
	}
	return !clientSupportsDolbyVision(q)
}

func clientSupportsDolbyVision(q httpx.Query) bool {
	if b := q.Bool("EnableDolbyVision"); b != nil {
		return *b
	}
	if b := q.Bool("StripDolbyVision"); b != nil {
		return !*b
	}
	for _, key := range []string{"hevc-videorangetype", "VideoRangeType", "VideoCodec", "SupportedVideoCodecs"} {
		v := strings.ToLower(strings.TrimSpace(q.Get(key)))
		if strings.Contains(v, "dovi") || strings.Contains(v, "dolby") || strings.Contains(v, "dvhe") || strings.Contains(v, "dvh1") {
			return true
		}
	}
	return false
}

func isHTTPURL(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func isHDRVideoRange(videoRange string) bool {
	vr := strings.ToUpper(strings.TrimSpace(videoRange))
	if vr == "" || vr == "SDR" {
		return false
	}
	for _, kw := range []string{"HDR", "HLG", "DOVI", "DOLBY", "PQ", "BT2020", "SMPTEST2084", "ARIB"} {
		if strings.Contains(vr, kw) {
			return true
		}
	}
	return false
}

func extractVideoIsHDR(src *sqlite.MediaSourceRecord) bool {
	if src == nil {
		return false
	}
	for _, st := range src.Streams {
		if strings.EqualFold(st.StreamType, "Video") && (isHDRVideoRange(st.VideoRange) || isHDRVideoRange(st.VideoRangeType)) {
			return true
		}
	}
	return false
}

func extractVideoRangeType(src *sqlite.MediaSourceRecord) string {
	if src == nil {
		return ""
	}
	for _, st := range src.Streams {
		if !strings.EqualFold(st.StreamType, "Video") {
			continue
		}
		if vrt := strings.TrimSpace(st.VideoRangeType); vrt != "" {
			return vrt
		}
		if vr := strings.TrimSpace(st.VideoRange); vr != "" {
			return vr
		}
	}
	return ""
}

func extractSourceAudioChannels(src *sqlite.MediaSourceRecord, audioIdx *int) int {
	if src == nil {
		return 0
	}
	if audioIdx != nil {
		for _, st := range src.Streams {
			if strings.EqualFold(st.StreamType, "Audio") && st.StreamIndex == *audioIdx && st.Channels > 0 {
				return st.Channels
			}
		}
	}
	firstChannels := 0
	for _, st := range src.Streams {
		if !strings.EqualFold(st.StreamType, "Audio") || st.Channels <= 0 {
			continue
		}
		if st.IsDefault {
			return st.Channels
		}
		if firstChannels == 0 {
			firstChannels = st.Channels
		}
	}
	return firstChannels
}

func (h *Handler) lazyProbeStrmSource(ctx context.Context, item *sqlite.ItemRecord, src *sqlite.MediaSourceRecord, resolvedURL string) (*sqlite.MediaSourceRecord, error) {
	allowLoopback := h != nil && (h.allowLoopbackStrm || h.isAllowedStrmLoopback(resolvedURL))
	return h.lazyProbeStrmSourceWithOpts(ctx, item, src, resolvedURL, nil, allowLoopback)
}

func (h *Handler) lazyProbeStrmSourceWithOpts(ctx context.Context, item *sqlite.ItemRecord, src *sqlite.MediaSourceRecord, resolvedURL string, headers map[string]string, allowLoopback bool) (*sqlite.MediaSourceRecord, error) {
	if h == nil || h.repo == nil || item == nil || src == nil || strings.TrimSpace(item.ID) == "" || strings.TrimSpace(resolvedURL) == "" {
		return nil, nil
	}
	val, err, _ := h.probeGroup.Do(item.ID, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lazyStrmProbeTimeout)
		defer cancel()

		var (
			res *scanner.ProbeResult
			err error
		)
		if h.probeFunc != nil {
			res, err = h.probeFunc(probeCtx, resolvedURL)
		} else {
			ffprobePath := ""
			if h.cfg != nil {
				ffprobePath = strings.TrimSpace(h.cfg.Snapshot().FFprobePath)
			}
			if ffprobePath == "" {
				return nil, nil
			}
			if _, lpErr := exec.LookPath(ffprobePath); lpErr != nil {
				return nil, nil
			}
			res, err = probeRemoteStrmWithFFprobe(probeCtx, ffprobePath, resolvedURL, headers, allowLoopback)
		}
		if err != nil || res == nil || res.RuntimeTicks <= 0 {
			return nil, err
		}

		updated := *src
		updated.RuntimeTicks = res.RuntimeTicks
		if res.Bitrate > 0 {
			updated.Bitrate = res.Bitrate
		}
		if c := strings.TrimSpace(res.Container); c != "" {
			updated.Container = c
		}
		if res.Size > 0 {
			updated.Size = res.Size
		}
		if merged := mergeProbedStreams(item.ID, updated.ID, src.Streams, res.Streams); len(merged) > 0 {
			updated.Streams = merged
		}
		if upErr := h.repo.UpsertMediaSourceAndStreams(probeCtx, item.ID, updated); upErr != nil {
			slog.Warn("hls lazy strm probe failed to persist media source", "item_id", item.ID, "error", upErr)
			return nil, upErr
		}
		if item.RuntimeTicks == nil || *item.RuntimeTicks <= 0 {
			itemCopy := *item
			rt := res.RuntimeTicks
			itemCopy.RuntimeTicks = &rt
			if strings.TrimSpace(itemCopy.Container) == "" && strings.TrimSpace(updated.Container) != "" {
				itemCopy.Container = updated.Container
			}
			_ = h.repo.UpsertItem(probeCtx, &itemCopy)
		}
		return &updated, nil
	})
	if err != nil || val == nil {
		return nil, err
	}
	if updated, ok := val.(*sqlite.MediaSourceRecord); ok {
		return updated, nil
	}
	return nil, nil
}

const maxHLSLazyProbeOutputBytes = 4 << 20

type limitedHLSLazyProbeBuf struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedHLSLazyProbeBuf) Write(p []byte) (int, error) {
	if l.max <= 0 {
		l.truncated = true
		return len(p), nil
	}
	rem := l.max - l.buf.Len()
	if rem <= 0 {
		l.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = l.buf.Write(p[:rem])
		l.truncated = true
		return len(p), nil
	}
	_, _ = l.buf.Write(p)
	return len(p), nil
}

func probeRemoteStrmWithFFprobe(ctx context.Context, ffprobePath, resolvedURL string, headers map[string]string, allowLoopback bool) (*scanner.ProbeResult, error) {
	proxy, err := transcode.StartLoopbackStreamProxy(transcode.LoopbackProxyOptions{
		TargetURL:        resolvedURL,
		Headers:          headers,
		AllowPrivateLAN:  true,
		DisallowLoopback: !allowLoopback,
	})
	if err != nil {
		return nil, err
	}
	defer proxy.Close()

	args := netutil.FilterFFmpegArgs(ffprobePath, []string{
		"-v", "quiet",
		"-protocol_whitelist", "http,https,tcp,tls,crypto",
		"-follow_redirects", "0",
		"-rw_timeout", "15000000",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_chapters",
		"--",
		proxy.URL(),
	})
	cmd := exec.CommandContext(ctx, ffprobePath, args...)
	stdout := &limitedHLSLazyProbeBuf{max: maxHLSLazyProbeOutputBytes}
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	if stdout.truncated {
		return nil, fmt.Errorf("ffprobe output exceeds maximum size of %d bytes", maxHLSLazyProbeOutputBytes)
	}
	return scanner.ParseFFprobeJSON(stdout.buf.Bytes())
}

func mergeProbedStreams(itemID, mediaSourceID string, existing []sqlite.MediaStreamRecord, probed []scanner.ProbedStream) []sqlite.MediaStreamRecord {
	if len(probed) == 0 {
		return existing
	}
	out := make([]sqlite.MediaStreamRecord, 0, len(probed)+len(existing))
	maxIdx := -1
	for _, ps := range probed {
		if ps.Index > maxIdx {
			maxIdx = ps.Index
		}
		out = append(out, sqlite.MediaStreamRecord{
			MediaSourceID:      mediaSourceID,
			ItemID:             itemID,
			StreamIndex:        ps.Index,
			StreamType:         ps.StreamType,
			Codec:              ps.Codec,
			Language:           ps.Language,
			SubVariant:         ps.SubVariant,
			DisplayTitle:       ps.DisplayTitle,
			Title:              ps.Title,
			Width:              ps.Width,
			Height:             ps.Height,
			VideoRange:         ps.VideoRange,
			VideoRangeType:     ps.VideoRangeType,
			BitDepth:           ps.BitDepth,
			Profile:            ps.Profile,
			Level:              ps.Level,
			AverageFrameRate:   ps.AverageFrameRate,
			AspectRatio:        ps.AspectRatio,
			AudioLayout:        ps.AudioLayout,
			AudioSpatialFormat: ps.AudioSpatialFormat,
			Channels:           ps.Channels,
			SampleRate:         ps.SampleRate,
			Bitrate:            ps.Bitrate,
			IsDefault:          ps.IsDefault,
			IsForced:           ps.IsForced,
			IsExternal:         ps.IsExternal,
		})
	}
	for _, st := range existing {
		if !st.IsExternal || !strings.EqualFold(st.StreamType, "Subtitle") {
			continue
		}
		copySt := st
		copySt.MediaSourceID = mediaSourceID
		copySt.ItemID = itemID
		if copySt.StreamIndex <= maxIdx {
			maxIdx++
			copySt.StreamIndex = maxIdx
		} else {
			maxIdx = copySt.StreamIndex
		}
		out = append(out, copySt)
	}
	return out
}

func resolveRuntimeTicks(item *sqlite.ItemRecord, src *sqlite.MediaSourceRecord) int64 {
	if src != nil && src.RuntimeTicks > 0 {
		return src.RuntimeTicks
	}
	if item != nil && item.RuntimeTicks != nil && *item.RuntimeTicks > 0 {
		return *item.RuntimeTicks
	}
	return 0
}

func extractVideoDimensions(src *sqlite.MediaSourceRecord) (int, int) {
	if src == nil {
		return 0, 0
	}
	for _, st := range src.Streams {
		if st.StreamType == "Video" && st.Width > 0 && st.Height > 0 {
			return st.Width, st.Height
		}
	}
	return 0, 0
}

func preserveQuery(raw url.Values) url.Values {
	out := make(url.Values, len(raw))
	for k, v := range raw {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func preserveQueryWithToken(raw url.Values, token string) url.Values {
	out := preserveQuery(raw)
	if token == "" {
		return out
	}
	for k, v := range out {
		if strings.EqualFold(k, "api_key") && len(v) > 0 && strings.TrimSpace(v[0]) != "" {
			return out
		}
	}
	out.Set("api_key", token)
	return out
}

func resolveRequestToken(r *http.Request, q httpx.Query) string {
	if tok := strings.TrimSpace(q.Get("api_key")); tok != "" {
		return tok
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
		if tok := strings.TrimSpace(ac.Token); tok != "" {
			return tok
		}
	}
	if tok := strings.TrimSpace(middleware.ExtractClientInfo(r).Token); tok != "" {
		return tok
	}
	return ""
}

func readFirstLineURL(strmPath string) string {
	return readFirstLineURLWithOpts(strmPath, false)
}

func readFirstLineURLWithOpts(strmPath string, allowLoopback bool) string {
	f, err := os.Open(strmPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimPrefix(sc.Text(), "\uFEFF")
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			candidate := strings.ReplaceAll(line, " ", "%20")
			u, err := url.Parse(candidate)
			if err != nil || u.Host == "" {
				return ""
			}
			scheme := strings.ToLower(u.Scheme)
			if scheme != "http" && scheme != "https" {
				return ""
			}
			if isBlockedStrmHostWithOpts(u.Hostname(), allowLoopback) {
				return ""
			}
			return candidate
		}
	}
	return ""
}

func sanitizeAudioCodec(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "copy", "aac", "mp3", "opus", "ac3", "eac3", "flac":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "aac"
	}
}

func isSafeStrmURL(rawURL string) bool {
	return isSafeStrmURLWithOpts(rawURL, false)
}

func isSafeStrmURLWithOpts(rawURL string, allowLoopback bool) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if isBlockedStrmHostWithOpts(u.Hostname(), allowLoopback) {
		return false
	}
	if allowLoopback {
		return netutil.ValidateRemoteURL(rawURL, true) == nil
	}
	return netutil.ValidateRemoteURLNoLoopback(rawURL, true) == nil
}

func isBlockedStrmHost(host string) bool {
	return isBlockedStrmHostWithOpts(host, false)
}

func isBlockedStrmHostWithOpts(host string, allowLoopback bool) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return true
	}
	if h == "metadata.google.internal" || h == "metadata" || h == "instance-data" {
		return true
	}
	if !allowLoopback && (h == "localhost" || strings.HasSuffix(h, ".localhost")) {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
			return true
		}
		if !allowLoopback && addr.IsLoopback() {
			return true
		}
	}
	return false
}

func itemHasAnyAllowedTag(ctx context.Context, repo *sqlite.LibraryRepo, rec *sqlite.ItemRecord, allowedTags []string) bool {
	allowSet := make(map[string]bool, len(allowedTags))
	for _, t := range allowedTags {
		if s := strings.ToLower(strings.TrimSpace(t)); s != "" {
			allowSet[s] = true
		}
	}
	if len(allowSet) == 0 {
		return true
	}
	if repo == nil || rec == nil {
		return false
	}
	checkDTO := func(id string) bool {
		if strings.TrimSpace(id) == "" {
			return false
		}
		it, err := repo.GetItemByID(ctx, "", "", id)
		if err != nil || it == nil {
			return false
		}
		for _, tg := range it.Tags {
			if allowSet[strings.ToLower(strings.TrimSpace(tg))] {
				return true
			}
		}
		return false
	}
	if checkDTO(rec.ID) {
		return true
	}
	if rec.SeriesID != "" && checkDTO(rec.SeriesID) {
		return true
	}
	return false
}

func passthrough(next http.Handler) http.Handler { return next }
