package workflowexecution

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

const (
	reasonProtocolViolationCap workflow.CurrentNodeInterruptionReason = "workflow_protocol_violation_cap"
)

type CurrentNodePreparation struct {
	Session    *workflowstore.PlannedCurrentNodeSession
	assignment CurrentNodeAssignment
}

func NewAgentPreparation(binding *workflowstore.PlannedCurrentNodeSession, deliver CurrentNodeAssignment) CurrentNodePreparation {
	return CurrentNodePreparation{Session: binding, assignment: deliver}
}

// Ownership transfers from the preparing operation to a single admission
// worker at enqueue. Completion and approval can deliver before that transfer.
func (p *CurrentNodePreparation) Assignment(ctx context.Context) (AgentStart, error) {
	if p.assignment == nil {
		return nil, errors.New("Agent startup preparation is absent")
	}
	launch, err := p.assignment(ctx)
	if launch == nil {
		if err == nil {
			err = errors.New("Agent assignment returned no launch")
		}
		return nil, err
	}
	p.assignment = func(context.Context) (AgentStart, error) { return launch, nil }
	return launch, err
}

// A non-nil launch represents a committed assignment, including a commit
// accompanied by a diagnostic.
type CurrentNodeAssignment func(context.Context) (AgentStart, error)

// AgentStart runs after durable admission, using the delivery mode at dequeue.
type AgentStart func(context.Context, workflowruntime.TaskPromptDelivery, func(), workflowruntime.Controller) (sessionruntime.ExecutionHandle, error)

type CurrentNodeScriptPublicationPreparation interface {
	PrepareScriptPublication(
		context.Context,
		workflow.CurrentNodeReference,
		workflowruntime.Controller,
	) (CurrentNodeScriptPublication, error)
}

type CurrentNodePublicationRunner interface {
	CurrentNodeScriptPublicationPreparation
	PrepareCurrentNode(context.Context, workflowstore.CurrentNodeStartContext, workflowruntime.TaskPromptDelivery) (CurrentNodePreparation, error)
}

type CurrentNodeScriptPublication interface {
	Publish(context.Context, func() error) (sessionruntime.ExecutionHandle, func(), error)
	Cancel()
}

type CurrentNodeControllerConfig struct {
	AgentConcurrency int
	Attention        CurrentNodeAttentionLifecycle
	ExecutionTargets CurrentNodeExecutionTargets
}

type CurrentNodeExecutionTargets interface {
	RestoreExecutionTarget(context.Context, workflow.ExecutionTargetRestoreRequest) error
}

type CurrentNodeAttentionLifecycle interface {
	PublishPendingInterruptedCurrentNode(context.Context, workflow.CurrentNodeReference)
	FinalizeTaskResolution(workflowstore.TaskAttentionResolution)
}

// CurrentNodeAutomaticIntent is volatile automatic work. It has a Current Node
// natural reference rather than a replacement execution identity.
type CurrentNodeAutomaticIntent = workflowstore.CurrentNodeAutomaticIntent

