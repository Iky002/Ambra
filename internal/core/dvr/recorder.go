package dvr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ambra-media/ambra/internal/core/transcode"
	"github.com/ambra-media/ambra/internal/pkg/eventbus"
	"github.com/ambra-media/ambra/internal/pkg/netutil"
)

const (
	maxFinishedEntries         = 500
	defaultGracefulStopTimeout = 3 * time.Second
)

// Status represents the lifecycle state of a DVR recording job.
type Status string

const (
	StatusRecording Status = "Recording"
	StatusCompleted Status = "Completed"
	StatusFailed    Status = "Failed"
	StatusCancelled Status = "Cancelled"
)

var (
	ErrInvalidJob        = errors.New("dvr: invalid recording job")
	ErrAlreadyRecording  = errors.New("dvr: timer is already recording")
	ErrRecordingNotFound = errors.New("dvr: active recording not found")
	ErrRecorderClosed    = errors.New("dvr: recorder is closed")
)

// RecordingJob describes a Live TV recording task to execute.
type RecordingJob struct {
	TimerID        string
	ChannelName    string
	ProgramName    string
	StreamURL      string
	UserAgent      string
	Duration       time.Duration
	DenyPrivateLAN bool
}

// RecordingState captures the runtime state of a recording task.
type RecordingState struct {
	Job        RecordingJob
	OutputPath string
	Status     Status
	StartedAt  time.Time
	EndedAt    time.Time
	Error      string
}

// Options configures a Recorder instance.
type Options struct {
	DataDir     string
	FFmpegPath  string
	Bus         *eventbus.Bus
	Logger      *slog.Logger
	ArgsBuilder func(job RecordingJob, outFile string) []string
}

type recordingEntry struct {
	state           RecordingState
	cmd             *exec.Cmd
	proxy           *transcode.LoopbackStreamProxy
	stdinMu         sync.Mutex
	stdin           io.WriteCloser
	cancel          context.CancelFunc
	stopOnce        sync.Once
	cancelled       bool
	deadlineReached bool
	done            chan struct{}
}

func (e *recordingEntry) closeStdin() {
	if e == nil {
		return
	}
	e.stdinMu.Lock()
	s := e.stdin
	e.stdin = nil
	e.stdinMu.Unlock()
	if s != nil {
		_ = s.Close()
	}
}

func (e *recordingEntry) sendQuitAndCloseStdin() {
	if e == nil {
		return
	}
	e.stdinMu.Lock()
	s := e.stdin
	e.stdin = nil
	e.stdinMu.Unlock()
	if s != nil {
		_, _ = io.WriteString(s, "q\n")
		_ = s.Close()
	}
}

// Recorder manages active and historical Live TV recording tasks backed by ffmpeg.
type Recorder struct {
	recordingsDir   string
	ffmpegPath      string
	bus             *eventbus.Bus
	logger          *slog.Logger
	argsBuilder     func(job RecordingJob, outFile string) []string
	gracefulTimeout time.Duration
	deadlinePad     time.Duration

	mu         sync.RWMutex
	entries    map[string]*recordingEntry
	onFinished func(ctx context.Context, state RecordingState)
	closed     bool
	wg         sync.WaitGroup
}

// DefaultArgsBuilder builds the standard ffmpeg remux command arguments.
func DefaultArgsBuilder(job RecordingJob, outFile string) []string {
	args := []string{
		"-y",
		"-protocol_whitelist", "http,https,tcp,tls,crypto",
		"-max_redirects", "0",
		"-rw_timeout", "15000000",
		"-i", job.StreamURL,
	}
	if job.Duration > 0 {
		sec := int(math.Ceil(job.Duration.Seconds()))
		if sec < 1 {
			sec = 1
		}
		args = append(args, "-t", strconv.Itoa(sec))
	}
	args = append(args, "-c", "copy", outFile)
	return args
}

// NewRecorder creates a new DVR Recorder.
func NewRecorder(opts Options) *Recorder {
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	ffmpegPath := opts.FFmpegPath
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	argsBuilder := opts.ArgsBuilder
	if argsBuilder == nil {
		argsBuilder = DefaultArgsBuilder
	}
	return &Recorder{
		recordingsDir:   filepath.Join(dataDir, "recordings"),
		ffmpegPath:      ffmpegPath,
		bus:             opts.Bus,
		logger:          logger,
		argsBuilder:     argsBuilder,
		gracefulTimeout: defaultGracefulStopTimeout,
		deadlinePad:     2 * time.Minute,
		entries:         make(map[string]*recordingEntry),
	}
}

