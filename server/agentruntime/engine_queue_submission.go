package runtime

import (
	"context"
	"errors"
	"time"

	"core/server/agentruntime/internal/eiq"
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
	return e.stepLifecycle.RunNext(ctx, exclusiveStepOptions{ActiveKind: activeKind}, func(context.Context, string) error {
		return fn()
	})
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
		run: func(pendingCtx context.Context, reservation *exclusiveStepWaiter) error {
			e.pauseQueuedUserAutoDrain()
			defer e.resumeQueuedUserAutoDrain()
			runErr := e.stepLifecycle.RunNext(
				pendingCtx,
				exclusiveStepOptions{ActiveKind: ActiveKindRuntimeMaintenance, Reservation: reservation},
				func(stepCtx context.Context, _ string) error {
					runErr := fn(stepCtx)
					failure := classifyWorktreeSchedulingError(runErr)
					if failure.indeterminate != nil {
						e.FailQueuedUserMessages(QueuedUserMessageFailureRuntimeUnavailable)
					}
					if failure.technical {
						runErr = errors.Join(runErr, e.publishPendingWorkTechnicalRestoration(item))
					}
					return runErr
				},
			)
			if classifyWorktreeSchedulingError(runErr).applied {
				e.surfaceRunError(runErr)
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
	reservation, err := e.stepLifecycle.reserve(nil)
	if err != nil {
		return err
	}
	defer e.stepLifecycle.release(reservation)
	if onScheduled != nil {
		onScheduled()
	}
	e.pauseQueuedUserAutoDrain()
	defer e.resumeQueuedUserAutoDrain()
	return e.stepLifecycle.RunNext(
		ctx,
		exclusiveStepOptions{ActiveKind: ActiveKindRuntimeMaintenance, Reservation: reservation},
		func(context.Context, string) error {
			return fn()
		},
	)
}

type worktreeTerminalStart struct {
	ctx      context.Context
	previous *session.WorktreeReminderState
}

type worktreeTerminalRequest struct {
	started chan worktreeTerminalStart
	outcome chan error
}

// ApplyWorktreeTransitionTerminal keeps the filesystem commit on the worktree
// owner's goroutine. The queue orders the reminder snapshot and terminal result.
func (e *Engine) ApplyWorktreeTransitionTerminal(ctx context.Context, apply func(context.Context, *session.WorktreeReminderState) error) (err error) {
	if apply == nil {
		return errors.New("worktree transition terminal mutation is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	req := worktreeTerminalRequest{make(chan worktreeTerminalStart), make(chan error)}
	deferred, _ := sendIntent(e, eiq.WorktreeTerminal[runtimeReducer](req))
	select {
	case start := <-req.started:
		defer func() {
			req.outcome <- err
			_, err = deferred.Await(context.Background())
		}()
		return apply(start.ctx, start.previous)
	case <-deferred.Done():
		_, err := deferred.Await(context.Background())
		return err
	}
}

func (r runtimeReducer) WorktreeTerminal(ctx context.Context, req worktreeTerminalRequest) (struct{}, error) {
	e := r.engine
	previous := e.WorktreeReminderState()
	req.started <- worktreeTerminalStart{ctx, previous}
	err := <-req.outcome
	if classifyWorktreeSchedulingError(err).indeterminate != nil {
		// Close the FIFO before its worker can pick up another mutation.
		e.closeAdmissionAfterRuntimeAbort()
		return struct{}{}, err
	}
	if _, fresh := e.generationContextSnapshot().(freshGenerationContext); fresh {
		return struct{}{}, err
	}
	return struct{}{}, errors.Join(err, e.steerWorktreeTransitionRaw(previous))
}

type worktreeSchedulingError struct {
	technical, applied bool
	indeterminate      error
}

func classifyWorktreeSchedulingError(err error) worktreeSchedulingError {
	var indeterminate interface {
		error
		WorktreeTransitionIndeterminate()
	}
	if errors.As(err, &indeterminate) {
		return worktreeSchedulingError{indeterminate: indeterminate}
	}
	var applied interface{ WorktreeTransitionApplied() }
	if errors.As(err, &applied) {
		return worktreeSchedulingError{applied: true}
	}
	var technical interface{ WorktreeTechnicalFailure() }
	return worktreeSchedulingError{technical: errors.As(err, &technical)}
}

func (e *Engine) launchIndeterminateWorktreeLifecycleTask(task func(context.Context) error) bool {
	if task == nil {
		return false
	}
	var indeterminate error
	return e.launchLifecycleTaskWithCompletion(func(ctx context.Context) *resultGroupFatal {
		// Step cleanup can join ErrEngineClosed after rollback closes admission.
		// Report the original target failure through the retirement callback.
		indeterminate = classifyWorktreeSchedulingError(task(ctx)).indeterminate
		return nil
	}, func() {
		if indeterminate == nil {
			return
		}
		if e.cfg.LifecycleRuntimeAbort != nil {
			e.surfaceRunErrorRaw(e.cfg.LifecycleRuntimeAbort(nil))
		}
		e.surfaceRunErrorRaw(indeterminate)
	})
}

func (e *Engine) submitQueuedUserMessages(ctx context.Context) (attempted *queuedUserMessageAssociation, receipt session.CommitReceipt, err error) {
	for {
		if err := e.waitQueuedUserAutoDrainAllowed(ctx); err != nil {
			return nil, receipt, err
		}
		if e.failQueuedUserWorkIfTerminal() {
			return nil, receipt, nil
		}
		next := e.messageFlow.queue.nextRunnable()
		if next == nil {
			return nil, receipt, nil
		}
		activeKind := ActiveKindUserTurn
		if next.message.Shell != nil {
			activeKind = ActiveKindUserShell
		}
		err = e.stepLifecycle.Run(ctx, exclusiveStepOptions{EmitRunState: true, ActiveKind: activeKind, QueuedTurn: &receipt}, func(stepCtx context.Context, stepID string) error {
			if e.failQueuedUserWorkIfTerminal() {
				return nil
			}
			if err := e.ensureMetaContextForRequest(stepCtx, stepID); err != nil {
				return err
			}
			if activeKind == ActiveKindUserShell {
				return e.messageFlow.ConsumeShellPrefix(stepCtx, stepID, next)
			}
			_, runErr := e.runAgentTurn(stepCtx, stepID, func(result userInjectionCommitResult) {
				receipt = result.receipt
			}, next)
			return runErr
		})
		if receipt.Committed || !errors.Is(err, ErrAgentBusy) {
			return next.queuedUserMessageAssociation, receipt, err
		}

		select {
		case <-ctx.Done():
			return nil, receipt, ctx.Err()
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
	return e.AdmitUserInput(ctx, runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput(text), accept)
}

func (e *Engine) HasQueuedUserWork() bool {
	return e.messageFlow.HasPendingUserInjections() || e.backgroundFlow.HasPendingNotices()
}

type queuedUserWorker struct {
	completion *eiq.Promise[struct{}]
	cancel     context.CancelFunc
}

func (e *Engine) scheduleQueuedUserInjections() bool {
	if e == nil {
		return false
	}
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
	if e.messageFlow.queue.nextRunnable() == nil {
		e.queuedUserWorkMu.Unlock()
		return false
	}
	if e.queuedUserWorker != nil {
		e.queuedUserWorkMu.Unlock()
		return true
	}
	workerCtx, cancel := context.WithCancel(e.lifecycleCtx)
	worker := &queuedUserWorker{completion: eiq.NewPromise[struct{}](), cancel: cancel}
	e.queuedUserWorker = worker
	e.queuedUserWorkMu.Unlock()
	if !e.launchLifecycleTask(func(context.Context) *resultGroupFatal {
		defer cancel()
		return e.processQueuedUserWork(workerCtx, worker)
	}) {
		cancel()
		e.finishQueuedUserWork(worker, nil, ErrEngineClosed)
		return false
	}
	return true
}

// CancelScheduledModelWork prevents continuation beyond the canceled execution,
// including when its current Step has already entered terminal publication.
func (e *Engine) CancelScheduledModelWork() {
	e.goalLoopState().Stop()
	e.queuedUserWorkMu.Lock()
	defer e.queuedUserWorkMu.Unlock()
	if e.queuedUserWorker != nil {
		e.queuedUserWorker.cancel()
	}
}

func (e *Engine) processQueuedUserWork(ctx context.Context, worker *queuedUserWorker) *resultGroupFatal {
	for {
		attempted, receipt, err := e.submitQueuedUserMessages(ctx)
		if err != nil {
			if fatal, abort := resultGroupFatalFromError(err); abort {
				e.finishQueuedUserWork(worker, nil, err)
				return fatal
			}
			e.surfaceRunError(err)
			if receipt.Committed {
				err = nil
			} else if ctx.Err() != nil || e.closed.Load() {
				attempted = nil
			}
		}
		if e.finishQueuedUserWork(worker, attempted, err) {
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
	return e.queuedUserWorker != nil
}

func (e *Engine) WaitForScheduledQueuedUserWork(ctx context.Context) error {
	if e == nil {
		return ErrEngineClosed
	}
	e.queuedUserWorkMu.Lock()
	worker := e.queuedUserWorker
	e.queuedUserWorkMu.Unlock()
	if worker == nil {
		return nil
	}
	_, err := worker.completion.Deferred().Await(ctx)
	return err
}

func (e *Engine) finishQueuedUserWork(worker *queuedUserWorker, attempted *queuedUserMessageAssociation, err error) bool {
	e.queuedUserWorkMu.Lock()
	// Admissions rely on this worker through terminal publication. Continue
	// with a successor if the failed input has already left the queue.
	next := e.messageFlow.queue.nextRunnable()
	if next != nil && (err == nil || attempted != nil && next.queuedUserMessageAssociation != attempted) {
		e.queuedUserWorkMu.Unlock()
		return false
	}
	e.queuedUserWorker = nil
	e.queuedUserWorkMu.Unlock()
	worker.completion.Complete(struct{}{}, err)
	return true
}