type currentNodeStore interface {
	PlanTaskStart(context.Context, workflow.TaskID, *workflowstore.ExecutionTargetCandidate) (workflowstore.TaskStartPlan, error)
	CommitTaskStart(context.Context, workflowstore.TaskStartPlan, []workflowstore.PlannedCurrentNodeSession) (workflowstore.StartTaskResult, error)
	PlanTaskResume(context.Context, workflow.TaskID, []workflow.CurrentNodeReference, *workflowstore.ExecutionTargetCandidate) (workflowstore.TaskResumePlan, error)
	CommitTaskResume(context.Context, workflowstore.TaskResumePlan, []workflowstore.PlannedCurrentNodeSession) (workflowstore.TaskResumeCommitResult, error)
	PlanManualMove(context.Context, workflowstore.ManualMovePreparation, *workflowstore.ExecutionTargetCandidate) (workflowstore.ManualMovePlan, error)
	CommitManualMove(context.Context, workflowstore.ManualMovePlan, []workflowstore.PlannedCurrentNodeSession) (workflowstore.ManualMoveResult, error)
	ListCurrentNodes(context.Context, workflow.TaskID, ...workflow.CurrentNodeReference) ([]workflow.CurrentNode, error)
	PreflightTaskResume(context.Context, workflow.TaskID, ...workflow.CurrentNodeReference) ([]workflowstore.CurrentNodeResumeClassification, error)
	AdmitCurrentNode(context.Context, workflow.CurrentNodeReference) (session.CommitReceipt, error)
	PendingApproval(context.Context, workflow.ApprovalID) (workflow.PendingApproval, error)
	PlanPendingApproval(context.Context, workflow.ApprovalID) (workflowstore.PendingApprovalPlan, error)
	CommitPendingApproval(context.Context, workflowstore.PendingApprovalPlan, []workflowstore.PlannedCurrentNodeSession) (workflowstore.PendingApprovalApplyResult, error)
	InterruptAdmittedCurrentNode(context.Context, workflow.CurrentNodeReference, workflow.CurrentNodeInterruptionReason, workflow.CurrentNodeInterruptionDetail) error
	InterruptCurrentNode(context.Context, workflow.CurrentNodeReference, workflow.CurrentNodeInterruptionReason, workflow.CurrentNodeInterruptionDetail) error
	PublishCurrentNodeInterruption(context.Context, workflow.CurrentNodeReference) error
	ReconcileTaskResume(context.Context, workflow.TaskID) error
	ReconcileCurrentNodeResume(context.Context, workflow.CurrentNodeReference) error
	PlanCurrentNodeCompletion(context.Context, workflowstore.CurrentNodeCompletionRequest) (workflowstore.CurrentNodeCompletionPlan, error)
	CommitCurrentNodeCompletion(context.Context, workflowstore.CurrentNodeCompletionPlan, []workflowstore.PlannedCurrentNodeSession) (workflowstore.CurrentNodeCompletionOutcome, error)
	ValidateCurrentNodeSessionBinding(context.Context, runtimeids.SessionID, workflow.CurrentNodeReference) error
	ResolveCurrentSessionNode(context.Context, runtimeids.SessionID) (*workflow.CurrentNode, error)
	CurrentNodeAwaitingApproval(context.Context, workflow.CurrentNodeReference) (bool, error)
	TaskExecutionScope(context.Context, workflow.TaskID) (workflowstore.TaskExecutionScope, error)
}

// CurrentNodeController is the sole workflowruntime.Controller. Its mutex,
// per-Task mutation coordinator, and Authority operations define the ordering
// for lifecycle, admission, interruption, and completion operations.
type CurrentNodeController struct {
	store            currentNodeStore
	runner           CurrentNodePublicationRunner
	authority        *sessionruntime.Authority
	mutations        *TaskMutationCoordinator
	attention        CurrentNodeAttentionLifecycle
	executionTargets CurrentNodeExecutionTargets

	agentConcurrency int
	workerContext    context.Context
	workerCancel     context.CancelFunc
	workerWake       chan struct{}
	workerWG         sync.WaitGroup
	admissionWG      sync.WaitGroup
	operationWG      sync.WaitGroup

	mu                  sync.Mutex
	closed              bool
	explicitQueue       []*currentNodeAdmission
	explicitInFlight    int
	automaticQueue      currentNodeAutomaticQueue
	admissions          map[workflow.CurrentNodeReferenceKey]*currentNodeAdmission
	agentCapacityActive int
	interrupts          currentNodeInterruptState
	workerErr           error
	lastAutomaticTask   *workflow.TaskID
	taskExecutionReads  atomic.Pointer[workflowTaskControllerReadSnapshot]
	lifecycleBarrier    sync.RWMutex
	closeMu             sync.Mutex
	closing             bool
}

