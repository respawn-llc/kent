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
)

var ErrManualMoveLifecycleConflict = errors.New("workflow task has a non-interruptible lifecycle conflict")

func (c *CurrentNodeController) StartTask(
	ctx context.Context,
	taskID workflow.TaskID,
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
		starts, sessions, err := c.prepareStarts(ctx, plan.StartContexts(), workflowruntime.TaskPromptDeliveryAssignment)
		if err != nil {
			return workflowstore.StartTaskResult{}, err
		}
		started, err := c.store.CommitTaskStart(ctx, plan, sessions)
		if err != nil {
			return workflowstore.StartTaskResult{}, err
		}
		return started, c.queuePreparedStarts(starts)
	})
}

func (c *CurrentNodeController) prepareStarts(
	ctx context.Context,
	inputs []workflowstore.CurrentNodeStartContext,
	delivery workflowruntime.TaskPromptDelivery,
) ([]currentNodeQueuedStart, []workflowstore.PlannedCurrentNodeSession, error) {
	starts := make([]currentNodeQueuedStart, 0, len(inputs))
	sessions := make([]workflowstore.PlannedCurrentNodeSession, 0, len(inputs))
	for _, input := range inputs {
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
		starts = append(starts, currentNodeQueuedStart{
			reference:          input.CurrentNode.Reference,
			nodeKind:           input.Node.Kind,
			taskPromptDelivery: nodeDelivery,
			assignment:         prepared.Assignment,
			scheduling:         workflow.CurrentNodeSchedulingAdmitted,
			completion:         newCurrentNodeAdmissionCompletion(),
		})
	}
	return starts, sessions, nil
}

func (c *CurrentNodeController) queuePreparedStarts(starts []currentNodeQueuedStart) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, start := range starts {
		if err := c.queueExplicitStartLocked(start); err != nil {
			return err
		}
	}
	c.wakeAdmissionWorker()
	return nil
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

func (c *CurrentNodeController) ResumeTask(ctx context.Context, taskID workflow.TaskID, candidate *workflowstore.ExecutionTargetCandidate) (TaskResumeResult, error) {
	result, _, err := c.resumeTask(ctx, taskID, candidate, nil)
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

func (c *CurrentNodeController) ResolveSessionWorkflow(ctx context.Context, sessionID runtimeids.SessionID) (*workflow.CurrentNode, error) {
	return c.sessionExecutionNode(ctx, sessionID)
}

func (c *CurrentNodeController) EnsureSessionExecution(
	ctx context.Context,
	sessionID runtimeids.SessionID,
) (sessionruntime.WorkflowSessionExecution, error) {
	node, err := c.sessionExecutionNode(ctx, sessionID)
	if err != nil || node == nil {
		return sessionruntime.WorkflowSessionExecution{}, err
	}
	if handle, live := c.authority.SessionExecution(sessionID); live {
		handle, err := c.authority.ValidateLiveWorkflowAgentExecution(handle, sessionID, node.Reference)
		return sessionruntime.WorkflowSessionExecution{Handle: handle}, err
	}
	result, completion, err := c.resumeTask(
		ctx,
		node.Reference.TaskID,
		nil,
		&node.Reference,
	)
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
		handle, err = c.authority.ValidateLiveWorkflowAgentExecution(handle, sessionID, node.Reference)
		return sessionruntime.WorkflowSessionExecution{Handle: handle, Resumed: err == nil && result.Outcome == TaskResumeApplied}, err
	}
	handle, live := c.authority.SessionExecution(sessionID)
	if !live {
		return sessionruntime.WorkflowSessionExecution{}, sessionruntime.ErrExecutionNoLongerLive
	}
	handle, err = c.authority.ValidateLiveWorkflowAgentExecution(handle, sessionID, node.Reference)
	return sessionruntime.WorkflowSessionExecution{Handle: handle}, err
}

func (c *CurrentNodeController) SessionWorkflowNeedsResume(ctx context.Context, id runtimeids.SessionID, selected workflow.CurrentNodeReference) (bool, error) {
	node, err := c.sessionExecutionNode(ctx, id)
	if err != nil {
		return false, err
	}
	if node == nil || !node.Reference.Equal(selected) {
		return false, sessionruntime.ErrExecutionNoLongerLive
	}
	return c.currentNodeNeedsResume(ctx, *node)
}

func (c *CurrentNodeController) currentNodeNeedsResume(ctx context.Context, node workflow.CurrentNode) (bool, error) {
	if node.Scheduling == nil {
		return false, nil
	}
	switch node.Scheduling.State {
	case workflow.CurrentNodeSchedulingReady, workflow.CurrentNodeSchedulingAdmitted, workflow.CurrentNodeSchedulingInterrupted:
	default:
		return false, nil
	}
	owned, err := c.currentNodeHasExecution(ctx, node)
	return !owned, err
}

