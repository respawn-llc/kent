package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"core/server/llm"
	"core/shared/invariant"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
)

var ErrNoActiveLiveRun = errors.New("no active live run")

// LiveRunAdmissionUnavailable carries the live-group owner's next readiness
// notification captured together with an unsuccessful admission.
type LiveRunAdmissionUnavailable struct {
	Ready <-chan struct{}
}

func (*LiveRunAdmissionUnavailable) Error() string { return ErrNoActiveLiveRun.Error() }
func (*LiveRunAdmissionUnavailable) Unwrap() error { return ErrNoActiveLiveRun }

func (e *LiveRunAdmissionUnavailable) Wait(
	ctx context.Context,
	executionDone <-chan struct{},
) error {
	if e == nil {
		return errors.New("live run admission unavailable is required")
	}
	if e.Ready == nil && executionDone == nil {
		return errors.New("live run admission has no readiness or execution-completion signal")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-e.Ready:
		return nil
	case <-executionDone:
		return nil
	case <-ctx.Done():
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("wait context completed without a cancellation error")
	}
}

var ErrLiveRunNoFinalAnswer = errors.New("live run completed without a final answer")

type LiveRunResultKind string
type LiveRunNoFinalAnswerReason string
type liveStepToolStartCount uint8

const (
	LiveRunResultAssistantFinalAnswer LiveRunResultKind = "assistant_final_answer"
	LiveRunResultNoFinalAnswer        LiveRunResultKind = "no_final_answer"

	LiveRunNoFinalAnswerReasonGoalLoop   LiveRunNoFinalAnswerReason = "goal_loop"
	LiveRunNoFinalAnswerReasonUserShell  LiveRunNoFinalAnswerReason = "shell_command"
	LiveRunNoFinalAnswerReasonWorkflow   LiveRunNoFinalAnswerReason = "workflow_completion"
	LiveRunNoFinalAnswerReasonBackground LiveRunNoFinalAnswerReason = "background_notice"
	LiveRunNoFinalAnswerReasonUnknown    LiveRunNoFinalAnswerReason = "unknown"
)

const (
	liveStepToolStartsNone liveStepToolStartCount = iota
	liveStepToolStartsOne
	liveStepToolStartsMultiple
)

type LiveRunResult struct {
	GroupID          runtimeids.LiveRunGroupID
	StepID           runtimeids.StepID
	Status           RunStatus
	WorkPerformed    bool
	ResultKind       LiveRunResultKind
	NoFinalReason    LiveRunNoFinalAnswerReason
	AssistantMessage llm.Message
	Error            error
	StartedAt        time.Time
	FinishedAt       time.Time
}

type LiveRunWaitHandle struct {
	coordinator *liveRunCoordinator
	group       *liveRunGroup
	done        <-chan struct{}
	ctx         context.Context
	cancel      context.CancelFunc
}

type liveRunCoordinator struct {
	mu                          sync.Mutex
	current                     *liveRunGroup
	stoppedQueueItems           map[runtimeids.QueueItemID]struct{}
	stoppedPublishingQueueItems map[runtimeids.QueueItemID]struct{}
	onCompleted                 func(LiveRunResult)
	readinessChanged            chan struct{}
	catalogObserver             func(SessionCatalogExecutionChange)
}

type liveRunGroup struct {
	supervisorTriggered bool
	id                  runtimeids.LiveRunGroupID
	stepID              runtimeids.StepID
	stepToolStarts      liveStepToolStartCount
	workPerformed       bool
	goalLoop            bool
	status              RunStatus
	resultKind          LiveRunResultKind
	resultKindSet       bool
	noFinalReason       LiveRunNoFinalAnswerReason
	assistantMessage    llm.Message
	err                 error
	startedAt           time.Time
	finishedAt          time.Time
	done                chan struct{}
	reservations        int
	taggedQueueItems    map[runtimeids.QueueItemID]runtimeinput.PendingWorkLane
	publishingItems     map[runtimeids.QueueItemID]struct{}
	goalLoopHolding     bool
	waiters             int
	stepResultKind      LiveRunResultKind
	stepResultSet       bool
	stepAssistant       llm.Message
	stepResultTaken     bool
}
type liveRunAdmission struct {
	group *liveRunGroup
}

func newLiveRunCoordinator(onCompleted ...func(LiveRunResult)) *liveRunCoordinator {
	coordinator := &liveRunCoordinator{readinessChanged: make(chan struct{})}
	if len(onCompleted) > 0 {
		coordinator.onCompleted = onCompleted[0]
	}
	return coordinator
}

