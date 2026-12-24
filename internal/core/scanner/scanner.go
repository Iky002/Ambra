package scanner

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/budget"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/ticks"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/plugins/nfo"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const maxLibraryChangedIDs = 500

// ScanStats summarizes the result of a library scan.
type ScanStats struct {
	LibraryID      string
	ItemsAdded     int
	ItemsUpdated   int
	ItemsDeleted   int
	ItemsSkipped   int
	Errors         int
	AddedItemIDs   []string
	UpdatedItemIDs []string
	RemovedItemIDs []string
}

func appendCappedUniqueID(dst []string, id string) []string {
	id = strings.TrimSpace(id)
	if id == "" || len(dst) >= maxLibraryChangedIDs {
		return dst
	}
	for _, existing := range dst {
		if existing == id {
			return dst
		}
	}
	return append(dst, id)
}

// CandidateSearcher is optionally implemented by online MetadataProviders to return
// candidate search results for low-confidence / ambiguous match auditing.
type CandidateSearcher interface {
	SearchCandidates(ctx context.Context, itemType, query string, year int, lang string) ([]plugins.MetadataResult, error)
}

// LowConfidenceCandidate captures a candidate match for scrape audit review.
type LowConfidenceCandidate struct {
	ProviderID    string
	ProviderName  string
	Title         string
	OriginalTitle string
	Year          *int
	Overview      string
	Rating        *float64
	PosterURL     string
	Confidence    float64
	Genres        []string
	Tags          []string
}

// LowConfidenceMatch describes a low-confidence or ambiguous metadata scrape match.
type LowConfidenceMatch struct {
	ItemID     string
	ItemName   string
	ItemType   string
	Path       string
	Confidence float64
	Candidates []LowConfidenceCandidate
}

// Scanner performs incremental media library scanning, metadata merging, and FTS5 indexing.
type Scanner struct {
	repo     *sqlite.LibraryRepo
	registry *plugins.Registry
	bus      *eventbus.Bus
	cfg      *config.Config
	prober   *Prober

	mu                   sync.Mutex
	budget               *budget.Pool
	httpClient           *http.Client
	symlinkPolicy        SymlinkPolicy
	onScanComplete       func(ctx context.Context, libraryID string, stats ScanStats)
	onLowConfidenceMatch func(ctx context.Context, match LowConfidenceMatch)
	scanning             map[string]bool
	cancels              map[string]context.CancelFunc
	progress             map[string]*LibraryScanProgress
	libPathMu            map[string]*sync.Mutex
	pathScanSem          chan struct{}
	baseCtx              context.Context
	baseCancel           context.CancelFunc
	asyncInFlight        atomic.Int64

	pauseMu  sync.Mutex
	paused   bool
	resumeCh chan struct{}

	mergeMu       sync.Mutex
	picLockShards [64]sync.Mutex
}

// SetOnLowConfidenceMatch registers an optional callback invoked when online metadata matching
// produces a low-confidence or ambiguous result (e.g. to enqueue items into scrape_audit_queue).
func (s *Scanner) SetOnLowConfidenceMatch(fn func(ctx context.Context, match LowConfidenceMatch)) {
	s.mu.Lock()
	s.onLowConfidenceMatch = fn
	s.mu.Unlock()
}

func (s *Scanner) lockLibraryPathOp(libraryID string) func() {
	libraryID = guid.Normalize(libraryID)
	s.mu.Lock()
	if s.libPathMu == nil {
		s.libPathMu = make(map[string]*sync.Mutex)
	}
	mu := s.libPathMu[libraryID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.libPathMu[libraryID] = mu
	}
	s.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (s *Scanner) lockPicDest(destPath string) func() {
	clean := filepath.Clean(strings.TrimSpace(destPath))
	var h uint32 = 2166136261
	for i := 0; i < len(clean); i++ {
		h ^= uint32(clean[i])
		h *= 16777619
	}
	shard := &s.picLockShards[int(h)%len(s.picLockShards)]
	shard.Lock()
	return shard.Unlock
}

func (s *Scanner) upsertLocalImagesPreservingExisting(ctx context.Context, itemID string, imgs []sqlite.ImageRecord) error {
	_, err := s.upsertLocalImagesWithOption(ctx, itemID, imgs, false)
	return err
}

func preserveExistingItemOnRescan(existing, rec *sqlite.ItemRecord) {
	if existing == nil || rec == nil {
		return
	}
	rec.Extra.LockData = existing.Extra.LockData
	rec.Extra.PreventAutoMerge = existing.Extra.PreventAutoMerge || rec.Extra.PreventAutoMerge
	if len(existing.Extra.LockedFields) > 0 {
		rec.Extra.LockedFields = append([]string(nil), existing.Extra.LockedFields...)
	}
	if existing.DateCreated > 0 {
		rec.DateCreated = existing.DateCreated
	}
	if len(rec.Extra.Chapters) == 0 && len(existing.Extra.Chapters) > 0 {
		rec.Extra.Chapters = append([]sqlite.ChapterRecord(nil), existing.Extra.Chapters...)
	}

	if existing.Extra.LockData {
		rec.Name = existing.Name
		rec.OriginalTitle = existing.OriginalTitle
		rec.SortName = existing.SortName
		rec.ProductionYear = existing.ProductionYear
		rec.PremiereDate = existing.PremiereDate
		rec.CommunityRating = existing.CommunityRating
		rec.CriticRating = existing.CriticRating
		rec.OfficialRating = existing.OfficialRating
		rec.Extra.Overview = existing.Extra.Overview
		rec.Extra.Taglines = append([]string(nil), existing.Extra.Taglines...)
		rec.Extra.ProviderIDs = cloneStringMap(existing.Extra.ProviderIDs)
		if existing.Extra.SeriesName != "" {
			rec.Extra.SeriesName = existing.Extra.SeriesName
		}
		if existing.Extra.SeasonName != "" {
			rec.Extra.SeasonName = existing.Extra.SeasonName
		}
		rec.Extra.Album = existing.Extra.Album
		if existing.Extra.AlbumID != "" {
			rec.Extra.AlbumID = existing.Extra.AlbumID
		}
		rec.Extra.AlbumArtist = existing.Extra.AlbumArtist
		rec.Extra.Artists = append([]string(nil), existing.Extra.Artists...)
		if existing.Extra.ExtraType != "" {
			rec.Extra.ExtraType = existing.Extra.ExtraType
		}
		return
	}

	if isFieldLocked(existing, "Name") {
		rec.Name = existing.Name
	}
	if isFieldLocked(existing, "SortName") || (isFieldLocked(existing, "Name") && existing.SortName != "") {
		rec.SortName = existing.SortName
	}
	if isFieldLocked(existing, "OriginalTitle") || (rec.OriginalTitle == "" && existing.OriginalTitle != "") {
		rec.OriginalTitle = existing.OriginalTitle
	}
	if isFieldLocked(existing, "Overview") || (rec.Extra.Overview == "" && existing.Extra.Overview != "") {
		rec.Extra.Overview = existing.Extra.Overview
	}
	if isFieldLocked(existing, "Taglines") || (len(rec.Extra.Taglines) == 0 && len(existing.Extra.Taglines) > 0) {
		rec.Extra.Taglines = append([]string(nil), existing.Extra.Taglines...)
	}
	if isFieldLocked(existing, "ProductionYear") || (rec.ProductionYear == nil && existing.ProductionYear != nil) {
		rec.ProductionYear = existing.ProductionYear
	}
	if isFieldLocked(existing, "PremiereDate") || (rec.PremiereDate == nil && existing.PremiereDate != nil) {
		rec.PremiereDate = existing.PremiereDate
	}
	if isFieldLocked(existing, "CommunityRating") || (rec.CommunityRating == nil && existing.CommunityRating != nil) {
		rec.CommunityRating = existing.CommunityRating
	}
	if rec.CriticRating == nil && existing.CriticRating != nil {
		rec.CriticRating = existing.CriticRating
	}
	if isFieldLocked(existing, "OfficialRating") || (rec.OfficialRating == "" && existing.OfficialRating != "") {
		rec.OfficialRating = existing.OfficialRating
	}
	if isFieldLocked(existing, "Album") || (rec.Extra.Album == "" && existing.Extra.Album != "") {
		rec.Extra.Album = existing.Extra.Album
	}
	if isFieldLocked(existing, "AlbumArtist") || (rec.Extra.AlbumArtist == "" && existing.Extra.AlbumArtist != "") {
		rec.Extra.AlbumArtist = existing.Extra.AlbumArtist
	}
	if isFieldLocked(existing, "Artists") || (len(rec.Extra.Artists) == 0 && len(existing.Extra.Artists) > 0) {
		rec.Extra.Artists = append([]string(nil), existing.Extra.Artists...)
	}
	if isFieldLocked(existing, "ProviderIds") {
		rec.Extra.ProviderIDs = cloneStringMap(existing.Extra.ProviderIDs)
	} else if len(existing.Extra.ProviderIDs) > 0 {
		if rec.Extra.ProviderIDs == nil {
			rec.Extra.ProviderIDs = make(map[string]string, len(existing.Extra.ProviderIDs))
		}
		for k, v := range existing.Extra.ProviderIDs {
			if getProviderID(rec.Extra.ProviderIDs, k) == "" && strings.TrimSpace(v) != "" {
				rec.Extra.ProviderIDs[k] = strings.TrimSpace(v)
			}
		}
	}
}

func New(repo *sqlite.LibraryRepo, registry *plugins.Registry, bus *eventbus.Bus, cfg *config.Config) *Scanner {
	ffprobePath := "ffprobe"
	if snap := cfg.Snapshot(); snap.FFprobePath != "" {
		ffprobePath = snap.FFprobePath
	}
	return &Scanner{
		repo:          repo,
		registry:      registry,
		bus:           bus,
		cfg:           cfg,
		prober:        NewProber(ffprobePath),
		symlinkPolicy: SymlinkFollowDirect,
		scanning:      make(map[string]bool),
		cancels:       make(map[string]context.CancelFunc),
		progress:      make(map[string]*LibraryScanProgress),
	}
}

// SetProber replaces the media prober (pass nil or NewDisabledProber() to disable probing).
func (s *Scanner) SetProber(p *Prober) {
	s.mu.Lock()
	s.prober = p
	s.mu.Unlock()
}

func (s *Scanner) getProber() *Prober {
	s.mu.Lock()
	p := s.prober
	s.mu.Unlock()
	return p
}

// ScanAll scans all configured libraries sequentially.
func (s *Scanner) ScanAll(ctx context.Context) ([]ScanStats, error) {
	libs, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	var all []ScanStats
	for _, lib := range libs {
		st, err := s.ScanLibrary(ctx, lib.ID)
		if err != nil {
			return all, err
		}
		all = append(all, st)
	}
	return all, nil
}

func (s *Scanner) asyncBaseContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baseCtx == nil {
		s.baseCtx, s.baseCancel = context.WithCancel(context.Background())
	}
	return s.baseCtx
}

func (s *Scanner) pathScanSemaphore() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pathScanSem == nil {
		s.pathScanSem = make(chan struct{}, 8)
	}
	return s.pathScanSem
}

// ScanLibraryAsync starts an asynchronous scan for a single library (or all if libraryID == "").
func (s *Scanner) ScanLibraryAsync(libraryID string) {
	baseCtx := s.asyncBaseContext()
	s.asyncInFlight.Add(1)
	go func() {
		defer s.asyncInFlight.Add(-1)
		if libraryID == "" {
			_, _ = s.ScanAll(baseCtx)
			return
		}
		_, _ = s.ScanLibrary(baseCtx, libraryID)
	}()
}

