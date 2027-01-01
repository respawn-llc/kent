package workflowexecution

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowruntime"
)

const (
	explicitAdmissionConcurrency                                               = 8
	reasonCurrentNodeRuntimeStartFailed workflow.CurrentNodeInterruptionReason = "workflow_runtime_start_failed"
)

type CurrentNodeAutomaticInterruptionPersistencePanic struct {
	Operation           string
	Reference           workflow.CurrentNodeReference
	ExpectedScheduling  workflow.CurrentNodeSchedulingState
	OriginalFailure     error
	InterruptionFailure error
}

func (p *CurrentNodeAutomaticInterruptionPersistencePanic) Error() string {
	if p == nil {
		return "automatic Current Node interruption persistence failed"
	}
	return fmt.Sprintf(
		"automatic Current Node interruption persistence failed operation=%q task_id=%q current_node=%v expected_scheduling=%q original_failure=%v interruption_failure=%v",
		p.Operation,
		p.Reference.TaskID,
		p.Reference,
		p.ExpectedScheduling,
		p.OriginalFailure,
		p.InterruptionFailure,
	)
}

func (*CurrentNodeAutomaticInterruptionPersistencePanic) ProcessFatalPanic() {}

type currentNodeAdmissionPolicy uint8

const (
	currentNodeAdmissionExplicitOverride currentNodeAdmissionPolicy = iota
	currentNodeAdmissionAutomatic
)

type currentNodeAdmissionStage uint8

const (
	currentNodeAdmissionAssigning currentNodeAdmissionStage = iota
	currentNodeAdmissionQueued
	currentNodeAdmissionPreparing
	currentNodeAdmissionStarting
)

// The controller owns the admission until the worker exits or the published
// Exact Execution Scope commits a transition.
type currentNodeAdmission struct {
	key                workflow.CurrentNodeReferenceKey
	reference          workflow.CurrentNodeReference
	nodeKind           workflow.NodeKind
	taskPromptDelivery workflowruntime.TaskPromptDelivery
	assignment         CurrentNodeAssignment
	policy             currentNodeAdmissionPolicy
	completion         *currentNodeAdmissionCompletion
	scheduling         workflow.CurrentNodeSchedulingState
	stage              currentNodeAdmissionStage
	automaticEntry     *currentNodeAutomaticQueueEntry
	releaseCapacity    func()
	predecessor        sessionruntime.ExecutionHandle
}

type currentNodeAdmissionCompletion struct {
	once   sync.Once
	done   chan struct{}
	handle sessionruntime.ExecutionHandle
	err    error
}

func newCurrentNodeAdmissionCompletion() *currentNodeAdmissionCompletion {
	return &currentNodeAdmissionCompletion{done: make(chan struct{})}
}

func (c *currentNodeAdmissionCompletion) resolve(handle sessionruntime.ExecutionHandle, err error) {
	if c == nil {
		return
	}
	c.once.Do(func() {
		c.handle = handle
		c.err = err
		close(c.done)
	})
}

