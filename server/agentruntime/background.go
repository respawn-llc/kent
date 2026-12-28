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
	pending   []*queuedBackgroundNotice
	scheduled bool
}

type queuedBackgroundNotice struct {
	event  BackgroundShellEvent
	ready  bool
	policy backgroundNoticePolicy
}

func (notice *queuedBackgroundNotice) runnable() bool {
	return notice.ready && notice.policy == backgroundNoticePolicyScheduleTurn
}

func (notice *queuedBackgroundNotice) deferredUntilCompactionEnds() bool {
	return notice.ready && notice.policy == backgroundNoticePolicyCommitOnly
}

type backgroundNoticePolicy uint8

const (
	backgroundNoticePolicyScheduleTurn backgroundNoticePolicy = iota + 1
	backgroundNoticePolicyCommitOnly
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
	return e.backgroundFlow.handleBackgroundShellUpdate(evt, true, backgroundNoticePolicyCommitOnly)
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
	return b.handleBackgroundShellUpdate(evt, queueNotice, backgroundNoticePolicyScheduleTurn)
}

func (b *defaultBackgroundNoticeScheduler) handleBackgroundShellUpdate(
	evt BackgroundShellEvent,
	queueNotice bool,
	noticePolicy backgroundNoticePolicy,
) error {
	queueNotice = queueNotice && evt.Type.IsTerminal()
	var notice *queuedBackgroundNotice
	if queueNotice {
		notice = b.appendDeveloperNotice(evt, false, noticePolicy)
	}
	_, accepted := sendIntent(b.engine, eiq.BackgroundUpdate[runtimeReducer](backgroundUpdate{
		event:  evt,
		notice: notice,
	}))
	if !accepted && queueNotice {
		b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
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
	notice *queuedBackgroundNotice
}

func (r runtimeReducer) BackgroundUpdate(_ context.Context, u backgroundUpdate) (struct{}, error) {
	e := r.engine
	b := e.backgroundFlow
	evt, notice := u.event, u.notice
	if err := b.recordBackgroundShellUpdateRaw(evt); err != nil {
		if notice != nil {
			b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
				return pending == notice
			})
		}
		b.engine.surfaceRunErrorRaw(err)
		return struct{}{}, nil
	}
	if notice != nil {
		switch notice.policy {
		case backgroundNoticePolicyCommitOnly:
			if err := b.commitStagedDeveloperNotice(notice); err != nil {
				b.abortRuntimeAfterBackgroundNoticeFailure(err)
				return struct{}{}, err
			}
		case backgroundNoticePolicyScheduleTurn:
			b.activateDeveloperNotice(notice)
		default:
			b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
				return pending == notice
			})
			b.engine.surfaceRunErrorRaw(fmt.Errorf("background notice policy %d is invalid", notice.policy))
		}
	}
	return struct{}{}, nil
}

func (b *defaultBackgroundNoticeScheduler) commitStagedDeveloperNotice(notice *queuedBackgroundNotice) error {
	b.engine.outputMutationMu.Lock()
	defer b.engine.outputMutationMu.Unlock()
	if b.engine.compaction.ActiveSnapshot() != nil {
		b.markReady(notice)
		return nil
	}
	if len(b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
		return pending == notice
	})) == 0 {
		return nil
	}
	receipt, err := b.engine.applySteering(
		sessionSteeringProvenance(),
		steering.BackgroundNotice[*outputReducer](notice.event),
	)
	return backgroundNoticeCommitError(receipt.Committed, err)
}

func backgroundNoticeCommitError(committed bool, err error) error {
	if err == nil && committed {
		return nil
	}
	if err == nil {
		err = errors.New("background notice persistence did not commit")
	}
	return &resultGroupFatal{Committed: committed, Cause: err}
}

func (b *defaultBackgroundNoticeScheduler) abortRuntimeAfterBackgroundNoticeFailure(err error) {
	fatal, isFatal := resultGroupFatalFromError(err)
	if !isFatal {
		b.engine.surfaceRunErrorRaw(err)
		return
	}
	if fatal.Committed {
		b.reportCommittedNoticeFailure(fatal)
		return
	}
	if b.engine.stepLifecycle.requestRuntimeAbort(fatal) {
		return
	}
	if !b.engine.launchLifecycleTask(func(context.Context) *resultGroupFatal {
		message := runtimeAbortFeedbackMessage(fatal)
		if message != "" {
			if steerErr := b.engine.steerLifecycleClose(
				steering.StreamingErrorUpdated[*outputReducer](&message),
			); steerErr != nil {
				b.engine.surfaceRunErrorRaw(steerErr)
			}
		}
		b.engine.closeAdmissionAfterRuntimeAbort()
		return fatal
	}) {
		b.engine.closeAdmissionAfterRuntimeAbort()
	}
}

