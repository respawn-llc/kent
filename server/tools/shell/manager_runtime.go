package shell

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"core/server/tools/shell/postprocess"
	"core/shared/invariant"
	"core/shared/runtimeids"
)

func (m *Manager) List() []Snapshot {
	if m == nil {
		return nil
	}
	entries := m.processEntries()
	out := make([]Snapshot, 0, len(entries))
	for _, entry := range entries {
		if snapshot, err := entry.snapshot().fileSnapshot(); err == nil {
			out = append(out, snapshot)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Running != out[j].Running {
			return out[i].Running
		}
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (m *Manager) CurrentSnapshots() []Snapshot {
	if m == nil {
		return nil
	}
	entries := m.processEntries()
	out := make([]Snapshot, 0, len(entries))
	for _, entry := range entries {
		entry.mu.Lock()
		facts := entry.snapshotLocked()
		entry.mu.Unlock()
		if snapshot, err := facts.fileSnapshot(); err == nil {
			out = append(out, snapshot)
		}
	}
	return out
}

// RunningProcesses reports live process facts without opening or projecting output.
func (m *Manager) RunningProcesses() []RunningProcess {
	if m == nil {
		return nil
	}
	var running []RunningProcess
	for _, entry := range m.processEntries() {
		entry.mu.Lock()
		if entry.running {
			running = append(running, RunningProcess{ID: entry.id, Command: entry.command, Workdir: entry.workdir})
		}
		entry.mu.Unlock()
	}
	return running
}

func (m *Manager) Count() int {
	if m == nil {
		return 0
	}
	count := 0
	for _, entry := range m.processEntries() {
		if entry.snapshot().Running {
			count++
		}
	}
	return count
}

func (m *Manager) Snapshot(id string) (Snapshot, error) {
	entry, err := m.readEntry(strings.TrimSpace(id))
	if err != nil {
		return Snapshot{}, err
	}
	m.touchEntry(entry)
	return entry.snapshot().fileSnapshot()
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	entries := m.processEntries()

	for _, entry := range entries {
		entry.mu.Lock()
		if entry.stdin != nil {
			_ = entry.stdin.Close()
			entry.stdin = nil
			entry.stdinOpen = false
			entry.publishSnapshotLocked()
		}
		entry.mu.Unlock()
	}
	type closeTarget struct {
		entry       *processEntry
		process     *os.Process
		descendants []managedProcessIdentity
		rootExited  bool
	}
	targets := make([]closeTarget, 0, len(entries))
	var cleanupErrors []error
	for _, entry := range entries {
		entry.mu.Lock()
		process := entry.cmd.Process
		running := entry.running
		entry.mu.Unlock()
		if process != nil {
			var descendants []managedProcessIdentity
			var captureErr error
			if running {
				descendants, captureErr = captureManagedDescendants(process)
			}
			rootRunning := entry.isRunning()
			if !rootRunning {
				groupMembers, groupCaptureErr := captureCompletedManagedProcessGroup(process)
				descendants = mergeManagedProcessIdentities(descendants, groupMembers)
				captureErr = errors.Join(captureErr, groupCaptureErr)
			}
			if captureErr != nil {
				cleanupErrors = append(
					cleanupErrors,
					fmt.Errorf("capture descendants for background shell %s: %w", entry.id, captureErr),
				)
			}
			if !rootRunning && len(descendants) == 0 {
				continue
			}
			targets = append(targets, closeTarget{
				entry:       entry,
				process:     process,
				descendants: descendants,
				rootExited:  !rootRunning,
			})
			var terminateErr error
			if rootRunning {
				terminateErr = terminateManagedProcess(process, descendants)
			} else {
				terminateErr = terminateManagedDescendants(descendants)
			}
			if terminateErr != nil {
				cleanupErrors = append(
					cleanupErrors,
					fmt.Errorf("terminate background shell %s: %w", entry.id, terminateErr),
				)
			}
		}
	}

	gracePeriod := m.closeGracePeriod
	if gracePeriod <= 0 {
		gracePeriod = closeGracePeriod
	}
	graceDeadline := time.Now().Add(gracePeriod)
	for index := range targets {
		if targets[index].rootExited {
			continue
		}
		targets[index].rootExited = waitForEntryExit(targets[index].entry, time.Until(graceDeadline))
	}
	hasDescendants := false
	for _, target := range targets {
		if len(target.descendants) > 0 {
			hasDescendants = true
			break
		}
	}
	for time.Now().Before(graceDeadline) {
		if !hasDescendants {
			break
		}
		processes, snapshotErr := managedProcessSnapshot()
		if snapshotErr != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("probe background shell descendants: %w", snapshotErr))
			break
		}
		allDescendantsExited := true
		for _, target := range targets {
			if len(livingManagedDescendantPIDsIn(target.descendants, processes)) > 0 {
				allDescendantsExited = false
				break
			}
		}
		if allDescendantsExited {
			break
		}
		time.Sleep(min(10*time.Millisecond, time.Until(graceDeadline)))
	}
	var currentProcesses map[int]managedProcessSnapshotEntry
	var probeErr error
	if hasDescendants {
		currentProcesses, probeErr = managedProcessSnapshot()
		if probeErr != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("probe background shell descendants: %w", probeErr))
		}
	}
	for _, target := range targets {
		livingDescendants := livingManagedDescendantPIDsIn(target.descendants, currentProcesses)
		if len(livingDescendants) > 0 {
			if forceErr := forceKillManagedDescendants(livingDescendants); forceErr != nil {
				cleanupErrors = append(
					cleanupErrors,
					fmt.Errorf("kill descendants for background shell %s: %w", target.entry.id, forceErr),
				)
			}
		}
		rootExited := target.rootExited || waitForEntryExit(target.entry, 0)
		if !rootExited {
			if forceErr := forceKillManagedRoot(target.process); forceErr != nil {
				cleanupErrors = append(
					cleanupErrors,
					fmt.Errorf("kill background shell %s: %w", target.entry.id, forceErr),
				)
			}
		}
	}

	waitTimeout := m.closeWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = closeWaitTimeout
	}
	deadline := time.Now().Add(waitTimeout)
	pending := make([]string, 0)
	for _, entry := range entries {
		if waitForEntryExit(entry, time.Until(deadline)) {
			continue
		}
		pending = append(pending, entry.id)
	}
	if len(pending) > 0 {
		cleanupErrors = append(
			cleanupErrors,
			fmt.Errorf("timed out waiting for background shells to exit: %s", strings.Join(pending, ", ")),
		)
	}
	return errors.Join(cleanupErrors...)
}

