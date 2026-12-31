package workflowexecution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

var ErrManualMoveLifecycleConflict = errors.New("workflow task has a non-interruptible lifecycle conflict")

func (c *CurrentNodeController) StartTask(
	ctx context.Context,
	taskID runtimeids.TaskID,
	candidate *workflowstore.ExecutionTargetCandidate,
) (workflowstore.StartTaskResult, error) {
	if c == nil {
		return workflowstore.StartTaskResult{}, errors.New("current node workflow controller is required")
	}
	return runCurrentNodeTaskMutation(ctx, c, taskID, func(ctx context.Context) (workflowstore.StartTaskResult, error) {
		if err := c.EnsureTaskQuiescent(taskID); err != nil {
			return workflowstore.StartTaskResult{}, err
		}
		plan, err := c.store.PlanTaskStart(ctx, taskID, candidate)
		if err != nil {
			return workflowstore.StartTaskResult{}, err
		}
		starts, sessions, err := c.prepareStarts(ctx, plan.StartContexts(), workflowruntime.TaskPromptDeliveryAssignment, nil)
		if err != nil {
			return workflowstore.StartTaskResult{}, err
		}
		started, err := c.store.CommitTaskStart(ctx, plan, sessions)
		if err != nil {
			return workflowstore.StartTaskResult{}, err
		}
		c.queuePreparedStarts(starts)
		return started, nil
	})
}

func (c *CurrentNodeController) prepareStarts(
	ctx context.Context,
	inputs []workflowstore.CurrentNodeStartContext,
	delivery workflowruntime.TaskPromptDelivery,
	predecessor sessionruntime.ExecutionHandle,
) ([]*currentNodeAdmission, []workflowstore.PlannedCurrentNodeSession, error) {
	starts := make([]*currentNodeAdmission, 0, len(inputs))
	sessions := make([]workflowstore.PlannedCurrentNodeSession, 0, len(inputs))
	var sourceSession *runtimeids.SessionID
	if predecessor != nil {
		if resource, ok := predecessor.Scope().Resource(); ok {
			id := resource.SessionID()
			sourceSession = &id
		}
	}
	for _, input := range inputs {
		key, err := input.CurrentNode.Reference.Key()
		if err != nil {
			return nil, nil, err
		}
		nodeDelivery := delivery
		if input.CurrentNode.SessionID == nil {
			nodeDelivery = workflowruntime.TaskPromptDeliveryAssignment
		}
		prepared, err := c.runner.PrepareCurrentNode(ctx, input, nodeDelivery)
		if err != nil {
			return nil, nil, err
		}
		if prepared.Session != nil {
			sessions = append(sessions, *prepared.Session)
		}
		start := &currentNodeAdmission{
			key:                key,
			reference:          input.CurrentNode.Reference,
			nodeKind:           input.Node.Kind,
			taskPromptDelivery: nodeDelivery,
			assignment:         prepared.Assignment,
			scheduling:         workflow.CurrentNodeSchedulingAdmitted,
			completion:         newCurrentNodeAdmissionCompletion(),
		}
		if sourceSession != nil && prepared.Session != nil && prepared.Session.SessionID == *sourceSession {
			start.predecessor = predecessor
		}
		starts = append(starts, start)
	}
	return starts, sessions, nil
}

func (c *CurrentNodeController) queuePreparedStarts(starts []*currentNodeAdmission) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, start := range starts {
		if c.admissions[start.key] != nil {
			continue
		}
		c.admissions[start.key] = start
		c.queueExplicitAdmissionLocked(start)
	}
	c.wakeAdmissionWorker()
}

func (c *CurrentNodeController) queueExplicitAdmissionLocked(admission *currentNodeAdmission) {
	admission.stage = currentNodeAdmissionQueued
	c.explicitQueue = append(c.explicitQueue, admission)
}

type TaskResumeOutcome string

const (
	TaskResumeApplied TaskResumeOutcome = "applied"
	TaskResumeNoOp    TaskResumeOutcome = "no_op"
)

type TaskResumeResult struct {
	Outcome      TaskResumeOutcome
	CurrentNodes []workflow.CurrentNode
}

type TaskResumePreflightOutcome string

const (
	TaskResumePreflightResumable TaskResumePreflightOutcome = "resumable"
	TaskResumePreflightNoOp      TaskResumePreflightOutcome = "no_op"
)