// ScanPathAsync starts an asynchronous targeted scan for a specific path within libraryID.
func (s *Scanner) ScanPathAsync(libraryID, targetPath string) {
	baseCtx := s.asyncBaseContext()
	sem := s.pathScanSemaphore()
	s.asyncInFlight.Add(1)
	go func() {
		defer s.asyncInFlight.Add(-1)
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-baseCtx.Done():
			return
		}
		_, _ = s.ScanPath(baseCtx, libraryID, targetPath)
	}()
}

// WaitIdle blocks until no library or path scan is in progress or ctx is done.
func (s *Scanner) WaitIdle(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		busy := len(s.scanning) > 0 || s.asyncInFlight.Load() > 0
		s.mu.Unlock()
		if !busy {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ScanLibrary incrementally scans all root paths of a library using the two-phase
// pipeline (Phase A discovery followed by budget-constrained concurrent Phase B enrichment).
func (s *Scanner) ScanLibrary(ctx context.Context, libraryID string) (ScanStats, error) {
	return s.scanLibrary(ctx, libraryID, false)
}

func (s *Scanner) indexMovie(ctx context.Context, lib *sqlite.LibraryRecord, mediaPath string, batch *phaseABatch) (bool, bool, *enrichTask, error) {
	info, err := os.Stat(mediaPath)
	if err != nil {
		return false, false, nil, err
	}
	mtime := info.ModTime().Unix()
	size := info.Size()

	isStrm := IsStrmFile(mediaPath)
	container := strings.TrimPrefix(strings.ToLower(filepath.Ext(mediaPath)), ".")
	if isStrm {
		container = "strm"
	}

	prober := s.getProber()
	needProbe := !isStrm && prober.IsEnabled()
	needOnline := s.hasLibraryOnlineMetadataProviders(lib, "Movie")

	libRoot := findContainingRoot(lib.Paths, mediaPath)
	if libRoot == "" {
		libRoot = filepath.Dir(mediaPath)
	}

	existing, err := s.repo.FindItemByMediaSourcePath(ctx, lib.ID, mediaPath)
	if err == nil && existing != nil {
		if s.isMediaSourceUnchanged(ctx, existing, mediaPath, size, mtime) {
			s.scanAndIndexExtras(ctx, lib, existing, filepath.Dir(mediaPath), strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath)))
			if needOnline && s.isMissingPrimaryImage(ctx, existing.ID) {
				var year int
				if existing.ProductionYear != nil {
					year = *existing.ProductionYear
				}
				queryTitle := existing.Name
				queryOrig := existing.OriginalTitle
				queryIDs := cloneStringMap(existing.Extra.ProviderIDs)
				// If previously unscraped (no TMDB ID) and unlocked, re-parse from path
				// so improved filename/folder recognition heals previously mis-parsed titles.
				if !existing.Extra.LockData && getProviderID(queryIDs, "tmdb") == "" {
					reparsed := ParseMoviePath(libRoot, mediaPath)
					if reparsed.Title != "" {
						queryTitle = reparsed.Title
					}
					if reparsed.OriginalTitle != "" {
						queryOrig = reparsed.OriginalTitle
					}
					if reparsed.Year > 0 {
						year = reparsed.Year
					}
					for k, v := range reparsed.ProviderIDs {
						if queryIDs == nil {
							queryIDs = make(map[string]string)
						}
						if getProviderID(queryIDs, k) == "" {
							queryIDs[k] = v
						}
					}
				}
				backfillQuery := plugins.MediaQuery{
					ItemType:      "Movie",
					Title:         queryTitle,
					OriginalTitle: queryOrig,
					Year:          year,
					Path:          mediaPath,
					ProviderIDs:   queryIDs,
					Language:      s.language(),
				}
				return false, false, &enrichTask{
					ItemID:         existing.ID,
					LibraryID:      lib.ID,
					LibRoot:        libRoot,
					ItemType:       "Movie",
					MediaPath:      mediaPath,
					Size:           size,
					Mtime:          mtime,
					IsStrm:         isStrm,
					Container:      container,
					Query:          backfillQuery,
					NeedProbe:      false,
					NeedOnlineMeta: true,
					HasLocalTitle:  false,
					DisplayName:    queryTitle,
				}, nil
			}
			return false, false, nil, nil
		}
		if existing.Path != mediaPath {
			ms := s.buildMediaSourceInRoot(libRoot, existing, mediaPath, size, mtime, isStrm, container, nil)
			if err := s.repo.UpsertMediaSourceAndStreams(ctx, existing.ID, ms); err != nil {
				return false, false, nil, err
			}
			var task *enrichTask
			if needProbe {
				task = &enrichTask{
					ItemID:           existing.ID,
					LibraryID:        lib.ID,
					LibRoot:          libRoot,
					ItemType:         "Movie",
					MediaPath:        mediaPath,
					Size:             size,
					Mtime:            mtime,
					IsStrm:           isStrm,
					Container:        container,
					NeedProbe:        true,
					IsAltMediaSource: true,
				}
			}
			return true, false, task, nil
		}
	}

	parsed := ParseMoviePath(libRoot, mediaPath)
	title := parsed.Title
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	}

	query := plugins.MediaQuery{
		ItemType:      "Movie",
		Title:         title,
		OriginalTitle: parsed.OriginalTitle,
		Year:          parsed.Year,
		Path:          mediaPath,
		ProviderIDs:   cloneStringMap(parsed.ProviderIDs),
		Language:      s.language(),
	}
	meta := s.fetchLibraryMetadataFiltered(ctx, lib, query, true)

	// Auto-merge into existing movie if this is a new file matching an existing item by TMDB/IMDB ID or same-dir title,
	// unless any candidate has PreventAutoMerge set.
	if existing == nil && (meta == nil || !meta.LockData) {
		if batch != nil {
			var checkProviderIDs map[string]string
			if meta != nil && len(meta.ProviderIDs) > 0 {
				checkProviderIDs = meta.ProviderIDs
			} else if len(parsed.ProviderIDs) > 0 {
				checkProviderIDs = parsed.ProviderIDs
			}
			if flushErr := batch.flushIfMovieCollides(ctx, filepath.Dir(mediaPath), title, checkProviderIDs); flushErr != nil && ctx.Err() != nil {
				return false, false, nil, flushErr
			}
		}
		mergeTarget := s.findAutoMergeMovieTarget(ctx, lib.ID, filepath.Dir(mediaPath), title, meta)
		if mergeTarget != nil {
			ms := s.buildMediaSourceInRoot(libRoot, mergeTarget, mediaPath, size, mtime, isStrm, container, nil)
			if err := s.repo.UpsertMediaSourceAndStreams(ctx, mergeTarget.ID, ms); err != nil {
				return false, false, nil, err
			}
			var task *enrichTask
			if needProbe {
				task = &enrichTask{
					ItemID:           mergeTarget.ID,
					LibraryID:        lib.ID,
					LibRoot:          libRoot,
					ItemType:         "Movie",
					MediaPath:        mediaPath,
					Size:             size,
					Mtime:            mtime,
					IsStrm:           isStrm,
					Container:        container,
					NeedProbe:        true,
					IsAltMediaSource: true,
				}
			}
			return true, false, task, nil
		}
	}

	itemID := guid.New()
	if existing != nil {
		itemID = existing.ID
	}

	rec := &sqlite.ItemRecord{
		ID:            itemID,
		LibraryID:     lib.ID,
		ParentID:      lib.ID,
		Type:          "Movie",
		MediaType:     "Video",
		IsFolder:      false,
		IsStrm:        isStrm,
		Name:          title,
		OriginalTitle: parsed.OriginalTitle,
		SortName:      strings.ToLower(title),
		Container:     container,
		Path:          mediaPath,
		FileSize:      &size,
		FileMtime:     &mtime,
		Etag:          computeEtag(mediaPath, size, mtime),
	}
	if len(parsed.ProviderIDs) > 0 {
		rec.Extra.ProviderIDs = cloneStringMap(parsed.ProviderIDs)
	}
	if parsed.Year > 0 {
		y := parsed.Year
		rec.ProductionYear = &y
	}
	applyMetadataToItem(rec, meta)
	if existing != nil {
		preserveExistingItemOnRescan(existing, rec)
	}

	hasLocalTitle := meta != nil && strings.TrimSpace(meta.Name) != ""
	var task *enrichTask
	if needProbe || (needOnline && !rec.Extra.LockData) {
		if len(rec.Extra.ProviderIDs) > 0 {
			query.ProviderIDs = cloneStringMap(rec.Extra.ProviderIDs)
		}
		task = &enrichTask{
			ItemID:         rec.ID,
			LibraryID:      lib.ID,
			LibRoot:        libRoot,
			ItemType:       "Movie",
			MediaPath:      mediaPath,
			Size:           size,
			Mtime:          mtime,
			IsStrm:         isStrm,
			Container:      container,
			Query:          query,
			NeedProbe:      needProbe,
			NeedOnlineMeta: needOnline && !rec.Extra.LockData,
			HasLocalTitle:  hasLocalTitle,
			DisplayName:    rec.Name,
		}
	}

	ms := s.buildMediaSourceInRoot(libRoot, rec, mediaPath, size, mtime, isStrm, container, nil)
	imgs := discoverLocalImagesWithPolicy(libRoot, rec.ID, mediaPath, filepath.Dir(mediaPath), false, s.currentSymlinkPolicy())
	mediaDir := filepath.Dir(mediaPath)
	mediaBaseName := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	relMeta := meta
	if existing != nil && existing.Extra.LockData {
		relMeta = nil
	} else if meta != nil {
		relMeta = filterLockedRelations(rec, meta)
	}

	if batch != nil {
		titleRaw, titleTokens, peopleTokens := buildFTSFields(rec, extractMetaPeopleNames(relMeta))
		var pendingTasks []enrichTask
		if task != nil {
			pendingTasks = []enrichTask{*task}
		}
		pending := pendingPhaseAItem{
			input: sqlite.BatchItemInput{
				Item:           rec,
				AncestorIDs:    []string{lib.ID},
				FTSTitleRaw:    titleRaw,
				FTSTitleTokens: titleTokens,
				FTSPinyinFull:  "",
				FTSPinyinInit:  "",
				FTSPeopleNames: peopleTokens,
			},
			postHook: func(hookCtx context.Context) error {
				if err := s.repo.UpsertMediaSourceAndStreams(hookCtx, rec.ID, ms); err != nil {
					return err
				}
				if err := s.upsertLocalImagesPreservingExisting(hookCtx, rec.ID, imgs); err != nil {
					return err
				}
				if relMeta != nil {
					s.downloadAndSaveRemoteImages(hookCtx, rec, relMeta)
				}
				s.persistMetaRelations(hookCtx, rec, relMeta)
				if relMeta != nil && relMeta.Collection != nil {
					s.ensureAutoBoxSet(hookCtx, rec, relMeta.Collection)
				}
				s.scanAndIndexExtras(hookCtx, lib, rec, mediaDir, mediaBaseName)
				return nil
			},
			displayFileName: filepath.Base(mediaPath),
			tasks:           pendingTasks,
		}
		flushErr := batch.addMovie(ctx, pending, mediaDir, title)
		return true, true, nil, flushErr
	}

	if err := s.repo.UpsertItem(ctx, rec); err != nil {
		return false, false, nil, err
	}
	if err := s.repo.ReplaceItemAncestors(ctx, rec.ID, []sqlite.AncestorLink{
		{AncestorID: lib.ID, Depth: 1},
	}); err != nil {
		return false, false, nil, err
	}

	// MediaSource + external subtitles (ffprobe runs in Phase B)
	if err := s.repo.UpsertMediaSourceAndStreams(ctx, rec.ID, ms); err != nil {
		return false, false, nil, err
	}

	// Local images (non-destructively preserves Chapter thumbnails and remote artwork on rescan)
	if err := s.upsertLocalImagesPreservingExisting(ctx, rec.ID, imgs); err != nil {
		return false, false, nil, err
	}
	if relMeta != nil {
		s.downloadAndSaveRemoteImages(ctx, rec, relMeta)
	}

	// Taxonomies, People & FTS5
	s.persistMetaRelationsAndFTS(ctx, rec, relMeta)
	if relMeta != nil && relMeta.Collection != nil {
		s.ensureAutoBoxSet(ctx, rec, relMeta.Collection)
	}

	// Local Trailers, Special Features & Theme Songs
	s.scanAndIndexExtras(ctx, lib, rec, mediaDir, mediaBaseName)

	return true, false, task, nil
}

