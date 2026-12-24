package session

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/auth"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	defaultPlayedThreshold     = 0.90
	progressPersistWindow      = 15 * time.Second
	maxSessions                = 2048
	maxPlayQueueItems          = 1000
	sessionStaleTTL            = 24 * time.Hour
	defaultActivityLogCooldown = 30 * time.Second
	maxActivityLogThrottleKeys = 4096
)

// ErrItemAccessDenied is returned when a playback report references a missing or unauthorized item.
var ErrItemAccessDenied = errors.New("session: item not found or access denied")

// QueueItem represents an entry in a client's reported NowPlayingQueue.
type QueueItem struct {
	Id             string `json:"Id"`
	PlaylistItemId string `json:"PlaylistItemId,omitempty"`
}

type PlaybackStartRequest struct {
	ItemId              string           `json:"ItemId"`
	Item                *dto.BaseItemDto `json:"Item,omitempty"`
	MediaSourceId       string           `json:"MediaSourceId"`
	PlaySessionId       string           `json:"PlaySessionId"`
	PlayMethod          string           `json:"PlayMethod"`
	PositionTicks       int64            `json:"PositionTicks"`
	CanSeek             bool             `json:"CanSeek"`
	IsPaused            bool             `json:"IsPaused"`
	IsMuted             bool             `json:"IsMuted"`
	VolumeLevel         int              `json:"VolumeLevel"`
	AudioStreamIndex    *int             `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int             `json:"SubtitleStreamIndex"`
	RepeatMode          string           `json:"RepeatMode"`
	QueueItemIds        []string         `json:"QueueItemIds,omitempty"`
	NowPlayingQueue     []QueueItem      `json:"NowPlayingQueue,omitempty"`
}

type PlaybackProgressRequest struct {
	ItemId              string      `json:"ItemId"`
	MediaSourceId       string      `json:"MediaSourceId"`
	PlaySessionId       string      `json:"PlaySessionId"`
	PlayMethod          string      `json:"PlayMethod"`
	PositionTicks       int64       `json:"PositionTicks"`
	CanSeek             bool        `json:"CanSeek"`
	IsPaused            bool        `json:"IsPaused"`
	IsMuted             bool        `json:"IsMuted"`
	VolumeLevel         int         `json:"VolumeLevel"`
	AudioStreamIndex    *int        `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int        `json:"SubtitleStreamIndex"`
	RepeatMode          string      `json:"RepeatMode"`
	EventName           string      `json:"EventName"`
	QueueItemIds        []string    `json:"QueueItemIds,omitempty"`
	NowPlayingQueue     []QueueItem `json:"NowPlayingQueue,omitempty"`
}

type PlaybackStoppedRequest struct {
	ItemId              string `json:"ItemId"`
	MediaSourceId       string `json:"MediaSourceId"`
	PlaySessionId       string `json:"PlaySessionId"`
	PositionTicks       int64  `json:"PositionTicks"`
	RuntimeTicks        int64  `json:"RuntimeTicks,omitempty"`
	AudioStreamIndex    *int   `json:"AudioStreamIndex,omitempty"`
	SubtitleStreamIndex *int   `json:"SubtitleStreamIndex,omitempty"`
}

type CapabilitiesRequest struct {
	PlayableMediaTypes    []string `json:"PlayableMediaTypes"`
	SupportedCommands     []string `json:"SupportedCommands"`
	SupportsRemoteControl bool     `json:"SupportsRemoteControl"`
}

type PlaybackEventPayload struct {
	SessionId     string `json:"SessionId"`
	UserId        string `json:"UserId"`
	UserName      string `json:"UserName"`
	DeviceId      string `json:"DeviceId"`
	ItemId        string `json:"ItemId"`
	MediaSourceId string `json:"MediaSourceId,omitempty"`
	PlaySessionId string `json:"PlaySessionId,omitempty"`
	PositionTicks int64  `json:"PositionTicks"`
	RuntimeTicks  int64  `json:"RuntimeTicks,omitempty"`
	IsPaused      bool   `json:"IsPaused,omitempty"`
	Played        bool   `json:"Played,omitempty"`
}

type UserDataChangedEntry struct {
	ItemId                string     `json:"ItemId"`
	PlaybackPositionTicks int64      `json:"PlaybackPositionTicks"`
	PlayCount             int        `json:"PlayCount"`
	IsFavorite            bool       `json:"IsFavorite"`
	Played                bool       `json:"Played"`
	LastPlayedDate        *time.Time `json:"LastPlayedDate,omitempty"`
}

type UserDataChangedPayload struct {
	UserId       string                 `json:"UserId"`
	ChangeReason string                 `json:"ChangeReason,omitempty"`
	UserDataList []UserDataChangedEntry `json:"UserDataList"`
}

const (
	minRecordedPlaybackSeconds = 5
	maxRecordedPlaybackSeconds = 24 * 60 * 60
)

type sessionEntry struct {
	info              dto.SessionInfo
	lastPersistAt     time.Time
	lastPausedState   bool
	playSessionID     string
	playQueueIDs      []string
	playbackStartedAt time.Time
	playMethod        string
}

type activityThrottleKey struct {
	userID    string
	itemID    string
	eventType string
}

// Manager maintains active client sessions in memory and bridges playback progress to SQLite and EventBus.
type Manager struct {
	repo    *sqlite.UserRepo
	libRepo *sqlite.LibraryRepo
	cfg     *config.Config
	bus     *eventbus.Bus

	mu                      sync.RWMutex
	sessions                map[string]*sessionEntry // keyed by SessionInfo.Id
	itemAccessChecker       func(ctx context.Context, user *sqlite.UserRecord, itemID string) bool
	playbackHistoryRecorder func(ctx context.Context, rec sqlite.PlaybackHistoryRecord)
	transcodingInfoProvider func(deviceID, playSessionID string) *dto.TranscodingInfo
	activityLogCooldown     time.Duration
	activityLogThrottle     map[activityThrottleKey]time.Time
}

func NewManager(repo *sqlite.UserRepo, cfg *config.Config, bus *eventbus.Bus) *Manager {
	var libRepo *sqlite.LibraryRepo
	if repo != nil && repo.Store() != nil {
		libRepo = sqlite.NewLibraryRepo(repo.Store())
	}
	return &Manager{
		repo:                repo,
		libRepo:             libRepo,
		cfg:                 cfg,
		bus:                 bus,
		sessions:            make(map[string]*sessionEntry),
		activityLogCooldown: defaultActivityLogCooldown,
		activityLogThrottle: make(map[activityThrottleKey]time.Time),
	}
}

// SetLibraryRepo overrides the library repository used to hydrate NowPlayingItem metadata.
func (m *Manager) SetLibraryRepo(libRepo *sqlite.LibraryRepo) {
	m.mu.Lock()
	m.libRepo = libRepo
	m.mu.Unlock()
}