type TaskResumePreflight struct {
	Outcome      TaskResumePreflightOutcome
	CurrentNodes []workflow.CurrentNode
}

func (c *CurrentNodeController) ResumeTask(ctx context.Context, taskID runtimeids.TaskID, candidate *workflowstore.ExecutionTargetCandidate) (TaskResumeResult, error) {
	var result TaskResumeResult
	err := c.RunTaskResume(ctx, taskID, func(ctx context.Context) error {
		var err error
		result, _, err = c.resumeTask(ctx, taskID, candidate, nil, nil)
		return err
	})
	return result, err
}

func (c *CurrentNodeController) sessionExecutionNode(ctx context.Context, sessionID runtimeids.SessionID) (*workflow.CurrentNode, error) {
	if c == nil {
		return nil, errors.New("current node workflow controller is required")
	}
	if sessionID.IsZero() {
		return nil, errors.New("session id is required")
	}
	node, err := c.store.ResolveCurrentSessionNode(ctx, sessionID)
	if err != nil || node == nil {
		return nil, err
	}
	if node.Scheduling == nil {
		return nil, nil
	}
	awaitingApproval, err := c.store.CurrentNodeAwaitingApproval(ctx, node.Reference)
	if err != nil {
		return nil, err
	}
	if awaitingApproval {
		return nil, nil
	}
	return node, nil
}

func (c *CurrentNodeController) ResolveSessionWorkflow(ctx context.Context, sessionID runtimeids.SessionID) (*workflow.CurrentNodeReference, error) {
	node, err := c.sessionExecutionNode(ctx, sessionID)
	if err != nil || node == nil {
		return nil, err
	}
	return &node.Reference, nil
}

// AdmitOrdinarySteer shares the Task mutation lane with every Current Node
// cutover that can reuse this retained Session. First assignments create new
// Sessions; an ordinary Session cannot acquire a Task owner through reuse.
func (c *CurrentNodeController) AdmitOrdinarySteer(ctx context.Context, id runtimeids.SessionID, admit func(context.Context) error) error {
	taskID, err := c.store.TaskIDForSession(ctx, id)
	if err != nil {
		return err
	}
	if taskID == nil {
		return admit(ctx)
	}
	return c.runTaskMutation(ctx, *taskID, func(ctx context.Context) error {
		node, err := c.sessionExecutionNode(ctx, id)
		if err != nil {
			return err
		}
		if node != nil {
			return serverapi.ErrWorkflowSteerScopeClosed
		}
		return admit(ctx)
	})
}

func (c *CurrentNodeController) EnsureSessionExecution(
	ctx context.Context,
	sessionID runtimeids.SessionID,
) (sessionruntime.WorkflowSessionExecution, error) {
	node, err := c.sessionExecutionNode(ctx, sessionID)
	if err != nil || node == nil {
		return sessionruntime.WorkflowSessionExecution{}, err
	}
	return c.EnsureSelectedSessionExecution(ctx, sessionID, node.Reference)
}

func (c *CurrentNodeController) EnsureSelectedSessionExecution(ctx context.Context, sessionID runtimeids.SessionID, selected workflow.CurrentNodeReference) (sessionruntime.WorkflowSessionExecution, error) {
	var result TaskResumeResult
	var completion *currentNodeAdmissionCompletion
	err := c.runTaskResume(ctx, selected.TaskID, &selected, func(ctx context.Context) error {
		var err error
		result, completion, err = c.resumeTask(ctx, selected.TaskID, nil, &selected, &sessionID)
		return err
	})
	if err != nil {
		return sessionruntime.WorkflowSessionExecution{}, err
	}
	if result.Outcome != TaskResumeApplied && result.Outcome != TaskResumeNoOp {
		return sessionruntime.WorkflowSessionExecution{}, fmt.Errorf("workflow Session reactivation returned invalid Resume outcome %q", result.Outcome)
	}
	if completion != nil {
		handle, waitErr := completion.wait(ctx)
		if waitErr != nil {
			return sessionruntime.WorkflowSessionExecution{}, fmt.Errorf("reactivate workflow Session %s: %w", sessionID, waitErr)
		}
		handle, err = c.authority.ValidateLiveWorkflowAgentExecution(handle, sessionID, selected)
		return sessionruntime.WorkflowSessionExecution{Handle: handle, Resumed: err == nil && result.Outcome == TaskResumeApplied}, err
	}
	handle, err := c.authority.LiveWorkflowAgentExecution(sessionID, selected)
	if errors.Is(err, sessionruntime.ErrSessionWorkflowActivationActive) {
		err = sessionruntime.ErrExecutionNoLongerLive
	}
	return sessionruntime.WorkflowSessionExecution{Handle: handle}, err
}

