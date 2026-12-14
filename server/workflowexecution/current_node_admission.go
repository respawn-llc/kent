package workflowexecution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	currentNodeAdmissionAutomaticAgent
	currentNodeAdmissionAutomaticScript
)

func (p currentNodeAdmissionPolicy) isAutomatic() bool {
	return p == currentNodeAdmissionAutomaticAgent || p == currentNodeAdmissionAutomaticScript
}

func (p currentNodeAdmissionPolicy) countsAgentCapacity() bool {
	return p == currentNodeAdmissionAutomaticAgent
}

func (p currentNodeAdmissionPolicy) nodeKind() workflow.NodeKind {
	switch p {
	case currentNodeAdmissionAutomaticAgent:
		return workflow.NodeKindAgent
	case currentNodeAdmissionAutomaticScript:
		return workflow.NodeKindScript
	default:
		panic(fmt.Sprintf("admission policy %d has no executable Node kind", p))
	}
}

type currentNodeAgentCapacityOwner uint8

const (
	currentNodeAgentCapacityReservation currentNodeAgentCapacityOwner = iota
	currentNodeAgentCapacityLive
	currentNodeAgentCapacityReleased
)

type currentNodeAgentCapacityLease struct {
	owner currentNodeAgentCapacityOwner
}

type currentNodeQueuedStart struct {
	reference          workflow.CurrentNodeReference
	nodeKind           workflow.NodeKind
	taskPromptDelivery workflowruntime.TaskPromptDelivery
	assignmentSteer    CurrentNodeAssignmentSteer
	policy             currentNodeAdmissionPolicy
	completion         *currentNodeAdmissionCompletion
	agentCapacityLease *currentNodeAgentCapacityLease
	scheduling         workflow.CurrentNodeSchedulingState
}

type currentNodeAdmissionStage uint8

const (
	currentNodeAdmissionQueued currentNodeAdmissionStage = iota
	currentNodeAdmissionPreparing
	currentNodeAdmissionStarting
)