// SetItemAccessChecker configures an optional RBAC callback verified on playback start/progress/stopped.
func (m *Manager) SetItemAccessChecker(fn func(ctx context.Context, user *sqlite.UserRecord, itemID string) bool) {
	m.mu.Lock()
	m.itemAccessChecker = fn
	m.mu.Unlock()
}

// SetPlaybackHistoryRecorder configures a callback invoked when a playback session stops after >= 5s.
func (m *Manager) SetPlaybackHistoryRecorder(fn func(ctx context.Context, rec sqlite.PlaybackHistoryRecord)) {
	m.mu.Lock()
	m.playbackHistoryRecorder = fn
	m.mu.Unlock()
}

// SetTranscodingInfoProvider configures a callback used to populate live TranscodingInfo on active sessions.
func (m *Manager) SetTranscodingInfoProvider(fn func(deviceID, playSessionID string) *dto.TranscodingInfo) {
	m.mu.Lock()
	m.transcodingInfoProvider = fn
	m.mu.Unlock()
}

// SetSessionRemoteEndPoint records the remote client IP on an existing session.
func (m *Manager) SetSessionRemoteEndPoint(sessionID, ip string) {
	ip = strings.TrimSpace(ip)
	if m == nil || sessionID == "" || ip == "" {
		return
	}
	m.mu.Lock()
	if entry, ok := m.sessions[sessionID]; ok {
		entry.info.RemoteEndPoint = ip
	}
	m.mu.Unlock()
}

