package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
)

type defaultBackgroundNoticeScheduler struct {
	engine *Engine

	mu        sync.Mutex
	pending   []*queuedSessionNotice
	scheduled bool
}

type queuedSessionNotice struct {
	event    *BackgroundShellEvent
	ready    bool
	policy   sessionNoticePolicy
	mutation steeringIntent
}

func (notice *queuedSessionNotice) runnable() bool {
	return notice.ready && notice.policy == sessionNoticePolicyScheduleTurn
}

func (notice *queuedSessionNotice) deferredUntilCompactionEnds() bool {
	return notice.ready && notice.policy == sessionNoticePolicyCommitOnly
}

func (notice *queuedSessionNotice) writeIntent() steeringIntent {
	if notice.event != nil {
		return steering.BackgroundNotice[*outputReducer](*notice.event)
	}
	return notice.mutation
}

type sessionNoticePolicy uint8

const (
	sessionNoticePolicyScheduleTurn sessionNoticePolicy = iota + 1
	sessionNoticePolicyCommitOnly
)

func (e *Engine) HandleBackgroundShellUpdate(evt BackgroundShellEvent, queueNotice bool) error {
	if e == nil {
		return ErrEngineClosed
	}
	return e.backgroundFlow.HandleBackgroundShellUpdate(evt, queueNotice)
}

func (e *Engine) HandleBackgroundShellUpdateNoticeOnly(evt BackgroundShellEvent) error {
	if e == nil {
		return ErrEngineClosed
	}
	return e.backgroundFlow.handleBackgroundShellUpdate(evt, true, sessionNoticePolicyCommitOnly)
}

func (e *Engine) RecordBackgroundShellUpdate(evt BackgroundShellEvent) error {
	return e.backgroundFlow.RecordBackgroundShellUpdate(evt)
}

func (e *Engine) QueueBackgroundShellContinuation(evt BackgroundShellEvent) {
	e.backgroundFlow.QueueBackgroundShellContinuation(evt)
}

func (e *Engine) RunBackgroundShellContinuation(ctx context.Context, evt BackgroundShellEvent) error {
	return e.backgroundFlow.RunBackgroundShellContinuation(ctx, evt)
}

func (e *Engine) SteerBackgroundContinuationFailure(err error) error {
	if err == nil {
		return errors.New("background continuation failure is required")
	}
	_, steerErr := e.steerRuntimeErrorFeedback(
		fmt.Errorf("background continuation failed: %w", err),
	)
	return steerErr
}

func (b *defaultBackgroundNoticeScheduler) HandleBackgroundShellUpdate(evt BackgroundShellEvent, queueNotice bool) error {
	return b.handleBackgroundShellUpdate(evt, queueNotice, sessionNoticePolicyScheduleTurn)
}

func (b *defaultBackgroundNoticeScheduler) handleBackgroundShellUpdate(
	evt BackgroundShellEvent,
	queueNotice bool,
	noticePolicy sessionNoticePolicy,
) error {
	queueNotice = queueNotice && evt.Type.IsTerminal()
	var notice *queuedSessionNotice
	if queueNotice {
		notice = b.appendDeveloperNotice(evt, false, noticePolicy)
	}
	_, accepted := sendIntent(b.engine, eiq.BackgroundUpdate[runtimeReducer](backgroundUpdate{
		event:  evt,
		notice: notice,
	}))
	if !accepted && queueNotice {
		b.removePendingNotices(func(pending *queuedSessionNotice) bool {
			return pending == notice
		})
	}
	if !accepted {
		return ErrEngineClosed
	}
	return nil
}

type backgroundUpdate struct {
	event  BackgroundShellEvent
	notice *queuedSessionNotice
}

