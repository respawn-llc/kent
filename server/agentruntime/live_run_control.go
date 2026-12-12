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
	done   chan struct{}
	result LiveRunResult // Set once before done closes.
}

type liveRunCoordinator struct {
	mu                          sync.Mutex
	current                     *liveRunGroup
	stoppedPublishingQueueItems map[runtimeids.QueueItemID]struct{}
	onCompleted                 func(LiveRunResult)
	readinessChanged            chan struct{}
}

type liveRunGroup struct {
	supervisorTriggered bool
	id                  runtimeids.LiveRunGroupID
	step                RunSnapshot
	stepToolStarts      liveStepToolStartCount
	workPerformed       bool
	reply               *llm.Message
	goalAnswer          *llm.Message
	err                 error
	startedAt           time.Time
	outcome             *LiveRunWaitHandle
	reservations        int
	taggedQueueItems    map[runtimeids.QueueItemID]runtimeinput.PendingWorkLane
	publishingItems     map[runtimeids.QueueItemID]struct{}
	goalLoopHolding     bool
}

func newLiveRunCoordinator(onCompleted func(LiveRunResult)) *liveRunCoordinator {
	return &liveRunCoordinator{readinessChanged: make(chan struct{}), onCompleted: onCompleted}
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
	return e.liveRun.hasActive()
}

func (e *Engine) CaptureActiveRunResult() (*LiveRunWaitHandle, error) {
	if e == nil {
		return nil, ErrNoActiveLiveRun
	}
	e.liveRun.mu.Lock()
	defer e.liveRun.mu.Unlock()
	if e.liveRun.current == nil {
		return nil, ErrNoActiveLiveRun
	}
	return e.liveRun.current.outcome, nil
}