func extractNormalizedQueueIDs(queueItemIDs []string, nowPlayingQueue []QueueItem) []string {
	total := len(queueItemIDs) + len(nowPlayingQueue)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	seen := make(map[string]struct{}, total)
	add := func(raw string) {
		if len(out) >= maxPlayQueueItems {
			return
		}
		norm := guid.Normalize(raw)
		if norm == "" {
			return
		}
		if _, dup := seen[norm]; dup {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	for _, id := range queueItemIDs {
		add(id)
	}
	for _, qi := range nowPlayingQueue {
		add(qi.Id)
	}
	return out
}

func (m *Manager) checkItemAccess(ctx context.Context, user *sqlite.UserRecord, itemID string) error {
	if itemID == "" {
		return nil
	}
	m.mu.RLock()
	checker := m.itemAccessChecker
	libRepo := m.libRepo
	m.mu.RUnlock()

	if checker != nil {
		if !checker(ctx, user, itemID) {
			return ErrItemAccessDenied
		}
	}
	if libRepo != nil {
		rec, err := libRepo.GetItemRecordByID(ctx, itemID)
		if err != nil || rec == nil {
			return ErrItemAccessDenied
		}
		if user != nil && strings.EqualFold(rec.Type, "Playlist") {
			if !libRepo.CanUserViewPlaylist(ctx, user.ID, user.IsAdmin || user.Policy.IsAdministrator, rec) {
				return ErrItemAccessDenied
			}
		}
	}
	return nil
}

// HasUserRepo reports whether the session manager is backed by a SQLite UserRepo.
func (m *Manager) HasUserRepo() bool {
	return m != nil && m.repo != nil
}

// GetUserByID loads the latest user record from the underlying SQLite UserRepo.
func (m *Manager) GetUserByID(ctx context.Context, userID string) (*sqlite.UserRecord, error) {
	if m == nil || m.repo == nil {
		return nil, sqlite.ErrNotFound
	}
	norm := guid.Normalize(userID)
	u, err := m.repo.GetUserByID(ctx, userID)
	if (err != nil || u == nil) && norm != "" && norm != userID {
		u, err = m.repo.GetUserByID(ctx, norm)
	}
	return u, err
}

// CanUserIDAccessItem reports whether userID is active and permitted to access itemID.
func (m *Manager) CanUserIDAccessItem(ctx context.Context, userID, itemID string) bool {
	if m == nil {
		return false
	}
	normItemID := guid.Normalize(itemID)
	if normItemID == "" {
		return true
	}
	normUserID := guid.Normalize(userID)
	if normUserID == "" {
		return false
	}
	var user *sqlite.UserRecord
	if m.repo != nil {
		u, err := m.GetUserByID(ctx, userID)
		if err != nil || u == nil || u.IsDisabled || u.Policy.IsDisabled {
			return false
		}
		user = u
	}
	if err := m.checkItemAccess(ctx, user, normItemID); err != nil {
		return false
	}
	m.mu.RLock()
	checker := m.itemAccessChecker
	libRepo := m.libRepo
	m.mu.RUnlock()
	if checker == nil && libRepo != nil && user != nil && !user.IsAdmin && !user.Policy.IsAdministrator {
		rec, err := libRepo.GetItemRecordByID(ctx, normItemID)
		if err != nil || rec == nil {
			return false
		}
		if strings.EqualFold(rec.Type, "Playlist") && !libRepo.CanUserViewPlaylist(ctx, user.ID, false, rec) {
			return false
		}
		if !UserCanAccessLibrary(ctx, libRepo, user, rec.LibraryID) {
			return false
		}
		blocked, err := libRepo.IsItemBlockedByPolicy(ctx, rec, user.Policy)
		if err != nil || blocked {
			return false
		}
	}
	return true
}

func (m *Manager) shouldRecordActivityLog(userID, itemID, eventType string, now time.Time) bool {
	key := activityThrottleKey{
		userID:    guid.Normalize(userID),
		itemID:    guid.Normalize(itemID),
		eventType: eventType,
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	cooldown := m.activityLogCooldown
	if cooldown <= 0 {
		cooldown = defaultActivityLogCooldown
	}
	if m.activityLogThrottle == nil {
		m.activityLogThrottle = make(map[activityThrottleKey]time.Time)
	}
	if last, ok := m.activityLogThrottle[key]; ok && now.Sub(last) < cooldown {
		return false
	}
	if len(m.activityLogThrottle) >= maxActivityLogThrottleKeys {
		for k, ts := range m.activityLogThrottle {
			if now.Sub(ts) >= cooldown {
				delete(m.activityLogThrottle, k)
			}
		}
		if len(m.activityLogThrottle) >= maxActivityLogThrottleKeys {
			m.activityLogThrottle = make(map[activityThrottleKey]time.Time)
		}
	}
	m.activityLogThrottle[key] = now
	return true
}

func (m *Manager) serverID() string {
	if m == nil || m.cfg == nil {
		return ""
	}
	return m.cfg.Snapshot().ServerID
}

func (m *Manager) playedThreshold() float64 {
	if m == nil || m.cfg == nil {
		return defaultPlayedThreshold
	}
	threshold := m.cfg.Snapshot().PlayedThreshold
	if threshold <= 0 || threshold > 1 {
		return defaultPlayedThreshold
	}
	return threshold
}

func (m *Manager) hasLibraryRepo() bool {
	m.mu.RLock()
	has := m.libRepo != nil
	m.mu.RUnlock()
	return has
}

func (m *Manager) touchSessionLocked(user *sqlite.UserRecord, client auth.ClientInfo, now time.Time) *sessionEntry {
	deviceID := client.DeviceID
	if deviceID == "" {
		deviceID = "default-device"
	}
	sid := auth.SessionID(user.ID, deviceID)

	entry, ok := m.sessions[sid]
	if !ok {
		m.pruneSessionsLocked(now)
		entry = &sessionEntry{
			info: dto.SessionInfo{
				Id:                 sid,
				ServerId:           m.serverID(),
				UserId:             user.ID,
				UserName:           user.Name,
				Client:             fallback(client.Client, "Ambra Client"),
				DeviceName:         fallback(client.Device, "Unknown Device"),
				DeviceId:           deviceID,
				ApplicationVersion: fallback(client.Version, "1.0.0"),
				LastActivityDate:   now,
				PlayState: dto.PlayerStateInfo{
					RepeatMode: "RepeatNone",
				},
				PlayableMediaTypes: []string{},
				SupportedCommands:  []string{},
			},
		}
		m.sessions[sid] = entry
	} else {
		entry.info.LastActivityDate = now
		entry.info.UserName = user.Name
		if client.Client != "" {
			entry.info.Client = client.Client
		}
		if client.Device != "" {
			entry.info.DeviceName = client.Device
		}
		if client.Version != "" {
			entry.info.ApplicationVersion = client.Version
		}
	}
	return entry
}

func (m *Manager) pruneSessionsLocked(now time.Time) {
	for sid, entry := range m.sessions {
		if now.Sub(entry.info.LastActivityDate) > sessionStaleTTL {
			delete(m.sessions, sid)
		}
	}
	for len(m.sessions) >= maxSessions {
		var oldestID string
		var oldestTime time.Time
		for sid, entry := range m.sessions {
			if oldestID == "" || entry.info.LastActivityDate.Before(oldestTime) {
				oldestID = sid
				oldestTime = entry.info.LastActivityDate
			}
		}
		if oldestID == "" {
			break
		}
		delete(m.sessions, oldestID)
	}
}

func (m *Manager) TouchSession(user *sqlite.UserRecord, client auth.ClientInfo) dto.SessionInfo {
	if user == nil {
		return dto.SessionInfo{}
	}
	now := time.Now().UTC()

	m.mu.Lock()
	entry := m.touchSessionLocked(user, client, now)
	out := cloneSession(entry.info)
	m.mu.Unlock()
	return out
}

func (m *Manager) UpdateCapabilities(user *sqlite.UserRecord, client auth.ClientInfo, req CapabilitiesRequest) {
	if user == nil {
		return
	}
	now := time.Now().UTC()

	m.mu.Lock()
	entry := m.touchSessionLocked(user, client, now)
	entry.info.SupportsRemoteControl = req.SupportsRemoteControl
	if req.PlayableMediaTypes != nil {
		entry.info.PlayableMediaTypes = append([]string(nil), req.PlayableMediaTypes...)
	}
	if req.SupportedCommands != nil {
		entry.info.SupportedCommands = append([]string(nil), req.SupportedCommands...)
	}
	entry.info.LastActivityDate = now
	m.mu.Unlock()

	m.publish(context.Background(), eventbus.EventSessionUpdated, nil)
}

// UserCanAccessLibrary checks whether user may access libraryID, enforcing both
// folder ACLs and LiveTV DVR library restrictions (!EnableLiveTvAccess denies
// libraries with CollectionType=="livetv" even when EnableAllFolders is true).
func UserCanAccessLibrary(ctx context.Context, libRepo *sqlite.LibraryRepo, user *sqlite.UserRecord, libraryID string) bool {
	if user == nil || user.IsAdmin || user.Policy.IsAdministrator {
		return true
	}
	normLib := guid.Normalize(libraryID)
	if normLib == "" || normLib == "collections" || normLib == "playlists" {
		return true
	}
	if !user.Policy.EnableLiveTvAccess && libRepo != nil {
		lib, err := libRepo.GetLibrary(ctx, libraryID)
		if (err != nil || lib == nil) && normLib != libraryID {
			lib, err = libRepo.GetLibrary(ctx, normLib)
		}
		if err == nil && lib != nil && strings.EqualFold(lib.CollectionType, "livetv") {
			return false
		}
	}
	if user.Policy.EnableAllFolders {
		return true
	}
	for _, allowed := range user.Policy.EnabledFolders {
		if guid.Normalize(allowed) == normLib {
			return true
		}
	}
	return false
}

func (m *Manager) hydrateNowPlayingItem(ctx context.Context, user *sqlite.UserRecord, dst *dto.BaseItemDto, itemID string) {
	if dst == nil || itemID == "" {
		return
	}
	m.mu.RLock()
	libRepo := m.libRepo
	m.mu.RUnlock()
	if libRepo == nil {
		return
	}
	rec, err := libRepo.GetItemRecordByID(ctx, itemID)
	if err != nil || rec == nil {
		return
	}
	if user != nil && !user.IsAdmin && !user.Policy.IsAdministrator {
		if strings.EqualFold(rec.Type, "Playlist") && !libRepo.CanUserViewPlaylist(ctx, user.ID, false, rec) {
			return
		}
		if !UserCanAccessLibrary(ctx, libRepo, user, rec.LibraryID) {
			return
		}
		blocked, err := libRepo.IsItemBlockedByPolicy(ctx, rec, user.Policy)
		if err != nil || blocked {
			return
		}
	}
	if dst.Name == "" {
		dst.Name = rec.Name
	}
	if dst.Type == "" {
		dst.Type = rec.Type
	}
	if dst.MediaType == "" {
		dst.MediaType = rec.MediaType
	}
	if dst.SeriesName == "" {
		dst.SeriesName = rec.Extra.SeriesName
	}
	if dst.SeriesId == "" {
		dst.SeriesId = rec.SeriesID
	}
	if dst.SeasonId == "" {
		dst.SeasonId = rec.SeasonID
	}
	if dst.RunTimeTicks == nil && rec.RuntimeTicks != nil {
		rt := *rec.RuntimeTicks
		dst.RunTimeTicks = &rt
	}
	if dst.ProductionYear == nil && rec.ProductionYear != nil {
		yr := *rec.ProductionYear
		dst.ProductionYear = &yr
	}
	if dst.IndexNumber == nil && rec.IndexNumber != nil {
		idx := *rec.IndexNumber
		dst.IndexNumber = &idx
	}
	if dst.ParentIndexNumber == nil && rec.ParentIndexNumber != nil {
		pidx := *rec.ParentIndexNumber
		dst.ParentIndexNumber = &pidx
	}
	if dst.Container == "" {
		dst.Container = rec.Container
	}
}

func (m *Manager) ReportPlaybackStart(ctx context.Context, user *sqlite.UserRecord, client auth.ClientInfo, req PlaybackStartRequest) error {
	if user == nil {
		return nil
	}
	itemID := guid.Normalize(req.ItemId)
	if itemID == "" && req.Item != nil {
		itemID = guid.Normalize(req.Item.Id)
	}
	if err := m.checkItemAccess(ctx, user, itemID); err != nil {
		return err
	}
	now := time.Now().UTC()

	var nowPlaying *dto.BaseItemDto
	if m.hasLibraryRepo() {
		if itemID != "" {
			// Always construct NowPlayingItem from authoritative server metadata instead of trusting client req.Item.
			nowPlaying = &dto.BaseItemDto{
				Id:       itemID,
				ServerId: m.serverID(),
			}
			m.hydrateNowPlayingItem(ctx, user, nowPlaying, itemID)
		}
	} else if req.Item != nil {
		itemCopy := cloneBaseItemDto(req.Item)
		if itemCopy.Id == "" {
			itemCopy.Id = itemID
		} else if itemID == "" {
			itemID = guid.Normalize(itemCopy.Id)
		}
		if itemCopy.ServerId == "" {
			itemCopy.ServerId = m.serverID()
		}
		nowPlaying = itemCopy
	} else if itemID != "" {
		nowPlaying = &dto.BaseItemDto{
			Id:       itemID,
			ServerId: m.serverID(),
		}
	}

	var runtimeTicks int64
	if nowPlaying != nil && nowPlaying.RunTimeTicks != nil {
		runtimeTicks = *nowPlaying.RunTimeTicks
	}

	queueIDs := extractNormalizedQueueIDs(req.QueueItemIds, req.NowPlayingQueue)
	if len(queueIDs) == 0 && itemID != "" {
		queueIDs = []string{itemID}
	}

	m.mu.Lock()
	entry := m.touchSessionLocked(user, client, now)
	sessionID := entry.info.Id
	deviceID := entry.info.DeviceId
	entry.info.LastActivityDate = now
	entry.playSessionID = req.PlaySessionId
	entry.lastPausedState = req.IsPaused
	entry.lastPersistAt = now
	entry.playQueueIDs = queueIDs
	entry.playbackStartedAt = now
	entry.playMethod = req.PlayMethod
	if nowPlaying != nil {
		entry.info.NowPlayingItem = nowPlaying
	}

	repeatMode := req.RepeatMode
	if repeatMode == "" {
		repeatMode = "RepeatNone"
	}
	entry.info.PlayState = dto.PlayerStateInfo{
		PositionTicks:       req.PositionTicks,
		CanSeek:             req.CanSeek,
		IsPaused:            req.IsPaused,
		IsMuted:             req.IsMuted,
		VolumeLevel:         req.VolumeLevel,
		AudioStreamIndex:    req.AudioStreamIndex,
		SubtitleStreamIndex: req.SubtitleStreamIndex,
		MediaSourceId:       req.MediaSourceId,
		PlayMethod:          req.PlayMethod,
		RepeatMode:          repeatMode,
	}
	m.mu.Unlock()

	if m.repo != nil && itemID != "" && m.shouldRecordActivityLog(user.ID, itemID, "VideoPlayback", now) {
		if err := m.repo.CreateActivityLog(ctx, &sqlite.ActivityLogRecord{
			Name:     user.Name + " started playing",
			Type:     "VideoPlayback",
			ItemID:   itemID,
			UserID:   user.ID,
			Severity: "Info",
		}); err != nil {
			slog.Warn("session: failed to record playback start activity log", "user_id", user.ID, "item_id", itemID, "err", err)
		}
	}

	m.publish(ctx, eventbus.EventPlaybackStart, PlaybackEventPayload{
		SessionId:     sessionID,
		UserId:        user.ID,
		UserName:      user.Name,
		DeviceId:      deviceID,
		ItemId:        itemID,
		MediaSourceId: req.MediaSourceId,
		PlaySessionId: req.PlaySessionId,
		PositionTicks: req.PositionTicks,
		RuntimeTicks:  runtimeTicks,
		IsPaused:      req.IsPaused,
	})
	m.publish(ctx, eventbus.EventSessionUpdated, nil)
	return nil
}

func (m *Manager) ReportPlaybackProgress(ctx context.Context, user *sqlite.UserRecord, client auth.ClientInfo, req PlaybackProgressRequest) error {
	if user == nil {
		return nil
	}
	deviceIDForLookup := client.DeviceID
	if deviceIDForLookup == "" {
		deviceIDForLookup = "default-device"
	}
	sidForLookup := auth.SessionID(user.ID, deviceIDForLookup)
	itemID := guid.Normalize(req.ItemId)
	needHydrate := false
	m.mu.RLock()
	existing, hasExisting := m.sessions[sidForLookup]
	if itemID == "" {
		if hasExisting && existing.info.NowPlayingItem != nil {
			itemID = guid.Normalize(existing.info.NowPlayingItem.Id)
		}
	}
	if itemID != "" {
		if !hasExisting || existing.info.NowPlayingItem == nil || guid.Normalize(existing.info.NowPlayingItem.Id) != itemID {
			needHydrate = true
		}
	}
	m.mu.RUnlock()
	if err := m.checkItemAccess(ctx, user, itemID); err != nil {
		return err
	}

	var hydratedNowPlaying *dto.BaseItemDto
	if needHydrate {
		hydratedNowPlaying = &dto.BaseItemDto{
			Id:       itemID,
			ServerId: m.serverID(),
		}
		m.hydrateNowPlayingItem(ctx, user, hydratedNowPlaying, itemID)
	}
	now := time.Now().UTC()
	reportedQueue := extractNormalizedQueueIDs(req.QueueItemIds, req.NowPlayingQueue)

	shouldPersist := false
	var runtimeTicks int64
	m.mu.Lock()
	entry := m.touchSessionLocked(user, client, now)
	sessionID := entry.info.Id
	deviceID := entry.info.DeviceId
	entry.info.LastActivityDate = now
	if req.PlaySessionId != "" {
		entry.playSessionID = req.PlaySessionId
	}
	prevItemID := ""
	if entry.info.NowPlayingItem != nil {
		prevItemID = guid.Normalize(entry.info.NowPlayingItem.Id)
	}
	itemChanged := itemID != "" && itemID != prevItemID
	if itemChanged {
		if hydratedNowPlaying != nil {
			entry.info.NowPlayingItem = hydratedNowPlaying
		} else {
			entry.info.NowPlayingItem = &dto.BaseItemDto{
				Id:       itemID,
				ServerId: m.serverID(),
			}
		}
	}
	if itemID == "" && entry.info.NowPlayingItem != nil {
		itemID = guid.Normalize(entry.info.NowPlayingItem.Id)
	}
	if entry.playbackStartedAt.IsZero() || itemChanged {
		entry.playbackStartedAt = now
	}
	if len(reportedQueue) > 0 {
		entry.playQueueIDs = reportedQueue
	} else if len(entry.playQueueIDs) == 0 && itemID != "" {
		entry.playQueueIDs = []string{itemID}
	}
	if entry.info.NowPlayingItem != nil && entry.info.NowPlayingItem.RunTimeTicks != nil {
		runtimeTicks = *entry.info.NowPlayingItem.RunTimeTicks
	}

	pauseChanged := entry.lastPausedState != req.IsPaused
	entry.lastPausedState = req.IsPaused
	audioChanged := req.AudioStreamIndex != nil && (entry.info.PlayState.AudioStreamIndex == nil || *entry.info.PlayState.AudioStreamIndex != *req.AudioStreamIndex)
	subChanged := req.SubtitleStreamIndex != nil && (entry.info.PlayState.SubtitleStreamIndex == nil || *entry.info.PlayState.SubtitleStreamIndex != *req.SubtitleStreamIndex)
	trackEvent := req.EventName == "AudioTrackChange" || req.EventName == "SubtitleTrackChange"
	if pauseChanged || audioChanged || subChanged || trackEvent || now.Sub(entry.lastPersistAt) >= progressPersistWindow {
		shouldPersist = true
		entry.lastPersistAt = now
	}

	entry.info.PlayState.PositionTicks = req.PositionTicks
	entry.info.PlayState.CanSeek = req.CanSeek
	entry.info.PlayState.IsPaused = req.IsPaused
	entry.info.PlayState.IsMuted = req.IsMuted
	if req.VolumeLevel > 0 {
		entry.info.PlayState.VolumeLevel = req.VolumeLevel
	}
	if req.AudioStreamIndex != nil {
		entry.info.PlayState.AudioStreamIndex = req.AudioStreamIndex
	}
	if req.SubtitleStreamIndex != nil {
		entry.info.PlayState.SubtitleStreamIndex = req.SubtitleStreamIndex
	}
	if req.MediaSourceId != "" {
		entry.info.PlayState.MediaSourceId = req.MediaSourceId
	}
	if req.PlayMethod != "" {
		entry.info.PlayState.PlayMethod = req.PlayMethod
		entry.playMethod = req.PlayMethod
	}
	if req.RepeatMode != "" {
		entry.info.PlayState.RepeatMode = req.RepeatMode
	}
	m.mu.Unlock()

	if shouldPersist && m.repo != nil && itemID != "" {
		pos := req.PositionTicks
		if pos < 0 {
			pos = 0
		}
		ud, err := m.repo.UpsertPlaybackProgress(ctx, user.ID, itemID, pos, false, req.AudioStreamIndex, req.SubtitleStreamIndex)
		if err != nil {
			slog.Warn("session: failed to persist playback progress", "user_id", user.ID, "item_id", itemID, "err", err)
		} else if ud != nil {
			m.publishUserDataChanged(ctx, user.ID, ud, "PlaybackProgress")
		}
	}

	m.publish(ctx, eventbus.EventPlaybackProgress, PlaybackEventPayload{
		SessionId:     sessionID,
		UserId:        user.ID,
		UserName:      user.Name,
		DeviceId:      deviceID,
		ItemId:        itemID,
		MediaSourceId: req.MediaSourceId,
		PlaySessionId: req.PlaySessionId,
		PositionTicks: req.PositionTicks,
		RuntimeTicks:  runtimeTicks,
		IsPaused:      req.IsPaused,
	})
	m.publish(ctx, eventbus.EventSessionUpdated, nil)
	return nil
}

func (m *Manager) ReportPlaybackStopped(ctx context.Context, user *sqlite.UserRecord, client auth.ClientInfo, req PlaybackStoppedRequest) error {
	if user == nil {
		return nil
	}
	itemID := guid.Normalize(req.ItemId)
	if itemID == "" {
		deviceID := client.DeviceID
		if deviceID == "" {
			deviceID = "default-device"
		}
		sid := auth.SessionID(user.ID, deviceID)
		m.mu.RLock()
		if existing, ok := m.sessions[sid]; ok && existing.info.NowPlayingItem != nil {
			itemID = guid.Normalize(existing.info.NowPlayingItem.Id)
		}
		m.mu.RUnlock()
	}
	if err := m.checkItemAccess(ctx, user, itemID); err != nil {
		return err
	}
	now := time.Now().UTC()

	var audioIdx, subIdx *int
	var nowPlayingRuntime int64
	var additionalUsers []dto.SessionUserInfo
	var (
		startedAt   time.Time
		playMethod  string
		itemName    string
		itemType    string
		clientName  string
		deviceName  string
		remoteIP    string
		historyRecs func(ctx context.Context, rec sqlite.PlaybackHistoryRecord)
	)

	m.mu.Lock()
	historyRecs = m.playbackHistoryRecorder
	entry := m.touchSessionLocked(user, client, now)
	sessionID := entry.info.Id
	deviceID := entry.info.DeviceId
	clientName = entry.info.Client
	deviceName = entry.info.DeviceName
	remoteIP = entry.info.RemoteEndPoint
	startedAt = entry.playbackStartedAt
	playMethod = entry.playMethod
	if playMethod == "" {
		playMethod = entry.info.PlayState.PlayMethod
	}
	entry.info.LastActivityDate = now
	if len(entry.info.AdditionalUsers) > 0 {
		additionalUsers = append([]dto.SessionUserInfo(nil), entry.info.AdditionalUsers...)
	}
	if entry.info.NowPlayingItem != nil {
		nowPlayingID := guid.Normalize(entry.info.NowPlayingItem.Id)
		if itemID == "" {
			itemID = nowPlayingID
		}
		if itemID == "" || nowPlayingID == itemID {
			if entry.info.NowPlayingItem.RunTimeTicks != nil {
				nowPlayingRuntime = *entry.info.NowPlayingItem.RunTimeTicks
			}
			itemName = entry.info.NowPlayingItem.Name
			itemType = entry.info.NowPlayingItem.Type
		}
	}
	audioIdx = entry.info.PlayState.AudioStreamIndex
	if req.AudioStreamIndex != nil {
		audioIdx = req.AudioStreamIndex
	}
	subIdx = entry.info.PlayState.SubtitleStreamIndex
	if req.SubtitleStreamIndex != nil {
		subIdx = req.SubtitleStreamIndex
	}

	entry.info.NowPlayingItem = nil
	entry.info.PlayState = dto.PlayerStateInfo{
		RepeatMode: "RepeatNone",
	}
	entry.playSessionID = ""
	entry.playQueueIDs = nil
	entry.playbackStartedAt = time.Time{}
	entry.playMethod = ""
	m.mu.Unlock()

	if historyRecs != nil && itemID != "" && !startedAt.IsZero() {
		durSec := int64(now.Sub(startedAt).Seconds())
		if durSec > maxRecordedPlaybackSeconds {
			durSec = maxRecordedPlaybackSeconds
		}
		if durSec >= minRecordedPlaybackSeconds {
			if strings.TrimSpace(playMethod) == "" {
				playMethod = "DirectPlay"
			}
			historyRecs(ctx, sqlite.PlaybackHistoryRecord{
				UserID:          user.ID,
				UserName:        user.Name,
				ItemID:          itemID,
				ItemName:        itemName,
				ItemType:        itemType,
				PlayMethod:      playMethod,
				ClientName:      clientName,
				DeviceName:      deviceName,
				RemoteIP:        remoteIP,
				DurationSeconds: durSec,
				StartedAt:       startedAt.Unix(),
				EndedAt:         now.Unix(),
			})
		}
	}

	// Prefer authoritative DB runtime_ticks when available instead of trusting client-supplied req.RuntimeTicks.
	var runtimeTicks int64
	if m.repo != nil && itemID != "" {
		if rt, err := m.repo.GetItemRuntimeTicks(ctx, itemID); err == nil && rt > 0 {
			runtimeTicks = rt
		}
	}
	if runtimeTicks <= 0 && nowPlayingRuntime > 0 {
		runtimeTicks = nowPlayingRuntime
	}
	if runtimeTicks <= 0 && req.RuntimeTicks > 0 {
		runtimeTicks = req.RuntimeTicks
	}

	threshold := m.playedThreshold()

	pos := req.PositionTicks
	if pos < 0 {
		pos = 0
	}
	markPlayed := false
	if runtimeTicks > 0 && float64(pos)/float64(runtimeTicks) >= threshold {
		markPlayed = true
		pos = 0
	}

	var updatedData *sqlite.UserItemDataRecord
	if m.repo != nil && itemID != "" {
		ud, err := m.repo.UpsertPlaybackProgress(ctx, user.ID, itemID, pos, markPlayed, audioIdx, subIdx)
		if err != nil {
			slog.Warn("session: failed to persist playback stop progress", "user_id", user.ID, "item_id", itemID, "err", err)
		} else if ud != nil {
			updatedData = ud
		}
		if m.shouldRecordActivityLog(user.ID, itemID, "VideoPlaybackStopped", now) {
			if err := m.repo.CreateActivityLog(ctx, &sqlite.ActivityLogRecord{
				Name:     user.Name + " stopped playing",
				Type:     "VideoPlaybackStopped",
				ItemID:   itemID,
				UserID:   user.ID,
				Severity: "Info",
			}); err != nil {
				slog.Warn("session: failed to record playback stop activity log", "user_id", user.ID, "item_id", itemID, "err", err)
			}
		}
		if markPlayed && len(additionalUsers) > 0 {
			for _, au := range additionalUsers {
				if guid.Normalize(au.UserId) == "" || guid.Normalize(au.UserId) == guid.Normalize(user.ID) {
					continue
				}
				coUser, uErr := m.repo.GetUserByID(ctx, au.UserId)
				if uErr != nil || coUser == nil || coUser.IsDisabled || coUser.Policy.IsDisabled {
					continue
				}
				if err := m.checkItemAccess(ctx, coUser, itemID); err != nil {
					continue
				}
				if coUD, pErr := m.repo.UpsertPlaybackProgress(ctx, coUser.ID, itemID, 0, true, nil, nil); pErr == nil && coUD != nil {
					m.publishUserDataChanged(ctx, coUser.ID, coUD, "PlaybackStopped")
				}
			}
		}
	}

	if updatedData != nil {
		m.publishUserDataChanged(ctx, user.ID, updatedData, "PlaybackStopped")
	} else if itemID != "" {
		m.publish(ctx, eventbus.EventUserDataChanged, UserDataChangedPayload{
			UserId:       user.ID,
			ChangeReason: "PlaybackStopped",
			UserDataList: []UserDataChangedEntry{
				{
					ItemId:                itemID,
					PlaybackPositionTicks: pos,
					Played:                markPlayed,
				},
			},
		})
	}

	m.publish(ctx, eventbus.EventPlaybackStop, PlaybackEventPayload{
		SessionId:     sessionID,
		UserId:        user.ID,
		UserName:      user.Name,
		DeviceId:      deviceID,
		ItemId:        itemID,
		MediaSourceId: req.MediaSourceId,
		PlaySessionId: req.PlaySessionId,
		PositionTicks: pos,
		RuntimeTicks:  runtimeTicks,
		IsPaused:      false,
		Played:        markPlayed,
	})
	m.publish(ctx, eventbus.EventSessionUpdated, nil)
	return nil
}

func (m *Manager) ListSessions() []dto.SessionInfo {
	type sessionSnapshot struct {
		info          dto.SessionInfo
		playSessionID string
	}
	m.mu.RLock()
	provider := m.transcodingInfoProvider
	snaps := make([]sessionSnapshot, 0, len(m.sessions))
	for _, entry := range m.sessions {
		snaps = append(snaps, sessionSnapshot{
			info:          cloneSession(entry.info),
			playSessionID: entry.playSessionID,
		})
	}
	m.mu.RUnlock()

	out := make([]dto.SessionInfo, len(snaps))
	for i, s := range snaps {
		if provider != nil && s.info.NowPlayingItem != nil {
			s.info.TranscodingInfo = cloneTranscodingInfo(provider(s.info.DeviceId, s.playSessionID))
		}
		out[i] = s.info
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].LastActivityDate.After(out[j].LastActivityDate)
	})
	return out
}

func (m *Manager) GetSession(sessionID string) (dto.SessionInfo, bool) {
	m.mu.RLock()
	entry, ok := m.sessions[sessionID]
	if !ok {
		m.mu.RUnlock()
		return dto.SessionInfo{}, false
	}
	provider := m.transcodingInfoProvider
	playSessionID := entry.playSessionID
	out := cloneSession(entry.info)
	m.mu.RUnlock()

	if provider != nil && out.NowPlayingItem != nil {
		out.TranscodingInfo = cloneTranscodingInfo(provider(out.DeviceId, playSessionID))
	}
	return out, true
}

func (m *Manager) GetSessionByUserDevice(userID, deviceID string) (dto.SessionInfo, bool) {
	return m.GetSession(auth.SessionID(userID, deviceID))
}

// SetSessionPlayQueue updates the tracked play queue item IDs for sessionID.
// When playCommand is "PlayNext" or "PlayLast", itemIDs are merged into the existing queue;
// otherwise the queue is replaced with itemIDs.
func (m *Manager) SetSessionPlayQueue(sessionID string, itemIDs []string, playCommand string) bool {
	if m == nil || sessionID == "" {
		return false
	}
	normIDs := extractNormalizedQueueIDs(itemIDs, nil)
	m.mu.Lock()
	entry, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return false
	}
	switch {
	case strings.EqualFold(playCommand, "PlayLast"):
		entry.playQueueIDs = extractNormalizedQueueIDs(append(append([]string(nil), entry.playQueueIDs...), normIDs...), nil)
	case strings.EqualFold(playCommand, "PlayNext"):
		curID := ""
		if entry.info.NowPlayingItem != nil {
			curID = guid.Normalize(entry.info.NowPlayingItem.Id)
		}
		inserted := false
		if curID != "" && len(entry.playQueueIDs) > 0 {
			for i, qid := range entry.playQueueIDs {
				if qid == curID {
					merged := make([]string, 0, len(entry.playQueueIDs)+len(normIDs))
					merged = append(merged, entry.playQueueIDs[:i+1]...)
					merged = append(merged, normIDs...)
					merged = append(merged, entry.playQueueIDs[i+1:]...)
					entry.playQueueIDs = extractNormalizedQueueIDs(merged, nil)
					inserted = true
					break
				}
			}
		}
		if !inserted {
			merged := append(append([]string(nil), normIDs...), entry.playQueueIDs...)
			entry.playQueueIDs = extractNormalizedQueueIDs(merged, nil)
		}
	default:
		entry.playQueueIDs = normIDs
	}
	m.mu.Unlock()
	return true
}