func (r runtimeReducer) BackgroundUpdate(_ context.Context, u backgroundUpdate) (struct{}, error) {
	e := r.engine
	b := e.backgroundFlow
	evt, notice := u.event, u.notice
	if err := b.recordBackgroundShellUpdateRaw(evt); err != nil {
		if notice != nil {
			b.removePendingNotices(func(pending *queuedSessionNotice) bool {
				return pending == notice
			})
		}
		b.engine.surfaceRunErrorRaw(err)
		return struct{}{}, nil
	}
	if notice != nil {
		switch notice.policy {
		case sessionNoticePolicyCommitOnly:
			if err := b.commitStagedDeveloperNotice(notice); err != nil {
				b.engine.handleRuntimeAbort(err)
				return struct{}{}, err
			}
		case sessionNoticePolicyScheduleTurn:
			b.activateDeveloperNotice(notice)
		default:
			b.removePendingNotices(func(pending *queuedSessionNotice) bool {
				return pending == notice
			})
			b.engine.surfaceRunErrorRaw(fmt.Errorf("background notice policy %d is invalid", notice.policy))
		}
	}
	return struct{}{}, nil
}

func (b *defaultBackgroundNoticeScheduler) commitStagedDeveloperNotice(notice *queuedSessionNotice) error {
	b.engine.outputMutationMu.Lock()
	defer b.engine.outputMutationMu.Unlock()
	if b.engine.closed.Load() {
		b.removePendingNotices(func(pending *queuedSessionNotice) bool {
			return pending == notice
		})
		return ErrEngineClosed
	}
	if b.engine.compaction.ActiveSnapshot() != nil {
		b.markReady(notice)
		return nil
	}
	if len(b.removePendingNotices(func(pending *queuedSessionNotice) bool {
		return pending == notice
	})) == 0 {
		return nil
	}
	receipt, err := b.engine.applySteeringWithAdmissionCheck(
		sessionSteeringProvenance(),
		notice.writeIntent(),
	)
	return backgroundNoticeWriteOutcomeFromReceipt(receipt.Committed, err).runtimeAbort()
}

type backgroundNoticeWriteOutcome struct {
	committed bool
	err       error
}

func backgroundNoticeWriteOutcomeFromReceipt(committed bool, err error) backgroundNoticeWriteOutcome {
	if err == nil && !committed {
		err = errors.New("background notice persistence did not commit")
	}
	return backgroundNoticeWriteOutcome{committed: committed, err: err}
}

// Callers hold outputMutationMu so admission closes before another Session write.
func (b *defaultBackgroundNoticeScheduler) backgroundNoticeWriteOutcome(
	committed bool,
	err error,
) backgroundNoticeWriteOutcome {
	outcome := backgroundNoticeWriteOutcomeFromReceipt(committed, err)
	if outcome.err != nil && !outcome.committed {
		b.engine.stepLifecycle.closeAdmissionAfterRuntimeAbort()
	}
	return outcome
}

func (outcome backgroundNoticeWriteOutcome) runtimeAbort() error {
	if outcome.err == nil {
		return nil
	}
	return &resultGroupFatal{Committed: outcome.committed, Cause: outcome.err}
}

func (outcome backgroundNoticeWriteOutcome) ordinaryError() error {
	return outcome.err
}

func (b *defaultBackgroundNoticeScheduler) markReadyLocked(notice *queuedSessionNotice) bool {
	for index, pending := range b.pending {
		if pending == notice {
			if pending.ready {
				return true
			}
			pending.ready = true
			b.moveNoticeIntoReadyOrderLocked(index)
			return true
		}
	}
	return false
}

func (b *defaultBackgroundNoticeScheduler) moveNoticeIntoReadyOrderLocked(index int) {
	for index > 0 && !b.pending[index-1].ready {
		b.pending[index], b.pending[index-1] = b.pending[index-1], b.pending[index]
		index--
	}
}

func (b *defaultBackgroundNoticeScheduler) markReady(notice *queuedSessionNotice) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.markReadyLocked(notice)
}

func (b *defaultBackgroundNoticeScheduler) commitDeferredSessionNotices(out *outputReducer) error {
	var postCommitErr error
	deferred := b.removePendingNotices(func(pending *queuedSessionNotice) bool {
		return pending.deferredUntilCompactionEnds()
	})
	for _, mutation := range deferred {
		sessionOut := outputReducer{
			Engine:             out.Engine,
			steeringProvenance: sessionSteeringProvenance(),
			writer:             out.writer,
		}
		err := mutation.writeIntent().Apply(&sessionOut)
		out.receipt = sessionOut.receipt
		outcome := b.backgroundNoticeWriteOutcome(sessionOut.receipt.Committed, err)
		if outcome.err != nil {
			if !outcome.committed {
				return &resultGroupFatal{
					Committed: false,
					Cause:     errors.Join(postCommitErr, outcome.err),
				}
			}
			postCommitErr = errors.Join(postCommitErr, outcome.err)
		}
	}
	if postCommitErr != nil {
		return &resultGroupFatal{Committed: true, Cause: postCommitErr}
	}
	return nil
}

