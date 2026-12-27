package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"github.com/google/uuid"
)

type Manager struct {
	persistenceRoot        string
	mu                     sync.Mutex
	nextID                 int
	entries                sync.Map
	accessSequence         atomic.Uint64
	prepareCapture         func(runtimeids.SessionIdentity) (captureSlotOpener, error)
	onEvent                func(processSnapshot, processEvent) bool
	onBackgroundListChange func(string)
	minimumExecToBgTime    time.Duration
	closeGracePeriod       time.Duration
	closeWaitTimeout       time.Duration
	closed                 bool
	maxConcurrent          int
	// Includes starts in progress until they fail or their process exits.
	occupiedSlots int
}

type ManagerOption func(*Manager)

func WithMaxConcurrent(value int) ManagerOption {
	return func(m *Manager) { m.maxConcurrent = value }
}

func WithMinimumExecToBgTime(value time.Duration) ManagerOption {
	return func(m *Manager) {
		if value > 0 {
			m.minimumExecToBgTime = value
		}
	}
}

func WithCloseTimeouts(gracePeriod, waitTimeout time.Duration) ManagerOption {
	return func(m *Manager) {
		if gracePeriod > 0 {
			m.closeGracePeriod = gracePeriod
		}
		if waitTimeout > 0 {
			m.closeWaitTimeout = waitTimeout
		}
	}
}

func NewManager(persistenceRoot string, opts ...ManagerOption) (*Manager, error) {
	if persistenceRoot == "" {
		return nil, errors.New("server persistence root is required for shell execution")
	}
	mgr := &Manager{
		persistenceRoot:     persistenceRoot,
		prepareCapture:      prepareFileCapture,
		nextID:              initialProcessID,
		minimumExecToBgTime: defaultMinimumExecToBgTime,
		closeGracePeriod:    closeGracePeriod,
		closeWaitTimeout:    closeWaitTimeout,
		maxConcurrent:       config.DefaultMaxConcurrentShells,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(mgr)
		}
	}
	if mgr.maxConcurrent <= 0 {
		return nil, errors.New("maximum concurrent shells must be positive")
	}
	if mgr.minimumExecToBgTime <= 0 {
		mgr.minimumExecToBgTime = defaultMinimumExecToBgTime
	}
	return mgr, nil
}

func (m *Manager) SetEventHandler(handler func(Event) bool) {
	if handler == nil {
		m.setProcessEventHandler(nil)
		return
	}
	m.setProcessEventHandler(func(snapshot processSnapshot, event processEvent) bool {
		projected, err := snapshot.fileSnapshot()
		if err != nil {
			return false
		}
		return handler(event.publish(projected))
	})
}

func (m *Manager) setProcessEventHandler(handler func(processSnapshot, processEvent) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onEvent = handler
}