func (c *CurrentNodeController) currentNodeHasExecution(ctx context.Context, node workflow.CurrentNode) (bool, error) {
	key, err := node.Reference.Key()
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	queued := c.admissions[key] != nil
	c.mu.Unlock()
	if queued {
		return true, nil
	}
	if node.SessionID != nil {
		if handle, live := c.authority.SessionExecution(*node.SessionID); live {
			ref, scoped := handle.Scope().Workflow()
			return scoped && ref.CurrentNode.Equal(node.Reference), nil
		}
		return false, nil
	}
	scope, err := c.store.TaskExecutionScope(ctx, node.Reference.TaskID)
	if err != nil {
		return false, err
	}
	_, live := c.authority.ExecutionByCurrentNode(scope.ProjectID, scope.WorkflowID, node.Reference)
	return live, nil
}

func (c *CurrentNodeController) currentNodeAdmissionLocked(
	key workflow.CurrentNodeReferenceKey,
) *currentNodeAdmissionCompletion {
	admission := c.admissions[key]
	if admission == nil {
		return nil
	}
	if admission.automaticEntry != nil {
		c.promoteAdmissionLocked(admission.automaticEntry)
		c.wakeAdmissionWorker()
	}
	return admission.start.completion
}

func (c *CurrentNodeController) promoteAdmissionLocked(entry *currentNodeAutomaticQueueEntry) {
	admission := c.automaticQueue.remove(entry)
	admission.start.policy = currentNodeAdmissionExplicitOverride
	c.explicitQueue = append(c.explicitQueue, admission)
}

// PromoteConcurrencyQueuedTask moves automatic Current Nodes waiting for agent
// capacity into the explicit admission lane. Explicit admission intentionally
// bypasses the automatic concurrency limit.
func (c *CurrentNodeController) PromoteConcurrencyQueuedTask(
	ctx context.Context,
	taskID workflow.TaskID,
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
			promoted = append(promoted, workflow.CurrentNode{Reference: entry.start.reference})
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
	TaskID workflow.TaskID
}

func (e *TaskResumeConflictError) Error() string {
	return fmt.Sprintf("task %q has no interrupted executable Current Nodes to resume", e.TaskID)
}