func NewCurrentNodeController(
	store currentNodeStore,
	runner CurrentNodePublicationRunner,
	authority *sessionruntime.Authority,
	mutations *TaskMutationCoordinator,
	cfg CurrentNodeControllerConfig,
) (*CurrentNodeController, error) {
	if store == nil {
		return nil, errors.New("current node workflow store is required")
	}
	if runner == nil {
		return nil, errors.New("current node workflow runner is required")
	}
	if authority == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if mutations == nil {
		return nil, errors.New("task mutation coordinator is required")
	}
	if cfg.AgentConcurrency <= 0 {
		return nil, errors.New("workflow agent concurrency must be positive")
	}
	workerContext, workerCancel := context.WithCancel(context.Background())
	controller := &CurrentNodeController{
		store:            store,
		runner:           runner,
		authority:        authority,
		mutations:        mutations,
		attention:        cfg.Attention,
		executionTargets: cfg.ExecutionTargets,
		agentConcurrency: cfg.AgentConcurrency,
		workerContext:    workerContext,
		workerCancel:     workerCancel,
		workerWake:       make(chan struct{}, 1),
		admissions:       make(map[workflow.CurrentNodeReferenceKey]*currentNodeAdmission),
		interrupts:       newCurrentNodeInterruptState(),
	}
	controller.taskExecutionReads.Store(&workflowTaskControllerReadSnapshot{
		concurrencyQueued: map[workflow.TaskID][]workflow.CurrentNodeReference{},
		quiescence:        map[workflow.TaskID]bool{},
	})
	controller.workerWG.Add(1)
	go controller.runAdmissions()
	return controller, nil
}

func (c *CurrentNodeController) CompleteAgentCurrentNode(
	ctx context.Context,
	req workflowruntime.AgentCompletionRequest,
) (workflowruntime.CompletionResult, error) {
	return c.completeAgentCurrentNode(ctx, req)
}

func (c *CurrentNodeController) CompleteScriptCurrentNode(
	ctx context.Context,
	req workflowruntime.ScriptCompletionRequest,
) (workflowruntime.CompletionResult, error) {
	if req.ScopeID.IsZero() {
		return workflowruntime.CompletionResult{}, errors.New("Script completion requires an Exact Execution Scope")
	}
	return c.completeLiveCurrentNode(
		ctx,
		req.ScopeID,
		req.TransitionID,
		req.OutputValues,
		req.Commentary,
		func(commit func() (workflowruntime.CompletionResult, error)) (workflowruntime.CompletionResult, error) {
			return c.authority.CompleteFinalizingScript(req.ScopeID, commit)
		},
	)
}

func (c *CurrentNodeController) CompleteSessionCurrentNode(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	stepID runtimeids.StepID,
	transitionID string,
	outputValues map[string]string,
	commentary string,
) (workflowruntime.CompletionResult, error) {
	if c == nil {
		return workflowruntime.CompletionResult{}, errors.New("current node workflow controller is required")
	}
	handle, live := c.authority.SessionExecution(sessionID)
	if !live || handle.Scope().Kind() != sessionruntime.ExecutionScopeAgent {
		return workflowruntime.CompletionResult{}, sessionruntime.ErrExecutionNoLongerLive
	}
	return c.CompleteAgentCurrentNode(ctx, workflowruntime.AgentCompletionRequest{
		Provenance: workflowruntime.AgentCompletionProvenance{
			ScopeID: handle.Scope().ID(),
			StepID:  stepID,
		},
		SessionID:    sessionID,
		TransitionID: transitionID,
		OutputValues: outputValues,
		Commentary:   commentary,
	})
}

func (c *CurrentNodeController) completeAgentCurrentNode(
	ctx context.Context,
	req workflowruntime.AgentCompletionRequest,
) (workflowruntime.CompletionResult, error) {
	if c == nil {
		return workflowruntime.CompletionResult{}, errors.New("current node workflow controller is required")
	}
	if req.Provenance.ScopeID.IsZero() ||
		req.Provenance.StepID.IsZero() || req.SessionID.IsZero() {
		return workflowruntime.CompletionResult{}, errors.New("Agent completion requires Scope, Session, and Step provenance")
	}
	handle, live := c.authority.SessionExecution(req.SessionID)
	if !live || handle.Scope().Kind() != sessionruntime.ExecutionScopeAgent ||
		handle.Scope().ID() != req.Provenance.ScopeID {
		return workflowruntime.CompletionResult{}, sessionruntime.ErrExecutionNoLongerLive
	}
	return c.completeLiveCurrentNode(
		ctx,
		req.Provenance.ScopeID,
		req.TransitionID,
		req.OutputValues,
		req.Commentary,
		func(commit func() (workflowruntime.CompletionResult, error)) (workflowruntime.CompletionResult, error) {
			return c.authority.CompleteAgentStep(
				ctx,
				req.Provenance.ScopeID,
				req.Provenance.StepID,
				commit,
			)
		},
	)
}