func (c *currentNodeAdmissionCompletion) wait(
	ctx context.Context,
) (sessionruntime.ExecutionHandle, error) {
	if c == nil {
		return nil, errors.New("current node admission completion is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-c.done:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	if c.err != nil {
		return nil, c.err
	}
	if c.handle == nil {
		return nil, errors.New("current node admission completed without an execution")
	}
	return c.handle, nil
}

type TaskStartPreparationError struct {
	cause  error
	detail workflow.CurrentNodeInterruptionDetail
}

func NewTaskStartPreparationError(
	cause error,
	detail workflow.CurrentNodeInterruptionDetail,
) *TaskStartPreparationError {
	if cause == nil {
		panic("task start preparation error requires a cause")
	}
	return &TaskStartPreparationError{cause: cause, detail: detail}
}

func (e *TaskStartPreparationError) Error() string {
	return e.cause.Error()
}

func (e *TaskStartPreparationError) Unwrap() error {
	return e.cause
}

func (e *TaskStartPreparationError) InterruptionDetail() workflow.CurrentNodeInterruptionDetail {
	return e.detail
}

func (c *CurrentNodeController) admit(
	ctx context.Context,
	admission *currentNodeAdmission,
) (sessionruntime.ExecutionHandle, bool, error) {
	release := admission.releaseCapacity
	defer func() {
		if release != nil {
			release()
		}
	}()
	// The committed transition can deliver the assignment before the source
	// execution releases the reused Session.
	if admission.predecessor != nil {
		if err := admission.predecessor.Close(ctx); err != nil {
			return nil, false, err
		}
	}
	var script CurrentNodeScriptPublication
	var agent AgentStart
	var err error
	if admission.nodeKind == workflow.NodeKindScript {
		script, err = c.runner.PrepareScriptPublication(ctx, admission.reference, c)
		if err != nil {
			return nil, false, err
		}
		if script == nil {
			return nil, false, errors.New("Script publication preparation returned no publication")
		}
		defer script.Cancel()
	} else {
		agent, err = admission.assignment(ctx)
		if err != nil {
			return nil, false, err
		}
	}
	var handle sessionruntime.ExecutionHandle
	var launch func()
	admitted := false
	err = c.runTaskMutation(ctx, admission.reference.TaskID, func(ctx context.Context) error {
		if err := c.beginAdmissionStartup(admission); err != nil {
			return err
		}
		commit := func() error {
			if admission.scheduling == workflow.CurrentNodeSchedulingAdmitted {
				admitted = true
				return nil
			}
			receipt, err := c.store.AdmitCurrentNode(context.WithoutCancel(ctx), admission.reference)
			admitted = receipt.Committed
			return classifyCurrentNodeAdmission(receipt, err)
		}
		if script == nil {
			return commit()
		}
		var publishErr error
		handle, launch, publishErr = script.Publish(ctx, commit)
		return publishErr
	})
	if err != nil {
		return nil, admitted, err
	}
	if script != nil {
		launch()
	} else {
		handle, err = agent(ctx, admission.taskPromptDelivery, release, c)
		if err != nil {
			return nil, admitted, err
		}
	}
	if handle == nil {
		return nil, admitted, errors.New("Current Node start returned no execution")
	}
	release = nil // The live execution now releases its reservation on retirement.
	scopeRef, ok := handle.Scope().Workflow()
	if !ok || !scopeRef.CurrentNode.Equal(admission.reference) {
		return nil, admitted, errors.New("Current Node start returned a mismatched Workflow scope")
	}
	return handle, admitted, nil
}

func (c *CurrentNodeController) beginAdmissionStartup(admission *currentNodeAdmission) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureTaskAvailableLocked(admission.reference.TaskID); err != nil {
		return err
	}
	if c.admissions[admission.key] != admission || admission.stage != currentNodeAdmissionPreparing {
		return sessionruntime.ErrExecutionNoLongerLive
	}
	admission.stage = currentNodeAdmissionStarting
	return nil
}

func classifyCurrentNodeAdmission(receipt session.CommitReceipt, err error) error {
	if receipt.Committed {
		return nil
	}
	if err == nil {
		panic("Current Node admission returned neither a commit nor an error")
	}
	if errors.Is(err, session.ErrMutationDefinitelyUncommitted) {
		return err
	}
	panic(fmt.Sprintf("Current Node admission commit certainty is indeterminate: %v", err))
}

