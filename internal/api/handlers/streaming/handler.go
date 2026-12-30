package streaming

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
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
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/core/playback"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	defaultBrowserUA       = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxImageDim            = 4096
	lazyStrmProbeTimeout   = 8 * time.Second
)

var defaultFallbackFontCandidates = []string{
	"/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
	"/usr/share/fonts/noto-cjk/NotoSansCJK-Regular.ttc",
	"/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc",
	"/usr/share/fonts/truetype/wqy/wqy-microhei.ttc",
}

type strmLoopbackAllowlister interface {
	IsAllowedLoopbackHost(rawURL string) bool
}

func clampImageDim(v int) int {
	if v < 0 {
		return 0
	}
	if v > maxImageDim {
		return maxImageDim
	}
	return v
}

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

type Handler struct {
	repo                 *sqlite.LibraryRepo
	userRepo             *sqlite.UserRepo
	engine               *playback.Engine
	imaging              *imaging.Service
	extractor            *transcode.Extractor
	transcodeMgr         *transcode.Manager
	registry             *plugins.Registry
	dataDir              string
	systemFontCandidates []string
	httpClient           *http.Client
	customProxyClient    bool
	allowTestLocalPaths  bool
	asyncSubtitleWait    time.Duration
	probeGroup           singleflight.Group
	probeFunc            func(ctx context.Context, targetURL string) (*scanner.ProbeResult, error)
	auth                 AuthFuncs
}

func New(repo *sqlite.LibraryRepo, engine *playback.Engine, img *imaging.Service) *Handler {
	return &Handler{
		repo:       repo,
		engine:     engine,
		imaging:    img,
		httpClient: netutil.NewSafeHTTPClientNoLoopback(0, true),
	}
}

// SetProxyClient overrides the HTTP client used for remote STRM reverse-proxying (primarily for testing).
func (h *Handler) SetProxyClient(client *http.Client) {
	if client != nil {
		h.httpClient = client
		h.customProxyClient = true
	}
}

// SetPluginRegistry attaches the plugin registry so STRM loopback allowlists can be consulted.
func (h *Handler) SetPluginRegistry(reg *plugins.Registry) {
	h.registry = reg
}