// SetBackgroundListChangeHandler installs the composition-owned observation input.
// The handler must only signal observers, never project lists or wait for delivery.
func (m *Manager) SetBackgroundListChangeHandler(handler func(string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onBackgroundListChange = handler
}

func (m *Manager) notifyBackgroundListChange(snapshot processSnapshot) {
	if !snapshot.Backgrounded {
		return
	}
	m.mu.Lock()
	handler := m.onBackgroundListChange
	m.mu.Unlock()
	if handler != nil {
		handler(snapshot.OwnerSessionID)
	}
}

func (m *Manager) SetMinimumExecToBgTime(value time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if value <= 0 {
		m.minimumExecToBgTime = defaultMinimumExecToBgTime
		return
	}
	m.minimumExecToBgTime = value
}

type processResult struct {
	ExecResult
	capture outputCapture
}

func (r processResult) withOutputPath(err error) (ExecResult, error) {
	if err != nil {
		return ExecResult{}, err
	}
	r.OutputPath, err = requireOutputPath(r.capture.FilePath(), r.SessionID)
	if err != nil {
		return ExecResult{}, err
	}
	return r.ExecResult, nil
}

func (m *Manager) Start(ctx context.Context, req ExecRequest) (ExecResult, error) {
	result, err := m.start(ctx, req)
	return result.withOutputPath(err)
}

func (m *Manager) start(ctx context.Context, req ExecRequest) (processResult, error) {
	if len(req.Command) == 0 {
		return processResult{}, errors.New("command is required")
	}
	workdir := strings.TrimSpace(req.Workdir)
	if workdir == "" {
		return processResult{}, errors.New("workdir is required")
	}
	if req.ExecutionCorrelation != nil {
		if err := req.ExecutionCorrelation.Validate(); err != nil {
			return processResult{}, fmt.Errorf("validate execution correlation: %w", err)
		}
	}
	if req.YieldTime < 0 || (req.WaitForExit && req.YieldTime != 0) {
		return processResult{}, errors.New("invalid foreground wait for command")
	}
	maxOutputChars := req.MaxOutputChars
	if maxOutputChars <= 0 {
		maxOutputChars = defaultOutputTokenCap * 4
	}
	runner := req.Postprocessor
	if runner == nil {
		return processResult{}, errors.New("shell process postprocessor is required")
	}

	id, capture, err := m.allocateProcessSlot(req.OwnerSessionID, req.OwnerSessionShortID)
	if err != nil {
		return processResult{}, err
	}
	started := false
	logHandedOff := false
	defer func() {
		if !logHandedOff {
			_ = capture.Destination().Close()
		}
		if !started {
			m.releaseProcessSlot()
		}
	}()
	cmd := exec.CommandContext(context.Background(), req.Command[0], req.Command[1:]...)
	cmd.Dir = workdir
	ownerSessionID := strings.TrimSpace(req.OwnerSessionID)
	ownerStepID := strings.TrimSpace(req.OwnerStepID)
	cmd.Env = tools.EnrichShellEnvForInvocation(os.Environ(), ownerSessionID, ownerStepID)
	cmd.Env, err = tools.FilterCredentialEnvironment(m.persistenceRoot, cmd.Env)
	if err != nil {
		return processResult{}, fmt.Errorf("prepare shell environment: %w", err)
	}
	prepareManagedExec(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return processResult{}, fmt.Errorf("open stdin pipe: %w", err)
	}
	entry := &processEntry{
		id:                   id,
		activityID:           uuid.New(),
		ownerSessionID:       ownerSessionID,
		ownerStepID:          ownerStepID,
		executionCorrelation: cloneExecutionCorrelation(req.ExecutionCorrelation),
		command:              strings.TrimSpace(req.DisplayCommand),
		workdir:              workdir,
		raw:                  req.Raw,
		postprocessor:        runner,
		startedAt:            time.Now().UTC(),
		lastUpdatedAt:        time.Now().UTC(),
		state:                "starting",
		capture:              capture,
		cmd:                  cmd,
		stdin:                stdin,
		running:              true,
		stdinOpen:            req.KeepStdinOpen,
		notify:               make(chan struct{}, 1),
		done:                 make(chan struct{}),
		outputFinalized:      make(chan struct{}),
	}
	entry.prepareOutput(maxOutputChars)
	entry.log = newAsyncLogWriter(capture.Destination(), entry.signal)
	m.touchEntry(entry)
	logHandedOff = true
	if entry.command == "" {
		entry.command = strings.Join(req.Command, " ")
	}
	writer := &outputWriter{entry: entry}
	cmd.Stdout = writer
	cmd.Stderr = writer
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return processResult{}, entry.closeAfterFailedStart(errors.New("background shell manager is closed"))
	}
	m.mu.Unlock()

	if err := cmd.Start(); err != nil {
		err = entry.closeAfterFailedStart(fmt.Errorf("start process: %w", err))
		m.releaseEntry(id)
		return processResult{}, err
	}
	if !req.KeepStdinOpen {
		if err := stdin.Close(); err != nil {
			_ = killManagedProcess(cmd.Process)
			gracePeriod := m.closeGracePeriod
			if gracePeriod <= 0 {
				gracePeriod = closeGracePeriod
			}
			_, _ = m.collectUntil(context.Background(), entry, time.Now().Add(gracePeriod))
			err = entry.closeAfterFailedStart(fmt.Errorf("close stdin: %w", err))
			m.releaseEntry(id)
			return processResult{}, err
		}
	}
	entry.mu.Lock()
	if !req.KeepStdinOpen {
		entry.stdin = nil
	}
	entry.state = "running"
	entry.publishSnapshotLocked()
	entry.mu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = killManagedProcess(cmd.Process)
		gracePeriod := m.closeGracePeriod
		if gracePeriod <= 0 {
			gracePeriod = closeGracePeriod
		}
		_, _ = m.collectUntil(context.Background(), entry, time.Now().Add(gracePeriod))
		return processResult{}, entry.closeAfterFailedStart(errors.New("background shell manager is closed"))
	}
	m.entries.Store(id, entry)
	m.mu.Unlock()

	started = true
	go m.waitForExit(entry)

	start := time.Now()
	output, err := m.observeUntil(ctx, entry, req.foregroundDeadline(start), !entry.preserveOutput)
	if err != nil {
		_ = killManagedProcess(cmd.Process)
		return processResult{}, err
	}
	wallTime := time.Since(start)
	entry.interactMu.Lock()
	defer entry.interactMu.Unlock()
	snapshot, output, err := entry.finishForeground(ctx, output)
	if err != nil {
		return processResult{}, err
	}
	if snapshot.Backgrounded {
		m.notifyBackgroundListChange(snapshot)
		m.emitEvent(snapshot, processEvent{Type: EventBackgrounded})
		_ = deprioritizeManagedProcess(cmd.Process)
	} else {
		defer m.releaseEntry(id)
	}
	return m.initialResult(ctx, entry, snapshot, output, wallTime, maxOutputChars)
}

