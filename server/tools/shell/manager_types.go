package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"core/server/tools/shell/postprocess"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"github.com/google/uuid"
)

// ErrResultUnavailable means a shell ID is unknown or its completed result was evicted.
var ErrResultUnavailable = errors.New("shell result no longer available")

type ConcurrentShellLimitError struct {
	Limit int
}

func (e *ConcurrentShellLimitError) Error() string {
	return fmt.Sprintf("Concurrent shell limit of %d reached. You can: a) help the user investigate why so many shells are running; b) wait for system load to decrease; c) clean up only shells you own; or d) raise the limit with the user's approval.", e.Limit)
}

const (
	defaultMinimumExecToBgTime     = 15 * time.Second
	defaultWriteYieldTime          = 250 * time.Millisecond
	closeGracePeriod               = 1 * time.Second
	closeWaitTimeout               = 5 * time.Second
	minWriteYieldTime              = 250 * time.Millisecond
	defaultOutputTokenCap          = 10_000
	maxPendingOutputBytes          = 1 << 20
	maxRecentPreviewBytes          = 4096
	shellOutputNotifyInterval      = 50 * time.Millisecond
	maxFullLogPostprocessBytes     = 2 << 20
	completedProcessRetentionLimit = 1_000
	initialProcessID               = 1000
)

type EventType string

const (
	EventBackgrounded EventType = "backgrounded"
	EventCompleted    EventType = "completed"
	EventKilled       EventType = "killed"
)

type Event struct {
	Type             EventType
	Snapshot         Snapshot
	NoticeSuppressed bool
	completion       *completionOutput
}

type processEvent struct {
	Type             EventType
	NoticeSuppressed bool
	completion       *completionOutput
}

func (e processEvent) publish(snapshot Snapshot) Event {
	return Event{Type: e.Type, Snapshot: snapshot, NoticeSuppressed: e.NoticeSuppressed, completion: e.completion}
}

type completionOutputSource uint8

const (
	completionOutputFinalized completionOutputSource = iota + 1
	completionOutputFallback
)

type completionOutput struct {
	source  completionOutputSource
	output  visibleShellOutput
	removed int
	// Set only for a successful projection of the complete capture.
	preview *logPreviewOptions
}

type terminalEventCache struct {
	eventType        EventType
	snapshot         processSnapshot
	noticeSuppressed bool
	completion       *terminalCompletionCache
	err              error
}

type terminalCompletionCache struct {
	source   completionOutputSource
	artifact completionArtifact
	warning  postprocess.Warning
	removed  int
	preview  *logPreviewOptions
}

func newFinalizedBackgroundEvent(eventType EventType, output string, warning postprocess.Warning, noticeSuppressed bool) processEvent {
	return newTerminalBackgroundEvent(eventType, completionOutput{
		source: completionOutputFinalized,
		output: newVisibleShellOutput(output, warning),
	}, noticeSuppressed)
}

func newFallbackBackgroundEvent(eventType EventType, output string, warning postprocess.Warning, removed int, noticeSuppressed bool) processEvent {
	if removed < 0 {
		panic("background fallback removal count must not be negative")
	}
	return newTerminalBackgroundEvent(eventType, completionOutput{
		source:  completionOutputFallback,
		output:  newVisibleShellOutput(output, warning),
		removed: removed,
	}, noticeSuppressed)
}

func newTerminalBackgroundEvent(eventType EventType, output completionOutput, noticeSuppressed bool) processEvent {
	switch eventType {
	case EventCompleted, EventKilled:
	default:
		panic(fmt.Sprintf("terminal background event requires completed or killed type, got %q", eventType))
	}
	switch output.source {
	case completionOutputFinalized, completionOutputFallback:
	default:
		panic(fmt.Sprintf("terminal background event requires known output source, got %d", output.source))
	}
	return processEvent{
		Type:             eventType,
		NoticeSuppressed: noticeSuppressed,
		completion:       &output,
	}
}

type RunningProcess struct {
	ID      string
	Command string
	Workdir string
}

type Snapshot struct {
	ID                   string
	ActivityID           uuid.UUID
	OwnerSessionID       string
	OwnerStepID          string
	ExecutionCorrelation *runtimeids.ExecutionCorrelation
	State                string
	Command              string
	Workdir              string
	StartedAt            time.Time
	FinishedAt           time.Time
	ExitCode             *int
	LogPath              string
	RecentOutput         string
	RawOutputRequested   bool
	RawOutput            bool
	Running              bool
	StdinOpen            bool
	Backgrounded         bool
	KillRequested        bool
	LastUpdatedAt        time.Time
}