// The controller owns the admission until the worker exits or the published
// Exact Execution Scope commits a transition.
type currentNodeAdmission struct {
	key            workflow.CurrentNodeReferenceKey
	start          currentNodeQueuedStart
	stage          currentNodeAdmissionStage
	automaticEntry *currentNodeAutomaticQueueEntry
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

type currentNodeAdmissionError struct {
	cause    error
	admitted bool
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

func resolvedCurrentNodeAssignmentSteer(ctx context.Context, steer CurrentNodeAssignmentSteer) (CurrentNodeAssignmentSteer, error) {
	if steer == nil {
		return nil, nil
	}
	receipt, err := steer.Wait(ctx)
	if err != nil {
		return nil, err
	}
	if !receipt.Committed {
		return nil, errors.New("current node assignment was not committed")
	}
	return steer, nil
}

func prepareCurrentNodeAssignmentSteer(
	ctx context.Context,
	steer CurrentNodeAssignmentSteer,
) (CurrentNodeAssignmentSteer, error) {
	if steer == nil {
		return nil, nil
	}
	preparation, ok := steer.(CurrentNodeAssignmentPreparation)
	if !ok {
		return steer, nil
	}
	if err := preparation.Prepare(ctx); err != nil {
		return nil, err
	}
	return steer, nil
}

func (e currentNodeAdmissionError) Error() string {
	return e.cause.Error()
}

func (e currentNodeAdmissionError) Unwrap() error {
	return e.cause
}

func (c *CurrentNodeController) admit(
	ctx context.Context,
	admission *currentNodeAdmission,
) (sessionruntime.ExecutionHandle, error) {
	start := admission.start
	defer c.releasePreparingAgentCapacity(admission)
	reference := start.reference
	scriptPublication, err := c.runner.PrepareScriptPublication(ctx, reference, c)
	if err != nil {
		return nil, err
	}
	if scriptPublication != nil {
		return c.admitPreparedScript(ctx, admission, scriptPublication)
	}
	if start.nodeKind == workflow.NodeKindScript {
		return nil, errors.New("Script publication preparation returned no publication")
	}
	if start.assignmentSteer == nil &&
		(start.taskPromptDelivery == workflowruntime.TaskPromptDeliveryAssignment ||
			start.policy.isAutomatic()) {
		return nil, errors.New("Agent admission requires its committed startup preparation")
	}
	start.assignmentSteer, err = prepareCurrentNodeAssignmentSteer(ctx, start.assignmentSteer)
	if err != nil {
		return nil, err
	}
	assignmentSteer, err := resolvedCurrentNodeAssignmentSteer(ctx, start.assignmentSteer)
	if err != nil {
		return nil, err
	}
	return c.admitAgent(ctx, admission, assignmentSteer)
}

func (c *CurrentNodeController) admitPreparedScript(
	ctx context.Context,
	admission *currentNodeAdmission,
	publication CurrentNodeScriptPublication,
) (sessionruntime.ExecutionHandle, error) {
	defer publication.Cancel()
	start := admission.start
	var handle sessionruntime.ExecutionHandle
	var launch func()
	err := c.runTaskMutation(ctx, start.reference.TaskID, func(ctx context.Context) error {
		if err := c.beginAdmissionStartup(admission, workflow.NodeKindScript); err != nil {
			return err
		}
		var publishErr error
		admitted := false
		handle, launch, publishErr = publication.Publish(ctx, func() error {
			if start.scheduling == workflow.CurrentNodeSchedulingAdmitted {
				admitted = true
				return nil
			}
			receipt, err := c.store.AdmitCurrentNode(context.WithoutCancel(ctx), start.reference)
			admitted = receipt.Committed
			if admissionErr := classifyCurrentNodeAdmission(receipt, err); admissionErr != nil {
				return admissionErr
			}
			return nil
		})
		if publishErr != nil {
			return currentNodeAdmissionError{cause: publishErr, admitted: admitted}
		}
		return nil
	})
	if err != nil {
		var admissionErr currentNodeAdmissionError
		if errors.As(err, &admissionErr) {
			return nil, admissionErr
		}
		return nil, currentNodeAdmissionError{cause: err}
	}
	launch()
	scope := handle.Scope()
	scopeRef, ok := scope.Workflow()
	if !ok || !scopeRef.CurrentNode.Equal(start.reference) {
		return nil, currentNodeAdmissionError{
			cause:    errors.New("detached Script publication started a mismatched Workflow scope"),
			admitted: true,
		}
	}
	return handle, nil
}

func (c *CurrentNodeController) admitAgent(
	ctx context.Context,
	admission *currentNodeAdmission,
	assignmentSteer CurrentNodeAssignmentSteer,
) (sessionruntime.ExecutionHandle, error) {
	start := admission.start
	admitted := false
	err := c.runTaskMutation(ctx, start.reference.TaskID, func(ctx context.Context) error {
		if err := c.beginAdmissionStartup(admission, workflow.NodeKindAgent); err != nil {
			return err
		}
		if start.scheduling == workflow.CurrentNodeSchedulingAdmitted {
			admitted = true
			return nil
		}
		receipt, err := c.store.AdmitCurrentNode(context.WithoutCancel(ctx), start.reference)
		admitted = receipt.Committed
		return classifyCurrentNodeAdmission(receipt, err)
	})
	if err != nil {
		c.mu.Lock()
		c.releaseAgentCapacityLocked(start.agentCapacityLease)
		c.mu.Unlock()
		return nil, currentNodeAdmissionError{cause: err, admitted: admitted}
	}
	handle, err := c.runner.StartAgentCurrentNode(
		ctx,
		start.reference,
		start.taskPromptDelivery,
		assignmentSteer,
		func() { c.releaseAgentCapacity(start.agentCapacityLease) },
		c,
	)
	if err != nil {
		c.mu.Lock()
		c.releaseAgentCapacityLocked(start.agentCapacityLease)
		c.mu.Unlock()
		return nil, currentNodeAdmissionError{cause: err, admitted: true}
	}
	if handle == nil {
		c.mu.Lock()
		c.releaseAgentCapacityLocked(start.agentCapacityLease)
		c.mu.Unlock()
		return nil, currentNodeAdmissionError{
			cause:    errors.New("Agent start returned no execution"),
			admitted: true,
		}
	}
	scope := handle.Scope()
	scopeRef, ok := scope.Workflow()
	if !ok || !scopeRef.CurrentNode.Equal(start.reference) {
		return nil, currentNodeAdmissionError{
			cause:    errors.New("Agent start returned a mismatched Workflow scope"),
			admitted: true,
		}
	}
	return handle, nil
}

func (c *CurrentNodeController) beginAdmissionStartup(admission *currentNodeAdmission, kind workflow.NodeKind) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureTaskAvailableLocked(admission.start.reference.TaskID); err != nil {
		return err
	}
	if c.admissions[admission.key] != admission || admission.stage != currentNodeAdmissionPreparing {
		return sessionruntime.ErrExecutionNoLongerLive
	}
	admission.stage = currentNodeAdmissionStarting
	if kind == workflow.NodeKindAgent {
		c.transitionAgentCapacityLocked(
			admission.start.agentCapacityLease,
			currentNodeAgentCapacityReservation,
			currentNodeAgentCapacityLive,
		)
	}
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

func (c *CurrentNodeController) steerAndWaitStarts(
	ctx context.Context,
	starts []currentNodeQueuedStart,
) ([]currentNodeQueuedStart, error) {
	for _, start := range starts {
		if start.nodeKind == workflow.NodeKindScript {
			continue
		}
		var err error
		if start.assignmentSteer == nil {
			err = errors.New("Agent startup preparation is absent")
		} else {
			_, err = prepareCurrentNodeAssignmentSteer(ctx, start.assignmentSteer)
			if err == nil {
				_, err = resolvedCurrentNodeAssignmentSteer(ctx, start.assignmentSteer)
			}
		}
		if err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptCleanupTimeout)
			recoveryErr := c.recoverCurrentNodeStartFailures(cleanupCtx, starts, false, err)
			cancel()
			return nil, errors.Join(err, recoveryErr)
		}
	}
	return starts, nil
}