func (m *Manager) entry(id string) (*processEntry, error) {
	entry, err := m.readEntry(id)
	if err != nil {
		return nil, ErrResultUnavailable
	}
	m.touchEntry(entry)
	return entry, nil
}

func (m *Manager) touchEntry(entry *processEntry) {
	order := m.accessSequence.Add(1)
	for previous := entry.accessOrder.Load(); previous < order; previous = entry.accessOrder.Load() {
		if entry.accessOrder.CompareAndSwap(previous, order) {
			return
		}
	}
}

func (m *Manager) readEntry(id string) (*processEntry, error) {
	if m == nil {
		return nil, ErrResultUnavailable
	}
	value, ok := m.entries.Load(id)
	if !ok {
		return nil, ErrResultUnavailable
	}
	return value.(*processEntry), nil
}

func (m *Manager) processEntries() []*processEntry {
	entries := make([]*processEntry, 0)
	m.entries.Range(func(_, value any) bool {
		entries = append(entries, value.(*processEntry))
		return true
	})
	return entries
}

func (m *Manager) emitEvent(snapshot processSnapshot, evt processEvent) bool {
	m.mu.Lock()
	handler := m.onEvent
	m.mu.Unlock()
	if handler == nil {
		return false
	}
	return handler(snapshot, evt)
}

