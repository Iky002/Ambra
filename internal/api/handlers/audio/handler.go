package audio

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	ticksPerSecond               = 10_000_000
	maxAudioBitrate              = 1_536_000
	maxAudioChannels             = 8
	maxAudioSampleRate           = 192_000
	maxConcurrentAudioTranscodes = 8
	defaultAudioBrowserUA        = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

// LyricMetadata holds parsed LRC header tags.
type LyricMetadata struct {
	Artist   string `json:"Artist,omitempty"`
	Album    string `json:"Album,omitempty"`
	Title    string `json:"Title,omitempty"`
	Author   string `json:"Author,omitempty"`
	IsSynced bool   `json:"IsSynced"`
}

// LyricLine represents a single timestamped lyric line in Emby/Jellyfin LyricDto format.
type LyricLine struct {
	Text  string `json:"Text"`
	Start *int64 `json:"Start,omitempty"` // Emby ticks (10,000,000 = 1s)
}

// LyricDto is the response payload for GET /Audio/{Id}/Lyrics.
type LyricDto struct {
	Metadata LyricMetadata `json:"Metadata"`
	Lyrics   []LyricLine   `json:"Lyrics"`
}

var errAudioPathForbidden = errors.New("audio file path outside configured libraries")

type strmLoopbackAllowlister interface {
	IsAllowedLoopbackHost(rawURL string) bool
}

// Handler serves audio direct streams, universal audio streaming/transcoding, dynamic audio HLS, and lyrics.
type Handler struct {
	repo                      *sqlite.LibraryRepo
	userRepo                  *sqlite.UserRepo
	cfg                       *config.Config
	transcodeMgr              *transcode.Manager
	registry                  *plugins.Registry
	auth                      AuthFuncs
	streamResolver            func(ctx context.Context, rawPath string) (string, error)
	streamResolverFull        func(ctx context.Context, rawPath string) (string, bool, error)
	streamResolverWithHeaders func(ctx context.Context, rawPath string) (*plugins.StreamResolveResult, error)
	httpClient                *http.Client
	customProxyClient         bool
	transcodeSem              chan struct{}
	activePipeStreams         atomic.Int64
}

// New constructs an Audio API handler.
func New(repo *sqlite.LibraryRepo, cfg *config.Config) *Handler {
	return &Handler{
		repo:         repo,
		cfg:          cfg,
		httpClient:   netutil.NewSafeHTTPClientNoLoopback(0, true),
		transcodeSem: make(chan struct{}, maxConcurrentAudioTranscodes),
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

func (h *Handler) validateRemoteAudioURL(targetURL string) error {
	if h != nil && (h.customProxyClient || h.isAllowedStrmLoopback(targetURL)) {
		return netutil.ValidateRemoteURL(targetURL, true)
	}
	return netutil.ValidateRemoteURLNoLoopback(targetURL, true)
}

// SetUserRepo attaches a UserRepo for per-user library access control on audio streams and lyrics.
func (h *Handler) SetUserRepo(userRepo *sqlite.UserRepo) {
	h.userRepo = userRepo
}

// SetTranscodeManager attaches the shared transcode Manager for global stream limit coordination and dynamic audio HLS.
func (h *Handler) SetTranscodeManager(mgr *transcode.Manager) {
	h.transcodeMgr = mgr
}

// SetStreamResolver attaches a resolver (e.g. playback.Engine.ResolveStream) for .strm audio files.
func (h *Handler) SetStreamResolver(fn func(ctx context.Context, rawPath string) (string, error)) {
	h.streamResolver = fn
}

// SetStreamResolverFull attaches a resolver returning (targetURL, is302, err) for .strm audio files.
func (h *Handler) SetStreamResolverFull(fn func(ctx context.Context, rawPath string) (string, bool, error)) {
	h.streamResolverFull = fn
}

// SetStreamResolverWithHeaders attaches a full resolver returning URL, custom HTTP headers, and Is302 flag.
func (h *Handler) SetStreamResolverWithHeaders(fn func(ctx context.Context, rawPath string) (*plugins.StreamResolveResult, error)) {
	h.streamResolverWithHeaders = fn
}

// SetProxyClient overrides the HTTP client used for remote STRM audio reverse-proxying (primarily for testing).
func (h *Handler) SetProxyClient(client *http.Client) {
	if client != nil {
		h.httpClient = client
		h.customProxyClient = true
	}
}

// CanAccessLibrary returns true if userID is permitted to access libraryID.
func (h *Handler) CanAccessLibrary(ctx context.Context, userID, libraryID string) bool {
	if h.userRepo == nil || libraryID == "" {
		return true
	}
	if strings.TrimSpace(userID) == "" {
		return false
	}
	u, err := h.userRepo.GetUserByID(ctx, guid.Normalize(userID))
	if err != nil || u == nil {
		return false
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return true
	}
	if h.repo != nil {
		return h.repo.CanUserAccessLibrary(ctx, u.Policy, libraryID)
	}
	if u.Policy.EnableAllFolders {
		return true
	}
	normLib := guid.Normalize(libraryID)
	for _, fid := range u.Policy.EnabledFolders {
		if guid.Normalize(fid) == normLib {
			return true
		}
	}
	return false
}

func (h *Handler) callerPolicy(r *http.Request) (*dto.UserPolicy, string, bool) {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() {
			return nil, guid.Normalize(ac.UserID()), true
		}
		uid := guid.Normalize(ac.UserID())
		if h.userRepo != nil && uid != "" {
			if u, err := h.userRepo.GetUserByID(r.Context(), uid); err == nil && u != nil {
				if u.IsAdmin || u.Policy.IsAdministrator {
					return nil, uid, true
				}
				pol := u.Policy
				return &pol, uid, false
			}
		}
		if ac.User != nil {
			pol := ac.User.Policy
			return &pol, uid, false
		}
	}
	if h.auth.UserIDFromCtx != nil {
		uid := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if uid != "" && h.userRepo != nil {
			if u, err := h.userRepo.GetUserByID(r.Context(), uid); err == nil && u != nil {
				if u.IsAdmin || u.Policy.IsAdministrator {
					return nil, uid, true
				}
				pol := u.Policy
				return &pol, uid, false
			}
		}
		return nil, uid, false
	}
	return nil, "", false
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

func (h *Handler) checkAudioItemTypeAllowed(w http.ResponseWriter, r *http.Request, itemID string) bool {
	if h.repo == nil {
		return true
	}
	rec, recErr := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(recErr, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "audio item not found")
		return false
	}
	if recErr != nil {
		slog.Error("failed to load audio item", "item_id", itemID, "error", recErr)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve audio path")
		return false
	}
	if rec != nil && (strings.EqualFold(rec.Type, "Book") || strings.EqualFold(rec.MediaType, "Book") ||
		strings.EqualFold(rec.Type, "Photo") || strings.EqualFold(rec.MediaType, "Photo")) {
		httpx.Error(w, http.StatusForbidden, "book and photo items cannot be streamed via audio endpoint")
		return false
	}
	return true
}

func (h *Handler) canPlayMedia(r *http.Request) bool {
	pol, _, isAdmin := h.callerPolicy(r)
	if isAdmin || pol == nil {
		return true
	}
	return pol.EnableMediaPlayback
}

func matchesBlockUnratedAudio(itemType, mediaType string, blockUnrated []string) bool {
	for _, b := range blockUnrated {
		t := strings.TrimSpace(b)
		if t == "" {
			continue
		}
		if t == "*" || strings.EqualFold(t, "All") || strings.EqualFold(t, itemType) || (mediaType != "" && strings.EqualFold(t, mediaType)) {
			return true
		}
		if strings.EqualFold(t, "Music") && (strings.EqualFold(itemType, "Audio") || strings.EqualFold(itemType, "MusicAlbum") || strings.EqualFold(itemType, "MusicArtist") || strings.EqualFold(mediaType, "Audio")) {
			return true
		}
	}
	return false
}

func isLocalOrSubnetAudioRequest(r *http.Request, subnets []string) bool {
	return netutil.IsLocalOrSubnetRequest(r, subnets)
}

func (h *Handler) canAccessItem(r *http.Request, itemID string) bool {
	if h.repo == nil {
		return true
	}
	if h.userRepo == nil {
		if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.User != nil && !ac.IsAdmin() {
			rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
			if errors.Is(err, sqlite.ErrNotFound) {
				return true
			}
			if err != nil || rec == nil {
				return false
			}
			pol := ac.User.Policy
			if rec.LibraryID != "" && !h.repo.CanUserAccessLibrary(r.Context(), pol, rec.LibraryID) {
				return false
			}
			blocked, err := h.repo.IsItemBlockedByPolicy(r.Context(), rec, pol)
			return err == nil && !blocked
		}
		return true
	}
	var callerID string
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() {
			return true
		}
		callerID = guid.Normalize(ac.UserID())
	} else if h.auth.UserIDFromCtx != nil {
		callerID = guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}
	if callerID == "" {
		return false
	}
	rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return true
	}
	if err != nil || rec == nil {
		return false
	}
	if rec.LibraryID != "" && !h.CanAccessLibrary(r.Context(), callerID, rec.LibraryID) {
		return false
	}
	u, err := h.userRepo.GetUserByID(r.Context(), callerID)
	if err != nil || u == nil {
		return false
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return true
	}
	blocked, err := h.repo.IsItemBlockedByPolicy(r.Context(), rec, u.Policy)
	return err == nil && !blocked
}