func (c *CurrentNodeController) enqueueStarts(starts []currentNodeQueuedStart) {
	if len(starts) == 0 || c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	for _, start := range starts {
		if err := c.queueStartLocked(start); err != nil {
			c.workerErr = errors.Join(c.workerErr, err)
		}
	}
	c.mu.Unlock()
	c.wakeAdmissionWorker()
}

func (c *CurrentNodeController) queueExplicitStartLocked(start currentNodeQueuedStart) error {
	if start.policy != currentNodeAdmissionExplicitOverride {
		return errors.New("explicit current node start cannot be automatic")
	}
	return c.queueStartLocked(start)
}

func (c *CurrentNodeController) queueStartLocked(start currentNodeQueuedStart) error {
	key, err := start.reference.Key()
	if err != nil {
		return err
	}
	if c.admissions[key] != nil {
		return nil
	}
	if start.completion == nil {
		start.completion = newCurrentNodeAdmissionCompletion()
	}
	admission := &currentNodeAdmission{key: key, start: start, stage: currentNodeAdmissionQueued}
	c.admissions[key] = admission
	if start.policy.isAutomatic() {
		c.automaticQueue.append(admission)
	} else {
		c.explicitQueue = append(c.explicitQueue, admission)
	}
	c.wakeAdmissionWorker()
	return nil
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
	start := admission.start
	defer c.admissionWG.Done()
	defer c.finishAdmissionWorker(admission)
	var (
		handle sessionruntime.ExecutionHandle
		err    error
	)
	defer func() {
		start.completion.resolve(handle, err)
	}()
	handle, err = c.admit(c.workerContext, admission)
	if err != nil {
		c.mu.Lock()
		interrupted := c.interrupts.currentNodeFenced(admission.key)
		c.mu.Unlock()
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, ErrTaskExecutionNotQuiescent) ||
			interrupted {
			return
		}
		var failure currentNodeAdmissionError
		if !errors.As(err, &failure) {
			failure = currentNodeAdmissionError{cause: err}
		}
		c.handleAdmissionFailure(start, failure.admitted, failure.cause)
	}
}

func (c *CurrentNodeController) takeAdmission() *currentNodeAdmission {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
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
		admission.start.taskPromptDelivery = workflowruntime.TaskPromptDeliveryResume
		if admission.start.policy.countsAgentCapacity() {
			admission.start.agentCapacityLease = &currentNodeAgentCapacityLease{
				owner: currentNodeAgentCapacityReservation,
			}
			c.agentCapacityActive++
		}
		taskID := admission.start.reference.TaskID
		c.lastAutomaticTask = &taskID
	}
	admission.stage = currentNodeAdmissionPreparing
	c.admissionWG.Add(1)
	return admission
}