// SetDataDir sets the server data directory used to locate custom fallback CJK fonts.
func (h *Handler) SetDataDir(dir string) {
	h.dataDir = strings.TrimSpace(dir)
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

func (h *Handler) validateRemoteStreamURL(targetURL string) error {
	if h != nil && (h.customProxyClient || h.isAllowedStrmLoopback(targetURL)) {
		return netutil.ValidateRemoteURL(targetURL, true)
	}
	return netutil.ValidateRemoteURLNoLoopback(targetURL, true)
}

// SetExtractor configures the embedded subtitle extractor used when a requested subtitle stream is not external.
func (h *Handler) SetExtractor(ext *transcode.Extractor) {
	h.extractor = ext
}

// SetTranscodeManager attaches a transcode.Manager to enforce global SimultaneousStreamLimit on direct streams.
func (h *Handler) SetTranscodeManager(tm *transcode.Manager) {
	h.transcodeMgr = tm
}

// SetUserRepo attaches a UserRepo for per-user library access control on playback/streaming/download/subtitles.
func (h *Handler) SetUserRepo(userRepo *sqlite.UserRepo) {
	h.userRepo = userRepo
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

func (h *Handler) isAuthenticated(r *http.Request) bool {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		return true
	}
	if h.auth.UserIDFromCtx != nil && strings.TrimSpace(h.auth.UserIDFromCtx(r.Context())) != "" {
		return true
	}
	return false
}

func (h *Handler) canAccessUserData(r *http.Request, targetUserID string) bool {
	normTarget := guid.Normalize(targetUserID)
	if normTarget == "" {
		return true
	}
	callerID, isAdmin := h.callerIdentity(r)
	if isAdmin || callerID == "" {
		return true
	}
	return callerID == normTarget
}

func (h *Handler) canDownloadContent(r *http.Request) bool {
	if h.userRepo == nil {
		return true
	}
	callerID, isAdmin := h.callerIdentity(r)
	if isAdmin {
		return true
	}
	if callerID == "" {
		return false
	}
	u, err := h.userRepo.GetUserByID(r.Context(), callerID)
	if err != nil || u == nil {
		return false
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return true
	}
	return u.Policy.EnableContentDownloading
}

func (h *Handler) callerPolicy(r *http.Request) (*dto.UserPolicy, bool) {
	callerID, isAdmin := h.callerIdentity(r)
	if isAdmin {
		return nil, true
	}
	if h.userRepo != nil && callerID != "" {
		if u, err := h.userRepo.GetUserByID(r.Context(), callerID); err == nil && u != nil {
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

func (h *Handler) canPlayMedia(r *http.Request) bool {
	pol, isAdmin := h.callerPolicy(r)
	if isAdmin || pol == nil {
		return true
	}
	return pol.EnableMediaPlayback
}

func matchesBlockUnratedType(itemType, mediaType string, blockUnrated []string) bool {
	if strings.EqualFold(itemType, "CollectionFolder") ||
		strings.EqualFold(itemType, "Folder") ||
		strings.EqualFold(itemType, "UserView") ||
		strings.EqualFold(itemType, "Person") ||
		strings.EqualFold(itemType, "Genre") ||
		strings.EqualFold(itemType, "MusicGenre") ||
		strings.EqualFold(itemType, "GameGenre") ||
		strings.EqualFold(itemType, "Studio") {
		return false
	}
	for _, b := range blockedOrEmpty(blockUnrated) {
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
		if strings.EqualFold(t, "Music") && (strings.EqualFold(itemType, "Audio") || strings.EqualFold(itemType, "MusicAlbum") || strings.EqualFold(itemType, "MusicArtist") || strings.EqualFold(mediaType, "Audio")) {
			return true
		}
	}
	return false
}

func blockedOrEmpty(in []string) []string { return in }

func (h *Handler) isPlaylistPublic(ctx context.Context, playlistID string) bool {
	if h.userRepo == nil {
		return false
	}
	normID := guid.Normalize(playlistID)
	if normID == "" {
		return false
	}
	raw, err := h.userRepo.GetServerConfig(ctx, "item_visibility_"+normID)
	if err != nil || strings.TrimSpace(raw) == "" {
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
			if strings.EqualFold(rec.Type, "Playlist") && strings.TrimSpace(rec.ParentID) != "" {
				if guid.Normalize(rec.ParentID) != guid.Normalize(ac.User.ID) {
					return false
				}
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
	callerID, isAdmin := h.callerIdentity(r)
	if isAdmin {
		return true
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
	u, err := h.userRepo.GetUserByID(r.Context(), callerID)
	if err != nil || u == nil {
		return false
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return true
	}
	if strings.EqualFold(rec.Type, "Playlist") && strings.TrimSpace(rec.ParentID) != "" && !h.isPlaylistPublic(r.Context(), rec.ID) {
		if guid.Normalize(rec.ParentID) != guid.Normalize(callerID) {
			return false
		}
	}
	if rec.LibraryID != "" && !h.CanAccessLibrary(r.Context(), callerID, rec.LibraryID) {
		return false
	}
	blocked, err := h.repo.IsItemBlockedByPolicy(r.Context(), rec, u.Policy)
	return err == nil && !blocked
}

func isLocalOrSubnetRequest(r *http.Request, subnets []string) bool {
	return netutil.IsLocalOrSubnetRequest(r, subnets)
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, auth AuthFuncs) {
	h.auth = auth
	wrapAuth := auth.RequireAuth
	if wrapAuth == nil {
		wrapAuth = passthrough
	}

	// PlaybackInfo
	mux.Handle("GET /Items/{Id}/PlaybackInfo", wrapAuth(http.HandlerFunc(h.handlePlaybackInfo)))
	mux.Handle("POST /Items/{Id}/PlaybackInfo", wrapAuth(http.HandlerFunc(h.handlePlaybackInfo)))

	// Video Direct Stream / Original (Go 1.22+ GET pattern automatically matches GET and HEAD)
	mux.Handle("GET /Videos/{Id}/{File}", wrapAuth(http.HandlerFunc(h.handleVideoStream)))

	// Subtitles (handles /Videos/{Id}/{MediaSourceId}/Subtitles/{Index}/Stream.{Format})
	mux.Handle("GET /Videos/{Id}/{MediaSourceId}/Subtitles/{Index}/{StreamFile}", wrapAuth(http.HandlerFunc(h.handleSubtitle)))

	// Images (publicly cacheable by Emby clients with tag, no mandatory auth required)
	mux.HandleFunc("GET /Items/{Id}/Images/{Type}", h.handleImage)
	mux.HandleFunc("HEAD /Items/{Id}/Images/{Type}", h.handleImage)
	mux.HandleFunc("GET /Items/{Id}/Images/{Type}/{Index}", h.handleImage)
	mux.HandleFunc("HEAD /Items/{Id}/Images/{Type}/{Index}", h.handleImage)

	// Download
	mux.Handle("GET /Items/{Id}/Download", wrapAuth(http.HandlerFunc(h.handleDownload)))

	// Fallback CJK font for ASS/SSA subtitle rendering (public read-only for JASSUB WebWorker)
	mux.HandleFunc("GET /System/Fonts/Fallback", h.handleFallbackFont)
	mux.HandleFunc("HEAD /System/Fonts/Fallback", h.handleFallbackFont)
}

func (h *Handler) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	itemID := r.PathValue("Id")
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	q := httpx.ParseQuery(r)

	var req playback.PlaybackInfoRequest
	if r.Body != nil && r.Method == http.MethodPost {
		_ = httpx.DecodeJSONLimit(r, &req, 0)
	}
	if req.UserID == "" {
		req.UserID = q.Get("UserId")
		if req.UserID == "" && h.auth.UserIDFromCtx != nil {
			req.UserID = h.auth.UserIDFromCtx(r.Context())
		}
	}
	if req.UserID != "" && !h.canAccessUserData(r, req.UserID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if req.MediaSourceID == "" {
		req.MediaSourceID = q.Get("MediaSourceId")
	}
	if req.MaxStreamingBitrate == 0 {
		req.MaxStreamingBitrate = q.Int("MaxStreamingBitrate", 0)
	}
	if req.MaxWidth == 0 {
		req.MaxWidth = q.Int("MaxWidth", 0)
	}
	if req.MaxHeight == 0 {
		req.MaxHeight = q.Int("MaxHeight", 0)
	}
	if req.StartTimeTicks == 0 {
		req.StartTimeTicks = q.Int64("StartTimeTicks", 0)
	}
	if req.AudioStreamIndex == nil && q.Has("AudioStreamIndex") {
		v := q.Int("AudioStreamIndex", 0)
		req.AudioStreamIndex = &v
	}
	if req.SubtitleStreamIndex == nil && q.Has("SubtitleStreamIndex") {
		v := q.Int("SubtitleStreamIndex", 0)
		req.SubtitleStreamIndex = &v
	}
	if req.EnableDirectPlay == nil {
		req.EnableDirectPlay = q.Bool("EnableDirectPlay")
	}
	if req.EnableDirectStream == nil {
		req.EnableDirectStream = q.Bool("EnableDirectStream")
	}
	if req.EnableTranscoding == nil {
		req.EnableTranscoding = q.Bool("EnableTranscoding")
	}

	// [H-05] Clamp MaxStreamingBitrate for remote non-LAN clients when effective remote bitrate limit > 0.
	{
		var globalRemote int
		var localSubnets []string
		if h.engine != nil && h.engine.Config() != nil {
			snap := h.engine.Config().Snapshot()
			globalRemote = snap.RemoteClientBitrateLimit
			localSubnets = snap.LocalNetworkSubnets
		}
		userRemote := 0
		if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userRemote = pol.RemoteClientBitrateLimit
		}
		if remoteLimit := effectiveRemoteBitrateLimit(globalRemote, userRemote); remoteLimit > 0 && !isLocalOrSubnetRequest(r, localSubnets) {
			if req.MaxStreamingBitrate <= 0 || req.MaxStreamingBitrate > remoteLimit {
				req.MaxStreamingBitrate = remoteLimit
			}
			if req.DeviceProfile != nil && (req.DeviceProfile.MaxStreamingBitrate <= 0 || req.DeviceProfile.MaxStreamingBitrate > remoteLimit) {
				req.DeviceProfile.MaxStreamingBitrate = remoteLimit
			}
		}
	}

	// [H-05] Enforce per-user transcoding & remuxing policy flags on non-admin callers.
	if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
		isAudio := false
		if h.repo != nil {
			if rec, recErr := h.repo.GetItemRecordByID(r.Context(), itemID); recErr == nil && rec != nil {
				isAudio = strings.EqualFold(rec.Type, "Audio") || strings.EqualFold(rec.Type, "AudioBook") || strings.EqualFold(rec.MediaType, "Audio")
			}
		}
		if (isAudio && !pol.EnableAudioPlaybackTranscoding) || (!isAudio && !pol.EnableVideoPlaybackTranscoding) {
			f := false
			req.EnableTranscoding = &f
		}
		if !pol.EnablePlaybackRemuxing {
			f := false
			req.EnableDirectStream = &f
		}
	}

	h.maybeLazyProbeStrm(r.Context(), itemID, req.MediaSourceID)

	resp, _, err := h.engine.Decide(r.Context(), itemID, req)
	if errors.Is(err, playback.ErrPlaybackForbidden) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "item not found")
		return
	}
	if err != nil {
		slog.Error("failed to determine playback info", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to determine playback info")
		return
	}
	if _, isAdmin := h.callerIdentity(r); h.isAuthenticated(r) && !isAdmin {
		dto.SanitizePlaybackInfo(resp)
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && strings.TrimSpace(ac.Token) != "" {
		appendAPIKeyToPlaybackInfo(resp, ac.Token)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.JSON(w, http.StatusOK, resp)
}

func appendAPIKeyToPlaybackInfo(resp *dto.PlaybackInfoResponse, token string) {
	if resp == nil || strings.TrimSpace(token) == "" {
		return
	}
	for i := range resp.MediaSources {
		ms := &resp.MediaSources[i]
		ms.DirectStreamUrl = appendAPIKeyQuery(ms.DirectStreamUrl, token)
		ms.TranscodingUrl = appendAPIKeyQuery(ms.TranscodingUrl, token)
		for j := range ms.MediaStreams {
			ms.MediaStreams[j].DeliveryUrl = appendAPIKeyQuery(ms.MediaStreams[j].DeliveryUrl, token)
		}
	}
}

func appendAPIKeyQuery(rawURL, token string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") {
		return rawURL
	}
	parsed, err := url.Parse(trimmed)
	if err == nil {
		for k := range parsed.Query() {
			if strings.EqualFold(k, "api_key") {
				return trimmed
			}
		}
	}
	sep := "?"
	if strings.Contains(trimmed, "?") {
		sep = "&"
	}
	return trimmed + sep + "api_key=" + url.QueryEscape(token)
}

func (h *Handler) handleVideoStream(w http.ResponseWriter, r *http.Request) {
	fileSeg := strings.ToLower(r.PathValue("File"))
	if fileSeg == "index.bif" {
		h.handleVideoBIF(w, r)
		return
	}
	if fileSeg != "stream" && !strings.HasPrefix(fileSeg, "stream.") && !strings.HasPrefix(fileSeg, "original.") {
		httpx.Error(w, http.StatusNotFound, "unsupported stream endpoint")
		return
	}
	h.serveMediaFile(w, r, false)
}

// handleVideoBIF serves pre-generated or sidecar Roku/Emby BIF preview archives from cache only.
// It intentionally never invokes FFmpeg on demand; BIF files are generated exclusively by the
// scheduled GenerateBifThumbnails task (or placed alongside media as sidecar .bif files).
func (h *Handler) handleVideoBIF(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if h.extractor == nil {
		httpx.Error(w, http.StatusNotFound, "bif not found")
		return
	}
	q := httpx.ParseQuery(r)
	mediaSourceID := guid.Normalize(q.Get("MediaSourceId"))
	width := transcode.ParseBIFWidthParam(q.Get("Width"))
	mediaPath, _ := h.resolveMediaPath(r.Context(), itemID, mediaSourceID)
	bifPath := h.extractor.FindExistingBIF(mediaPath, itemID, width)
	if bifPath == "" {
		httpx.Error(w, http.StatusNotFound, "bif not found")
		return
	}
	realBIF, evalErr := filepath.EvalSymlinks(bifPath)
	if evalErr != nil {
		if errors.Is(evalErr, os.ErrPermission) {
			logAndWritePermissionDenied(w, bifPath, evalErr)
			return
		}
		if os.IsNotExist(evalErr) {
			httpx.Error(w, http.StatusNotFound, "bif not found")
			return
		}
		httpx.Error(w, http.StatusForbidden, "bif path is not accessible")
		return
	}
	realBIF = filepath.Clean(realBIF)
	if strings.EqualFold(filepath.Ext(realBIF), ".strm") {
		httpx.Error(w, http.StatusForbidden, "invalid bif path")
		return
	}
	if !h.isAllowedBIFPath(r.Context(), realBIF, mediaPath) {
		httpx.Error(w, http.StatusForbidden, "bif path outside allowed directories")
		return
	}
	fi, stErr := os.Stat(realBIF)
	if stErr != nil {
		if errors.Is(stErr, os.ErrPermission) {
			logAndWritePermissionDenied(w, bifPath, stErr)
			return
		}
		httpx.Error(w, http.StatusNotFound, "bif not found")
		return
	}
	if fi.IsDir() || !fi.Mode().IsRegular() {
		httpx.Error(w, http.StatusNotFound, "bif not found")
		return
	}
	f, err := os.Open(realBIF)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, bifPath, err)
			return
		}
		httpx.Error(w, http.StatusNotFound, "bif not found")
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || stat.IsDir() || !stat.Mode().IsRegular() {
		httpx.Error(w, http.StatusNotFound, "bif not found")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, "index.bif", stat.ModTime(), f)
}

func (h *Handler) isAllowedBIFPath(ctx context.Context, realBIF, itemMediaPath string) bool {
	if realBIF == "" {
		return false
	}
	realBIF = filepath.Clean(realBIF)

	// 1. Server BIF cache directories (<BifCacheDir>, <DataDir>/cache/bif, <os.TempDir()>/ambra-bif).
	var cacheDirs []string
	cacheDirs = append(cacheDirs, filepath.Join(os.TempDir(), "ambra-bif"))
	if h.engine != nil && h.engine.Config() != nil {
		cfg := h.engine.Config()
		cacheDirs = append(cacheDirs, cfg.BifCacheDir())
		if snap := cfg.Snapshot(); strings.TrimSpace(snap.DataDir) != "" {
			cacheDirs = append(cacheDirs, filepath.Join(snap.DataDir, "cache", "bif"))
		}
	}
	if h.extractor != nil {
		cacheDirs = append(cacheDirs, filepath.Dir(filepath.Dir(h.extractor.BifCachePath("probe", transcode.DefaultBIFWidth))))
	}
	for _, cd := range cacheDirs {
		if dir := resolveAllowedDir(cd); dir != "" && isStreamingPathWithinDir(dir, realBIF) {
			return true
		}
	}

	// 2. Registered library roots when available.
	hasRegisteredLibs := false
	if h.repo != nil {
		if libs, err := h.repo.ListLibraries(ctx); err == nil && len(libs) > 0 {
			for _, lib := range libs {
				for _, rawRoot := range lib.Paths {
					if dir := resolveAllowedDir(rawRoot); dir != "" {
						hasRegisteredLibs = true
						if isStreamingPathWithinDir(dir, realBIF) {
							return true
						}
					}
				}
			}
		}
	}
	if hasRegisteredLibs {
		return false
	}

	// 3. Fallback when no libraries are registered at all: only allow inside the item's own resolved media directory.
	if strings.TrimSpace(itemMediaPath) != "" && !isHTTPURL(itemMediaPath) {
		var mediaDir string
		if realMedia, err := filepath.EvalSymlinks(itemMediaPath); err == nil {
			mediaDir = filepath.Clean(filepath.Dir(realMedia))
		} else if d := resolveAllowedDir(filepath.Dir(itemMediaPath)); d != "" {
			mediaDir = d
		}
		if mediaDir != "" && isStreamingPathWithinDir(mediaDir, realBIF) {
			return true
		}
	}
	return false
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

func (h *Handler) handleDownload(w http.ResponseWriter, r *http.Request) {
	if !h.canDownloadContent(r) {
		httpx.Error(w, http.StatusForbidden, "content downloading is disabled")
		return
	}
	h.serveMediaFile(w, r, true)
}

func (h *Handler) serveMediaFile(w http.ResponseWriter, r *http.Request, asAttachment bool) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !asAttachment && !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	if !asAttachment && h.repo != nil {
		if rec, recErr := h.repo.GetItemRecordByID(r.Context(), itemID); recErr == nil && rec != nil {
			if strings.EqualFold(rec.Type, "Book") || strings.EqualFold(rec.MediaType, "Book") ||
				strings.EqualFold(rec.Type, "Photo") || strings.EqualFold(rec.MediaType, "Photo") {
				httpx.Error(w, http.StatusForbidden, "book and photo items cannot be streamed via video stream endpoint")
				return
			}
		}
	}
	q := httpx.ParseQuery(r)
	mediaSourceID := guid.Normalize(q.Get("MediaSourceId"))

	mediaSrc, mediaPath, err := h.resolveMediaSourceAndPath(r.Context(), itemID, mediaSourceID)
	if errors.Is(err, sqlite.ErrNotFound) {
		httpx.Error(w, http.StatusNotFound, "media source not found")
		return
	}
	if err != nil {
		slog.Error("failed to resolve media path", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to resolve media path")
		return
	}

	// [M-02] Enforce RemoteClientBitrateLimit on remote direct streams (downloads exempt).
	if !asAttachment {
		globalRemote := 0
		var localSubnets []string
		if h.engine != nil && h.engine.Config() != nil {
			snap := h.engine.Config().Snapshot()
			globalRemote = snap.RemoteClientBitrateLimit
			localSubnets = snap.LocalNetworkSubnets
		}
		userRemote := 0
		if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userRemote = pol.RemoteClientBitrateLimit
		}
		if limit := effectiveRemoteBitrateLimit(globalRemote, userRemote); limit > 0 && !isLocalOrSubnetRequest(r, localSubnets) {
			if mediaSrc != nil && mediaSrc.Bitrate > limit {
				httpx.Error(w, http.StatusForbidden, "direct stream exceeds remote client bitrate limit")
				return
			}
		}
	}

	// Check STRM 302 resolution first
	forceProxy := false
	if b := q.Bool("proxy"); b != nil && *b {
		forceProxy = true
	}
	var resolvedHeaders map[string]string
	if strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		if h.engine == nil {
			httpx.Error(w, http.StatusBadGateway, "strm resolver unavailable")
			return
		}
		resolved, err := h.engine.ResolveStream(r.Context(), mediaPath)
		if err != nil {
			slog.Error("failed to resolve strm", "path", mediaPath, "error", err)
			httpx.Error(w, http.StatusBadGateway, "failed to resolve strm stream")
			return
		}
		if resolved == nil || !isHTTPURL(resolved.URL) {
			httpx.Error(w, http.StatusBadGateway, "invalid strm target url")
			return
		}
		targetURL := strings.TrimSpace(resolved.URL)
		if err := h.validateRemoteStreamURL(targetURL); err != nil {
			slog.Error("blocked upstream stream url", "url", redactLogURL(targetURL), "error", redactLogErr(err))
			httpx.Error(w, http.StatusBadGateway, "blocked upstream stream url")
			return
		}
		resolvedHeaders = resolved.Headers
		if resolved.Is302 && !forceProxy && len(resolvedHeaders) == 0 {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, targetURL, http.StatusFound)
			return
		}
		mediaPath = targetURL
	}

	// [3.1-3] Enforce SimultaneousStreamLimit on active DirectPlay / DirectStream deliveries.
	if !asAttachment && r.Method != http.MethodHead && h.transcodeMgr != nil {
		globalLimit := 0
		if h.engine != nil && h.engine.Config() != nil {
			globalLimit = h.engine.Config().Snapshot().SimultaneousStreamLimit
		}
		userLimit := 0
		if pol, isAdmin := h.callerPolicy(r); !isAdmin && pol != nil {
			userLimit = pol.SimultaneousStreamLimit
		}
		if globalLimit > 0 || userLimit > 0 {
			callerID, _ := h.callerIdentity(r)
			slotKey := ""
			if ps := strings.TrimSpace(q.Get("PlaySessionId")); ps != "" {
				slotKey = "direct:" + callerID + ":" + itemID + ":" + ps
			}
			release, allowed := h.transcodeMgr.TryAcquireStreamSlotForUser(slotKey, callerID, globalLimit, userLimit)
			if !allowed {
				httpx.Error(w, http.StatusTooManyRequests, "simultaneous stream limit reached")
				return
			}
			defer release()
		}
	}

	// Reverse-proxy remote HTTP(S) streams (e.g. non-302 STRM, custom upstream headers, or explicit proxy=1/true)
	if isHTTPURL(mediaPath) {
		h.proxyRemoteMediaWithHeaders(w, r, mediaPath, resolvedHeaders, asAttachment)
		return
	}

	realPath, err := filepath.EvalSymlinks(mediaPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "media file missing on disk")
			return
		}
		httpx.Error(w, http.StatusForbidden, "media file path is not accessible")
		return
	}
	realPath = filepath.Clean(realPath)
	if strings.EqualFold(filepath.Ext(realPath), ".strm") {
		httpx.Error(w, http.StatusForbidden, "invalid media file path")
		return
	}
	if !h.isPathWithinRegisteredLibraries(r.Context(), realPath) {
		httpx.Error(w, http.StatusForbidden, "media file path is outside registered libraries")
		return
	}
	preStat, err := os.Stat(realPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "media file missing on disk")
			return
		}
		slog.Error("failed to stat media file", "path", mediaPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to read media file")
		return
	}
	if preStat.IsDir() {
		httpx.Error(w, http.StatusNotFound, "media file missing on disk")
		return
	}
	if !preStat.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "media file is not a regular file")
		return
	}

	f, err := os.Open(realPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, mediaPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "media file missing on disk")
			return
		}
		slog.Error("failed to open media file", "path", mediaPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to open media file")
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		slog.Error("failed to stat media file", "path", mediaPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to read media file")
		return
	}
	if stat.IsDir() {
		httpx.Error(w, http.StatusNotFound, "media file missing on disk")
		return
	}
	if !stat.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "media file is not a regular file")
		return
	}

	if ct := videoContentType(mediaPath); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if asAttachment {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, sanitizeContentDispositionFilename(filepath.Base(mediaPath))))
	}
	// http.ServeContent handles HTTP Range, If-Range, Accept-Ranges, HEAD, and 206 Partial Content natively.
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
}