func (c *CurrentNodeController) failAssignments(ctx context.Context, admissions []*currentNodeAdmission, cause error) error {
	var interrupted []workflow.CurrentNodeReference
	err := c.runTaskMutation(ctx, admissions[0].reference.TaskID, func(ctx context.Context) error {
		starts := make([]*currentNodeAdmission, 0, len(admissions))
		c.mu.Lock()
		for _, admission := range admissions {
			if c.admissions[admission.key] != admission || admission.stage != currentNodeAdmissionAssigning {
				continue
			}
			delete(c.admissions, admission.key)
			admission.completion.resolve(nil, cause)
			starts = append(starts, admission)
		}
		c.mu.Unlock()
		var err error
		interrupted, err = c.interruptCurrentNodeStartFailures(ctx, starts, false, cause)
		return err
	})
	return errors.Join(cause, err, c.publishCurrentNodeInterruptions(ctx, interrupted, reasonCurrentNodeRuntimeStartFailed))
}

func (c *CurrentNodeController) enqueueAutomaticStart(admission *currentNodeAdmission) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing || c.admissions[admission.key] != admission || admission.stage != currentNodeAdmissionAssigning {
		return
	}
	admission.stage = currentNodeAdmissionQueued
	c.automaticQueue.append(admission)
	c.wakeAdmissionWorker()
}

func (c *CurrentNodeController) wakeAdmissionWorker() {
	select {
	case c.workerWake <- struct{}{}:
	default:
	}
}

func (c *CurrentNodeController) runAdmissions() {
	defer c.workerWG.Done()
	for {
		select {
		case <-c.workerContext.Done():
			return
		case <-c.workerWake:
		}
		for {
			admission := c.takeAdmission()
			if admission == nil {
				break
			}
			go c.runAdmission(admission)
		}
	}
}

func (c *CurrentNodeController) runAdmission(admission *currentNodeAdmission) {
	defer c.admissionWG.Done()
	var (
		handle   sessionruntime.ExecutionHandle
		admitted bool
		err      error
	)
	defer func() {
		admission.completion.resolve(handle, err)
	}()
	defer c.finishAdmissionWorker(admission)
	handle, admitted, err = c.admit(c.workerContext, admission)
	if err != nil {
		c.mu.Lock()
		interrupted := c.interrupts.currentNodeFenced(admission.key)
		c.mu.Unlock()
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, ErrTaskExecutionNotQuiescent) ||
			interrupted {
			return
		}
		if diagnostic := c.handleAdmissionFailure(admission, admitted, err); diagnostic != nil {
			slog.ErrorContext(c.workerContext, "publish committed Workflow Current Node interruption", "error", diagnostic)
			err = errors.Join(err, diagnostic)
		}
	}
}

func (c *CurrentNodeController) takeAdmission() *currentNodeAdmission {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return nil
	}
	var admission *currentNodeAdmission
	if len(c.explicitQueue) != 0 && c.explicitInFlight < explicitAdmissionConcurrency {
		admission = c.explicitQueue[0]
		c.explicitQueue[0] = nil
		c.explicitQueue = c.explicitQueue[1:]
		c.explicitInFlight++
	} else {
		agentAvailable := c.agentCapacityActive < c.agentConcurrency
		entry := c.automaticQueue.selectEntry(c.lastAutomaticTask, agentAvailable)
		if entry == nil {
			return nil
		}
		admission = c.automaticQueue.remove(entry)
		admission.taskPromptDelivery = workflowruntime.TaskPromptDeliveryResume
		if admission.nodeKind == workflow.NodeKindAgent {
			c.agentCapacityActive++
			admission.releaseCapacity = c.releaseAgentCapacity
		}
		taskID := admission.reference.TaskID
		c.lastAutomaticTask = &taskID
	}
	admission.stage = currentNodeAdmissionPreparing
	c.admissionWG.Add(1)
	return admission
}

func (c *CurrentNodeController) releaseAgentCapacity() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.agentCapacityActive <= 0 {
		panic("automatic Agent capacity released without an active reservation, gate, or live scope")
	}
	c.agentCapacityActive--
	if !c.closed && !c.closing {
		c.wakeAdmissionWorker()
	}
}