// RegisterRoutes mounts all /Audio/* endpoints on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, auth AuthFuncs) {
	h.auth = auth
	wrapAuth := auth.RequireAuth
	if wrapAuth == nil {
		wrapAuth = passthrough
	}

	// Note: In Go 1.22+ ServeMux, "GET ..." automatically matches both GET and HEAD.
	mux.Handle("GET /Audio/{Id}/Lyrics", wrapAuth(http.HandlerFunc(h.handleLyrics)))
	mux.Handle("GET /Audio/{Id}/hls1/{PlaylistId}/{Segment}", wrapAuth(http.HandlerFunc(h.handleAudioHLSSegment)))
	mux.Handle("GET /Audio/{Id}/hls/{PlaylistId}/{Segment}", wrapAuth(http.HandlerFunc(h.handleAudioHLSSegment)))
	mux.Handle("GET /Audio/{Id}/{File}", wrapAuth(http.HandlerFunc(h.handleAudioFile)))
}

func (h *Handler) handleAudioFile(w http.ResponseWriter, r *http.Request) {
	fileSeg := strings.ToLower(r.PathValue("File"))
	switch {
	case fileSeg == "lyrics":
		h.handleLyrics(w, r)
	case fileSeg == "master.m3u8" || fileSeg == "main.m3u8" || fileSeg == "live.m3u8":
		h.handleAudioHLSPlaylist(w, r, fileSeg)
	case fileSeg == "stream" || strings.HasPrefix(fileSeg, "stream."):
		h.handleDirectStream(w, r)
	case fileSeg == "universal" || strings.HasPrefix(fileSeg, "universal."):
		ext := ""
		if dot := strings.LastIndexByte(fileSeg, '.'); dot != -1 {
			ext = fileSeg[dot+1:]
		}
		h.handleUniversal(w, r, ext)
	default:
		httpx.Error(w, http.StatusNotFound, "unsupported audio endpoint")
	}
}

func (h *Handler) handleDirectStream(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
		return
	}
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	var itemRec *sqlite.ItemRecord
	if h.repo != nil {
		rec, err := h.repo.GetItemRecordByID(r.Context(), itemID)
		if errors.Is(err, sqlite.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "audio item not found")
			return
		}
		if err != nil {
			slog.Error("failed to load audio item", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to resolve audio path")
			return
		}
		if rec == nil || (!strings.EqualFold(rec.MediaType, "Audio") && !strings.EqualFold(rec.Type, "Audio")) {
			httpx.Error(w, http.StatusNotFound, "audio item not found")
			return
		}
		itemRec = rec
	}
	q := httpx.ParseQuery(r)
	mediaPath, srcBitrate, _, err := h.resolveAudioPath(r.Context(), itemID, q.Get("MediaSourceId"))
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "audio item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve audio path", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve audio path")
		return
	}
	if srcBitrate <= 0 && itemRec != nil && itemRec.FileSize != nil && *itemRec.FileSize > 0 && itemRec.RuntimeTicks != nil && *itemRec.RuntimeTicks > 0 {
		srcBitrate = int((*itemRec.FileSize * 8 * ticksPerSecond) / *itemRec.RuntimeTicks)
	}
	{
		globalRemote := 0
		var localSubnets []string
		if h.cfg != nil {
			snap := h.cfg.Snapshot()
			globalRemote = snap.RemoteClientBitrateLimit
			localSubnets = snap.LocalNetworkSubnets
		}
		userRemote := 0
		if pol, _, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userRemote = pol.RemoteClientBitrateLimit
		}
		if limit := effectiveRemoteBitrateLimit(globalRemote, userRemote); limit > 0 && srcBitrate > limit && !isLocalOrSubnetAudioRequest(r, localSubnets) {
			httpx.Error(w, http.StatusForbidden, "direct stream exceeds remote bitrate limit; use universal audio endpoint")
			return
		}
	}
	forceProxy := false
	if b := q.Bool("proxy"); b != nil && *b {
		forceProxy = true
	}
	var resolvedHeaders map[string]string
	if strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		resolved, headers, is302, err := h.resolveStrmAudioWithHeaders(r.Context(), mediaPath)
		if err != nil {
			slog.Error("failed to resolve strm audio", "path", mediaPath, "error", redactAudioLogErr(err))
			httpx.Error(w, http.StatusBadGateway, "failed to resolve strm stream")
			return
		}
		resolvedHeaders = headers
		if is302 && !forceProxy && len(resolvedHeaders) == 0 {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, resolved, http.StatusFound)
			return
		}
		mediaPath = resolved
	}
	if r.Method != http.MethodHead && h.transcodeMgr != nil {
		globalLimit := 0
		if h.cfg != nil {
			globalLimit = h.cfg.Snapshot().SimultaneousStreamLimit
		}
		userLimit := 0
		pol, callerID, isAdmin := h.callerPolicy(r)
		if !isAdmin && pol != nil {
			userLimit = pol.SimultaneousStreamLimit
		}
		if globalLimit > 0 || userLimit > 0 {
			releaseSlot, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser(h.audioDirectStreamSlotKey(r, q, itemID), callerID, globalLimit, userLimit)
			if !allowed {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
			defer releaseSlot()
		}
	}
	if isHTTPURL(mediaPath) {
		h.proxyRemoteAudioWithHeaders(w, r, mediaPath, resolvedHeaders)
		return
	}
	h.serveAudioFile(w, r, mediaPath)
}

func (h *Handler) audioDirectStreamSlotKey(r *http.Request, q httpx.Query, itemID string) string {
	_, callerID, _ := h.callerPolicy(r)
	sessionScope := strings.TrimSpace(q.Get("PlaySessionId"))
	if sessionScope == "" {
		sessionScope = strings.TrimSpace(q.Get("DeviceId"))
	}
	return "audio:" + guid.Normalize(callerID) + ":" + guid.Normalize(itemID) + ":" + sessionScope
}