func (c *liveRunCoordinator) signalReadinessChangedLocked() {
	close(c.readinessChanged)
	c.readinessChanged = make(chan struct{})
}

func (c *liveRunCoordinator) supervisorTriggered() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current != nil && c.current.supervisorTriggered
}

func (e *Engine) markSupervisorSteerRaw(message llm.Message) {
	if message.MessageType == nil || *message.MessageType != llm.MessageTypeReviewerFeedback {
		return
	}
	e.liveRun.mu.Lock()
	defer e.liveRun.mu.Unlock()
	if e.liveRun.current != nil {
		e.liveRun.current.supervisorTriggered = true
	}
}

func (e *Engine) HasActiveLiveRunGroup() bool {
	if e == nil {
		return false
	}
	e.ensureOrchestrationCollaborators()
	return e.liveRun.hasActive()
}

func (e *Engine) WaitForActiveRunResult(ctx context.Context) (LiveRunResult, error) {
	if e == nil {
		return LiveRunResult{}, ErrNoActiveLiveRun
	}
	e.ensureOrchestrationCollaborators()
	handle, err := e.liveRun.captureWait(ctx)
	if err != nil {
		return LiveRunResult{}, err
	}
	return handle.Wait()
}

func (e *Engine) CaptureActiveRunResult(ctx context.Context) (*LiveRunWaitHandle, error) {
	if e == nil {
		return nil, ErrNoActiveLiveRun
	}
	e.ensureOrchestrationCollaborators()
	return e.liveRun.captureWait(ctx)
}

func (e *Engine) TryInterruptActiveRun() (bool, error) {
	if e == nil {
		return false, nil
	}
	e.ensureOrchestrationCollaborators()
	var (
		liveRunInterrupted bool
		stoppedMessages    []QueuedUserMessage
		goalLoop           bool
		orphaned           bool
	)
	tracker := goalLoopInterruptTracker{engine: e}
	interruptedSnapshot, err := e.stepLifecycle.InterruptCurrent(func(snapshot *RunSnapshot) {
		var taggedQueueItems map[runtimeids.QueueItemID]struct{}
		if snapshot == nil {
			liveRunInterrupted, taggedQueueItems, goalLoop = e.liveRun.interruptWhere(func(group *liveRunGroup) bool {
				orphaned = group.status == RunStatusRunning && !group.hasPendingContinuation()
				return true
			})
		} else if !activeKindUsesLiveRun(snapshot.ActiveKind) {
			// These Steps do not replace the retained Agent Step's Live Run.
			liveRunInterrupted, taggedQueueItems, goalLoop = e.liveRun.interrupt()
		} else {
			liveRunInterrupted, taggedQueueItems, goalLoop = e.liveRun.interruptMatchingStep(snapshot)
		}
		// Cancellation can finish compaction and make queued work eligible.
		// Remove this run's inputs before that boundary can be released.
		stoppedMessages = e.messageFlow.DrainPendingUserInjectionsByID(stringQueueItemIDSet(taggedQueueItems))
		tracker.match = !liveRunInterrupted || goalLoop
		tracker.onSnapshot(snapshot)
		if goalLoop && !tracker.pending {
			e.goalLoopState().Stop()
		}
	})
	tracker.resolve(err, interruptedSnapshot)
	if len(stoppedMessages) != 0 {
		e.removeStoppedLiveRunQueueItems(func() []QueuedUserMessage { return stoppedMessages })
	}
	if orphaned {
		diagnostic := invariant.OperationalError(nil, e.cfg.Debug, "interrupt Runtime",
			errors.New("running Live Run has no active Step or pending continuation"))
		_, feedback := runtimeErrorFeedback(diagnostic)
		err = errors.Join(err, e.steerInterruption(feedback))
	}
	if interruptedSnapshot == nil {
		return liveRunInterrupted, err
	}
	if err != nil {
		return true, err
	}
	return true, nil
}

type goalLoopInterruptTracker struct {
	engine  *Engine
	match   bool
	pending bool
}

func (t *goalLoopInterruptTracker) onSnapshot(snapshot *RunSnapshot) {
	if t == nil || !t.match || t.engine == nil || !t.engine.goalActive() || snapshot == nil || snapshot.ActiveKind != ActiveKindGoalLoop {
		return
	}
	t.engine.goalLoopState().MarkInterruptPending()
	t.pending = true
}

