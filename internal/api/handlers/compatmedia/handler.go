package compatmedia

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/api/httpx"
	"github.com/ambra-media/ambra/internal/api/middleware"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/imaging"
	"github.com/ambra-media/ambra/internal/core/scanner"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/core/watcher"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

// AuthFuncs decouples route registration from the concrete middleware package.
type AuthFuncs struct {
	RequireAuth   func(http.Handler) http.Handler
	RequireAdmin  func(http.Handler) http.Handler
	UserIDFromCtx func(context.Context) string
}

const (
	maxImageResizeDimension = 4096
	maxChannelLatestIDs     = 50
)

type strmLoopbackAllowlister interface {
	IsAllowedLoopbackHost(rawURL string) bool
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

// Handler implements the remaining Emby 4.10.2.0 media, item, metadata, image,
// encoding, library, taxonomy, audio, and video compatibility endpoints.
type Handler struct {
	repo                      *sqlite.LibraryRepo
	userRepo                  *sqlite.UserRepo
	scanner                   *scanner.Scanner
	watcher                   *watcher.Watcher
	imaging                   *imaging.Service
	registry                  *plugins.Registry
	store                     *sqlite.Store
	cfg                       *config.Config
	extractor                 *transcode.Extractor
	transcodeMgr              *transcode.Manager
	streamResolver            func(ctx context.Context, rawPath string) (string, error)
	streamResolverWithHeaders func(ctx context.Context, rawPath string) (*plugins.StreamResolveResult, error)
	httpClient                *http.Client
	defaultHTTPClient         *http.Client
	clientOnce                sync.Once
	auth                      AuthFuncs

	bgMu      sync.Mutex
	bgCtx     context.Context
	bgCancel  context.CancelFunc
	bgClosed  bool
	bgWG      sync.WaitGroup
	egMu      sync.Mutex
	egCancels map[string]context.CancelFunc
	egSeq     map[string]uint64
	egNextSeq uint64
}

// New creates a new compatmedia Handler.
func New(
	repo *sqlite.LibraryRepo,
	sc *scanner.Scanner,
	img *imaging.Service,
	reg *plugins.Registry,
	store *sqlite.Store,
	cfg *config.Config,
) *Handler {
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Handler{
		repo:              repo,
		scanner:           sc,
		imaging:           img,
		registry:          reg,
		store:             store,
		cfg:               cfg,
		extractor:         transcode.NewExtractor(cfg),
		defaultHTTPClient: netutil.NewSafeHTTPClient(15*time.Second, false),
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
		egCancels:         make(map[string]context.CancelFunc),
		egSeq:             make(map[string]uint64),
	}
}

// Close cancels all background tasks owned by Handler and waits for them to exit.
func (h *Handler) Close() {
	if h == nil {
		return
	}
	h.bgMu.Lock()
	h.bgClosed = true
	cancel := h.bgCancel
	h.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	h.egMu.Lock()
	for seriesID, c := range h.egCancels {
		if c != nil {
			c()
		}
		delete(h.egCancels, seriesID)
		delete(h.egSeq, seriesID)
	}
	h.egMu.Unlock()
	h.bgWG.Wait()
}

// startEpisodeGroupRefresh registers a managed background refresh for seriesID,
// cancelling any previously in-flight refresh for the same series.
func (h *Handler) startEpisodeGroupRefresh(seriesID string, timeout time.Duration) (context.Context, func(), bool) {
	h.bgMu.Lock()
	if h.bgClosed {
		h.bgMu.Unlock()
		return nil, nil, false
	}
	if h.bgCtx == nil || h.bgCancel == nil {
		h.bgCtx, h.bgCancel = context.WithCancel(context.Background())
	}
	parentCtx := h.bgCtx
	h.bgWG.Add(1)
	h.bgMu.Unlock()

	runCtx, runCancel := context.WithTimeout(parentCtx, timeout)

	h.egMu.Lock()
	if h.egCancels == nil {
		h.egCancels = make(map[string]context.CancelFunc)
	}
	if h.egSeq == nil {
		h.egSeq = make(map[string]uint64)
	}
	if prev, ok := h.egCancels[seriesID]; ok && prev != nil {
		prev()
	}
	h.egNextSeq++
	seq := h.egNextSeq
	h.egCancels[seriesID] = runCancel
	h.egSeq[seriesID] = seq
	h.egMu.Unlock()

	done := func() {
		runCancel()
		h.egMu.Lock()
		if h.egSeq[seriesID] == seq {
			delete(h.egCancels, seriesID)
			delete(h.egSeq, seriesID)
		}
		h.egMu.Unlock()
		h.bgWG.Done()
	}
	return runCtx, done, true
}

// SetWatcher attaches a filesystem Watcher so library path edits and deletions dynamically update watches.
func (h *Handler) SetWatcher(w *watcher.Watcher) {
	h.watcher = w
}

// SetUserRepo attaches a UserRepo for per-user library access control.
func (h *Handler) SetUserRepo(userRepo *sqlite.UserRepo) {
	h.userRepo = userRepo
}

// SetExtractor overrides the embedded subtitle & font extractor used by compatmedia endpoints.
func (h *Handler) SetExtractor(ext *transcode.Extractor) {
	h.extractor = ext
}

// SetTranscodeManager attaches a transcode Manager so ActiveEncodings/Delete stops active sessions.
func (h *Handler) SetTranscodeManager(mgr *transcode.Manager) {
	h.transcodeMgr = mgr
}

// SetStreamResolver attaches a resolver (e.g. playback.Engine.ResolveStream) for .strm files.
func (h *Handler) SetStreamResolver(fn func(ctx context.Context, rawPath string) (string, error)) {
	h.streamResolver = fn
}

// SetStreamResolverWithHeaders attaches a full .strm resolver returning both URL and custom HTTP headers.
func (h *Handler) SetStreamResolverWithHeaders(fn func(ctx context.Context, rawPath string) (*plugins.StreamResolveResult, error)) {
	h.streamResolverWithHeaders = fn
}

// SetHTTPClient overrides the HTTP client used for remote image downloading and proxying.
func (h *Handler) SetHTTPClient(c *http.Client) {
	h.httpClient = c
}

func (h *Handler) getHTTPClient() *http.Client {
	if h.httpClient != nil {
		return h.httpClient
	}
	h.clientOnce.Do(func() {
		if h.defaultHTTPClient == nil {
			h.defaultHTTPClient = netutil.NewSafeHTTPClient(15*time.Second, false)
		}
	})
	return h.defaultHTTPClient
}

// BuildRouter builds an isolated chi.Router containing all 21 media-domain route prefixes
// with zero ServeMux wildcard conflicts.
func (h *Handler) BuildRouter(auth AuthFuncs) http.Handler {
	h.auth = auth
	wrapAuth := auth.RequireAuth
	if wrapAuth == nil {
		wrapAuth = passthrough
	}
	wrapAdmin := auth.RequireAdmin
	if wrapAdmin == nil {
		wrapAdmin = wrapAuth
	}

	r := chi.NewRouter()

	authFn := func(fn http.HandlerFunc) http.HandlerFunc {
		wrapped := wrapAuth(fn)
		return wrapped.ServeHTTP
	}
	adminFn := func(fn http.HandlerFunc) http.HandlerFunc {
		wrapped := wrapAdmin(fn)
		return wrapped.ServeHTTP
	}

	// --- /Artists (10 routes) ---
	r.Get("/Artists", authFn(h.handleListArtists(false)))
	r.Get("/Artists/AlbumArtists", authFn(h.handleListArtists(true)))
	r.Get("/Artists/Prefixes", authFn(h.handleArtistPrefixes))
	r.Get("/Artists/InstantMix", authFn(h.handleInstantMixByQuery))
	r.Get("/Artists/{Id}/Similar", authFn(h.handleSimilar))
	r.Get("/Artists/{Name}", authFn(h.handleGetTaxonomyByName("artist", "MusicArtist")))
	r.Get("/Artists/{Name}/Images/{Type}", h.handleEntityImage("artist"))
	r.Head("/Artists/{Name}/Images/{Type}", h.handleEntityImage("artist"))
	r.Get("/Artists/{Name}/Images/{Type}/{Index}", h.handleEntityImage("artist"))
	r.Head("/Artists/{Name}/Images/{Type}/{Index}", h.handleEntityImage("artist"))

	// --- /Audio (4 routes) ---
	// Intentionally shadowed by audio.Handler on mediaMux in full server wiring; retained on the
	// standalone compatmedia router for Emby route-table parity and standalone unit tests.
	r.Get("/Audio/{Id}/hls1/{PlaylistId}/{Segment}", authFn(h.handleAudioHlsSegment))
	r.Head("/Audio/{Id}/hls1/{PlaylistId}/{Segment}", authFn(h.handleAudioHlsSegment))
	r.Get("/Audio/{Id}/hls/{PlaylistId}/{Segment}", authFn(h.handleAudioHlsSegment))
	r.Head("/Audio/{Id}/hls/{PlaylistId}/{Segment}", authFn(h.handleAudioHlsSegment))

	// --- /AudioBooks (1 route) ---
	r.Get("/AudioBooks/NextUp", authFn(h.handleAudioBooksNextUp))

	// --- /Channels (1 route) ---
	r.Get("/Channels/Items/Latest", authFn(h.handleChannelLatestItems))

	// --- /Collections (3 routes) ---
	r.Get("/Collections/{Id}/Missing", authFn(h.handleCollectionMissing))
	r.Get("/Collections/{Id}/ProviderItems", authFn(h.handleCollectionProviderItems))
	r.Post("/Collections/{Id}/Items/Delete", adminFn(h.handleContainerItemsDelete("BoxSet", false)))

	// --- /Encoding (11 routes) ---
	r.Get("/Encoding/ToneMapOptions", adminFn(h.handleGetToneMapOptions))
	r.Get("/Encoding/FullToneMapOptions", adminFn(h.handleGetEncodingConfig("encoding_full_tonemap", defaultFullToneMapOptions)))
	r.Post("/Encoding/FullToneMapOptions", adminFn(h.handleSetEncodingConfig("encoding_full_tonemap")))
	r.Get("/Encoding/PublicToneMapOptions", adminFn(h.handleGetEncodingConfig("encoding_public_tonemap", defaultPublicToneMapOptions)))
	r.Post("/Encoding/PublicToneMapOptions", adminFn(h.handleSetEncodingConfig("encoding_public_tonemap")))
	r.Get("/Encoding/SubtitleOptions", adminFn(h.handleGetEncodingConfig("encoding_subtitle_options", defaultSubtitleOptions)))
	r.Post("/Encoding/SubtitleOptions", adminFn(h.handleSetEncodingConfig("encoding_subtitle_options")))
	r.Get("/Encoding/FfmpegOptions", adminFn(h.handleGetEncodingConfig("encoding_ffmpeg_options", defaultFfmpegOptions)))
	r.Post("/Encoding/FfmpegOptions", adminFn(h.handleSetEncodingConfig("encoding_ffmpeg_options")))
	r.Get("/Encoding/CodecParameters", adminFn(h.handleGetCodecParameters))
	r.Post("/Encoding/CodecParameters", adminFn(h.handleSetCodecParameters))

	// --- /GameGenres (5 routes) ---
	r.Get("/GameGenres/{Name}", authFn(h.handleGetTaxonomyByName("gamegenre", "GameGenre")))
	r.Get("/GameGenres/{Name}/Images/{Type}", h.handleEntityImage("gamegenre"))
	r.Head("/GameGenres/{Name}/Images/{Type}", h.handleEntityImage("gamegenre"))
	r.Get("/GameGenres/{Name}/Images/{Type}/{Index}", h.handleEntityImage("gamegenre"))
	r.Head("/GameGenres/{Name}/Images/{Type}/{Index}", h.handleEntityImage("gamegenre"))

	// --- /Games (1 route) ---
	r.Get("/Games/{Id}/Similar", authFn(h.handleSimilar))

	// --- /Genres (5 routes) ---
	r.Get("/Genres/{Name}", authFn(h.handleGetTaxonomyByName("genre", "Genre")))
	r.Get("/Genres/{Name}/Images/{Type}", h.handleEntityImage("genre"))
	r.Head("/Genres/{Name}/Images/{Type}", h.handleEntityImage("genre"))
	r.Get("/Genres/{Name}/Images/{Type}/{Index}", h.handleEntityImage("genre"))
	r.Head("/Genres/{Name}/Images/{Type}/{Index}", h.handleEntityImage("genre"))

	// --- /Images (1 route) ---
	r.Get("/Images/Remote", adminFn(h.handleRemoteImageProxy))

	// --- /Items (60 missing + 3 extra item relation routes) ---
	r.Get("/Items/{Id}/ExternalIdInfos", authFn(h.handleExternalIDInfos))
	r.Post("/Items/RemoteSearch/Movie", adminFn(h.handleRemoteSearch("Movie")))
	r.Post("/Items/RemoteSearch/Trailer", adminFn(h.handleRemoteSearch("Trailer")))
	r.Post("/Items/RemoteSearch/MusicVideo", adminFn(h.handleRemoteSearch("MusicVideo")))
	r.Post("/Items/RemoteSearch/Series", adminFn(h.handleRemoteSearch("Series")))
	r.Post("/Items/RemoteSearch/Season", adminFn(h.handleRemoteSearch("Season")))
	r.Post("/Items/RemoteSearch/Episode", adminFn(h.handleRemoteSearch("Episode")))
	r.Post("/Items/RemoteSearch/Game", adminFn(h.handleRemoteSearch("Game")))
	r.Post("/Items/RemoteSearch/BoxSet", adminFn(h.handleRemoteSearch("BoxSet")))
	r.Post("/Items/RemoteSearch/MusicArtist", adminFn(h.handleRemoteSearch("MusicArtist")))
	r.Post("/Items/RemoteSearch/MusicAlbum", adminFn(h.handleRemoteSearch("MusicAlbum")))
	r.Post("/Items/RemoteSearch/Person", adminFn(h.handleRemoteSearch("Person")))
	r.Post("/Items/RemoteSearch/Book", adminFn(h.handleRemoteSearch("Book")))
	r.Get("/Items/RemoteSearch/Image", adminFn(h.handleRemoteImageProxy))
	r.Post("/Items/RemoteSearch/Apply/{Id}", adminFn(h.handleRemoteSearchApply))
	r.Post("/Items/Metadata/Reset", adminFn(h.handleMetadataReset))
	r.Post("/Items/{Id}/Refresh", adminFn(h.handleItemRefresh))
	r.Get("/Items/{Id}/EpisodeGroups", adminFn(h.handleGetEpisodeGroups))
	r.Post("/Items/{Id}/EpisodeGroup", adminFn(h.handleSetEpisodeGroup))
	r.Post("/Items/Delete", authFn(h.handleDeleteItemsBatch))
	r.Delete("/Items", authFn(h.handleDeleteItemsBatch))
	r.Post("/Items/Access", adminFn(h.handleItemsAccess))
	r.Post("/Items/Shared/Leave", authFn(h.handleSharedLeave))
	r.Post("/Items/{ItemId}", adminFn(h.handleUpdateItem))
	r.Get("/Items/{ItemId}/MetadataEditor", adminFn(h.handleMetadataEditor))
	r.Post("/Items/{Id}/Tags/Add", adminFn(h.handleItemTags(true)))
	r.Post("/Items/{Id}/Tags/Delete", adminFn(h.handleItemTags(false)))
	r.Post("/Items/{Id}/MakePublic", authFn(h.handleItemVisibility(true)))
	r.Post("/Items/{Id}/MakePrivate", authFn(h.handleItemVisibility(false)))
	r.Post("/Items/{Id}/Subtitles", adminFn(h.handleUploadSubtitle))
	r.Delete("/Items/{Id}/Subtitles/{Index}", adminFn(h.handleDeleteSubtitle))
	r.Post("/Items/{Id}/Subtitles/{Index}/Delete", adminFn(h.handleDeleteSubtitle))
	r.Get("/Items/{Id}/RemoteSearch/Subtitles/{Language}", adminFn(h.handleRemoteSearchSubtitles))
	r.Post("/Items/{Id}/RemoteSearch/Subtitles/{SubtitleId}", adminFn(h.handleDownloadRemoteSubtitle))
	r.Get("/Items/{Id}/{MediaSourceId}/Subtitles/{Index}/{StreamFile}", authFn(h.handleSubtitleStream))
	r.Head("/Items/{Id}/{MediaSourceId}/Subtitles/{Index}/{StreamFile}", authFn(h.handleSubtitleStream))
	r.Get("/Items/{Id}/{MediaSourceId}/Subtitles/{Index}/{StartPositionTicks}/{StreamFile}", authFn(h.handleSubtitleStream))
	r.Head("/Items/{Id}/{MediaSourceId}/Subtitles/{Index}/{StartPositionTicks}/{StreamFile}", authFn(h.handleSubtitleStream))
	r.Get("/Items/{Id}/InstantMix", authFn(h.handleItemInstantMix))
	r.Get("/Items/{Id}/CriticReviews", authFn(h.handleEmptyQueryResult))
	r.Get("/Items/{Id}/ThemeSongs", authFn(h.handleThemeSongs))
	r.Get("/Items/{Id}/ThemeVideos", authFn(h.handleThemeVideos))
	r.Get("/Items/{Id}/ThemeMedia", authFn(h.handleAllThemeMedia))
	r.Get("/Items/{Id}/LocalTrailers", authFn(h.handleLocalTrailers))
	r.Get("/Items/{Id}/SpecialFeatures", authFn(h.handleSpecialFeatures))
	r.Get("/Items/{Id}/Intros", authFn(h.handleEmptyQueryResult))
	r.Post("/Items/{Id}/Delete", authFn(h.handleDeleteItem))
	r.Delete("/Items/{Id}", authFn(h.handleDeleteItem))
	r.Get("/Items/{Id}/Ancestors", authFn(h.handleItemAncestors))
	r.Get("/Items/{Id}/File", authFn(h.handleItemFile))
	r.Get("/Items/{Id}/Similar", authFn(h.handleSimilar))
	r.Get("/Items/{Id}/DeleteInfo", authFn(h.handleItemDeleteInfo))
	r.Get("/Items/{Id}/Images", authFn(h.handleListItemImages))
	r.Get("/Items/{Id}/Images/{Type}/{Index}/{Tag}/{Format}/{MaxWidth}/{MaxHeight}/{PercentPlayed}/{UnPlayedCount}", h.handleServeItemImageFull)
	r.Head("/Items/{Id}/Images/{Type}/{Index}/{Tag}/{Format}/{MaxWidth}/{MaxHeight}/{PercentPlayed}/{UnPlayedCount}", h.handleServeItemImageFull)
	r.Post("/Items/{Id}/Images/{Type}/{Index}/Index", adminFn(h.handleUpdateImageIndex))
	r.Post("/Items/{Id}/Images/{Type}/Url", adminFn(h.handleSetImageURL))
	r.Post("/Items/{Id}/Images/{Type}/{Index}/Url", adminFn(h.handleSetImageURL))
	r.Delete("/Items/{Id}/Images/{Type}", adminFn(h.handleDeleteItemImage))
	r.Delete("/Items/{Id}/Images/{Type}/{Index}", adminFn(h.handleDeleteItemImage))
	r.Post("/Items/{Id}/Images/{Type}/Delete", adminFn(h.handleDeleteItemImage))
	r.Post("/Items/{Id}/Images/{Type}/{Index}/Delete", adminFn(h.handleDeleteItemImage))
	r.Post("/Items/{Id}/Images/{Type}", adminFn(h.handleUploadItemImage))
	r.Post("/Items/{Id}/Images/{Type}/{Index}", adminFn(h.handleUploadItemImage))
	r.Get("/Items/{Id}/RemoteImages", authFn(h.handleRemoteImages))
	r.Get("/Items/{Id}/RemoteImages/Providers", authFn(h.handleRemoteImageProviders))
	r.Post("/Items/{Id}/RemoteImages/Download", adminFn(h.handleDownloadRemoteImage))
	r.Get("/Items/{Id}/thumbnails", authFn(h.handleItemThumbnails))
	r.Get("/Items/{Id}/ThumbnailSet", authFn(h.handleItemThumbnailSet))

	// --- /Libraries (1 route) ---
	r.Get("/Libraries/AvailableOptions", adminFn(h.handleLibraryAvailableOptions))

	// --- /Library (15 routes) ---
	r.Get("/Library/PhysicalPaths", adminFn(h.handlePhysicalPaths))
	r.Get("/Library/SelectableMediaFolders", authFn(h.handleSelectableMediaFolders))
	r.Get("/Library/MediaFolders", authFn(h.handleMediaFolders))
	r.Post("/Library/Series/Added", adminFn(h.handleLibraryMediaHook))
	r.Post("/Library/Series/Updated", adminFn(h.handleLibraryMediaHook))
	r.Post("/Library/Movies/Added", adminFn(h.handleLibraryMediaHook))
	r.Post("/Library/Movies/Updated", adminFn(h.handleLibraryMediaHook))
	r.Get("/Library/VirtualFolders/Query", authFn(h.handleQueryVirtualFolders))
	r.Post("/Library/VirtualFolders/Delete", adminFn(h.handleDeleteVirtualFolder))
	r.Post("/Library/VirtualFolders/Name", adminFn(h.handleRenameVirtualFolder))
	r.Post("/Library/VirtualFolders/Paths", adminFn(h.handleAddVirtualFolderPath))
	r.Post("/Library/VirtualFolders/Paths/Update", adminFn(h.handleUpdateVirtualFolderPath))
	r.Delete("/Library/VirtualFolders/Paths", adminFn(h.handleDeleteVirtualFolderPath))
	r.Post("/Library/VirtualFolders/Paths/Delete", adminFn(h.handleDeleteVirtualFolderPath))
	r.Post("/Library/VirtualFolders/LibraryOptions", adminFn(h.handleUpdateVirtualFolderOptions))

	// --- /MusicGenres (7 routes) ---
	r.Get("/MusicGenres/InstantMix", authFn(h.handleInstantMixByQuery))
	r.Get("/MusicGenres/{Name}", authFn(h.handleGetTaxonomyByName("musicgenre", "MusicGenre")))
	r.Get("/MusicGenres/{Name}/InstantMix", authFn(h.handleInstantMixByQuery))
	r.Get("/MusicGenres/{Name}/Images/{Type}", h.handleEntityImage("musicgenre"))
	r.Head("/MusicGenres/{Name}/Images/{Type}", h.handleEntityImage("musicgenre"))
	r.Get("/MusicGenres/{Name}/Images/{Type}/{Index}", h.handleEntityImage("musicgenre"))
	r.Head("/MusicGenres/{Name}/Images/{Type}/{Index}", h.handleEntityImage("musicgenre"))

	// --- /Persons (6 routes) ---
	r.Get("/Persons/{Id}/Credits", authFn(h.handlePersonCredits))
	r.Get("/Persons/{Name}", authFn(h.handleGetPersonByName))
	r.Get("/Persons/{Name}/Images/{Type}", h.handleEntityImage("person"))
	r.Head("/Persons/{Name}/Images/{Type}", h.handleEntityImage("person"))
	r.Get("/Persons/{Name}/Images/{Type}/{Index}", h.handleEntityImage("person"))
	r.Head("/Persons/{Name}/Images/{Type}/{Index}", h.handleEntityImage("person"))

	// --- /Playlists (2 routes) ---
	r.Get("/Playlists/{Id}/AddToPlaylistInfo", authFn(h.handleAddToPlaylistInfo))
	r.Post("/Playlists/{Id}/Items/Delete", authFn(h.handleContainerItemsDelete("Playlist", true)))

	// --- /Providers (1 route) ---
	r.Get("/Providers/Subtitles/Subtitles/{Id}", adminFn(h.handleProviderSubtitleDownload))

	// --- /Shows (3 routes) ---
	r.Get("/Shows/Missing", authFn(h.handleShowsMissing))
	r.Get("/Shows/Upcoming", authFn(h.handleShowsUpcoming))
	r.Get("/Shows/{Id}/Similar", authFn(h.handleSimilar))

	// --- /Studios (5 routes) ---
	r.Get("/Studios/{Name}", authFn(h.handleGetTaxonomyByName("studio", "Studio")))
	r.Get("/Studios/{Name}/Images/{Type}", h.handleEntityImage("studio"))
	r.Head("/Studios/{Name}/Images/{Type}", h.handleEntityImage("studio"))
	r.Get("/Studios/{Name}/Images/{Type}/{Index}", h.handleEntityImage("studio"))
	r.Head("/Studios/{Name}/Images/{Type}/{Index}", h.handleEntityImage("studio"))

	// --- /Trailers (1 route) ---
	r.Get("/Trailers/{Id}/Similar", authFn(h.handleSimilar))

	// --- /Videos (11 routes) ---
	r.Delete("/Videos/{Id}/AlternateSources", adminFn(h.handleDeleteAlternateSources))
	r.Post("/Videos/{Id}/AlternateSources/Delete", adminFn(h.handleDeleteAlternateSources))
	r.Post("/Videos/MergeVersions", adminFn(h.handleMergeVersions))
	r.Post("/Videos/{Id}/Subtitles", adminFn(h.handleUploadSubtitle))
	r.Delete("/Videos/{Id}/Subtitles/{Index}", adminFn(h.handleDeleteSubtitle))
	r.Post("/Videos/{Id}/Subtitles/{Index}/Delete", adminFn(h.handleDeleteSubtitle))
	r.Get("/Videos/{Id}/{MediaSourceId}/Subtitles/{Index}/{StartPositionTicks}/{StreamFile}", authFn(h.handleSubtitleStream))
	r.Head("/Videos/{Id}/{MediaSourceId}/Subtitles/{Index}/{StartPositionTicks}/{StreamFile}", authFn(h.handleSubtitleStream))
	r.Get("/Videos/{Id}/{MediaSourceId}/Attachments", authFn(h.handleListVideoAttachments))
	r.Get("/Videos/{Id}/{MediaSourceId}/Attachments/{Index}", authFn(h.handleVideoAttachmentStream))
	r.Head("/Videos/{Id}/{MediaSourceId}/Attachments/{Index}", authFn(h.handleVideoAttachmentStream))
	r.Get("/Videos/{Id}/{MediaSourceId}/Attachments/{Index}/Stream", authFn(h.handleVideoAttachmentStream))
	r.Head("/Videos/{Id}/{MediaSourceId}/Attachments/{Index}/Stream", authFn(h.handleVideoAttachmentStream))
	r.Post("/Videos/ActiveEncodings/Delete", authFn(h.handleDeleteActiveEncodings))
	// Intentionally shadowed by hls.Handler on mediaMux in full server wiring; retained on the
	// standalone compatmedia router for Emby route-table parity and standalone unit tests.
	r.Get("/Videos/{Id}/hls/{PlaylistId}/{Segment}", authFn(h.handleVideoHlsSegment))
	r.Head("/Videos/{Id}/hls/{PlaylistId}/{Segment}", authFn(h.handleVideoHlsSegment))

	return r
}

func (h *Handler) serverID() string {
	if h.cfg != nil {
		return h.cfg.Snapshot().ServerID
	}
	return ""
}

func (h *Handler) resolveUserID(r *http.Request, q httpx.Query) string {
	if uid := chi.URLParam(r, "UserId"); uid != "" {
		return guid.Normalize(uid)
	}
	if uid := q.Get("UserId"); uid != "" {
		return guid.Normalize(uid)
	}
	if h.auth.UserIDFromCtx != nil {
		return guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}
	return ""
}

func (h *Handler) canAccessUserData(r *http.Request, targetUserID string) bool {
	targetID := guid.Normalize(targetUserID)
	if targetID == "" {
		return true
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		return ac.IsAdmin() || guid.Normalize(ac.UserID()) == targetID
	}
	if h.auth.UserIDFromCtx != nil {
		callerID := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if callerID != "" {
			if callerID == targetID {
				return true
			}
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), callerID); err == nil && u != nil {
					return u.IsAdmin || u.Policy.IsAdministrator
				}
			}
			return false
		}
	}
	// Unit tests without auth context
	return true
}