func (h *Handler) resolveMediaPath(ctx context.Context, itemID, mediaSourceID string) (string, error) {
	_, p, err := h.resolveMediaSourceAndPath(ctx, itemID, mediaSourceID)
	return p, err
}

func (h *Handler) resolveMediaSourceAndPath(ctx context.Context, itemID, mediaSourceID string) (*sqlite.MediaSourceRecord, string, error) {
	sources, err := h.repo.GetMediaSourcesByItemID(ctx, itemID)
	if err == nil && len(sources) > 0 {
		if mediaSourceID != "" {
			for i := range sources {
				if guid.Normalize(sources[i].ID) == mediaSourceID {
					return &sources[i], sources[i].Path, nil
				}
			}
		}
		return &sources[0], sources[0].Path, nil
	}
	item, err := h.repo.GetItemRecordByID(ctx, itemID)
	if err != nil {
		return nil, "", err
	}
	if item.Path == "" {
		return nil, "", sqlite.ErrNotFound
	}
	return nil, item.Path, nil
}

func (h *Handler) isPathWithinRegisteredLibraries(ctx context.Context, realTarget string) bool {
	if realTarget == "" {
		return false
	}
	if h.repo == nil {
		return h.allowTestLocalPaths
	}
	libs, err := h.repo.ListLibraries(ctx)
	if err != nil {
		return false
	}
	cleanTarget := filepath.Clean(realTarget)
	hasRoots := false
	for _, lib := range libs {
		for _, rawRoot := range lib.Paths {
			dir := resolveAllowedDir(rawRoot)
			if dir == "" {
				continue
			}
			hasRoots = true
			if isStreamingPathWithinDir(dir, cleanTarget) {
				return true
			}
		}
	}
	if !hasRoots {
		return h.allowTestLocalPaths
	}
	return false
}