func (c *CurrentNodeController) SelectWorkflowSteer(ctx context.Context, id runtimeids.SessionID) (*sessionruntime.WorkflowSteerSelection, error) {
	taskID, err := c.store.TaskIDForSession(ctx, id)
	if err != nil || taskID == nil {
		return nil, err
	}
	return runCurrentNodeTaskMutation(ctx, c, *taskID, func(ctx context.Context) (*sessionruntime.WorkflowSteerSelection, error) {
		node, err := c.sessionExecutionNode(ctx, id)
		if err != nil {
			return nil, err
		}
		if handle, live := c.authority.SessionExecution(id); live {
			if ref, scoped := handle.Scope().Workflow(); scoped {
				// A successor may be committed while the outgoing scope is
				// still closing. Admission must validate that published scope.
				if node == nil || !ref.CurrentNode.Equal(node.Reference) || node.Scheduling.State != workflow.CurrentNodeSchedulingInterrupted {
					return &sessionruntime.WorkflowSteerSelection{Reference: ref.CurrentNode, Live: handle}, nil
				}
			}
		}
		if node == nil {
			return nil, nil
		}
		live, admission, err := c.currentNodeExecution(ctx, *node)
		if err != nil {
			return nil, err
		}
		if node.Scheduling.State == workflow.CurrentNodeSchedulingInterrupted {
			return &sessionruntime.WorkflowSteerSelection{Reference: node.Reference, NeedsResume: true}, nil
		}
		return &sessionruntime.WorkflowSteerSelection{Reference: node.Reference, Live: live, NeedsResume: live == nil && admission == nil}, nil
	})
}

// A committed Node can be owned by its admission until the execution publishes.
func (c *CurrentNodeController) currentNodeExecution(ctx context.Context, node workflow.CurrentNode) (sessionruntime.ExecutionHandle, *currentNodeAdmission, error) {
	key, err := node.Reference.Key()
	if err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	admission := c.admissions[key]
	c.mu.Unlock()
	if admission != nil {
		return nil, admission, nil
	}
	if node.SessionID != nil {
		handle, err := c.authority.LiveWorkflowAgentExecution(*node.SessionID, node.Reference)
		if errors.Is(err, sessionruntime.ErrSessionWorkflowActivationActive) {
			return nil, nil, nil
		}
		return handle, nil, err
	}
	scope, err := c.store.TaskExecutionScope(ctx, node.Reference.TaskID)
	if err != nil {
		return nil, nil, err
	}
	handle, _ := c.authority.ExecutionByCurrentNode(scope.ProjectID, scope.WorkflowID, node.Reference)
	return handle, nil, nil
}

func (c *CurrentNodeController) promoteAdmissionLocked(entry *currentNodeAutomaticQueueEntry) {
	admission := c.automaticQueue.remove(entry)
	admission.policy = currentNodeAdmissionExplicitOverride
	c.explicitQueue = append(c.explicitQueue, admission)
}