func (t *goalLoopInterruptTracker) resolve(err error, snapshot *RunSnapshot) {
	if t == nil || !t.pending || t.engine == nil {
		return
	}
	if err == nil && t.engine.goalActive() && snapshot != nil && snapshot.ActiveKind == ActiveKindGoalLoop {
		t.engine.goalLoopState().CommitInterrupt()
		return
	}
	t.engine.goalLoopState().ClearInterruptPending()
}

func (e *Engine) QueueUserMessageForActiveRun(ctx context.Context, id string, text string, beforeQueue func() error) (QueuedUserMessage, bool, error) {
	return e.queueMessageForActiveRun(ctx, id, llm.Message{Role: llm.RoleUser, Content: textutil.Value(text)}, textutil.Value(text), nil, beforeQueue, nil, nil)
}

func (e *Engine) QueueUserMessageForActiveRunWithAcceptance(ctx context.Context, id string, text string, accept CommandAcceptance) (QueuedUserMessage, bool, error) {
	return e.queueMessageForActiveRun(ctx, id, llm.Message{Role: llm.RoleUser, Content: textutil.Value(text)}, textutil.Value(text), nil, nil, accept, nil)
}

func (e *Engine) QueueAgentSteerForActiveRun(ctx context.Context, id string, steer AgentSteer, beforeQueue func() error) (QueuedUserMessage, bool, error) {
	return e.queueMessageForActiveRun(ctx, id, steer.Message(), steer.initialPrompt, nil, beforeQueue, nil, nil)
}

func (e *Engine) QueueUserMessageForActiveRunWithObservation(ctx context.Context, id string, text string, observerCtx context.Context, accept CommandAcceptance) (QueuedUserMessage, *LiveRunWaitHandle, bool, error) {
	return e.queueMessageWithObservation(ctx, id, llm.Message{Role: llm.RoleUser, Content: textutil.Value(text)}, textutil.Value(text), observerCtx, accept)
}

func (e *Engine) QueueAgentSteerForActiveRunWithObservation(ctx context.Context, id string, steer AgentSteer, observerCtx context.Context, accept CommandAcceptance) (QueuedUserMessage, *LiveRunWaitHandle, bool, error) {
	return e.queueMessageWithObservation(ctx, id, steer.Message(), steer.initialPrompt, observerCtx, accept)
}

func (e *Engine) queueMessageWithObservation(ctx context.Context, id string, message llm.Message, namingTask *string, observerCtx context.Context, accept CommandAcceptance) (QueuedUserMessage, *LiveRunWaitHandle, bool, error) {
	if observerCtx == nil {
		item, accepted, err := e.queueMessageForActiveRun(ctx, id, message, namingTask, nil, nil, accept, nil)
		return item, nil, accepted, err
	}
	waitCtx, cancel := context.WithCancel(observerCtx)
	var handle *LiveRunWaitHandle
	item, accepted, err := e.queueMessageForActiveRun(ctx, id, message, namingTask, nil, nil, accept, func(admission liveRunAdmission) {
		handle = e.liveRun.captureGroupWait(waitCtx, admission.group)
		handle.cancel = cancel
	})
	if !accepted {
		cancel()
		if handle != nil {
			_, _ = handle.Wait()
		}
		return item, nil, false, err
	}
	return item, handle, true, err
}