func isStreamingPathWithinDir(rootDir, targetFile string) bool {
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

func resolveAllowedDir(rawDir string) string {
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

func (h *Handler) isAllowedSubtitlePath(ctx context.Context, realSub, itemMediaPath string) bool {
	if realSub == "" {
		return false
	}
	realSub = filepath.Clean(realSub)

	// 1. Registered library roots when available.
	hasRegisteredLibs := false
	if h.repo != nil {
		if libs, err := h.repo.ListLibraries(ctx); err == nil && len(libs) > 0 {
			hasRegisteredLibs = true
			for _, lib := range libs {
				for _, rawRoot := range lib.Paths {
					if dir := resolveAllowedDir(rawRoot); dir != "" && isStreamingPathWithinDir(dir, realSub) {
						return true
					}
				}
			}
		}
	}

	// 2. Server subtitle cache directories (<DataDir>/cache/subtitles, <SubtitleCacheDir>, <os.TempDir()>/ambra-subtitles).
	var cacheDirs []string
	cacheDirs = append(cacheDirs, filepath.Join(os.TempDir(), "ambra-subtitles"))
	if h.engine != nil && h.engine.Config() != nil {
		cfg := h.engine.Config()
		cacheDirs = append(cacheDirs, cfg.SubtitleCacheDir())
		if snap := cfg.Snapshot(); strings.TrimSpace(snap.DataDir) != "" {
			cacheDirs = append(cacheDirs, filepath.Join(snap.DataDir, "cache", "subtitles"))
		}
	}
	if h.extractor != nil {
		cacheDirs = append(cacheDirs, filepath.Dir(h.extractor.SubtitleCachePath("probe", "probe", 0, "srt")))
	}
	for _, cd := range cacheDirs {
		if dir := resolveAllowedDir(cd); dir != "" && isStreamingPathWithinDir(dir, realSub) {
			return true
		}
	}

	// 3. Fallback when no libraries are registered at all (e.g. unit tests upserting items directly):
	// allow sidecar subtitles strictly inside the item's own resolved media directory.
	if !hasRegisteredLibs && strings.TrimSpace(itemMediaPath) != "" && !isHTTPURL(itemMediaPath) {
		var mediaDir string
		if realMedia, err := filepath.EvalSymlinks(itemMediaPath); err == nil {
			mediaDir = filepath.Clean(filepath.Dir(realMedia))
		} else if d := resolveAllowedDir(filepath.Dir(itemMediaPath)); d != "" {
			mediaDir = d
		}
		if mediaDir != "" && isStreamingPathWithinDir(mediaDir, realSub) {
			return true
		}
	}

	return false
}

func (h *Handler) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	itemID := guid.Normalize(r.PathValue("Id"))
	if !h.canPlayMedia(r) {
		httpx.Error(w, http.StatusForbidden, "media playback is disabled")
		return
	}
	if !h.canAccessItem(r, itemID) {
		httpx.Error(w, http.StatusForbidden, "access denied")
		return
	}
	msID := guid.Normalize(r.PathValue("MediaSourceId"))
	streamIdx, err := strconv.Atoi(r.PathValue("Index"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid subtitle index")
		return
	}

	streamFile := r.PathValue("StreamFile")
	targetFormat := ""
	if dot := strings.LastIndexByte(streamFile, '.'); dot != -1 {
		targetFormat = strings.ToLower(streamFile[dot+1:])
	}

	sources, err := h.repo.GetMediaSourcesByItemID(r.Context(), itemID)
	if err != nil {
		slog.Error("failed to load media sources", "item_id", itemID, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to load media sources")
		return
	}
	var (
		foundStream sqlite.MediaStreamRecord
		found       bool
		sourceID    string
		sourcePath  string
	)
	for _, s := range sources {
		if msID != "" && guid.Normalize(s.ID) != msID {
			continue
		}
		for _, st := range s.Streams {
			if strings.EqualFold(st.StreamType, "Subtitle") && st.StreamIndex == streamIdx {
				foundStream = st
				found = true
				sourceID = s.ID
				sourcePath = s.Path
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}

	origSubPath := foundStream.Path
	subPath := foundStream.Path
	if !foundStream.IsExternal && subPath == "" {
		if h.extractor == nil {
			httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
			return
		}
		if h.transcodeMgr != nil && !h.transcodeMgr.EncodingOptionsSnapshot().EnableSubtitleExtraction {
			httpx.Error(w, http.StatusNotFound, "on-the-fly subtitle extraction is disabled")
			return
		}
		mediaPath := sourcePath
		if mediaPath == "" {
			mediaPath, _ = h.resolveMediaPath(r.Context(), itemID, sourceID)
		}
		if mediaPath == "" {
			httpx.Error(w, http.StatusNotFound, "media file not found for subtitle extraction")
			return
		}
		var extractHeaders map[string]string
		mediaPath, extractHeaders, err = h.resolveExtractionMediaTarget(r.Context(), mediaPath)
		if err != nil {
			slog.Error("failed to resolve strm for subtitle extraction", "item_id", itemID, "error", err)
			httpx.Error(w, http.StatusBadGateway, "failed to resolve strm stream")
			return
		}
		if !isHTTPURL(mediaPath) {
			realPath, evalErr := filepath.EvalSymlinks(mediaPath)
			if evalErr != nil {
				if errors.Is(evalErr, os.ErrPermission) {
					logAndWritePermissionDenied(w, mediaPath, evalErr)
					return
				}
				if os.IsNotExist(evalErr) {
					httpx.Error(w, http.StatusNotFound, "media file missing on disk")
					return
				}
				httpx.Error(w, http.StatusForbidden, "media file path is not accessible")
				return
			}
			realPath = filepath.Clean(realPath)
			if strings.EqualFold(filepath.Ext(realPath), ".strm") {
				httpx.Error(w, http.StatusForbidden, "invalid media file path")
				return
			}
			if !h.isPathWithinRegisteredLibraries(r.Context(), realPath) {
				httpx.Error(w, http.StatusForbidden, "media file path is outside registered libraries")
				return
			}
			preStat, stErr := os.Stat(realPath)
			if stErr != nil {
				if errors.Is(stErr, os.ErrPermission) {
					logAndWritePermissionDenied(w, mediaPath, stErr)
					return
				}
				if os.IsNotExist(stErr) {
					httpx.Error(w, http.StatusNotFound, "media file missing on disk")
					return
				}
				httpx.Error(w, http.StatusInternalServerError, "failed to read media file")
				return
			}
			if preStat.IsDir() {
				httpx.Error(w, http.StatusNotFound, "media file missing on disk")
				return
			}
			if !preStat.Mode().IsRegular() {
				httpx.Error(w, http.StatusForbidden, "media file is not a regular file")
				return
			}
			mediaPath = realPath
		}
		extractExt := targetFormat
		if extractExt == "" {
			extractExt = foundStream.Codec
		}
		allowLoopback := h.isAllowedStrmLoopback(mediaPath)
		asyncParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("async")))
		streamParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("stream")))
		var extractedPath string
		if r.Method == http.MethodGet && (streamParam == "1" || streamParam == "true") && playback.IsBitmapSubtitleExt(extractExt) {
			headersSent := false
			rc := http.NewResponseController(w)
			var streamed, pending bool
			extractedPath, streamed, pending, err = h.extractor.StreamSubtitlePGS(
				r.Context(), mediaPath, extractHeaders, allowLoopback,
				itemID, sourceID, foundStream.StreamIndex,
				playback.MaxBitmapSubtitleFileSize, h.asyncSubtitleWait,
				func(chunk []byte) error {
					if !headersSent {
						w.Header().Set("Content-Type", "application/octet-stream")
						w.Header().Set("Cache-Control", "no-store")
						w.Header().Set("X-Content-Type-Options", "nosniff")
						w.Header().Set("X-Accel-Buffering", "no")
						w.WriteHeader(http.StatusOK)
						headersSent = true
					}
					if _, wErr := w.Write(chunk); wErr != nil {
						return wErr
					}
					_ = rc.Flush()
					return nil
				},
			)
			if pending && !headersSent {
				w.Header().Set("Retry-After", "2")
				w.Header().Set("Cache-Control", "no-store")
				httpx.JSON(w, http.StatusAccepted, map[string]string{"status": "extracting"})
				return
			}
			if streamed || headersSent {
				if err != nil && r.Context().Err() == nil {
					slog.Warn("progressive pgs subtitle stream ended early", "item_id", itemID, "path", mediaPath, "error", err)
					// When running under a real net/http.Server, abort the stream instead of sending a clean
					// chunked 0-byte terminator so clients detect truncation rather than silent EOF.
					if r.Context().Value(http.ServerContextKey) != nil {
						panic(http.ErrAbortHandler)
					}
				}
				return
			}
		} else if asyncParam == "1" || asyncParam == "true" {
			var pending bool
			extractedPath, pending, err = h.extractor.ExtractSubtitleAsync(
				r.Context(), mediaPath, extractHeaders, allowLoopback,
				itemID, sourceID, foundStream.StreamIndex, extractExt, h.asyncSubtitleWait,
			)
			if pending {
				w.Header().Set("Retry-After", "2")
				w.Header().Set("Cache-Control", "no-store")
				httpx.JSON(w, http.StatusAccepted, map[string]string{"status": "extracting"})
				return
			}
		} else {
			extractedPath, err = h.extractor.ExtractSubtitleWithOptions(r.Context(), mediaPath, extractHeaders, allowLoopback, itemID, sourceID, foundStream.StreamIndex, extractExt)
		}
		if err != nil {
			if r.Context().Err() != nil && errors.Is(err, r.Context().Err()) {
				return
			}
			if errors.Is(err, os.ErrPermission) {
				logAndWritePermissionDenied(w, mediaPath, err)
				return
			}
			slog.Error("failed to extract subtitle", "item_id", itemID, "path", mediaPath, "error", err)
			httpx.Error(w, http.StatusInternalServerError, "failed to extract subtitle")
			return
		}
		subPath = extractedPath
		origSubPath = extractedPath
	}
	if subPath == "" {
		httpx.Error(w, http.StatusNotFound, "subtitle stream not found")
		return
	}

	if strings.EqualFold(filepath.Ext(subPath), ".strm") {
		httpx.Error(w, http.StatusForbidden, "invalid subtitle path")
		return
	}
	realSub, evalErr := filepath.EvalSymlinks(subPath)
	if evalErr != nil {
		if errors.Is(evalErr, os.ErrPermission) {
			logAndWritePermissionDenied(w, origSubPath, evalErr)
			return
		}
		if os.IsNotExist(evalErr) {
			httpx.Error(w, http.StatusNotFound, "subtitle file missing")
			return
		}
		httpx.Error(w, http.StatusForbidden, "subtitle path is not accessible")
		return
	}
	realSub = filepath.Clean(realSub)
	if strings.EqualFold(filepath.Ext(realSub), ".strm") {
		httpx.Error(w, http.StatusForbidden, "invalid subtitle path")
		return
	}
	itemMediaPath := sourcePath
	if itemMediaPath == "" {
		itemMediaPath, _ = h.resolveMediaPath(r.Context(), itemID, sourceID)
	}
	if !h.isAllowedSubtitlePath(r.Context(), realSub, itemMediaPath) {
		httpx.Error(w, http.StatusForbidden, "subtitle path outside allowed directories")
		return
	}
	fi, stErr := os.Stat(realSub)
	if stErr != nil {
		if errors.Is(stErr, os.ErrPermission) {
			logAndWritePermissionDenied(w, origSubPath, stErr)
			return
		}
		if os.IsNotExist(stErr) {
			httpx.Error(w, http.StatusNotFound, "subtitle file missing")
			return
		}
		slog.Error("failed to stat subtitle", "path", origSubPath, "error", stErr)
		httpx.Error(w, http.StatusInternalServerError, "failed to serve subtitle")
		return
	}
	if fi.IsDir() || !fi.Mode().IsRegular() {
		httpx.Error(w, http.StatusForbidden, "subtitle file is not a regular file")
		return
	}

	if playback.IsBitmapSubtitleExt(filepath.Ext(realSub)) {
		if fi.Size() > playback.MaxBitmapSubtitleFileSize {
			slog.Error("failed to serve subtitle", "path", origSubPath, "error", fmt.Errorf("subtitle file exceeds maximum size of %d bytes", playback.MaxBitmapSubtitleFileSize))
			httpx.Error(w, http.StatusInternalServerError, "failed to serve subtitle")
			return
		}
		f, openErr := os.Open(realSub)
		if openErr != nil {
			if errors.Is(openErr, os.ErrPermission) {
				logAndWritePermissionDenied(w, origSubPath, openErr)
				return
			}
			if os.IsNotExist(openErr) {
				httpx.Error(w, http.StatusNotFound, "subtitle file missing")
				return
			}
			slog.Error("failed to serve subtitle", "path", origSubPath, "error", openErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to serve subtitle")
			return
		}
		defer f.Close()
		fStat, fStatErr := f.Stat()
		if fStatErr != nil {
			slog.Error("failed to stat subtitle", "path", origSubPath, "error", fStatErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to serve subtitle")
			return
		}
		if !fStat.Mode().IsRegular() {
			httpx.Error(w, http.StatusForbidden, "subtitle file is not a regular file")
			return
		}
		if fStat.Size() > playback.MaxBitmapSubtitleFileSize {
			slog.Error("failed to serve subtitle", "path", origSubPath, "error", fmt.Errorf("subtitle file exceeds maximum size of %d bytes", playback.MaxBitmapSubtitleFileSize))
			httpx.Error(w, http.StatusInternalServerError, "failed to serve subtitle")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		http.ServeContent(w, r, filepath.Base(realSub), fStat.ModTime(), io.NewSectionReader(f, 0, fStat.Size()))
		return
	}

	q := httpx.ParseQuery(r)
	startTicks := q.Int64("StartPositionTicks", 0)
	addVttTimeMap := false
	if b := q.Bool("addVttTimeMap"); b != nil && *b {
		addVttTimeMap = true
	}
	ct, data, err := playback.ServeSubtitleWithVTTTimeMap(realSub, targetFormat, startTicks, addVttTimeMap)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logAndWritePermissionDenied(w, origSubPath, err)
			return
		}
		if os.IsNotExist(err) {
			httpx.Error(w, http.StatusNotFound, "subtitle file missing")
			return
		}
		slog.Error("failed to serve subtitle", "path", origSubPath, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to serve subtitle")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type privateImageResponseWriter struct {
	http.ResponseWriter
}

func (pw *privateImageResponseWriter) WriteHeader(code int) {
	if code == http.StatusOK || code == http.StatusNotModified {
		pw.Header().Set("Cache-Control", "private, max-age=86400")
	}
	pw.ResponseWriter.WriteHeader(code)
}

func (pw *privateImageResponseWriter) Write(b []byte) (int, error) {
	cc := strings.ToLower(strings.TrimSpace(pw.Header().Get("Cache-Control")))
	if cc == "" || strings.HasPrefix(cc, "public") {
		pw.Header().Set("Cache-Control", "private, max-age=86400")
	}
	return pw.ResponseWriter.Write(b)
}

func computeSyntheticLibraryCoverTag(libraryID, childTag string) string {
	normLib := guid.Normalize(libraryID)
	childTag = strings.TrimSpace(childTag)
	if normLib == "" || childTag == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("ambra-libcover:" + normLib + ":" + childTag))
	return hex.EncodeToString(sum[:8])
}

func computeChapterImageTag(itemID string, idx int, startTicks int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("chapter:%s:%d:%d", guid.Normalize(itemID), idx, startTicks)))
	return hex.EncodeToString(sum[:8])
}

func constantTimeTagEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (h *Handler) isGlobalRemoteAccessEnabled() bool {
	if h.engine != nil && h.engine.Config() != nil {
		return h.engine.Config().Snapshot().IsGlobalRemoteAccessEnabled()
	}
	return true
}

func (h *Handler) resolveImageCaller(r *http.Request) (req *http.Request, authed bool, denied bool, deniedMsg string) {
	var localSubnets []string
	if h.engine != nil && h.engine.Config() != nil {
		localSubnets = h.engine.Config().Snapshot().LocalNetworkSubnets
	}
	isLocal := isLocalOrSubnetRequest(r, localSubnets)
	checkUser := func(u *sqlite.UserRecord) (bool, bool, string) {
		if u == nil || u.IsDisabled || u.Policy.IsDisabled {
			return false, true, "user account is disabled"
		}
		if !isLocal {
			if !h.isGlobalRemoteAccessEnabled() {
				return false, true, "remote access is disabled"
			}
			if !(u.IsAdmin || u.Policy.IsAdministrator) && !u.Policy.EnableRemoteAccess {
				return false, true, "remote access is disabled"
			}
		}
		return true, false, ""
	}

	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAPIKey {
			return r, true, false, ""
		}
		u := ac.User
		if h.userRepo != nil && u != nil {
			if fresh, err := h.userRepo.GetUserByID(r.Context(), guid.Normalize(u.ID)); err == nil && fresh != nil {
				u = fresh
			} else if errors.Is(err, sqlite.ErrNotFound) {
				return r, false, true, "access denied"
			}
		}
		okAuth, deny, msg := checkUser(u)
		return r, okAuth, deny, msg
	}
	if h.auth.UserIDFromCtx != nil {
		if cid := strings.TrimSpace(h.auth.UserIDFromCtx(r.Context())); cid != "" {
			normCID := guid.Normalize(cid)
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), normCID); err == nil && u != nil {
					okAuth, deny, msg := checkUser(u)
					return r, okAuth, deny, msg
				}
				return r, false, true, "access denied"
			}
			if !isLocal && !h.isGlobalRemoteAccessEnabled() {
				return r, false, true, "remote access is disabled"
			}
			return r, true, false, ""
		}
	}
	if tok := strings.TrimSpace(middleware.ExtractClientInfo(r).Token); tok != "" && h.userRepo != nil {
		if _, err := h.userRepo.GetAPIKey(r.Context(), tok); err == nil {
			r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{IsAPIKey: true, Token: tok}))
			return r, true, false, ""
		}
		if at, err := h.userRepo.GetAccessToken(r.Context(), tok); err == nil && at != nil {
			if u, uErr := h.userRepo.GetUserByID(r.Context(), at.UserID); uErr == nil && u != nil {
				okAuth, deny, msg := checkUser(u)
				if okAuth {
					r = r.WithContext(middleware.WithAuthContext(r.Context(), &middleware.AuthContext{User: u, Token: tok}))
				}
				return r, okAuth, deny, msg
			}
			return r, false, true, "access denied"
		}
	}
	if !isLocal && !h.isGlobalRemoteAccessEnabled() {
		return r, false, true, "remote access is disabled"
	}
	return r, false, false, ""
}