func (c *CurrentNodeController) PreflightTaskResume(
	ctx context.Context,
	taskID workflow.TaskID,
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
		if err := classification.eligibilityError(); err != nil {
			return TaskResumePreflight{}, err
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
	validationErr  error
}

func (c *CurrentNodeController) classifyTaskResume(
	ctx context.Context,
	taskID workflow.TaskID,
	selected *workflow.CurrentNodeReference,
) (taskResumeClassification, error) {
	c.mu.Lock()
	if err := c.ensureTaskAvailableLocked(taskID); err != nil {
		c.mu.Unlock()
		return taskResumeClassification{}, err
	}
	c.mu.Unlock()
	var targets []workflow.CurrentNodeReference
	if selected != nil {
		targets = append(targets, *selected)
	}
	if selected == nil {
		err := c.EnsureTaskQuiescent(taskID)
		if err == nil {
			if err := c.store.ReconcileTaskResume(ctx, taskID); err != nil {
				return taskResumeClassification{}, err
			}
		} else if !errors.Is(err, ErrTaskExecutionNotQuiescent) {
			return taskResumeClassification{}, err
		} else if err := c.reconcileSavedNodes(ctx, taskID, targets); err != nil {
			return taskResumeClassification{}, err
		}
	} else if err := c.reconcileSavedNodes(ctx, taskID, targets); err != nil {
		return taskResumeClassification{}, err
	}
	classifications, err := c.store.PreflightTaskResume(ctx, taskID, targets...)
	if err != nil {
		return taskResumeClassification{}, err
	}
	if len(classifications) == 0 {
		currentNodes, err := c.store.ListCurrentNodes(ctx, taskID, targets...)
		if err != nil {
			return taskResumeClassification{}, err
		}
		result := taskResumeClassification{}
		for _, currentNode := range currentNodes {
			if currentNode.Scheduling == nil {
				continue
			}
			switch currentNode.Scheduling.State {
			case workflow.CurrentNodeSchedulingReady, workflow.CurrentNodeSchedulingAdmitted:
				owned, err := c.currentNodeHasExecution(ctx, currentNode)
				if err != nil {
					return taskResumeClassification{}, err
				}
				if currentNode.SessionID != nil {
					if handle, live := c.authority.SessionExecution(*currentNode.SessionID); live {
						if _, err := c.authority.ValidateLiveWorkflowAgentExecution(handle, *currentNode.SessionID, currentNode.Reference); err != nil {
							result.validationErr = errors.Join(result.validationErr, err)
							continue
						}
					}
				}
				if owned {
					result.alreadyResumed = append(result.alreadyResumed, currentNode)
				}
			}
		}
		if len(result.alreadyResumed) != 0 || result.validationErr != nil {
			return result, nil
		}
		if selected != nil {
			return taskResumeClassification{}, sessionruntime.ErrExecutionNoLongerLive
		}
		return taskResumeClassification{}, &TaskResumeConflictError{TaskID: taskID}
	}
	result := taskResumeClassification{
		resumable: make([]workflow.CurrentNode, 0, len(classifications)),
	}
	var validationErrs []error
	for _, classification := range classifications {
		if sessionID := classification.CurrentNode.SessionID; sessionID != nil {
			if handle, live := c.authority.SessionExecution(*sessionID); live {
				if _, err := c.authority.ValidateLiveWorkflowAgentExecution(handle, *sessionID, classification.CurrentNode.Reference); err != nil {
					validationErrs = append(validationErrs, err)
				} else {
					result.alreadyResumed = append(result.alreadyResumed, classification.CurrentNode)
				}
				continue
			}
		}
		if validationErr := classification.ValidationError(); validationErr != nil {
			validationErrs = append(validationErrs, validationErr)
			continue
		}
		result.resumable = append(result.resumable, classification.CurrentNode)
	}
	result.validationErr = errors.Join(validationErrs...)
	return result, nil
}

func (c *CurrentNodeController) reconcileSavedNodes(ctx context.Context, taskID workflow.TaskID, targets []workflow.CurrentNodeReference) error {
	nodes, err := c.store.ListCurrentNodes(ctx, taskID, targets...)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if node.Scheduling == nil || (node.Scheduling.State != workflow.CurrentNodeSchedulingReady && node.Scheduling.State != workflow.CurrentNodeSchedulingAdmitted) {
			continue
		}
		owned, err := c.currentNodeHasExecution(ctx, node)
		if err != nil {
			return err
		}
		if !owned {
			if err := c.store.ReconcileCurrentNodeResume(ctx, node.Reference); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c taskResumeClassification) eligibilityError() error {
	if len(c.resumable) != 0 {
		return nil
	}
	return c.validationErr
}

func (c *CurrentNodeController) resumeTask(
	ctx context.Context,
	taskID workflow.TaskID,
	candidate *workflowstore.ExecutionTargetCandidate,
	watch *workflow.CurrentNodeReference,
) (TaskResumeResult, *currentNodeAdmissionCompletion, error) {
	if c == nil {
		return TaskResumeResult{}, nil, errors.New("current node workflow controller is required")
	}
	var watchedCompletion *currentNodeAdmissionCompletion
	result, err := runCurrentNodeTaskMutation(ctx, c, taskID, func(ctx context.Context) (TaskResumeResult, error) {
		// A failed admission can still be publishing its interruption. Join
		// its result even when persistence already offers Resume again.
		if watch != nil {
			key, err := watch.Key()
			if err != nil {
				return TaskResumeResult{}, err
			}
			c.mu.Lock()
			err = c.ensureTaskAvailableLocked(taskID)
			if err == nil {
				watchedCompletion = c.currentNodeAdmissionLocked(key)
			}
			c.mu.Unlock()
			if err != nil || watchedCompletion != nil {
				return TaskResumeResult{Outcome: TaskResumeNoOp}, err
			}
		}
		classification, err := c.classifyTaskResume(ctx, taskID, watch)
		if err != nil {
			return TaskResumeResult{}, err
		}
		if len(classification.resumable) == 0 && len(classification.alreadyResumed) != 0 {
			return TaskResumeResult{
				Outcome:      TaskResumeNoOp,
				CurrentNodes: classification.alreadyResumed,
			}, classification.validationErr
		}
		var resumeErrs []error
		if classification.validationErr != nil {
			resumeErrs = append(resumeErrs, classification.validationErr)
		}
		eligible := make([]workflow.CurrentNodeReference, 0, len(classification.resumable))
		seen := make(map[workflow.CurrentNodeReferenceKey]struct{}, len(classification.resumable))
		for _, currentNode := range classification.resumable {
			key, keyErr := currentNode.Reference.Key()
			if keyErr != nil {
				resumeErrs = append(resumeErrs, keyErr)
				continue
			}
			if currentNode.SessionID != nil {
				if active, exists := c.authority.SessionExecution(*currentNode.SessionID); exists {
					if _, err := c.authority.ValidateLiveWorkflowAgentExecution(active, *currentNode.SessionID, currentNode.Reference); err != nil {
						resumeErrs = append(resumeErrs, err)
					} else {
						classification.alreadyResumed = append(classification.alreadyResumed, currentNode)
					}
					continue
				}
			}
			if _, duplicate := seen[key]; duplicate {
				resumeErrs = append(resumeErrs, fmt.Errorf("resumable current node %v is duplicated", currentNode.Reference))
				continue
			}
			seen[key] = struct{}{}
			eligible = append(eligible, currentNode.Reference)
		}
		c.mu.Lock()
		if err := c.ensureTaskAvailableLocked(taskID); err != nil {
			c.mu.Unlock()
			return TaskResumeResult{}, errors.Join(errors.Join(resumeErrs...), err)
		}
		for _, reference := range eligible {
			key, _ := reference.Key()
			if c.admissions[key] != nil {
				c.mu.Unlock()
				return TaskResumeResult{}, errors.Join(
					errors.Join(resumeErrs...),
					fmt.Errorf("current node %v cannot resume while controller ownership remains: %w", reference, ErrTaskExecutionNotQuiescent),
				)
			}
		}
		c.mu.Unlock()

		if len(eligible) == 0 {
			if len(classification.alreadyResumed) != 0 {
				return TaskResumeResult{Outcome: TaskResumeNoOp, CurrentNodes: classification.alreadyResumed}, errors.Join(resumeErrs...)
			}
			return TaskResumeResult{}, errors.Join(resumeErrs...)
		}
		plan, err := c.store.PlanTaskResume(ctx, taskID, eligible, candidate)
		if err != nil {
			return TaskResumeResult{}, errors.Join(errors.Join(resumeErrs...), err)
		}
		starts, sessions, err := c.prepareStarts(ctx, plan.StartContexts(), workflowruntime.TaskPromptDeliveryResume)
		if err != nil {
			return TaskResumeResult{}, errors.Join(errors.Join(resumeErrs...), err)
		}
		resumed, err := c.store.CommitTaskResume(ctx, plan, sessions)
		if err != nil {
			return TaskResumeResult{}, errors.Join(errors.Join(resumeErrs...), err)
		}
		c.finalizeTaskAttentionResolution(resumed.TaskAttentionResolution)
		if err := c.queuePreparedStarts(starts); err != nil {
			resumeErrs = append(resumeErrs, err)
		}
		for _, start := range starts {
			if watch != nil && start.reference.Equal(*watch) {
				watchedCompletion = start.completion
			}
		}
		return TaskResumeResult{
			Outcome:      TaskResumeApplied,
			CurrentNodes: resumed.CurrentNodes,
		}, errors.Join(resumeErrs...)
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
	var starts []currentNodeQueuedStart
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
		preparedStarts, sessions, err := c.prepareStarts(ctx, contexts, workflowruntime.TaskPromptDeliveryAssignment)
		if err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		applied, err := c.store.CommitPendingApproval(ctx, plan, sessions)
		if err != nil {
			return workflowstore.PendingApprovalApplyResult{}, err
		}
		starts = preparedStarts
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
				diagnostic, recoveryErr := c.recoverCurrentNodeStartFailures(cleanupCtx, starts, false, err)
				return applied, errors.Join(err, recoveryErr, diagnostic)
			}
		}
	}
	err = c.runTaskMutation(ctx, initial.Source.TaskID, func(context.Context) error {
		return c.queuePreparedStarts(starts)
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
		starts, sessions, err := c.prepareStarts(ctx, plan.StartContexts(), workflowruntime.TaskPromptDeliveryAssignment)
		if err != nil {
			return workflowstore.ManualMoveResult{}, err
		}
		moved, err := c.store.CommitManualMove(ctx, plan, sessions)
		if err != nil || moved.Outcome == workflowstore.ManualMoveResultOutcomeNoOp {
			return moved, err
		}
		return moved, c.queuePreparedStarts(starts)
	})
}

// EnsureTaskQuiescent rejects Task-wide state replacement while the
// controller owns live, admitted, or automatic work for the Task. Callers
// hold the Task mutation lane while invoking it and applying the durable
// replacement.
func (c *CurrentNodeController) EnsureTaskQuiescent(taskID workflow.TaskID) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	if taskID == "" {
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

func (c *CurrentNodeController) ensureTaskQuiescentLocked(taskID workflow.TaskID) error {
	if err := c.ensureTaskAvailableLocked(taskID); err != nil {
		return err
	}
	if !c.taskExecutionQuiescentLocked(taskID) {
		return ErrTaskExecutionNotQuiescent
	}
	return nil
}

func (c *CurrentNodeController) taskExecutionQuiescentLocked(taskID workflow.TaskID) bool {
	return !c.interrupts.taskActive(taskID) && !c.taskHasAdmissionsLocked(taskID)
}

func (c *CurrentNodeController) taskHasAdmissionsLocked(taskID workflow.TaskID) bool {
	for _, admission := range c.admissions {
		if admission.start.reference.TaskID == taskID {
			return true
		}
	}
	return false
}

func (c *CurrentNodeController) ensureTaskAvailableLocked(taskID workflow.TaskID) error {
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