func (h *Handler) canDownloadContent(r *http.Request) bool {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() || ac.IsAPIKey {
			return true
		}
		if h.userRepo != nil {
			u, err := h.userRepo.GetUserByID(r.Context(), guid.Normalize(ac.UserID()))
			if err != nil || u == nil {
				return false
			}
			if u.IsAdmin || u.Policy.IsAdministrator {
				return true
			}
			return u.Policy.EnableContentDownloading
		}
		if ac.User != nil {
			return ac.User.Policy.EnableContentDownloading
		}
		return false
	}
	if h.auth.UserIDFromCtx != nil {
		callerID := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if callerID != "" && h.userRepo != nil {
			u, err := h.userRepo.GetUserByID(r.Context(), callerID)
			if err != nil || u == nil {
				return false
			}
			if u.IsAdmin || u.Policy.IsAdministrator {
				return true
			}
			return u.Policy.EnableContentDownloading
		}
	}
	return true
}

// allowedLibrariesForRequest returns nil if the caller has unrestricted access to all libraries,
// or a non-nil slice of normalized library IDs (possibly empty) if restricted.
func (h *Handler) allowedLibrariesForRequest(r *http.Request, fallbackUserID string) []string {
	if h.userRepo == nil {
		if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.User != nil && !ac.IsAdmin() {
			if ac.User.IsDisabled {
				return []string{}
			}
			if h.repo != nil {
				return h.repo.AllowedLibraryIDsForPolicy(r.Context(), ac.User.Policy)
			}
		}
		return nil
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() {
			return nil
		}
		return h.allowedLibrariesForUser(r.Context(), guid.Normalize(ac.UserID()))
	}
	uid := ""
	if h.auth.UserIDFromCtx != nil {
		uid = guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}
	if uid == "" {
		uid = guid.Normalize(fallbackUserID)
	}
	return h.allowedLibrariesForUser(r.Context(), uid)
}