// PromoteConcurrencyQueuedTask moves automatic Current Nodes waiting for agent
// capacity into the explicit admission lane. Explicit admission intentionally
// bypasses the automatic concurrency limit.
func (c *CurrentNodeController) PromoteConcurrencyQueuedTask(
	ctx context.Context,
	taskID runtimeids.TaskID,
) ([]workflow.CurrentNode, bool, error) {
	if c == nil {
		return nil, false, errors.New("current node workflow controller is required")
	}
	var promoted []workflow.CurrentNode
	err := c.runTaskMutation(ctx, taskID, func(context.Context) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return errors.New("current node workflow controller is closed")
		}
		for entry := c.automaticQueue.taskHead(taskID); entry != nil; entry = c.automaticQueue.taskHead(taskID) {
			c.promoteAdmissionLocked(entry)
			promoted = append(promoted, workflow.CurrentNode{Reference: entry.reference})
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(promoted) == 0 {
		return nil, false, nil
	}
	c.wakeAdmissionWorker()
	return promoted, true, nil
}

type TaskResumeConflictError struct {
	TaskID runtimeids.TaskID
}

func (e *TaskResumeConflictError) Error() string {
	return fmt.Sprintf("task %q has no interrupted executable Current Nodes to resume", e.TaskID)
}

func (c *CurrentNodeController) PreflightTaskResume(
	ctx context.Context,
	taskID runtimeids.TaskID,
) (TaskResumePreflight, error) {
	if c == nil {
		return TaskResumePreflight{}, errors.New("current node workflow controller is required")
	}
	return runCurrentNodeTaskMutation(ctx, c, taskID, func(ctx context.Context) (TaskResumePreflight, error) {
		classification, err := c.classifyTaskResume(ctx, taskID, nil)
		if err != nil {
			return TaskResumePreflight{}, err
		}
		if len(classification.resumable) == 0 && len(classification.alreadyResumed) != 0 {
			return TaskResumePreflight{
				Outcome:      TaskResumePreflightNoOp,
				CurrentNodes: classification.alreadyResumed,
			}, classification.validationErr
		}
		if len(classification.resumable) == 0 && classification.validationErr != nil {
			return TaskResumePreflight{}, classification.validationErr
		}
		return TaskResumePreflight{
			Outcome:      TaskResumePreflightResumable,
			CurrentNodes: classification.resumable,
		}, nil
	})
}

type taskResumeClassification struct {
	resumable      []workflow.CurrentNode
	alreadyResumed []workflow.CurrentNode
	admission      *currentNodeAdmission
	validationErr  error
}

// RunTaskResume admits the whole operation, including target preparation, once
// Interrupt has finished. Cleanup needs the same mutation lane to make progress.
func (c *CurrentNodeController) RunTaskResume(ctx context.Context, taskID runtimeids.TaskID, operation func(context.Context) error) error {
	return c.runTaskResume(ctx, taskID, nil, operation)
}

func (c *CurrentNodeController) runTaskResume(ctx context.Context, taskID runtimeids.TaskID, selected *workflow.CurrentNodeReference, operation func(context.Context) error) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	active, _ := ctx.Value(taskMutationContextKey{}).(*activeTaskMutation)
	if active.owns(c.mutations, taskID) {
		return operation(ctx)
	}
	for {
		var done <-chan struct{}
		err := c.runTaskMutation(ctx, taskID, func(ctx context.Context) error {
			c.mu.Lock()
			if fence := c.interrupts.taskFence(taskID); fence != nil {
				done = fence.done
			}
			c.mu.Unlock()
			if done == nil {
				done = c.authority.WorkflowRetirement(taskID, selected)
			}
			if done != nil {
				return nil
			}
			return operation(ctx)
		})
		if err != nil || done == nil {
			return err
		}
		select {
		case <-done:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

func (c *CurrentNodeController) classifyTaskResume(
	ctx context.Context,
	taskID runtimeids.TaskID,
	selected *workflow.CurrentNodeReference,
) (taskResumeClassification, error) {
	c.mu.Lock()
	err := c.ensureTaskAvailableLocked(taskID)
	c.mu.Unlock()
	if err != nil {
		return taskResumeClassification{}, err
	}
	var targets []workflow.CurrentNodeReference
	if selected != nil {
		if c.authority.WorkflowRetirement(taskID, selected) != nil {
			return taskResumeClassification{}, sessionruntime.ErrExecutionNoLongerLive
		}
		targets = append(targets, *selected)
	}
	nodes, err := c.store.ListCurrentNodes(ctx, taskID, targets...)
	if err != nil {
		return taskResumeClassification{}, err
	}
	var result taskResumeClassification
	var candidates []workflow.CurrentNodeReference
	for _, node := range nodes {
		if node.Scheduling == nil {
			continue
		}
		switch node.Scheduling.State {
		case workflow.CurrentNodeSchedulingReady, workflow.CurrentNodeSchedulingAdmitted, workflow.CurrentNodeSchedulingInterrupted:
		default:
			continue
		}
		live, admission, err := c.currentNodeExecution(ctx, node)
		if err != nil {
			result.validationErr = errors.Join(result.validationErr, err)
			continue
		}
		if live != nil || admission != nil {
			result.alreadyResumed = append(result.alreadyResumed, node)
			if selected != nil {
				result.admission = admission
			}
			continue
		}
		if node.Scheduling.State != workflow.CurrentNodeSchedulingInterrupted {
			if err := c.store.ReconcileCurrentNodeResume(ctx, node.Reference); err != nil {
				return taskResumeClassification{}, err
			}
		}
		candidates = append(candidates, node.Reference)
	}
	if len(candidates) != 0 {
		classifications, err := c.store.PreflightTaskResume(ctx, taskID, candidates...)
		if err != nil {
			return taskResumeClassification{}, err
		}
		for _, classification := range classifications {
			if err := classification.ValidationError(); err != nil {
				result.validationErr = errors.Join(result.validationErr, err)
			} else {
				result.resumable = append(result.resumable, classification.CurrentNode)
			}
		}
	}
	if len(result.resumable) != 0 || len(result.alreadyResumed) != 0 || result.validationErr != nil {
		return result, nil
	}
	if selected != nil {
		return taskResumeClassification{}, sessionruntime.ErrExecutionNoLongerLive
	}
	return taskResumeClassification{}, &TaskResumeConflictError{TaskID: taskID}
}

func (c taskResumeClassification) eligibilityError() error {
	if len(c.resumable) != 0 {
		return nil
	}
	return c.validationErr
}

func (c *CurrentNodeController) resumeTask(
	ctx context.Context,
	taskID runtimeids.TaskID,
	candidate *workflowstore.ExecutionTargetCandidate,
	watch *workflow.CurrentNodeReference,
	watchedSession *runtimeids.SessionID,
) (TaskResumeResult, *currentNodeAdmissionCompletion, error) {
	if c == nil {
		return TaskResumeResult{}, nil, errors.New("current node workflow controller is required")
	}
	var watchedCompletion *currentNodeAdmissionCompletion
	result, err := runCurrentNodeTaskMutation(ctx, c, taskID, func(ctx context.Context) (TaskResumeResult, error) {
		if watchedSession != nil {
			node, err := c.sessionExecutionNode(ctx, *watchedSession)
			if err != nil {
				return TaskResumeResult{}, err
			}
			if node == nil || !node.Reference.Equal(*watch) {
				return TaskResumeResult{}, sessionruntime.ErrExecutionNoLongerLive
			}
		}
		classification, err := c.classifyTaskResume(ctx, taskID, watch)
		if err != nil {
			return TaskResumeResult{}, err
		}
		if len(classification.resumable) == 0 && len(classification.alreadyResumed) != 0 {
			if admission := classification.admission; admission != nil {
				c.mu.Lock()
				if admission.automaticEntry != nil {
					c.promoteAdmissionLocked(admission.automaticEntry)
					c.wakeAdmissionWorker()
				}
				watchedCompletion = admission.completion
				c.mu.Unlock()
			}
			return TaskResumeResult{
				Outcome:      TaskResumeNoOp,
				CurrentNodes: classification.alreadyResumed,
			}, classification.validationErr
		}
		if len(classification.resumable) == 0 {
			return TaskResumeResult{}, classification.validationErr
		}
		resumeErr := classification.validationErr
		eligible := make([]workflow.CurrentNodeReference, 0, len(classification.resumable))
		for _, currentNode := range classification.resumable {
			eligible = append(eligible, currentNode.Reference)
		}
		plan, err := c.store.PlanTaskResume(ctx, taskID, eligible, candidate)
		if err != nil {
			return TaskResumeResult{}, errors.Join(resumeErr, err)
		}
		starts, sessions, err := c.prepareStarts(ctx, plan.StartContexts(), workflowruntime.TaskPromptDeliveryResume, nil)
		if err != nil {
			return TaskResumeResult{}, errors.Join(resumeErr, err)
		}
		resumed, err := c.store.CommitTaskResume(ctx, plan, sessions)
		if err != nil {
			return TaskResumeResult{}, errors.Join(resumeErr, err)
		}
		c.finalizeTaskAttentionResolution(resumed.TaskAttentionResolution)
		c.queuePreparedStarts(starts)
		for _, start := range starts {
			if watch != nil && start.reference.Equal(*watch) {
				watchedCompletion = start.completion
			}
		}
		return TaskResumeResult{
			Outcome:      TaskResumeApplied,
			CurrentNodes: resumed.CurrentNodes,
		}, resumeErr
	})
	return result, watchedCompletion, err
}

func (c *CurrentNodeController) ApplyPendingApproval(
	ctx context.Context,
	approvalID workflow.ApprovalID,
) (workflowstore.PendingApprovalApplyResult, error) {
	var result workflowstore.PendingApprovalApplyResult
	err := c.RunTaskOperation(ctx, func(ctx context.Context) error {
		var err error
		result, err = c.applyPendingApproval(ctx, approvalID)
		return err
	})
	return result, err
}

func (c *CurrentNodeController) applyPendingApproval(
	ctx context.Context,
	approvalID workflow.ApprovalID,
) (workflowstore.PendingApprovalApplyResult, error) {
	if c == nil {
		return workflowstore.PendingApprovalApplyResult{}, errors.New("current node workflow controller is required")
	}
	initial, err := c.store.PendingApproval(ctx, approvalID)
	if err != nil {
		return workflowstore.PendingApprovalApplyResult{}, err
	}
	scope, err := c.store.TaskExecutionScope(ctx, initial.Source.TaskID)
	if err != nil {
		return workflowstore.PendingApprovalApplyResult{}, err
	}
	if source, live := c.authority.ExecutionByCurrentNode(scope.ProjectID, scope.WorkflowID, initial.Source); live {
		// The source may have published its Approval before completing its
		// post-turn compaction. Do not hold the Task lane while it finalizes.
		if err := source.Wait(ctx); err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
	}
	var starts []*currentNodeAdmission
	applied, err := runCurrentNodeTaskMutation(ctx, c, initial.Source.TaskID, func(ctx context.Context) (workflowstore.PendingApprovalApplyResult, error) {
		approval, err := c.store.PendingApproval(ctx, approvalID)
		if err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		c.mu.Lock()
		if err := c.ensureTaskAvailableLocked(approval.Source.TaskID); err != nil {
			c.mu.Unlock()
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		c.mu.Unlock()

		plan, err := c.store.PlanPendingApproval(ctx, approvalID)
		if err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		contexts := plan.StartContexts()
		if err := c.restoreExecutionRoot(ctx, contexts); err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		preparedStarts, sessions, err := c.prepareStarts(ctx, contexts, workflowruntime.TaskPromptDeliveryAssignment, nil)
		if err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		applied, err := c.store.CommitPendingApproval(ctx, plan, sessions)
		if err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		starts = preparedStarts
		c.mu.Lock()
		for _, start := range starts {
			start.stage = currentNodeAdmissionAssigning
			c.admissions[start.key] = start
		}
		c.mu.Unlock()
		return applied, nil
	})
	if err != nil {
		return applied, err
	}
	for _, start := range starts {
		if start.nodeKind == workflow.NodeKindAgent {
			if _, err := start.assignment(ctx); err != nil {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptCleanupTimeout)
				defer cancel()
				return applied, c.failAssignments(cleanupCtx, starts, err)
			}
		}
	}
	err = c.runTaskMutation(ctx, initial.Source.TaskID, func(context.Context) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, start := range starts {
			if c.admissions[start.key] == start && start.stage == currentNodeAdmissionAssigning {
				c.queueExplicitAdmissionLocked(start)
			}
		}
		c.wakeAdmissionWorker()
		return nil
	})
	return applied, err
}

func (c *CurrentNodeController) RunTaskOperation(ctx context.Context, operation func(context.Context) error) error {
	if c == nil || ctx == nil || operation == nil {
		return errors.New("Task operation owner, context, and operation are required")
	}
	if active, _ := ctx.Value(currentNodeLifecycleContextKey{}).(*CurrentNodeController); active == c {
		return operation(ctx)
	}
	owned, release, err := c.admitTaskOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	return operation(owned)
}

// StartTaskOperation admits work before returning; the caller observes completion
// independently of the controller-owned operation lifetime.
func (c *CurrentNodeController) StartTaskOperation(ctx context.Context, operation func(context.Context) error) (<-chan error, error) {
	if c == nil || ctx == nil || operation == nil {
		return nil, errors.New("Task operation owner, context, and operation are required")
	}
	owned, release, err := c.admitTaskOperation(ctx)
	if err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		defer release()
		err := operation(owned)
		// Joined errors can also contain independent failures.
		if err != nil && err != context.Cause(owned) && err != owned.Err() {
			slog.ErrorContext(owned, "workflow Task operation failed", "error", err)
		}
		done <- err
		close(done)
	}()
	return done, nil
}

func (c *CurrentNodeController) admitTaskOperation(ctx context.Context) (context.Context, func(), error) {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return nil, nil, errors.New("current node workflow controller is closed")
	}
	c.operationWG.Add(1)
	c.mu.Unlock()
	owned, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	shutdown := errors.New("workflow controller shut down")
	stop := context.AfterFunc(c.workerContext, func() { cancel(shutdown) })
	release := func() {
		stop()
		cancel(nil)
		c.operationWG.Done()
	}
	if c.workerContext.Err() != nil {
		release()
		return nil, nil, shutdown
	}
	return context.WithValue(owned, currentNodeLifecycleContextKey{}, c), release, nil
}