func (s *Scanner) indexEpisode(
	ctx context.Context,
	lib *sqlite.LibraryRecord,
	epInfo ParsedEpisode,
	mediaPath string,
	seriesCache map[string]*sqlite.ItemRecord,
	seasonCache map[string]*sqlite.ItemRecord,
	seenSeriesEnrich map[string]struct{},
	seenSeriesExtras map[string]struct{},
	batch *phaseABatch,
) (bool, bool, []enrichTask, error) {
	info, err := os.Stat(mediaPath)
	if err != nil {
		return false, false, nil, err
	}
	mtime := info.ModTime().Unix()
	size := info.Size()

	isStrm := IsStrmFile(mediaPath)
	container := strings.TrimPrefix(strings.ToLower(filepath.Ext(mediaPath)), ".")
	if isStrm {
		container = "strm"
	}

	prober := s.getProber()
	needProbe := !isStrm && prober.IsEnabled()
	needOnline := s.hasLibraryOnlineMetadataProviders(lib, "Episode")
	libRoot := findContainingRoot(lib.Paths, mediaPath)
	if libRoot == "" {
		libRoot = filepath.Dir(mediaPath)
	}

	existing, err := s.repo.FindItemByMediaSourcePath(ctx, lib.ID, mediaPath)
	if err == nil && existing != nil {
		if s.isMediaSourceUnchanged(ctx, existing, mediaPath, size, mtime) {
			if existing.SeriesID != "" {
				if _, checked := seenSeriesExtras[existing.SeriesID]; !checked {
					seenSeriesExtras[existing.SeriesID] = struct{}{}
					if seriesRec, sErr := s.repo.GetItemRecordByID(ctx, existing.SeriesID); sErr == nil && seriesRec != nil {
						seriesDir := strings.TrimSpace(seriesRec.Path)
						if seriesDir == "" {
							seriesDir = epInfo.SeriesDir
						}
						if seriesDir != "" {
							s.scanAndIndexExtras(ctx, lib, seriesRec, seriesDir, "")
						}
					}
				}
			}
			if needOnline {
				var backfillTasks []enrichTask
				if existing.SeriesID != "" {
					if _, dup := seenSeriesEnrich[existing.SeriesID]; !dup && s.isMissingPrimaryImage(ctx, existing.SeriesID) {
						if seriesRec, sErr := s.repo.GetItemRecordByID(ctx, existing.SeriesID); sErr == nil && seriesRec != nil {
							seenSeriesEnrich[existing.SeriesID] = struct{}{}
							var sYear int
							if seriesRec.ProductionYear != nil {
								sYear = *seriesRec.ProductionYear
							}
							backfillTasks = append(backfillTasks, enrichTask{
								ItemID:    seriesRec.ID,
								LibraryID: lib.ID,
								ItemType:  "Series",
								MediaPath: seriesRec.Path,
								Query: plugins.MediaQuery{
									ItemType:      "Series",
									Title:         seriesRec.Name,
									OriginalTitle: seriesRec.OriginalTitle,
									Year:          sYear,
									Path:          seriesRec.Path,
									ProviderIDs:   cloneStringMap(seriesRec.Extra.ProviderIDs),
									Language:      s.language(),
								},
								NeedOnlineMeta: true,
								HasLocalTitle:  false,
								DisplayName:    seriesRec.Name,
							})
						}
					}
				}
				if existing.SeasonID != "" {
					if _, dup := seenSeriesEnrich[existing.SeasonID]; !dup && s.isMissingPrimaryImage(ctx, existing.SeasonID) {
						if seasonRec, sErr := s.repo.GetItemRecordByID(ctx, existing.SeasonID); sErr == nil && seasonRec != nil {
							seenSeriesEnrich[existing.SeasonID] = struct{}{}
							var sNum int
							if seasonRec.IndexNumber != nil {
								sNum = *seasonRec.IndexNumber
							} else if existing.ParentIndexNumber != nil {
								sNum = *existing.ParentIndexNumber
							}
							backfillTasks = append(backfillTasks, enrichTask{
								ItemID:         seasonRec.ID,
								LibraryID:      lib.ID,
								ItemType:       "Season",
								ParentSeriesID: existing.SeriesID,
								MediaPath:      seasonRec.Path,
								Query: plugins.MediaQuery{
									ItemType:     "Season",
									Title:        seasonRec.Name,
									SeasonNumber: sNum,
									Path:         seasonRec.Path,
									Language:     s.language(),
								},
								NeedOnlineMeta: true,
								HasLocalTitle:  false,
								DisplayName:    seasonRec.Name,
							})
						}
					}
				}
				if s.isMissingPrimaryImage(ctx, existing.ID) {
					var epNum, seasonNum int
					if existing.IndexNumber != nil {
						epNum = *existing.IndexNumber
					}
					if existing.ParentIndexNumber != nil {
						seasonNum = *existing.ParentIndexNumber
					}
					backfillTasks = append(backfillTasks, enrichTask{
						ItemID:         existing.ID,
						LibraryID:      lib.ID,
						ItemType:       "Episode",
						ParentSeriesID: existing.SeriesID,
						MediaPath:      mediaPath,
						Size:           size,
						Mtime:          mtime,
						IsStrm:         isStrm,
						Container:      container,
						Query: plugins.MediaQuery{
							ItemType:      "Episode",
							Title:         existing.Name,
							SeasonNumber:  seasonNum,
							EpisodeNumber: epNum,
							Path:          mediaPath,
							ProviderIDs:   cloneStringMap(existing.Extra.ProviderIDs),
							Language:      s.language(),
						},
						NeedProbe:      false,
						NeedOnlineMeta: true,
						HasLocalTitle:  false,
						DisplayName:    existing.Name,
					})
				}
				if len(backfillTasks) > 0 {
					return false, false, backfillTasks, nil
				}
			}
			return false, false, nil, nil
		}
		if existing.Path != mediaPath {
			ms := s.buildMediaSourceInRoot(libRoot, existing, mediaPath, size, mtime, isStrm, container, nil)
			if err := s.repo.UpsertMediaSourceAndStreams(ctx, existing.ID, ms); err != nil {
				return false, false, nil, err
			}
			var tasks []enrichTask
			if needProbe {
				tasks = append(tasks, enrichTask{
					ItemID:           existing.ID,
					LibraryID:        lib.ID,
					LibRoot:          libRoot,
					ItemType:         "Episode",
					MediaPath:        mediaPath,
					Size:             size,
					Mtime:            mtime,
					IsStrm:           isStrm,
					Container:        container,
					NeedProbe:        true,
					IsAltMediaSource: true,
				})
			}
			return true, false, tasks, nil
		}
	}

	var tasks []enrichTask

	// 1. Ensure Series
	seriesRec, seriesTask, err := s.ensureSeries(ctx, lib, epInfo, seriesCache, seenSeriesEnrich)
	if err != nil {
		return false, false, nil, err
	}
	if seriesRec != nil {
		seenSeriesExtras[seriesRec.ID] = struct{}{}
	}
	if seriesTask != nil {
		tasks = append(tasks, *seriesTask)
	}

	// 2. Ensure Season
	seasonRec, seasonTask, err := s.ensureSeason(ctx, lib, seriesRec, epInfo, seasonCache, seenSeriesEnrich)
	if err != nil {
		return false, false, nil, err
	}
	if seasonTask != nil {
		tasks = append(tasks, *seasonTask)
	}

	// Auto-merge into existing episode if same Series + SeasonNumber + EpisodeNumber already exists.
	if existing == nil {
		if batch != nil {
			if flushErr := batch.flushIfEpisodeCollides(ctx, seriesRec.ID, epInfo.SeasonNumber, epInfo.EpisodeNumber); flushErr != nil && ctx.Err() != nil {
				return false, false, nil, flushErr
			}
		}
		if mergeTarget, err := s.repo.FindEpisodeByNumber(ctx, seriesRec.ID, epInfo.SeasonNumber, epInfo.EpisodeNumber); err == nil && mergeTarget != nil && !mergeTarget.Extra.PreventAutoMerge {
			ms := s.buildMediaSourceInRoot(libRoot, mergeTarget, mediaPath, size, mtime, isStrm, container, nil)
			if err := s.repo.UpsertMediaSourceAndStreams(ctx, mergeTarget.ID, ms); err != nil {
				return false, false, nil, err
			}
			if needProbe {
				tasks = append(tasks, enrichTask{
					ItemID:           mergeTarget.ID,
					LibraryID:        lib.ID,
					LibRoot:          libRoot,
					ItemType:         "Episode",
					MediaPath:        mediaPath,
					Size:             size,
					Mtime:            mtime,
					IsStrm:           isStrm,
					Container:        container,
					NeedProbe:        true,
					IsAltMediaSource: true,
				})
			}
			return true, false, tasks, nil
		}
	}

	// 3. Upsert Episode
	query := plugins.MediaQuery{
		ItemType:      "Episode",
		Title:         epInfo.EpisodeTitle,
		SeasonNumber:  epInfo.SeasonNumber,
		EpisodeNumber: epInfo.EpisodeNumber,
		Path:          mediaPath,
		ProviderIDs:   cloneStringMap(seriesRec.Extra.ProviderIDs),
		Language:      s.language(),
	}
	meta := s.fetchLibraryMetadataFiltered(ctx, lib, query, true)

	itemID := guid.New()
	if existing != nil {
		itemID = existing.ID
	}

	epNum := epInfo.EpisodeNumber
	seasonNum := epInfo.SeasonNumber
	name := epInfo.EpisodeTitle
	if name == "" {
		name = fmt.Sprintf("S%02dE%02d", seasonNum, epNum)
	}

	rec := &sqlite.ItemRecord{
		ID:                itemID,
		LibraryID:         lib.ID,
		ParentID:          seasonRec.ID,
		SeriesID:          seriesRec.ID,
		SeasonID:          seasonRec.ID,
		Type:              "Episode",
		MediaType:         "Video",
		IsFolder:          false,
		IsStrm:            isStrm,
		Name:              name,
		SortName:          fmt.Sprintf("%03d-%04d-%s", seasonNum, epNum, strings.ToLower(name)),
		IndexNumber:       &epNum,
		ParentIndexNumber: &seasonNum,
		Container:         container,
		Path:              mediaPath,
		FileSize:          &size,
		FileMtime:         &mtime,
		Etag:              computeEtag(mediaPath, size, mtime),
		Extra: sqlite.ItemExtra{
			SeriesName: seriesRec.Name,
			SeasonName: seasonRec.Name,
		},
	}
	applyMetadataToItem(rec, meta)
	if existing != nil {
		preserveExistingItemOnRescan(existing, rec)
	}

	hasLocalTitle := meta != nil && strings.TrimSpace(meta.Name) != ""
	if needProbe || (needOnline && !rec.Extra.LockData) {
		tasks = append(tasks, enrichTask{
			ItemID:         rec.ID,
			LibraryID:      lib.ID,
			LibRoot:        libRoot,
			ItemType:       "Episode",
			ParentSeriesID: seriesRec.ID,
			MediaPath:      mediaPath,
			Size:           size,
			Mtime:          mtime,
			IsStrm:         isStrm,
			Container:      container,
			Query:          query,
			NeedProbe:      needProbe,
			NeedOnlineMeta: needOnline && !rec.Extra.LockData,
			HasLocalTitle:  hasLocalTitle,
			DisplayName:    rec.Name,
		})
	}

	ms := s.buildMediaSourceInRoot(libRoot, rec, mediaPath, size, mtime, isStrm, container, nil)
	imgs := discoverLocalImagesWithPolicy(libRoot, rec.ID, mediaPath, filepath.Dir(mediaPath), true, s.currentSymlinkPolicy())
	relMeta := meta
	if existing != nil && existing.Extra.LockData {
		relMeta = nil
	} else if meta != nil {
		relMeta = filterLockedRelations(rec, meta)
	}

	if batch != nil {
		titleRaw, titleTokens, peopleTokens := buildFTSFields(rec, extractMetaPeopleNames(relMeta))
		pending := pendingPhaseAItem{
			input: sqlite.BatchItemInput{
				Item:           rec,
				AncestorIDs:    []string{seasonRec.ID, seriesRec.ID, lib.ID},
				FTSTitleRaw:    titleRaw,
				FTSTitleTokens: titleTokens,
				FTSPinyinFull:  "",
				FTSPinyinInit:  "",
				FTSPeopleNames: peopleTokens, // empty for Episode (cast/crew indexed at Series level)
			},
			postHook: func(hookCtx context.Context) error {
				if err := s.repo.UpsertMediaSourceAndStreams(hookCtx, rec.ID, ms); err != nil {
					return err
				}
				if len(imgs) > 0 {
					_ = s.upsertLocalImagesPreservingExisting(hookCtx, rec.ID, imgs)
				}
				s.persistMetaRelations(hookCtx, rec, relMeta)
				return nil
			},
			displayFileName: filepath.Base(mediaPath),
			tasks:           tasks,
		}
		flushErr := batch.addEpisode(ctx, pending, seriesRec.ID, seasonNum, epNum)
		return true, true, nil, flushErr
	}

	if err := s.repo.UpsertItem(ctx, rec); err != nil {
		return false, false, nil, err
	}
	if err := s.repo.ReplaceItemAncestors(ctx, rec.ID, []sqlite.AncestorLink{
		{AncestorID: seasonRec.ID, Depth: 1},
		{AncestorID: seriesRec.ID, Depth: 2},
		{AncestorID: lib.ID, Depth: 3},
	}); err != nil {
		return false, false, nil, err
	}

	if err := s.repo.UpsertMediaSourceAndStreams(ctx, rec.ID, ms); err != nil {
		return false, false, nil, err
	}

	if len(imgs) > 0 {
		_ = s.upsertLocalImagesPreservingExisting(ctx, rec.ID, imgs)
	}

	s.persistMetaRelationsAndFTS(ctx, rec, relMeta)

	return true, false, tasks, nil
}

