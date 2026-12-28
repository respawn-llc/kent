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
			entry.publishSnapshotLocked()
		}
		entry.mu.Unlock()
	}
	descendants := make(map[*processEntry][]managedProcessIdentity)
	var cleanupErrors []error
	for _, entry := range entries {
		children, err := entry.terminate()
		if err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if len(children) > 0 {
			descendants[entry] = children
		}
	}

	graceDeadline := time.Now().Add(m.closeGracePeriod)
	for _, entry := range entries {
		waitForEntryExit(entry, time.Until(graceDeadline))
	}
	for len(descendants) > 0 {
		force := !time.Now().Before(graceDeadline)
		processes, snapshotErr := managedProcessSnapshot()
		if snapshotErr != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("probe background shell descendants: %w", snapshotErr))
			if !force {
				// Take a fresh snapshot for escalation even if the grace probe failed.
				graceDeadline = time.Now()
				continue
			}
		}
		for entry, children := range descendants {
			living := livingManagedDescendantPIDsIn(children, processes)
			if len(living) == 0 {
				delete(descendants, entry)
			} else if force {
				if err := forceKillManagedDescendants(living); err != nil {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("kill descendants for background shell %s: %w", entry.id, err))
				}
			}
		}
		if force || len(descendants) == 0 {
			break
		}
		time.Sleep(min(10*time.Millisecond, time.Until(graceDeadline)))
	}
	for _, entry := range entries {
		if entry.isRunning() {
			if err := forceKillManagedRoot(entry.cmd.Process); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("kill background shell %s: %w", entry.id, err))
			}
		}
	}

	deadline := time.Now().Add(m.closeWaitTimeout)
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

func (entry *processEntry) terminate() ([]managedProcessIdentity, error) {
	process := entry.cmd.Process
	var children []managedProcessIdentity
	var captureErr, terminateErr error
	if entry.isRunning() {
		children, captureErr = captureManagedDescendants(process)
	}
	if entry.isRunning() {
		terminateErr = terminateManagedProcess(process, children)
	} else {
		// The root can exit during capture, leaving its process group behind.
		group, err := captureCompletedManagedProcessGroup(process)
		children = mergeManagedProcessIdentities(children, group)
		captureErr = errors.Join(captureErr, err)
		terminateErr = terminateManagedDescendants(children)
	}
	if captureErr != nil {
		captureErr = fmt.Errorf("capture descendants for background shell %s: %w", entry.id, captureErr)
	}
	if terminateErr != nil {
		terminateErr = fmt.Errorf("terminate background shell %s: %w", entry.id, terminateErr)
	}
	return children, errors.Join(captureErr, terminateErr)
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
	snapshot := entry.closeOnExit(exitCode, state)
	if !snapshot.Backgrounded {
		m.entries.Delete(entry.id)
		return
	}
	m.notifyBackgroundListChange(snapshot)
	eventType := EventCompleted
	if snapshot.State == "killed" {
		eventType = EventKilled
	}
	event := m.buildTerminalEvent(entry, eventType, snapshot)
	m.emitCompletionEvent(entry, snapshot, event)
	m.enforceCompletedRetention()
}

func (m *Manager) buildTerminalEvent(entry *processEntry, eventType EventType, snapshot processSnapshot) processEvent {
	fullOutput, readErr := readCapturedOutputLimited(entry.capture.Open, maxFullLogPostprocessBytes)
	if readErr == nil {
		processed, postprocessErr := entry.applyPostprocessing(context.Background(), fullOutput, snapshot, defaultLimit)
		if postprocessErr == nil && processed.Processed && strings.TrimSpace(processed.UnrecoverableError) == "" {
			return newFinalizedBackgroundEvent(eventType, processed.Output, processed.Warning)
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
	return newFallbackBackgroundEvent(eventType, preview, warning, removed), nil
}

func (m *Manager) emitCompletionEvent(entry *processEntry, snapshot processSnapshot, event processEvent) {
	entry.interactMu.Lock()
	defer entry.interactMu.Unlock()
	var pending *terminalEventCache
	if !m.emitEvent(snapshot, event) {
		pending = cacheTerminalEvent(entry, snapshot, event)
	}
	entry.mu.Lock()
	entry.terminalEvent = pending
	entry.terminalDelivered = pending == nil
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
	cached := entry.terminalEvent
	entry.mu.Unlock()
	if cached == nil || cached.snapshot.OwnerSessionID != ownerSessionID {
		return
	}
	if m.emitEvent(cached.snapshot, cached.event()) {
		entry.mu.Lock()
		entry.terminalDelivered = true
		entry.terminalEvent = nil
		entry.mu.Unlock()
		cached.release()
	}
}

func (c *terminalEventCache) release() {
	if c.artifact != nil {
		c.artifact.Release()
	}
}

func cacheTerminalEvent(entry *processEntry, snapshot processSnapshot, event processEvent) *terminalEventCache {
	cached := &terminalEventCache{metadata: event, snapshot: snapshot}
	if event.completion == nil || event.completion.output.command == "" {
		return cached
	}
	completion := *event.completion
	output := completion.output.command
	completion.output.command = ""
	cached.metadata.completion = &completion
	if len(output) > maxFullLogPostprocessBytes {
		cached.err = fmt.Errorf("postprocessed terminal output exceeds cache limit %d", maxFullLogPostprocessBytes)
		return cached
	}
	artifact, err := entry.capture.RetainCompletion(output)
	cached.artifact = artifact
	if err != nil {
		cached.err = fmt.Errorf("cache postprocessed terminal output: %w", err)
	}
	return cached
}

func (c *terminalEventCache) event() processEvent {
	if c.err != nil {
		return c.fallbackEvent(c.err)
	}
	event := c.metadata
	if c.artifact == nil {
		return event
	}
	output, err := c.artifact.Read()
	if err != nil {
		return c.fallbackEvent(fmt.Errorf("read cached postprocessed terminal output: %w", err))
	}
	completion := *event.completion
	completion.output.command = output
	event.completion = &completion
	return event
}

func (c *terminalEventCache) fallbackEvent(cause error) processEvent {
	warning, err := postprocess.NewWarning(fmt.Sprintf("background terminal delivery cache failed: %v", cause))
	if err != nil {
		return processEvent{Type: c.metadata.Type}
	}
	return newFallbackBackgroundEvent(
		c.metadata.Type,
		limitModelVisibleFallbackOutput(c.snapshot.RecentOutput, c.snapshot.RawOutput),
		warning,
		1,
	)
}

func (entry *processEntry) waitForOutput(ctx context.Context, duration time.Duration) error {
	var timeout <-chan time.Time
	if entry.isRunning() {
		if duration <= 0 {
			return nil
		}
		timeout = time.After(duration)
	}
	select {
	case <-timeout:
		return nil
	case <-entry.outputFinalized:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) collectUntil(ctx context.Context, entry *processEntry, deadline time.Time) ([]byte, error) {
	var collected bytes.Buffer
	for {
		collected.Write(entry.drainPending())
		if !entry.isRunning() {
			return collected.Bytes(), entry.waitForOutput(ctx, 0)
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