// GetSessionPlayQueueIDs returns the ordered normalized item IDs in sessionID's active play queue.
func (m *Manager) GetSessionPlayQueueIDs(sessionID string) []string {
	if m == nil || sessionID == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.sessions[sessionID]
	if !ok {
		return nil
	}
	if len(entry.playQueueIDs) > 0 {
		return append([]string(nil), entry.playQueueIDs...)
	}
	if entry.info.NowPlayingItem != nil && entry.info.NowPlayingItem.Id != "" {
		if norm := guid.Normalize(entry.info.NowPlayingItem.Id); norm != "" {
			return []string{norm}
		}
	}
	return nil
}

func (m *Manager) RemoveSession(userID, deviceID string) {
	sid := auth.SessionID(userID, deviceID)
	m.mu.Lock()
	_, existed := m.sessions[sid]
	delete(m.sessions, sid)
	m.mu.Unlock()
	if existed {
		m.publish(context.Background(), eventbus.EventSessionUpdated, nil)
	}
}

func (m *Manager) RemoveSessionByDevice(deviceID string) {
	removed := false
	m.mu.Lock()
	for sid, entry := range m.sessions {
		if entry.info.DeviceId == deviceID {
			delete(m.sessions, sid)
			removed = true
		}
	}
	m.mu.Unlock()
	if removed {
		m.publish(context.Background(), eventbus.EventSessionUpdated, nil)
	}
}