func (h *Handler) allowedLibrariesForUser(ctx context.Context, userID string) []string {
	if h.userRepo == nil || userID == "" {
		return nil
	}
	u, err := h.userRepo.GetUserByID(ctx, userID)
	if err != nil || u == nil || u.IsDisabled {
		return []string{}
	}
	if u.IsAdmin || u.Policy.IsAdministrator {
		return nil
	}
	if h.repo != nil {
		return h.repo.AllowedLibraryIDsForPolicy(ctx, u.Policy)
	}
	if u.Policy.EnableAllFolders {
		return nil
	}
	allowed := make([]string, 0, len(u.Policy.EnabledFolders))
	for _, fid := range u.Policy.EnabledFolders {
		if norm := guid.Normalize(fid); norm != "" {
			allowed = append(allowed, norm)
		}
	}
	return allowed
}

func isLibraryAllowed(libID string, allowed []string) bool {
	if allowed == nil {
		return true
	}
	norm := guid.Normalize(libID)
	for _, id := range allowed {
		if id == norm {
			return true
		}
	}
	return false
}

func (h *Handler) userParentalPolicyForRequest(r *http.Request, fallbackUserID string) (*int, []string) {
	pol := h.userExtendedPolicyForRequest(r, fallbackUserID)
	return pol.MaxParentalRating, pol.BlockedTags
}