func (h *Handler) handleImage(w http.ResponseWriter, r *http.Request) {
	itemID := r.PathValue("Id")
	imgType := r.PathValue("Type")
	idx := 0
	if idxStr := r.PathValue("Index"); idxStr != "" {
		if n, err := strconv.Atoi(idxStr); err == nil {
			idx = n
		}
	}
	r, authed, denied, deniedMsg := h.resolveImageCaller(r)
	if denied {
		httpx.Error(w, http.StatusForbidden, deniedMsg)
		return
	}
	q := httpx.ParseQuery(r)
	reqTag := strings.TrimSpace(q.Get("tag"))
	opts := imaging.Options{
		MaxWidth:   clampImageDim(q.Int("maxWidth", 0)),
		MaxHeight:  clampImageDim(q.Int("maxHeight", 0)),
		Width:      clampImageDim(q.Int("width", 0)),
		Height:     clampImageDim(q.Int("height", 0)),
		FillWidth:  clampImageDim(q.Int("fillWidth", 0)),
		FillHeight: clampImageDim(q.Int("fillHeight", 0)),
		Quality:    q.Int("quality", 0),
		Format:     q.Get("format"),
	}

	if authed {
		if h.repo != nil {
			itemRec, itemErr := h.repo.GetItemRecordByID(r.Context(), itemID)
			if itemErr != nil && !errors.Is(itemErr, sqlite.ErrNotFound) {
				slog.Error("failed to verify item access for image", "item_id", itemID, "error", itemErr)
				httpx.Error(w, http.StatusInternalServerError, "failed to serve image")
				return
			}
			if itemRec != nil && !h.canAccessItem(r, itemID) {
				httpx.Error(w, http.StatusForbidden, "access denied")
				return
			}
		}
	} else if h.repo != nil {
		imgRec, imgErr := h.repo.GetImageByItemAndType(r.Context(), itemID, imgType, idx)
		if imgErr != nil && !errors.Is(imgErr, sqlite.ErrNotFound) {
			slog.Error("failed to query image record", "item_id", itemID, "image_type", imgType, "error", imgErr)
			httpx.Error(w, http.StatusInternalServerError, "failed to serve image")
			return
		}
		if errors.Is(imgErr, sqlite.ErrNotFound) || imgRec == nil {
			if !strings.EqualFold(imgType, "Chapter") && h.tryServeLibraryCover(w, r, itemID, opts) {
				return
			}
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		if reqTag == "" {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
		tagMatched := constantTimeTagEqual(reqTag, imgRec.Tag)
		if !tagMatched && strings.EqualFold(imgType, "Chapter") {
			if itemRec, rErr := h.repo.GetItemRecordByID(r.Context(), itemID); rErr == nil && itemRec != nil && idx >= 0 && idx < len(itemRec.Extra.Chapters) {
				expectedChTag := computeChapterImageTag(itemRec.ID, idx, itemRec.Extra.Chapters[idx].StartPositionTicks)
				tagMatched = constantTimeTagEqual(reqTag, expectedChTag)
			}
		}
		if !tagMatched {
			httpx.Error(w, http.StatusNotFound, "image not found")
			return
		}
	}

	pw := &privateImageResponseWriter{ResponseWriter: w}
	err := h.imaging.ServeHTTPWithOptions(pw, r, itemID, imgType, idx, opts)
	if errors.Is(err, sqlite.ErrNotFound) || os.IsNotExist(err) {
		// Chapter thumbnails are extracted exclusively by the scheduled ExtractChapterImages task
		// into the dedicated cache/chapters directory; never invoke FFmpeg during page visits.
		if !strings.EqualFold(imgType, "Chapter") && h.tryServeLibraryCover(w, r, itemID, opts) {
			return
		}
		httpx.Error(w, http.StatusNotFound, "image not found")
		return
	}
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			imgPath := itemID
			if h.repo != nil {
				if rec, rErr := h.repo.GetImageByItemAndType(r.Context(), itemID, imgType, idx); rErr == nil && rec != nil && rec.Path != "" {
					imgPath = rec.Path
				}
			}
			logAndWritePermissionDenied(w, imgPath, err)
			return
		}
		slog.Error("failed to serve image", "item_id", itemID, "image_type", imgType, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "failed to serve image")
		return
	}
}