func (m *Manager) waitForExit(entry *processEntry) {
	defer close(entry.done)
	err := entry.cmd.Wait()
	m.releaseProcessSlot()
	exitCode, state := processExitState(err)
	if !entry.isBackgrounded() {
		entry.setExited(exitCode, state)
		m.releaseEntry(entry.id)
		return
	}
	snapshot := entry.closeOnExit(exitCode, state)
	m.notifyBackgroundListChange(snapshot)
	eventType := EventCompleted
	if snapshot.State == "killed" {
		eventType = EventKilled
	}
	event := m.buildTerminalEvent(entry, eventType, snapshot)
	m.emitCompletionEvent(entry, snapshot, event)
	m.enforceCompletedRetention()
	entry.signal()
}

func (m *Manager) buildTerminalEvent(entry *processEntry, eventType EventType, snapshot processSnapshot) processEvent {
	fullOutput, readErr := readCapturedOutputLimited(entry.capture.Open, maxFullLogPostprocessBytes)
	if readErr == nil {
		processed, postprocessErr := m.applyPostprocessing(context.Background(), entry, fullOutput, snapshot.ExitCode, true, defaultLimit)
		if postprocessErr == nil && processed.Processed && strings.TrimSpace(processed.UnrecoverableError) == "" {
			return newFinalizedBackgroundEvent(eventType, processed.Output, processed.Warning, false)
		}
		warning := processed.Warning
		if postprocessErr != nil {
			warning, postprocessErr = mergeOperationalWarning(warning, fmt.Sprintf("background postprocess failed: %v", postprocessErr))
			if postprocessErr != nil {
				return processEvent{Type: eventType}
			}
		} else if strings.TrimSpace(processed.UnrecoverableError) != "" {
			warning, postprocessErr = mergeOperationalWarning(warning, processed.UnrecoverableError)
			if postprocessErr != nil {
				return processEvent{Type: eventType}
			}
		}
		return fallbackOrBareBackgroundEvent(entry.capture.Open, eventType, snapshot.RawOutput, warning)
	}
	warning, warningErr := mergeOperationalWarning(nil, fmt.Sprintf("full output log skipped: %v", readErr))
	if warningErr != nil {
		return processEvent{Type: eventType}
	}
	return fallbackOrBareBackgroundEvent(entry.capture.Open, eventType, snapshot.RawOutput, warning)
}

func fallbackOrBareBackgroundEvent(open outputReader, eventType EventType, rawOutput bool, warning postprocess.Warning) processEvent {
	fallback, fallbackErr := fallbackBackgroundEvent(open, eventType, rawOutput, warning)
	if fallbackErr != nil {
		return processEvent{Type: eventType}
	}
	return fallback
}

func fallbackBackgroundEvent(open outputReader, eventType EventType, rawOutput bool, warning postprocess.Warning) (processEvent, error) {
	preview, truncated, err := readCapturedBackgroundSummary(open, defaultLimit, BackgroundOutputDefault, !rawOutput)
	if err != nil {
		warning, err = mergeOperationalWarning(warning, fmt.Sprintf("failed to read output preview: %v", err))
		if err != nil {
			return processEvent{}, err
		}
		preview = ""
	}
	preview = limitModelVisibleFallbackOutput(preview, rawOutput)
	removed := 0
	if truncated {
		removed = 1
	}
	return newFallbackBackgroundEvent(eventType, preview, warning, removed, false), nil
}

func (m *Manager) emitCompletionEvent(entry *processEntry, snapshot processSnapshot, event processEvent) {
	entry.interactMu.Lock()
	defer entry.interactMu.Unlock()
	delivered := m.emitEvent(snapshot, event)
	entry.mu.Lock()
	entry.terminalDelivered = entry.terminalDelivered || delivered
	entry.mu.Unlock()
	if delivered {
		return
	}
	cached := cacheTerminalEvent(entry, snapshot, event)
	entry.mu.Lock()
	entry.terminalEvent = cached
	entry.mu.Unlock()
}

func (m *Manager) RetryTerminalEvents(ownerSessionID string) {
	ownerSessionID = strings.TrimSpace(ownerSessionID)
	entries := m.processEntries()
	for _, entry := range entries {
		entry.mu.Lock()
		pending := entry.ownerSessionID == ownerSessionID &&
			entry.backgrounded &&
			!entry.running &&
			!entry.terminalDelivered
		entry.mu.Unlock()
		if pending {
			m.retryTerminalEvent(entry, ownerSessionID)
		}
	}
}