func (e *Engine) queueMessageForActiveRun(ctx context.Context, id string, message llm.Message, namingTask *string, onActive func(), beforeQueue func() error, accept CommandAcceptance, observe func(liveRunAdmission)) (QueuedUserMessage, bool, error) {
	if e == nil {
		return QueuedUserMessage{}, false, ErrNoActiveLiveRun
	}
	if e.closed.Load() {
		return QueuedUserMessage{}, false, ErrEngineClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return QueuedUserMessage{}, false, err
	}
	if message.Content == nil || strings.TrimSpace(*message.Content) == "" {
		return QueuedUserMessage{}, false, errors.New("empty message")
	}
	e.ensureOrchestrationCollaborators()
	if err := e.requirePendingWorkCapacity(); err != nil {
		return QueuedUserMessage{}, false, err
	}
	admission, ready, admitted := e.liveRun.beginAdmission()
	if !admitted {
		return QueuedUserMessage{}, false, &LiveRunAdmissionUnavailable{Ready: ready}
	}
	if onActive != nil {
		onActive()
	}
	if observe != nil {
		observe(admission)
	}
	committed := false
	defer func() {
		if !committed {
			e.liveRun.rollbackAdmission(admission)
		}
	}()
	if err := context.Cause(ctx); err != nil {
		return QueuedUserMessage{}, false, err
	}
	item := QueuedUserMessage{
		ID:                    id,
		Message:               &message,
		CanonicalPresentation: *message.Content,
	}
	accepted, err := runCommandAcceptance(accept, func() (bool, error) {
		if beforeQueue != nil {
			if err := beforeQueue(); err != nil {
				return false, err
			}
		}
		if err := context.Cause(ctx); err != nil {
			return false, err
		}
		finalized, admissionErr := e.liveRun.finishAdmission(admission, mustQueueItemID(item.ID))
		if admissionErr != nil {
			return false, admissionErr
		}
		if !finalized {
			return false, context.Canceled
		}
		committed = true
		queuedItem, queueErr := e.acceptPendingMessage(item, runtimeinput.PendingWorkLaneSteer, namingTask, true)
		if queueErr == nil {
			item = queuedItem
		}
		if queueErr != nil {
			queueItemID := mustQueueItemID(item.ID)
			e.liveRun.finishQueueItemPublication(queueItemID)
			e.completeQueuedUserMessages(map[string]struct{}{item.ID: {}})
			return false, queueErr
		}
		queueItemID := mustQueueItemID(item.ID)
		if e.liveRun.finishQueueItemPublication(queueItemID) {
			e.failStoppedLiveRunQueueItems(map[runtimeids.QueueItemID]struct{}{queueItemID: {}})
		} else {
			e.scheduleQueuedUserInjections()
		}
		return true, nil
	})
	if err := commandAcceptanceResult(accepted, err); err != nil {
		return QueuedUserMessage{}, false, err
	}
	return item, true, nil
}

func (e *Engine) beginLiveRunStep(snapshot *RunSnapshot) {
	if e == nil || snapshot == nil {
		return
	}
	e.ensureOrchestrationCollaborators()
	e.liveRun.beginStep(snapshot)
}

func (e *Engine) finishLiveRunStep(snapshot *RunSnapshot, status RunStatus, err error) func() {
	if e == nil || snapshot == nil {
		return nil
	}
	e.ensureOrchestrationCollaborators()
	stoppedQueueItems, result := e.liveRun.finishStepDeferred(snapshot, status, err, e.shouldHoldLiveRunForGoalLoopContinuation(snapshot, status))
	e.failStoppedLiveRunQueueItems(stoppedQueueItems)
	if result == nil {
		return nil
	}
	return func() {
		e.liveRun.publishCompleted(*result)
	}
}

func (e *Engine) finishLiveRunGoalLoop() {
	if e == nil {
		return
	}
	e.ensureOrchestrationCollaborators()
	e.liveRun.finishGoalLoop()
}

func (e *Engine) recordLiveRunAssistantFinalAnswer(stepID string, message llm.Message) {
	if e == nil {
		return
	}
	e.ensureOrchestrationCollaborators()
	e.liveRun.recordAssistantFinalAnswer(stepID, message)
}

func (e *Engine) takeLiveRunStepResult(stepID string) (LiveRunResultKind, llm.Message, bool) {
	if e == nil {
		return "", llm.Message{}, false
	}
	e.ensureOrchestrationCollaborators()
	return e.liveRun.takeStepResult(stepID)
}
func (e *Engine) completeQueuedUserMessages(ids map[string]struct{}) {
	if e == nil || len(ids) == 0 {
		return
	}
	e.ensureOrchestrationCollaborators()
	e.liveRun.completeQueueItems(typedQueueItemIDSet(ids))
}

func (e *Engine) failStoppedLiveRunQueueItems(ids map[runtimeids.QueueItemID]struct{}) {
	if e == nil || len(ids) == 0 {
		return
	}
	stringIDs := stringQueueItemIDSet(ids)
	e.removeStoppedLiveRunQueueItems(func() []QueuedUserMessage {
		return e.messageFlow.DrainPendingUserInjectionsByID(stringIDs)
	})
}

func (e *Engine) removeStoppedLiveRunQueueItems(remove func() []QueuedUserMessage) {
	if e == nil || remove == nil {
		return
	}
	e.outputMutationMu.Lock()
	removed := remove()
	e.emitInterruptedHumanInputs(removed)
	e.outputMutationMu.Unlock()
	if len(removed) == 0 {
		return
	}
	e.completeQueuedUserMessages(queuedUserMessageIDSet(removed))
	e.publishPendingWorkChanged()
}

func (c *liveRunCoordinator) hasActive() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current != nil
}