func (s *Scanner) ensureSeries(
	ctx context.Context,
	lib *sqlite.LibraryRecord,
	epInfo ParsedEpisode,
	cache map[string]*sqlite.ItemRecord,
	seenEnrich map[string]struct{},
) (*sqlite.ItemRecord, *enrichTask, error) {
	if rec, ok := cache[epInfo.SeriesDir]; ok {
		return rec, nil, nil
	}
	existing, err := s.repo.FindItemByPath(ctx, lib.ID, epInfo.SeriesDir)
	if err == nil && existing != nil {
		cache[epInfo.SeriesDir] = existing
		s.scanAndIndexExtras(ctx, lib, existing, epInfo.SeriesDir, "")
		var backfillTask *enrichTask
		if s.hasLibraryOnlineMetadataProviders(lib, "Series") && s.isMissingPrimaryImage(ctx, existing.ID) {
			if _, dup := seenEnrich[existing.ID]; !dup {
				seenEnrich[existing.ID] = struct{}{}
				var year int
				if existing.ProductionYear != nil {
					year = *existing.ProductionYear
				}
				queryOrig := existing.OriginalTitle
				if queryOrig == "" {
					queryOrig = epInfo.SeriesOriginalTitle
				}
				queryIDs := cloneStringMap(existing.Extra.ProviderIDs)
				for k, v := range epInfo.SeriesProviderIDs {
					if queryIDs == nil {
						queryIDs = make(map[string]string, len(epInfo.SeriesProviderIDs))
					}
					if _, ok := queryIDs[k]; !ok {
						queryIDs[k] = v
					}
				}
				backfillTask = &enrichTask{
					ItemID:    existing.ID,
					LibraryID: lib.ID,
					ItemType:  "Series",
					MediaPath: epInfo.SeriesDir,
					Query: plugins.MediaQuery{
						ItemType:      "Series",
						Title:         existing.Name,
						OriginalTitle: queryOrig,
						Year:          year,
						Path:          epInfo.SeriesDir,
						ProviderIDs:   queryIDs,
						Language:      s.language(),
					},
					NeedOnlineMeta: true,
					HasLocalTitle:  false,
					DisplayName:    existing.Name,
				}
			}
		}
		return existing, backfillTask, nil
	}
	if err != nil && !errors.Is(err, sqlite.ErrNotFound) {
		return nil, nil, err
	}

	query := plugins.MediaQuery{
		ItemType:      "Series",
		Title:         epInfo.SeriesName,
		OriginalTitle: epInfo.SeriesOriginalTitle,
		Year:          epInfo.SeriesYear,
		Path:          epInfo.SeriesDir,
		ProviderIDs:   cloneStringMap(epInfo.SeriesProviderIDs),
		Language:      s.language(),
	}
	meta := s.fetchLibraryMetadataFiltered(ctx, lib, query, true)

	// Cross-directory auto-merge for Series sharing the same TMDB/IMDB ID.
	mergeProviderIDs := cloneStringMap(epInfo.SeriesProviderIDs)
	if meta != nil && len(meta.ProviderIDs) > 0 {
		if mergeProviderIDs == nil {
			mergeProviderIDs = make(map[string]string, len(meta.ProviderIDs))
		}
		for k, v := range meta.ProviderIDs {
			mergeProviderIDs[k] = v
		}
	}
	if len(mergeProviderIDs) > 0 {
		var matched *sqlite.ItemRecord
		if tmdbID := getProviderID(mergeProviderIDs, "Tmdb"); tmdbID != "" {
			matched, _ = s.repo.FindItemByProviderID(ctx, lib.ID, "Series", "Tmdb", tmdbID)
		}
		if matched == nil {
			if imdbID := getProviderID(mergeProviderIDs, "Imdb"); imdbID != "" {
				matched, _ = s.repo.FindItemByProviderID(ctx, lib.ID, "Series", "Imdb", imdbID)
			}
		}
		if matched != nil && !matched.Extra.PreventAutoMerge {
			cache[epInfo.SeriesDir] = matched
			return matched, nil, nil
		}
	}

	rec := &sqlite.ItemRecord{
		ID:            guid.New(),
		LibraryID:     lib.ID,
		ParentID:      lib.ID,
		Type:          "Series",
		IsFolder:      true,
		Name:          epInfo.SeriesName,
		OriginalTitle: epInfo.SeriesOriginalTitle,
		SortName:      strings.ToLower(epInfo.SeriesName),
		Path:          epInfo.SeriesDir,
		Etag:          computeEtag(epInfo.SeriesDir, 0, time.Now().Unix()),
	}
	if len(epInfo.SeriesProviderIDs) > 0 {
		rec.Extra.ProviderIDs = cloneStringMap(epInfo.SeriesProviderIDs)
	}
	if epInfo.SeriesYear > 0 {
		y := epInfo.SeriesYear
		rec.ProductionYear = &y
	}
	applyMetadataToItem(rec, meta)

	if err := s.repo.UpsertItem(ctx, rec); err != nil {
		return nil, nil, err
	}
	if err := s.repo.ReplaceItemAncestors(ctx, rec.ID, []sqlite.AncestorLink{
		{AncestorID: lib.ID, Depth: 1},
	}); err != nil {
		return nil, nil, err
	}

	seriesLibRoot := findContainingRoot(lib.Paths, epInfo.SeriesDir)
	if seriesLibRoot == "" {
		seriesLibRoot = epInfo.SeriesDir
	}
	imgs := discoverLocalImagesWithPolicy(seriesLibRoot, rec.ID, "", epInfo.SeriesDir, false, s.currentSymlinkPolicy())
	if len(imgs) > 0 {
		_ = s.upsertLocalImagesPreservingExisting(ctx, rec.ID, imgs)
	}
	if meta != nil {
		s.downloadAndSaveRemoteImages(ctx, rec, meta)
	}
	s.persistMetaRelationsAndFTS(ctx, rec, meta)
	s.scanAndIndexExtras(ctx, lib, rec, epInfo.SeriesDir, "")

	cache[epInfo.SeriesDir] = rec

	hasLocalTitle := meta != nil && strings.TrimSpace(meta.Name) != ""

	var task *enrichTask
	if s.hasLibraryOnlineMetadataProviders(lib, "Series") {
		if _, dup := seenEnrich[rec.ID]; !dup {
			seenEnrich[rec.ID] = struct{}{}
			if len(rec.Extra.ProviderIDs) > 0 {
				query.ProviderIDs = cloneStringMap(rec.Extra.ProviderIDs)
			}
			task = &enrichTask{
				ItemID:         rec.ID,
				LibraryID:      lib.ID,
				ItemType:       "Series",
				MediaPath:      epInfo.SeriesDir,
				Query:          query,
				NeedOnlineMeta: true,
				HasLocalTitle:  hasLocalTitle,
				DisplayName:    rec.Name,
			}
		}
	}
	return rec, task, nil
}