func (h *Handler) tryServeLibraryCover(w http.ResponseWriter, r *http.Request, libraryID string, opts imaging.Options) bool {
	lib, err := h.repo.GetLibrary(r.Context(), libraryID)
	if err != nil || lib == nil {
		return false
	}
	reqTag := strings.TrimSpace(httpx.ParseQuery(r).Get("tag"))
	authed := h.isAuthenticated(r)

	// [H-03 & H-09] Anonymous requests MUST carry a valid deterministic library-cover tag;
	// never synthesize a library cover for anonymous callers without a matching tag.
	if !authed && reqTag == "" {
		return false
	}

	var (
		maxRating         *int
		blockedTags       []string
		blockUnratedItems []string
		allowedTags       []string
	)
	if authed {
		callerID, isAdmin := h.callerIdentity(r)
		if !isAdmin {
			if h.userRepo != nil {
				if callerID == "" || !h.CanAccessLibrary(r.Context(), callerID, lib.ID) {
					return false
				}
				u, uErr := h.userRepo.GetUserByID(r.Context(), callerID)
				if uErr != nil || u == nil {
					return false
				}
				if !u.IsAdmin && !u.Policy.IsAdministrator {
					maxRating = u.Policy.MaxParentalRating
					blockedTags = u.Policy.BlockedTags
					blockUnratedItems = u.Policy.BlockUnratedItems
					allowedTags = u.Policy.AllowedTags
				}
			} else if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.User != nil {
				if !h.repo.CanUserAccessLibrary(r.Context(), ac.User.Policy, lib.ID) {
					return false
				}
				maxRating = ac.User.Policy.MaxParentalRating
				blockedTags = ac.User.Policy.BlockedTags
				blockUnratedItems = ac.User.Policy.BlockUnratedItems
				allowedTags = ac.User.Policy.AllowedTags
			}
		}
	}
	queryLimit := 12
	if reqTag != "" {
		queryLimit = 100
	}
	children, _, err := h.repo.QueryItems(r.Context(), sqlite.ItemFilter{
		LibraryID:         lib.ID,
		MaxParentalRating: maxRating,
		BlockedTags:       blockedTags,
		BlockUnratedItems: blockUnratedItems,
		AllowedTags:       allowedTags,
		IncludeItemTypes:  []string{"Movie", "Series", "MusicAlbum", "Video"},
		Recursive:         true,
		Limit:             queryLimit,
	})
	if err != nil || len(children) == 0 {
		return false
	}

	// Post-filter children via IsItemBlockedByPolicy for complete Series inheritance & tag checks.
	if authed && (len(blockUnratedItems) > 0 || len(allowedTags) > 0) {
		pol := dto.UserPolicy{
			EnableAllFolders:   true,
			EnableLiveTvAccess: true,
			MaxParentalRating:  maxRating,
			BlockedTags:        blockedTags,
			BlockUnratedItems:  blockUnratedItems,
			AllowedTags:       allowedTags,
		}
		filtered := make([]dto.BaseItemDto, 0, len(children))
		for _, it := range children {
			if rec, rErr := h.repo.GetItemRecordByID(r.Context(), it.Id); rErr == nil && rec != nil {
				if blocked, bErr := h.repo.IsItemBlockedByPolicy(r.Context(), rec, pol); bErr != nil || blocked {
					continue
				}
			}
			filtered = append(filtered, it)
		}
		children = filtered
		if len(children) == 0 {
			return false
		}
	}

	pw := &privateImageResponseWriter{ResponseWriter: w}
	if reqTag != "" {
		for _, it := range children {
			for i, tag := range it.BackdropImageTags {
				syn := computeSyntheticLibraryCoverTag(lib.ID, tag)
				if constantTimeTagEqual(reqTag, syn) || constantTimeTagEqual(reqTag, tag) {
					if err := h.imaging.ServeHTTPWithOptions(pw, r, it.Id, "Backdrop", i, opts); err == nil {
						return true
					}
				}
			}
		}
		for _, it := range children {
			primTag := it.ImageTags["Primary"]
			syn := computeSyntheticLibraryCoverTag(lib.ID, primTag)
			if constantTimeTagEqual(reqTag, syn) || constantTimeTagEqual(reqTag, primTag) {
				if err := h.imaging.ServeHTTPWithOptions(pw, r, it.Id, "Primary", 0, opts); err == nil {
					return true
				}
			}
		}
		if !authed {
			return false
		}
	}

	for _, it := range children {
		if len(it.BackdropImageTags) > 0 {
			if err := h.imaging.ServeHTTPWithOptions(pw, r, it.Id, "Backdrop", 0, opts); err == nil {
				return true
			}
		}
	}
	for _, it := range children {
		if it.ImageTags["Primary"] != "" {
			if err := h.imaging.ServeHTTPWithOptions(pw, r, it.Id, "Primary", 0, opts); err == nil {
				return true
			}
		}
	}
	return false
}