func (h *Handler) handleUniversal(w http.ResponseWriter, r *http.Request, urlExt string) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
		return
	}
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if !h.checkAudioItemTypeAllowed(w, r, itemID) {
		return
	}
	q := httpx.ParseQuery(r)
	mediaPath, srcBitrate, srcContainer, matchedSrc, err := h.resolveAudioSourceWithStreams(r.Context(), itemID, q.Get("MediaSourceId"))
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "audio item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve audio path", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve audio path")
		return
	}
	forceProxy := false
	if b := q.Bool("proxy"); b != nil && *b {
		forceProxy = true
	}
	is302 := false
	var resolvedHeaders map[string]string
	if strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		resolved, headers, redirect302, err := h.resolveStrmAudioWithHeaders(r.Context(), mediaPath)
		if err != nil {
			slog.Error("failed to resolve strm audio", "path", mediaPath, "error", err)
			httpx.Error(w, http.StatusBadGateway, "failed to resolve strm stream")
			return
		}
		mediaPath = resolved
		resolvedHeaders = headers
		is302 = redirect302
	}

	isRemote := isHTTPURL(mediaPath)
	srcExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(mediaPath), "."))
	if isRemote {
		srcExt = ""
		if u, parseErr := url.Parse(mediaPath); parseErr == nil {
			srcExt = strings.ToLower(strings.TrimPrefix(filepath.Ext(u.Path), "."))
		}
	}
	if srcExt == "" && srcContainer != "" {
		srcExt = srcContainer
	}
	allowedContainers := q.List("Container")
	maxBitrate := q.Int("MaxStreamingBitrate", 0)
	if maxBitrate <= 0 {
		maxBitrate = q.Int("AudioBitrate", 0)
	}
	{
		var globalRemote int
		var localSubnets []string
		if h.cfg != nil {
			snap := h.cfg.Snapshot()
			globalRemote = snap.RemoteClientBitrateLimit
			localSubnets = snap.LocalNetworkSubnets
		}
		userRemote := 0
		if pol, _, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userRemote = pol.RemoteClientBitrateLimit
		}
		if remoteLimit := effectiveRemoteBitrateLimit(globalRemote, userRemote); remoteLimit > 0 && !isLocalOrSubnetAudioRequest(r, localSubnets) {
			if maxBitrate <= 0 || maxBitrate > remoteLimit {
				maxBitrate = remoteLimit
			}
		}
	}
	startTimeTicks := q.Int64("StartTimeTicks", 0)
	audioStreamIndex := -1
	if rawIdx := strings.TrimSpace(q.Get("AudioStreamIndex")); rawIdx != "" {
		parsedIdx, parseErr := strconv.Atoi(rawIdx)
		if parseErr != nil || parsedIdx < 0 || parsedIdx > 256 {
			httpx.Error(w, http.StatusBadRequest, "invalid audio stream index")
			return
		}
		if matchedSrc != nil && len(matchedSrc.Streams) > 0 {
			validAudioStream := false
			for _, st := range matchedSrc.Streams {
				if st.StreamIndex == parsedIdx && strings.EqualFold(st.StreamType, "Audio") && !st.IsExternal {
					validAudioStream = true
					break
				}
			}
			if !validAudioStream {
				httpx.Error(w, http.StatusBadRequest, "invalid audio stream index")
				return
			}
		}
		audioStreamIndex = parsedIdx
	}

	// Only bypass DirectPlay for AudioStreamIndex when selecting a track from a video/multi-audio container.
	// Single-track audio items (e.g. .mp3/.flac/.m4a with AudioStreamIndex=0) still DirectPlay cleanly.
	needsTrackSelect := false
	if audioStreamIndex >= 0 {
		if matchedSrc != nil && len(matchedSrc.Streams) > 0 {
			embeddedAudioCount := 0
			hasVideo := false
			for _, st := range matchedSrc.Streams {
				if strings.EqualFold(st.StreamType, "Video") {
					hasVideo = true
				} else if strings.EqualFold(st.StreamType, "Audio") && !st.IsExternal {
					embeddedAudioCount++
				}
			}
			needsTrackSelect = hasVideo || embeddedAudioCount > 1
		} else {
			needsTrackSelect = audioStreamIndex > 0
		}
	}

	// Direct play if no seek offset or multi-track selection is requested, source container is supported by client, and within bitrate limit.
	// For extensionless remote STRM 302 signed URLs without seek, custom headers, or bitrate limits, prefer 302 redirect over FFmpeg transcode.
	bitrateOK := maxBitrate <= 0 || srcBitrate <= 0 || srcBitrate <= maxBitrate
	directContainerOK := isContainerAllowed(srcExt, allowedContainers) && (urlExt == "" || urlExt == srcExt)
	extensionless302OK := isRemote && is302 && !forceProxy && len(resolvedHeaders) == 0 && srcExt == ""
	if startTimeTicks <= 0 && !needsTrackSelect && bitrateOK && (directContainerOK || extensionless302OK) {
		if isRemote && is302 && !forceProxy && len(resolvedHeaders) == 0 {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, mediaPath, http.StatusFound)
			return
		}
		if r.Method != http.MethodHead && h.transcodeMgr != nil {
			globalLimit := 0
			if h.cfg != nil {
				globalLimit = h.cfg.Snapshot().SimultaneousStreamLimit
			}
			userLimit := 0
			pol, callerID, isAdmin := h.callerPolicy(r)
			if !isAdmin && pol != nil {
				userLimit = pol.SimultaneousStreamLimit
			}
			if globalLimit > 0 || userLimit > 0 {
				releaseSlot, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser(h.audioDirectStreamSlotKey(r, q, itemID), callerID, globalLimit, userLimit)
				if !allowed {
					httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
					return
				}
				defer releaseSlot()
			}
		}
		if isRemote {
			h.proxyRemoteAudioWithHeaders(w, r, mediaPath, resolvedHeaders)
			return
		}
		h.serveAudioFile(w, r, mediaPath)
		return
	}

	// [H-05] Enforce per-user audio transcoding permission before launching FFmpeg.
	if pol, _, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil && !pol.EnableAudioPlaybackTranscoding {
		httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
		return
	}

	// Otherwise stream-transcode via FFmpeg to requested transcoding container/codec
	targetContainer := strings.ToLower(strings.TrimPrefix(q.Get("TranscodingContainer"), "."))
	if targetContainer == "" {
		targetContainer = urlExt
	}
	if targetContainer == "" {
		targetContainer = "mp3"
	}
	targetBitrate := q.Int("AudioBitrate", 192_000)
	if maxBitrate > 0 && maxBitrate < targetBitrate {
		targetBitrate = maxBitrate
	}
	if targetBitrate <= 0 {
		targetBitrate = 192_000
	}
	if targetBitrate > maxAudioBitrate {
		targetBitrate = maxAudioBitrate
	}

	audioChannels := q.Int("AudioChannels", 0)
	if audioChannels <= 0 {
		audioChannels = q.Int("MaxAudioChannels", 0)
	}
	if audioChannels > maxAudioChannels {
		audioChannels = maxAudioChannels
	}
	audioSampleRate := q.Int("AudioSampleRate", 0)
	if audioSampleRate > maxAudioSampleRate {
		audioSampleRate = maxAudioSampleRate
	}

	h.streamTranscodeAudioWithOptions(w, r, mediaPath, resolvedHeaders, targetContainer, q.Get("AudioCodec"), targetBitrate, startTimeTicks, audioChannels, audioSampleRate, audioStreamIndex)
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

func (h *Handler) streamTranscodeAudio(w http.ResponseWriter, r *http.Request, mediaPath, targetContainer, targetCodec string, bitrate int, startTimeTicks int64, audioChannels, audioSampleRate int) {
	h.streamTranscodeAudioWithOptions(w, r, mediaPath, nil, targetContainer, targetCodec, bitrate, startTimeTicks, audioChannels, audioSampleRate, -1)
}

func (h *Handler) streamTranscodeAudioWithHeaders(w http.ResponseWriter, r *http.Request, mediaPath string, inputHeaders map[string]string, targetContainer, targetCodec string, bitrate int, startTimeTicks int64, audioChannels, audioSampleRate int) {
	h.streamTranscodeAudioWithOptions(w, r, mediaPath, inputHeaders, targetContainer, targetCodec, bitrate, startTimeTicks, audioChannels, audioSampleRate, -1)
}