func (c *CurrentNodeController) ApplyManualMove(
	ctx context.Context,
	prepared workflowstore.ManualMovePreparation,
	candidate *workflowstore.ExecutionTargetCandidate,
) (workflowstore.ManualMoveResult, error) {
	if c == nil {
		return workflowstore.ManualMoveResult{}, errors.New("current node workflow controller is required")
	}
	taskID := prepared.TaskID()
	return runCurrentNodeTaskMutation(ctx, c, taskID, func(ctx context.Context) (workflowstore.ManualMoveResult, error) {
		if err := c.EnsureTaskQuiescent(taskID); err != nil {
			return workflowstore.ManualMoveResult{}, err
		}
		plan, err := c.store.PlanManualMove(ctx, prepared, candidate)
		if err != nil {
			return workflowstore.ManualMoveResult{}, err
		}
		starts, sessions, err := c.prepareStarts(ctx, plan.StartContexts(), workflowruntime.TaskPromptDeliveryAssignment, nil)
		if err != nil {
			return workflowstore.ManualMoveResult{}, err
		}
		moved, err := c.store.CommitManualMove(ctx, plan, sessions)
		if err != nil || moved.Outcome == workflowstore.ManualMoveResultOutcomeNoOp {
			return moved, err
		}
		c.queuePreparedStarts(starts)
		return moved, nil
	})
}