func (s *Scanner) ensureSeason(
	ctx context.Context,
	lib *sqlite.LibraryRecord,
	series *sqlite.ItemRecord,
	epInfo ParsedEpisode,
	cache map[string]*sqlite.ItemRecord,
	seenEnrich map[string]struct{},
) (*sqlite.ItemRecord, *enrichTask, error) {
	key := fmt.Sprintf("%s#%d", series.ID, epInfo.SeasonNumber)
	if rec, ok := cache[key]; ok {
		return rec, nil, nil
	}
	seriesDir := epInfo.SeriesDir
	if seriesDir == "" {
		seriesDir = series.Path
	}
	seasonLibRoot := findContainingRoot(lib.Paths, seriesDir)
	if seasonLibRoot == "" {
		seasonLibRoot = seriesDir
	}
	policy := s.currentSymlinkPolicy()
	if existingByNum, err := s.repo.FindSeasonByNumber(ctx, series.ID, epInfo.SeasonNumber); err == nil && existingByNum != nil {
		cache[key] = existingByNum
		if s.isMissingPrimaryImage(ctx, existingByNum.ID) {
			if imgs := discoverSeasonImagesWithPolicy(seasonLibRoot, existingByNum.ID, epInfo.SeasonNumber, epInfo.SeasonDir, seriesDir, policy); len(imgs) > 0 {
				_ = s.upsertLocalImagesPreservingExisting(ctx, existingByNum.ID, imgs)
			}
		}
		var task *enrichTask
		if s.hasLibraryOnlineMetadataProviders(lib, "Season") && s.isMissingPrimaryImage(ctx, existingByNum.ID) {
			task = s.maybeBuildSeasonEnrichTask(lib.ID, series, existingByNum, epInfo.SeasonNumber, seenEnrich)
		}
		return existingByNum, task, nil
	}
	seasonPath := epInfo.SeasonDir
	if seasonPath == "" {
		seasonPath = fmt.Sprintf("%s#Season%02d", series.Path, epInfo.SeasonNumber)
	}

	existing, err := s.repo.FindItemByPath(ctx, lib.ID, seasonPath)
	if err == nil && existing != nil {
		cache[key] = existing
		if s.isMissingPrimaryImage(ctx, existing.ID) {
			if imgs := discoverSeasonImagesWithPolicy(seasonLibRoot, existing.ID, epInfo.SeasonNumber, epInfo.SeasonDir, seriesDir, policy); len(imgs) > 0 {
				_ = s.upsertLocalImagesPreservingExisting(ctx, existing.ID, imgs)
			}
		}
		var task *enrichTask
		if s.hasLibraryOnlineMetadataProviders(lib, "Season") && s.isMissingPrimaryImage(ctx, existing.ID) {
			task = s.maybeBuildSeasonEnrichTask(lib.ID, series, existing, epInfo.SeasonNumber, seenEnrich)
		}
		return existing, task, nil
	}
	if err != nil && !errors.Is(err, sqlite.ErrNotFound) {
		return nil, nil, err
	}

	sn := epInfo.SeasonNumber
	name := fmt.Sprintf("Season %d", sn)
	rec := &sqlite.ItemRecord{
		ID:          guid.New(),
		LibraryID:   lib.ID,
		ParentID:    series.ID,
		SeriesID:    series.ID,
		Type:        "Season",
		IsFolder:    true,
		Name:        name,
		SortName:    fmt.Sprintf("%04d", sn),
		IndexNumber: &sn,
		Path:        seasonPath,
		Etag:        computeEtag(seasonPath, 0, time.Now().Unix()),
		Extra: sqlite.ItemExtra{
			SeriesName: series.Name,
		},
	}
	if err := s.repo.UpsertItem(ctx, rec); err != nil {
		return nil, nil, err
	}
	if err := s.repo.ReplaceItemAncestors(ctx, rec.ID, []sqlite.AncestorLink{
		{AncestorID: series.ID, Depth: 1},
		{AncestorID: lib.ID, Depth: 2},
	}); err != nil {
		return nil, nil, err
	}
	imgs := discoverSeasonImagesWithPolicy(seasonLibRoot, rec.ID, epInfo.SeasonNumber, epInfo.SeasonDir, seriesDir, policy)
	if len(imgs) > 0 {
		_ = s.upsertLocalImagesPreservingExisting(ctx, rec.ID, imgs)
	}
	cache[key] = rec

	var task *enrichTask
	if s.hasLibraryOnlineMetadataProviders(lib, "Season") {
		task = s.maybeBuildSeasonEnrichTask(lib.ID, series, rec, epInfo.SeasonNumber, seenEnrich)
	}
	return rec, task, nil
}

func (s *Scanner) maybeBuildSeasonEnrichTask(
	libraryID string,
	series, season *sqlite.ItemRecord,
	seasonNum int,
	seenEnrich map[string]struct{},
) *enrichTask {
	if _, dup := seenEnrich[season.ID]; dup {
		return nil
	}
	seenEnrich[season.ID] = struct{}{}
	return &enrichTask{
		ItemID:         season.ID,
		LibraryID:      libraryID,
		ItemType:       "Season",
		ParentSeriesID: series.ID,
		MediaPath:      season.Path,
		Query: plugins.MediaQuery{
			ItemType:     "Season",
			Title:        season.Name,
			SeasonNumber: seasonNum,
			Path:         season.Path,
			ProviderIDs:  cloneStringMap(series.Extra.ProviderIDs),
			Language:     s.language(),
		},
		NeedOnlineMeta: true,
		HasLocalTitle:  false,
		DisplayName:    season.Name,
	}
}

func (s *Scanner) probeMedia(ctx context.Context, mediaPath string, isStrm bool) *ProbeResult {
	// Never run network ffprobe on .strm files during scan to avoid triggering cloud-drive rate limits or bans.
	// Instead, read local sidecar <stem>.nfo <fileinfo><streamdetails> or <stem>-mediainfo.json / <stem>.mediainfo.json.
	if isStrm {
		return loadStrmSidecarProbe(mediaPath)
	}
	prober := s.getProber()
	if !prober.IsEnabled() {
		return nil
	}
	res, err := prober.Probe(ctx, mediaPath)
	if err != nil || res == nil {
		return nil
	}
	return res
}

func (s *Scanner) buildMediaSource(item *sqlite.ItemRecord, mediaPath string, size, mtime int64, isStrm bool, container string, probeRes *ProbeResult) sqlite.MediaSourceRecord {
	return s.buildMediaSourceInRoot(filepath.Dir(mediaPath), item, mediaPath, size, mtime, isStrm, container, probeRes)
}

func (s *Scanner) buildMediaSourceInRoot(libRoot string, item *sqlite.ItemRecord, mediaPath string, size, mtime int64, isStrm bool, container string, probeRes *ProbeResult) sqlite.MediaSourceRecord {
	msID := guid.New()
	proto := "File"
	if isStrm {
		proto = "Http"
		if probeRes == nil {
			probeRes = loadStrmSidecarProbe(mediaPath)
		}
	}

	var streams []sqlite.MediaStreamRecord
	var bitrate int
	var runtimeTicks int64

	if probeRes != nil && len(probeRes.Streams) > 0 {
		runtimeTicks = probeRes.RuntimeTicks
		if runtimeTicks > 0 && item != nil && (item.RuntimeTicks == nil || *item.RuntimeTicks == 0) {
			rt := runtimeTicks
			item.RuntimeTicks = &rt
		}
		bitrate = probeRes.Bitrate
		if size == 0 && probeRes.Size > 0 {
			size = probeRes.Size
		}
		if (container == "" || strings.EqualFold(container, "strm")) && probeRes.Container != "" {
			container = probeRes.Container
		}
		streams = make([]sqlite.MediaStreamRecord, 0, len(probeRes.Streams))
		for _, ps := range probeRes.Streams {
			audioLayout := ps.AudioLayout
			if audioLayout == "" {
				audioLayout = ps.ChannelLayout
			}
			streams = append(streams, sqlite.MediaStreamRecord{
				MediaSourceID:      msID,
				ItemID:             item.ID,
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
				AudioLayout:        audioLayout,
				AudioSpatialFormat: ps.AudioSpatialFormat,
				Channels:           ps.Channels,
				SampleRate:         ps.SampleRate,
				Bitrate:            ps.Bitrate,
				IsDefault:          ps.IsDefault,
				IsForced:           ps.IsForced,
				IsExternal:         false,
			})
		}
	} else if strings.EqualFold(item.MediaType, "Audio") || strings.EqualFold(item.Type, "Audio") {
		audioCodec := defaultAudioCodecForContainer(container)
		streams = []sqlite.MediaStreamRecord{
			{
				MediaSourceID: msID,
				ItemID:        item.ID,
				StreamIndex:   0,
				StreamType:    "Audio",
				Codec:         audioCodec,
				Language:      "und",
				DisplayTitle:  strings.ToUpper(audioCodec) + " Stereo",
				Channels:      2,
				SampleRate:    44100,
				IsDefault:     true,
			},
		}
	} else if strings.EqualFold(item.MediaType, "Book") || strings.EqualFold(item.Type, "Book") ||
		strings.EqualFold(item.MediaType, "Photo") || strings.EqualFold(item.Type, "Photo") {
		// Books and Photos have no synthetic video/audio streams.
	} else {
		// Default synthetic Video & Audio streams (when ffprobe is not executed or gracefully degraded)
		videoCodec := "h264"
		if container == "webm" {
			videoCodec = "vp9"
		}
		audioCodec := "aac"
		if container == "mkv" {
			audioCodec = "ac3"
		}

		streams = []sqlite.MediaStreamRecord{
			{
				MediaSourceID: msID,
				ItemID:        item.ID,
				StreamIndex:   0,
				StreamType:    "Video",
				Codec:         videoCodec,
				DisplayTitle:  strings.ToUpper(videoCodec),
				Width:         1920,
				Height:        1080,
				VideoRange:    "SDR",
				IsDefault:     true,
			},
			{
				MediaSourceID: msID,
				ItemID:        item.ID,
				StreamIndex:   1,
				StreamType:    "Audio",
				Codec:         audioCodec,
				Language:      "und",
				DisplayTitle:  strings.ToUpper(audioCodec) + " Stereo",
				Channels:      2,
				SampleRate:    48000,
				IsDefault:     true,
			},
		}
	}

	// Scan companion external subtitles in the same directory (and downloaded subtitle cache) for video items;
	// stream_index continues after max embedded stream index.
	if !strings.EqualFold(item.MediaType, "Audio") && !strings.EqualFold(item.Type, "Audio") &&
		!strings.EqualFold(item.MediaType, "Book") && !strings.EqualFold(item.Type, "Book") &&
		!strings.EqualFold(item.MediaType, "Photo") && !strings.EqualFold(item.Type, "Photo") {
		nextIdx := 0
		for _, st := range streams {
			if st.StreamIndex >= nextIdx {
				nextIdx = st.StreamIndex + 1
			}
		}
		extSubs := discoverExternalSubtitlesWithPolicy(libRoot, mediaPath, msID, item.ID, nextIdx, s.currentSymlinkPolicy())
		seen := make(map[string]struct{}, len(extSubs))
		for _, st := range extSubs {
			if st.Path != "" {
				seen[filepath.Clean(st.Path)] = struct{}{}
			}
			if st.StreamIndex >= nextIdx {
				nextIdx = st.StreamIndex + 1
			}
		}
		if dlSubs := s.discoverDownloadedSubtitles(item.ID, msID, nextIdx, seen); len(dlSubs) > 0 {
			extSubs = append(extSubs, dlSubs...)
		}
		streams = append(streams, extSubs...)
	}

	extraJSON := fmt.Sprintf(`{"file_mtime":%d}`, mtime)

	return sqlite.MediaSourceRecord{
		ID:                   msID,
		ItemID:               item.ID,
		Name:                 buildVersionDisplayName(mediaPath, container, isStrm, probeRes),
		Path:                 mediaPath,
		Protocol:             proto,
		Container:            container,
		Size:                 size,
		Bitrate:              bitrate,
		RuntimeTicks:         runtimeTicks,
		IsRemote:             isStrm,
		SupportsDirectPlay:   true,
		SupportsDirectStream: true,
		SupportsTranscoding:  true,
		ExtraJSON:            extraJSON,
		Streams:              streams,
	}
}

func (s *Scanner) isMediaSourceUnchanged(ctx context.Context, existing *sqlite.ItemRecord, mediaPath string, size, mtime int64) bool {
	if existing.Path == mediaPath {
		return existing.FileMtime != nil && *existing.FileMtime == mtime && existing.FileSize != nil && *existing.FileSize == size
	}
	sources, err := s.repo.GetMediaSourcesByItemID(ctx, existing.ID)
	if err != nil {
		return false
	}
	for _, src := range sources {
		if src.Path != mediaPath {
			continue
		}
		if src.Size != size {
			return false
		}
		var meta struct {
			FileMtime int64 `json:"file_mtime"`
		}
		if src.ExtraJSON != "" && json.Unmarshal([]byte(src.ExtraJSON), &meta) == nil && meta.FileMtime > 0 {
			return meta.FileMtime == mtime
		}
		return true
	}
	return false
}

func getProviderID(ids map[string]string, key string) string {
	if len(ids) == 0 {
		return ""
	}
	if v := strings.TrimSpace(ids[key]); v != "" {
		return v
	}
	for k, v := range ids {
		if strings.EqualFold(k, key) {
			if tv := strings.TrimSpace(v); tv != "" {
				return tv
			}
		}
	}
	return ""
}