func (c *liveRunCoordinator) beginStep(snapshot *RunSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.signalReadinessChangedLocked()
	if c.current != nil {
		c.current.stepID = mustStepID(snapshot.StepID)
		c.current.stepToolStarts = liveStepToolStartsNone
		c.current.goalLoop = snapshot.GoalLoop
		c.current.status = RunStatusRunning
		// Goal turns do not supply the reply to the message that started the run.
		if !snapshot.GoalLoop || !c.current.resultKindSet || c.current.resultKind != LiveRunResultAssistantFinalAnswer {
			c.current.resultKindSet = false
			c.current.noFinalReason = LiveRunNoFinalAnswerReasonUnknown
			c.current.assistantMessage = llm.Message{}
		}
		c.current.err = nil
		c.current.finishedAt = time.Time{}
		c.current.stepResultKind = ""
		c.current.stepResultSet = false
		c.current.stepAssistant = llm.Message{}
		c.current.stepResultTaken = false
		return
	}
	c.current = &liveRunGroup{
		id:            runtimeids.NewLiveRunGroupID(),
		stepID:        mustStepID(snapshot.StepID),
		goalLoop:      snapshot.GoalLoop,
		status:        RunStatusRunning,
		noFinalReason: LiveRunNoFinalAnswerReasonUnknown,
		startedAt:     snapshot.StartedAt,
		done:          make(chan struct{}),
	}
	c.publishCatalogExecutionLocked(SessionCatalogExecutionChange{State: textutil.Value(SessionCatalogExecutionWorking)})
}

func (c *liveRunCoordinator) finishStep(snapshot *RunSnapshot, status RunStatus, err error, holdGoalLoop bool) map[runtimeids.QueueItemID]struct{} {
	stoppedQueueItems, result := c.finishStepDeferred(snapshot, status, err, holdGoalLoop)
	if result != nil {
		c.publishCompleted(*result)
	}
	return stoppedQueueItems
}

// finishCurrentLocked is the group's termination boundary, including
// cancellation between Steps.
func (c *liveRunCoordinator) finishCurrentLocked() {
	state := catalogExecutionOutcome(c.current.status)
	c.current = nil
	c.publishCatalogExecutionLocked(SessionCatalogExecutionChange{State: &state})
	c.signalReadinessChangedLocked()
}

func (c *liveRunCoordinator) finishStepDeferred(snapshot *RunSnapshot, status RunStatus, err error, holdGoalLoop bool) (map[runtimeids.QueueItemID]struct{}, *LiveRunResult) {
	c.mu.Lock()
	group := c.current
	if group == nil {
		c.signalReadinessChangedLocked()
		c.mu.Unlock()
		return nil, nil
	}
	group.stepID = mustStepID(snapshot.StepID)
	group.goalLoop = snapshot.GoalLoop
	group.status = status
	group.err = err
	group.finishedAt = snapshot.FinishedAt
	if group.stepToolStarts == liveStepToolStartsMultiple {
		group.workPerformed = true
	}
	if !group.resultKindSet {
		group.resultKind = LiveRunResultNoFinalAnswer
		group.resultKindSet = true
		group.noFinalReason = liveRunNoFinalAnswerReason(snapshot.ActiveKind)
	}
	var stoppedQueueItems map[runtimeids.QueueItemID]struct{}
	var done chan struct{}
	if status == RunStatusFailed || status == RunStatusInterrupted {
		stoppedQueueItems = group.queueItemIDs()
		for id := range group.publishingItems {
			delete(stoppedQueueItems, id)
			if c.stoppedPublishingQueueItems == nil {
				c.stoppedPublishingQueueItems = make(map[runtimeids.QueueItemID]struct{})
			}
			c.stoppedPublishingQueueItems[id] = struct{}{}
		}
		c.markStoppedQueueItemsLocked(stoppedQueueItems)
		group.taggedQueueItems = nil
		group.publishingItems = nil
		group.reservations = 0
		c.finishCurrentLocked()
		done = group.done
		result := liveRunResultForGroup(group)
		c.mu.Unlock()
		close(done)
		return stoppedQueueItems, &result
	}
	group.goalLoopHolding = holdGoalLoop
	if !group.hasPendingContinuation() {
		c.finishCurrentLocked()
		done = group.done
	}
	c.mu.Unlock()
	if done != nil {
		close(done)
		result := liveRunResultForGroup(group)
		return nil, &result
	}
	return nil, nil
}