func (b *defaultBackgroundNoticeScheduler) removePendingNotices(
	matches func(*queuedSessionNotice) bool,
) []*queuedSessionNotice {
	b.mu.Lock()
	defer b.mu.Unlock()

	var removed []*queuedSessionNotice
	filtered := b.pending[:0]
	for _, pending := range b.pending {
		if matches(pending) {
			removed = append(removed, pending)
			continue
		}
		filtered = append(filtered, pending)
	}
	b.pending = filtered
	if !hasReadyBackgroundNotice(b.pending) {
		b.scheduled = false
	}
	return removed
}

func (b *defaultBackgroundNoticeScheduler) RecordBackgroundShellUpdate(evt BackgroundShellEvent) error {
	return b.engine.steerRuntime(backgroundShellUpdateIntents(evt)...)
}

func (b *defaultBackgroundNoticeScheduler) recordBackgroundShellUpdateRaw(evt BackgroundShellEvent) error {
	return b.engine.steerOrderedRaw(
		sessionSteeringProvenance(),
		backgroundShellUpdateIntents(evt)...,
	)
}

func backgroundShellUpdateIntents(evt BackgroundShellEvent) []steeringIntent {
	intent := steering.BackgroundUpdated[*outputReducer](evt)
	if evt.Type.IsTerminal() && evt.FinishedAt != nil {
		return []steeringIntent{steering.AgentActivity[*outputReducer](*evt.FinishedAt), intent}
	}
	return []steeringIntent{intent}
}

func (b *defaultBackgroundNoticeScheduler) QueueBackgroundShellContinuation(evt BackgroundShellEvent) {
	if !evt.Type.IsTerminal() {
		return
	}
	b.queueDeveloperNotice(evt, true)
}

func (b *defaultBackgroundNoticeScheduler) RunBackgroundShellContinuation(ctx context.Context, evt BackgroundShellEvent) error {
	if !evt.Type.IsTerminal() {
		return nil
	}
	b.queueDeveloperNotice(evt, false)
	_, err := b.runQueuedNotices(ctx)
	return err
}

func backgroundShellDeveloperNotice(evt BackgroundShellEvent) llm.Message {
	return llm.Message{
		Role:                 llm.RoleDeveloper,
		MessageType:          textutil.Value(llm.MessageTypeBackgroundNotice),
		Name:                 textutil.OptionalTrimmedString(evt.ID),
		BackgroundActivityID: textutil.Value(evt.ActivityID.String()),
		Content:              textutil.Value(formatBackgroundShellNotice(evt)),
		CompactContent:       textutil.Value(formatBackgroundShellCompact(evt)),
		BackgroundExitCode:   textutil.Pointer(evt.ExitCode),
	}
}

func formatBackgroundShellNotice(evt BackgroundShellEvent) string {
	if strings.TrimSpace(evt.NoticeText) != "" {
		return strings.TrimSpace(evt.NoticeText)
	}
	parts := []string{fmt.Sprintf("Background shell %s %s.", evt.ID, evt.State)}
	if code := evt.ExitCode; code != nil {
		parts = append(parts, fmt.Sprintf("Exit code: %d", *code))
	}
	preview := strings.TrimSpace(evt.Preview)
	if preview != "" {
		parts = append(parts, "Output:")
		parts = append(parts, preview)
	} else {
		parts = append(parts, "No output")
	}
	return strings.Join(parts, "\n")
}

func formatBackgroundShellCompact(evt BackgroundShellEvent) string {
	if strings.TrimSpace(evt.CompactText) != "" {
		return strings.TrimSpace(evt.CompactText)
	}
	text := fmt.Sprintf("Background shell %s %s", evt.ID, evt.State)
	if code := evt.ExitCode; code != nil {
		text = fmt.Sprintf("%s (exit %d)", text, *code)
	}
	return text
}