func buildVersionDisplayName(mediaPath, container string, isStrm bool, probeRes *ProbeResult) string {
	stem := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	lower := strings.ToLower(stem)

	var resLabel, rangeLabel string
	if probeRes != nil {
		for _, st := range probeRes.Streams {
			if !strings.EqualFold(st.StreamType, "Video") {
				continue
			}
			switch {
			case st.Height >= 2100:
				resLabel = "2160p"
			case st.Height >= 1000:
				resLabel = "1080p"
			case st.Height >= 700:
				resLabel = "720p"
			case st.Height >= 480:
				resLabel = "480p"
			}
			vr := strings.ToUpper(strings.TrimSpace(st.VideoRange))
			switch {
			case strings.Contains(vr, "DOVI") || strings.Contains(vr, "DOLBY"):
				rangeLabel = "DolbyVision"
			case vr != "" && vr != "SDR":
				rangeLabel = vr
			}
			break
		}
	}

	if resLabel == "" {
		switch {
		case containsToken(lower, "2160p") || containsToken(lower, "4k") || containsToken(lower, "uhd"):
			resLabel = "2160p"
		case containsToken(lower, "1080p"):
			resLabel = "1080p"
		case containsToken(lower, "720p"):
			resLabel = "720p"
		case containsToken(lower, "480p"):
			resLabel = "480p"
		}
	}

	if rangeLabel == "" {
		switch {
		case containsToken(lower, "dv") || containsToken(lower, "dovi") || strings.Contains(lower, "dolbyvision") || strings.Contains(lower, "dolby.vision"):
			rangeLabel = "DolbyVision"
		case strings.Contains(lower, "hdr10+"):
			rangeLabel = "HDR10+"
		case containsToken(lower, "hdr10"):
			rangeLabel = "HDR10"
		case containsToken(lower, "hdr"):
			rangeLabel = "HDR"
		}
	}

	formatLabel := strings.ToUpper(container)
	if isStrm {
		formatLabel = "STRM"
	}

	var specParts []string
	if resLabel != "" {
		specParts = append(specParts, resLabel)
	}
	if rangeLabel != "" {
		specParts = append(specParts, rangeLabel)
	}

	if len(specParts) > 0 {
		label := strings.Join(specParts, " ")
		if formatLabel != "" {
			return label + " · " + formatLabel
		}
		return label
	}

	// Fallback to trailing " - <tag>" suffix (Emby/Jellyfin multi-version convention)
	if idx := strings.LastIndex(stem, " - "); idx >= 0 {
		tag := strings.TrimSpace(stem[idx+3:])
		if tag != "" {
			if formatLabel != "" {
				return tag + " · " + formatLabel
			}
			return tag
		}
	}

	if formatLabel != "" && stem != "" {
		return stem + " · " + formatLabel
	}
	return stem
}

func discoverExternalSubtitles(mediaPath, mediaSourceID, itemID string, startIndex int) []sqlite.MediaStreamRecord {
	return discoverExternalSubtitlesWithPolicy(filepath.Dir(mediaPath), mediaPath, mediaSourceID, itemID, startIndex, SymlinkFollowDirect)
}

func discoverExternalSubtitlesWithPolicy(libRoot, mediaPath, mediaSourceID, itemID string, startIndex int, policy SymlinkPolicy) []sqlite.MediaStreamRecord {
	dir := filepath.Dir(mediaPath)
	if strings.TrimSpace(libRoot) == "" {
		libRoot = dir
	}
	mediaStem := strings.ToLower(strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath)))

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []sqlite.MediaStreamRecord
	idx := startIndex
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		codec, ok := SubtitleCodecForExt(name)
		if !ok {
			continue
		}
		lowerName := strings.ToLower(name)
		if !strings.HasPrefix(lowerName, mediaStem) {
			continue
		}
		suffix := strings.TrimPrefix(lowerName, mediaStem)
		if !isValidSubtitleSuffixBoundary(suffix) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		allowed, isSym := isSymlinkAllowedInRoot(libRoot, fullPath, policy)
		if !allowed {
			continue
		}
		if isSym {
			if st, statErr := os.Stat(fullPath); statErr != nil || st.IsDir() {
				continue
			}
		}
		cls := ClassifySubtitle(suffix, codec)
		out = append(out, sqlite.MediaStreamRecord{
			MediaSourceID: mediaSourceID,
			ItemID:        itemID,
			StreamIndex:   idx,
			StreamType:    "Subtitle",
			Codec:         cls.Codec,
			Language:      cls.Language,
			SubVariant:    cls.SubVariant,
			DisplayTitle:  cls.DisplayTitle,
			Title:         strings.TrimSuffix(name, filepath.Ext(name)),
			IsDefault:     cls.IsDefault,
			IsForced:      cls.IsForced,
			IsExternal:    true,
			Path:          fullPath,
		})
		idx++
	}
	return out
}

func isValidSubtitleSuffixBoundary(suffix string) bool {
	if len(suffix) == 0 {
		return false
	}
	switch suffix[0] {
	case '.', '_', '-':
		return true
	case ' ':
		// Reject sequel-like suffixes such as " 2.srt" where the token before extension is purely numeric.
		rest := strings.TrimSpace(strings.TrimSuffix(suffix, filepath.Ext(suffix)))
		if rest == "" {
			return true
		}
		allDigits := true
		for _, r := range rest {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		return !allDigits
	default:
		return false
	}
}

func discoverLocalImages(itemID, mediaPath, dir string, episodeOnly bool) []sqlite.ImageRecord {
	return discoverLocalImagesWithPolicy(dir, itemID, mediaPath, dir, episodeOnly, SymlinkFollowDirect)
}

func discoverLocalImagesWithPolicy(libRoot, itemID, mediaPath, dir string, episodeOnly bool, policy SymlinkPolicy) []sqlite.ImageRecord {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	if strings.TrimSpace(libRoot) == "" {
		libRoot = dir
	}
	mediaStem := ""
	if mediaPath != "" {
		mediaStem = strings.ToLower(strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath)))
	}

	var out []sqlite.ImageRecord
	seenType := make(map[string]int)

	addImg := func(imgType, fullPath string) {
		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() {
			return
		}
		idx := seenType[imgType]
		// Only allow multiple indices for Backdrop
		if imgType != "Backdrop" && idx > 0 {
			return
		}
		seenType[imgType] = idx + 1
		out = append(out, sqlite.ImageRecord{
			ItemID:     itemID,
			ImageType:  imgType,
			ImageIndex: idx,
			Path:       fullPath,
			Tag:        computeEtag(fullPath, info.Size(), info.ModTime().Unix()),
		})
	}

	for _, entry := range entries {
		if entry.IsDir() || !IsImageFile(entry.Name()) {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		allowed, _ := isSymlinkAllowedInRoot(libRoot, fullPath, policy)
		if !allowed {
			continue
		}
		stem := strings.ToLower(strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))

		if episodeOnly {
			if mediaStem != "" && (stem == mediaStem || stem == mediaStem+"-thumb" || stem == mediaStem+"-poster") {
				addImg("Primary", fullPath)
			}
			continue
		}

		switch {
		case stem == "poster" || stem == "folder" || stem == "cover" || (mediaStem != "" && (stem == mediaStem+"-poster" || stem == mediaStem)):
			addImg("Primary", fullPath)
		case stem == "backdrop" || stem == "fanart" || strings.HasPrefix(stem, "backdrop") || strings.HasPrefix(stem, "fanart") || (mediaStem != "" && (stem == mediaStem+"-fanart" || stem == mediaStem+"-backdrop")):
			addImg("Backdrop", fullPath)
		case stem == "logo" || stem == "clearlogo" || (mediaStem != "" && stem == mediaStem+"-logo"):
			addImg("Logo", fullPath)
		case stem == "thumb" || stem == "landscape" || (mediaStem != "" && stem == mediaStem+"-thumb"):
			addImg("Thumb", fullPath)
		}
	}
	return out
}

// discoverSeasonImages scans both the season subfolder (if distinct from seriesDir)
// and the parent Series directory for Kodi/Emby season artwork naming conventions:
// season{NN}-poster.*, season-specials-poster.*, season{NN}-fanart.*, etc.
func discoverSeasonImages(itemID string, seasonNum int, seasonDir, seriesDir string) []sqlite.ImageRecord {
	return discoverSeasonImagesWithPolicy(seriesDir, itemID, seasonNum, seasonDir, seriesDir, SymlinkFollowDirect)
}