func (c *CurrentNodeController) completeLiveCurrentNode(
	ctx context.Context,
	scopeID runtimeids.ExecutionScopeID,
	transitionID string,
	outputValues map[string]string,
	commentary string,
	validateAndCommit func(
		func() (workflowruntime.CompletionResult, error),
	) (workflowruntime.CompletionResult, error),
) (workflowruntime.CompletionResult, error) {
	handle, live := c.authority.ExecutionByScope(scopeID)
	if !live {
		return workflowruntime.CompletionResult{}, sessionruntime.ErrExecutionNoLongerLive
	}
	workflowRef, workflowScoped := handle.Scope().Workflow()
	if !workflowScoped {
		return workflowruntime.CompletionResult{}, sessionruntime.ErrExecutionNoLongerLive
	}
	sourceKey, err := workflowRef.CurrentNode.Key()
	if err != nil {
		return workflowruntime.CompletionResult{}, err
	}
	var result workflowruntime.CompletionResult
	err = c.RunTaskOperation(ctx, func(ctx context.Context) error {
		return c.runTaskMutation(ctx, workflowRef.CurrentNode.TaskID, func(ctx context.Context) error {
			plan, err := c.store.PlanCurrentNodeCompletion(ctx, workflowstore.CurrentNodeCompletionRequest{
				Source: workflowRef.CurrentNode, TransitionID: transitionID,
				OutputValues: outputValues, Commentary: commentary,
			})
			if err != nil {
				return err
			}
			contexts := plan.StartContexts()
			if err := c.restoreExecutionRoot(ctx, contexts); err != nil {
				return err
			}
			starts, sessions, err := c.prepareStarts(ctx, contexts, workflowruntime.TaskPromptDeliveryAssignment)
			if err != nil {
				return err
			}
			continuation := &currentNodeCompletionContinuation{controller: c}
			for index := range starts {
				key, err := starts[index].reference.Key()
				if err != nil {
					return err
				}
				starts[index].scheduling = workflow.CurrentNodeSchedulingReady
				starts[index].policy = currentNodeAdmissionAutomaticAgent
				if starts[index].nodeKind == workflow.NodeKindScript {
					starts[index].policy = currentNodeAdmissionAutomaticScript
				}
				continuation.admissions = append(continuation.admissions, &currentNodeAdmission{
					key: key, start: starts[index], stage: currentNodeAdmissionAssigning,
				})
			}
			committed, err := validateAndCommit(func() (workflowruntime.CompletionResult, error) {
				c.mu.Lock()
				if err := c.ensureAvailableLocked(); err != nil {
					c.mu.Unlock()
					return workflowruntime.CompletionResult{}, err
				}
				if c.interrupts.scopeFenced(scopeID) {
					c.mu.Unlock()
					return workflowruntime.CompletionResult{}, ErrTaskExecutionNotQuiescent
				}
				c.mu.Unlock()
				outcome, completionErr := c.store.CommitCurrentNodeCompletion(ctx, plan, sessions)
				if completionErr != nil {
					return workflowruntime.CompletionResult{}, completionErr
				}
				if !outcome.CommitReceipt.Committed {
					return workflowruntime.CompletionResult{}, errors.New("current node completion returned without a committed mutation")
				}
				return workflowruntime.CompletionResult{
					TransitionID:    workflow.TransitionID(transitionID),
					State:           workflowruntime.CompletionStateApplied,
					CommittedResult: outcome.CurrentNodeCompletionResult,
					Diagnostic:      outcome.PostCommitDiagnostic,
					Continuation:    continuation,
				}, nil
			})
			if err != nil {
				return err
			}
			if !committed.IsApplied() {
				return errors.New("current node completion returned without an applied result")
			}
			c.mu.Lock()
			// A fast scope can finish before its startup worker returns.
			// Exact completion retires that admission so a self-loop can queue.
			if admission := c.admissions[sourceKey]; admission != nil && admission.stage == currentNodeAdmissionStarting {
				delete(c.admissions, sourceKey)
			}
			// Interrupt must see every committed successor before assignment
			// delivery can let any sibling start.
			for _, admission := range continuation.admissions {
				c.admissions[admission.key] = admission
			}
			c.mu.Unlock()
			result = committed
			return nil
		})
	})
	return result, err
}