// RemoveSessionsByUser removes all active in-memory sessions belonging to userID
// and detaches userID from any other session's AdditionalUsers list.
func (m *Manager) RemoveSessionsByUser(userID string) {
	norm := guid.Normalize(userID)
	if norm == "" {
		return
	}
	changed := false
	m.mu.Lock()
	for sid, entry := range m.sessions {
		if guid.Normalize(entry.info.UserId) == norm {
			delete(m.sessions, sid)
			changed = true
			continue
		}
		if len(entry.info.AdditionalUsers) > 0 {
			kept := entry.info.AdditionalUsers[:0]
			for _, au := range entry.info.AdditionalUsers {
				if guid.Normalize(au.UserId) == norm {
					changed = true
					continue
				}
				kept = append(kept, au)
			}
			if len(kept) == 0 {
				entry.info.AdditionalUsers = nil
			} else {
				entry.info.AdditionalUsers = kept
			}
		}
	}
	m.mu.Unlock()
	if changed {
		m.publish(context.Background(), eventbus.EventSessionUpdated, nil)
	}
}

// UpdateUserName updates the cached UserName across all active sessions and AdditionalUsers entries for userID.
func (m *Manager) UpdateUserName(userID, newName string) {
	if m == nil {
		return
	}
	norm := guid.Normalize(userID)
	if norm == "" || newName == "" {
		return
	}
	changed := false
	m.mu.Lock()
	for _, entry := range m.sessions {
		if guid.Normalize(entry.info.UserId) == norm && entry.info.UserName != newName {
			entry.info.UserName = newName
			changed = true
		}
		for i := range entry.info.AdditionalUsers {
			if guid.Normalize(entry.info.AdditionalUsers[i].UserId) == norm && entry.info.AdditionalUsers[i].UserName != newName {
				entry.info.AdditionalUsers[i].UserName = newName
				changed = true
			}
		}
	}
	m.mu.Unlock()
	if changed {
		m.publish(context.Background(), eventbus.EventSessionUpdated, nil)
	}
}