func (e *Engine) TryInterruptActiveRun() (bool, error) {
	if e == nil {
		return false, nil
	}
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
				orphaned = group.step.Status == RunStatusRunning && !group.hasPendingContinuation()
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

func (e *Engine) QueueUserMessageForActiveRun(ctx context.Context, id string, text string, accept CommandAcceptance) (QueuedUserMessage, *LiveRunWaitHandle, bool, error) {
	return e.queueMessageForActiveRun(ctx, id, llm.Message{Role: llm.RoleUser, Content: textutil.Value(text)}, textutil.Value(text), accept)
}

func (e *Engine) QueueAgentSteerForActiveRun(ctx context.Context, id string, steer AgentSteer, accept CommandAcceptance) (QueuedUserMessage, *LiveRunWaitHandle, bool, error) {
	return e.queueMessageForActiveRun(ctx, id, steer.Message(), steer.initialPrompt, accept)
}

func (e *Engine) queueMessageForActiveRun(ctx context.Context, id string, message llm.Message, namingTask *string, accept CommandAcceptance) (QueuedUserMessage, *LiveRunWaitHandle, bool, error) {
	if e == nil {
		return QueuedUserMessage{}, nil, false, ErrNoActiveLiveRun
	}
	if e.closed.Load() {
		return QueuedUserMessage{}, nil, false, ErrEngineClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return QueuedUserMessage{}, nil, false, err
	}
	if message.Content == nil || strings.TrimSpace(*message.Content) == "" {
		return QueuedUserMessage{}, nil, false, errors.New("empty message")
	}
	if err := e.requirePendingWorkCapacity(); err != nil {
		return QueuedUserMessage{}, nil, false, err
	}
	group, err := e.liveRun.beginAdmission()
	if err != nil {
		return QueuedUserMessage{}, nil, false, err
	}
	committed := false
	defer func() {
		if !committed {
			e.liveRun.rollbackAdmission(group)
		}
	}()
	if err := context.Cause(ctx); err != nil {
		return QueuedUserMessage{}, nil, false, err
	}
	item := QueuedUserMessage{
		ID:                    id,
		Message:               &message,
		CanonicalPresentation: *message.Content,
	}
	accepted, err := runCommandAcceptance(accept, func() (bool, error) {
		if err := context.Cause(ctx); err != nil {
			return false, err
		}
		finalized, admissionErr := e.liveRun.finishAdmission(group, mustQueueItemID(item.ID))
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
		return QueuedUserMessage{}, nil, false, err
	}
	return item, group.outcome, true, nil
}

func (e *Engine) finishLiveRunStep(snapshot *RunSnapshot, err error) func() {
	if e == nil || snapshot == nil {
		return nil
	}
	stoppedQueueItems, publish := e.liveRun.finishStep(snapshot, err, e.shouldHoldLiveRunForGoalLoopContinuation(snapshot))
	e.failStoppedLiveRunQueueItems(stoppedQueueItems)
	return publish
}

func (e *Engine) recordLiveRunAssistantFinalAnswer(stepID string, message llm.Message) {
	c := e.liveRun
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || c.current.step.StepID != stepID {
		return
	}
	if c.current.step.ActiveKind == ActiveKindGoalLoop {
		c.current.goalAnswer = &message
	} else {
		c.current.reply = &message
	}
}

func (c *liveRunCoordinator) stepAnswer(stepID string) *llm.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || c.current.step.StepID != stepID {
		return nil
	}
	if c.current.step.ActiveKind == ActiveKindGoalLoop {
		return c.current.goalAnswer
	}
	return c.current.reply
}

func (e *Engine) completeQueuedUserMessages(ids map[string]struct{}) {
	if e == nil || len(ids) == 0 {
		return
	}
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
	if c.current == nil {
		c.current = &liveRunGroup{
			id:        runtimeids.NewLiveRunGroupID(),
			startedAt: snapshot.StartedAt,
			outcome:   &LiveRunWaitHandle{done: make(chan struct{})},
		}
	}
	group := c.current
	group.step = *snapshot
	group.stepToolStarts = liveStepToolStartsNone
	group.err = nil
	group.goalAnswer = nil
	// A Goal turn has its own output and retains the initiating reply.
	if snapshot.ActiveKind != ActiveKindGoalLoop {
		group.reply = nil
	}
	c.signalReadinessChangedLocked()
}

func (c *liveRunCoordinator) finishStep(snapshot *RunSnapshot, err error, holdGoalLoop bool) (map[runtimeids.QueueItemID]struct{}, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	group := c.current
	if group == nil {
		c.signalReadinessChangedLocked()
		return nil, nil
	}
	group.step = *snapshot
	group.err = err
	group.goalLoopHolding = holdGoalLoop
	group.workPerformed = group.workPerformed || group.stepToolStarts == liveStepToolStartsMultiple
	var stopped map[runtimeids.QueueItemID]struct{}
	if snapshot.Status == RunStatusFailed || snapshot.Status == RunStatusInterrupted {
		stopped = c.stopQueueItemsLocked(group)
	}
	return stopped, c.sealLocked()
}

// Seal before waking observers. The Step owner publishes after scheduling
// successor work; other callers publish as soon as they release the lock.
func (c *liveRunCoordinator) sealLocked() func() {
	group := c.current
	if group == nil || group.step.Status == RunStatusRunning ||
		(group.step.Status == RunStatusCompleted && group.hasPendingContinuation()) {
		return nil
	}
	result := LiveRunResult{
		GroupID:       group.id,
		StepID:        mustStepID(group.step.StepID),
		Status:        group.step.Status,
		WorkPerformed: group.workPerformed,
		ResultKind:    LiveRunResultNoFinalAnswer,
		NoFinalReason: liveRunNoFinalAnswerReason(group.step.ActiveKind),
		Error:         group.err,
		StartedAt:     group.startedAt,
		FinishedAt:    group.step.FinishedAt,
	}
	if group.reply != nil {
		result.ResultKind = LiveRunResultAssistantFinalAnswer
		result.AssistantMessage = *group.reply
		result.NoFinalReason = LiveRunNoFinalAnswerReasonUnknown
	}
	c.current = nil
	c.signalReadinessChangedLocked()
	group.outcome.result = result
	close(group.outcome.done)
	return func() { c.onCompleted(result) }
}

func (c *liveRunCoordinator) settleAndUnlock() {
	publish := c.sealLocked()
	c.mu.Unlock()
	if publish != nil {
		publish()
	}
}

func (c *liveRunCoordinator) finishGoalLoop() {
	c.mu.Lock()
	defer c.settleAndUnlock()
	if c.current != nil {
		c.current.goalLoopHolding = false
	}
}

func (c *liveRunCoordinator) recordToolStart(stepID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil || c.current.step.StepID != stepID {
		return
	}
	if c.current.stepToolStarts < liveStepToolStartsMultiple {
		c.current.stepToolStarts++
	}
}

func (c *liveRunCoordinator) beginAdmission() (*liveRunGroup, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil {
		return nil, &LiveRunAdmissionUnavailable{Ready: c.readinessChanged}
	}
	c.current.reservations++
	return c.current, nil
}

func (c *liveRunCoordinator) finishAdmission(group *liveRunGroup, queueItemID runtimeids.QueueItemID) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != group {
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
	if c.current == nil {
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

func (c *liveRunCoordinator) rollbackAdmission(group *liveRunGroup) {
	c.mu.Lock()
	defer c.settleAndUnlock()
	if c.current == group {
		group.reservations--
	}
}

func (c *liveRunCoordinator) completeQueueItems(ids map[runtimeids.QueueItemID]struct{}) {
	c.mu.Lock()
	defer c.settleAndUnlock()
	if c.current != nil {
		for id := range ids {
			delete(c.current.taggedQueueItems, id)
			delete(c.current.publishingItems, id)
		}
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
	return c.interruptWhere(func(group *liveRunGroup) bool {
		return group.step.StepID == snapshot.StepID
	})
}

func (c *liveRunCoordinator) interruptWhere(matches func(*liveRunGroup) bool) (bool, map[runtimeids.QueueItemID]struct{}, bool) {
	c.mu.Lock()
	group := c.current
	if group == nil || !matches(group) {
		c.mu.Unlock()
		return false, nil, false
	}
	defer c.settleAndUnlock()
	goalLoop := group.step.ActiveKind == ActiveKindGoalLoop || group.goalLoopHolding
	group.step.Status = RunStatusInterrupted
	group.step.FinishedAt = time.Now().UTC()
	group.err = context.Canceled
	group.reply = nil
	return true, c.stopQueueItemsLocked(group), goalLoop
}

func (c *liveRunCoordinator) stopQueueItemsLocked(group *liveRunGroup) map[runtimeids.QueueItemID]struct{} {
	if len(group.taggedQueueItems) == 0 {
		return nil
	}
	ids := make(map[runtimeids.QueueItemID]struct{}, len(group.taggedQueueItems))
	for id := range group.taggedQueueItems {
		if _, publishing := group.publishingItems[id]; publishing {
			if c.stoppedPublishingQueueItems == nil {
				c.stoppedPublishingQueueItems = make(map[runtimeids.QueueItemID]struct{})
			}
			c.stoppedPublishingQueueItems[id] = struct{}{}
		} else {
			ids[id] = struct{}{}
		}
	}
	return ids
}

func (h *LiveRunWaitHandle) Done() <-chan struct{} { return h.done }

func (h *LiveRunWaitHandle) Wait(ctx context.Context) (LiveRunResult, error) {
	if h == nil || h.done == nil {
		return LiveRunResult{}, ErrNoActiveLiveRun
	}
	select {
	case <-h.done:
		if h.result.Error == nil && h.result.ResultKind == LiveRunResultNoFinalAnswer {
			return h.result, ErrLiveRunNoFinalAnswer
		}
		return h.result, h.result.Error
	case <-ctx.Done():
		return LiveRunResult{}, ctx.Err()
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
