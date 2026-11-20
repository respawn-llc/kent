package runtime

import (
	"context"
	"errors"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/clientui"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeinput"
)

var ErrWorktreeDeleteBlockedByQueuedWork = errors.New("worktree deletion is blocked by accepted Session work")

const queuedUserSubmissionBusyRetryDelay = 25 * time.Millisecond

var ErrReviewerActive = errors.New("Reviewer is active")

// CommandAcceptance serializes caller cancellation with a candidate mutation that reports whether it committed.
type CommandAcceptance func(commit func() (bool, error)) (bool, error)

func runCommandAcceptance(accept CommandAcceptance, commit func() (bool, error)) (bool, error) {
	if accept == nil {
		return commit()
	}
	return accept(commit)
}

func commandAcceptanceResult(committed bool, err error) error {
	if committed || err != nil {
		return err
	}
	return context.Canceled
}

func (e *Engine) RunWhenIdle(ctx context.Context, activeKind ActiveKind, fn func() error) error {
	if fn == nil {
		return nil
	}
	e.ensureOrchestrationCollaborators()
	return runExclusiveStepWhenIdle(ctx, e.stepLifecycle, activeKind, nil, func(context.Context, string) error {
		return fn()
	})
}

func runExclusiveStepWhenIdle(ctx context.Context, steps *defaultExclusiveStepLifecycle, activeKind ActiveKind, reservation *exclusiveStepReservation, fn func(context.Context, string) error) error {
	if steps == nil {
		return errors.New("exclusive step lifecycle is required")
	}
	if fn == nil {
		return nil
	}
	return steps.RunNext(ctx, exclusiveStepOptions{ActiveKind: activeKind, Reservation: reservation}, fn)
}

func (e *Engine) RunWhenIdleBeforeQueuedUserWork(ctx context.Context, activeKind ActiveKind, fn func() error) error {
	if fn == nil {
		return nil
	}
	e.pauseQueuedUserAutoDrain()
	defer e.resumeQueuedUserAutoDrain()
	return e.RunWhenIdle(ctx, activeKind, fn)
}

func (e *Engine) ScheduleWorktreeTransition(
	ctx context.Context,
	operationID clientui.WorktreeTransitionID,
	transition runtimeinput.PendingWorkWorktreeTransition,
	fn func(context.Context) error,
) (*worktreepb.ScheduledAcknowledgement, error) {
	return e.ScheduleWorktreeTransitionWithAcceptance(ctx, operationID, transition, nil, fn)
}