// The process machinery also runs before path-required presentation. Only an
// actual file capture can produce an exported snapshot.
type processSnapshot struct {
	filePath             *string
	ID                   string
	ActivityID           uuid.UUID
	OwnerSessionID       string
	OwnerStepID          string
	ExecutionCorrelation *runtimeids.ExecutionCorrelation
	State                string
	Command              string
	Workdir              string
	StartedAt            time.Time
	FinishedAt           time.Time
	ExitCode             *int
	RecentOutput         string
	RawOutputRequested   bool
	RawOutput            bool
	Running              bool
	StdinOpen            bool
	Backgrounded         bool
	KillRequested        bool
	LastUpdatedAt        time.Time
}

func (s processSnapshot) fileSnapshot() (Snapshot, error) {
	path, err := requireOutputPath(s.filePath, s.ID)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		ID: s.ID, ActivityID: s.ActivityID, OwnerSessionID: s.OwnerSessionID, OwnerStepID: s.OwnerStepID,
		ExecutionCorrelation: cloneExecutionCorrelation(s.ExecutionCorrelation),
		State:                s.State, Command: s.Command, Workdir: s.Workdir, StartedAt: s.StartedAt, FinishedAt: s.FinishedAt,
		ExitCode: textutil.Pointer(s.ExitCode), LogPath: path, RecentOutput: s.RecentOutput,
		RawOutputRequested: s.RawOutputRequested, RawOutput: s.RawOutput, Running: s.Running, StdinOpen: s.StdinOpen,
		Backgrounded: s.Backgrounded, KillRequested: s.KillRequested, LastUpdatedAt: s.LastUpdatedAt,
	}, nil
}

type ExecRequest struct {
	OwnerSessionShortID  *runtimeids.SessionShortID
	Command              []string
	DisplayCommand       string
	OwnerSessionID       string
	OwnerStepID          string
	ExecutionCorrelation *runtimeids.ExecutionCorrelation
	Workdir              string
	YieldTime            time.Duration // Zero backgrounds an unfinished command immediately.
	WaitForExit          bool          // No foreground deadline. Mutually exclusive with a nonzero YieldTime.
	MaxOutputChars       int
	KeepStdinOpen        bool
	Raw                  bool
	Postprocessor        *postprocess.Runner
}

type ExecResult struct {
	SessionID          string
	WallTime           time.Duration
	Warning            postprocess.Warning
	ToolError          string
	Output             string
	OutputPath         string
	ExitCode           *int
	Running            bool
	Backgrounded       bool
	MovedToBackground  bool
	RawOutputRequested bool
	Truncated          bool
}

type BackgroundNoticeSummary struct {
	DetailText    string
	CondensedText string
	Truncated     bool
	LogPath       string
	output        backgroundNoticeOutput
}

type BackgroundOutputMode string

const (
	BackgroundOutputDefault BackgroundOutputMode = "default"
	BackgroundOutputVerbose BackgroundOutputMode = "verbose"
	BackgroundOutputConcise BackgroundOutputMode = "concise"
)

type BackgroundNoticeOptions struct {
	MaxChars          int
	SuccessOutputMode BackgroundOutputMode
}

type WriteRequest struct {
	SessionID string
	Input     string
	YieldTime time.Duration
}

type PollingCanceledError struct {
	SessionID string
	Active    bool
}

func (e *PollingCanceledError) Error() string {
	state := "process finished"
	if e.Active {
		state = "process active"
	}
	if strings.TrimSpace(e.SessionID) == "" {
		return fmt.Sprintf("Canceled polling by user, %s", state)
	}
	return fmt.Sprintf("Canceled polling by user, %s (session_id %s)", state, strings.TrimSpace(e.SessionID))
}

func (e *PollingCanceledError) Unwrap() error {
	return context.Canceled
}