func (h *Handler) streamTranscodeAudioWithOptions(w http.ResponseWriter, r *http.Request, mediaPath string, inputHeaders map[string]string, targetContainer, targetCodec string, bitrate int, startTimeTicks int64, audioChannels, audioSampleRate, audioStreamIndex int) {
	if pol, _, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
		if !pol.EnableMediaPlayback {
			httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
			return
		}
		if !pol.EnableAudioPlaybackTranscoding {
			httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
			return
		}
	}

	if isHTTPURL(mediaPath) {
		if err := h.validateRemoteAudioURL(mediaPath); err != nil {
			slog.Error("blocked upstream audio url", "url", redactAudioLogURL(mediaPath), "error", redactAudioLogErr(err))
			httpx.Error(w, http.StatusBadGateway, "blocked upstream audio url")
			return
		}
	} else {
		realPath, err := h.resolveSafeLocalAudioPath(r.Context(), mediaPath, false)
		if err != nil {
			if errors.Is(err, errAudioPathForbidden) {
				httpx.Error(w, http.StatusForbidden, "audio file path outside configured libraries")
				return
			}
			if errors.Is(err, os.ErrPermission) {
				logAndWritePermissionDenied(w, mediaPath, err)
				return
			}
			if os.IsNotExist(err) {
				httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
				return
			}
			slog.Error("failed to stat audio file", "path", mediaPath, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to access audio file")
			return
		}
		mediaPath = realPath
	}

	ct, muxFmt, encoder := resolveAudioTranscodeTarget(targetContainer, targetCodec)
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}

	// [H-05] Enforce SimultaneousStreamLimit across HLS and pipe transcodes.
	{
		globalLimit := 0
		if h.cfg != nil {
			globalLimit = h.cfg.Snapshot().SimultaneousStreamLimit
		}
		userLimit := 0
		pol, callerID, isAdmin := h.callerPolicy(r)
		if !isAdmin && pol != nil {
			userLimit = pol.SimultaneousStreamLimit
		}
		if globalLimit > 0 || userLimit > 0 {
			if h.transcodeMgr != nil {
				releaseSlot, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser("", callerID, globalLimit, userLimit)
				if !allowed {
					httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
					return
				}
				defer releaseSlot()
			} else if limit := effectiveStreamLimit(globalLimit, userLimit); limit > 0 {
				cur := h.activePipeStreams.Add(1)
				defer h.activePipeStreams.Add(-1)
				if int(cur) > limit {
					httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
					return
				}
			}
		}
	}

	if h.transcodeSem != nil {
		select {
		case h.transcodeSem <- struct{}{}:
			defer func() { <-h.transcodeSem }()
		default:
			httpx.Error(w, http.StatusServiceUnavailable, "audio transcoding concurrency limit reached")
			return
		}
	}

	ffmpegInput := mediaPath
	if isHTTPURL(mediaPath) {
		proxy, proxyErr := transcode.StartLoopbackStreamProxy(transcode.LoopbackProxyOptions{
			TargetURL:        mediaPath,
			Headers:          inputHeaders,
			AllowPrivateLAN:  true,
			DisallowLoopback: !(h.customProxyClient || h.isAllowedStrmLoopback(mediaPath)),
		})
		if proxyErr != nil {
			slog.Error("failed to start loopback proxy for audio transcoding", "url", redactAudioLogURL(mediaPath), "error", redactAudioLogErr(proxyErr))
			httpx.Error(w, http.StatusBadGateway, "blocked upstream audio url")
			return
		}
		defer proxy.Close()
		ffmpegInput = proxy.URL()
	}

	ffmpegPath := "ffmpeg"
	if h.cfg != nil {
		if p := h.cfg.Snapshot().FFmpegPath; p != "" {
			ffmpegPath = p
		}
	}

	// [M-08] Cancel child FFmpeg and close stdout pipe immediately when streaming stops
	// so disconnected clients cannot block cmd.Wait() while holding transcodeSem / stream slots.
	procCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	args := netutil.FilterFFmpegArgs(ffmpegPath, buildAudioFFmpegArgsWithStream(ffmpegInput, muxFmt, encoder, bitrate, startTimeTicks, audioChannels, audioSampleRate, audioStreamIndex))
	cmd := exec.CommandContext(procCtx, ffmpegPath, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		slog.Error("failed to open ffmpeg stdout pipe", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to start audio transcoding")
		return
	}
	if err := cmd.Start(); err != nil {
		slog.Error("failed to start ffmpeg for audio transcoding", "ffmpeg", ffmpegPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to start audio transcoding")
		return
	}

	// Buffer initial output bytes before committing HTTP 200 OK so immediate FFmpeg failures return 502.
	var initial [4096]byte
	var n int
	var readErr error
	for n == 0 && readErr == nil {
		n, readErr = stdout.Read(initial[:])
	}
	if n == 0 {
		cancel()
		_ = stdout.Close()
		waitErr := cmd.Wait()
		if r.Context().Err() != nil {
			return
		}
		slog.Error("ffmpeg audio transcoding produced no output", "ffmpeg", ffmpegPath, "read_err", readErr, "wait_err", waitErr)
		httpx.Error(w, http.StatusBadGateway, "audio transcoding failed")
		return
	}

	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, writeErr := w.Write(initial[:n])
	if writeErr == nil && readErr == nil {
		burstBytes, bytesPerSec := audioTranscodePaceParams(bitrate, encoder, audioChannels, audioSampleRate)
		_ = copyPacedAudioStream(procCtx, w, stdout, int64(n), burstBytes, bytesPerSec)
	}
	cancel()
	_ = stdout.Close()
	_ = cmd.Wait()
}

// audioTranscodePaceParams returns (burstBytes, steadyBytesPerSec) for paced FFmpeg stdout streaming.
// An initial burst ensures instant playback start and seek responsiveness, while 4x real-time pacing
// comfortably sustains 2x+ playback speeds and VBR/container overhead (including lossless FLAC/PCM)
// while still letting OS pipe backpressure throttle FFmpeg so demuxing large MKV files does not peg CPU.
func audioTranscodePaceParams(bitrate int, encoder string, channels, sampleRate int) (burstBytes int64, steadyBytesPerSec int64) {
	encLower := strings.ToLower(strings.TrimSpace(encoder))
	if encLower == "flac" || strings.HasPrefix(encLower, "pcm_") {
		ch := channels
		if ch <= 0 {
			ch = 2
		}
		sr := sampleRate
		if sr <= 0 {
			sr = 48_000
		}
		// Uncompressed 16-bit PCM baseline (bytes/sec), with safe floor for high-bitrate lossless streams.
		baseBytesPerSec := int64(ch) * int64(sr) * 2
		if baseBytesPerSec < 192*1024 {
			baseBytesPerSec = 192 * 1024
		}
		steadyBytesPerSec = baseBytesPerSec * 4
		burstBytes = baseBytesPerSec * 15
		if burstBytes < 2*1024*1024 {
			burstBytes = 2 * 1024 * 1024
		}
		return burstBytes, steadyBytesPerSec
	}

	if bitrate <= 0 {
		bitrate = 192_000
	}
	if bitrate > maxAudioBitrate {
		bitrate = maxAudioBitrate
	}
	streamBytesPerSec := int64(bitrate / 8)
	if streamBytesPerSec < 24*1024 {
		streamBytesPerSec = 24 * 1024
	}
	steadyBytesPerSec = streamBytesPerSec * 4
	burstBytes = streamBytesPerSec * 25
	if burstBytes < 512*1024 {
		burstBytes = 512 * 1024
	}
	return burstBytes, steadyBytesPerSec
}

func copyPacedAudioStream(ctx context.Context, w io.Writer, src io.Reader, initialWritten, burstBytes, bytesPerSec int64) error {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16*1024)
	totalWritten := initialWritten
	var paceStart time.Time
	var paceStartBytes int64

	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			totalWritten += int64(n)
			if bytesPerSec > 0 && totalWritten > burstBytes {
				if paceStart.IsZero() {
					paceStart = time.Now()
					paceStartBytes = totalWritten
				} else {
					excess := totalWritten - paceStartBytes
					expected := time.Duration(float64(excess) / float64(bytesPerSec) * float64(time.Second))
					elapsed := time.Since(paceStart)
					if elapsed-expected > 2*time.Second {
						// Reset pacing window after a long client pause so resume does not trigger a giant burst.
						paceStart = time.Now()
						paceStartBytes = totalWritten
					} else if wait := expected - elapsed; wait > 5*time.Millisecond {
						if flusher != nil {
							flusher.Flush()
						}
						timer := time.NewTimer(wait)
						select {
						case <-ctx.Done():
							timer.Stop()
							return ctx.Err()
						case <-timer.C:
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func buildAudioFFmpegArgs(mediaPath, muxFmt, encoder string, bitrate int, startTimeTicks int64, audioChannels, audioSampleRate int) []string {
	return buildAudioFFmpegArgsWithStream(mediaPath, muxFmt, encoder, bitrate, startTimeTicks, audioChannels, audioSampleRate, -1)
}

func buildAudioFFmpegArgsWithStream(mediaPath, muxFmt, encoder string, bitrate int, startTimeTicks int64, audioChannels, audioSampleRate, audioStreamIndex int) []string {
	if bitrate > maxAudioBitrate {
		bitrate = maxAudioBitrate
	}
	if audioChannels > maxAudioChannels {
		audioChannels = maxAudioChannels
	}
	if audioSampleRate > maxAudioSampleRate {
		audioSampleRate = maxAudioSampleRate
	}
	args := []string{"-hide_banner", "-loglevel", "error"}
	if isHTTPURL(mediaPath) {
		args = append(args,
			"-protocol_whitelist", "http,https,tcp,tls,crypto",
			"-max_redirects", "0",
			"-rw_timeout", "15000000",
		)
	} else {
		args = append(args, "-protocol_whitelist", "file,crypto,data")
	}
	if startTimeTicks > 0 {
		secs := float64(startTimeTicks) / float64(ticksPerSecond)
		args = append(args, "-ss", strconv.FormatFloat(secs, 'f', 3, 64))
	}
	args = append(args,
		"-i", mediaPath,
		"-vn",
		"-sn",
		"-dn",
		"-threads", "1",
	)
	if audioStreamIndex >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:%d", audioStreamIndex))
	}
	args = append(args,
		"-c:a", encoder,
		"-b:a", strconv.Itoa(bitrate),
	)
	if audioChannels > 0 {
		args = append(args, "-ac", strconv.Itoa(audioChannels))
	}
	if audioSampleRate > 0 {
		args = append(args, "-ar", strconv.Itoa(audioSampleRate))
	}
	if muxFmt == "mp4" {
		args = append(args, "-movflags", "frag_keyframe+empty_moov", "-frag_duration", "1000000")
	}
	args = append(args, "-f", muxFmt, "pipe:1")
	return args
}

func (h *Handler) handleLyrics(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
		return
	}
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	q := httpx.ParseQuery(r)
	mediaPath, _, _, err := h.resolveAudioPath(r.Context(), itemID, q.Get("MediaSourceId"))
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "audio item not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve audio path for lyrics", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve audio path")
		return
	}

	lrcPath, origCandidate, lrcErr := h.resolveSafeLRCFile(r.Context(), mediaPath)
	if lrcErr != nil && errors.Is(lrcErr, os.ErrPermission) {
		logAndWritePermissionDenied(w, origCandidate, lrcErr)
		return
	}
	if lrcPath != "" {
		logPath := origCandidate
		if logPath == "" {
			logPath = lrcPath
		}
		fi, stErr := os.Stat(lrcPath)
		if stErr != nil {
			if errors.Is(stErr, os.ErrPermission) {
				logAndWritePermissionDenied(w, logPath, stErr)
				return
			}
			httpx.Error(w, http.StatusNotFound, "lyrics not found")
			return
		}
		if fi.IsDir() || !fi.Mode().IsRegular() {
			httpx.Error(w, http.StatusNotFound, "lyrics not found")
			return
		}
		if fi.Size() > maxExternalLRCBytes {
			httpx.Error(w, http.StatusRequestEntityTooLarge, "external lrc file exceeds 2 MiB limit")
			return
		}
		f, openErr := os.Open(lrcPath)
		if openErr != nil {
			if errors.Is(openErr, os.ErrPermission) {
				logAndWritePermissionDenied(w, logPath, openErr)
				return
			}
			if os.IsNotExist(openErr) {
				httpx.Error(w, http.StatusNotFound, "lyrics not found")
				return
			}
			slog.Error("failed to read lyrics file", "path", logPath, "error", openErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to read lyrics file")
			return
		}
		fStat, fStatErr := f.Stat()
		if fStatErr != nil || fStat.IsDir() || !fStat.Mode().IsRegular() {
			_ = f.Close()
			httpx.Error(w, http.StatusNotFound, "lyrics not found")
			return
		}
		if fStat.Size() > maxExternalLRCBytes {
			_ = f.Close()
			httpx.Error(w, http.StatusRequestEntityTooLarge, "external lrc file exceeds 2 MiB limit")
			return
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, maxExternalLRCBytes+1))
		_ = f.Close()
		if readErr != nil {
			slog.Error("failed to read lyrics file", "path", logPath, "error", readErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to read lyrics file")
			return
		}
		if len(raw) > maxExternalLRCBytes {
			httpx.Error(w, http.StatusRequestEntityTooLarge, "external lrc file exceeds 2 MiB limit")
			return
		}
		lyricDTO := ParseLRC(string(raw))
		httpx.JSON(w, http.StatusOK, lyricDTO)
		return
	}

	// Fallback: pure-Go embedded lyrics extraction from local FLAC / MP3 / M4A header tags.
	if !isHTTPURL(mediaPath) && !strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		if realPath, safeErr := h.resolveSafeLocalAudioPath(r.Context(), mediaPath, false); safeErr == nil {
			if embedded, embErr := ExtractEmbeddedLyrics(realPath); embErr == nil && strings.TrimSpace(embedded) != "" {
				lyricDTO := ParseLRC(embedded)
				httpx.JSON(w, http.StatusOK, lyricDTO)
				return
			}
		} else if errors.Is(safeErr, errAudioPathForbidden) {
			httpx.Error(w, http.StatusForbidden, "audio file path outside configured libraries")
			return
		}
	}

	httpx.Error(w, http.StatusNotFound, "lyrics not found")
}

func audioHLSCodecAttr(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "mp3":
		return "mp4a.40.34"
	case "opus":
		return "opus"
	case "flac":
		return "fLaC"
	case "ac3":
		return "ac-3"
	case "eac3":
		return "ec-3"
	default:
		return "mp4a.40.2"
	}
}

func resolveAudioRequestToken(r *http.Request, q httpx.Query) string {
	if tok := strings.TrimSpace(q.Get("api_key")); tok != "" {
		return tok
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && strings.TrimSpace(ac.Token) != "" {
		return strings.TrimSpace(ac.Token)
	}
	for _, hdr := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if tok := strings.TrimSpace(r.Header.Get(hdr)); tok != "" {
			return tok
		}
	}
	for _, hdr := range []string{"Authorization", "X-Emby-Authorization"} {
		raw := strings.TrimSpace(r.Header.Get(hdr))
		if raw == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			if tok := strings.TrimSpace(raw[7:]); tok != "" {
				return tok
			}
		}
		lower := strings.ToLower(raw)
		if idx := strings.Index(lower, `token="`); idx >= 0 {
			rest := raw[idx+len(`token="`):]
			if end := strings.IndexByte(rest, '"'); end > 0 {
				return strings.TrimSpace(rest[:end])
			}
		}
	}
	return ""
}

