package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"

	"github.com/google/uuid"
)

var ErrAgentBusy = errors.New("agent is busy")

type defaultExclusiveStepLifecycle struct {
	engine *Engine

	mu               sync.Mutex
	active           *exclusiveRunState
	nextWaiters      []*exclusiveStepWaiter
	heldReservation  *exclusiveStepWaiter
	suspended        *exclusiveRunState
	boundaryDone     chan struct{}
	publicationDepth uint8
	publicationDone  chan struct{}
}

type exclusiveStepWaiter struct {
	ready chan struct{}
	// Reserved operations enter the queue at acceptance and retain their
	// owner through release. Ordinary callers enqueue only when busy.
	owner       *defaultExclusiveStepLifecycle
	pendingWork *pendingOperationalWork
}

type exclusiveRunState struct {
	activeKind        ActiveKind
	cancel            context.CancelFunc
	stepID            string
	startedAt         time.Time
	closing           bool
	interrupted       bool
	runtimeAbort      *resultGroupFatal
	turnStateLifetime *llm.CodexTurnStateLifetime
}

func (s *defaultExclusiveStepLifecycle) Run(ctx context.Context, options exclusiveStepOptions, fn func(stepCtx context.Context, stepID string) error) (err error) {
	return s.run(ctx, options, false, fn)
}

func (s *defaultExclusiveStepLifecycle) RunNext(ctx context.Context, options exclusiveStepOptions, fn func(stepCtx context.Context, stepID string) error) error {
	return s.run(ctx, options, true, fn)
}

func (s *defaultExclusiveStepLifecycle) reserve(pending *pendingOperationalWork) (*exclusiveStepWaiter, error) {
	// BeginRetirement checks for queued work under this same admission lock.
	s.engine.lifecycleMu.Lock()
	defer s.engine.lifecycleMu.Unlock()
	if s.engine.closed.Load() {
		return nil, ErrEngineClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engine.closed.Load() {
		return nil, ErrEngineClosed
	}
	if pending != nil {
		pending.order = *s.engine.nextPendingWorkSteerAdmission()
	}
	waiter := &exclusiveStepWaiter{ready: make(chan struct{}), owner: s, pendingWork: pending}
	insertAt := len(s.nextWaiters)
	for index, queued := range s.nextWaiters {
		if queued.owner != nil {
			continue
		}
		select {
		case <-queued.ready:
			continue
		default:
		}
		insertAt = index
		break
	}
	s.nextWaiters = slices.Insert(s.nextWaiters, insertAt, waiter)
	s.notifyNextWaiterLocked()
	return waiter, nil
}

func (s *defaultExclusiveStepLifecycle) release(reservation *exclusiveStepWaiter) {
	s.mu.Lock()
	if reservation == nil || reservation.owner != s {
		panic("exclusive step reservation release does not match the held reservation")
	}
	reservation.owner = nil
	pending := reservation.pendingWork != nil
	if index := slices.Index(s.nextWaiters, reservation); index >= 0 {
		s.removeWaiterLocked(index)
	}
	if s.heldReservation == reservation {
		s.heldReservation = nil
	}
	s.notifyNextWaiterLocked()
	s.mu.Unlock()
	if pending {
		s.engine.publishPendingWorkChanged()
	}
	s.scheduleIdleWork(true)
}

func (s *defaultExclusiveStepLifecycle) run(ctx context.Context, options exclusiveStepOptions, waitForNext bool, fn func(stepCtx context.Context, stepID string) error) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	stepCtx, stepID, err := s.begin(ctx, options, waitForNext)
	if err != nil {
		return err
	}
	if isAgentStepKind(options.ActiveKind) {
		if pauseErr := s.engine.pauseRuntimeOperations(ctx); pauseErr != nil {
			return s.finishStep(stepID, options, pauseErr)
		}
	}
	if options.EmitRunState {
		if snapshot := s.Snapshot(); snapshot != nil {
			refusal := s.engine.liveRun.beginStep(snapshot, options)
			_ = s.engine.steer(stepID, steering.RunStateChanged[*outputReducer](RunState{
				ActiveKind: snapshot.ActiveKind,
				Status:     snapshot.Status,
				StartedAt:  snapshot.StartedAt,
			}))
			if refusal != nil {
				if err := s.engine.liveRun.warnHeadlessFinish(stepID, refusal); err != nil {
					return s.finishStep(stepID, options, err)
				}
			}
		}
	}
	err = fn(stepCtx, stepID)
	return s.finishStep(stepID, options, err)
}