func (b *defaultBackgroundNoticeScheduler) reportCommittedNoticeFailure(fatal *resultGroupFatal) {
	if fatal == nil {
		return
	}
	message := runtimeAbortFeedbackMessage(fatal)
	if message == "" {
		return
	}
	if err := b.engine.steerLifecycleClose(
		steering.StreamingErrorUpdated[*outputReducer](&message),
	); err != nil {
		b.engine.surfaceRunErrorRaw(err)
	}
}

func (b *defaultBackgroundNoticeScheduler) markReadyLocked(notice *queuedBackgroundNotice) bool {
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

func (b *defaultBackgroundNoticeScheduler) markReady(notice *queuedBackgroundNotice) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.markReadyLocked(notice)
}

func (b *defaultBackgroundNoticeScheduler) commitDeferredDeveloperNotices(out *outputReducer) error {
	var postCommitErr error
	for {
		var deferred *queuedBackgroundNotice
		removed := b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
			if deferred != nil || !pending.deferredUntilCompactionEnds() {
				return false
			}
			deferred = pending
			return true
		})
		if len(removed) == 0 {
			if postCommitErr != nil {
				return &resultGroupFatal{Committed: true, Cause: postCommitErr}
			}
			return nil
		}

		sessionOut := outputReducer{
			Engine:             out.Engine,
			steeringProvenance: sessionSteeringProvenance(),
			writer:             out.writer,
		}
		err := sessionOut.BackgroundNotice(deferred.event)
		out.receipt = sessionOut.receipt
		if err := backgroundNoticeCommitError(sessionOut.receipt.Committed, err); err != nil {
			fatal, ok := resultGroupFatalFromError(err)
			if !ok {
				return err
			}
			if !fatal.Committed {
				return &resultGroupFatal{
					Committed: false,
					Cause:     errors.Join(postCommitErr, fatal.Cause),
				}
			}
			postCommitErr = errors.Join(postCommitErr, fatal.Cause)
		}
	}
}

func (b *defaultBackgroundNoticeScheduler) removePendingNotices(
	matches func(*queuedBackgroundNotice) bool,
) []*queuedBackgroundNotice {
	b.mu.Lock()
	defer b.mu.Unlock()

	var removed []*queuedBackgroundNotice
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
	b.appendDeveloperNotice(evt, true, backgroundNoticePolicyScheduleTurn)
	if !schedule || b.engine.stepLifecycle.IsBusy() {
		return
	}
	b.scheduleReadyNotice()
}

func (b *defaultBackgroundNoticeScheduler) appendDeveloperNotice(
	evt BackgroundShellEvent,
	ready bool,
	policy backgroundNoticePolicy,
) *queuedBackgroundNotice {
	evt.ExitCode = textutil.Pointer(evt.ExitCode)
	notice := &queuedBackgroundNotice{
		event:  evt,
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

func (b *defaultBackgroundNoticeScheduler) activateDeveloperNotice(notice *queuedBackgroundNotice) {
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

func (b *defaultBackgroundNoticeScheduler) flushPendingNotices(stepID string) (int, error) {
	pending := b.pendingSnapshot()
	flushed := 0
	var postCommitErr error
	for _, notice := range pending {
		if len(b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
			return pending == notice
		})) == 0 {
			continue
		}
		receipt, err := b.engine.steerWithCommitReceipt(
			stepID,
			steering.BackgroundNotice[*outputReducer](notice.event),
		)
		if receipt.Committed {
			flushed++
		}
		if err := backgroundNoticeCommitError(receipt.Committed, err); err != nil {
			fatal, ok := resultGroupFatalFromError(err)
			if !ok {
				return flushed, err
			}
			if !fatal.Committed {
				return flushed, &resultGroupFatal{
					Committed: false,
					Cause:     errors.Join(postCommitErr, fatal.Cause),
				}
			}
			postCommitErr = errors.Join(postCommitErr, fatal.Cause)
		}
	}
	if postCommitErr != nil {
		return flushed, &resultGroupFatal{Committed: true, Cause: postCommitErr}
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
	return len(b.removePendingNotices(func(notice *queuedBackgroundNotice) bool {
		return strings.TrimSpace(notice.event.ID) == sessionID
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
			fatal, isFatal := resultGroupFatalFromError(flushErr)
			if !isFatal || !fatal.Committed {
				return flushErr
			}
			b.reportCommittedNoticeFailure(fatal)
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

func (b *defaultBackgroundNoticeScheduler) pendingSnapshot() []*queuedBackgroundNotice {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := make([]*queuedBackgroundNotice, 0, len(b.pending))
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

func hasReadyBackgroundNotice(notices []*queuedBackgroundNotice) bool {
	for _, notice := range notices {
		if notice.runnable() {
			return true
		}
	}
	return false
}