// RecordingsDir returns the directory where recorded files are written.
func (r *Recorder) RecordingsDir() string {
	return r.recordingsDir
}

// SetOnFinished registers a callback invoked after a recording process finishes
// (Completed, Failed, or Cancelled). The callback is invoked without holding r.mu.
func (r *Recorder) SetOnFinished(fn func(ctx context.Context, state RecordingState)) {
	r.mu.Lock()
	r.onFinished = fn
	r.mu.Unlock()
}

// StartRecording launches an ffmpeg process to record the given job.
func (r *Recorder) StartRecording(ctx context.Context, job RecordingJob) (*RecordingState, error) {
	if strings.TrimSpace(job.TimerID) == "" {
		return nil, ErrInvalidJob
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := time.Now().UTC()
	outFile := filepath.Join(r.recordingsDir, buildOutputFilename(job, now))

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrRecorderClosed
	}
	if existing, ok := r.entries[job.TimerID]; ok && existing.state.Status == StatusRecording {
		r.mu.Unlock()
		return nil, ErrAlreadyRecording
	}
	recCtx, cancel := context.WithCancel(ctx)
	entry := &recordingEntry{
		state: RecordingState{
			Job:        job,
			OutputPath: outFile,
			Status:     StatusRecording,
			StartedAt:  now,
		},
		cancel: cancel,
		done:   make(chan struct{}),
	}
	r.entries[job.TimerID] = entry
	r.wg.Add(1)
	r.mu.Unlock()

	failStartup := func(err error, status Status, streamProxy *transcode.LoopbackStreamProxy, stdinPipe io.WriteCloser) {
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		if streamProxy != nil {
			_ = streamProxy.Close()
		}
		cancel()
		r.mu.Lock()
		if status == "" {
			if entry.cancelled || recCtx.Err() != nil {
				status = StatusCancelled
			} else {
				status = StatusFailed
			}
		}
		entry.state.Status = status
		entry.state.EndedAt = time.Now().UTC()
		if err != nil {
			entry.state.Error = err.Error()
		}
		close(entry.done)
		r.pruneFinishedLocked()
		finalState := entry.state
		onFinished := r.onFinished
		r.mu.Unlock()
		r.wg.Done()
		if onFinished != nil {
			onFinished(context.Background(), finalState)
		}
	}

	if strings.TrimSpace(job.StreamURL) == "" {
		failStartup(ErrInvalidJob, StatusFailed, nil, nil)
		return nil, ErrInvalidJob
	}
	if err := netutil.ValidateRemoteURLNoLoopback(job.StreamURL, !job.DenyPrivateLAN); err != nil {
		wrapped := fmt.Errorf("%w: invalid stream URL: %v", ErrInvalidJob, err)
		failStartup(wrapped, StatusFailed, nil, nil)
		return nil, wrapped
	}
	if err := os.MkdirAll(r.recordingsDir, 0o755); err != nil {
		wrapped := fmt.Errorf("dvr: create recordings dir: %w", err)
		failStartup(wrapped, StatusFailed, nil, nil)
		return nil, wrapped
	}
	if err := recCtx.Err(); err != nil {
		failStartup(err, StatusCancelled, nil, nil)
		return nil, err
	}

	// Route ALL remote streams (including .m3u8 HLS manifests) through LoopbackStreamProxy
	// so FFmpeg never performs secondary DNS resolution or fetches untrusted HLS sub-URIs directly (H-06).
	var proxyHeaders map[string]string
	if ua := strings.TrimSpace(job.UserAgent); ua != "" {
		proxyHeaders = map[string]string{"User-Agent": ua}
	}
	proxy, proxyErr := transcode.StartLoopbackStreamProxy(transcode.LoopbackProxyOptions{
		TargetURL:        job.StreamURL,
		Headers:          proxyHeaders,
		AllowPrivateLAN:  !job.DenyPrivateLAN,
		DisallowLoopback: true,
	})
	if proxyErr != nil {
		wrapped := fmt.Errorf("%w: invalid stream URL: %v", ErrInvalidJob, proxyErr)
		failStartup(wrapped, StatusFailed, nil, nil)
		return nil, wrapped
	}
	streamProxy := proxy
	jobForArgs := job
	jobForArgs.StreamURL = proxy.URL()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		failStartup(ErrRecorderClosed, StatusCancelled, streamProxy, nil)
		return nil, ErrRecorderClosed
	}
	if entry.cancelled || recCtx.Err() != nil {
		cancelErr := recCtx.Err()
		if cancelErr == nil {
			cancelErr = context.Canceled
		}
		r.mu.Unlock()
		failStartup(cancelErr, StatusCancelled, streamProxy, nil)
		return nil, cancelErr
	}

	var maxWallClock time.Duration
	if job.Duration > 0 {
		pad := r.deadlinePad
		if pad <= 0 {
			pad = 2 * time.Minute
		}
		maxWallClock = job.Duration + pad
	}
	args := netutil.FilterFFmpegArgs(r.ffmpegPath, r.argsBuilder(jobForArgs, outFile))
	cmd := exec.Command(r.ffmpegPath, args...)
	stdinPipe, _ := cmd.StdinPipe()

	entry.cmd = cmd
	entry.proxy = streamProxy
	entry.stdin = stdinPipe

	if err := cmd.Start(); err != nil {
		r.mu.Unlock()
		wrapped := fmt.Errorf("dvr: start ffmpeg: %w", err)
		failStartup(err, StatusFailed, streamProxy, stdinPipe)
		return nil, wrapped
	}

	// Add 1 more to wg (on top of the 1 added at pending registration) for the 2 goroutines below.
	r.wg.Add(1)
	snapshot := entry.state
	r.mu.Unlock()

	go r.watchCancel(recCtx, entry, maxWallClock)
	go r.waitRecording(recCtx, cmd, entry)

	return &snapshot, nil
}

