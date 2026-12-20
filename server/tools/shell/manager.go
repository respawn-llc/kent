package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"core/server/commandenv"
	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"github.com/google/uuid"
)

type Manager struct {
	persistenceRoot        string
	serviceEnvironment     *commandenv.ServiceEnvironment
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

func WithServiceEnvironment(environment *commandenv.ServiceEnvironment) ManagerOption {
	return func(m *Manager) { m.serviceEnvironment = environment }
}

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
	if len(req.Command) == 0 && req.managedShell == nil {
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
	yieldTime := m.normalizeExecYieldTime(req.YieldTime)
	maxOutputChars := req.MaxOutputChars
	if maxOutputChars <= 0 {
		maxOutputChars = defaultOutputTokenCap * 4
	}
	runner := req.Postprocessor
	if runner == nil {
		return processResult{}, errors.New("shell process postprocessor is required")
	}

	ownerSessionID := strings.TrimSpace(req.OwnerSessionID)
	ownerStepID := strings.TrimSpace(req.OwnerStepID)
	baseEnvironment := os.Environ()
	hookEnvironment := commandenv.CommandEnvironment{Native: baseEnvironment}
	if m.serviceEnvironment != nil {
		childEnvironment, environmentErr := m.serviceEnvironment.EnvironmentForCommand(ctx, m.persistenceRoot, true)
		if environmentErr != nil {
			return processResult{}, fmt.Errorf("prepare shell environment: %w", environmentErr)
		}
		hookEnvironment = commandenv.CommandEnvironment{Managed: &childEnvironment}
		baseEnvironment = childEnvironment.Entries()
	}
	environment := tools.EnrichShellEnvForInvocation(baseEnvironment, ownerSessionID, ownerStepID)
	environment, err := tools.FilterCredentialEnvironment(m.persistenceRoot, environment)
	if err != nil {
		return processResult{}, fmt.Errorf("prepare shell environment: %w", err)
	}
	commandEnvironment := commandenv.CommandEnvironment{
		Native: environment,
	}
	var selectedEnvironment *commandenv.Environment
	if m.serviceEnvironment != nil {
		values, err := commandenv.NewEnvironment(environment)
		if err != nil {
			return processResult{}, fmt.Errorf("prepare shell environment: %w", err)
		}
		selectedEnvironment = &values
		commandEnvironment = commandenv.CommandEnvironment{Managed: selectedEnvironment}
	}
	commandArgs := req.Command
	argv0 := ""
	if req.managedShell != nil {
		if selectedEnvironment == nil {
			return processResult{}, errors.New("managed shell command requires a managed service environment")
		}
		prepared, prepareErr := prepareManagedShell(*req.managedShell, *selectedEnvironment)
		if prepareErr != nil {
			return processResult{}, fmt.Errorf("prepare managed shell command: %w", prepareErr)
		}
		commandArgs = prepared.command
		argv0 = prepared.argv0
		commandEnvironment = commandenv.CommandEnvironment{Managed: &prepared.environment}
	}
	cmd, err := commandenv.CommandContext(context.Background(), commandEnvironment, commandArgs[0], commandArgs[1:]...)
	if err != nil {
		return processResult{}, fmt.Errorf("prepare shell command: %w", err)
	}
	if argv0 != "" {
		cmd.Args[0] = argv0
	}
	cmd.Dir = workdir
	prepareManagedExec(cmd)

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
		environment:          &hookEnvironment,
		raw:                  req.Raw,
		postprocessor:        runner,
		preserveOutput:       runner.PreservesRawOutput(req.Raw),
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
		entry.mu.Lock()
		stdin, log := entry.detachResourcesLocked()
		entry.mu.Unlock()
		closeDetachedResources(stdin, log)
		return processResult{}, errors.New("background shell manager is closed")
	}
	m.mu.Unlock()

	if err := cmd.Start(); err != nil {
		entry.mu.Lock()
		stdin, log := entry.detachResourcesLocked()
		entry.mu.Unlock()
		closeDetachedResources(stdin, log)
		m.releaseEntry(id)
		return processResult{}, fmt.Errorf("start process: %w", err)
	}
	if !req.KeepStdinOpen {
		if err := stdin.Close(); err != nil {
			_ = killManagedProcess(cmd.Process)
			gracePeriod := m.closeGracePeriod
			if gracePeriod <= 0 {
				gracePeriod = closeGracePeriod
			}
			_, _ = m.collectUntil(context.Background(), entry, time.Now().Add(gracePeriod))
			entry.mu.Lock()
			stdin, log := entry.detachResourcesLocked()
			entry.mu.Unlock()
			closeDetachedResources(stdin, log)
			m.releaseEntry(id)
			return processResult{}, fmt.Errorf("close stdin: %w", err)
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
		entry.mu.Lock()
		stdin, log := entry.detachResourcesLocked()
		entry.mu.Unlock()
		closeDetachedResources(stdin, log)
		return processResult{}, errors.New("background shell manager is closed")
	}
	m.entries.Store(id, entry)
	m.mu.Unlock()

	started = true
	go m.waitForExit(entry)

	start := time.Now()
	output, err := m.collectUntil(ctx, entry, time.Now().Add(yieldTime))
	if err != nil {
		_ = killManagedProcess(cmd.Process)
		return processResult{}, err
	}
	result := processResult{capture: capture, ExecResult: ExecResult{
		SessionID:          id,
		WallTime:           time.Since(start),
		RawOutputRequested: req.Raw,
	}}
	entry.interactMu.Lock()
	defer entry.interactMu.Unlock()
	snapshot, backgrounded := entry.transitionToBackground()
	if !backgrounded {
		if pending := entry.drainPending(); len(pending) > 0 {
			output = append(output, pending...)
		}
		processed, err := m.applyPostprocessing(ctx, entry, string(output), snapshot.ExitCode, false, maxOutputChars)
		if err != nil {
			return processResult{}, err
		}
		display, truncated, _ := truncateWithTemplate(processed.Output, maxOutputChars, truncationBannerTemplate)
		result.ExitCode = textutil.Pointer(snapshot.ExitCode)
		result.Output = display
		result.Truncated = truncated
		result.Warning = processed.Warning
		result.ToolError = processed.UnrecoverableError
		m.releaseEntry(id)
		return result, nil
	}
	m.notifyBackgroundListChange(snapshot)
	m.emitEvent(snapshot, processEvent{Type: EventBackgrounded})
	_ = deprioritizeManagedProcess(cmd.Process)
	processed, err := m.applyPostprocessing(ctx, entry, string(output), nil, true, maxOutputChars)
	if err != nil {
		return processResult{}, err
	}
	display, truncated, _ := truncateWithTemplate(processed.Output, maxOutputChars, truncationBannerTemplate)
	result.Running = true
	result.Backgrounded = true
	result.MovedToBackground = true
	result.Output = display
	result.Truncated = truncated
	result.Warning = processed.Warning
	result.ToolError = processed.UnrecoverableError
	return result, nil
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
	processed, err := m.applyPostprocessing(ctx, entry, string(recentOutput), snapshot.ExitCode, snapshot.Backgrounded, maxRecentPreviewBytes)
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
	select {
	case <-entry.done:
		return nil
	default:
	}
	select {
	case <-entry.done:
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return &PollingCanceledError{SessionID: entry.id, Active: entry.snapshot().Running}
		}
		return ctx.Err()
	}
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