const maxAdditionalUsersPerSession = 32

// AddAdditionalUser attaches an existing active user to sessionID's AdditionalUsers list.
// Returns (foundSession, error).
func (m *Manager) AddAdditionalUser(ctx context.Context, sessionID, userID string) (bool, error) {
	if m == nil {
		return false, nil
	}
	normUID := guid.Normalize(userID)
	if normUID == "" {
		return false, errors.New("userId is required")
	}

	resolvedID := normUID
	resolvedName := ""
	if m.repo != nil {
		u, err := m.repo.GetUserByID(ctx, userID)
		if err != nil {
			return true, err
		}
		if u.IsDisabled || u.Policy.IsDisabled {
			return true, auth.ErrUserDisabled
		}
		resolvedID = u.ID
		resolvedName = u.Name
	}

	changed := false
	m.mu.Lock()
	entry, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return false, nil
	}
	if guid.Normalize(entry.info.UserId) != normUID {
		already := false
		for i := range entry.info.AdditionalUsers {
			if guid.Normalize(entry.info.AdditionalUsers[i].UserId) == normUID {
				if resolvedName != "" && entry.info.AdditionalUsers[i].UserName != resolvedName {
					entry.info.AdditionalUsers[i].UserName = resolvedName
					changed = true
				}
				already = true
				break
			}
		}
		if !already && len(entry.info.AdditionalUsers) < maxAdditionalUsersPerSession {
			entry.info.AdditionalUsers = append(entry.info.AdditionalUsers, dto.SessionUserInfo{
				UserId:   resolvedID,
				UserName: resolvedName,
			})
			changed = true
		}
	}
	m.mu.Unlock()

	if changed {
		m.publish(ctx, eventbus.EventSessionUpdated, nil)
	}
	return true, nil
}

