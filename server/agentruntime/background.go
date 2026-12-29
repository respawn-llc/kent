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
	event  BackgroundShellEvent
	ready  bool
	policy sessionNoticePolicy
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
	return e.backgroundFlow.handleBackgroundShellUpdate(evt, queueNotice, sessionNoticePolicyScheduleTurn)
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
	if !accepted {
		if notice != nil {
			b.takeNotice(notice)
		}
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
	if err := e.steerOrdered(sessionSteeringProvenance(), backgroundShellUpdateIntents(evt)...); err != nil {
		if notice != nil {
			b.takeNotice(notice)
		}
		b.engine.surfaceRunErrorRaw(err)
		return struct{}{}, nil
	}
	if notice != nil {
		switch notice.policy {
		case sessionNoticePolicyCommitOnly:
			if err := b.commitStagedDeveloperNotice(notice); err != nil {
				return struct{}{}, err
			}
		case sessionNoticePolicyScheduleTurn:
			b.activateDeveloperNotice(notice)
		default:
			b.takeNotice(notice)
			b.engine.surfaceRunErrorRaw(fmt.Errorf("background notice policy %d is invalid", notice.policy))
		}
	}
	return struct{}{}, nil
}

func (b *defaultBackgroundNoticeScheduler) commitStagedDeveloperNotice(notice *queuedSessionNotice) error {
	b.engine.outputMutationMu.Lock()
	// The write_stdin result may already have claimed this completion.
	if !b.takeNotice(notice) {
		b.engine.outputMutationMu.Unlock()
		return nil
	}
	receipt, err := b.engine.applySteeringWithAdmissionCheck(
		sessionSteeringProvenance(),
		steering.BackgroundNotice[*outputReducer](notice.event),
	)
	if err = backgroundNoticeWriteError(receipt.Committed, err); err != nil {
		fatal := &resultGroupFatal{Committed: receipt.Committed, Cause: err}
		var afterUnlock func()
		if !receipt.Committed {
			afterUnlock = b.engine.stepLifecycle.requestRuntimeAbortUnderOutputMutationLock(fatal)
		}
		b.engine.outputMutationMu.Unlock()
		if afterUnlock != nil {
			afterUnlock()
		}
		if receipt.Committed {
			b.engine.handleRuntimeAbort(fatal)
		}
		return fatal
	}
	b.engine.outputMutationMu.Unlock()
	return nil
}

func backgroundNoticeWriteError(committed bool, err error) error {
	if err == nil && !committed {
		return errors.New("background notice persistence did not commit")
	}
	return err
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

func (b *defaultBackgroundNoticeScheduler) takeNotice(notice *queuedSessionNotice) bool {
	return len(b.removePendingNotices(func(pending *queuedSessionNotice) bool {
		return pending == notice
	})) != 0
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

func (b *defaultBackgroundNoticeScheduler) activateDeveloperNotice(notice *queuedSessionNotice) {
	if notice == nil {
		return
	}
	shouldSchedule := false
	b.mu.Lock()
	if b.markReadyLocked(notice) && !b.scheduled && !b.engine.stepLifecycle.IsBusy() {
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
		return notice.ready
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
			steering.BackgroundNotice[*outputReducer](notice.event),
		)
		if receipt.Committed {
			flushed++
		}
		if err = backgroundNoticeWriteError(receipt.Committed, err); err != nil {
			restore := pending[index:]
			if receipt.Committed {
				restore = pending[index+1:]
			}
			b.restorePendingNotices(restore)
			return flushed, err
		}
	}
	return flushed, nil
}

func (b *defaultBackgroundNoticeScheduler) HasPendingNotices() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return hasReadyBackgroundNotice(b.pending)
}

func (b *defaultBackgroundNoticeScheduler) ConsumePendingBackgroundNotice(sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	return len(b.removePendingNotices(func(notice *queuedSessionNotice) bool {
		return strings.TrimSpace(notice.event.ID) == sessionID
	})) > 0
}

func (b *defaultBackgroundNoticeScheduler) ScheduleIfIdle() {
	if !b.engine.stepLifecycle.IsBusy() {
		b.scheduleReadyNotice()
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
		if notice.ready {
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
		if notice.ready {
			return true
		}
	}
	return false
}