func redactLogURL(raw string) string {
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

func redactLogErr(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue != nil {
		return &url.Error{
			Op:  ue.Op,
			URL: redactLogURL(ue.URL),
			Err: ue.Err,
		}
	}
	return err
}

func (h *Handler) proxyRemoteMedia(w http.ResponseWriter, r *http.Request, targetURL string, asAttachment bool) {
	h.proxyRemoteMediaWithHeaders(w, r, targetURL, nil, asAttachment)
}

func (h *Handler) proxyRemoteMediaWithHeaders(w http.ResponseWriter, r *http.Request, targetURL string, customHeaders map[string]string, asAttachment bool) {
	if err := h.validateRemoteStreamURL(targetURL); err != nil {
		slog.Error("blocked upstream stream url", "url", redactLogURL(targetURL), "error", redactLogErr(err))
		httpx.Error(w, http.StatusBadGateway, "blocked upstream stream url")
		return
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, nil)
	if err != nil {
		slog.Error("invalid upstream stream url", "url", redactLogURL(targetURL), "error", redactLogErr(err))
		httpx.Error(w, http.StatusBadGateway, "invalid upstream stream url")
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
			ua = defaultBrowserUA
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
			if err := h.validateRemoteStreamURL(req.URL.String()); err != nil {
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
		slog.Error("upstream stream request failed", "url", redactLogURL(targetURL), "error", redactLogErr(err))
		httpx.Error(w, http.StatusBadGateway, "upstream stream error")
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
		fallbackCT = videoContentType(u.Path)
	}
	w.Header().Set("Content-Type", sanitizeProxyMediaContentType(resp.Header.Get("Content-Type"), fallbackCT))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	if asAttachment {
		filename := "media"
		if u, parseErr := url.Parse(targetURL); parseErr == nil {
			if base := filepath.Base(u.Path); base != "" && base != "." && base != "/" {
				filename = base
			}
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, sanitizeContentDispositionFilename(filename)))
	}

	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}

func sanitizeProxyMediaContentType(rawCT, fallbackCT string) string {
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
	if isAllowedProxyMediaMIME(mediaType) {
		return mediaType
	}
	return "application/octet-stream"
}

func isAllowedProxyMediaMIME(mediaType string) bool {
	if strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/") {
		return true
	}
	switch mediaType {
	case "application/octet-stream",
		"application/vnd.apple.mpegurl",
		"application/x-mpegurl",
		"application/mp4",
		"application/mp2t",
		"text/vtt":
		return true
	default:
		return false
	}
}

