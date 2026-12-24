package cloudsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	// ConfigKey is the server_config key used to persist cloud mount configurations.
	ConfigKey = "cloudsync:mounts"
	// MaskedSecret is substituted for non-empty credentials in public responses.
	MaskedSecret = "********"
	// MaxSyncDepth bounds recursive remote directory traversal depth.
	MaxSyncDepth = 16
	// MaxSyncEntries bounds total remote entries visited in a single sync pass.
	MaxSyncEntries = 50000
)

var defaultVideoExtensions = []string{
	".mkv", ".mp4", ".avi", ".mov", ".m4v",
	".ts", ".m2ts", ".webm", ".flv", ".iso",
}

// DefaultExtensions returns a fresh copy of the default video file extensions.
func DefaultExtensions() []string {
	out := make([]string, len(defaultVideoExtensions))
	copy(out, defaultVideoExtensions)
	return out
}

// SyncStats summarizes the outcome of a single mount sync run.
type SyncStats struct {
	Created int `json:"created"`
	Updated int `json:"updated"`
	Removed int `json:"removed"`
	Skipped int `json:"skipped"`
	Errors  int `json:"errors"`
}

// MountConfig describes a WebDAV, Alist, or OpenList remote mount and its local .strm sync target.
type MountConfig struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Provider        string     `json:"provider"`
	Enabled         bool       `json:"enabled"`
	BaseURL         string     `json:"base_url"`
	RemotePath      string     `json:"remote_path"`
	Username        string     `json:"username,omitempty"`
	Password        string     `json:"password,omitempty"`
	Token           string     `json:"token,omitempty"`
	ClearPassword   bool       `json:"clear_password,omitempty"`
	ClearToken      bool       `json:"clear_token,omitempty"`
	LocalStrmDir    string     `json:"local_strm_dir"`
	StreamURLPrefix string     `json:"stream_url_prefix,omitempty"`
	AllowPrivateLAN bool       `json:"allow_private_lan"`
	Extensions      []string   `json:"extensions,omitempty"`
	DeleteOrphans   bool       `json:"delete_orphans"`
	LastSyncAt      *time.Time `json:"last_sync_at,omitempty"`
	LastSyncStats   *SyncStats `json:"last_sync_stats,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
}

// DefaultMountConfig returns a MountConfig pre-populated with recommended defaults.
func DefaultMountConfig() MountConfig {
	return MountConfig{
		Enabled:         false,
		RemotePath:      "/",
		AllowPrivateLAN: true,
		DeleteOrphans:   true,
		Extensions:      DefaultExtensions(),
	}
}

// Masked returns a copy of m with non-empty secrets replaced by MaskedSecret.
func (m MountConfig) Masked() MountConfig {
	cp := m
	if cp.Password != "" {
		cp.Password = MaskedSecret
	}
	if cp.Token != "" {
		cp.Token = MaskedSecret
	}
	if len(m.Extensions) > 0 {
		cp.Extensions = slices.Clone(m.Extensions)
	}
	if m.LastSyncAt != nil {
		t := *m.LastSyncAt
		cp.LastSyncAt = &t
	}
	if m.LastSyncStats != nil {
		st := *m.LastSyncStats
		cp.LastSyncStats = &st
	}
	return cp
}

// BrowseRequest specifies parameters for browsing a saved or unsaved remote mount directory.
type BrowseRequest struct {
	MountID         string `json:"mount_id,omitempty"`
	Provider        string `json:"provider,omitempty"`
	BaseURL         string `json:"base_url,omitempty"`
	Username        string `json:"username,omitempty"`
	Password        string `json:"password,omitempty"`
	Token           string `json:"token,omitempty"`
	AllowPrivateLAN *bool  `json:"allow_private_lan,omitempty"`
	Path            string `json:"path,omitempty"`
}

// Option customizes a Service instance.
type Option func(*Service)

// WithOnSyncComplete registers a callback invoked after SyncMount completes.
func WithOnSyncComplete(fn func(ctx context.Context, mount MountConfig)) Option {
	return func(s *Service) {
		s.onSyncComplete = fn
	}
}

// WithClientFactory overrides how Client instances are constructed (primarily for testing).
func WithClientFactory(fn func(allowPrivateLAN bool) *Client) Option {
	return func(s *Service) {
		s.clientFactory = fn
	}
}

// Service manages cloud mount persistence, remote browsing, and .strm synchronization.
type Service struct {
	mu             sync.Mutex
	store          *sqlite.Store
	clientFactory  func(allowPrivateLAN bool) *Client
	onSyncComplete func(ctx context.Context, mount MountConfig)
	syncing        map[string]bool
	maxDepth       int
	maxEntries     int
}

// NewService creates a new cloud sync service backed by store.
func NewService(store *sqlite.Store, opts ...Option) *Service {
	s := &Service{
		store:         store,
		clientFactory: NewClient,
		syncing:       make(map[string]bool),
		maxDepth:      MaxSyncDepth,
		maxEntries:    MaxSyncEntries,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// SetOnSyncComplete attaches or replaces the post-sync completion callback.
func (s *Service) SetOnSyncComplete(fn func(ctx context.Context, mount MountConfig)) {
	s.mu.Lock()
	s.onSyncComplete = fn
	s.mu.Unlock()
}

// ListMounts returns all configured mounts with credentials masked.
func (s *Service) ListMounts(ctx context.Context) ([]MountConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	mounts, err := s.loadMountsLocked(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MountConfig, len(mounts))
	for i, m := range mounts {
		out[i] = m.Masked()
	}
	return out, nil
}

// GetMount returns a single configured mount by ID with credentials masked.
func (s *Service) GetMount(ctx context.Context, id string) (MountConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	mounts, err := s.loadMountsLocked(ctx)
	if err != nil {
		return MountConfig{}, err
	}
	for _, m := range mounts {
		if m.ID == id {
			return m.Masked(), nil
		}
	}
	return MountConfig{}, ErrMountNotFound
}

// UpsertMount creates or updates a mount configuration, validating inputs and preserving existing secrets when masked/empty.
func (s *Service) UpsertMount(ctx context.Context, cfg MountConfig) (MountConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	mounts, err := s.loadMountsLocked(ctx)
	if err != nil {
		return MountConfig{}, err
	}

	existingIdx := -1
	if strings.TrimSpace(cfg.ID) != "" {
		cfg.ID = strings.TrimSpace(cfg.ID)
		for i, m := range mounts {
			if m.ID == cfg.ID {
				existingIdx = i
				break
			}
		}
	} else {
		cfg.ID = uuid.NewString()
	}

	if existingIdx >= 0 {
		prev := mounts[existingIdx]
		sameProvider := strings.EqualFold(strings.TrimSpace(prev.Provider), strings.TrimSpace(cfg.Provider))
		canInheritSecrets := sameProvider && sameURLOrigin(prev.BaseURL, cfg.BaseURL)
		if cfg.ClearPassword {
			cfg.Password = ""
		} else if cfg.Password == "" || cfg.Password == MaskedSecret {
			if canInheritSecrets {
				cfg.Password = prev.Password
			} else {
				cfg.Password = ""
			}
		}
		if cfg.ClearToken {
			cfg.Token = ""
		} else if cfg.Token == "" || cfg.Token == MaskedSecret {
			if canInheritSecrets {
				cfg.Token = prev.Token
			} else {
				cfg.Token = ""
			}
		}
		cfg.LastSyncAt = prev.LastSyncAt
		cfg.LastSyncStats = prev.LastSyncStats
		cfg.LastError = prev.LastError
	} else {
		if cfg.ClearPassword || cfg.Password == MaskedSecret {
			cfg.Password = ""
		}
		if cfg.ClearToken || cfg.Token == MaskedSecret {
			cfg.Token = ""
		}
	}
	cfg.ClearPassword = false
	cfg.ClearToken = false

	normalized, err := validateAndNormalizeMount(cfg)
	if err != nil {
		return MountConfig{}, err
	}

	if existingIdx >= 0 {
		mounts[existingIdx] = normalized
	} else {
		mounts = append(mounts, normalized)
	}

	if err := s.saveMountsLocked(ctx, mounts); err != nil {
		return MountConfig{}, err
	}
	return normalized.Masked(), nil
}

// DeleteMount removes the mount with the specified ID.
func (s *Service) DeleteMount(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	mounts, err := s.loadMountsLocked(ctx)
	if err != nil {
		return err
	}
	idx := -1
	for i, m := range mounts {
		if m.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrMountNotFound
	}
	mounts = append(mounts[:idx], mounts[idx+1:]...)
	return s.saveMountsLocked(ctx, mounts)
}

// BrowseMount lists remote directory entries for either a saved mount (by MountID) or inline connection settings.
func (s *Service) BrowseMount(ctx context.Context, req BrowseRequest) ([]RemoteEntry, error) {
	var cfg MountConfig
	if id := strings.TrimSpace(req.MountID); id != "" {
		s.mu.Lock()
		mounts, err := s.loadMountsLocked(ctx)
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		found := false
		for _, m := range mounts {
			if m.ID == id {
				cfg = m
				found = true
				break
			}
		}
		if !found {
			return nil, ErrMountNotFound
		}
		prev := cfg
		// Allow request fields to override saved values when explicitly provided.
		if p := strings.TrimSpace(req.Provider); p != "" {
			cfg.Provider = strings.ToLower(p)
		}
		if u := strings.TrimSpace(req.BaseURL); u != "" {
			cfg.BaseURL = u
		}
		sameProvider := strings.EqualFold(strings.TrimSpace(prev.Provider), strings.TrimSpace(cfg.Provider))
		if !sameProvider || !sameURLOrigin(prev.BaseURL, cfg.BaseURL) {
			// Never forward saved credentials to a different origin or provider.
			cfg.Password = ""
			cfg.Token = ""
		}
		if req.Username != "" {
			cfg.Username = req.Username
		}
		if req.Password != "" && req.Password != MaskedSecret {
			cfg.Password = req.Password
		}
		if req.Token != "" && req.Token != MaskedSecret {
			cfg.Token = req.Token
		}
		if req.AllowPrivateLAN != nil {
			cfg.AllowPrivateLAN = *req.AllowPrivateLAN
		}
	} else {
		allowLAN := true
		if req.AllowPrivateLAN != nil {
			allowLAN = *req.AllowPrivateLAN
		}
		cfg = MountConfig{
			Provider:        strings.ToLower(strings.TrimSpace(req.Provider)),
			BaseURL:         strings.TrimSpace(req.BaseURL),
			Username:        req.Username,
			Password:        req.Password,
			Token:           req.Token,
			AllowPrivateLAN: allowLAN,
			RemotePath:      "/",
		}
		if cfg.Password == MaskedSecret {
			cfg.Password = ""
		}
		if cfg.Token == MaskedSecret {
			cfg.Token = ""
		}
	}

	if err := validateProvider(cfg.Provider); err != nil {
		return nil, err
	}
	if err := validateHTTPURL(cfg.BaseURL, cfg.AllowPrivateLAN); err != nil {
		return nil, err
	}

	targetPath := strings.TrimSpace(req.Path)
	if targetPath == "" {
		targetPath = cfg.RemotePath
	}
	targetPath = normalizeRemotePath(targetPath)

	client := s.newClient(cfg.AllowPrivateLAN)
	entries, err := client.ListDir(ctx, cfg, targetPath)
	if err != nil {
		return nil, err
	}
	if entries == nil {
		return []RemoteEntry{}, nil
	}
	return entries, nil
}

// SyncMount recursively scans a mount's remote directory and synchronizes local .strm files.
func (s *Service) SyncMount(ctx context.Context, id string) (SyncStats, error) {
	s.mu.Lock()
	mounts, err := s.loadMountsLocked(ctx)
	onComplete := s.onSyncComplete
	s.mu.Unlock()
	if err != nil {
		return SyncStats{}, err
	}

	var mount MountConfig
	found := false
	for _, m := range mounts {
		if m.ID == id {
			mount = m
			found = true
			break
		}
	}
	if !found {
		return SyncStats{}, ErrMountNotFound
	}

	stats, partialErr, syncErr := s.executeSync(ctx, mount)
	if errors.Is(syncErr, ErrSyncInProgress) {
		return stats, syncErr
	}

	// Persist sync status & stats.
	now := time.Now().UTC()
	var updatedMasked MountConfig
	s.mu.Lock()
	freshMounts, loadErr := s.loadMountsLocked(ctx)
	if loadErr == nil {
		for i := range freshMounts {
			if freshMounts[i].ID == id {
				stCopy := stats
				freshMounts[i].LastSyncAt = &now
				freshMounts[i].LastSyncStats = &stCopy
				if syncErr != nil {
					freshMounts[i].LastError = syncErr.Error()
				} else if partialErr != "" {
					freshMounts[i].LastError = partialErr
				} else {
					freshMounts[i].LastError = ""
				}
				updatedMasked = freshMounts[i].Masked()
				_ = s.saveMountsLocked(ctx, freshMounts)
				break
			}
		}
	}
	s.mu.Unlock()

	if syncErr == nil && onComplete != nil {
		if updatedMasked.ID == "" {
			updatedMasked = mount.Masked()
		}
		onComplete(ctx, updatedMasked)
	}

	return stats, syncErr
}

// SyncAllEnabled runs SyncMount sequentially for every enabled mount.
func (s *Service) SyncAllEnabled(ctx context.Context) (map[string]SyncStats, error) {
	s.mu.Lock()
	mounts, err := s.loadMountsLocked(ctx)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	results := make(map[string]SyncStats)
	var errs []error
	for _, m := range mounts {
		if !m.Enabled {
			continue
		}
		stats, syncErr := s.SyncMount(ctx, m.ID)
		results[m.ID] = stats
		if syncErr != nil {
			errs = append(errs, fmt.Errorf("mount %s (%s): %w", m.ID, m.Name, syncErr))
		}
	}
	return results, errors.Join(errs...)
}

func (s *Service) acquireSyncLock(mountID string) error {
	if mountID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.syncing == nil {
		s.syncing = make(map[string]bool)
	}
	if s.syncing[mountID] {
		return fmt.Errorf("%w: %s", ErrSyncInProgress, mountID)
	}
	s.syncing[mountID] = true
	return nil
}

func (s *Service) releaseSyncLock(mountID string) {
	if mountID == "" {
		return
	}
	s.mu.Lock()
	delete(s.syncing, mountID)
	s.mu.Unlock()
}

func (s *Service) executeSync(ctx context.Context, mount MountConfig) (SyncStats, string, error) {
	var stats SyncStats

	if err := s.acquireSyncLock(mount.ID); err != nil {
		return stats, "", err
	}
	defer s.releaseSyncLock(mount.ID)

	baseDir, err := sanitizeLocalStrmDir(mount.LocalStrmDir)
	if err != nil {
		return stats, "", err
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return stats, "", fmt.Errorf("create local strm dir: %w", err)
	}
	realBaseDir, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return stats, "", fmt.Errorf("resolve local strm dir: %w", err)
	}
	realBaseDir = filepath.Clean(realBaseDir)

	extSet := make(map[string]struct{}, len(mount.Extensions))
	exts := mount.Extensions
	if len(exts) == 0 {
		exts = defaultVideoExtensions
	}
	for _, ext := range exts {
		extSet[normalizeExtension(ext)] = struct{}{}
	}

	client := s.newClient(mount.AllowPrivateLAN)
	expectedFiles := make(map[string]struct{})
	visitedDirs := make(map[string]struct{})
	visitedCount := 0
	incomplete := false
	var incompleteReasons []string

	type dirTask struct {
		remotePath string
		relParts   []string
		depth      int
	}

	startPath := normalizeRemotePath(mount.RemotePath)
	queue := []dirTask{{remotePath: startPath, relParts: nil, depth: 0}}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return stats, "", err
		}
		task := queue[0]
		queue = queue[1:]

		if task.depth > s.maxDepth {
			incomplete = true
			incompleteReasons = append(incompleteReasons, fmt.Sprintf("max depth (%d) exceeded at %s", s.maxDepth, task.remotePath))
			continue
		}
		if _, seen := visitedDirs[task.remotePath]; seen {
			continue
		}
		visitedDirs[task.remotePath] = struct{}{}

		entries, err := client.ListDir(ctx, mount, task.remotePath)
		if err != nil {
			if task.depth == 0 {
				return stats, "", err
			}
			stats.Errors++
			incomplete = true
			incompleteReasons = append(incompleteReasons, fmt.Sprintf("list %s: %v", task.remotePath, err))
			continue
		}

		for _, entry := range entries {
			if visitedCount >= s.maxEntries {
				incomplete = true
				incompleteReasons = append(incompleteReasons, fmt.Sprintf("entry limit reached (%d)", s.maxEntries))
				break
			}
			visitedCount++

			if !isSafePathSegment(entry.Name) {
				stats.Errors++
				continue
			}

			if entry.IsDir {
				if task.depth < s.maxDepth {
					nextRel := make([]string, len(task.relParts)+1)
					copy(nextRel, task.relParts)
					nextRel[len(task.relParts)] = entry.Name
					queue = append(queue, dirTask{
						remotePath: normalizeRemotePath(entry.Path),
						relParts:   nextRel,
						depth:      task.depth + 1,
					})
				} else {
					incomplete = true
					incompleteReasons = append(incompleteReasons, fmt.Sprintf("max depth (%d) skipped %s", s.maxDepth, entry.Path))
				}
				continue
			}

			ext := strings.ToLower(path.Ext(entry.Name))
			if _, ok := extSet[ext]; !ok {
				continue
			}

			baseName := strings.TrimSuffix(entry.Name, path.Ext(entry.Name))
			if !isSafePathSegment(baseName) {
				stats.Errors++
				continue
			}
			strmFileName := baseName + ".strm"

			pathElems := make([]string, 0, len(task.relParts)+2)
			pathElems = append(pathElems, realBaseDir)
			pathElems = append(pathElems, task.relParts...)
			pathElems = append(pathElems, strmFileName)
			targetPath := filepath.Clean(filepath.Join(pathElems...))

			if !isWithinDir(realBaseDir, targetPath) {
				stats.Errors++
				continue
			}

			streamURL, err := buildStreamURL(mount, entry)
			if err != nil {
				stats.Errors++
				continue
			}

			expectedFiles[targetPath] = struct{}{}

			action, err := writeStrmIfChanged(realBaseDir, targetPath, streamURL)
			if err != nil {
				stats.Errors++
				continue
			}
			switch action {
			case strmCreated:
				stats.Created++
			case strmUpdated:
				stats.Updated++
			case strmSkipped:
				stats.Skipped++
			}
		}
		if visitedCount >= s.maxEntries {
			if !incomplete {
				incomplete = true
				incompleteReasons = append(incompleteReasons, fmt.Sprintf("entry limit reached (%d)", s.maxEntries))
			}
			break
		}
	}

	if mount.DeleteOrphans && !incomplete {
		removed, walkErr := cleanupOrphanStrmFiles(realBaseDir, expectedFiles)
		stats.Removed += removed
		if walkErr != nil {
			stats.Errors++
		}
	}

	var partialErr string
	if incomplete {
		partialErr = truncateErrorBody([]byte("incomplete sync (orphan cleanup skipped): " + strings.Join(incompleteReasons, "; ")))
	}

	return stats, partialErr, nil
}

type strmWriteAction int

const (
	strmSkipped strmWriteAction = iota
	strmCreated
	strmUpdated
)

func writeStrmIfChanged(realBaseDir, targetPath, streamURL string) (strmWriteAction, error) {
	realBaseDir = filepath.Clean(realBaseDir)
	targetPath = filepath.Clean(targetPath)
	if !isWithinDir(realBaseDir, targetPath) {
		return strmSkipped, fmt.Errorf("target path escapes base dir: %s", targetPath)
	}

	rel, err := filepath.Rel(realBaseDir, targetPath)
	if err != nil {
		return strmSkipped, err
	}

	// Walk and verify every intermediate directory so symlinks cannot redirect writes outside realBaseDir.
	if relDir := filepath.Dir(rel); relDir != "." && relDir != "" {
		cur := realBaseDir
		for _, part := range strings.Split(relDir, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			cur = filepath.Join(cur, part)
			fi, lerr := os.Lstat(cur)
			if lerr == nil {
				if fi.Mode()&os.ModeSymlink != 0 {
					return strmSkipped, fmt.Errorf("refusing to traverse symlink directory: %s", cur)
				}
				if !fi.IsDir() {
					return strmSkipped, fmt.Errorf("intermediate path is not a directory: %s", cur)
				}
			} else if errors.Is(lerr, os.ErrNotExist) {
				if mkErr := os.Mkdir(cur, 0o755); mkErr != nil {
					return strmSkipped, mkErr
				}
			} else {
				return strmSkipped, lerr
			}
		}
	}

	realParent, err := filepath.EvalSymlinks(filepath.Dir(targetPath))
	if err != nil {
		return strmSkipped, fmt.Errorf("resolve target dir: %w", err)
	}
	realParent = filepath.Clean(realParent)
	if realParent != realBaseDir && !isWithinDir(realBaseDir, realParent) {
		return strmSkipped, fmt.Errorf("target dir escapes base dir: %s", realParent)
	}

	desired := strings.TrimSpace(streamURL)
	if fi, err := os.Lstat(targetPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return strmSkipped, fmt.Errorf("refusing to write through symlink: %s", targetPath)
		}
		if fi.IsDir() {
			return strmSkipped, fmt.Errorf("target path is a directory: %s", targetPath)
		}
		existing, err := os.ReadFile(targetPath)
		if err != nil {
			return strmSkipped, err
		}
		if strings.TrimSpace(string(existing)) == desired {
			return strmSkipped, nil
		}
		if err := os.WriteFile(targetPath, []byte(desired+"\n"), 0o644); err != nil {
			return strmSkipped, err
		}
		return strmUpdated, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return strmSkipped, err
	}

	if err := os.WriteFile(targetPath, []byte(desired+"\n"), 0o644); err != nil {
		return strmSkipped, err
	}
	return strmCreated, nil
}

// cleanupOrphanStrmFiles deletes only .strm files under baseDir that are not in expectedFiles.
// Non-.strm files and symlinks are never touched.
func cleanupOrphanStrmFiles(baseDir string, expectedFiles map[string]struct{}) (int, error) {
	removed := 0
	var firstErr error
	err := filepath.WalkDir(baseDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if firstErr == nil {
				firstErr = walkErr
			}
			return nil
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !strings.EqualFold(filepath.Ext(d.Name()), ".strm") {
			return nil
		}
		cleanP := filepath.Clean(p)
		if !isWithinDir(baseDir, cleanP) {
			return nil
		}
		if _, keep := expectedFiles[cleanP]; keep {
			return nil
		}
		if err := os.Remove(cleanP); err != nil && !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}
		removed++
		return nil
	})
	if err != nil && firstErr == nil {
		firstErr = err
	}
	return removed, firstErr
}

func buildStreamURL(mount MountConfig, entry RemoteEntry) (string, error) {
	var streamURL string
	if prefix := strings.TrimSpace(mount.StreamURLPrefix); prefix != "" {
		prefixU, err := url.Parse(prefix)
		if err != nil {
			return "", fmt.Errorf("invalid stream_url_prefix: %w", err)
		}
		streamURL = joinBaseURL(prefixU, normalizeRemotePath(entry.Path), false)
	} else if raw := strings.TrimSpace(entry.RawURL); raw != "" {
		streamURL = raw
	} else {
		baseU, err := url.Parse(strings.TrimSpace(mount.BaseURL))
		if err != nil {
			return "", fmt.Errorf("invalid base_url: %w", err)
		}
		streamURL = joinBaseURL(baseU, normalizeRemotePath(entry.Path), false)
	}

	if err := validateStreamURL(streamURL, mount); err != nil {
		return "", err
	}
	return streamURL, nil
}

func validateStreamURL(rawURL string, mount MountConfig) error {
	if strings.ContainsAny(rawURL, "\r\n\x00|") {
		return fmt.Errorf("stream url contains forbidden characters")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid stream url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("stream url must use http or https scheme")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("stream url host is required")
	}
	if u.User != nil {
		return fmt.Errorf("stream url must not contain embedded credentials")
	}
	if strings.TrimSpace(mount.StreamURLPrefix) == "" && strings.EqualFold(strings.TrimSpace(mount.Provider), ProviderWebDAV) {
		if !sameURLOrigin(mount.BaseURL, rawURL) {
			return fmt.Errorf("webdav stream url origin does not match base_url")
		}
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := netutil.ValidateIP(ip, mount.AllowPrivateLAN); err != nil {
			return fmt.Errorf("blocked stream url ip: %w", err)
		}
	}
	return nil
}

// --- Validation & Sanitization ---

func validateAndNormalizeMount(cfg MountConfig) (MountConfig, error) {
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" {
		return MountConfig{}, fmt.Errorf("%w: name is required", ErrInvalidConfig)
	}

	cfg.Provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
	if err := validateProvider(cfg.Provider); err != nil {
		return MountConfig{}, err
	}

	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	if err := validateHTTPURL(cfg.BaseURL, cfg.AllowPrivateLAN); err != nil {
		return MountConfig{}, err
	}

	cleanDir, err := sanitizeLocalStrmDir(cfg.LocalStrmDir)
	if err != nil {
		return MountConfig{}, err
	}
	cfg.LocalStrmDir = cleanDir

	cfg.RemotePath = normalizeRemotePath(cfg.RemotePath)

	cfg.StreamURLPrefix = strings.TrimSpace(cfg.StreamURLPrefix)
	if cfg.StreamURLPrefix != "" {
		if err := validateHTTPURL(cfg.StreamURLPrefix, cfg.AllowPrivateLAN); err != nil {
			return MountConfig{}, fmt.Errorf("%w: invalid stream_url_prefix: %v", ErrInvalidConfig, err)
		}
	}

	if len(cfg.Extensions) == 0 {
		cfg.Extensions = DefaultExtensions()
	} else {
		seen := make(map[string]struct{}, len(cfg.Extensions))
		normExts := make([]string, 0, len(cfg.Extensions))
		for _, ext := range cfg.Extensions {
			ne := normalizeExtension(ext)
			if ne == "" || ne == "." {
				continue
			}
			if _, ok := seen[ne]; ok {
				continue
			}
			seen[ne] = struct{}{}
			normExts = append(normExts, ne)
		}
		if len(normExts) == 0 {
			normExts = DefaultExtensions()
		}
		cfg.Extensions = normExts
	}

	return cfg, nil
}

func validateProvider(provider string) error {
	switch provider {
	case ProviderWebDAV, ProviderAlist, ProviderOpenList:
		return nil
	default:
		return fmt.Errorf("%w: provider must be webdav, alist, or openlist", ErrInvalidConfig)
	}
}

func validateHTTPURL(rawURL string, allowPrivateLAN bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%w: base_url is required", ErrInvalidConfig)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: invalid url: %v", ErrInvalidConfig, err)
	}
	if u.User != nil {
		return fmt.Errorf("%w: url must not contain embedded credentials", ErrInvalidConfig)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: url must use http or https scheme", ErrInvalidConfig)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: url host is required", ErrInvalidConfig)
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := netutil.ValidateIP(ip, allowPrivateLAN); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}
	return nil
}

// sameURLOrigin returns true if a and b have the same normalized scheme, lowercase hostname,
// and effective port (80 for http, 443 for https).
func sameURLOrigin(a, b string) bool {
	ua, err := url.Parse(strings.TrimSpace(a))
	if err != nil {
		return false
	}
	ub, err := url.Parse(strings.TrimSpace(b))
	if err != nil {
		return false
	}
	schemeA := strings.ToLower(strings.TrimSpace(ua.Scheme))
	schemeB := strings.ToLower(strings.TrimSpace(ub.Scheme))
	if schemeA == "" || schemeA != schemeB {
		return false
	}
	hostA := strings.ToLower(strings.TrimSpace(ua.Hostname()))
	hostB := strings.ToLower(strings.TrimSpace(ub.Hostname()))
	if hostA == "" || hostA != hostB {
		return false
	}
	return effectiveURLPort(ua, schemeA) == effectiveURLPort(ub, schemeB)
}

func effectiveURLPort(u *url.URL, scheme string) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func sanitizeLocalStrmDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: local_strm_dir is required", ErrInvalidConfig)
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("%w: local_strm_dir contains NUL byte", ErrInvalidConfig)
	}
	// Reject explicit traversal segments before cleaning.
	for _, seg := range strings.FieldsFunc(trimmed, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("%w: local_strm_dir must not contain path traversal", ErrInvalidConfig)
		}
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || cleaned == "" {
		return "", fmt.Errorf("%w: local_strm_dir must be a valid directory path", ErrInvalidConfig)
	}
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("%w: local_strm_dir must be an absolute path", ErrInvalidConfig)
	}
	if cleaned == filepath.Dir(cleaned) {
		return "", fmt.Errorf("%w: local_strm_dir must not be a filesystem root", ErrInvalidConfig)
	}
	return cleaned, nil
}

func isSafePathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, `/\`) || strings.ContainsRune(seg, '\x00') {
		return false
	}
	if strings.Contains(seg, "..") && (strings.HasPrefix(seg, "..") || strings.HasSuffix(seg, "..")) {
		// Allow filenames like "foo..bar.mkv" only if clean, but reject leading/trailing ".." tricks.
		return false
	}
	return true
}

func isWithinDir(baseDir, targetPath string) bool {
	rel, err := filepath.Rel(baseDir, targetPath)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func normalizeExtension(ext string) string {
	s := strings.ToLower(strings.TrimSpace(ext))
	if s == "" {
		return ""
	}
	if !strings.HasPrefix(s, ".") {
		s = "." + s
	}
	return s
}

func (s *Service) newClient(allowPrivateLAN bool) *Client {
	if s.clientFactory != nil {
		return s.clientFactory(allowPrivateLAN)
	}
	return NewClient(allowPrivateLAN)
}

// --- SQLite Persistence (server_config) ---

func (s *Service) loadMountsLocked(ctx context.Context) ([]MountConfig, error) {
	if s.store == nil || s.store.Reader == nil {
		return nil, errors.New("cloudsync store is nil")
	}
	var raw string
	err := s.store.Reader.QueryRowContext(ctx,
		`SELECT value_json FROM server_config WHERE key = ?`, ConfigKey,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []MountConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load cloud mounts: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return []MountConfig{}, nil
	}
	var mounts []MountConfig
	if err := json.Unmarshal([]byte(raw), &mounts); err != nil {
		return nil, fmt.Errorf("decode cloud mounts: %w", err)
	}
	if mounts == nil {
		mounts = []MountConfig{}
	}
	return mounts, nil
}

func (s *Service) saveMountsLocked(ctx context.Context, mounts []MountConfig) error {
	if s.store == nil || s.store.Writer == nil {
		return errors.New("cloudsync store is nil")
	}
	if mounts == nil {
		mounts = []MountConfig{}
	}
	data, err := json.Marshal(mounts)
	if err != nil {
		return fmt.Errorf("encode cloud mounts: %w", err)
	}
	_, err = s.store.Writer.ExecContext(ctx, `
		INSERT INTO server_config (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value_json = excluded.value_json,
			updated_at = excluded.updated_at`,
		ConfigKey, string(data), time.Now().UTC().Unix(),
	)
	if err != nil {
		return fmt.Errorf("save cloud mounts: %w", err)
	}
	return nil
}