func (e *Engine) ScheduleWorktreeTransitionWithAcceptance(
	ctx context.Context,
	operationID clientui.WorktreeTransitionID,
	transition runtimeinput.PendingWorkWorktreeTransition,
	accept CommandAcceptance,
	fn func(context.Context) error,
) (*worktreepb.ScheduledAcknowledgement, error) {
	if fn == nil {
		return nil, errors.New("worktree transition executor is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	item, err := worktreePendingWorkItem(operationID, transition)
	if err != nil {
		return nil, err
	}
	err = e.scheduleOperationalPendingWork(ctx, operationalPendingWorkRequest{
		item:   item,
		accept: accept,
		run: func(pendingCtx context.Context, reservation *exclusiveStepReservation, pendingItem runtimeinput.PendingWorkItem) error {
			e.pauseQueuedUserAutoDrain()
			defer e.resumeQueuedUserAutoDrain()
			runErr := runExclusiveStepWhenIdle(
				pendingCtx,
				e.stepLifecycle,
				ActiveKindRuntimeMaintenance,
				reservation,
				func(stepCtx context.Context, _ string) error {
					runErr := fn(stepCtx)
					if worktreeFailureRequiresTechnicalRestoration(runErr) {
						runErr = errors.Join(runErr, e.publishPendingWorkTechnicalRestoration(pendingItem))
					}
					return runErr
				},
			)
			if worktreeFailureIsApplied(runErr) {
				e.surfaceRunError(runErr)
			}
			if worktreeFailureIsIndeterminate(runErr) {
				e.closeAdmissionAfterRuntimeAbort()
				e.FailQueuedUserMessages(QueuedUserMessageFailureRuntimeUnavailable)
			}
			return runErr
		},
	})
	if err != nil {
		return nil, err
	}
	return &worktreepb.ScheduledAcknowledgement{OperationId: operationID.String()}, nil
}

func (e *Engine) RunExecutionTargetTransition(ctx context.Context, onScheduled func(), fn func() error) error {
	if fn == nil {
		return nil
	}
	e.ensureOrchestrationCollaborators()
	reservation := &exclusiveStepReservation{
		Kind:      exclusiveStepReservationWorktreeTransition,
		queueable: true,
	}
	if err := e.stepLifecycle.AcquireReservation(reservation); err != nil {
		return err
	}
	defer e.stepLifecycle.ReleaseReservation(reservation)
	if onScheduled != nil {
		onScheduled()
	}
	e.pauseQueuedUserAutoDrain()
	defer e.resumeQueuedUserAutoDrain()
	return runExclusiveStepWhenIdle(
		ctx,
		e.stepLifecycle,
		ActiveKindRuntimeMaintenance,
		reservation,
		func(context.Context, string) error {
			return fn()
		},
	)
}

func (e *Engine) ApplyWorktreeTransitionTerminal(
	ctx context.Context,
	apply func(context.Context) error,
) error {
	if apply == nil {
		return errors.New("worktree transition terminal mutation is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	deferred := submitEngineRuntimeOperation(e, func(operationCtx context.Context) (struct{}, error) {
		previous := e.WorktreeReminderState()
		err := apply(operationCtx)
		if worktreeFailureIsIndeterminate(err) {
			return struct{}{}, err
		}
		if _, fresh := e.generationContextSnapshot().(freshGenerationContext); fresh {
			return struct{}{}, err
		}
		return struct{}{}, errors.Join(err, e.steerWorktreeTransitionRaw(previous))
	})
	_, err := deferred.Await(context.WithoutCancel(ctx))
	return err
}

type worktreeSchedulingError struct{ technical, applied, indeterminate bool }

func classifyWorktreeSchedulingError(err error) worktreeSchedulingError {
	var indeterminate interface{ WorktreeTransitionIndeterminate() }
	if errors.As(err, &indeterminate) {
		return worktreeSchedulingError{indeterminate: true}
	}
	var applied interface{ WorktreeTransitionApplied() }
	if errors.As(err, &applied) {
		return worktreeSchedulingError{applied: true}
	}
	var technical interface{ WorktreeTechnicalFailure() }
	return worktreeSchedulingError{technical: errors.As(err, &technical)}
}

func worktreeFailureIsApplied(err error) bool {
	return classifyWorktreeSchedulingError(err).applied
}

func worktreeFailureIsIndeterminate(err error) bool {
	return classifyWorktreeSchedulingError(err).indeterminate
}

func worktreeFailureRequiresTechnicalRestoration(err error) bool {
	return classifyWorktreeSchedulingError(err).technical
}

func (e *Engine) launchIndeterminateWorktreeLifecycleTask(task func(context.Context) error) bool {
	if task == nil {
		return false
	}
	var indeterminate error
	return e.launchLifecycleTaskWithCompletion(func(ctx context.Context) *resultGroupFatal {
		taskErr := task(ctx)
		if worktreeFailureIsIndeterminate(taskErr) {
			indeterminate = taskErr
		}
		return nil
	}, func() {
		if indeterminate == nil {
			return
		}
		var retirementErr error
		if e.cfg.LifecycleRuntimeAbort != nil {
			retirementErr = e.cfg.LifecycleRuntimeAbort()
		}
		e.surfaceRunErrorRaw(errors.Join(indeterminate, retirementErr))
	})
}

func (e *Engine) submitQueuedUserMessages(ctx context.Context, selection userInjectionSelection, onActive func()) (assistant llm.Message, receipt session.CommitReceipt, consumedQueueItemIDs map[string]struct{}, err error) {
	e.ensureOrchestrationCollaborators()
	for {
		if e.failQueuedUserWorkIfTerminal() {
			return llm.Message{}, receipt, consumedQueueItemIDs, nil
		}
		if err := e.waitQueuedUserAutoDrainAllowed(ctx); err != nil {
			return llm.Message{}, receipt, consumedQueueItemIDs, err
		}
		activeKind := ActiveKindUserTurn
		for _, pending := range e.messageFlow.PendingUserMessageEntries() {
			if pending.steerAdmission == nil && !pending.autoStart {
				continue
			}
			if pending.message.Shell != nil {
				activeKind = ActiveKindUserShell
			}
			break
		}
		err = e.stepLifecycle.Run(ctx, exclusiveStepOptions{EmitRunState: true, ActiveKind: activeKind}, func(stepCtx context.Context, stepID string) error {
			if onActive != nil {
				onActive()
			}
			if e.failQueuedUserWorkIfTerminal() {
				return nil
			}
			if err := e.ensureMetaContextForRequest(stepCtx, stepID); err != nil {
				return err
			}
			if consumed, shellErr := e.messageFlow.ConsumeShellPrefix(stepCtx, stepID); consumed || shellErr != nil {
				return shellErr
			}
			if !e.messageFlow.HasPendingUserInjections() {
				return nil
			}
			msg, runErr := e.runStepLoopWithPendingUserInjectionObserver(stepCtx, stepID, func(result userInjectionCommitResult) {
				receipt = result.receipt
				if consumedQueueItemIDs == nil {
					consumedQueueItemIDs = make(map[string]struct{})
				}
				for id := range result.queueItemIDs {
					consumedQueueItemIDs[id] = struct{}{}
				}
			}, selection)
			assistant = msg
			return runErr
		})
		if receipt.Committed || !errors.Is(err, ErrAgentBusy) {
			return assistant, receipt, consumedQueueItemIDs, err
		}

		select {
		case <-ctx.Done():
			return llm.Message{}, receipt, consumedQueueItemIDs, ctx.Err()
		case <-time.After(queuedUserSubmissionBusyRetryDelay):
		}
	}
}

func (e *Engine) pauseQueuedUserAutoDrain() {
	e.queuedUserWorkMu.Lock()
	e.queuedUserWorkPauseCount++
	e.queuedUserWorkMu.Unlock()
}

func (e *Engine) resumeQueuedUserAutoDrain() {
	e.queuedUserWorkMu.Lock()
	if e.queuedUserWorkPauseCount > 0 {
		e.queuedUserWorkPauseCount--
	}
	e.queuedUserWorkMu.Unlock()
	e.scheduleQueuedUserInjections()
}

func (e *Engine) waitQueuedUserAutoDrainAllowed(ctx context.Context) error {
	for {
		e.queuedUserWorkMu.Lock()
		paused := e.queuedUserWorkPauseCount > 0
		e.queuedUserWorkMu.Unlock()
		if !paused {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(queuedUserSubmissionBusyRetryDelay):
		}
	}
}

func (e *Engine) Steer(ctx context.Context, text string, accept CommandAcceptance) (QueuedUserMessage, error) {
	return e.SteerInput(ctx, plainQueuedUserInput(text), accept)
}

func (e *Engine) SteerInput(ctx context.Context, input QueuedUserInput, accept CommandAcceptance) (QueuedUserMessage, error) {
	return e.queueUserInput(ctx, input, true, true, accept)
}

func (e *Engine) HasQueuedUserWork() bool {
	e.ensureOrchestrationCollaborators()
	if e.messageFlow.HasPendingUserInjections() {
		return true
	}
	if e.backgroundFlow != nil && e.backgroundFlow.HasPendingNotices() {
		return true
	}
	return false
}

func (e *Engine) scheduleQueuedUserInjections() bool {
	if e == nil {
		return false
	}
	e.ensureOrchestrationCollaborators()
	e.ensureLifecycle()
	// Schedule at acceptance even while compaction or another step is busy.
	// The worker waits for that step; its completion keeps the execution owner
	// (including Questions and Approvals) attached until queued work finishes.
	if !e.messageFlow.HasPendingUserInjections() {
		return false
	}
	if e.failQueuedUserWorkIfTerminal() {
		return false
	}
	e.queuedUserWorkMu.Lock()
	if !e.messageFlow.HasPendingUserSteers() && !e.hasQueuedUserAutoStart() {
		e.queuedUserWorkMu.Unlock()
		return false
	}
	if e.queuedUserWorkScheduled {
		e.queuedUserWorkMu.Unlock()
		return true
	}
	completion := newRuntimeDeferred[struct{}]()
	workerCtx, cancel := context.WithCancel(e.lifecycleCtx)
	e.queuedUserWorkScheduled = true
	e.queuedUserWorkCompletion = completion
	e.queuedUserWorkCancel = cancel
	e.queuedUserWorkMu.Unlock()
	if !e.launchLifecycleTask(func(context.Context) *resultGroupFatal {
		defer cancel()
		return e.processQueuedUserWork(workerCtx, completion)
	}) {
		cancel()
		e.clearQueuedUserWorkScheduled(completion, ErrEngineClosed)
		return false
	}
	return true
}

// CancelScheduledModelWork prevents continuation beyond the canceled execution,
// including when its current Step has already entered terminal publication.
func (e *Engine) CancelScheduledModelWork() {
	e.goalLoopState().Suspend()
	e.queuedUserWorkMu.Lock()
	defer e.queuedUserWorkMu.Unlock()
	if e.queuedUserWorkCancel != nil {
		e.queuedUserWorkCancel()
	}
}

func (e *Engine) processQueuedUserWork(
	ctx context.Context,
	completion runtimeDeferred[struct{}],
) (runtimeAbort *resultGroupFatal) {
	for {
		if err := e.waitQueuedUserAutoDrainAllowed(ctx); err != nil {
			if fatal, abort := resultGroupFatalFromError(err); abort {
				e.clearQueuedUserWorkScheduled(completion, err)
				return fatal
			}
			e.surfaceRunError(err)
			e.clearQueuedUserWorkScheduled(completion, err)
			return nil
		}
		_, receipt, _, err := e.submitQueuedUserMessages(ctx, queuedTurnUserInjectionSelection{}, nil)
		if err != nil {
			if fatal, abort := resultGroupFatalFromError(err); abort {
				e.clearQueuedUserWorkScheduled(completion, err)
				return fatal
			}
			e.surfaceRunError(err)
			if !receipt.Committed {
				e.clearQueuedUserWorkScheduled(completion, err)
				return nil
			}
		}
		if e.clearQueuedUserWorkScheduled(completion, nil) {
			return nil
		}
	}
}

func (e *Engine) HasScheduledQueuedUserWork() bool {
	if e == nil {
		return false
	}
	e.queuedUserWorkMu.Lock()
	defer e.queuedUserWorkMu.Unlock()
	return e.queuedUserWorkScheduled
}

func (e *Engine) WaitForScheduledQueuedUserWork(ctx context.Context) error {
	if e == nil {
		return ErrEngineClosed
	}
	e.queuedUserWorkMu.Lock()
	if !e.queuedUserWorkScheduled {
		e.queuedUserWorkMu.Unlock()
		return nil
	}
	completion := e.queuedUserWorkCompletion
	e.queuedUserWorkMu.Unlock()
	_, err := completion.Await(ctx)
	return err
}

func (e *Engine) clearQueuedUserWorkScheduled(
	completion runtimeDeferred[struct{}],
	err error,
) bool {
	e.queuedUserWorkMu.Lock()
	if e.queuedUserWorkCompletion.state != completion.state {
		e.queuedUserWorkMu.Unlock()
		completion.complete(struct{}{}, err)
		return true
	}
	// Admission schedules under this same lock. Keep the current worker and
	// its execution owner until accepted steers have drained.
	if err == nil && (e.messageFlow.HasPendingUserSteers() || e.hasQueuedUserAutoStart()) {
		e.queuedUserWorkMu.Unlock()
		return false
	}
	e.queuedUserWorkScheduled = false
	e.queuedUserWorkCompletion = runtimeDeferred[struct{}]{}
	e.queuedUserWorkCancel = nil
	e.queuedUserWorkMu.Unlock()
	completion.complete(struct{}{}, err)
	return true
}

func (e *Engine) hasQueuedUserAutoStart() bool {
	for _, pending := range e.messageFlow.PendingUserMessageEntries() {
		if pending.autoStart && pending.steerAdmission == nil {
			return true
		}
	}
	return false
}