func preserveAudioQueryWithToken(raw url.Values, token string) url.Values {
	out := make(url.Values, len(raw)+1)
	hasAPIKey := false
	for k, v := range raw {
		out[k] = append([]string(nil), v...)
		if strings.EqualFold(k, "api_key") && len(v) > 0 && strings.TrimSpace(v[0]) != "" {
			hasAPIKey = true
		}
	}
	if token != "" && !hasAPIKey {
		out.Set("api_key", token)
	}
	return out
}

func (h *Handler) buildAudioHLSSessionParams(r *http.Request, itemID string) (transcode.SessionParams, *sqlite.ItemRecord, error) {
	q := httpx.ParseQuery(r)
	mediaSourceID := guid.Normalize(q.Get("MediaSourceId"))
	mediaPath, _, _, err := h.resolveAudioPath(r.Context(), itemID, mediaSourceID)
	if err != nil {
		return transcode.SessionParams{}, nil, err
	}
	var headers map[string]string
	if strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		resolved, hdrs, _, rErr := h.resolveStrmAudioWithHeaders(r.Context(), mediaPath)
		if rErr != nil {
			return transcode.SessionParams{}, nil, rErr
		}
		mediaPath = resolved
		headers = hdrs
	} else if !isHTTPURL(mediaPath) {
		realPath, stErr := h.resolveSafeLocalAudioPath(r.Context(), mediaPath, false)
		if stErr != nil {
			if errors.Is(stErr, errAudioPathForbidden) {
				return transcode.SessionParams{}, nil, errAudioPathForbidden
			}
			return transcode.SessionParams{}, nil, sqlite.ErrNotFound
		}
		mediaPath = realPath
	}
	rec, _ := h.repo.GetItemRecordByID(r.Context(), itemID)
	_, callerID, isAdmin := h.callerPolicy(r)
	rawPS := strings.TrimSpace(q.Get("PlaySessionId"))
	if rawPS == "" {
		rawPS = strings.TrimSpace(r.PathValue("PlaylistId"))
	}
	if rawPS == "" {
		rawPS = "main"
	}
	if rawPS != "" && !isAdmin && callerID != "" && !strings.HasPrefix(rawPS, callerID+":") {
		rawPS = callerID + ":" + rawPS
	}
	segExt := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(q.Get("SegmentContainer")), "."))
	switch segExt {
	case "mp4", "fmp4":
		segExt = "mp4"
	case "m4s":
		segExt = "m4s"
	default:
		segExt = "ts"
	}
	bitrate := q.Int("AudioBitrate", 192_000)
	if bitrate <= 0 {
		bitrate = 192_000
	}
	if bitrate > maxAudioBitrate {
		bitrate = maxAudioBitrate
	}
	{
		var globalRemote int
		var localSubnets []string
		if h.cfg != nil {
			snap := h.cfg.Snapshot()
			globalRemote = snap.RemoteClientBitrateLimit
			localSubnets = snap.LocalNetworkSubnets
		}
		userRemote := 0
		if pol, _, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userRemote = pol.RemoteClientBitrateLimit
		}
		if remoteLimit := effectiveRemoteBitrateLimit(globalRemote, userRemote); remoteLimit > 0 && !isLocalOrSubnetAudioRequest(r, localSubnets) && bitrate > remoteLimit {
			bitrate = remoteLimit
		}
	}
	channels := q.Int("AudioChannels", 2)
	if channels <= 0 {
		channels = 2
	}
	if channels > maxAudioChannels {
		channels = maxAudioChannels
	}
	segDur := q.Int("SegmentLength", transcode.DefaultSegmentDuration)
	if segDur <= 0 {
		segDur = transcode.DefaultSegmentDuration
	}
	if segDur < 2 {
		segDur = 2
	}
	if segDur > 15 {
		segDur = 15
	}
	audioCodec := strings.ToLower(strings.TrimSpace(firstNonEmptyAudio(q.Get("AudioCodec"), "aac")))
	switch audioCodec {
	case "aac", "mp3", "opus", "ac3", "eac3", "flac", "copy":
	default:
		audioCodec = "aac"
	}

	var durSec float64
	if rec != nil && rec.RuntimeTicks != nil && *rec.RuntimeTicks > 0 {
		durSec = float64(*rec.RuntimeTicks) / float64(ticksPerSecond)
	}
	if durSec <= 0 {
		durSec = 240
	}
	allowLoopback := false
	if isHTTPURL(mediaPath) {
		allowLoopback = h.customProxyClient || h.isAllowedStrmLoopback(mediaPath)
	}
	return transcode.SessionParams{
		PlaySessionID:    rawPS,
		DeviceID:         strings.TrimSpace(q.Get("DeviceId")),
		UserID:           callerID,
		ItemID:           itemID,
		MediaSourceID:    firstNonEmptyAudio(mediaSourceID, itemID),
		InputPath:        mediaPath,
		InputHeaders:     headers,
		VideoCodec:       "none",
		AudioCodec:       audioCodec,
		AudioBitrate:     bitrate,
		AudioChannels:    channels,
		StartTimeTicks:   q.Int64("StartTimeTicks", 0),
		SegmentDuration:  segDur,
		SegmentContainer: segExt,
		DurationSec:      durSec,
		AudioOnly:        true,
		AllowLoopback:    allowLoopback,
	}, rec, nil
}