// RemoveAdditionalUser detaches userID from sessionID's AdditionalUsers list.
// Returns false if sessionID does not exist.
func (m *Manager) RemoveAdditionalUser(sessionID, userID string) bool {
	if m == nil {
		return false
	}
	normUID := guid.Normalize(userID)
	changed := false

	m.mu.Lock()
	entry, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return false
	}
	if normUID != "" && len(entry.info.AdditionalUsers) > 0 {
		kept := make([]dto.SessionUserInfo, 0, len(entry.info.AdditionalUsers))
		for _, au := range entry.info.AdditionalUsers {
			if guid.Normalize(au.UserId) == normUID {
				changed = true
				continue
			}
			kept = append(kept, au)
		}
		if len(kept) == 0 {
			entry.info.AdditionalUsers = nil
		} else {
			entry.info.AdditionalUsers = kept
		}
	}
	m.mu.Unlock()

	if changed {
		m.publish(context.Background(), eventbus.EventSessionUpdated, nil)
	}
	return true
}

func (m *Manager) publish(ctx context.Context, evType eventbus.EventType, payload any) {
	if m.bus == nil {
		return
	}
	m.bus.Publish(ctx, eventbus.Event{
		Type:    evType,
		Payload: payload,
	})
}

func (m *Manager) publishUserDataChanged(ctx context.Context, userID string, ud *sqlite.UserItemDataRecord, changeReason string) {
	var lastPlayed *time.Time
	if ud.LastPlayedDate != nil {
		t := time.Unix(*ud.LastPlayedDate, 0).UTC()
		lastPlayed = &t
	}
	m.publish(ctx, eventbus.EventUserDataChanged, UserDataChangedPayload{
		UserId:       userID,
		ChangeReason: changeReason,
		UserDataList: []UserDataChangedEntry{
			{
				ItemId:                ud.ItemID,
				PlaybackPositionTicks: ud.PlaybackPositionTicks,
				PlayCount:             ud.PlayCount,
				IsFavorite:            ud.IsFavorite,
				Played:                ud.Played,
				LastPlayedDate:        lastPlayed,
			},
		},
	})
}