func (m *Manager) initialResult(ctx context.Context, entry *processEntry, snapshot processSnapshot, output []byte, wallTime time.Duration, maxOutputChars int) (processResult, error) {
	var commandOutput string
	var sourceErr error
	var truncated bool
	if preview := entry.takeRawPreview(); preview != nil {
		commandOutput = preview.Preview()
		truncated = commandOutput != "" && preview.Truncated()
	} else {
		commandOutput, sourceErr = entry.initialOutput(output, snapshot.Backgrounded)
	}
	processed, err := m.applyPostprocessing(ctx, entry, commandOutput, snapshot.ExitCode, snapshot.Backgrounded, maxOutputChars)
	if err != nil {
		return processResult{}, err
	}
	if sourceErr != nil {
		processed.Warning, err = mergeOperationalWarning(processed.Warning, sourceErr.Error())
		if err != nil {
			return processResult{}, err
		}
	}
	display := processed.Output
	if !truncated {
		display, truncated, _ = truncateWithTemplate(display, maxOutputChars, truncationBannerTemplate)
	}
	return processResult{capture: entry.capture, ExecResult: ExecResult{
		SessionID:          snapshot.ID,
		WallTime:           wallTime,
		RawOutputRequested: snapshot.RawOutputRequested,
		ExitCode:           textutil.Pointer(snapshot.ExitCode),
		Running:            snapshot.Running,
		Backgrounded:       snapshot.Backgrounded,
		MovedToBackground:  snapshot.Backgrounded,
		Output:             display,
		Truncated:          truncated || sourceErr != nil,
		Warning:            processed.Warning,
		ToolError:          processed.UnrecoverableError,
	}}, nil
}

func (m *Manager) WriteStdin(ctx context.Context, req WriteRequest) (ExecResult, error) {
	result, err := m.writeStdin(ctx, req)
	return result.withOutputPath(err)
}