func (c *liveRunCoordinator) finishGoalLoop() {
	c.mu.Lock()
	group := c.current
	if group == nil {
		c.mu.Unlock()
		return
	}
	var done chan struct{}
	group.goalLoopHolding = false
	if group.status != RunStatusRunning && !group.hasPendingContinuation() {
		c.finishCurrentLocked()
		done = group.done
	}
	c.mu.Unlock()
	if done != nil {
		close(done)
		c.publishCompleted(liveRunResultForGroup(group))
	}
}

func (c *liveRunCoordinator) recordToolStart(stepID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || c.current.stepID != mustStepID(stepID) {
		return
	}
	if c.current.stepToolStarts < liveStepToolStartsMultiple {
		c.current.stepToolStarts++
	}
}

func (c *liveRunCoordinator) recordAssistantFinalAnswer(stepID string, message llm.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || c.current.stepID != mustStepID(stepID) {
		return
	}
	c.current.stepResultKind = LiveRunResultAssistantFinalAnswer
	c.current.stepResultSet = true
	c.current.stepAssistant = message
	if c.current.goalLoop {
		return
	}
	c.current.resultKind = LiveRunResultAssistantFinalAnswer
	c.current.resultKindSet = true
	c.current.err = nil
	c.current.assistantMessage = message
}

func (c *liveRunCoordinator) takeStepResult(stepID string) (LiveRunResultKind, llm.Message, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || c.current.stepID != mustStepID(stepID) || c.current.stepResultTaken {
		return "", llm.Message{}, false
	}
	c.current.stepResultTaken = true
	if !c.current.stepResultSet {
		return "", llm.Message{}, false
	}
	return c.current.stepResultKind, c.current.stepAssistant, true
}

func (c *liveRunCoordinator) beginAdmission() (liveRunAdmission, <-chan struct{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil {
		return liveRunAdmission{}, c.readinessChanged, false
	}
	if c.current.status == RunStatusFailed || c.current.status == RunStatusInterrupted {
		return liveRunAdmission{}, c.readinessChanged, false
	}
	c.current.reservations++
	return liveRunAdmission{group: c.current}, nil, true
}

func (c *liveRunCoordinator) finishAdmission(admission liveRunAdmission, queueItemID runtimeids.QueueItemID) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || c.current != admission.group || c.current.status == RunStatusFailed || c.current.status == RunStatusInterrupted {
		return false, nil
	}
	if _, exists := c.current.taggedQueueItems[queueItemID]; exists {
		return false, errDuplicateQueuedUserMessageID
	}
	if c.current.reservations > 0 {
		c.current.reservations--
	}
	c.current.trackQueuedItemForLiveRun(queueItemID, runtimeinput.PendingWorkLaneSteer)
	return true, nil
}

func (c *liveRunCoordinator) beginQueueItemPublication(
	queueItemID runtimeids.QueueItemID,
	lane runtimeinput.PendingWorkLane,
	claim *queuedUserMessageClaim,
) (bool, <-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || (c.current.status != RunStatusRunning && c.current.status != RunStatusCompleted) {
		return false, c.readinessChanged, nil
	}
	if _, exists := c.current.taggedQueueItems[queueItemID]; exists {
		if claim != nil {
			return false, c.readinessChanged, nil
		}
		return false, nil, errDuplicateQueuedUserMessageID
	}
	c.current.trackQueuedItemForLiveRun(queueItemID, lane)
	return true, nil, nil
}

func (c *liveRunCoordinator) finishQueueItemPublication(queueItemID runtimeids.QueueItemID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil {
		delete(c.current.publishingItems, queueItemID)
		if len(c.current.publishingItems) == 0 {
			c.current.publishingItems = nil
		}
	}
	if _, stopped := c.stoppedPublishingQueueItems[queueItemID]; stopped {
		delete(c.stoppedPublishingQueueItems, queueItemID)
		if len(c.stoppedPublishingQueueItems) == 0 {
			c.stoppedPublishingQueueItems = nil
		}
		return true
	}
	return false
}

func (g *liveRunGroup) trackQueuedItemForLiveRun(queueItemID runtimeids.QueueItemID, lane runtimeinput.PendingWorkLane) {
	if g.taggedQueueItems == nil {
		g.taggedQueueItems = make(map[runtimeids.QueueItemID]runtimeinput.PendingWorkLane)
	}
	g.taggedQueueItems[queueItemID] = lane
	if g.publishingItems == nil {
		g.publishingItems = make(map[runtimeids.QueueItemID]struct{})
	}
	g.publishingItems[queueItemID] = struct{}{}
}