func (m *Manager) retryTerminalEvent(entry *processEntry, ownerSessionID string) {
	entry.interactMu.Lock()
	defer func() {
		entry.interactMu.Unlock()
		m.enforceCompletedRetention()
	}()
	entry.mu.Lock()
	if entry.ownerSessionID != ownerSessionID ||
		entry.terminalDelivered {
		entry.mu.Unlock()
		return
	}
	cached := entry.terminalEvent
	entry.mu.Unlock()
	if cached == nil {
		return
	}
	event := cached.event()
	delivered := m.emitEvent(cached.snapshot, event)
	entry.mu.Lock()
	entry.terminalDelivered = entry.terminalDelivered || delivered
	if delivered {
		entry.terminalEvent = nil
	}
	entry.mu.Unlock()
	if delivered {
		cached.release()
	}
}

func (c *terminalEventCache) release() {
	if c.completion != nil && c.completion.artifact != nil {
		c.completion.artifact.Release()
	}
}

func cacheTerminalEvent(entry *processEntry, snapshot processSnapshot, event processEvent) *terminalEventCache {
	cached := &terminalEventCache{
		eventType:        event.Type,
		snapshot:         snapshot,
		noticeSuppressed: event.NoticeSuppressed,
	}
	if event.completion == nil {
		return cached
	}
	completion := &terminalCompletionCache{
		source:  event.completion.source,
		warning: event.completion.output.warning,
		removed: event.completion.removed,
	}
	cached.completion = completion
	output := event.completion.output.command
	if output == "" {
		return cached
	}
	if len(output) > maxFullLogPostprocessBytes {
		cached.err = fmt.Errorf("postprocessed terminal output exceeds cache limit %d", maxFullLogPostprocessBytes)
		return cached
	}
	artifact, err := entry.capture.RetainCompletion(output)
	completion.artifact = artifact
	if err != nil {
		cached.err = fmt.Errorf("cache postprocessed terminal output: %w", err)
		return cached
	}
	return cached
}

func (c *terminalEventCache) event() processEvent {
	if c == nil {
		panic("terminal event cache is required")
	}
	if c.err != nil {
		return c.fallbackEvent(c.err)
	}
	event := processEvent{
		Type:             c.eventType,
		NoticeSuppressed: c.noticeSuppressed,
	}
	if c.completion == nil {
		return event
	}
	output := ""
	if c.completion.artifact != nil {
		cachedOutput, err := c.completion.artifact.Read()
		if err != nil {
			return c.fallbackEvent(fmt.Errorf("read cached postprocessed terminal output: %w", err))
		}
		output = cachedOutput
	}
	event.completion = &completionOutput{
		source:  c.completion.source,
		output:  newVisibleShellOutput(output, c.completion.warning),
		removed: c.completion.removed,
	}
	return event
}

func (c *terminalEventCache) fallbackEvent(cause error) processEvent {
	warning, err := postprocess.NewWarning(fmt.Sprintf("background terminal delivery cache failed: %v", cause))
	if err != nil {
		return processEvent{
			Type:             c.eventType,
			NoticeSuppressed: c.noticeSuppressed,
		}
	}
	return newFallbackBackgroundEvent(
		c.eventType,
		limitModelVisibleFallbackOutput(c.snapshot.RecentOutput, c.snapshot.RawOutput),
		warning,
		1,
		c.noticeSuppressed,
	)
}

func (m *Manager) collectUntil(ctx context.Context, entry *processEntry, deadline time.Time) ([]byte, error) {
	return m.observeUntil(ctx, entry, deadline, true)
}

func (m *Manager) waitUntil(ctx context.Context, entry *processEntry, deadline time.Time) error {
	_, err := m.observeUntil(ctx, entry, deadline, false)
	return err
}