func (c *CurrentNodeController) transitionAgentCapacityLocked(
	lease *currentNodeAgentCapacityLease,
	from currentNodeAgentCapacityOwner,
	to currentNodeAgentCapacityOwner,
) {
	if lease == nil {
		return
	}
	if lease.owner != from {
		panic(fmt.Sprintf("automatic Agent capacity owner transition %d -> %d from %d", from, to, lease.owner))
	}
	lease.owner = to
}

func (c *CurrentNodeController) releaseAgentCapacityLocked(lease *currentNodeAgentCapacityLease) {
	if lease == nil || lease.owner == currentNodeAgentCapacityReleased {
		return
	}
	switch lease.owner {
	case currentNodeAgentCapacityReservation, currentNodeAgentCapacityLive:
		lease.owner = currentNodeAgentCapacityReleased
	default:
		panic(fmt.Sprintf("automatic Agent capacity has invalid owner %d", lease.owner))
	}
	if c.agentCapacityActive <= 0 {
		panic("automatic Agent capacity released without an active reservation, gate, or live scope")
	}
	c.agentCapacityActive--
}

func (c *CurrentNodeController) releasePreparingAgentCapacity(admission *currentNodeAdmission) {
	lease := admission.start.agentCapacityLease
	if lease == nil {
		return
	}
	c.mu.Lock()
	released := lease.owner == currentNodeAgentCapacityReservation
	if released {
		c.releaseAgentCapacityLocked(lease)
	}
	closed := c.closed
	c.mu.Unlock()
	if released && !closed {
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
	if !admission.start.policy.isAutomatic() {
		c.explicitInFlight--
	}
	closed := c.closed
	c.mu.Unlock()
	if !closed {
		c.wakeAdmissionWorker()
	}
}

func (c *CurrentNodeController) handleAdmissionFailure(start currentNodeQueuedStart, admitted bool, cause error) {
	c.handleCurrentNodeStartFailures([]currentNodeQueuedStart{start}, admitted, cause)
}

func (c *CurrentNodeController) handleCurrentNodeStartFailures(
	starts []currentNodeQueuedStart,
	admitted bool,
	cause error,
) {
	c.mu.Lock()
	closed := c.closed || c.closing
	c.mu.Unlock()
	if closed {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), interruptCleanupTimeout)
	defer cancel()
	err := c.recoverCurrentNodeStartFailures(cleanupCtx, starts, admitted, cause)
	if err == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return
	}
	c.workerErr = errors.Join(c.workerErr, cause, err)
	c.mu.Unlock()
}

func (c *CurrentNodeController) recoverCurrentNodeStartFailures(
	ctx context.Context,
	starts []currentNodeQueuedStart,
	admitted bool,
	cause error,
) error {
	taskIDs := make([]workflow.TaskID, 0, len(starts))
	for _, start := range starts {
		taskIDs = append(taskIDs, start.reference.TaskID)
	}
	return c.runTaskMutations(ctx, taskIDs, func(ctx context.Context) error {
		return c.interruptCurrentNodeStartFailures(ctx, starts, admitted, cause)
	})
}

func (c *CurrentNodeController) interruptCurrentNodeStartFailures(
	ctx context.Context,
	starts []currentNodeQueuedStart,
	admitted bool,
	cause error,
) error {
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
	seen := make(map[workflow.CurrentNodeReferenceKey]struct{}, len(starts))
	var interruptErrs []error
	for _, start := range starts {
		key, err := start.reference.Key()
		if err != nil {
			return err
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		err = interrupt(ctx, start.reference, reasonCurrentNodeRuntimeStartFailed, detail)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			if start.policy.isAutomatic() {
				operation := "ready_start"
				expectedScheduling := workflow.CurrentNodeSchedulingReady
				if admitted {
					operation = "admitted_start"
					expectedScheduling = workflow.CurrentNodeSchedulingAdmitted
				}
				panicCurrentNodeAutomaticInterruptionPersistence(
					operation,
					start,
					expectedScheduling,
					cause,
					err,
				)
			}
			interruptErrs = append(interruptErrs, err)
			continue
		}
		c.publishPendingInterruptedCurrentNode(ctx, start.reference, reasonCurrentNodeRuntimeStartFailed)
	}
	return errors.Join(interruptErrs...)
}

func panicCurrentNodeAutomaticInterruptionPersistence(
	operation string,
	start currentNodeQueuedStart,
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