func (r *Recorder) watchCancel(recCtx context.Context, entry *recordingEntry, maxWallClock time.Duration) {
	defer r.wg.Done()
	if maxWallClock <= 0 {
		select {
		case <-entry.done:
			return
		case <-recCtx.Done():
			r.gracefulStop(entry)
		}
		return
	}
	timer := time.NewTimer(maxWallClock)
	defer timer.Stop()
	select {
	case <-entry.done:
		return
	case <-recCtx.Done():
		r.gracefulStop(entry)
	case <-timer.C:
		r.mu.Lock()
		entry.deadlineReached = true
		r.mu.Unlock()
		r.gracefulStop(entry)
	}
}

// gracefulStop asks FFmpeg to finalize the MKV container cleanly by writing 'q' to stdin
// and sending os.Interrupt, waiting up to gracefulTimeout (default 3s) before forcing Kill().
func (r *Recorder) gracefulStop(entry *recordingEntry) {
	if entry == nil {
		return
	}
	select {
	case <-entry.done:
		return
	default:
	}
	entry.stopOnce.Do(func() {
		entry.sendQuitAndCloseStdin()
		if entry.cmd != nil && entry.cmd.Process != nil {
			_ = entry.cmd.Process.Signal(os.Interrupt)
		}
		timeout := r.gracefulTimeout
		if timeout <= 0 {
			timeout = defaultGracefulStopTimeout
		}
		select {
		case <-entry.done:
			return
		case <-time.After(timeout):
		}
		if entry.cmd != nil && entry.cmd.Process != nil {
			_ = entry.cmd.Process.Kill()
		}
	})
}

func hasNonEmptyOutputFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}

func (r *Recorder) waitRecording(recCtx context.Context, cmd *exec.Cmd, entry *recordingEntry) {
	defer r.wg.Done()
	defer entry.cancel()
	defer close(entry.done)
	defer entry.closeStdin()
	if entry.proxy != nil {
		defer entry.proxy.Close()
	}

	err := cmd.Wait()
	endedAt := time.Now().UTC()
	hasOutput := hasNonEmptyOutputFile(entry.state.OutputPath)

	r.mu.Lock()
	entry.state.EndedAt = endedAt
	wasCancelled := entry.cancelled || recCtx.Err() != nil
	wasDeadline := entry.deadlineReached && !wasCancelled
	switch {
	case wasCancelled:
		entry.state.Status = StatusCancelled
		if err != nil {
			entry.state.Error = err.Error()
		}
	case wasDeadline && hasOutput:
		entry.state.Status = StatusCompleted
	case wasDeadline && !hasOutput:
		entry.state.Status = StatusFailed
		if err != nil {
			entry.state.Error = err.Error()
		} else {
			entry.state.Error = "recording reached duration deadline with empty output"
		}
	case err != nil:
		entry.state.Status = StatusFailed
		entry.state.Error = err.Error()
	default:
		entry.state.Status = StatusCompleted
	}
	r.pruneFinishedLocked()
	finalState := entry.state
	onFinished := r.onFinished
	r.mu.Unlock()

	if onFinished != nil {
		onFinished(context.Background(), finalState)
	}

	if finalState.Status == StatusCompleted && r.bus != nil {
		r.bus.Publish(context.Background(), eventbus.Event{
			Type: eventbus.EventLibraryChanged,
			Payload: map[string]any{
				"source":      "dvr",
				"timer_id":    finalState.Job.TimerID,
				"output_path": finalState.OutputPath,
			},
		})
	}
}