func firstNonEmptyAudio(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func (h *Handler) handleAudioHLSPlaylist(w http.ResponseWriter, r *http.Request, playlistFile string) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if pol, _, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
		if !pol.EnableMediaPlayback {
			httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
			return
		}
		if !pol.EnableAudioPlaybackTranscoding {
			httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
			return
		}
	}
	if !h.checkAudioItemTypeAllowed(w, r, itemID) {
		return
	}
	params, _, err := h.buildAudioHLSSessionParams(r, itemID)
	if errors.Is(err, errAudioPathForbidden) {
		httpx.Error(w, http.StatusForbidden, "audio file path outside configured libraries")
		return
	}
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "audio item not found")
		return
	}
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "failed to prepare audio hls stream")
		return
	}
	if h.transcodeMgr != nil {
		if r.Method != http.MethodHead {
			globalLimit := 0
			if h.cfg != nil {
				globalLimit = h.cfg.Snapshot().SimultaneousStreamLimit
			}
			userLimit := 0
			pol, callerID, isAdmin := h.callerPolicy(r)
			if !isAdmin && pol != nil {
				userLimit = pol.SimultaneousStreamLimit
			}
			if globalLimit > 0 || userLimit > 0 {
				releaseSlot, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser(transcode.SessionKey(params), callerID, globalLimit, userLimit)
				if !allowed {
					httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
					return
				}
				defer releaseSlot()
			}
		}
		// [L-04] Do not pre-register idle transcode sessions on master.m3u8 or HEAD probes.
		if playlistFile != "master.m3u8" && r.Method != http.MethodHead {
			_, _ = h.transcodeMgr.RegisterSession(params)
		}
	}

	q := httpx.ParseQuery(r)
	token := resolveAudioRequestToken(r, q)
	qVals := preserveAudioQueryWithToken(r.URL.Query(), token)
	encodedQuery := qVals.Encode()

	var body string
	if playlistFile == "master.m3u8" {
		target := "main.m3u8"
		if encodedQuery != "" {
			target += "?" + encodedQuery
		}
		bw := params.AudioBitrate
		if bw <= 0 {
			bw = 192_000
		}
		codecAttr := audioHLSCodecAttr(params.AudioCodec)
		hlsVer := 3
		if params.SegmentContainer == "mp4" || params.SegmentContainer == "m4s" {
			hlsVer = 7
		}
		body = fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:%d\n#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS=\"%s\"\n%s\n", hlsVer, bw, codecAttr, target)
	} else {
		durSec := params.DurationSec
		if params.StartTimeTicks > 0 && durSec > 0 {
			startSec := float64(params.StartTimeTicks) / float64(ticksPerSecond)
			if startSec < durSec {
				durSec -= startSec
			} else {
				durSec = float64(params.SegmentDuration)
			}
		}
		body = transcode.BuildMediaPlaylist(transcode.PlaylistParams{
			ItemID:           itemID,
			PlaylistID:       "main",
			DurationSec:      durSec,
			SegmentDuration:  params.SegmentDuration,
			SegmentContainer: params.SegmentContainer,
			Query:            qVals,
		})
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

func (h *Handler) handleAudioHLSSegment(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if pol, _, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
		if !pol.EnableMediaPlayback {
			httpx.Error(w, http.StatusForbidden, "media playback is disabled for this user")
			return
		}
		if !pol.EnableAudioPlaybackTranscoding {
			httpx.Error(w, http.StatusForbidden, "audio playback transcoding is disabled for this user")
			return
		}
	}
	if !h.checkAudioItemTypeAllowed(w, r, itemID) {
		return
	}
	if h.transcodeMgr == nil {
		httpx.Error(w, http.StatusNotFound, "audio hls segment not available")
		return
	}
	segRaw := strings.TrimSpace(r.PathValue("Segment"))
	isInit := strings.EqualFold(segRaw, "init.mp4")
	segIdx := 0
	segExt := "ts"
	if !isInit {
		dot := strings.LastIndexByte(segRaw, '.')
		if dot <= 0 {
			httpx.Error(w, http.StatusBadRequest, "invalid audio hls segment")
			return
		}
		base := strings.TrimPrefix(strings.TrimPrefix(segRaw[:dot], "seg_"), "segment")
		parsed, convErr := strconv.Atoi(base)
		if convErr != nil || parsed < 0 {
			httpx.Error(w, http.StatusBadRequest, "invalid audio hls segment index")
			return
		}
		segIdx = parsed
		segExt = strings.ToLower(segRaw[dot+1:])
		if segExt != "mp4" && segExt != "m4s" {
			segExt = "ts"
		}
	}

	params, _, err := h.buildAudioHLSSessionParams(r, itemID)
	if errors.Is(err, errAudioPathForbidden) {
		httpx.Error(w, http.StatusForbidden, "audio file path outside configured libraries")
		return
	}
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "audio item not found")
		return
	}
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "failed to resolve audio source")
		return
	}

	if isInit {
		if params.SegmentContainer == "mp4" || params.SegmentContainer == "m4s" {
			segExt = params.SegmentContainer
		} else {
			segExt = "m4s"
		}
	}

	ct := "audio/mp2t"
	if isInit || segExt == "mp4" || segExt == "m4s" {
		ct = "audio/mp4"
	}
	// [H-07] Return headers immediately on HEAD without spawning FFmpeg or allocating a transcode session.
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.WriteHeader(http.StatusOK)
		return
	}

	params.SegmentContainer = segExt
	{
		globalLimit := 0
		if h.cfg != nil {
			globalLimit = h.cfg.Snapshot().SimultaneousStreamLimit
		}
		userLimit := 0
		pol, callerID, isAdmin := h.callerPolicy(r)
		if !isAdmin && pol != nil {
			userLimit = pol.SimultaneousStreamLimit
		}
		if globalLimit > 0 || userLimit > 0 {
			releaseSlot, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser(transcode.SessionKey(params), callerID, globalLimit, userLimit)
			if !allowed {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
			defer releaseSlot()
		}
	}

	var segPath string
	if isInit {
		segPath, err = h.transcodeMgr.GetInitSegment(r.Context(), params)
	} else {
		segPath, err = h.transcodeMgr.GetSegment(r.Context(), params, segIdx)
	}
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "failed to transcode audio segment")
		return
	}
	f, err := os.Open(segPath)
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "audio segment missing")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		httpx.Error(w, http.StatusNotFound, "audio segment missing")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

func (h *Handler) resolveAudioPath(ctx context.Context, itemID, mediaSourceID string) (string, int, string, error) {
	p, br, container, _, err := h.resolveAudioSourceWithStreams(ctx, itemID, mediaSourceID)
	return p, br, container, err
}

func (h *Handler) resolveAudioSourceWithStreams(ctx context.Context, itemID, mediaSourceID string) (string, int, string, *sqlite.MediaSourceRecord, error) {
	if h.repo == nil {
		return "", 0, "", nil, sqlite.ErrNotFound
	}
	sources, err := h.repo.GetMediaSourcesByItemID(ctx, itemID)
	if err == nil && len(sources) > 0 {
		selected := sources[0]
		normMS := guid.Normalize(mediaSourceID)
		if normMS != "" {
			for _, s := range sources {
				if guid.Normalize(s.ID) == normMS {
					selected = s
					break
				}
			}
		}
		container := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(selected.Container), "."))
		if container == "" {
			if item, iErr := h.repo.GetItemRecordByID(ctx, itemID); iErr == nil && item != nil {
				container = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(item.Container), "."))
			}
		}
		matched := selected
		return selected.Path, selected.Bitrate, container, &matched, nil
	}
	item, err := h.repo.GetItemRecordByID(ctx, itemID)
	if err != nil {
		return "", 0, "", nil, err
	}
	if item.Path == "" {
		return "", 0, "", nil, sqlite.ErrNotFound
	}
	container := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(item.Container), "."))
	return item.Path, 0, container, nil, nil
}

func serveAudioFile(w http.ResponseWriter, r *http.Request, mediaPath string) {
	(*Handler)(nil).serveAudioFile(w, r, mediaPath)
}

func (h *Handler) serveAudioFile(w http.ResponseWriter, r *http.Request, mediaPath string) {
	lfi, err := os.Lstat(mediaPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
			return
		}
		slog.Error("failed to stat audio file", "path", mediaPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to open audio file")
		return
	}
	if lfi.IsDir() {
		httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
		return
	}
	isSymlink := lfi.Mode()&os.ModeSymlink != 0

	realPath, err := filepath.EvalSymlinks(mediaPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
			return
		}
		httpx.Error(w, http.StatusForbidden, "audio file path is not accessible")
		return
	}
	realPath = filepath.Clean(realPath)

	if h != nil && h.repo != nil {
		libs, lErr := h.repo.ListLibraries(r.Context())
		if lErr != nil {
			slog.Error("failed to list registered libraries", "path", mediaPath, "error", lErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to verify audio file library path")
			return
		}
		if len(libs) > 0 {
			if !isPathWithinLibraries(libs, realPath) {
				httpx.Error(w, http.StatusForbidden, "audio file path outside configured libraries")
				return
			}
		} else if isSymlink {
			var origDir string
			if d, dErr := filepath.EvalSymlinks(filepath.Dir(mediaPath)); dErr == nil {
				origDir = filepath.Clean(d)
			} else if d, dErr := filepath.Abs(filepath.Dir(mediaPath)); dErr == nil {
				origDir = filepath.Clean(d)
			}
			if origDir == "" || !isAudioPathWithinDir(origDir, realPath) {
				httpx.Error(w, http.StatusForbidden, "audio symlink target outside allowed directory")
				return
			}
		}
	}

	fi, err := os.Stat(realPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
			return
		}
		slog.Error("failed to stat audio file", "path", realPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to open audio file")
		return
	}
	if fi.IsDir() || !fi.Mode().IsRegular() {
		httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
		return
	}

	f, err := os.Open(realPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
			return
		}
		slog.Error("failed to open audio file", "path", realPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to open audio file")
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		slog.Error("failed to stat audio file", "path", realPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to read audio file")
		return
	}
	if stat.IsDir() || !stat.Mode().IsRegular() {
		httpx.Error(w, http.StatusNotFound, "audio file missing on disk")
		return
	}
	if ct := audioContentType(mediaPath); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
}

func isContainerAllowed(srcExt string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	srcExt = strings.ToLower(strings.TrimPrefix(srcExt, "."))
	for _, a := range allowed {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "*" || a == srcExt {
			return true
		}
	}
	return false
}

func resolveAudioTranscodeTarget(container, codec string) (contentType, muxFmt, encoder string) {
	switch strings.ToLower(strings.TrimSpace(container)) {
	case "aac", "adts":
		return "audio/aac", "adts", "aac"
	case "m4a", "mp4":
		return "audio/mp4", "mp4", "aac"
	case "ogg", "opus":
		if strings.EqualFold(codec, "vorbis") {
			return "audio/ogg", "ogg", "libvorbis"
		}
		return "audio/ogg", "ogg", "libopus"
	case "flac":
		return "audio/flac", "flac", "flac"
	case "wav":
		return "audio/wav", "wav", "pcm_s16le"
	default:
		if strings.EqualFold(codec, "aac") {
			return "audio/aac", "adts", "aac"
		}
		return "audio/mpeg", "mp3", "libmp3lame"
	}
}

func audioContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".m4a", ".mp4", ".alac":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".ogg", ".oga":
		return "audio/ogg"
	case ".opus":
		return "audio/opus"
	case ".wav":
		return "audio/wav"
	case ".wma":
		return "audio/x-ms-wma"
	default:
		return "application/octet-stream"
	}
}