func (m *Manager) observeUntil(ctx context.Context, entry *processEntry, deadline time.Time, collect bool) ([]byte, error) {
	var collected bytes.Buffer
	collectPending := func() {
		pending := entry.drainPending()
		if collect && len(pending) > 0 {
			_, _ = collected.Write(pending)
		}
	}
	for {
		collectPending()
		if !entry.isRunning() {
			select {
			case <-entry.outputFinalized:
			case <-ctx.Done():
				return collected.Bytes(), ctx.Err()
			}
			collectPending()
			return collected.Bytes(), nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return collected.Bytes(), nil
		}
		select {
		case <-ctx.Done():
			return collected.Bytes(), ctx.Err()
		case <-entry.notify:
		case <-time.After(remaining):
			return collected.Bytes(), nil
		}
	}
}

func (m *Manager) allocateProcessSlot(ownerID string, shortID *runtimeids.SessionShortID) (string, outputCapture, error) {
	identity := runtimeids.SessionIdentity{ShortID: shortID}
	if shortID == nil {
		id, err := runtimeids.ParseSessionID(ownerID)
		if err != nil {
			return "", nil, fmt.Errorf("shell log Session identity: %w", err)
		}
		identity.ID = id
	} else if _, err := runtimeids.NewSessionShortID(shortID.Int64()); err != nil {
		return "", nil, fmt.Errorf("shell log Session identity: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", nil, errors.New("background shell manager is closed")
	}
	if m.occupiedSlots >= m.maxConcurrent {
		return "", nil, &ConcurrentShellLimitError{Limit: m.maxConcurrent}
	}
	open, err := m.prepareCapture(identity)
	if err != nil {
		return "", nil, err
	}
	for {
		id := strconv.Itoa(m.nextID)
		m.nextID++
		capture, err := open(id)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		m.occupiedSlots++
		return id, capture, nil
	}
}

func (m *Manager) releaseProcessSlot() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.occupiedSlots--
}

func (m *Manager) releaseEntry(id string) {
	m.mu.Lock()
	entry, found := m.entries.LoadAndDelete(id)
	m.mu.Unlock()
	if found {
		m.notifyBackgroundListChange(entry.(*processEntry).snapshot())
	}
}

func (m *Manager) enforceCompletedRetention() {
	m.mu.Lock()
	completed := 0
	type candidate struct {
		entry *processEntry
		order uint64
	}
	var candidates []candidate
	for _, entry := range m.processEntries() {
		entry.mu.Lock()
		finalized := !entry.running && (entry.terminalDelivered || entry.terminalEvent != nil)
		delivered := entry.terminalDelivered
		entry.mu.Unlock()
		if finalized {
			completed++
			if delivered {
				candidates = append(candidates, candidate{entry: entry, order: entry.accessOrder.Load()})
			}
		}
	}
	evictions := min(max(0, completed-completedProcessRetentionLimit), len(candidates))
	if evictions > 0 {
		slices.SortFunc(candidates, func(a, b candidate) int { return cmp.Compare(a.order, b.order) })
	}
	removed := make([]*processEntry, 0, evictions)
	for _, candidate := range candidates[:evictions] {
		removed = append(removed, candidate.entry)
		m.entries.Delete(candidate.entry.id)
	}
	completed -= evictions
	overflow := completed > completedProcessRetentionLimit
	m.mu.Unlock()
	for _, entry := range removed {
		entry.capture.Release()
		m.notifyBackgroundListChange(entry.snapshot())
	}
	if overflow {
		invariant.NewPolicy(invariant.WithSink(invariant.SinkFunc(func(diagnostic invariant.Diagnostic) {
			slog.Error("background shell retention invariant", "diagnostic", diagnostic)
		}))).Check(false, invariant.FailureDiagnostic(
			invariant.ScopeBackgroundEvent,
			"retain_completed_shells",
			fmt.Errorf("%d completed shells exceed limit %d because terminal notices are undelivered", completed, completedProcessRetentionLimit),
		))
	}
}

func (m *Manager) normalizeExecYieldTime(value time.Duration) time.Duration {
	minimum := m.minimumExecToBgTimeOrDefault()
	if value <= 0 {
		value = minimum
	}
	if value < minimum {
		return minimum
	}
	return value
}

func (m *Manager) minimumExecToBgTimeOrDefault() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.minimumExecToBgTime <= 0 {
		return defaultMinimumExecToBgTime
	}
	return m.minimumExecToBgTime
}