func (c *CurrentNodeController) restoreExecutionRoot(ctx context.Context, inputs []workflowstore.CurrentNodeStartContext) error {
	if len(inputs) == 0 || inputs[0].ExecutionRoot == nil || inputs[0].ExecutionRoot.Managed == nil {
		return nil
	}
	if c.executionTargets == nil {
		return errors.New("managed Workflow execution requires execution target preparation")
	}
	err := c.executionTargets.RestoreExecutionTarget(ctx, workflow.ExecutionTargetRestoreRequest{TaskID: inputs[0].Task.ID})
	var unavailable *serverapi.WorkflowLockedExecutionTargetError
	if errors.As(err, &unavailable) {
		return NewTaskStartPreparationError(err, workflow.CurrentNodeInterruptionDetail{
			Code:                               "workflow_original_target_unavailable",
			OriginalExecutionTargetUnavailable: serverapi.WorkflowLockedTargetDetails(unavailable.Cause),
		})
	}
	return err
}

type currentNodeCompletionContinuation struct {
	controller *CurrentNodeController
	admissions []*currentNodeAdmission
}

func (p *currentNodeCompletionContinuation) Continue(
	ctx context.Context,
	preparationErr error,
) error {
	c := p.controller
	ctx = context.WithoutCancel(ctx)
	if len(p.admissions) == 0 {
		c.wakeAdmissionWorker()
		return preparationErr
	}
	if preparationErr != nil {
		return c.failAssignments(ctx, p.admissions, preparationErr)
	}
	diagnostics := make([]error, len(p.admissions))
	var branches sync.WaitGroup
	branches.Add(len(p.admissions))
	for i, admission := range p.admissions {
		go func() {
			defer branches.Done()
			start := admission.start
			if start.nodeKind == workflow.NodeKindAgent {
				launch, err := start.assignment(ctx)
				diagnostics[i] = err
				if launch == nil {
					diagnostics[i] = c.failAssignments(ctx, []*currentNodeAdmission{admission}, err)
					return
				}
			}
			c.enqueueAutomaticStart(admission)
		}()
	}
	branches.Wait()
	return errors.Join(diagnostics...)
}

func (c *CurrentNodeController) releaseAgentCapacity(lease *currentNodeAgentCapacityLease) {
	if c == nil || lease == nil {
		return
	}
	c.mu.Lock()
	c.releaseAgentCapacityLocked(lease)
	closed := c.closed || c.closing
	c.mu.Unlock()
	if !closed {
		c.wakeAdmissionWorker()
	}
}

func (c *CurrentNodeController) RecordProtocolViolation(ctx context.Context, req workflowruntime.ViolationRequest) (workflowruntime.ViolationResult, error) {
	count, interrupted, err := c.authority.RecordWorkflowProtocolViolation(req.ScopeID, req.MaxCount)
	if err != nil {
		return workflowruntime.ViolationResult{}, err
	}
	result := workflowruntime.ViolationResult{Count: count, Interrupted: interrupted}
	if result.Interrupted {
		if err := c.FailCurrentNodeScope(ctx, req.ScopeID, reasonProtocolViolationCap, workflowProtocolViolationCause(req)); err != nil {
			return workflowruntime.ViolationResult{}, err
		}
	}
	return result, nil
}

func workflowProtocolViolationCause(req workflowruntime.ViolationRequest) error {
	if req.Detail != "" {
		return errors.New(req.Detail)
	}
	return errors.New("workflow protocol violation budget exhausted")
}

func (c *CurrentNodeController) ResetProtocolViolationBudget(ctx context.Context, req workflowruntime.ViolationResetRequest) error {
	return c.authority.ResetWorkflowProtocolViolationBudget(req.ScopeID)
}

func (c *CurrentNodeController) FailCurrentNodeScope(
	ctx context.Context,
	scopeID runtimeids.ExecutionScopeID,
	reason workflow.CurrentNodeInterruptionReason,
	cause error,
) error {
	detail := workflow.NewCurrentNodeInterruptionDetail(string(reason), cause)
	handle, live := c.authority.ExecutionByScope(scopeID)
	if !live {
		return sessionruntime.ErrExecutionNoLongerLive
	}
	workflowRef, workflowScoped := handle.Scope().Workflow()
	if !workflowScoped {
		return sessionruntime.ErrExecutionNoLongerLive
	}
	reference := workflowRef.CurrentNode
	if err := c.runTaskMutation(ctx, reference.TaskID, func(ctx context.Context) error {
		return c.authority.WithExactExecution(handle, func() error {
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return errors.New("current node workflow controller is closed")
			}
			if c.interrupts.scopeFenced(scopeID) {
				c.mu.Unlock()
				return ErrTaskExecutionNotQuiescent
			}
			c.mu.Unlock()
			return c.store.InterruptAdmittedCurrentNode(ctx, reference, reason, detail)
		})
	}); err != nil {
		return err
	}
	handle.RequestStop()
	return c.publishCurrentNodeInterruptions(context.WithoutCancel(ctx), []workflow.CurrentNodeReference{reference}, reason)
}