func (r *Recorder) pruneFinishedLocked() {
	type finishedItem struct {
		id      string
		endedAt time.Time
	}
	var finished []finishedItem
	for id, ent := range r.entries {
		if ent.state.Status != StatusRecording {
			finished = append(finished, finishedItem{id: id, endedAt: ent.state.EndedAt})
		}
	}
	if len(finished) <= maxFinishedEntries {
		return
	}
	sort.Slice(finished, func(i, j int) bool {
		return finished[i].endedAt.Before(finished[j].endedAt)
	})
	excess := len(finished) - maxFinishedEntries
	for i := 0; i < excess; i++ {
		delete(r.entries, finished[i].id)
	}
}

// CancelRecording terminates an active recording by TimerID.
func (r *Recorder) CancelRecording(timerID string) error {
	r.mu.Lock()
	entry, ok := r.entries[timerID]
	if !ok || entry.state.Status != StatusRecording {
		r.mu.Unlock()
		return ErrRecordingNotFound
	}
	entry.cancelled = true
	cancel := entry.cancel
	r.mu.Unlock()

	cancel()
	return nil
}

// GetRecording returns a snapshot of the recording state for the given TimerID.
func (r *Recorder) GetRecording(timerID string) (RecordingState, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.entries[timerID]
	if !ok {
		return RecordingState{}, false
	}
	return entry.state, true
}

// ActiveRecordings returns snapshots of all currently active recordings sorted by TimerID.
func (r *Recorder) ActiveRecordings() []RecordingState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]RecordingState, 0)
	for _, entry := range r.entries {
		if entry.state.Status == StatusRecording {
			out = append(out, entry.state)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Job.TimerID < out[j].Job.TimerID
	})
	return out
}

// Close cancels all active recordings and waits for all background processes to exit.
func (r *Recorder) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	cancels := make([]context.CancelFunc, 0, len(r.entries))
	for _, entry := range r.entries {
		if entry.state.Status == StatusRecording {
			entry.cancelled = true
			cancels = append(cancels, entry.cancel)
		}
	}
	r.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	r.wg.Wait()
	return nil
}

// SchedulerLoop polls fetchDueJobs at pollInterval and starts recordings for due jobs
// that have not yet been started. It exits gracefully when ctx is cancelled.
func (r *Recorder) SchedulerLoop(
	ctx context.Context,
	pollInterval time.Duration,
	fetchDueJobs func(context.Context) ([]RecordingJob, error),
) {
	if pollInterval <= 0 {
		pollInterval = 30 * time.Second
	}
	if fetchDueJobs == nil {
		return
	}

	poll := func() {
		jobs, err := fetchDueJobs(ctx)
		if err != nil {
			r.logger.Warn("dvr scheduler fetch due jobs failed", "err", err)
			return
		}
		for _, job := range jobs {
			if existing, exists := r.GetRecording(job.TimerID); exists && existing.Status == StatusRecording {
				continue
			}
			if _, err := r.StartRecording(ctx, job); err != nil {
				r.logger.Warn("dvr scheduler start recording failed", "timer_id", job.TimerID, "err", err)
			}
		}
	}

	poll()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}

const (
	maxDVRChannelNameBytes = 48
	maxDVRProgramNameBytes = 120
	maxDVRTimerIDBytes     = 48
)

func buildOutputFilename(job RecordingJob, now time.Time) string {
	ch := truncateUTF8FilenamePart(sanitizeFilenamePart(job.ChannelName), maxDVRChannelNameBytes)
	prog := truncateUTF8FilenamePart(sanitizeFilenamePart(job.ProgramName), maxDVRProgramNameBytes)
	id := truncateUTF8FilenamePart(sanitizeFilenamePart(job.TimerID), maxDVRTimerIDBytes)
	parts := make([]string, 0, 4)
	if ch != "" {
		parts = append(parts, ch)
	}
	if prog != "" {
		parts = append(parts, prog)
	}
	parts = append(parts, now.Format("20060102-150405"), id)
	return strings.Join(parts, "_") + ".mkv"
}

func truncateUTF8FilenamePart(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := 0
	for i, r := range s {
		rl := utf8.RuneLen(r)
		if rl < 0 {
			rl = 1
		}
		if i+rl > maxBytes {
			break
		}
		end = i + rl
	}
	return strings.TrimRight(s[:end], "_")
}

func sanitizeFilenamePart(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == utf8.RuneError || !utf8.ValidRune(r):
			b.WriteByte('_')
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r > 127:
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}