func (s *defaultExclusiveStepLifecycle) finishStep(stepID string, options exclusiveStepOptions, err error) error {
	if fatal, ok := resultGroupFatalFromError(err); ok {
		s.requestRuntimeAbort(fatal)
		if requested, _ := s.closeActiveStepQueueAndTakeRuntimeAbort(stepID); requested != nil {
			fatal = requested
		}
		return s.finishRuntimeAbort(stepID, options, fatal)
	}
	if isAgentStepKind(options.ActiveKind) {
		if drainErr := s.engine.drainRuntimeOperations(context.Background()); drainErr != nil &&
			!errors.Is(drainErr, ErrEngineClosed) {
			err = errors.Join(err, fmt.Errorf("drain Runtime operations at agent Step Boundary: %w", drainErr))
		}
		err = errors.Join(err, s.engine.takeApprovalCommentaryError(stepID))
	}
	if fatal, interrupted := s.closeActiveStepQueueAndTakeRuntimeAbort(stepID); fatal != nil {
		err = errors.Join(err, fatal)
	} else if options.EmitRunState && interrupted && err == nil {
		err = context.Canceled
	}
	if fatal, ok := resultGroupFatalFromError(err); ok {
		return s.finishRuntimeAbort(stepID, options, fatal)
	}
	if clearReasoningErr := s.engine.steerRuntimeClose(stepID, steering.ClearReasoningState[*outputReducer]()); clearReasoningErr != nil {
		err = errors.Join(err, fmt.Errorf("clear reasoning state at agent step termination: %w", clearReasoningErr))
	}
	finishedAt := time.Now().UTC()
	status := statusFromRunError(err)
	snapshot := s.snapshotWithFinishedAt(finishedAt, status)
	if status != RunStatusCompleted {
		if cleanupErr := s.engine.resetReasoningAndClearStreamingState(stepID); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("reset failed-step streaming state: %w", cleanupErr))
		}
	}
	err, _, publishLiveRunFinished := s.publishTerminalStep(
		stepID,
		options,
		snapshot,
		status,
		err,
		nil,
	)
	s.scheduleIdleWork(status != RunStatusFailed)
	if publishLiveRunFinished != nil {
		publishLiveRunFinished()
	}
	return err
}

func (s *defaultExclusiveStepLifecycle) requestRuntimeAbort(fatal *resultGroupFatal) {
	if fatal == nil {
		return
	}
	s.engine.outputMutationMu.Lock()
	afterUnlock := s.requestRuntimeAbortUnderOutputMutationLock(fatal)
	s.engine.outputMutationMu.Unlock()
	if afterUnlock != nil {
		afterUnlock()
	}
}

// The caller holds outputMutationMu so Step failure and admission closure become visible together.
func (s *defaultExclusiveStepLifecycle) requestRuntimeAbortUnderOutputMutationLock(fatal *resultGroupFatal) func() {
	s.mu.Lock()
	run := s.active
	if run == nil {
		run = s.suspended
	}
	if run == nil || run.closing {
		s.closeAdmissionAfterRuntimeAbortLocked()
		s.mu.Unlock()
		return func() {
			s.engine.finishRuntimeAbortWithoutStep(fatal)
		}
	}
	if run.runtimeAbort == nil {
		run.runtimeAbort = fatal
	}
	s.closeAdmissionAfterRuntimeAbortLocked()
	cancel := run.cancel
	s.mu.Unlock()
	return cancel
}

func (s *defaultExclusiveStepLifecycle) closeAdmissionAfterRuntimeAbort() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeAdmissionAfterRuntimeAbortLocked()
}

func (s *defaultExclusiveStepLifecycle) closeAdmissionAfterRuntimeAbortLocked() {
	s.engine.closed.Store(true)
	s.engine.runtimeFIFO.BeginClose()
}

func (s *defaultExclusiveStepLifecycle) closeActiveStepQueueAndTakeRuntimeAbort(stepID string) (*resultGroupFatal, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range []*exclusiveRunState{s.active, s.suspended} {
		if run == nil || run.stepID != stepID {
			continue
		}
		run.closing = true
		fatal := run.runtimeAbort
		run.runtimeAbort = nil
		return fatal, run.interrupted
	}
	return nil, false
}