func (g *liveRunGroup) hasPendingContinuation() bool {
	if g.reservations > 0 || g.goalLoopHolding {
		return true
	}
	// Queue participates in Stop, but only Steer extends a completed run.
	for _, lane := range g.taggedQueueItems {
		if lane == runtimeinput.PendingWorkLaneSteer {
			return true
		}
	}
	return false
}

func (g *liveRunGroup) queueItemIDs() map[runtimeids.QueueItemID]struct{} {
	if len(g.taggedQueueItems) == 0 {
		return nil
	}
	ids := make(map[runtimeids.QueueItemID]struct{}, len(g.taggedQueueItems))
	for id := range g.taggedQueueItems {
		ids[id] = struct{}{}
	}
	return ids
}

func (c *liveRunCoordinator) rollbackAdmission(admission liveRunAdmission) {
	c.mu.Lock()
	group := c.current
	if group == nil || group != admission.group {
		c.mu.Unlock()
		return
	}
	var done chan struct{}
	if group.reservations > 0 {
		group.reservations--
	}
	if group.status != RunStatusRunning && !group.hasPendingContinuation() {
		c.finishCurrentLocked()
		done = group.done
	}
	c.mu.Unlock()
	if done != nil {
		close(done)
		c.publishCompleted(liveRunResultForGroup(group))
	}
}

func (c *liveRunCoordinator) completeQueueItems(ids map[runtimeids.QueueItemID]struct{}) {
	c.mu.Lock()
	for id := range ids {
		delete(c.stoppedQueueItems, id)
	}
	if len(c.stoppedQueueItems) == 0 {
		c.stoppedQueueItems = nil
	}
	group := c.current
	if group == nil {
		c.mu.Unlock()
		return
	}
	var done chan struct{}
	for id := range ids {
		delete(group.taggedQueueItems, id)
		delete(group.publishingItems, id)
	}
	if len(group.taggedQueueItems) == 0 {
		group.taggedQueueItems = nil
	}
	if len(group.publishingItems) == 0 {
		group.publishingItems = nil
	}
	if group.status != RunStatusRunning && !group.hasPendingContinuation() {
		c.finishCurrentLocked()
		done = group.done
	}
	c.mu.Unlock()
	if done != nil {
		close(done)
		c.publishCompleted(liveRunResultForGroup(group))
	}
}

func (c *liveRunCoordinator) interrupt() (bool, map[runtimeids.QueueItemID]struct{}, bool) {
	return c.interruptWhere(func(*liveRunGroup) bool {
		return true
	})
}

func (c *liveRunCoordinator) interruptMatchingStep(snapshot *RunSnapshot) (bool, map[runtimeids.QueueItemID]struct{}, bool) {
	if snapshot == nil {
		return false, nil, false
	}
	stepID := mustStepID(snapshot.StepID)
	return c.interruptWhere(func(group *liveRunGroup) bool {
		return group.stepID == stepID
	})
}

func (c *liveRunCoordinator) interruptWhere(matches func(*liveRunGroup) bool) (bool, map[runtimeids.QueueItemID]struct{}, bool) {
	c.mu.Lock()
	group := c.current
	if group == nil || !matches(group) {
		c.mu.Unlock()
		return false, nil, false
	}
	goalLoop := group.goalLoop || group.goalLoopHolding
	ids := group.queueItemIDs()
	c.markStoppedQueueItemsLocked(ids)
	for id := range group.publishingItems {
		delete(ids, id)
		if c.stoppedPublishingQueueItems == nil {
			c.stoppedPublishingQueueItems = make(map[runtimeids.QueueItemID]struct{})
		}
		c.stoppedPublishingQueueItems[id] = struct{}{}
	}
	group.status = RunStatusInterrupted
	group.err = context.Canceled
	group.resultKind = LiveRunResultNoFinalAnswer
	group.resultKindSet = true
	group.noFinalReason = LiveRunNoFinalAnswerReasonUnknown
	group.finishedAt = time.Now().UTC()
	group.taggedQueueItems = nil
	group.reservations = 0
	c.finishCurrentLocked()
	done := group.done
	c.mu.Unlock()
	close(done)
	c.publishCompleted(liveRunResultForGroup(group))
	return true, ids, goalLoop
}

func (c *liveRunCoordinator) markStoppedQueueItemsLocked(ids map[runtimeids.QueueItemID]struct{}) {
	if len(ids) == 0 {
		return
	}
	if c.stoppedQueueItems == nil {
		c.stoppedQueueItems = make(map[runtimeids.QueueItemID]struct{}, len(ids))
	}
	for id := range ids {
		c.stoppedQueueItems[id] = struct{}{}
	}
}