func (h *Handler) userExtendedPolicyForRequest(r *http.Request, fallbackUserID string) dto.UserPolicy {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
		if ac.IsAPIKey || ac.IsAdmin() {
			return sqlite.DefaultUserPolicy(true)
		}
	}
	uid := ""
	if h.auth.UserIDFromCtx != nil {
		uid = guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
	}
	if uid == "" {
		if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil {
			uid = guid.Normalize(ac.UserID())
		}
	}
	if uid == "" {
		uid = guid.Normalize(fallbackUserID)
	}
	if h.userRepo != nil && uid != "" {
		u, err := h.userRepo.GetUserByID(r.Context(), uid)
		if err != nil || u == nil || u.IsDisabled {
			zero := 0
			return dto.UserPolicy{MaxParentalRating: &zero}
		}
		if u.IsAdmin || u.Policy.IsAdministrator {
			return sqlite.DefaultUserPolicy(true)
		}
		return u.Policy
	}
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && ac.User != nil {
		if ac.User.IsDisabled {
			zero := 0
			return dto.UserPolicy{MaxParentalRating: &zero}
		}
		return ac.User.Policy
	}
	return sqlite.DefaultUserPolicy(true)
}

func (h *Handler) isPlaylistPublic(ctx context.Context, playlistID string) bool {
	normID := guid.Normalize(playlistID)
	if normID == "" {
		return false
	}
	var vis struct {
		IsPublic bool `json:"IsPublic"`
	}
	if ok, err := h.getConfigJSON(ctx, "item_visibility_"+normID, &vis); err == nil && ok {
		return vis.IsPublic
	}
	if h.userRepo != nil {
		if raw, err := h.userRepo.GetServerConfig(ctx, "item_visibility_"+normID); err == nil && raw != "" {
			if err := json.Unmarshal([]byte(raw), &vis); err == nil {
				return vis.IsPublic
			}
		}
	}
	return false
}