func (s *defaultExclusiveStepLifecycle) finishRuntimeAbort(
	stepID string,
	options exclusiveStepOptions,
	fatal *resultGroupFatal,
) error {
	liveErr := error(fatal)
	var ancillaryErr error
	if resetErr := s.engine.resetReasoningAndClearStreamingState(stepID); resetErr != nil {
		ancillaryErr = fmt.Errorf("reset failed-step streaming state: %w", resetErr)
		liveErr = errors.Join(liveErr, ancillaryErr)
	}
	finishedAt := time.Now().UTC()
	status := RunStatusFailed
	snapshot := s.snapshotWithFinishedAt(finishedAt, status)
	_, publicationErr, publishLiveRunFinished := s.publishTerminalStep(
		stepID,
		options,
		snapshot,
		status,
		liveErr,
		fatal,
	)
	if publishLiveRunFinished != nil {
		publishLiveRunFinished()
	}
	s.engine.surfaceRunErrorRaw(errors.Join(ancillaryErr, publicationErr))
	ancillaryErr = errors.Join(ancillaryErr, s.engine.reportRuntimeAbortDiagnostic(fatal))
	return &resultGroupRuntimeAbort{
		fatal:     fatal,
		ancillary: errors.Join(ancillaryErr, publicationErr),
	}
}

func (s *defaultExclusiveStepLifecycle) publishTerminalStep(
	stepID string,
	options exclusiveStepOptions,
	snapshot *RunSnapshot,
	status RunStatus,
	err error,
	runtimeAbort *resultGroupFatal,
) (error, error, func()) {
	publishExternalLifecycle := s.activeOwnsExternalLifecycle()
	stoppedStandaloneCompaction := s.beginTerminalPublication(stepID, status)
	var publicationErr error
	var assistant *llm.Message
	var content *string
	if status == RunStatusCompleted && err == nil && snapshot != nil {
		assistant = s.engine.liveRun.stepAnswer(stepID)
		if assistant != nil {
			content = assistant.Content
		}
	}
	if options.EmitRunState || runtimeAbort != nil || (status == RunStatusInterrupted && stoppedStandaloneCompaction) {
		s.publishStepFinished(stepID, snapshot, err, content, runtimeAbort)
	}
	if publishExternalLifecycle && snapshot != nil && s.engine.cfg.StepLifecycle != nil {
		if publishErr := s.engine.cfg.StepLifecycle(s.engine.SessionID(), *snapshot); publishErr != nil {
			publishErr = fmt.Errorf("publish step ended: %w", publishErr)
			publicationErr = publishErr
			err = errors.Join(err, publishErr)
		}
	}
	success := status == RunStatusCompleted && err == nil && snapshot != nil
	if success && assistant != nil {
		s.engine.maybeReserveEagerCompaction(snapshot.ActiveKind, *assistant)
	}
	if options.ActiveKind == ActiveKindUserTurn {
		s.engine.publishGoalAdmission(success)
	}
	var publishLiveRunFinished func()
	if options.EmitRunState {
		publishLiveRunFinished = s.engine.finishLiveRunStep(snapshot, err)
	}
	s.finishTerminalPublication()
	if options.EmitRunState {
		// StepEnded precedes live-turn finalization. Publish its completed state
		// after finalization has cleared turn-owned activity such as Supervisor.
		if activityErr := s.engine.steerRuntimeClose(stepID, steering.RuntimeActivityChanged[*outputReducer]()); activityErr != nil {
			activityErr = fmt.Errorf("publish finalized Runtime activity: %w", activityErr)
			err = errors.Join(err, activityErr)
			publicationErr = errors.Join(publicationErr, activityErr)
		}
	}
	return err, publicationErr, publishLiveRunFinished
}

func (s *defaultExclusiveStepLifecycle) publishStepFinished(
	stepID string,
	snapshot *RunSnapshot,
	err error,
	assistantFinal *string,
	runtimeAbort *resultGroupFatal,
) {
	if snapshot == nil {
		return
	}
	state := RunState{
		ActiveKind: snapshot.ActiveKind,
		Status:     snapshot.Status,
		StartedAt:  snapshot.StartedAt,
		FinishedAt: snapshot.FinishedAt,
	}
	switch snapshot.Status {
	case RunStatusCompleted:
		state.AssistantFinal = assistantFinal
	case RunStatusFailed:
		state.Failure = err
		state.RuntimeAborted = runtimeAbort != nil
	}
	_ = s.engine.steerRuntimeClose(stepID, steering.RunStateChanged[*outputReducer](state))
}