func discoverSeasonImagesWithPolicy(libRoot, itemID string, seasonNum int, seasonDir, seriesDir string, policy SymlinkPolicy) []sqlite.ImageRecord {
	var out []sqlite.ImageRecord
	seenType := make(map[string]int)
	if strings.TrimSpace(libRoot) == "" {
		libRoot = seriesDir
	}

	if seasonDir != "" && filepath.Clean(seasonDir) != filepath.Clean(seriesDir) {
		for _, img := range discoverLocalImagesWithPolicy(libRoot, itemID, "", seasonDir, false, policy) {
			out = append(out, img)
			if img.ImageIndex+1 > seenType[img.ImageType] {
				seenType[img.ImageType] = img.ImageIndex + 1
			}
		}
	}

	if seriesDir == "" {
		return out
	}
	entries, err := os.ReadDir(seriesDir)
	if err != nil {
		return out
	}

	addImg := func(imgType, fullPath string) {
		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() {
			return
		}
		idx := seenType[imgType]
		if imgType != "Backdrop" && idx > 0 {
			return
		}
		seenType[imgType] = idx + 1
		out = append(out, sqlite.ImageRecord{
			ItemID:     itemID,
			ImageType:  imgType,
			ImageIndex: idx,
			Path:       fullPath,
			Tag:        computeEtag(fullPath, info.Size(), info.ModTime().Unix()),
		})
	}

	var prefixes []string
	if seasonNum == 0 {
		prefixes = []string{"season-specials", "season00", "season0"}
	} else {
		padded := fmt.Sprintf("season%02d", seasonNum)
		unpadded := fmt.Sprintf("season%d", seasonNum)
		prefixes = []string{padded}
		if unpadded != padded {
			prefixes = append(prefixes, unpadded)
		}
	}

	for _, entry := range entries {
		if entry.IsDir() || !IsImageFile(entry.Name()) {
			continue
		}
		stem := strings.ToLower(strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
		fullPath := filepath.Join(seriesDir, entry.Name())
		allowed, _ := isSymlinkAllowedInRoot(libRoot, fullPath, policy)
		if !allowed {
			continue
		}
		for _, pfx := range prefixes {
			switch stem {
			case pfx + "-poster":
				addImg("Primary", fullPath)
			case pfx + "-fanart", pfx + "-backdrop":
				addImg("Backdrop", fullPath)
			case pfx + "-landscape", pfx + "-thumb":
				addImg("Thumb", fullPath)
			case pfx + "-banner":
				addImg("Banner", fullPath)
			}
		}
	}
	return out
}

func (s *Scanner) fetchMergedMetadata(ctx context.Context, q plugins.MediaQuery) *plugins.MetadataResult {
	if s.registry == nil {
		return nil
	}
	providers := s.registry.MetadataProviders()
	if len(providers) == 0 {
		return nil
	}
	q.ProviderIDs = cloneStringMap(q.ProviderIDs)
	var merged *plugins.MetadataResult
	for _, p := range providers {
		res, err := p.FetchMetadata(ctx, q)
		if err != nil || res == nil {
			continue
		}
		if merged == nil {
			cp := *res
			cp.ProviderIDs = cloneStringMap(res.ProviderIDs)
			if cp.ProviderIDs == nil {
				cp.ProviderIDs = make(map[string]string)
			}
			merged = &cp
			// Propagate discovered ProviderIDs to lower-priority providers (e.g. NFO tmdbid -> TMDB)
			if len(merged.ProviderIDs) > 0 {
				if q.ProviderIDs == nil {
					q.ProviderIDs = make(map[string]string, len(merged.ProviderIDs))
				}
				for k, v := range merged.ProviderIDs {
					q.ProviderIDs[k] = v
				}
			}
			continue
		}
		mergeMetadata(merged, res)
	}
	return merged
}

func mergeMetadata(dst, src *plugins.MetadataResult) {
	if dst.Name == "" {
		dst.Name = src.Name
	}
	if dst.OriginalTitle == "" {
		dst.OriginalTitle = src.OriginalTitle
	}
	if dst.Overview == "" {
		dst.Overview = src.Overview
	}
	if dst.Tagline == "" {
		dst.Tagline = src.Tagline
	}
	if dst.Year == 0 {
		dst.Year = src.Year
	}
	if dst.PremiereDate == "" {
		dst.PremiereDate = src.PremiereDate
	}
	if dst.CommunityRating == 0 {
		dst.CommunityRating = src.CommunityRating
	}
	if dst.OfficialRating == "" {
		dst.OfficialRating = src.OfficialRating
	}
	if len(dst.Genres) == 0 {
		dst.Genres = src.Genres
	}
	if len(dst.Studios) == 0 {
		dst.Studios = src.Studios
	}
	if len(dst.Tags) == 0 {
		dst.Tags = src.Tags
	}
	if len(dst.People) == 0 {
		dst.People = src.People
	}
	for k, v := range src.ProviderIDs {
		if getProviderID(dst.ProviderIDs, k) == "" && strings.TrimSpace(v) != "" {
			dst.ProviderIDs[k] = strings.TrimSpace(v)
		}
	}
	if dst.PosterURL == "" {
		dst.PosterURL = src.PosterURL
	}
	if dst.BackdropURL == "" {
		dst.BackdropURL = src.BackdropURL
	}
	if dst.LogoURL == "" {
		dst.LogoURL = src.LogoURL
	}
	if dst.Collection == nil && src.Collection != nil {
		cp := *src.Collection
		dst.Collection = &cp
	}
	if src.LockData {
		dst.LockData = true
	}
}

func (s *Scanner) findAutoMergeMovieTarget(ctx context.Context, libID, dir, title string, meta *plugins.MetadataResult) *sqlite.ItemRecord {
	if s.repo == nil {
		return nil
	}
	pickProviderTarget := func(key, val string) (*sqlite.ItemRecord, bool) {
		matches, err := s.repo.FindItemsByProviderID(ctx, libID, "Movie", key, val)
		if err != nil || len(matches) == 0 {
			return nil, false
		}
		for _, m := range matches {
			if m.Extra.PreventAutoMerge {
				return nil, true
			}
		}
		return matches[0], false
	}

	if meta != nil && len(meta.ProviderIDs) > 0 {
		if tmdbID := getProviderID(meta.ProviderIDs, "Tmdb"); tmdbID != "" {
			if target, blocked := pickProviderTarget("Tmdb", tmdbID); blocked {
				return nil
			} else if target != nil {
				return target
			}
		}
		if imdbID := getProviderID(meta.ProviderIDs, "Imdb"); imdbID != "" {
			if target, blocked := pickProviderTarget("Imdb", imdbID); blocked {
				return nil
			} else if target != nil {
				return target
			}
		}
	}

	if target, err := s.repo.FindMovieInDirByBaseTitle(ctx, libID, dir, title); err == nil && target != nil {
		if target.Extra.PreventAutoMerge {
			return nil
		}
		return target
	}
	return nil
}

func applyMetadataToItem(rec *sqlite.ItemRecord, meta *plugins.MetadataResult) {
	if meta == nil || rec == nil || rec.Extra.LockData {
		return
	}
	if meta.Name != "" && !isExtraFieldLocked(&rec.Extra, "Name") {
		rec.Name = meta.Name
		if !isExtraFieldLocked(&rec.Extra, "SortName") {
			rec.SortName = strings.ToLower(meta.Name)
		}
	}
	if meta.OriginalTitle != "" && !isFieldLocked(rec, "OriginalTitle") {
		rec.OriginalTitle = meta.OriginalTitle
	}
	if meta.Overview != "" && !isFieldLocked(rec, "Overview") {
		rec.Extra.Overview = meta.Overview
	}
	if meta.Tagline != "" && !isFieldLocked(rec, "Taglines") {
		rec.Extra.Taglines = []string{meta.Tagline}
	}
	if meta.Year > 0 && !isFieldLocked(rec, "ProductionYear") {
		y := meta.Year
		rec.ProductionYear = &y
	}
	if meta.PremiereDate != "" && !isFieldLocked(rec, "PremiereDate") {
		if t, err := time.Parse("2006-01-02", meta.PremiereDate); err == nil {
			unix := t.Unix()
			rec.PremiereDate = &unix
		}
	}
	if meta.CommunityRating > 0 && !isFieldLocked(rec, "CommunityRating") {
		r := meta.CommunityRating
		rec.CommunityRating = &r
	}
	if meta.OfficialRating != "" && !isFieldLocked(rec, "OfficialRating") {
		rec.OfficialRating = meta.OfficialRating
	}
	if len(meta.ProviderIDs) > 0 && !isFieldLocked(rec, "ProviderIds") {
		rec.Extra.ProviderIDs = cloneStringMap(meta.ProviderIDs)
	}
	if meta.LockData {
		rec.Extra.LockData = true
	}
}

func mergeUniqueStrings(existing, incoming []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]string, 0, len(existing)+len(incoming))
	for _, list := range [][]string{existing, incoming} {
		for _, raw := range list {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func (s *Scanner) persistMetaRelations(ctx context.Context, rec *sqlite.ItemRecord, meta *plugins.MetadataResult) []string {
	var peopleNames []string
	if meta != nil {
		if len(meta.Genres) > 0 {
			_ = s.repo.ReplaceItemTaxonomies(ctx, rec.ID, "genre", meta.Genres)
		}
		if len(meta.Studios) > 0 {
			_ = s.repo.ReplaceItemTaxonomies(ctx, rec.ID, "studio", meta.Studios)
		}
		if len(meta.Tags) > 0 {
			// Merge scraped tags with existing tags so ranking tags (e.g. Douban/IMDb Top 250)
			// and user-defined custom tags are preserved instead of overwritten.
			var existingTags []string
			if _, _, curTags, err := s.repo.GetTaxonomiesByItemID(ctx, rec.ID); err == nil {
				existingTags = curTags
			}
			mergedTags := mergeUniqueStrings(existingTags, meta.Tags)
			_ = s.repo.ReplaceItemTaxonomies(ctx, rec.ID, "tag", mergedTags)
		}
		if len(meta.People) > 0 {
			pins := make([]sqlite.PersonInput, len(meta.People))
			hasAnyAvatar := false
			for i, p := range meta.People {
				pins[i] = sqlite.PersonInput{
					Name:      p.Name,
					Role:      p.Role,
					Type:      p.Type,
					SortOrder: i,
				}
				peopleNames = append(peopleNames, p.Name)
				if strings.TrimSpace(p.ImageURL) != "" {
					hasAnyAvatar = true
				}
			}
			if err := s.repo.ReplaceItemPeople(ctx, rec.ID, pins); err == nil && hasAnyAvatar {
				s.downloadPersonAvatars(ctx, rec.ID, meta.People)
			}
		}
	}
	return peopleNames
}

func extractMetaPeopleNames(meta *plugins.MetadataResult) []string {
	if meta == nil || len(meta.People) == 0 {
		return nil
	}
	names := make([]string, 0, len(meta.People))
	for _, p := range meta.People {
		names = append(names, p.Name)
	}
	return names
}

func buildFTSFields(rec *sqlite.ItemRecord, peopleNames []string) (titleRaw, titleTokens, peopleTokens string) {
	titleRaw = strings.TrimSpace(rec.Name + " " + rec.OriginalTitle)
	titleTokens = TokenizeForFTS(rec.Name, rec.OriginalTitle, rec.Extra.SeriesName)
	// Episodes omit peopleNames in item_search_fts because cast/crew are already indexed at the
	// Series level, eliminating massive FTS5 bloat across hundreds of thousands of episodes.
	if !strings.EqualFold(rec.Type, "Episode") && len(peopleNames) > 0 {
		peopleTokens = TokenizeForFTS(peopleNames...)
	}
	return titleRaw, titleTokens, peopleTokens
}

func (s *Scanner) persistMetaRelationsAndFTS(ctx context.Context, rec *sqlite.ItemRecord, meta *plugins.MetadataResult) {
	peopleNames := s.persistMetaRelations(ctx, rec, meta)
	titleRaw, titleTokens, peopleTokens := buildFTSFields(rec, peopleNames)
	_ = s.repo.UpsertSearchFTS(ctx, rec.ID, titleRaw, titleTokens, "", "", peopleTokens)
}

const maxPersonAvatarsPerItem = 12

func (s *Scanner) downloadPersonAvatars(ctx context.Context, itemID string, credits []plugins.PersonCredit) {
	persisted, err := s.repo.GetPeopleByItemID(ctx, itemID)
	if err != nil || len(persisted) == 0 {
		return
	}
	nameToID := make(map[string]string, len(persisted))
	for _, p := range persisted {
		key := strings.ToLower(strings.TrimSpace(p.Name))
		if key != "" && p.Id != "" {
			nameToID[key] = p.Id
		}
	}
	seenPerson := make(map[string]struct{}, maxPersonAvatarsPerItem)
	processed := 0
	for _, c := range credits {
		if processed >= maxPersonAvatarsPerItem {
			break
		}
		imgURL := strings.TrimSpace(c.ImageURL)
		if imgURL == "" {
			continue
		}
		personID := nameToID[strings.ToLower(strings.TrimSpace(c.Name))]
		if personID == "" {
			continue
		}
		if _, dup := seenPerson[personID]; dup {
			continue
		}
		seenPerson[personID] = struct{}{}
		processed++
		s.downloadAndSaveRemoteImage(ctx, personID, "Primary", imgURL)
	}
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (s *Scanner) language() string {
	if snap := s.cfg.Snapshot(); snap.TMDBLanguage != "" {
		return snap.TMDBLanguage
	}
	return "zh-CN"
}

func computeEtag(path string, size, mtime int64) string {
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d", path, size, mtime)))
	return hex.EncodeToString(h[:8])
}

const maxSidecarMediaInfoBytes = 2 << 20 // 2 MiB

// loadStrmSidecarProbe inspects local sidecar metadata for a .strm file without performing
// any network ffprobe calls:
//  1. <stem>.nfo (<fileinfo><streamdetails>)
//  2. <stem>-mediainfo.json or <stem>.mediainfo.json (MediaInfo media.track or flat MoviePilot/Symedia JSON)
func loadStrmSidecarProbe(mediaPath string) *ProbeResult {
	stem := strings.TrimSuffix(mediaPath, filepath.Ext(mediaPath))
	if sd, err := nfo.ParseNFOStreamDetails(stem + ".nfo"); err == nil && sd != nil {
		if res := probeFromNFOStreamDetails(sd); res != nil {
			return res
		}
	}
	for _, candidate := range []string{stem + "-mediainfo.json", stem + ".mediainfo.json"} {
		data, err := readLimitedRegularFile(candidate, maxSidecarMediaInfoBytes)
		if err != nil {
			continue
		}
		if res := probeFromMediaInfoJSON(data); res != nil {
			return res
		}
	}
	return nil
}

func readLimitedRegularFile(path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxBytes {
		return nil, errors.New("not a regular file within size limit")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}

func normalizeSidecarVideoRange(raw string) (videoRange, videoRangeType string) {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case low == "" || low == "sdr":
		return "SDR", "SDR"
	case strings.Contains(low, "doviwithhdr10") || strings.Contains(low, "dvhe.07") || strings.Contains(low, "dvhe.08") || (strings.Contains(low, "dolby") && strings.Contains(low, "hdr10")):
		return "DolbyVision", "DOVIWithHDR10"
	case strings.Contains(low, "dolby") || strings.Contains(low, "dovi") || low == "dv":
		return "DolbyVision", "DOVI"
	case strings.Contains(low, "hdr10+") || strings.Contains(low, "hdr10plus"):
		return "HDR10", "HDR10Plus"
	case strings.Contains(low, "hlg"):
		return "HLG", "HLG"
	case strings.Contains(low, "hdr"):
		return "HDR10", "HDR10"
	default:
		return "SDR", "SDR"
	}
}

func normalizeSidecarCodec(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch low {
	case "hevc", "h265", "h.265", "x265":
		return "hevc"
	case "avc", "h264", "h.264", "x264":
		return "h264"
	case "av1":
		return "av1"
	case "e-ac-3", "eac-3", "eac3", "ec-3", "ddp", "dd+":
		return "eac3"
	case "ac-3", "ac3", "dd":
		return "ac3"
	case "truehd", "mlp fba":
		return "truehd"
	case "dts-hd", "dts":
		return "dts"
	default:
		return low
	}
}

func layoutFromChannels(ch int) string {
	switch ch {
	case 8:
		return "7.1"
	case 6:
		return "5.1"
	case 2:
		return "stereo"
	case 1:
		return "mono"
	default:
		if ch > 0 {
			return fmt.Sprintf("%dch", ch)
		}
		return ""
	}
}

func probeFromNFOStreamDetails(sd *nfo.NFOStreamDetails) *ProbeResult {
	if sd == nil {
		return nil
	}
	res := &ProbeResult{}
	idx := 0
	var maxDur float64
	for i, v := range sd.Videos {
		if v.DurationInSeconds > maxDur {
			maxDur = v.DurationInSeconds
		}
		codec := normalizeSidecarCodec(v.Codec)
		if codec == "" {
			codec = "h264"
		}
		vr, vrt := normalizeSidecarVideoRange(v.HDRType)
		res.Streams = append(res.Streams, ProbedStream{
			Index:          idx,
			StreamType:     "Video",
			Codec:          codec,
			Width:          v.Width,
			Height:         v.Height,
			AspectRatio:    v.Aspect,
			BitDepth:       v.BitDepth,
			VideoRange:     vr,
			VideoRangeType: vrt,
			DisplayTitle:   buildVideoDisplayTitle(v.Height, codec, vr),
			IsDefault:      i == 0,
		})
		idx++
	}
	for i, a := range sd.Audios {
		codec := normalizeSidecarCodec(a.Codec)
		if codec == "" {
			codec = "aac"
		}
		lang := a.Language
		if lang == "" {
			lang = "und"
		}
		layout := layoutFromChannels(a.Channels)
		spatial := ""
		if strings.Contains(strings.ToLower(a.Codec), "atmos") {
			spatial = "DolbyAtmos"
			layout = "atmos"
		}
		res.Streams = append(res.Streams, ProbedStream{
			Index:              idx,
			StreamType:         "Audio",
			Codec:              codec,
			Language:           lang,
			Channels:           a.Channels,
			AudioLayout:        layout,
			ChannelLayout:      layoutFromChannels(a.Channels),
			AudioSpatialFormat: spatial,
			DisplayTitle:       buildAudioDisplayTitle(lang, "", codec, layout),
			IsDefault:          i == 0,
		})
		idx++
	}
	for _, s := range sd.Subtitles {
		lang := s.Language
		if lang == "" {
			lang = "und"
		}
		codec := s.Codec
		if codec == "" {
			codec = "srt"
		}
		res.Streams = append(res.Streams, ProbedStream{
			Index:        idx,
			StreamType:   "Subtitle",
			Codec:        codec,
			Language:     lang,
			DisplayTitle: strings.ToUpper(lang),
		})
		idx++
	}
	if maxDur > 0 {
		res.RuntimeTicks = ticks.FromSeconds(maxDur)
	}
	if len(res.Streams) == 0 {
		return nil
	}
	return res
}

func jsonFlexString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok && raw != nil {
			switch v := raw.(type) {
			case string:
				if s := strings.TrimSpace(v); s != "" {
					return s
				}
			case float64:
				return strconv.FormatFloat(v, 'f', -1, 64)
			}
		}
	}
	return ""
}

func jsonFlexFloat(m map[string]any, keys ...string) float64 {
	s := jsonFlexString(m, keys...)
	if s == "" {
		return 0
	}
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func jsonFlexInt(m map[string]any, keys ...string) int {
	return int(jsonFlexFloat(m, keys...))
}

func probeFromMediaInfoJSON(data []byte) *ProbeResult {
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil || len(root) == 0 {
		return nil
	}
	// Format 1: standard MediaInfo JSON (`{"media": {"track": [...]}}`)
	if mediaObj, ok := root["media"].(map[string]any); ok {
		if tracksRaw, ok := mediaObj["track"].([]any); ok && len(tracksRaw) > 0 {
			res := &ProbeResult{}
			idx := 0
			var maxDur float64
			vCount, aCount := 0, 0
			for _, item := range tracksRaw {
				tr, ok := item.(map[string]any)
				if !ok {
					continue
				}
				tType := strings.ToLower(jsonFlexString(tr, "@type", "type"))
				if dur := jsonFlexFloat(tr, "Duration", "duration"); dur > maxDur {
					maxDur = dur
				}
				switch tType {
				case "general":
					if fmtName := jsonFlexString(tr, "Format", "format"); fmtName != "" {
						res.Container = normalizeProbeContainer(fmtName)
					}
					if sz := int64(jsonFlexFloat(tr, "FileSize", "file_size")); sz > 0 {
						res.Size = sz
					}
					if br := jsonFlexInt(tr, "OverallBitRate", "overall_bit_rate"); br > 0 {
						res.Bitrate = br
					}
				case "video":
					codec := normalizeSidecarCodec(jsonFlexString(tr, "Format", "CodecID", "codec"))
					if codec == "" {
						codec = "h264"
					}
					w := jsonFlexInt(tr, "Width", "width")
					h := jsonFlexInt(tr, "Height", "height")
					bd := jsonFlexInt(tr, "BitDepth", "bit_depth")
					dar := jsonFlexString(tr, "DisplayAspectRatio_String", "DisplayAspectRatio")
					var fps *float64
					if f := jsonFlexFloat(tr, "FrameRate", "frame_rate"); f > 0 {
						fps = &f
					}
					hdrHint := strings.TrimSpace(jsonFlexString(tr, "HDR_Format", "HDR_Format_Commercial", "hdr_format") + " " + jsonFlexString(tr, "HDR_Format_Profile"))
					vr, vrt := normalizeSidecarVideoRange(hdrHint)
					res.Streams = append(res.Streams, ProbedStream{
						Index:            idx,
						StreamType:       "Video",
						Codec:            codec,
						Width:            w,
						Height:           h,
						BitDepth:         bd,
						Profile:          jsonFlexString(tr, "Format_Profile"),
						AverageFrameRate: fps,
						AspectRatio:      detectAspectRatio(dar, w, h),
						VideoRange:       vr,
						VideoRangeType:   vrt,
						Bitrate:          jsonFlexInt(tr, "BitRate", "bit_rate"),
						DisplayTitle:     buildVideoDisplayTitle(h, codec, vr),
						IsDefault:        vCount == 0,
					})
					vCount++
					idx++
				case "audio":
					codec := normalizeSidecarCodec(jsonFlexString(tr, "Format", "CodecID", "codec"))
					if codec == "" {
						codec = "aac"
					}
					ch := jsonFlexInt(tr, "Channels", "channels")
					lang := strings.ToLower(jsonFlexString(tr, "Language", "language"))
					if lang == "" {
						lang = "und"
					}
					commercial := strings.ToLower(jsonFlexString(tr, "Format_Commercial_IfAny", "Format_AdditionalFeatures", "Title"))
					chLayout := layoutFromChannels(ch)
					layout := chLayout
					spatial := ""
					if strings.Contains(commercial, "atmos") {
						layout = "atmos"
						spatial = "DolbyAtmos"
					}
					res.Streams = append(res.Streams, ProbedStream{
						Index:              idx,
						StreamType:         "Audio",
						Codec:              codec,
						Language:           lang,
						Channels:           ch,
						SampleRate:         jsonFlexInt(tr, "SamplingRate", "sample_rate"),
						Bitrate:            jsonFlexInt(tr, "BitRate", "bit_rate"),
						AudioLayout:        layout,
						ChannelLayout:      chLayout,
						AudioSpatialFormat: spatial,
						DisplayTitle:       buildAudioDisplayTitle(lang, "", codec, layout),
						IsDefault:          aCount == 0,
					})
					aCount++
					idx++
				case "text":
					lang := strings.ToLower(jsonFlexString(tr, "Language", "language"))
					if lang == "" {
						lang = "und"
					}
					codec := strings.ToLower(jsonFlexString(tr, "Format", "codec"))
					if codec == "" {
						codec = "srt"
					}
					res.Streams = append(res.Streams, ProbedStream{
						Index:        idx,
						StreamType:   "Subtitle",
						Codec:        codec,
						Language:     lang,
						DisplayTitle: strings.ToUpper(lang),
					})
					idx++
				}
			}
			if maxDur > 0 {
				res.RuntimeTicks = ticks.FromSeconds(maxDur)
			}
			if len(res.Streams) > 0 {
				return res
			}
		}
	}

	// Format 2: flat MoviePilot / Symedia JSON ({duration, width, height, video_codec, audio_codec, video_range, channels, audio_layout})
	dur := jsonFlexFloat(root, "duration", "Duration")
	w := jsonFlexInt(root, "width", "Width")
	h := jsonFlexInt(root, "height", "Height")
	vCodec := normalizeSidecarCodec(jsonFlexString(root, "video_codec", "VideoCodec"))
	aCodec := normalizeSidecarCodec(jsonFlexString(root, "audio_codec", "AudioCodec"))
	vRangeRaw := jsonFlexString(root, "video_range", "VideoRange", "hdr_type")
	ch := jsonFlexInt(root, "channels", "Channels")
	aLayoutRaw := strings.ToLower(jsonFlexString(root, "audio_layout", "AudioLayout"))

	if dur <= 0 && w <= 0 && h <= 0 && vCodec == "" && aCodec == "" {
		return nil
	}
	res := &ProbeResult{}
	if dur > 0 {
		res.RuntimeTicks = ticks.FromSeconds(dur)
	}
	if vCodec == "" {
		vCodec = "h264"
	}
	vr, vrt := normalizeSidecarVideoRange(vRangeRaw)
	res.Streams = append(res.Streams, ProbedStream{
		Index:          0,
		StreamType:     "Video",
		Codec:          vCodec,
		Width:          w,
		Height:         h,
		AspectRatio:    detectAspectRatio("", w, h),
		VideoRange:     vr,
		VideoRangeType: vrt,
		DisplayTitle:   buildVideoDisplayTitle(h, vCodec, vr),
		IsDefault:      true,
	})
	if aCodec == "" {
		aCodec = "aac"
	}
	if ch == 0 {
		ch = 2
	}
	layout := aLayoutRaw
	if layout == "" {
		layout = layoutFromChannels(ch)
	}
	spatial := ""
	if strings.Contains(layout, "atmos") {
		spatial = "DolbyAtmos"
	}
	res.Streams = append(res.Streams, ProbedStream{
		Index:              1,
		StreamType:         "Audio",
		Codec:              aCodec,
		Language:           "und",
		Channels:           ch,
		AudioLayout:        layout,
		ChannelLayout:      layoutFromChannels(ch),
		AudioSpatialFormat: spatial,
		DisplayTitle:       buildAudioDisplayTitle("und", "", aCodec, layout),
		IsDefault:          true,
	})
	return res
}