func (h *Handler) canViewPlaylist(r *http.Request, playlistID, parentID string) bool {
	ownerID := guid.Normalize(parentID)
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		if ac.IsAdmin() {
			return true
		}
		if ownerID == "" || h.isPlaylistPublic(r.Context(), playlistID) {
			return true
		}
		callerID := guid.Normalize(ac.UserID())
		return callerID != "" && callerID == ownerID
	}
	if h.auth.UserIDFromCtx != nil {
		callerID := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if callerID != "" {
			if h.userRepo != nil {
				if u, err := h.userRepo.GetUserByID(r.Context(), callerID); err == nil && u != nil && (u.IsAdmin || u.Policy.IsAdministrator) {
					return true
				}
			}
			if ownerID == "" || h.isPlaylistPublic(r.Context(), playlistID) {
				return true
			}
			return callerID == ownerID
		}
	}
	return true
}

func (h *Handler) playlistViewerPolicy(r *http.Request, fallbackUserID string, pol dto.UserPolicy) (viewerUID string, viewerIsAdmin bool, publicOnly bool) {
	viewerUID, viewerIsAdmin = h.callerIdentity(r)
	if viewerUID == "" {
		viewerUID = guid.Normalize(fallbackUserID)
	}
	if pol.IsAdministrator {
		viewerIsAdmin = true
	}
	if !viewerIsAdmin && viewerUID == "" {
		if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
			publicOnly = true
		}
	}
	return viewerUID, viewerIsAdmin, publicOnly
}