func (c *CurrentNodeController) finishAdmissionWorker(admission *currentNodeAdmission) {
	c.mu.Lock()
	if admission.stage == currentNodeAdmissionQueued {
		c.mu.Unlock()
		panic("queued current node admission reached worker completion")
	}
	if c.admissions[admission.key] == admission {
		delete(c.admissions, admission.key)
	}
	if admission.policy == currentNodeAdmissionExplicitOverride {
		c.explicitInFlight--
	}
	closed := c.closed
	c.mu.Unlock()
	if !closed {
		c.wakeAdmissionWorker()
	}
}

func (c *CurrentNodeController) handleAdmissionFailure(start *currentNodeAdmission, admitted bool, cause error) error {
	c.mu.Lock()
	closed := c.closed || c.closing
	c.mu.Unlock()
	if closed {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), interruptCleanupTimeout)
	defer cancel()
	diagnostic, err := c.recoverCurrentNodeStartFailures(cleanupCtx, start.reference.TaskID, []*currentNodeAdmission{start}, admitted, cause)
	if err == nil {
		return diagnostic
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return diagnostic
	}
	c.workerErr = errors.Join(c.workerErr, cause, err)
	c.mu.Unlock()
	return diagnostic
}

func (c *CurrentNodeController) recoverCurrentNodeStartFailures(
	ctx context.Context,
	taskID runtimeids.TaskID,
	starts []*currentNodeAdmission,
	admitted bool,
	cause error,
) (diagnostic error, persistenceErr error) {
	interrupted, persistenceErr := runCurrentNodeTaskMutation(ctx, c, taskID, func(ctx context.Context) ([]workflow.CurrentNodeReference, error) {
		return c.interruptCurrentNodeStartFailures(ctx, starts, admitted, cause)
	})
	return c.publishCurrentNodeInterruptions(ctx, interrupted, reasonCurrentNodeRuntimeStartFailed), persistenceErr
}

func (c *CurrentNodeController) interruptCurrentNodeStartFailures(
	ctx context.Context,
	starts []*currentNodeAdmission,
	admitted bool,
	cause error,
) ([]workflow.CurrentNodeReference, error) {
	interrupt := c.store.InterruptCurrentNode
	if admitted {
		interrupt = c.store.InterruptAdmittedCurrentNode
	}
	detail := workflow.CurrentNodeInterruptionDetail{
		Code:   string(reasonCurrentNodeRuntimeStartFailed),
		Fields: map[string]string{"error": cause.Error()},
	}
	var preparationErr *TaskStartPreparationError
	if errors.As(cause, &preparationErr) {
		detail = preparationErr.InterruptionDetail()
	}
	return interruptCurrentNodes(ctx, starts,
		func(start *currentNodeAdmission) workflow.CurrentNodeReference { return start.reference },
		func(ctx context.Context, reference workflow.CurrentNodeReference) error {
			return interrupt(ctx, reference, reasonCurrentNodeRuntimeStartFailed, detail)
		},
		func(start *currentNodeAdmission, err error) {
			if start.policy == currentNodeAdmissionExplicitOverride {
				return
			}
			operation := "ready_start"
			expectedScheduling := workflow.CurrentNodeSchedulingReady
			if admitted {
				operation = "admitted_start"
				expectedScheduling = workflow.CurrentNodeSchedulingAdmitted
			}
			panicCurrentNodeAutomaticInterruptionPersistence(operation, start, expectedScheduling, cause, err)
		},
	)
}

func panicCurrentNodeAutomaticInterruptionPersistence(
	operation string,
	start *currentNodeAdmission,
	expectedScheduling workflow.CurrentNodeSchedulingState,
	originalFailure error,
	interruptionFailure error,
) {
	panic(&CurrentNodeAutomaticInterruptionPersistencePanic{
		Operation:           operation,
		Reference:           start.reference,
		ExpectedScheduling:  expectedScheduling,
		OriginalFailure:     originalFailure,
		InterruptionFailure: interruptionFailure,
	})
}