type processEntry struct {
	id                   string
	activityID           uuid.UUID
	ownerSessionID       string
	ownerStepID          string
	executionCorrelation *runtimeids.ExecutionCorrelation
	command              string
	workdir              string
	raw                  bool
	postprocessor        *postprocess.Runner
	preserveOutput       bool
	startedAt            time.Time
	finishedAt           time.Time
	exitCode             *int
	state                string
	backgrounded         bool
	capture              outputCapture
	cmd                  *exec.Cmd
	stdin                io.WriteCloser
	log                  *asyncLogWriter
	running              bool
	stdinOpen            bool
	lastUpdatedAt        time.Time
	lastSignaledAt       time.Time
	recentOutput         []byte
	pendingOutput        []byte
	pendingOmitted       int64
	rawPreview           *outputPreviewBuilder
	notify               chan struct{}
	done                 chan struct{}
	outputFinalized      chan struct{}
	logErr               error
	killRequested        bool
	terminalEvent        *terminalEventCache
	terminalDelivered    bool
	accessOrder          atomic.Uint64
	mu                   sync.Mutex
	interactMu           sync.Mutex
	publishedSnapshot    atomic.Pointer[processSnapshot]
}

func (p *processEntry) signal() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *processEntry) snapshotLocked() processSnapshot {
	recentOutput, _ := p.recentOutputLocked()
	if !p.preserveOutput {
		recentOutput = postprocess.SanitizeOutput(recentOutput)
	}
	snapshot := processSnapshot{
		ID: p.id, ActivityID: p.activityID, OwnerSessionID: p.ownerSessionID, OwnerStepID: p.ownerStepID,
		ExecutionCorrelation: cloneExecutionCorrelation(p.executionCorrelation),
		State:                p.state, Command: p.command, Workdir: p.workdir, StartedAt: p.startedAt, FinishedAt: p.finishedAt,
		ExitCode: textutil.Pointer(p.exitCode), RecentOutput: recentOutput,
		RawOutputRequested: p.raw, RawOutput: p.preserveOutput, Running: p.running, StdinOpen: p.stdinOpen,
		Backgrounded: p.backgrounded, KillRequested: p.killRequested, LastUpdatedAt: p.lastUpdatedAt,
	}
	if p.capture != nil {
		snapshot.filePath = p.capture.FilePath()
	}
	return snapshot
}

func cloneExecutionCorrelation(correlation *runtimeids.ExecutionCorrelation) *runtimeids.ExecutionCorrelation {
	if correlation == nil {
		return nil
	}
	copy := *correlation
	return &copy
}

func (p *processEntry) publishSnapshotLocked() processSnapshot {
	snapshot := p.snapshotLocked()
	p.publishedSnapshot.Store(&snapshot)
	return snapshot
}

func (p *processEntry) detachResourcesLocked() (io.Closer, *asyncLogWriter) {
	stdin := p.stdin
	log := p.log
	p.stdin = nil
	p.log = nil
	return stdin, log
}

func (p *processEntry) closeAfterFailedStart(cause error) error {
	p.mu.Lock()
	stdin, log := p.detachResourcesLocked()
	p.mu.Unlock()
	return errors.Join(cause, closeDetachedResources(stdin, log))
}

func closeDetachedResources(stdin io.Closer, log *asyncLogWriter) error {
	if stdin != nil {
		_ = stdin.Close()
	}
	return log.Close()
}

func (p *processEntry) finalizeOutput() {
	close(p.outputFinalized)
	p.signal()
}

// Drop bytes outside the retained tail before appending. The caller can
// reuse its chunk as soon as writeOutput returns, so copy even a full tail.
func appendOutputTail(buf, chunk []byte, limit int) ([]byte, int) {
	omitted := max(0, len(buf)+len(chunk)-limit)
	if len(chunk) >= limit {
		return append(buf[:0], chunk[len(chunk)-limit:]...), omitted
	}
	return append(buf[omitted:], chunk...), omitted
}

func (p *processEntry) prepareOutput(limit int) {
	p.preserveOutput = p.postprocessor.PreservesRawOutput(p.raw)
	if p.preserveOutput {
		// With no transformations or hooks the final display budget can be
		// applied while writing, even when waiting indefinitely for exit.
		p.rawPreview = newBackgroundPreviewBuilder(limit, BackgroundOutputDefault, false)
	}
}