func (m *Manager) writeStdin(ctx context.Context, req WriteRequest) (result processResult, err error) {
	id := strings.TrimSpace(req.SessionID)
	if id == "" {
		return processResult{}, errors.New("session_id is required")
	}
	entry, err := m.entry(id)
	if err != nil {
		return processResult{}, err
	}
	entry.interactMu.Lock()
	awaitTerminalDelivery := false
	defer func() {
		entry.interactMu.Unlock()
		if awaitTerminalDelivery {
			if deliveryErr := waitForTerminalDelivery(ctx, entry); deliveryErr != nil {
				result = processResult{}
				err = deliveryErr
			}
		}
	}()

	yieldTime := time.Duration(0)
	if req.Input != "" || req.YieldTime > 0 {
		yieldTime = normalizeWriteYieldTime(req.YieldTime, defaultWriteYieldTime)
	}
	if req.Input != "" {
		entry.mu.Lock()
		stdin := entry.stdin
		running := entry.running
		stdinOpen := entry.stdinOpen
		entry.mu.Unlock()
		if !running {
			return processResult{}, fmt.Errorf("unknown session_id %s", id)
		}
		if stdin == nil || !stdinOpen {
			return processResult{}, fmt.Errorf("stdin is closed for session %s", id)
		}
		if _, err := io.WriteString(stdin, req.Input); err != nil {
			return processResult{}, fmt.Errorf("write stdin: %w", err)
		}
	}

	start := time.Now()
	if err := m.waitUntil(ctx, entry, time.Now().Add(yieldTime)); err != nil {
		if errors.Is(err, context.Canceled) {
			return processResult{}, &PollingCanceledError{SessionID: id, Active: entry.snapshot().Running}
		}
		return processResult{}, err
	}
	snapshot := entry.snapshot()
	harvestingCompletion := snapshot.Backgrounded && snapshot.ExitCode != nil
	recentOutput, sourceTruncated := entry.recentOutputSnapshot()
	processed, err := m.applyPostprocessing(ctx, entry, recentOutput, snapshot.ExitCode, snapshot.Backgrounded, maxRecentPreviewBytes)
	if err != nil {
		return processResult{}, err
	}
	display, displayTruncated := truncateOutputTail(processed.Output, maxRecentPreviewBytes)
	awaitTerminalDelivery = harvestingCompletion
	return processResult{capture: entry.capture, ExecResult: ExecResult{
		SessionID:          id,
		WallTime:           time.Since(start),
		Warning:            processed.Warning,
		ToolError:          processed.UnrecoverableError,
		Output:             display,
		Running:            snapshot.Running,
		Backgrounded:       snapshot.Backgrounded,
		ExitCode:           textutil.Pointer(snapshot.ExitCode),
		RawOutputRequested: snapshot.RawOutputRequested,
		Truncated:          sourceTruncated || displayTruncated,
	}}, nil
}

func waitForTerminalDelivery(ctx context.Context, entry *processEntry) error {
	err := waitForShellCompletion(ctx, entry.done)
	if errors.Is(err, context.Canceled) {
		return &PollingCanceledError{SessionID: entry.id, Active: entry.snapshot().Running}
	}
	return err
}

func (m *Manager) Kill(id string) error {
	entry, err := m.entry(id)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	process := entry.cmd.Process
	if process == nil || !entry.running {
		entry.mu.Unlock()
		return fmt.Errorf("unknown session_id %s", id)
	}
	entry.killRequested = true
	entry.publishSnapshotLocked()
	entry.mu.Unlock()
	m.notifyBackgroundListChange(entry.snapshot())
	return killManagedProcess(process)
}

func (m *Manager) InlineOutput(id string, maxChars int) (string, string, error) {
	entry, err := m.readEntry(strings.TrimSpace(id))
	if err != nil {
		return "", "", err
	}
	m.touchEntry(entry)
	path, err := requireOutputPath(entry.capture.FilePath(), entry.id)
	if err != nil {
		return "", "", err
	}
	maxOutputChars := maxChars
	if maxOutputChars <= 0 {
		maxOutputChars = defaultOutputTokenCap * 4
	}
	deadline := time.Now().Add(2 * logWriterFlushDelay)
	for {
		snapshot := entry.snapshot()
		preview, _, err := readCapturedBackgroundSummary(entry.capture.Open, maxOutputChars, BackgroundOutputDefault, !snapshot.RawOutput)
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(preview) != "" {
			return preview, path, nil
		}
		if strings.TrimSpace(snapshot.RecentOutput) != "" {
			recent, _, _ := truncateWithTemplate(snapshot.RecentOutput, maxOutputChars, truncationBannerTemplate)
			return recent, path, nil
		}
		if !snapshot.Running || time.Now().After(deadline) {
			return preview, path, nil
		}
		time.Sleep(logWriterFlushDelay / 2)
	}
}