func (b *defaultBackgroundNoticeScheduler) queueDeveloperNotice(evt BackgroundShellEvent, schedule bool) {
	b.appendDeveloperNotice(evt, true, sessionNoticePolicyScheduleTurn)
	if !schedule || b.engine.stepLifecycle.IsBusy() {
		return
	}
	b.scheduleReadyNotice()
}

func (b *defaultBackgroundNoticeScheduler) appendDeveloperNotice(
	evt BackgroundShellEvent,
	ready bool,
	policy sessionNoticePolicy,
) *queuedSessionNotice {
	evt.ExitCode = textutil.Pointer(evt.ExitCode)
	notice := &queuedSessionNotice{
		event:  &evt,
		ready:  ready,
		policy: policy,
	}
	b.mu.Lock()
	b.pending = append(b.pending, notice)
	if ready {
		b.moveNoticeIntoReadyOrderLocked(len(b.pending) - 1)
	}
	b.mu.Unlock()
	return notice
}

func (b *defaultBackgroundNoticeScheduler) deferSessionMutation(mutation steeringIntent) {
	notice := &queuedSessionNotice{
		ready:    true,
		policy:   sessionNoticePolicyCommitOnly,
		mutation: mutation,
	}
	b.mu.Lock()
	b.pending = append(b.pending, notice)
	b.moveNoticeIntoReadyOrderLocked(len(b.pending) - 1)
	b.mu.Unlock()
}

// Serialize the compaction check and queue insertion with CompactionFinished's drain.
func (b *defaultBackgroundNoticeScheduler) deferSessionMutationDuringCompaction(mutation steeringIntent) bool {
	b.engine.outputMutationMu.Lock()
	defer b.engine.outputMutationMu.Unlock()
	if b.engine.compaction.ActiveSnapshot() == nil {
		return false
	}
	b.deferSessionMutation(mutation)
	return true
}

func (b *defaultBackgroundNoticeScheduler) activateDeveloperNotice(notice *queuedSessionNotice) {
	if notice == nil {
		return
	}
	shouldSchedule := false
	b.mu.Lock()
	if b.markReadyLocked(notice) && notice.runnable() && !b.scheduled && !b.engine.stepLifecycle.IsBusy() {
		b.scheduled = true
		shouldSchedule = true
	}
	b.mu.Unlock()
	if shouldSchedule {
		if !b.engine.launchLifecycleTask(b.processQueuedNotices) {
			b.clearScheduled()
		}
	}
}

func (b *defaultBackgroundNoticeScheduler) scheduleReadyNotice() {
	shouldSchedule := false
	b.mu.Lock()
	if hasReadyBackgroundNotice(b.pending) && !b.scheduled {
		b.scheduled = true
		shouldSchedule = true
	}
	b.mu.Unlock()
	if shouldSchedule {
		if !b.engine.launchLifecycleTask(b.processQueuedNotices) {
			b.clearScheduled()
		}
	}
}

func (b *defaultBackgroundNoticeScheduler) drainPendingNotices() []*queuedSessionNotice {
	return b.removePendingNotices(func(notice *queuedSessionNotice) bool {
		return notice.runnable()
	})
}

func (b *defaultBackgroundNoticeScheduler) restorePendingNotices(notices []*queuedSessionNotice) {
	if len(notices) == 0 {
		return
	}
	b.mu.Lock()
	b.pending = append(append([]*queuedSessionNotice(nil), notices...), b.pending...)
	b.scheduled = false
	b.mu.Unlock()
}

func (b *defaultBackgroundNoticeScheduler) flushPendingNotices(stepID string) (int, error) {
	pending := b.drainPendingNotices()
	flushed := 0
	for index, notice := range pending {
		receipt, err := b.engine.steerWithCommitReceipt(
			stepID,
			steering.BackgroundNotice[*outputReducer](*notice.event),
		)
		if receipt.Committed {
			flushed++
		}
		outcome := backgroundNoticeWriteOutcomeFromReceipt(receipt.Committed, err)
		if outcome.err != nil {
			restore := pending[index:]
			if outcome.committed {
				restore = pending[index+1:]
			}
			b.restorePendingNotices(restore)
			return flushed, outcome.ordinaryError()
		}
	}
	return flushed, nil
}