func cloneBaseItemDto(in *dto.BaseItemDto) *dto.BaseItemDto {
	if in == nil {
		return nil
	}
	cp := *in
	if in.Taglines != nil {
		cp.Taglines = append([]string(nil), in.Taglines...)
	}
	if in.Tags != nil {
		cp.Tags = append([]string(nil), in.Tags...)
	}
	if in.Genres != nil {
		cp.Genres = append([]string(nil), in.Genres...)
	}
	if in.GenreItems != nil {
		cp.GenreItems = append([]dto.NameIdPair(nil), in.GenreItems...)
	}
	if in.ProviderIds != nil {
		cp.ProviderIds = make(map[string]string, len(in.ProviderIds))
		for k, v := range in.ProviderIds {
			cp.ProviderIds[k] = v
		}
	}
	if in.ParentBackdropImageTags != nil {
		cp.ParentBackdropImageTags = append([]string(nil), in.ParentBackdropImageTags...)
	}
	if in.Artists != nil {
		cp.Artists = append([]string(nil), in.Artists...)
	}
	if in.Studios != nil {
		cp.Studios = append([]dto.NameIdPair(nil), in.Studios...)
	}
	if in.People != nil {
		cp.People = append([]dto.BaseItemPerson(nil), in.People...)
	}
	if in.Chapters != nil {
		cp.Chapters = append([]dto.ChapterInfo(nil), in.Chapters...)
	}
	if in.MediaSources != nil {
		cp.MediaSources = make([]dto.MediaSourceInfo, len(in.MediaSources))
		for i, ms := range in.MediaSources {
			msCopy := ms
			if ms.MediaStreams != nil {
				msCopy.MediaStreams = append([]dto.MediaStream(nil), ms.MediaStreams...)
			}
			if ms.DefaultAudioStreamIndex != nil {
				v := *ms.DefaultAudioStreamIndex
				msCopy.DefaultAudioStreamIndex = &v
			}
			if ms.DefaultSubtitleStreamIndex != nil {
				v := *ms.DefaultSubtitleStreamIndex
				msCopy.DefaultSubtitleStreamIndex = &v
			}
			cp.MediaSources[i] = msCopy
		}
	}
	if in.MediaStreams != nil {
		cp.MediaStreams = append([]dto.MediaStream(nil), in.MediaStreams...)
	}
	if in.ImageTags != nil {
		cp.ImageTags = make(map[string]string, len(in.ImageTags))
		for k, v := range in.ImageTags {
			cp.ImageTags[k] = v
		}
	}
	if in.BackdropImageTags != nil {
		cp.BackdropImageTags = append([]string(nil), in.BackdropImageTags...)
	}
	return &cp
}

func cloneTranscodingInfo(in *dto.TranscodingInfo) *dto.TranscodingInfo {
	if in == nil {
		return nil
	}
	cp := *in
	if in.TranscodeReasons != nil {
		cp.TranscodeReasons = append([]string(nil), in.TranscodeReasons...)
	}
	return &cp
}

func cloneSession(in dto.SessionInfo) dto.SessionInfo {
	out := in
	if in.PlayState.AudioStreamIndex != nil {
		v := *in.PlayState.AudioStreamIndex
		out.PlayState.AudioStreamIndex = &v
	}
	if in.PlayState.SubtitleStreamIndex != nil {
		v := *in.PlayState.SubtitleStreamIndex
		out.PlayState.SubtitleStreamIndex = &v
	}
	if in.NowPlayingItem != nil {
		out.NowPlayingItem = cloneBaseItemDto(in.NowPlayingItem)
	}
	if in.TranscodingInfo != nil {
		out.TranscodingInfo = cloneTranscodingInfo(in.TranscodingInfo)
	}
	if in.PlayableMediaTypes != nil {
		out.PlayableMediaTypes = append([]string(nil), in.PlayableMediaTypes...)
	}
	if in.SupportedCommands != nil {
		out.SupportedCommands = append([]string(nil), in.SupportedCommands...)
	}
	if in.AdditionalUsers != nil {
		out.AdditionalUsers = append([]dto.SessionUserInfo(nil), in.AdditionalUsers...)
	}
	return out
}

func fallback(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