// EnsureTaskQuiescent rejects Task-wide state replacement while the
// controller owns live, admitted, or automatic work for the Task. Callers
// hold the Task mutation lane while invoking it and applying the durable
// replacement.
func (c *CurrentNodeController) EnsureTaskQuiescent(taskID runtimeids.TaskID) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	if taskID.IsZero() {
		return errors.New("workflow task id is required")
	}
	live, err := c.authority.HasLiveWorkflowTaskExecution(taskID)
	if err != nil {
		return err
	}
	if live {
		return ErrTaskExecutionNotQuiescent
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ensureTaskQuiescentLocked(taskID)
}

func (c *CurrentNodeController) ensureTaskQuiescentLocked(taskID runtimeids.TaskID) error {
	if err := c.ensureTaskAvailableLocked(taskID); err != nil {
		return err
	}
	if !c.taskExecutionQuiescentLocked(taskID) {
		return ErrTaskExecutionNotQuiescent
	}
	return nil
}

func (c *CurrentNodeController) taskExecutionQuiescentLocked(taskID runtimeids.TaskID) bool {
	return !c.interrupts.taskActive(taskID) && !c.taskHasAdmissionsLocked(taskID)
}

func (c *CurrentNodeController) taskHasAdmissionsLocked(taskID runtimeids.TaskID) bool {
	for _, admission := range c.admissions {
		if admission.reference.TaskID == taskID {
			return true
		}
	}
	return false
}

func (c *CurrentNodeController) ensureTaskAvailableLocked(taskID runtimeids.TaskID) error {
	if err := c.ensureAvailableLocked(); err != nil {
		return err
	}
	if c.interrupts.taskActive(taskID) {
		return ErrTaskExecutionNotQuiescent
	}
	return nil
}

func (c *CurrentNodeController) ensureAvailableLocked() error {
	if c.closed {
		return errors.New("current node workflow controller is closed")
	}
	if c.workerErr != nil {
		return fmt.Errorf("workflow execution lifecycle failed: %w", c.workerErr)
	}
	return nil
}