type interruptionTarget uint8

const (
	interruptStep interruptionTarget = iota
	interruptRetainedRun
)

func (s *defaultExclusiveStepLifecycle) InterruptCurrent(beforeCancel func(*RunSnapshot, interruptionTarget)) (*RunSnapshot, error) {
	s.mu.Lock()
	active := s.active
	suspended := s.suspended
	if active == nil && suspended == nil {
		// Terminal publication temporarily has no active Step while its Live Run
		// is still being finalized. Only settled idle state can be reconciled.
		if s.publicationDepth == 0 && beforeCancel != nil {
			beforeCancel(nil, interruptRetainedRun)
		}
		s.mu.Unlock()
		return nil, nil
	}
	if active != nil && (!activeKindInterruptibleByLiveStop(active.activeKind) || active.closing) {
		if !active.closing && beforeCancel != nil {
			beforeCancel(cloneRunSnapshot(s.snapshotLocked()), interruptRetainedRun)
		}
		s.mu.Unlock()
		return nil, nil
	}
	if (active != nil && active.interrupted) || (suspended != nil && suspended.interrupted) {
		s.mu.Unlock()
		return nil, nil
	}
	snapshot := cloneRunSnapshot(s.snapshotLocked())
	if beforeCancel != nil {
		beforeCancel(cloneRunSnapshot(snapshot), interruptStep)
	}
	if active != nil {
		active.interrupted = true
	}
	if suspended != nil {
		suspended.interrupted = true
	}
	s.beginPublicationLocked()
	s.mu.Unlock()
	if active != nil && active.cancel != nil {
		active.cancel()
	}
	if suspended != nil && suspended.cancel != nil {
		suspended.cancel()
	}
	s.mu.Lock()
	if !s.runCurrentLocked(active) && !s.runCurrentLocked(suspended) {
		s.finishPublicationLocked()
		s.mu.Unlock()
		return snapshot, nil
	}
	s.mu.Unlock()
	defer s.endPublication()
	return snapshot, s.persistInterruption()
}

func (s *defaultExclusiveStepLifecycle) endPublication() {
	s.mu.Lock()
	s.finishPublicationLocked()
	s.mu.Unlock()
}

func (s *defaultExclusiveStepLifecycle) persistInterruption() error {
	return s.engine.PersistInterruption()
}

func (s *defaultExclusiveStepLifecycle) runCurrentLocked(run *exclusiveRunState) bool {
	if run == nil {
		return false
	}
	return s.active == run || s.suspended == run
}

func (s *defaultExclusiveStepLifecycle) IsBusy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busyLocked()
}

func (s *defaultExclusiveStepLifecycle) busyLocked() bool {
	return s.active != nil || s.heldReservation != nil || s.publicationDepth > 0 || len(s.nextWaiters) > 0
}

func (s *defaultExclusiveStepLifecycle) Snapshot() *RunSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneRunSnapshot(s.snapshotLocked())
}

func (s *defaultExclusiveStepLifecycle) WithActiveStep(fn func(stepID string) error) (bool, error) {
	if s == nil || fn == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.stepID == "" {
		return false, nil
	}
	if s.active.closing {
		return true, ErrAgentBusy
	}
	return true, fn(s.active.stepID)
}

func (s *defaultExclusiveStepLifecycle) TurnStateLifetimeForStep(stepID string) (*llm.CodexTurnStateLifetime, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.stepID != stepID || s.active.turnStateLifetime == nil {
		return nil, false
	}
	return s.active.turnStateLifetime, true
}