func (p *processEntry) takeRawPreview() *outputPreviewBuilder {
	if !p.preserveOutput {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	preview := p.rawPreview
	p.rawPreview = nil
	return preview
}

func (p *processEntry) writeOutput(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	p.mu.Lock()
	log := p.log
	if !p.backgrounded {
		if p.rawPreview != nil {
			p.rawPreview.WriteRaw(chunk)
		} else {
			var omitted int
			p.pendingOutput, omitted = appendOutputTail(p.pendingOutput, chunk, maxPendingOutputBytes)
			p.pendingOmitted += int64(omitted)
		}
	}
	// Retain enough bytes before the cut to distinguish a complete rune
	// crossing it from unrelated invalid bytes in raw output.
	p.recentOutput, _ = appendOutputTail(p.recentOutput, chunk, maxRecentPreviewBytes+utf8.UTFMax-1)
	p.lastUpdatedAt = time.Now().UTC()
	if p.lastSignaledAt.IsZero() || p.lastUpdatedAt.Sub(p.lastSignaledAt) >= shellOutputNotifyInterval {
		p.lastSignaledAt = p.lastUpdatedAt
		p.publishSnapshotLocked()
		p.signal()
	}
	p.mu.Unlock()
	// Stdout and Stderr share one writer, so exec.Cmd serializes these
	// writes and Wait joins them before log finalization. A full log queue
	// must not block foreground deadlines or access to the live preview.
	return log.Write(chunk)
}

func (p *processEntry) recentOutputLocked() (string, bool) {
	return truncateOutputTail(string(p.recentOutput), maxRecentPreviewBytes)
}

func (p *processEntry) recentOutputSnapshot() (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.recentOutputLocked()
}

func (p *processEntry) setExited(exitCode int, state string) processSnapshot {
	p.mu.Lock()
	p.running = false
	p.finishedAt = time.Now().UTC()
	p.lastUpdatedAt = p.finishedAt
	p.exitCode = &exitCode
	p.state = state
	if p.killRequested {
		p.state = "killed"
	}
	stdin, log := p.detachResourcesLocked()
	// Once running is false, transitionToBackground cannot change ownership.
	// Publish a background exit only after its complete log is available.
	backgrounded := p.backgrounded
	var snapshot processSnapshot
	if !backgrounded {
		snapshot = p.publishSnapshotLocked()
	}
	p.mu.Unlock()
	logErr := closeDetachedResources(stdin, log)
	p.mu.Lock()
	p.logErr = logErr
	if backgrounded {
		snapshot = p.publishSnapshotLocked()
	}
	p.mu.Unlock()
	p.finalizeOutput()
	return snapshot
}

func (p *processEntry) snapshot() processSnapshot {
	snapshot := p.publishedSnapshot.Load()
	if snapshot == nil {
		panic("background shell process has no published snapshot")
	}
	return *snapshot
}

func (p *processEntry) drainPending() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.pendingOutput) == 0 {
		return nil
	}
	// writeOutput owns this buffer independently of the preview and log.
	// Transfer it to the reader and start the next batch on new storage.
	out := p.pendingOutput
	p.pendingOutput = nil
	return out
}

func (p *processEntry) isRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

func (p *processEntry) finishForeground(ctx context.Context, output []byte) (processSnapshot, []byte, error) {
	snapshot, moved := p.transitionToBackground()
	if moved {
		return snapshot, output, nil
	}
	// The collection deadline can win just before exit. In that case
	// collection has not waited for the final log write and close.
	if err := waitForShellCompletion(ctx, p.outputFinalized); err != nil {
		return processSnapshot{}, nil, err
	}
	return snapshot, append(output, p.drainPending()...), nil
}

func waitForShellCompletion(ctx context.Context, done <-chan struct{}) error {
	// A completed operation is authoritative even when the caller
	// canceled between completion and checking the result.
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *processEntry) transitionToBackground() (processSnapshot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running {
		return p.snapshot(), false
	}
	p.backgrounded = true
	// Only the foreground reader consumes pending bytes. Polls use the
	// independent preview, and terminal delivery reads the complete log.
	p.pendingOutput = nil
	p.state = "running"
	return p.publishSnapshotLocked(), true
}

type outputWriter struct {
	entry *processEntry
}

func (w *outputWriter) Write(p []byte) (int, error) {
	if err := w.entry.writeOutput(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func normalizeWriteYieldTime(value time.Duration, fallback time.Duration) time.Duration {
	if value <= 0 {
		value = fallback
	}
	if value < minWriteYieldTime {
		return minWriteYieldTime
	}
	return value
}

func waitForEntryExit(entry *processEntry, timeout time.Duration) bool {
	if entry == nil || !entry.isRunning() {
		return true
	}
	if timeout <= 0 {
		return false
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(min(5*time.Millisecond, time.Until(deadline)))
		if !entry.isRunning() {
			return true
		}
	}
	return !entry.isRunning()
}
