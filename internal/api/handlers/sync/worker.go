package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	stdsync "sync"
	"time"

	"github.com/ambra-media/ambra/internal/api/dto"
	"github.com/ambra-media/ambra/internal/config"
	"github.com/ambra-media/ambra/internal/core/budget"
	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

type limitedSyncOutputBuffer struct {
	mu    stdsync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedSyncOutputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedSyncOutputBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// SetBudget attaches a background budget Pool to throttle concurrent offline sync transcodes.
func (h *Handler) SetBudget(pool *budget.Pool) {
	h.mu.Lock()
	h.budgetPool = pool
	h.mu.Unlock()
}

// SetFFmpegPath overrides the FFmpeg binary path used by the background sync transcode worker.
func (h *Handler) SetFFmpegPath(path string) {
	h.mu.Lock()
	h.ffmpegPath = strings.TrimSpace(path)
	h.mu.Unlock()
}

// SetTranscodeManager attaches a transcode.Manager so offline sync transcoding can use detected hardware encoders.
func (h *Handler) SetTranscodeManager(mgr *transcode.Manager) {
	h.mu.Lock()
	h.transcodeMgr = mgr
	h.mu.Unlock()
}

// SetHWCapabilities injects hardware capabilities directly for offline sync transcoding (primarily for tests/overrides).
func (h *Handler) SetHWCapabilities(caps *transcode.HWCapabilities) {
	h.mu.Lock()
	h.hwCaps = caps
	h.mu.Unlock()
}

// SetStreamResolverWithHeaders attaches an optional stream resolver for remote sources.
func (h *Handler) SetStreamResolverWithHeaders(fn func(ctx context.Context, rawPath string) (*plugins.StreamResolveResult, error)) {
	h.mu.Lock()
	h.streamResolverWithHeaders = fn
	h.mu.Unlock()
}

func (h *Handler) resolveHWCapabilities(ctx context.Context) *transcode.HWCapabilities {
	h.mu.RLock()
	caps := h.hwCaps
	mgr := h.transcodeMgr
	h.mu.RUnlock()
	if caps != nil {
		return caps
	}
	if mgr != nil {
		return mgr.Capabilities(ctx)
	}
	return nil
}

func (h *Handler) isSyncItemHDR(ctx context.Context, itemID string) bool {
	libRepo := h.getLibraryRepo()
	if libRepo == nil || strings.TrimSpace(itemID) == "" {
		return false
	}
	sources, err := libRepo.GetMediaSourcesByItemID(ctx, itemID)
	if err != nil {
		return false
	}
	for _, src := range sources {
		for _, st := range src.Streams {
			if !strings.EqualFold(st.StreamType, "Video") {
				continue
			}
			if isSyncHDRVideoRange(st.VideoRange) || isSyncHDRVideoRange(st.VideoRangeType) {
				return true
			}
		}
	}
	return false
}

func isSyncHDRVideoRange(val string) bool {
	up := strings.ToUpper(strings.TrimSpace(val))
	if up == "" || up == "SDR" {
		return false
	}
	return strings.Contains(up, "HDR") || strings.Contains(up, "HLG") || strings.Contains(up, "DOVI") || strings.Contains(up, "PQ")
}

func (h *Handler) getBudgetPool() *budget.Pool {
	h.mu.RLock()
	p := h.budgetPool
	h.mu.RUnlock()
	return p
}

func (h *Handler) resolveFFmpegBinary() string {
	h.mu.RLock()
	override := h.ffmpegPath
	cfg := h.cfg
	h.mu.RUnlock()
	return resolveFFmpegBinaryFrom(override, cfg)
}

func (h *Handler) resolveFFmpegBinaryLocked() string {
	return resolveFFmpegBinaryFrom(h.ffmpegPath, h.cfg)
}

func resolveFFmpegBinaryFrom(override string, cfg *config.Config) string {
	candidate := strings.TrimSpace(override)
	if candidate == "" && cfg != nil {
		candidate = strings.TrimSpace(cfg.Snapshot().FFmpegPath)
	}
	if candidate == "" {
		candidate = "ffmpeg"
	}
	resolved, err := exec.LookPath(candidate)
	if err != nil {
		return ""
	}
	return resolved
}

func (h *Handler) isWorkerRunning() bool {
	h.workerMu.Lock()
	running := h.workerRunning
	h.workerMu.Unlock()
	return running
}

func canTranscodeSourceWithFFmpeg(srcPath, ffmpegBin string) bool {
	srcPath = strings.TrimSpace(srcPath)
	if srcPath == "" {
		return false
	}
	if !isSyncHTTPURL(srcPath) {
		fi, err := os.Stat(srcPath)
		if err != nil || fi.IsDir() {
			return false
		}
	}
	return ffmpegBin != ""
}

func (h *Handler) canTranscodeSource(srcPath string) bool {
	return canTranscodeSourceWithFFmpeg(srcPath, h.resolveFFmpegBinary())
}

func (h *Handler) canTranscodeSourceLocked(srcPath string) bool {
	return canTranscodeSourceWithFFmpeg(srcPath, h.resolveFFmpegBinaryLocked())
}

func (h *Handler) canQueueTranscode(srcPath string) bool {
	if !h.isWorkerRunning() {
		return false
	}
	return h.canTranscodeSource(srcPath)
}

func needsSyncTranscode(quality string, bitrate int) (bool, int) {
	q := strings.ToLower(strings.TrimSpace(quality))
	if bitrate <= 0 && (q == "" || q == "original") {
		return false, 0
	}
	if bitrate > 0 {
		if bitrate > maxSyncBitrate {
			bitrate = maxSyncBitrate
		}
		return true, bitrate
	}
	switch q {
	case "high", "1080p":
		return true, 8_000_000
	case "medium", "720p":
		return true, 4_000_000
	case "low", "480p":
		return true, 1_500_000
	default:
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			if n > maxSyncBitrate {
				n = maxSyncBitrate
			}
			return true, n
		}
		return true, 4_000_000
	}
}

func isSyncHTTPURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

// StartWorker launches the background offline sync transcoding worker loop.
// Safe to call multiple times; subsequent calls while running are no-ops.
func (h *Handler) StartWorker(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	h.workerMu.Lock()
	if h.workerRunning {
		h.workerMu.Unlock()
		return
	}
	wCtx, cancel := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	h.workerRunning = true
	h.workerCancel = cancel
	h.workerWake = wake
	h.activeCancels = make(map[string]context.CancelFunc)
	h.workerWg.Add(1)
	h.workerMu.Unlock()

	// Recover any interrupted "Converting" items from a previous run back to "Queued".
	hasQueued := false
	h.mu.Lock()
	changed := false
	for i := range h.state.JobItems {
		if h.state.JobItems[i].Status == "Converting" {
			h.state.JobItems[i].Status = "Queued"
			h.state.JobItems[i].Progress = 0
			h.recomputeJobLocked(h.state.JobItems[i].JobId)
			changed = true
		}
		if h.state.JobItems[i].Status == "Queued" {
			hasQueued = true
		}
	}
	if changed {
		_ = h.saveStateLocked(wCtx)
	}
	h.mu.Unlock()

	go func() {
		defer h.workerWg.Done()
		h.runWorkerLoop(wCtx, wake)
	}()

	if hasQueued {
		h.wakeWorker()
	}
}

// StopWorker gracefully stops the background sync transcoding worker and waits for in-flight processes to exit.
func (h *Handler) StopWorker() {
	h.workerMu.Lock()
	if !h.workerRunning {
		h.workerMu.Unlock()
		return
	}
	cancel := h.workerCancel
	cancels := make([]context.CancelFunc, 0, len(h.activeCancels))
	for _, fn := range h.activeCancels {
		if fn != nil {
			cancels = append(cancels, fn)
		}
	}
	h.activeCancels = nil
	h.workerRunning = false
	h.workerCancel = nil
	h.workerWake = nil
	h.workerMu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	if cancel != nil {
		cancel()
	}
	h.workerWg.Wait()
}

func (h *Handler) wakeWorker() {
	h.workerMu.Lock()
	wake := h.workerWake
	running := h.workerRunning
	h.workerMu.Unlock()
	if !running || wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (h *Handler) registerActiveCancel(jobItemID string, cancel context.CancelFunc) {
	h.workerMu.Lock()
	if h.workerRunning && h.activeCancels != nil {
		h.activeCancels[jobItemID] = cancel
	} else if cancel != nil {
		cancel()
	}
	h.workerMu.Unlock()
}

func (h *Handler) unregisterActiveCancel(jobItemID string) {
	h.workerMu.Lock()
	if h.activeCancels != nil {
		delete(h.activeCancels, jobItemID)
	}
	h.workerMu.Unlock()
}

func (h *Handler) cancelActiveTranscodeItems(jobItemIDs ...string) {
	if len(jobItemIDs) == 0 {
		return
	}
	h.workerMu.Lock()
	var fns []context.CancelFunc
	for _, id := range jobItemIDs {
		if h.activeCancels != nil {
			if fn, ok := h.activeCancels[id]; ok {
				delete(h.activeCancels, id)
				if fn != nil {
					fns = append(fns, fn)
				}
			}
		}
	}
	h.workerMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (h *Handler) syncCacheDir() string {
	if h.cfg == nil {
		return ""
	}
	dataDir := strings.TrimSpace(h.cfg.Snapshot().DataDir)
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "cache", "sync")
}

func (h *Handler) resolveSafeSyncCacheTarget(target string) (string, bool) {
	cacheDir := h.syncCacheDir()
	target = strings.TrimSpace(target)
	if cacheDir == "" || target == "" {
		return "", false
	}
	realCache, err := filepath.EvalSymlinks(cacheDir)
	if err != nil {
		realCache, err = filepath.Abs(cacheDir)
		if err != nil {
			return "", false
		}
	}
	realCache = filepath.Clean(realCache)

	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		parentReal, pErr := filepath.EvalSymlinks(filepath.Dir(target))
		if pErr != nil {
			return "", false
		}
		realTarget = filepath.Join(parentReal, filepath.Base(target))
	}
	realTarget = filepath.Clean(realTarget)

	rel, err := filepath.Rel(realCache, realTarget)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return realTarget, true
}

func (h *Handler) cleanupSyncCacheFiles(paths ...string) {
	for _, p := range paths {
		if safePath, ok := h.resolveSafeSyncCacheTarget(p); ok {
			_ = os.Remove(safePath)
			_ = os.Remove(safePath + ".tmp")
		}
	}
}