func (c *liveRunCoordinator) captureWait(ctx context.Context) (*LiveRunWaitHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	group := c.current
	if group == nil {
		c.mu.Unlock()
		return nil, ErrNoActiveLiveRun
	}
	c.mu.Unlock()
	return c.captureGroupWait(ctx, group), nil
}

func (c *liveRunCoordinator) captureGroupWait(ctx context.Context, group *liveRunGroup) *LiveRunWaitHandle {
	c.mu.Lock()
	defer c.mu.Unlock()
	group.waiters++
	return &LiveRunWaitHandle{coordinator: c, group: group, done: group.done, ctx: ctx}
}

func (h *LiveRunWaitHandle) Wait() (LiveRunResult, error) {
	if h == nil || h.coordinator == nil || h.group == nil || h.done == nil {
		return LiveRunResult{}, ErrNoActiveLiveRun
	}
	if h.cancel != nil {
		defer h.cancel()
	}
	ctx := h.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-h.done:
	case <-ctx.Done():
		h.coordinator.mu.Lock()
		if h.group.waiters > 0 {
			h.group.waiters--
		}
		h.coordinator.mu.Unlock()
		return LiveRunResult{}, ctx.Err()
	}

	h.coordinator.mu.Lock()
	defer h.coordinator.mu.Unlock()
	if h.group.waiters > 0 {
		h.group.waiters--
	}
	return LiveRunResult{
		GroupID:          h.group.id,
		StepID:           h.group.stepID,
		Status:           h.group.status,
		WorkPerformed:    h.group.workPerformed,
		ResultKind:       h.group.resultKind,
		NoFinalReason:    h.group.noFinalReason,
		AssistantMessage: h.group.assistantMessage,
		Error:            h.group.err,
		StartedAt:        h.group.startedAt,
		FinishedAt:       h.group.finishedAt,
	}, liveRunResultError(h.group)
}

func liveRunResultForGroup(group *liveRunGroup) LiveRunResult {
	return LiveRunResult{
		GroupID:          group.id,
		StepID:           group.stepID,
		Status:           group.status,
		WorkPerformed:    group.workPerformed,
		ResultKind:       group.resultKind,
		NoFinalReason:    group.noFinalReason,
		AssistantMessage: group.assistantMessage,
		Error:            group.err,
		StartedAt:        group.startedAt,
		FinishedAt:       group.finishedAt,
	}
}

func (c *liveRunCoordinator) publishCompleted(result LiveRunResult) {
	if c.onCompleted != nil {
		c.onCompleted(result)
	}
}

func liveRunNoFinalAnswerReason(kind ActiveKind) LiveRunNoFinalAnswerReason {
	switch kind {
	case ActiveKindGoalLoop:
		return LiveRunNoFinalAnswerReasonGoalLoop
	case ActiveKindUserShell:
		return LiveRunNoFinalAnswerReasonUserShell
	case ActiveKindWorkflowTurn:
		return LiveRunNoFinalAnswerReasonWorkflow
	case ActiveKindBackground:
		return LiveRunNoFinalAnswerReasonBackground
	default:
		return LiveRunNoFinalAnswerReasonUnknown
	}
}

func mustStepID(raw string) runtimeids.StepID {
	id, err := runtimeids.ParseStepID(raw)
	if err != nil {
		panic(fmt.Sprintf("runtime generated invalid step id %q: %v", raw, err))
	}
	return id
}

func mustQueueItemID(raw string) runtimeids.QueueItemID {
	id, err := runtimeids.ParseQueueItemID(raw)
	if err != nil {
		panic(fmt.Sprintf("runtime generated invalid queue item id %q: %v", raw, err))
	}
	return id
}

func typedQueueItemIDSet(ids map[string]struct{}) map[runtimeids.QueueItemID]struct{} {
	if len(ids) == 0 {
		return nil
	}
	typed := make(map[runtimeids.QueueItemID]struct{}, len(ids))
	for raw := range ids {
		typed[mustQueueItemID(raw)] = struct{}{}
	}
	return typed
}

func stringQueueItemIDSet(ids map[runtimeids.QueueItemID]struct{}) map[string]struct{} {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(ids))
	for id := range ids {
		out[id.String()] = struct{}{}
	}
	return out
}

func liveRunResultError(group *liveRunGroup) error {
	if group.err != nil {
		return group.err
	}
	if group.resultKind == LiveRunResultNoFinalAnswer {
		return ErrLiveRunNoFinalAnswer
	}
	return nil
}