func (h *Handler) getConfigJSON(ctx context.Context, key string, dst any) (bool, error) {
	if h.store == nil {
		return false, nil
	}
	var raw string
	err := h.store.Reader.QueryRowContext(ctx, `SELECT value_json FROM server_config WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Handler) setConfigJSON(ctx context.Context, key string, val any) error {
	if h.store == nil {
		return nil
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	_, err = h.store.Writer.ExecContext(ctx,
		`INSERT INTO server_config (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(raw), time.Now().Unix(),
	)
	return err
}

func (h *Handler) isNonAdminCaller(r *http.Request) bool {
	if ac, ok := middleware.AuthFromContext(r.Context()); ok && ac != nil && (ac.User != nil || ac.IsAPIKey) {
		return !ac.IsAdmin()
	}
	if h.userRepo != nil && h.auth.UserIDFromCtx != nil {
		uid := guid.Normalize(h.auth.UserIDFromCtx(r.Context()))
		if uid != "" {
			if u, err := h.userRepo.GetUserByID(r.Context(), uid); err == nil && u != nil {
				return !(u.IsAdmin || u.Policy.IsAdministrator)
			}
			return true
		}
	}
	return false
}

func (h *Handler) sanitizeItemPathsForCaller(r *http.Request, item *dto.BaseItemDto) {
	if h.isNonAdminCaller(r) {
		dto.SanitizeItemPaths(item)
	}
}

func (h *Handler) sanitizeItemsPathsForCaller(r *http.Request, items []dto.BaseItemDto) {
	if h.isNonAdminCaller(r) {
		dto.SanitizeItemPathsSlice(items)
	}
}

func (h *Handler) sanitizePlaylistItemsPathsForCaller(r *http.Request, items []sqlite.PlaylistItemDto) {
	if !h.isNonAdminCaller(r) {
		return
	}
	for i := range items {
		dto.SanitizeItemPaths(&items[i].BaseItemDto)
	}
}

func passthrough(next http.Handler) http.Handler { return next }

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