func (s *defaultExclusiveStepLifecycle) applyForActiveStep(stepID string, interrupted error, apply func() error) error {
	if s == nil || apply == nil {
		return errors.New("active step authority action is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.stepID != stepID || s.active.closing {
		return ErrActiveStepInactive
	}
	if s.active.interrupted {
		return interrupted
	}
	return apply()
}

func (s *defaultExclusiveStepLifecycle) begin(ctx context.Context, options exclusiveStepOptions, waitForNext bool) (context.Context, string, error) {
	if !options.ActiveKind.Valid() {
		return nil, "", errors.New("exclusive step active kind is required")
	}
	s.mu.Lock()
	if err := context.Cause(ctx); err != nil {
		s.mu.Unlock()
		return nil, "", err
	}
	if s.engine.closed.Load() {
		s.mu.Unlock()
		return nil, "", ErrEngineClosed
	}
	waiter := options.Reservation
	if waiter == nil && !s.busyLocked() {
		if options.ResumeRun != nil && !s.engine.liveRun.canResume(options.ResumeRun) {
			s.mu.Unlock()
			return nil, "", context.Canceled
		}
		stepCtx, stepID := s.activateLocked(ctx, options)
		s.mu.Unlock()
		return s.publishStepBegan(options, stepCtx, stepID)
	}
	if !waitForNext {
		s.mu.Unlock()
		return nil, "", ErrAgentBusy
	}
	if waiter == nil {
		waiter = &exclusiveStepWaiter{ready: make(chan struct{})}
		s.nextWaiters = append(s.nextWaiters, waiter)
	} else if waiter.owner != s || !slices.Contains(s.nextWaiters, waiter) {
		s.mu.Unlock()
		return nil, "", errors.New("exclusive step reservation has no queued boundary token")
	}

	for {
		ready := waiter.ready
		s.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-ready:
		}
		s.mu.Lock()
		err := context.Cause(ctx)
		if err == nil && s.engine.closed.Load() {
			err = ErrEngineClosed
		}
		if err != nil {
			// The reservation owner releases on every exit, including cancellation.
			if waiter.owner != nil {
				s.mu.Unlock()
				return nil, "", err
			}
			s.removeWaiterLocked(slices.Index(s.nextWaiters, waiter))
			s.notifyNextWaiterLocked()
			idle := !s.busyLocked()
			s.mu.Unlock()
			if idle {
				s.scheduleIdleWork(true)
			}
			return nil, "", err
		}
		if len(s.nextWaiters) == 0 || s.nextWaiters[0] != waiter {
			s.mu.Unlock()
			return nil, "", errors.New("exclusive step next-boundary reservation invariant violated")
		}
		if !s.canStartNextLocked() {
			waiter.ready = make(chan struct{})
			continue
		}
		if options.ResumeRun != nil && !s.engine.liveRun.canResume(options.ResumeRun) {
			s.removeWaiterLocked(0)
			s.notifyNextWaiterLocked()
			s.mu.Unlock()
			return nil, "", context.Canceled
		}
		pending := waiter.pendingWork != nil
		waiter.pendingWork = nil
		s.nextWaiters = slices.Delete(s.nextWaiters, 0, 1)
		// The queue owns admission until claim. The selected operation then
		// holds its slot through post-Step effects and explicit release.
		s.heldReservation = options.Reservation
		if s.active != nil {
			s.suspended = s.active
		}
		stepCtx, stepID := s.activateLocked(ctx, options)
		s.mu.Unlock()
		if pending {
			s.engine.publishPendingWorkChanged()
		}
		return s.publishStepBegan(options, stepCtx, stepID)
	}
}

func (s *defaultExclusiveStepLifecycle) activateLocked(ctx context.Context, options exclusiveStepOptions) (context.Context, string) {
	stepCtx, cancel := context.WithCancel(ctx)
	stepID := uuid.NewString()
	startedAt := time.Now().UTC()
	turnStateLifetime := llm.NewCodexTurnStateLifetime()
	s.active = &exclusiveRunState{
		activeKind:        options.ActiveKind,
		cancel:            cancel,
		stepID:            stepID,
		startedAt:         startedAt,
		turnStateLifetime: turnStateLifetime,
	}
	return stepCtx, stepID
}