func isAudioPathWithinDir(rootDir, targetFile string) bool {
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

func isPathWithinLibraries(libs []sqlite.LibraryRecord, realTarget string) bool {
	if realTarget == "" || len(libs) == 0 {
		return false
	}
	for _, lib := range libs {
		for _, rawRoot := range lib.Paths {
			rawRoot = strings.TrimSpace(rawRoot)
			if rawRoot == "" {
				continue
			}
			realRoot, err := filepath.EvalSymlinks(rawRoot)
			if err != nil {
				realRoot, err = filepath.Abs(rawRoot)
				if err != nil {
					continue
				}
			}
			if isAudioPathWithinDir(realRoot, realTarget) {
				return true
			}
		}
	}
	return false
}

func (h *Handler) isPathWithinRegisteredLibraries(ctx context.Context, realTarget string) bool {
	if h == nil || h.repo == nil || realTarget == "" {
		return false
	}
	libs, err := h.repo.ListLibraries(ctx)
	if err != nil {
		return false
	}
	return isPathWithinLibraries(libs, realTarget)
}

func resolveRealMediaDir(audioPath string) string {
	if realMedia, err := filepath.EvalSymlinks(audioPath); err == nil {
		return filepath.Clean(filepath.Dir(realMedia))
	}
	if realDir, err := filepath.EvalSymlinks(filepath.Dir(audioPath)); err == nil {
		return filepath.Clean(realDir)
	}
	if absDir, err := filepath.Abs(filepath.Dir(audioPath)); err == nil {
		return filepath.Clean(absDir)
	}
	return ""
}

func (h *Handler) resolveSafeLRCFile(ctx context.Context, audioPath string) (resolvedPath string, origCandidate string, permErr error) {
	if strings.TrimSpace(audioPath) == "" || isHTTPURL(audioPath) {
		return "", "", nil
	}
	realMediaDir := resolveRealMediaDir(audioPath)
	base := strings.TrimSuffix(audioPath, filepath.Ext(audioPath))
	for _, ext := range []string{".lrc", ".LRC"} {
		candidate := base + ext
		lfi, err := os.Lstat(candidate)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return "", candidate, err
			}
			continue
		}
		if lfi.IsDir() {
			continue
		}
		isSymlink := lfi.Mode()&os.ModeSymlink != 0
		realTarget, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return "", candidate, err
			}
			continue
		}
		realTarget = filepath.Clean(realTarget)
		if strings.EqualFold(filepath.Ext(realTarget), ".strm") || strings.EqualFold(filepath.Ext(candidate), ".strm") {
			continue
		}
		tfi, stErr := os.Stat(realTarget)
		if stErr != nil {
			if errors.Is(stErr, os.ErrPermission) {
				return "", candidate, stErr
			}
			continue
		}
		if tfi.IsDir() || !tfi.Mode().IsRegular() {
			continue
		}
		if isSymlink || (realMediaDir != "" && !isAudioPathWithinDir(realMediaDir, realTarget)) {
			if !isAudioPathWithinDir(realMediaDir, realTarget) && !h.isPathWithinRegisteredLibraries(ctx, realTarget) {
				continue
			}
		}
		return realTarget, candidate, nil
	}
	return "", "", nil
}

var (
	lrcTimeRe = regexp.MustCompile(`\[(\d{1,3}):(\d{2})(?:[.:](\d{1,3}))?\]`)
	lrcTagRe  = regexp.MustCompile(`^\[([a-zA-Z]+):(.*)\]$`)
)

// ParseLRC parses standard LRC lyrics text into an Emby-compatible LyricDto.
// Supports multiple timestamps per line (e.g. [00:12.00][01:20.50]Chorus), metadata tags,
// and [offset:ms] adjustment.
func ParseLRC(content string) *LyricDto {
	content = strings.TrimPrefix(content, "\ufeff")
	out := &LyricDto{
		Lyrics: []LyricLine{},
	}

	var offsetMs int64
	type rawEntry struct {
		ticks int64
		text  string
		order int
	}
	var synced []rawEntry
	var unsynced []LyricLine
	order := 0

	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}

		matches := lrcTimeRe.FindAllStringSubmatchIndex(line, -1)
		if len(matches) > 0 {
			text := strings.TrimSpace(lrcTimeRe.ReplaceAllString(line, ""))
			for _, m := range matches {
				sub := lrcTimeRe.FindStringSubmatch(line[m[0]:m[1]])
				if len(sub) < 3 {
					continue
				}
				mins, _ := strconv.ParseInt(sub[1], 10, 64)
				secs, _ := strconv.ParseInt(sub[2], 10, 64)
				var ms int64
				if len(sub) >= 4 && sub[3] != "" {
					frac := sub[3]
					switch len(frac) {
					case 1:
						v, _ := strconv.ParseInt(frac, 10, 64)
						ms = v * 100
					case 2:
						v, _ := strconv.ParseInt(frac, 10, 64)
						ms = v * 10
					default:
						v, _ := strconv.ParseInt(frac[:3], 10, 64)
						ms = v
					}
				}
				totalMs := mins*60_000 + secs*1000 + ms
				synced = append(synced, rawEntry{
					ticks: totalMs * (ticksPerSecond / 1000),
					text:  text,
					order: order,
				})
				order++
			}
			continue
		}

		// Metadata tag like [ar:Artist] or [offset:+500]
		if tag := lrcTagRe.FindStringSubmatch(line); len(tag) == 3 {
			key := strings.ToLower(strings.TrimSpace(tag[1]))
			val := strings.TrimSpace(tag[2])
			switch key {
			case "ar":
				out.Metadata.Artist = val
			case "ti":
				out.Metadata.Title = val
			case "al":
				out.Metadata.Album = val
			case "by", "au":
				out.Metadata.Author = val
			case "offset":
				if v, err := strconv.ParseInt(val, 10, 64); err == nil {
					offsetMs = v
				}
			}
			continue
		}

		unsynced = append(unsynced, LyricLine{Text: line})
	}

	if len(synced) > 0 {
		out.Metadata.IsSynced = true
		offsetTicks := offsetMs * (ticksPerSecond / 1000)
		for i := range synced {
			synced[i].ticks += offsetTicks
			if synced[i].ticks < 0 {
				synced[i].ticks = 0
			}
		}
		sort.SliceStable(synced, func(i, j int) bool {
			if synced[i].ticks == synced[j].ticks {
				return synced[i].order < synced[j].order
			}
			return synced[i].ticks < synced[j].ticks
		})
		for _, e := range synced {
			t := e.ticks
			out.Lyrics = append(out.Lyrics, LyricLine{
				Text:  e.text,
				Start: &t,
			})
		}
	} else if len(unsynced) > 0 {
		out.Lyrics = unsynced
	}

	return out
}