func (c *CurrentNodeController) Close() error {
	if c == nil {
		return nil
	}
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closing = true
	c.mu.Unlock()
	c.workerCancel()
	// Accepted operations can be waiting for execution finalizers that need
	// lifecycle reads. Drain them before placing an exclusive barrier writer.
	c.operationWG.Wait()
	c.lifecycleBarrier.Lock()
	c.mu.Lock()
	c.closed = true
	c.closing = false
	for key, admission := range c.admissions {
		if admission.stage == currentNodeAdmissionQueued || admission.stage == currentNodeAdmissionAssigning {
			delete(c.admissions, key)
			admission.start.completion.resolve(nil, errors.New("current node workflow controller shut down before admission"))
		}
	}
	c.explicitQueue = nil
	c.automaticQueue.clear()
	c.mu.Unlock()
	c.lifecycleBarrier.Unlock()

	stopErr := c.authority.StopWorkflowExecutions(context.Background())
	c.workerWG.Wait()
	c.admissionWG.Wait()
	c.mu.Lock()
	workerErr := c.workerErr
	c.mu.Unlock()
	return errors.Join(stopErr, workerErr)
}

func (c *CurrentNodeController) runTaskMutation(
	ctx context.Context,
	taskID workflow.TaskID,
	operation func(context.Context) error,
) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	active, _ := ctx.Value(currentNodeLifecycleContextKey{}).(*CurrentNodeController)
	if active == c {
		return c.mutations.Run(ctx, taskID, operation)
	}
	c.lifecycleBarrier.RLock()
	defer c.lifecycleBarrier.RUnlock()
	c.mu.Lock()
	closed := c.closed || c.closing
	c.mu.Unlock()
	if closed {
		return errors.New("current node workflow controller is closed")
	}
	return c.mutations.Run(ctx, taskID, func(ctx context.Context) error {
		return operation(context.WithValue(ctx, currentNodeLifecycleContextKey{}, c))
	})
}

func (c *CurrentNodeController) runTaskMutations(
	ctx context.Context,
	taskIDs []workflow.TaskID,
	operation func(context.Context) error,
) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	unique := make([]workflow.TaskID, 0, len(taskIDs))
	seen := make(map[workflow.TaskID]struct{}, len(taskIDs))
	for _, taskID := range taskIDs {
		if _, exists := seen[taskID]; exists {
			continue
		}
		seen[taskID] = struct{}{}
		unique = append(unique, taskID)
	}
	active, _ := ctx.Value(currentNodeLifecycleContextKey{}).(*CurrentNodeController)
	if active == c {
		return c.mutations.RunMany(ctx, unique, operation)
	}
	c.lifecycleBarrier.RLock()
	defer c.lifecycleBarrier.RUnlock()
	c.mu.Lock()
	closed := c.closed || c.closing
	c.mu.Unlock()
	if closed {
		return errors.New("current node workflow controller is closed")
	}
	return c.mutations.RunMany(ctx, unique, func(ctx context.Context) error {
		return operation(context.WithValue(ctx, currentNodeLifecycleContextKey{}, c))
	})
}

type currentNodeLifecycleContextKey struct{}

func runCurrentNodeTaskMutation[T any](
	ctx context.Context,
	controller *CurrentNodeController,
	taskID workflow.TaskID,
	operation func(context.Context) (T, error),
) (T, error) {
	var result T
	err := controller.runTaskMutation(ctx, taskID, func(ctx context.Context) error {
		var err error
		result, err = operation(ctx)
		return err
	})
	return result, err
}

var _ workflowruntime.Controller = (*CurrentNodeController)(nil)