func (s *defaultExclusiveStepLifecycle) publishStepBegan(options exclusiveStepOptions, stepCtx context.Context, stepID string) (context.Context, string, error) {
	if snapshot := s.Snapshot(); s.activeOwnsExternalLifecycle() && snapshot != nil && s.engine.cfg.StepLifecycle != nil {
		if err := s.engine.cfg.StepLifecycle(s.engine.SessionID(), *snapshot); err != nil {
			finished := s.snapshotWithFinishedAt(time.Now().UTC(), RunStatusFailed)
			s.beginTerminalPublication(stepID, RunStatusFailed)
			if options.EmitRunState {
				s.publishStepFinished(stepID, finished, err, nil, nil)
			}
			if finished != nil {
				if endErr := s.engine.cfg.StepLifecycle(s.engine.SessionID(), *finished); endErr != nil {
					err = errors.Join(err, fmt.Errorf("publish start-failed step ended: %w", endErr))
				}
			}
			s.finishTerminalPublication()
			return nil, "", err
		}
	}
	return stepCtx, stepID, nil
}

func (s *defaultExclusiveStepLifecycle) activeOwnsExternalLifecycle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Boundary reservations run inside the suspended Agent Step's resource lifecycle.
	return s.active != nil && s.suspended == nil
}

func (s *defaultExclusiveStepLifecycle) removeWaiterLocked(index int) {
	s.nextWaiters[index].pendingWork = nil
	s.nextWaiters = slices.Delete(s.nextWaiters, index, index+1)
	// Before claim the queue head owns the boundary. After claim only
	// terminal publication of the nested Step can resume the outer Step.
	if index == 0 && s.suspended == nil && s.boundaryDone != nil {
		s.finishBoundaryLocked()
	}
}

func (s *defaultExclusiveStepLifecycle) canStartNextLocked() bool {
	return s.suspended == nil && (s.active == nil || s.boundaryDone != nil) &&
		s.publicationDepth == 0 && s.heldReservation == nil
}

func (s *defaultExclusiveStepLifecycle) notifyNextWaiterLocked() {
	if len(s.nextWaiters) == 0 || !s.canStartNextLocked() {
		return
	}
	select {
	case <-s.nextWaiters[0].ready:
	default:
		close(s.nextWaiters[0].ready)
	}
}

func (s *defaultExclusiveStepLifecycle) scheduleIdleWork(scheduleQueuedUserWork bool) {
	if !scheduleQueuedUserWork || !s.engine.scheduleQueuedUserInjections() {
		s.engine.backgroundFlow.ScheduleIfIdle()
	}
}

func (s *defaultExclusiveStepLifecycle) beginTerminalPublication(stepID string, status RunStatus) (stoppedStandaloneCompaction bool) {
	s.mu.Lock()
	s.waitForPublicationLocked()
	var clearClaims bool
	if active := s.active; active != nil && active.stepID == stepID {
		clearClaims = active.interrupted || (status != RunStatusCompleted && isAgentStepKind(active.activeKind))
		stoppedStandaloneCompaction = active.interrupted && active.activeKind == ActiveKindCompaction && s.suspended == nil
	}
	s.active = nil
	s.beginPublicationLocked()
	s.mu.Unlock()
	if clearClaims {
		s.engine.cfg.Leases.Interrupt(s.engine.liveRun.sessionID)
	}
	return stoppedStandaloneCompaction
}

func (s *defaultExclusiveStepLifecycle) finishTerminalPublication() {
	s.mu.Lock()
	if s.suspended != nil {
		s.active = s.suspended
		s.suspended = nil
		s.finishBoundaryLocked()
	}
	s.finishPublicationLocked()
	s.mu.Unlock()
}

func (s *defaultExclusiveStepLifecycle) finishBoundaryLocked() {
	close(s.boundaryDone)
	s.boundaryDone = nil
}

func (s *defaultExclusiveStepLifecycle) beginPublicationLocked() {
	if s.publicationDepth == 0 {
		if s.publicationDone != nil {
			panic("exclusive step idle publication retained a completion channel")
		}
		s.publicationDone = make(chan struct{})
	}
	s.publicationDepth++
}

func (s *defaultExclusiveStepLifecycle) finishPublicationLocked() {
	if s.publicationDepth == 0 {
		panic("exclusive step publication depth underflow")
	}
	s.publicationDepth--
	if s.publicationDepth == 0 {
		if s.publicationDone == nil {
			panic("exclusive step publication completed without a completion channel")
		}
		close(s.publicationDone)
		s.publicationDone = nil
	}
	s.notifyNextWaiterLocked()
}

func (s *defaultExclusiveStepLifecycle) waitForPublicationLocked() {
	for s.publicationDepth > 0 {
		done := s.publicationDone
		if done == nil {
			panic("exclusive step active publication is missing its completion channel")
		}
		s.mu.Unlock()
		<-done
		s.mu.Lock()
	}
}

