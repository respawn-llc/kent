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
	sessionID string
	intent    steeringIntent
	ready     bool
	policy    backgroundNoticePolicy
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
		event:        evt,
		notice:       notice,
		noticePolicy: noticePolicy,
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
	event        BackgroundShellEvent
	notice       *queuedBackgroundNotice
	noticePolicy backgroundNoticePolicy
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
		switch u.noticePolicy {
		case backgroundNoticePolicyCommitOnly:
			b.commitStagedDeveloperNotice(notice)
		case backgroundNoticePolicyScheduleTurn:
			b.activateDeveloperNotice(notice)
		default:
			b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
				return pending == notice
			})
			b.engine.surfaceRunErrorRaw(fmt.Errorf("background notice policy %d is invalid", u.noticePolicy))
		}
	}
	return struct{}{}, nil
}

func (b *defaultBackgroundNoticeScheduler) commitStagedDeveloperNotice(notice *queuedBackgroundNotice) {
	b.engine.outputMutationMu.Lock()
	if b.engine.compaction.ActiveSnapshot() != nil {
		b.markReady(notice)
		b.engine.outputMutationMu.Unlock()
		return
	}
	if !b.removePendingNotices(func(pending *queuedBackgroundNotice) bool {
		return pending == notice
	}) {
		b.engine.outputMutationMu.Unlock()
		return
	}
	receipt, err := b.engine.applySteering(sessionSteeringProvenance(), notice.intent)
	b.engine.outputMutationMu.Unlock()
	if err == nil && receipt.Committed {
		return
	}
	if err == nil {
		err = errors.New("background notice persistence did not commit")
	}
	b.engine.surfaceRunErrorRaw(err)
}

func (b *defaultBackgroundNoticeScheduler) markReady(notice *queuedBackgroundNotice) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, pending := range b.pending {
		if pending == notice {
			pending.ready = true
			return
		}
	}
}

func (b *defaultBackgroundNoticeScheduler) commitDeferredDeveloperNotices() {
	b.mu.Lock()
	deferred := make([]*queuedBackgroundNotice, 0)
	for _, notice := range b.pending {
		if notice.ready && notice.policy == backgroundNoticePolicyCommitOnly {
			deferred = append(deferred, notice)
		}
	}
	b.mu.Unlock()
	for _, notice := range deferred {
		b.commitStagedDeveloperNotice(notice)
	}
}

func (b *defaultBackgroundNoticeScheduler) removePendingNotices(matches func(*queuedBackgroundNotice) bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	removed := false
	filtered := b.pending[:0]
	for _, pending := range b.pending {
		if matches(pending) {
			removed = true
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
		sessionID: strings.TrimSpace(evt.ID),
		intent:    steering.BackgroundNotice[*outputReducer](evt),
		ready:     ready,
		policy:    policy,
	}
	b.mu.Lock()
	b.pending = append(b.pending, notice)
	b.mu.Unlock()
	return notice
}

func (b *defaultBackgroundNoticeScheduler) activateDeveloperNotice(notice *queuedBackgroundNotice) {
	if notice == nil {
		return
	}
	shouldSchedule := false
	b.mu.Lock()
	for _, pending := range b.pending {
		if pending != notice {
			continue
		}
		pending.ready = true
		if !b.scheduled && !b.engine.stepLifecycle.IsBusy() {
			b.scheduled = true
			shouldSchedule = true
		}
		break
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

func (b *defaultBackgroundNoticeScheduler) drainPendingNotices() []*queuedBackgroundNotice {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := make([]*queuedBackgroundNotice, 0, len(b.pending))
	staged := b.pending[:0]
	for _, notice := range b.pending {
		if notice.ready && notice.policy == backgroundNoticePolicyScheduleTurn {
			pending = append(pending, notice)
		} else {
			staged = append(staged, notice)
		}
	}
	b.pending = staged
	b.scheduled = false
	return pending
}

func (b *defaultBackgroundNoticeScheduler) restorePendingNotices(notices []*queuedBackgroundNotice) {
	if len(notices) == 0 {
		return
	}
	b.mu.Lock()
	b.pending = append(append([]*queuedBackgroundNotice(nil), notices...), b.pending...)
	b.scheduled = false
	b.mu.Unlock()
}

func (b *defaultBackgroundNoticeScheduler) flushPendingNotices(stepID string) (int, error) {
	pending := b.drainPendingNotices()
	flushed := 0
	for index, notice := range pending {
		receipt, err := b.engine.steerWithCommitReceipt(stepID, notice.intent)
		if receipt.Committed {
			flushed++
		}
		if err != nil {
			restore := pending[index:]
			if receipt.Committed {
				restore = pending[index+1:]
			}
			b.restorePendingNotices(restore)
			return flushed, err
		}
		if !receipt.Committed {
			b.restorePendingNotices(pending[index:])
			return flushed, fmt.Errorf("background notice persistence did not commit")
		}
	}
	return flushed, nil
}

func (b *defaultBackgroundNoticeScheduler) HasPendingNotices() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, notice := range b.pending {
		if notice.ready && notice.policy == backgroundNoticePolicyScheduleTurn {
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
	return b.removePendingNotices(func(notice *queuedBackgroundNotice) bool {
		return strings.TrimSpace(notice.sessionID) == sessionID
	})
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

func (b *defaultBackgroundNoticeScheduler) pendingSnapshot() []*queuedBackgroundNotice {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := make([]*queuedBackgroundNotice, 0, len(b.pending))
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

func hasReadyBackgroundNotice(notices []*queuedBackgroundNotice) bool {
	for _, notice := range notices {
		if notice.ready && notice.policy == backgroundNoticePolicyScheduleTurn {
			return true
		}
	}
	return false
}