func (b *defaultBackgroundNoticeScheduler) HasPendingNotices() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, notice := range b.pending {
		if notice.runnable() {
			return true
		}
	}
	return false
}

func (b *defaultBackgroundNoticeScheduler) ConsumePendingBackgroundNotice(sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	return len(b.removePendingNotices(func(notice *queuedSessionNotice) bool {
		return notice.event != nil && strings.TrimSpace(notice.event.ID) == sessionID
	})) > 0
}

func (b *defaultBackgroundNoticeScheduler) ScheduleIfIdle() {
	if b.engine.stepLifecycle.IsBusy() {
		return
	}
	shouldSchedule := false
	b.mu.Lock()
	if hasReadyBackgroundNotice(b.pending) && !b.scheduled {
		b.scheduled = true
		shouldSchedule = true
	}
	b.mu.Unlock()
	if shouldSchedule {
		if !b.engine.launchLifecycleTask(b.processQueuedNotices) {
			b.clearScheduled()
		}
	}
}

type invalidBackgroundCompletionProvenanceError struct {
	SessionID int
}

func (e invalidBackgroundCompletionProvenanceError) Error() string {
	return fmt.Sprintf(
		"write_stdin completion provenance has invalid session ID %d",
		e.SessionID,
	)
}

func harvestedBackgroundCompletionSessionID(res tools.Result) (string, bool, error) {
	if res.Name != toolspec.ToolWriteStdin || res.CompletedBackgroundSessionID == nil {
		return "", false, nil
	}
	if *res.CompletedBackgroundSessionID <= 0 {
		return "", false, invalidBackgroundCompletionProvenanceError{
			SessionID: *res.CompletedBackgroundSessionID,
		}
	}
	return strconv.Itoa(*res.CompletedBackgroundSessionID), true, nil
}

func (b *defaultBackgroundNoticeScheduler) processQueuedNotices(ctx context.Context) *resultGroupFatal {
	if _, err := b.runQueuedNotices(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		if fatal, abort := resultGroupFatalFromError(err); abort {
			return fatal
		}
		if steerErr := b.engine.SteerBackgroundContinuationFailure(err); steerErr != nil {
			b.engine.surfaceRunError(errors.Join(err, steerErr))
		}
	}
	return nil
}

func (b *defaultBackgroundNoticeScheduler) runQueuedNotices(ctx context.Context) (assistant llm.Message, err error) {
	if len(b.pendingSnapshot()) == 0 {
		b.clearScheduled()
		return llm.Message{}, nil
	}
	err = b.engine.stepLifecycle.Run(ctx, exclusiveStepOptions{EmitRunState: true, ActiveKind: ActiveKindBackground}, func(stepCtx context.Context, stepID string) error {
		if err := b.engine.ensureMetaContextForRequest(stepCtx, stepID); err != nil {
			return err
		}
		flushed, flushErr := b.flushPendingNotices(stepID)
		if flushErr != nil {
			return flushErr
		}
		if flushed == 0 {
			return nil
		}
		msg, runErr := b.engine.runStepLoop(stepCtx, stepID)
		assistant = msg
		return runErr
	})
	if err != nil && b.HasPendingNotices() {
		b.clearScheduled()
	}
	if errors.Is(err, ErrAgentBusy) {
		b.clearScheduled()
		return llm.Message{}, nil
	}
	return assistant, err
}

func (b *defaultBackgroundNoticeScheduler) pendingSnapshot() []*queuedSessionNotice {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := make([]*queuedSessionNotice, 0, len(b.pending))
	for _, notice := range b.pending {
		if notice.runnable() {
			pending = append(pending, notice)
		}
	}
	return pending
}

func (b *defaultBackgroundNoticeScheduler) clearScheduled() {
	b.mu.Lock()
	b.scheduled = false
	b.mu.Unlock()
}

func hasReadyBackgroundNotice(notices []*queuedSessionNotice) bool {
	for _, notice := range notices {
		if notice.runnable() {
			return true
		}
	}
	return false
}