func (s *defaultExclusiveStepLifecycle) DrainAgentStepBoundary(ctx context.Context) error {
	stepID := s.activeAgentStepID()
	if stepID == nil {
		return nil
	}
	return s.drainAgentStepBoundary(ctx, *stepID)
}

func (s *defaultExclusiveStepLifecycle) CompleteAgentStepBoundary(ctx context.Context) error {
	stepID := s.activeAgentStepID()
	if stepID == nil {
		return nil
	}
	s.engine.markAgentStepBoundary(*stepID)
	return s.drainAgentStepBoundary(ctx, *stepID)
}

func (s *defaultExclusiveStepLifecycle) activeAgentStepID() *string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || !isAgentStepKind(s.active.activeKind) {
		return nil
	}
	stepID := s.active.stepID
	return &stepID
}

func (s *defaultExclusiveStepLifecycle) drainAgentStepBoundary(ctx context.Context, stepID string) error {
	if err := s.engine.drainRuntimeOperations(ctx); err != nil {
		return err
	}
	if err := s.engine.takeApprovalCommentaryError(stepID); err != nil {
		return err
	}
	return s.drainBoundaryReservations(ctx)
}

func (s *defaultExclusiveStepLifecycle) drainBoundaryReservations(ctx context.Context) error {
	for {
		s.mu.Lock()
		if s.engine.closed.Load() {
			s.mu.Unlock()
			return ErrEngineClosed
		}
		if s.active == nil || s.suspended != nil || !isAgentStepKind(s.active.activeKind) ||
			len(s.nextWaiters) == 0 || s.nextWaiters[0].owner == nil {
			s.mu.Unlock()
			return nil
		}
		done := make(chan struct{})
		s.boundaryDone = done
		s.notifyNextWaiterLocked()
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			s.mu.Lock()
			if s.suspended == nil && s.boundaryDone == done {
				s.finishBoundaryLocked()
			}
			s.mu.Unlock()
			<-done
			return ctx.Err()
		case <-done:
		}
	}
}

func (s *defaultExclusiveStepLifecycle) BeginAgentStepBoundary(ctx context.Context) error {
	stepID := s.activeAgentStepID()
	if stepID == nil {
		return nil
	}
	for {
		drainedThrough, err := s.engine.drainRuntimeOperationsThrough(ctx)
		if err != nil {
			return err
		}
		if err := s.drainBoundaryReservations(ctx); err != nil {
			return err
		}
		pausedThrough, err := s.engine.pauseRuntimeOperationsThrough(ctx)
		if err != nil {
			return err
		}
		if pausedThrough == drainedThrough {
			break
		}
	}
	return s.engine.takeApprovalCommentaryError(*stepID)
}

func (s *defaultExclusiveStepLifecycle) snapshotLocked() *RunSnapshot {
	active := s.active
	if active == nil {
		active = s.suspended
	}
	if active == nil {
		return nil
	}
	snapshot := &RunSnapshot{
		StepID:     active.stepID,
		Status:     RunStatusRunning,
		ActiveKind: active.activeKind,
		StartedAt:  active.startedAt,
	}
	if isAgentStepKind(active.activeKind) {
		snapshot.OwningAgentTurnStepID = &snapshot.StepID
	}
	if s.suspended != nil && isAgentStepKind(s.suspended.activeKind) {
		snapshot.OwningAgentTurnStepID = &s.suspended.stepID
	}
	return snapshot
}

func (s *defaultExclusiveStepLifecycle) snapshotWithFinishedAt(finishedAt time.Time, status RunStatus) *RunSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return nil
	}
	return &RunSnapshot{
		StepID:     s.active.stepID,
		Status:     status,
		ActiveKind: s.active.activeKind,
		StartedAt:  s.active.startedAt,
		FinishedAt: finishedAt,
	}
}

func cloneRunSnapshot(snapshot *RunSnapshot) *RunSnapshot {
	if snapshot == nil {
		return nil
	}
	cloned := *snapshot
	return &cloned
}

func statusFromRunError(err error) RunStatus {
	if err == nil {
		return RunStatusCompleted
	}
	if errors.Is(err, context.Canceled) {
		return RunStatusInterrupted
	}
	return RunStatusFailed
}