func sanitizeContentDispositionFilename(name string) string {
	name = strings.ReplaceAll(name, "\r", "")
	name = strings.ReplaceAll(name, "\n", "")
	name = strings.ReplaceAll(name, "\\", "\\\\")
	name = strings.ReplaceAll(name, `"`, `\"`)
	if name == "" {
		return "media"
	}
	return name
}

func (h *Handler) resolveExtractionMediaPath(ctx context.Context, mediaPath string) (string, error) {
	u, _, err := h.resolveExtractionMediaTarget(ctx, mediaPath)
	return u, err
}

func (h *Handler) resolveExtractionMediaTarget(ctx context.Context, mediaPath string) (string, map[string]string, error) {
	if !strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		return mediaPath, nil, nil
	}
	if h.engine == nil {
		return "", nil, errors.New("strm resolver unavailable")
	}
	resolved, err := h.engine.ResolveStream(ctx, mediaPath)
	if err != nil {
		return "", nil, err
	}
	if resolved == nil || !isHTTPURL(resolved.URL) {
		return "", nil, errors.New("invalid strm target url")
	}
	targetURL := strings.TrimSpace(resolved.URL)
	if err := h.validateRemoteStreamURL(targetURL); err != nil {
		return "", nil, err
	}
	return targetURL, resolved.Headers, nil
}

func isHTTPURL(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func videoContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".avi":
		return "video/x-msvideo"
	case ".ts", ".m2ts":
		return "video/mp2t"
	default:
		return "application/octet-stream"
	}
}

func passthrough(next http.Handler) http.Handler { return next }

func (h *Handler) maybeLazyProbeStrm(ctx context.Context, itemID, mediaSourceID string) {
	if h == nil || h.repo == nil || h.engine == nil || strings.TrimSpace(itemID) == "" {
		return
	}
	src, mediaPath, err := h.resolveMediaSourceAndPath(ctx, itemID, mediaSourceID)
	if err != nil || src == nil || src.RuntimeTicks > 0 || !strings.EqualFold(filepath.Ext(mediaPath), ".strm") {
		return
	}
	resolved, err := h.engine.ResolveStream(ctx, mediaPath)
	if err != nil || resolved == nil || !isHTTPURL(resolved.URL) {
		return
	}
	targetURL := strings.TrimSpace(resolved.URL)
	if err := h.validateRemoteStreamURL(targetURL); err != nil {
		return
	}
	allowLoopback := h.customProxyClient || h.isAllowedStrmLoopback(targetURL)
	_, _ = h.lazyProbeStrmSourceWithOpts(ctx, itemID, src, targetURL, resolved.Headers, allowLoopback)
}

func (h *Handler) lazyProbeStrmSource(ctx context.Context, itemID string, src *sqlite.MediaSourceRecord, resolvedURL string) (*sqlite.MediaSourceRecord, error) {
	allowLoopback := h != nil && (h.customProxyClient || h.isAllowedStrmLoopback(resolvedURL))
	return h.lazyProbeStrmSourceWithOpts(ctx, itemID, src, resolvedURL, nil, allowLoopback)
}

func (h *Handler) lazyProbeStrmSourceWithOpts(ctx context.Context, itemID string, src *sqlite.MediaSourceRecord, resolvedURL string, headers map[string]string, allowLoopback bool) (*sqlite.MediaSourceRecord, error) {
	if h == nil || h.repo == nil || src == nil || strings.TrimSpace(itemID) == "" || strings.TrimSpace(resolvedURL) == "" {
		return nil, nil
	}
	val, err, _ := h.probeGroup.Do(itemID, func() (any, error) {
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
			if h.engine != nil && h.engine.Config() != nil {
				ffprobePath = strings.TrimSpace(h.engine.Config().Snapshot().FFprobePath)
			}
			if ffprobePath == "" {
				return nil, nil
			}
			if _, lpErr := exec.LookPath(ffprobePath); lpErr != nil {
				return nil, nil
			}
			res, err = probeRemoteStrmWithFFprobe(probeCtx, ffprobePath, resolvedURL, headers, allowLoopback, h.httpClient, h.customProxyClient)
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
		if merged := mergeProbedStreams(itemID, updated.ID, src.Streams, res.Streams); len(merged) > 0 {
			updated.Streams = merged
		}
		if upErr := h.repo.UpsertMediaSourceAndStreams(probeCtx, itemID, updated); upErr != nil {
			slog.Warn("lazy strm probe failed to persist media source", "item_id", itemID, "error", upErr)
			return nil, upErr
		}
		if rec, recErr := h.repo.GetItemRecordByID(probeCtx, itemID); recErr == nil && rec != nil && (rec.RuntimeTicks == nil || *rec.RuntimeTicks <= 0) {
			rt := res.RuntimeTicks
			rec.RuntimeTicks = &rt
			if strings.TrimSpace(rec.Container) == "" && strings.TrimSpace(updated.Container) != "" {
				rec.Container = updated.Container
			}
			_ = h.repo.UpsertItem(probeCtx, rec)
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

const maxLazyProbeOutputBytes = 4 << 20

type limitedLazyProbeBuf struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedLazyProbeBuf) Write(p []byte) (int, error) {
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

func probeRemoteStrmWithFFprobe(ctx context.Context, ffprobePath, resolvedURL string, headers map[string]string, allowLoopback bool, customClient *http.Client, useCustomClient bool) (*scanner.ProbeResult, error) {
	opts := transcode.LoopbackProxyOptions{
		TargetURL:        resolvedURL,
		Headers:          headers,
		AllowPrivateLAN:  true,
		DisallowLoopback: !allowLoopback,
	}
	if useCustomClient && customClient != nil {
		opts.Client = customClient
	}
	proxy, err := transcode.StartLoopbackStreamProxy(opts)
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
	stdout := &limitedLazyProbeBuf{max: maxLazyProbeOutputBytes}
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	if stdout.truncated {
		return nil, fmt.Errorf("ffprobe output exceeds maximum size of %d bytes", maxLazyProbeOutputBytes)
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

func (h *Handler) handleFallbackFont(w http.ResponseWriter, r *http.Request) {
	candidates := h.fallbackFontPaths()
	for _, p := range candidates {
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() || !fi.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		defer f.Close()
		w.Header().Set("Content-Type", fallbackFontContentType(p))
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, filepath.Base(p), fi.ModTime(), f)
		return
	}
	httpx.Error(w, http.StatusNotFound, "fallback font not found")
}

func (h *Handler) fallbackFontPaths() []string {
	var paths []string
	dataDir := strings.TrimSpace(h.dataDir)
	if dataDir == "" && h.engine != nil && h.engine.Config() != nil {
		dataDir = strings.TrimSpace(h.engine.Config().Snapshot().DataDir)
	}
	if dataDir != "" {
		for _, ext := range []string{".woff2", ".ttf", ".otf", ".ttc"} {
			paths = append(paths, filepath.Join(dataDir, "fonts", "fallback"+ext))
		}
	}
	if h.systemFontCandidates != nil {
		paths = append(paths, h.systemFontCandidates...)
	} else {
		paths = append(paths, defaultFallbackFontCandidates...)
	}
	return paths
}

func fallbackFontContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".ttc":
		return "font/ttc"
	default:
		return "application/octet-stream"
	}
}