func (h *Handler) resolveSafeLocalAudioPath(ctx context.Context, mediaPath string, allowStrm bool) (string, error) {
	lfi, err := os.Lstat(mediaPath)
	if err != nil {
		return "", err
	}
	if lfi.IsDir() {
		return "", os.ErrNotExist
	}
	isSymlink := lfi.Mode()&os.ModeSymlink != 0

	realPath, err := filepath.EvalSymlinks(mediaPath)
	if err != nil {
		return "", err
	}
	realPath = filepath.Clean(realPath)
	if !allowStrm && strings.EqualFold(filepath.Ext(realPath), ".strm") {
		return "", errAudioPathForbidden
	}

	if h != nil && h.repo != nil {
		libs, lErr := h.repo.ListLibraries(ctx)
		if lErr != nil {
			return "", lErr
		}
		if len(libs) > 0 {
			if !isPathWithinLibraries(libs, realPath) {
				return "", errAudioPathForbidden
			}
		} else if isSymlink {
			var origDir string
			if d, dErr := filepath.EvalSymlinks(filepath.Dir(mediaPath)); dErr == nil {
				origDir = filepath.Clean(d)
			} else if d, dErr := filepath.Abs(filepath.Dir(mediaPath)); dErr == nil {
				origDir = filepath.Clean(d)
			}
			if origDir == "" || !isAudioPathWithinDir(origDir, realPath) {
				return "", errAudioPathForbidden
			}
		}
	} else if isSymlink {
		var origDir string
		if d, dErr := filepath.EvalSymlinks(filepath.Dir(mediaPath)); dErr == nil {
			origDir = filepath.Clean(d)
		} else if d, dErr := filepath.Abs(filepath.Dir(mediaPath)); dErr == nil {
			origDir = filepath.Clean(d)
		}
		if origDir == "" || !isAudioPathWithinDir(origDir, realPath) {
			return "", errAudioPathForbidden
		}
	}

	fi, err := os.Stat(realPath)
	if err != nil {
		return "", err
	}
	if fi.IsDir() || !fi.Mode().IsRegular() {
		return "", os.ErrNotExist
	}
	return realPath, nil
}

func (h *Handler) resolveStrmAudio(ctx context.Context, strmPath string) (string, error) {
	u, _, err := h.resolveStrmAudioFull(ctx, strmPath)
	return u, err
}

func (h *Handler) resolveStrmAudioFull(ctx context.Context, strmPath string) (string, bool, error) {
	u, _, is302, err := h.resolveStrmAudioWithHeaders(ctx, strmPath)
	return u, is302, err
}

func (h *Handler) resolveStrmAudioWithHeaders(ctx context.Context, strmPath string) (string, map[string]string, bool, error) {
	var (
		resolved string
		headers  map[string]string
		is302    bool
	)
	if h.streamResolverWithHeaders != nil {
		res, err := h.streamResolverWithHeaders(ctx, strmPath)
		if err != nil {
			return "", nil, false, err
		}
		if res != nil {
			resolved = strings.TrimSpace(res.URL)
			headers = res.Headers
			is302 = res.Is302
		}
	} else if h.streamResolverFull != nil {
		u, redirect302, err := h.streamResolverFull(ctx, strmPath)
		if err != nil {
			return "", nil, false, err
		}
		resolved = strings.TrimSpace(u)
		is302 = redirect302
	} else if h.streamResolver != nil {
		u, err := h.streamResolver(ctx, strmPath)
		if err != nil {
			return "", nil, false, err
		}
		resolved = strings.TrimSpace(u)
	} else {
		realStrm, sErr := h.resolveSafeLocalAudioPath(ctx, strmPath, true)
		if sErr != nil {
			return "", nil, false, sErr
		}
		resolved = readFirstLineAudioURL(realStrm)
		if h.cfg != nil && h.cfg.Snapshot().EnableSTRM302 {
			is302 = true
		}
	}
	if resolved == "" {
		return "", nil, false, errors.New("empty or invalid strm file")
	}
	if !isHTTPURL(resolved) {
		return "", nil, false, errors.New("strm target must be an http/https url")
	}
	if err := h.validateRemoteAudioURL(resolved); err != nil {
		return "", nil, false, err
	}
	return resolved, headers, is302, nil
}

func readFirstLineAudioURL(strmPath string) string {
	lfi, err := os.Lstat(strmPath)
	if err != nil || lfi.IsDir() {
		return ""
	}
	isSymlink := lfi.Mode()&os.ModeSymlink != 0
	realPath, err := filepath.EvalSymlinks(strmPath)
	if err != nil {
		return ""
	}
	realPath = filepath.Clean(realPath)
	if isSymlink {
		var origDir string
		if d, dErr := filepath.EvalSymlinks(filepath.Dir(strmPath)); dErr == nil {
			origDir = filepath.Clean(d)
		} else if d, dErr := filepath.Abs(filepath.Dir(strmPath)); dErr == nil {
			origDir = filepath.Clean(d)
		}
		if origDir == "" || !isAudioPathWithinDir(origDir, realPath) {
			return ""
		}
	}
	fi, err := os.Stat(realPath)
	if err != nil || fi.IsDir() || !fi.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(realPath)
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
			if isHTTPURL(candidate) {
				return candidate
			}
			return ""
		}
	}
	return ""
}

func redactAudioLogURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
			trimmed = trimmed[:idx]
		}
		if schemeIdx := strings.Index(trimmed, "://"); schemeIdx >= 0 {
			rest := trimmed[schemeIdx+3:]
			if slashIdx := strings.IndexByte(rest, '/'); slashIdx >= 0 {
				rest = rest[:slashIdx]
			}
			if atIdx := strings.LastIndexByte(rest, '@'); atIdx >= 0 {
				rest = rest[atIdx+1:]
			}
			return strings.ToLower(trimmed[:schemeIdx]) + "://" + rest + "/redacted"
		}
		return "http://redacted/redacted"
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host + "/redacted"
}

func redactAudioLogErr(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue != nil {
		return &url.Error{
			Op:  ue.Op,
			URL: redactAudioLogURL(ue.URL),
			Err: ue.Err,
		}
	}
	return err
}

func (h *Handler) proxyRemoteAudio(w http.ResponseWriter, r *http.Request, targetURL string) {
	h.proxyRemoteAudioWithHeaders(w, r, targetURL, nil)
}

func (h *Handler) proxyRemoteAudioWithHeaders(w http.ResponseWriter, r *http.Request, targetURL string, customHeaders map[string]string) {
	if err := h.validateRemoteAudioURL(targetURL); err != nil {
		slog.Error("blocked upstream audio url", "url", redactAudioLogURL(targetURL), "error", redactAudioLogErr(err))
		httpx.Error(w, http.StatusBadGateway, "blocked upstream audio url")
		return
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, nil)
	if err != nil {
		slog.Error("invalid upstream audio url", "url", redactAudioLogURL(targetURL), "error", redactAudioLogErr(err))
		httpx.Error(w, http.StatusBadGateway, "invalid upstream audio url")
		return
	}
	for k, v := range customHeaders {
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if key == "" || val == "" || strings.ContainsAny(key, "\r\n\x00") || strings.ContainsAny(val, "\r\n\x00") {
			continue
		}
		switch strings.ToLower(key) {
		case "user-agent", "referer", "cookie", "authorization", "origin":
			upReq.Header.Set(key, val)
		}
	}
	if rng := r.Header.Get("Range"); rng != "" {
		upReq.Header.Set("Range", rng)
	}
	if ifRange := r.Header.Get("If-Range"); ifRange != "" {
		upReq.Header.Set("If-Range", ifRange)
	}
	if upReq.Header.Get("User-Agent") == "" {
		ua := r.Header.Get("User-Agent")
		if ua == "" {
			ua = defaultAudioBrowserUA
		}
		upReq.Header.Set("User-Agent", ua)
	}

	var client *http.Client
	if h.customProxyClient {
		client = h.httpClient
	} else if h.isAllowedStrmLoopback(targetURL) {
		client = netutil.NewSafeHTTPClient(0, true)
		baseRedirect := client.CheckRedirect
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := h.validateRemoteAudioURL(req.URL.String()); err != nil {
				return err
			}
			if baseRedirect != nil {
				return baseRedirect(req, via)
			}
			return nil
		}
		defer client.CloseIdleConnections()
	} else {
		client = h.httpClient
		if client == nil {
			client = netutil.NewSafeHTTPClientNoLoopback(0, true)
			defer client.CloseIdleConnections()
		}
	}
	resp, err := client.Do(upReq)
	if err != nil {
		slog.Error("upstream audio request failed", "url", redactAudioLogURL(targetURL), "error", redactAudioLogErr(err))
		httpx.Error(w, http.StatusBadGateway, "upstream audio error")
		return
	}
	defer resp.Body.Close()

	for _, hdr := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if val := resp.Header.Get(hdr); val != "" {
			w.Header().Set(hdr, val)
		}
	}
	fallbackCT := "application/octet-stream"
	if u, parseErr := url.Parse(targetURL); parseErr == nil {
		fallbackCT = audioContentType(u.Path)
	}
	w.Header().Set("Content-Type", sanitizeProxyAudioContentType(resp.Header.Get("Content-Type"), fallbackCT))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}

func sanitizeProxyAudioContentType(rawCT, fallbackCT string) string {
	trimmed := strings.TrimSpace(rawCT)
	if trimmed == "" {
		if fallbackCT != "" {
			return fallbackCT
		}
		return "application/octet-stream"
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "application/octet-stream"
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "video/") {
		return mediaType
	}
	switch mediaType {
	case "application/octet-stream",
		"application/vnd.apple.mpegurl",
		"application/x-mpegurl",
		"application/mp4",
		"application/ogg",
		"text/vtt":
		return mediaType
	default:
		return "application/octet-stream"
	}
}

func isHTTPURL(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func passthrough(next http.Handler) http.Handler { return next }