func (h *Handler) cleanupSyncJobCacheDir(jobID string) {
	cacheDir := h.syncCacheDir()
	jobID = strings.TrimSpace(jobID)
	if cacheDir == "" || jobID == "" || strings.ContainsAny(jobID, `/\`) || jobID == "." || jobID == ".." {
		return
	}
	jobDir := filepath.Join(cacheDir, jobID)
	if safeDir, ok := h.resolveSafeSyncCacheTarget(jobDir); ok {
		_ = os.RemoveAll(safeDir)
	}
}

type queuedSyncWork struct {
	job       SyncJob
	jobItem   SyncJobItem
	srcPath   string
	mediaType string
	bitrate   int
}

func (h *Handler) nextQueuedWork(ctx context.Context) (*queuedSyncWork, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	jobByID := make(map[string]SyncJob, len(h.state.Jobs))
	for _, j := range h.state.Jobs {
		jobByID[j.Id] = j
	}

	for i := range h.state.JobItems {
		ji := &h.state.JobItems[i]
		if ji.Status != "Queued" {
			continue
		}
		j, ok := jobByID[ji.JobId]
		if !ok || strings.EqualFold(j.Status, "Cancelled") {
			continue
		}
		srcPath := strings.TrimSpace(ji.SourcePath)
		mediaType := strings.TrimSpace(ji.MediaType)
		if srcPath == "" {
			if libRepo := h.libRepo; libRepo != nil && ji.ItemId != "" {
				if rec, err := libRepo.GetItemRecordByID(ctx, ji.ItemId); err == nil && rec != nil {
					srcPath = strings.TrimSpace(rec.Path)
					if mediaType == "" {
						mediaType = rec.MediaType
					}
				}
			}
		}
		_, targetBitrate := needsSyncTranscode(j.Quality, j.Bitrate)
		if targetBitrate <= 0 {
			targetBitrate = 4_000_000
		}
		if srcPath == "" {
			// Virtual placeholder item without physical source: mark ready directly so queue never stalls.
			ji.Status = "ReadyToTransfer"
			ji.Progress = 100
			h.recomputeJobLocked(j.Id)
			_ = h.saveStateLocked(ctx)
			continue
		}
		return &queuedSyncWork{
			job:       j,
			jobItem:   *ji,
			srcPath:   srcPath,
			mediaType: mediaType,
			bitrate:   targetBitrate,
		}, true
	}
	return nil, false
}

func (h *Handler) runWorkerLoop(ctx context.Context, wake <-chan struct{}) {
	for {
		if ctx.Err() != nil {
			return
		}
		for {
			if ctx.Err() != nil {
				return
			}
			work, ok := h.nextQueuedWork(ctx)
			if !ok {
				break
			}
			h.processQueuedSyncItem(ctx, work)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

func (h *Handler) processQueuedSyncItem(ctx context.Context, work *queuedSyncWork) {
	if work == nil {
		return
	}
	pool := h.getBudgetPool()
	if pool != nil {
		if err := pool.Acquire(ctx, 1); err != nil {
			return
		}
		defer pool.Release(1)
	}

	if userRepo := h.getUserRepo(); userRepo != nil && strings.TrimSpace(work.job.UserId) != "" {
		u, uErr := userRepo.GetUserByID(ctx, guid.Normalize(work.job.UserId))
		if uErr != nil || u == nil || u.IsDisabled || u.Policy.IsDisabled {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "sync user missing or disabled")
			return
		}
		if !u.IsAdmin && !u.Policy.IsAdministrator {
			if !u.Policy.EnableContentDownloading {
				h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "content downloading disabled for user")
				return
			}
			if !canUserTranscodeSyncMedia(u, work.mediaType) {
				h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "sync transcoding disabled for user")
				return
			}
		}
	}

	ffmpegBin := h.resolveFFmpegBinary()
	if ffmpegBin == "" {
		if strings.EqualFold(filepath.Ext(strings.TrimSpace(work.srcPath)), ".strm") || isSyncHTTPURL(work.srcPath) {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "ffmpeg is required to sync remote or strm media")
			return
		}
		// Smooth fallback when FFmpeg becomes unavailable at runtime.
		h.mu.Lock()
		if !h.isJobCancelledLocked(work.job.Id) {
			for i := range h.state.JobItems {
				if h.state.JobItems[i].Id == work.jobItem.Id && h.state.JobItems[i].Status == "Queued" {
					h.state.JobItems[i].OutputPath = work.srcPath
					h.state.JobItems[i].Status = "ReadyToTransfer"
					h.state.JobItems[i].Progress = 100
					h.recomputeJobLocked(work.job.Id)
					_ = h.saveStateLocked(ctx)
					break
				}
			}
		}
		h.mu.Unlock()
		return
	}

	itemCtx, itemCancel := context.WithTimeout(ctx, h.getTranscodeTimeout())
	h.registerActiveCancel(work.jobItem.Id, itemCancel)
	defer func() {
		h.unregisterActiveCancel(work.jobItem.Id)
		itemCancel()
	}()

	// Transition Queued -> Converting
	stillActive := false
	h.mu.Lock()
	if !h.isJobCancelledLocked(work.job.Id) {
		for i := range h.state.JobItems {
			if h.state.JobItems[i].Id == work.jobItem.Id && h.state.JobItems[i].Status == "Queued" {
				h.state.JobItems[i].Status = "Converting"
				h.state.JobItems[i].Progress = 10
				h.recomputeJobLocked(work.job.Id)
				_ = h.saveStateLocked(itemCtx)
				stillActive = true
				break
			}
		}
	}
	h.mu.Unlock()
	if !stillActive || itemCtx.Err() != nil {
		return
	}

	cacheDir := h.syncCacheDir()
	if cacheDir == "" {
		h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "missing DataDir for sync cache")
		return
	}
	jobDir := filepath.Join(cacheDir, work.job.Id)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, err.Error())
		return
	}
	finalOut := filepath.Join(jobDir, work.jobItem.Id+".mp4")
	tmpOut := finalOut + ".tmp"
	_ = os.Remove(tmpOut)

	ffInput := strings.TrimSpace(work.srcPath)
	var inputHeaders map[string]string
	if strings.EqualFold(filepath.Ext(ffInput), ".strm") {
		realStrm, sErr := h.resolveSafeSyncLocalInput(itemCtx, ffInput, true)
		if sErr != nil {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, sErr.Error())
			return
		}
		h.mu.RLock()
		resolver := h.streamResolverWithHeaders
		h.mu.RUnlock()
		if resolver == nil {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "no stream resolver configured for strm media")
			return
		}
		resolveCtx := plugins.WithStreamUserID(itemCtx, guid.Normalize(work.job.UserId))
		res, rErr := resolver(resolveCtx, realStrm)
		if rErr != nil || res == nil || !isSyncHTTPURL(strings.TrimSpace(res.URL)) {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "failed to resolve strm media to remote http stream")
			return
		}
		ffInput = strings.TrimSpace(res.URL)
		inputHeaders = res.Headers
	}
	if isSyncHTTPURL(ffInput) {
		allowLoopback := h.isAllowedStrmLoopback(ffInput)
		var valErr error
		if allowLoopback {
			valErr = netutil.ValidateRemoteURL(ffInput, true)
		} else {
			valErr = netutil.ValidateRemoteURLNoLoopback(ffInput, true)
		}
		if valErr != nil {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, valErr.Error())
			return
		}
		proxy, pErr := transcode.StartLoopbackStreamProxy(transcode.LoopbackProxyOptions{
			TargetURL:        ffInput,
			Headers:          inputHeaders,
			AllowPrivateLAN:  true,
			DisallowLoopback: !allowLoopback,
		})
		if pErr != nil {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, pErr.Error())
			return
		}
		defer proxy.Close()
		ffInput = proxy.URL()
	} else {
		realLocal, lErr := h.resolveSafeSyncLocalInput(itemCtx, ffInput, false)
		if lErr != nil {
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, lErr.Error())
			return
		}
		ffInput = realLocal
	}

	isAudio := strings.EqualFold(strings.TrimSpace(work.mediaType), "Audio")
	var caps *transcode.HWCapabilities
	isHDR := false
	if !isAudio {
		caps = h.resolveHWCapabilities(itemCtx)
		isHDR = h.isSyncItemHDR(itemCtx, work.jobItem.ItemId)
	}

	args := netutil.FilterFFmpegArgs(ffmpegBin, buildSyncFFmpegArgsWithHWAndQuality(ffInput, tmpOut, work.mediaType, work.job.Quality, work.bitrate, caps, isHDR))
	runFFmpeg := func(ffArgs []string) ([]byte, error) {
		cmd := exec.CommandContext(itemCtx, ffmpegBin, ffArgs...)
		cmd.WaitDelay = 500 * time.Millisecond
		outBuf := &limitedSyncOutputBuffer{limit: 64 * 1024}
		cmd.Stdout = outBuf
		cmd.Stderr = outBuf
		err := cmd.Run()
		return outBuf.Bytes(), err
	}
	outBytes, runErr := runFFmpeg(args)
	if runErr != nil && itemCtx.Err() == nil && !isAudio && caps != nil && caps.SelectVideoEncoder("h264") != "libx264" {
		_ = os.Remove(tmpOut)
		slog.Warn("sync: hardware ffmpeg transcode failed, retrying with software libx264",
			"job_id", work.job.Id,
			"job_item_id", work.jobItem.Id,
			"encoder", caps.SelectVideoEncoder("h264"),
			"err", runErr,
		)
		swHDR := isHDR && syncSupportsSoftwareTonemap(caps)
		swArgs := netutil.FilterFFmpegArgs(ffmpegBin, buildSyncFFmpegArgsWithHWAndQuality(ffInput, tmpOut, work.mediaType, work.job.Quality, work.bitrate, nil, swHDR))
		outBytes, runErr = runFFmpeg(swArgs)
	}
	if itemCtx.Err() != nil {
		_ = os.Remove(tmpOut)
		_ = os.Remove(finalOut)
		if errors.Is(itemCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			slog.Warn("sync: background ffmpeg transcode timed out",
				"job_id", work.job.Id,
				"job_item_id", work.jobItem.Id,
			)
			h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "sync transcode timed out")
		}
		return
	}
	if runErr != nil {
		_ = os.Remove(tmpOut)
		slog.Warn("sync: background ffmpeg transcode failed",
			"job_id", work.job.Id,
			"job_item_id", work.jobItem.Id,
			"err", runErr,
			"stderr", strings.TrimSpace(string(outBytes)),
		)
		h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, runErr.Error())
		return
	}
	if fi, stErr := os.Stat(tmpOut); stErr != nil || fi.IsDir() {
		_ = os.Remove(tmpOut)
		h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, "transcode produced no output file")
		return
	}
	if err := os.Rename(tmpOut, finalOut); err != nil {
		_ = os.Remove(tmpOut)
		h.markSyncItemFailed(ctx, work.job.Id, work.jobItem.Id, err.Error())
		return
	}

	// Transition Converting -> ReadyToTransfer with OutputPath pointing to <DataDir>/cache/sync/<jobId>/<jobItemId>.mp4
	updated := false
	h.mu.Lock()
	if !h.isJobCancelledLocked(work.job.Id) {
		for i := range h.state.JobItems {
			if h.state.JobItems[i].Id == work.jobItem.Id {
				if h.state.JobItems[i].Status == "Removing" || h.state.JobItems[i].Status == "Cancelled" {
					break
				}
				h.state.JobItems[i].OutputPath = finalOut
				h.state.JobItems[i].Transcoded = true
				h.state.JobItems[i].Status = "ReadyToTransfer"
				h.state.JobItems[i].Progress = 100
				h.state.JobItems[i].ErrorMessage = ""
				h.recomputeJobLocked(work.job.Id)
				_ = h.saveStateLocked(ctx)
				updated = true
				break
			}
		}
	}
	h.mu.Unlock()
	if !updated {
		// Job or item was deleted or cancelled while transcoding finished; remove orphan file immediately.
		_ = os.Remove(finalOut)
	}
}

func (h *Handler) isJobCancelledLocked(jobID string) bool {
	j, ok := h.findJobLocked(jobID)
	return !ok || strings.EqualFold(j.Status, "Cancelled")
}

func (h *Handler) markSyncItemFailed(ctx context.Context, jobID, jobItemID, reason string) {
	reason = strings.TrimSpace(reason)
	slog.Warn("sync: job item failed",
		"job_id", jobID,
		"job_item_id", jobItemID,
		"reason", reason,
	)
	h.mu.Lock()
	if !h.isJobCancelledLocked(jobID) {
		for i := range h.state.JobItems {
			if h.state.JobItems[i].Id == jobItemID {
				if h.state.JobItems[i].Status == "Cancelled" || h.state.JobItems[i].Status == "Removing" {
					break
				}
				h.state.JobItems[i].Status = "Failed"
				h.state.JobItems[i].OutputPath = ""
				h.state.JobItems[i].Progress = 0
				h.state.JobItems[i].ErrorMessage = reason
				h.recomputeJobLocked(jobID)
				_ = h.saveStateLocked(ctx)
				break
			}
		}
	}
	h.mu.Unlock()
}

func isSyncPathWithinDir(rootDir, targetFile string) bool {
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

func (h *Handler) resolveSafeSyncLocalInput(ctx context.Context, rawPath string, allowStrm bool) (string, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || strings.Contains(rawPath, "://") || strings.HasPrefix(strings.ToLower(rawPath), "data:") {
		return "", errors.New("unsupported sync input scheme")
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return "", err
	}
	lfi, err := os.Lstat(absPath)
	if err != nil || lfi.IsDir() {
		return "", errors.New("sync source is not a regular file")
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", errors.New("sync source symlink could not be resolved")
	}
	realPath = filepath.Clean(realPath)
	if !allowStrm && strings.EqualFold(filepath.Ext(realPath), ".strm") {
		return "", errors.New("invalid sync source path")
	}
	fi, err := os.Stat(realPath)
	if err != nil || fi.IsDir() || !fi.Mode().IsRegular() {
		return "", errors.New("sync source is not a regular file")
	}

	libRepo := h.getLibraryRepo()
	if libRepo == nil {
		return "", errors.New("library repository is not configured")
	}
	libs, err := libRepo.ListLibraries(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list registered libraries: %w", err)
	}
	if len(libs) == 0 {
		return "", errors.New("sync source path is outside registered libraries")
	}
	for _, lib := range libs {
		for _, rawRoot := range lib.Paths {
			rawRoot = strings.TrimSpace(rawRoot)
			if rawRoot == "" {
				continue
			}
			realRoot, rErr := filepath.EvalSymlinks(rawRoot)
			if rErr != nil {
				realRoot, rErr = filepath.Abs(rawRoot)
				if rErr != nil {
					continue
				}
			}
			if isSyncPathWithinDir(realRoot, realPath) {
				return realPath, nil
			}
		}
	}
	return "", errors.New("sync source path is outside registered libraries")
}

func syncSupportsSoftwareTonemap(caps *transcode.HWCapabilities) bool {
	return caps == nil || len(caps.Filters) == 0 || (caps.HasFilter("zscale") && caps.HasFilter("tonemap"))
}

func syncHWAccelForEncoder(encoder string) string {
	switch {
	case strings.HasSuffix(encoder, "_vaapi"):
		return "vaapi"
	case strings.HasSuffix(encoder, "_nvenc"):
		return "cuda"
	case strings.HasSuffix(encoder, "_qsv"):
		return "qsv"
	case strings.HasSuffix(encoder, "_videotoolbox"):
		return "videotoolbox"
	case strings.HasSuffix(encoder, "_rkmpp"):
		return "rkmpp"
	case strings.HasSuffix(encoder, "_amf"):
		return "d3d11va"
	default:
		return ""
	}
}

func syncTargetResolution(quality string) (int, int) {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "high", "1080p":
		return 1920, 1080
	case "medium", "720p":
		return 1280, 720
	case "low", "480p":
		return 854, 480
	default:
		return 0, 0
	}
}

func buildSyncScaleFilter(maxW, maxH int, hwScale string) string {
	if maxW <= 0 || maxH <= 0 {
		return ""
	}
	if hwScale != "" {
		if hwScale == "scale_vaapi" {
			return fmt.Sprintf("scale_vaapi=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2", maxW, maxH)
		}
		return fmt.Sprintf("%s=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease", hwScale, maxW, maxH)
	}
	return fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2", maxW, maxH)
}

func buildSyncFFmpegArgs(inputPath, outPath, mediaType string, targetBitrate int) []string {
	return buildSyncFFmpegArgsWithHW(inputPath, outPath, mediaType, targetBitrate, nil, false)
}

func buildSyncFFmpegArgsWithHW(inputPath, outPath, mediaType string, targetBitrate int, caps *transcode.HWCapabilities, isHDR bool) []string {
	return buildSyncFFmpegArgsWithHWAndQuality(inputPath, outPath, mediaType, "", targetBitrate, caps, isHDR)
}

func buildSyncFFmpegArgsWithHWAndQuality(inputPath, outPath, mediaType, quality string, targetBitrate int, caps *transcode.HWCapabilities, isHDR bool) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-y"}

	isAudio := strings.EqualFold(strings.TrimSpace(mediaType), "Audio")
	encoder := "libx264"
	hwAccel := ""
	tonemapFilter := ""
	hwTonemap := false
	hwSurfacePipeline := false
	maxW, maxH := syncTargetResolution(quality)
	needsScale := !isAudio && maxW > 0 && maxH > 0
	hwScaleFilter := ""

	if !isAudio {
		if caps != nil {
			if sel := caps.SelectVideoEncoder("h264"); sel != "" {
				encoder = sel
			}
		}
		hwAccel = syncHWAccelForEncoder(encoder)
		if needsScale && caps != nil {
			switch {
			case hwAccel == "vaapi" && caps.HasFilter("scale_vaapi"):
				hwScaleFilter = "scale_vaapi"
			case hwAccel == "qsv" && caps.HasFilter("scale_qsv"):
				hwScaleFilter = "scale_qsv"
			case hwAccel == "cuda" && caps.HasFilter("scale_cuda"):
				hwScaleFilter = "scale_cuda"
			case hwAccel == "rkmpp" && caps.HasFilter("scale_rkrga"):
				hwScaleFilter = "scale_rkrga"
			}
		}
		if isHDR {
			switch {
			case hwAccel == "vaapi" && caps != nil && (len(caps.Filters) == 0 || caps.HasFilter("tonemap_vaapi")):
				tonemapFilter = "tonemap_vaapi=format=nv12:matrix=bt709:primaries=bt709:transfer=bt709"
				hwTonemap = true
			case hwAccel == "qsv" && caps != nil && caps.HasFilter("vpp_qsv"):
				tonemapFilter = "vpp_qsv=tonemap=1:format=nv12"
				hwTonemap = true
			case hwAccel == "cuda" && caps != nil && caps.HasFilter("tonemap_cuda"):
				tonemapFilter = "tonemap_cuda=format=nv12:tonemap=hable"
				hwTonemap = true
			default:
				if syncSupportsSoftwareTonemap(caps) {
					pixFmt := "yuv420p"
					if hwAccel == "vaapi" || hwAccel == "qsv" || hwAccel == "rkmpp" {
						pixFmt = "nv12"
					}
					tonemapFilter = "zscale=t=linear:npl=100,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709,format=" + pixFmt
				}
				hwTonemap = false
			}
		}

		hwSurfacePipeline = hwAccel != "" && hwAccel != "videotoolbox" && hwAccel != "d3d11va" && (!isHDR || hwTonemap) && (!needsScale || hwScaleFilter != "" || hwTonemap)

		switch hwAccel {
		case "vaapi":
			vaapiDev := "/dev/dri/renderD128"
			if caps != nil && strings.TrimSpace(caps.VAAPIDevice) != "" {
				vaapiDev = caps.VAAPIDevice
			}
			args = append(args, "-vaapi_device", vaapiDev)
			if hwSurfacePipeline {
				args = append(args, "-hwaccel", "vaapi", "-hwaccel_device", vaapiDev, "-hwaccel_output_format", "vaapi")
			}
		case "cuda":
			if hwSurfacePipeline {
				args = append(args, "-hwaccel", "cuda", "-hwaccel_output_format", "cuda")
			}
		case "qsv":
			if hwSurfacePipeline {
				args = append(args, "-hwaccel", "qsv", "-hwaccel_output_format", "qsv")
			}
		case "videotoolbox":
			args = append(args, "-hwaccel", "videotoolbox")
		case "rkmpp":
			if hwSurfacePipeline {
				args = append(args, "-hwaccel", "rkmpp", "-hwaccel_output_format", "drm_prime")
			}
		}
	}

	if isSyncHTTPURL(inputPath) {
		args = append(args,
			"-protocol_whitelist", "http,https,tcp,tls,crypto",
			"-max_redirects", "0",
			"-rw_timeout", "15000000",
		)
	} else {
		args = append(args, "-protocol_whitelist", "file,pipe")
	}
	args = append(args, "-i", inputPath)

	if isAudio {
		audioBR := targetBitrate
		if audioBR <= 0 || audioBR > 320_000 {
			audioBR = 192_000
		}
		args = append(args,
			"-vn",
			"-c:a", "aac",
			"-b:a", strconv.Itoa(audioBR),
			"-movflags", "+faststart",
			"-f", "mp4",
			outPath,
		)
		return args
	}

	const audioBitrate = 128_000
	if targetBitrate > maxSyncBitrate {
		targetBitrate = maxSyncBitrate
	}
	videoBitrate := targetBitrate - audioBitrate
	if videoBitrate < 250_000 {
		videoBitrate = 250_000
	}

	var vfParts []string
	if isHDR && tonemapFilter != "" {
		vfParts = append(vfParts, tonemapFilter)
	}
	if needsScale {
		if hwSurfacePipeline && hwScaleFilter != "" {
			vfParts = append(vfParts, buildSyncScaleFilter(maxW, maxH, hwScaleFilter))
		} else if hwSurfacePipeline {
			swScale := buildSyncScaleFilter(maxW, maxH, "")
			switch hwAccel {
			case "cuda":
				vfParts = append(vfParts, "hwdownload,format=nv12", swScale, "hwupload_cuda")
			case "vaapi":
				vfParts = append(vfParts, "hwdownload,format=nv12", swScale, "format=nv12,hwupload")
			case "qsv":
				vfParts = append(vfParts, "hwdownload,format=nv12", swScale, "hwupload=extra_hw_frames=64")
			default:
				vfParts = append(vfParts, swScale)
			}
		} else {
			vfParts = append(vfParts, buildSyncScaleFilter(maxW, maxH, ""))
		}
	}
	if hwAccel == "vaapi" && !hwSurfacePipeline {
		vfParts = append(vfParts, "format=nv12,hwupload")
	}

	args = append(args, "-sn", "-c:v", encoder)
	if len(vfParts) > 0 {
		args = append(args, "-vf", strings.Join(vfParts, ","))
	}
	switch {
	case strings.HasPrefix(encoder, "libx"):
		args = append(args, "-preset", "veryfast", "-pix_fmt", "yuv420p")
	case strings.HasSuffix(encoder, "_nvenc"):
		args = append(args, "-preset", "p4")
		if !hwSurfacePipeline {
			args = append(args, "-pix_fmt", "yuv420p")
		}
	case strings.HasSuffix(encoder, "_videotoolbox"):
		args = append(args, "-pix_fmt", "yuv420p")
	case strings.HasSuffix(encoder, "_qsv"), strings.HasSuffix(encoder, "_rkmpp"):
		if !hwSurfacePipeline {
			args = append(args, "-pix_fmt", "nv12")
		}
	case strings.HasSuffix(encoder, "_vaapi"):
		// VAAPI hardware surfaces carry their own pixel format.
	default:
		args = append(args, "-pix_fmt", "yuv420p")
	}

	args = append(args,
		"-b:v", strconv.Itoa(videoBitrate),
		"-maxrate", strconv.Itoa(videoBitrate),
		"-bufsize", strconv.Itoa(videoBitrate*2),
		"-c:a", "aac",
		"-b:a", strconv.Itoa(audioBitrate),
		"-ac", "2",
		"-movflags", "+faststart",
		"-f", "mp4",
		outPath,
	)
	return args
}

// SubscribeEvents registers an EventLibraryChanged listener on bus so SyncNewContent jobs
// automatically pick up newly scanned library items.
func (h *Handler) SubscribeEvents(bus *eventbus.Bus) {
	if bus == nil {
		return
	}
	bus.Subscribe(eventbus.EventLibraryChanged, func(ctx context.Context, e eventbus.Event) {
		ids := extractSyncEventItemIDs(e.Payload)
		h.OnLibraryItemAdded(ctx, ids...)
	})
}

func extractSyncEventItemIDs(payload any) []string {
	switch v := payload.(type) {
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return []string{s}
		}
	case []string:
		return v
	case map[string]any:
		var out []string
		for _, k := range []string{"ItemId", "item_id", "Id"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		for _, k := range []string{"AddedItemIds", "ItemIds", "ItemsAdded"} {
			if list, ok := v[k].([]string); ok {
				out = append(out, list...)
			} else if rawList, ok := v[k].([]any); ok {
				for _, elem := range rawList {
					if s, ok := elem.(string); ok && strings.TrimSpace(s) != "" {
						out = append(out, strings.TrimSpace(s))
					}
				}
			}
		}
		return out
	}
	return nil
}

// OnLibraryItemAdded evaluates all active SyncNewContent jobs and appends newly added library items
// matching each job's ParentId or RequestedItemIds containers, honoring UnwatchedOnly, ItemLimit, and user RBAC.
func (h *Handler) OnLibraryItemAdded(ctx context.Context, itemIDs ...string) {
	if ctx == nil {
		ctx = context.Background()
	}
	libRepo := h.getLibraryRepo()
	if libRepo == nil {
		return
	}
	userRepo := h.getUserRepo()
	serverID := h.serverID()

	explicitHintSet := make(map[string]struct{}, len(itemIDs))
	for _, raw := range itemIDs {
		if norm := guid.Normalize(raw); norm != "" {
			explicitHintSet[norm] = struct{}{}
		}
	}

	h.mu.RLock()
	var syncNewJobs []SyncJob
	existingByJob := make(map[string]map[string]struct{})
	activeCountByJob := make(map[string]int)
	for _, j := range h.state.Jobs {
		if j.SyncNewContent && !strings.EqualFold(j.Status, "Cancelled") {
			cp := j
			if len(j.RequestedItemIds) > 0 {
				cp.RequestedItemIds = append([]string(nil), j.RequestedItemIds...)
			}
			syncNewJobs = append(syncNewJobs, cp)
			existingByJob[j.Id] = make(map[string]struct{})
		}
	}
	for _, ji := range h.state.JobItems {
		if set, ok := existingByJob[ji.JobId]; ok {
			if norm := guid.Normalize(ji.ItemId); norm != "" {
				set[norm] = struct{}{}
			}
			if !strings.EqualFold(ji.Status, "Cancelled") && !strings.EqualFold(ji.Status, "Removing") {
				activeCountByJob[ji.JobId]++
			}
		}
	}
	h.mu.RUnlock()

	if len(syncNewJobs) == 0 {
		return
	}

	var allAdded []SyncJobItem
	affectedJobs := make(map[string]struct{})
	queuedAny := false

	for _, job := range syncNewJobs {
		var jobUser *sqlite.UserRecord
		if userRepo != nil && strings.TrimSpace(job.UserId) != "" {
			u, err := userRepo.GetUserByID(ctx, guid.Normalize(job.UserId))
			if err != nil || u == nil || u.IsDisabled || u.Policy.IsDisabled {
				continue
			}
			if !u.IsAdmin && !u.Policy.IsAdministrator && !u.Policy.EnableContentDownloading {
				continue
			}
			jobUser = u
		}

		var candidateIDs []string
		seenExpanded := make(map[string]struct{})
		visitedContainers := make(map[string]struct{})

		expandRoot := func(rootID string) {
			rootID = strings.TrimSpace(rootID)
			if rootID == "" {
				return
			}
			if rec, err := libRepo.GetItemRecordByID(ctx, rootID); err == nil && rec != nil {
				if jobUser != nil && !jobUser.IsAdmin && !jobUser.Policy.IsAdministrator && !h.canUserAccessItemRecord(ctx, libRepo, jobUser, rec) {
					return
				}
				if isSyncContainerType(rec.Type) {
					h.expandSyncContainer(ctx, libRepo, serverID, job.UserId, jobUser, rec, visitedContainers, seenExpanded, &candidateIDs)
					return
				}
				if !rec.IsStrm && !strings.EqualFold(filepath.Ext(rec.Path), ".strm") {
					norm := guid.Normalize(rec.ID)
					if _, dup := seenExpanded[norm]; !dup {
						seenExpanded[norm] = struct{}{}
						candidateIDs = append(candidateIDs, rec.ID)
					}
				}
				return
			}
			// Root might be a Library ID (not in items table).
			if lib, libErr := libRepo.GetLibrary(ctx, rootID); libErr == nil && lib != nil {
				if jobUser != nil && !jobUser.IsAdmin && !jobUser.Policy.IsAdministrator && !libRepo.CanUserAccessLibrary(ctx, jobUser.Policy, lib.ID) {
					return
				}
				libFilter := sqlite.ItemFilter{
					ServerID:  serverID,
					LibraryID: lib.ID,
					Recursive: true,
					Limit:     maxSyncJobItemIDs,
				}
				applySyncUserPolicyToFilter(ctx, libRepo, jobUser, &libFilter)
				if items, _, qErr := libRepo.QueryItems(ctx, libFilter); qErr == nil {
					for _, it := range items {
						cRec, rErr := libRepo.GetItemRecordByID(ctx, it.Id)
						if rErr != nil || cRec == nil || isSyncContainerType(cRec.Type) || cRec.IsStrm || strings.EqualFold(filepath.Ext(cRec.Path), ".strm") {
							continue
						}
						if jobUser != nil && !jobUser.IsAdmin && !jobUser.Policy.IsAdministrator && !h.canUserAccessItemRecord(ctx, libRepo, jobUser, cRec) {
							continue
						}
						norm := guid.Normalize(cRec.ID)
						if _, dup := seenExpanded[norm]; !dup && len(candidateIDs) < maxSyncJobItemIDs {
							seenExpanded[norm] = struct{}{}
							candidateIDs = append(candidateIDs, cRec.ID)
						}
					}
				}
			}
		}

		if strings.TrimSpace(job.ParentId) != "" {
			expandRoot(job.ParentId)
		}
		for _, reqID := range job.RequestedItemIds {
			expandRoot(reqID)
		}
		// If job had neither ParentId nor container RequestedItemIds, allow explicit itemIDs within user's accessible libraries.
		if strings.TrimSpace(job.ParentId) == "" && len(job.RequestedItemIds) == 0 && len(explicitHintSet) > 0 {
			for _, rawID := range itemIDs {
				expandRoot(rawID)
			}
		}

		existingSet := existingByJob[job.Id]
		curCount := activeCountByJob[job.Id]
		totalJobItemsCount := len(existingSet)
		wantTC, _ := needsSyncTranscode(job.Quality, job.Bitrate)

		for _, cid := range candidateIDs {
			if totalJobItemsCount >= maxSyncJobItemIDs {
				break
			}
			if job.ItemLimit > 0 && curCount >= job.ItemLimit {
				break
			}
			normCID := guid.Normalize(cid)
			if normCID == "" {
				continue
			}
			if _, exists := existingSet[normCID]; exists {
				continue
			}
			itemDTO, err := libRepo.GetItemByID(ctx, serverID, job.UserId, cid)
			if err != nil || itemDTO == nil || strings.EqualFold(filepath.Ext(itemDTO.Path), ".strm") {
				continue
			}
			if wantTC && jobUser != nil && !canUserTranscodeSyncMedia(jobUser, itemDTO.MediaType) {
				continue
			}
			if job.UnwatchedOnly && h.isItemWatchedByUser(ctx, libRepo, job.UserId, cid, itemDTO) {
				continue
			}
			mediaSourceID := itemDTO.Id
			if len(itemDTO.MediaSources) > 0 && itemDTO.MediaSources[0].Id != "" {
				mediaSourceID = itemDTO.MediaSources[0].Id
			}
			itemName := itemDTO.Name
			if itemName == "" {
				itemName = fmt.Sprintf("Item %d", curCount+1)
			}
			ji := SyncJobItem{
				Id:          guid.New(),
				JobId:       job.Id,
				ItemId:      cid,
				ItemName:    itemName,
				TargetId:    job.TargetId,
				Status:      "ReadyToTransfer",
				OutputPath:  itemDTO.Path,
				SourcePath:  itemDTO.Path,
				MediaType:   itemDTO.MediaType,
				MediaSource: mediaSourceID,
			}
			if wantTC && h.canQueueTranscode(itemDTO.Path) {
				ji.Status = "Queued"
				ji.OutputPath = ""
				queuedAny = true
			}
			existingSet[normCID] = struct{}{}
			curCount++
			totalJobItemsCount++
			allAdded = append(allAdded, ji)
			affectedJobs[job.Id] = struct{}{}
		}
	}

	if len(allAdded) == 0 {
		return
	}

	h.mu.Lock()
	activeJobMap := make(map[string]bool, len(h.state.Jobs))
	jobUserByID := make(map[string]string, len(h.state.Jobs))
	jobLimitByID := make(map[string]int, len(h.state.Jobs))
	existingPair := make(map[string]struct{}, len(h.state.JobItems))
	itemsPerJob := make(map[string]int, len(h.state.Jobs))
	activeItemsPerJob := make(map[string]int, len(h.state.Jobs))
	itemsPerUser := make(map[string]int)
	for _, j := range h.state.Jobs {
		jobUserByID[j.Id] = guid.Normalize(j.UserId)
		jobLimitByID[j.Id] = j.ItemLimit
		if j.SyncNewContent && !strings.EqualFold(j.Status, "Cancelled") {
			activeJobMap[j.Id] = true
		}
	}
	for _, ji := range h.state.JobItems {
		existingPair[ji.JobId+":"+guid.Normalize(ji.ItemId)] = struct{}{}
		itemsPerJob[ji.JobId]++
		if !strings.EqualFold(ji.Status, "Cancelled") && !strings.EqualFold(ji.Status, "Removing") {
			activeItemsPerJob[ji.JobId]++
		}
		if uid := jobUserByID[ji.JobId]; uid != "" {
			itemsPerUser[uid]++
		}
	}
	totalJobItems := len(h.state.JobItems)
	insertedJobs := make(map[string]struct{})
	queuedInserted := false
	for _, ji := range allAdded {
		if totalJobItems >= maxSyncTotalJobItems {
			break
		}
		key := ji.JobId + ":" + guid.Normalize(ji.ItemId)
		if !activeJobMap[ji.JobId] {
			continue
		}
		if _, dup := existingPair[key]; dup {
			continue
		}
		if itemsPerJob[ji.JobId] >= maxSyncJobItemIDs {
			continue
		}
		if lim := jobLimitByID[ji.JobId]; lim > 0 && activeItemsPerJob[ji.JobId] >= lim {
			continue
		}
		uid := jobUserByID[ji.JobId]
		if uid != "" && itemsPerUser[uid] >= maxSyncJobItemsPerUser {
			continue
		}
		existingPair[key] = struct{}{}
		itemsPerJob[ji.JobId]++
		activeItemsPerJob[ji.JobId]++
		if uid != "" {
			itemsPerUser[uid]++
		}
		totalJobItems++
		h.state.JobItems = append(h.state.JobItems, ji)
		insertedJobs[ji.JobId] = struct{}{}
		if ji.Status == "Queued" {
			queuedInserted = true
		}
	}
	if len(insertedJobs) > 0 {
		for jid := range insertedJobs {
			h.recomputeJobLocked(jid)
		}
		_ = h.saveStateLocked(ctx)
	}
	h.mu.Unlock()

	if len(insertedJobs) > 0 && queuedAny && queuedInserted {
		h.wakeWorker()
	}
}

func (h *Handler) isItemWatchedByUser(ctx context.Context, libRepo *sqlite.LibraryRepo, userID, itemID string, itemDTO *dto.BaseItemDto) bool {
	if itemDTO != nil && itemDTO.UserData != nil {
		return itemDTO.UserData.Played
	}
	if libRepo != nil && strings.TrimSpace(userID) != "" {
		if ud, err := libRepo.GetUserItemData(ctx, userID, itemID); err == nil && ud != nil {
			return ud.Played
		}
	}
	return false
}
