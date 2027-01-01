package sessionruntime

import (
	"context"
	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"errors"
	"fmt"
	"sync"
)

type AgentRuntimeBridge struct {
	authority *Authority
	resource  runtimeids.SessionResourceRef
}

func (b AgentRuntimeBridge) WithEngine(ctx context.Context, callback func(context.Context, *runtime.Engine) error) error {
	if b.authority == nil {
		return errors.New("agent runtime bridge is uninitialized")
	}
	return b.authority.WithRuntime(ctx, b.resource, callback)
}

type AgentRunner func(context.Context, ExecutionScope, AgentRuntimeBridge) error

type ExecutionAskHandler func(context.Context, ExecutionScope, tools.AskQuestionRequest) (tools.AskQuestionResolution, error)

type AgentExecutionRequest struct {
	Descriptor session.SessionDescriptor
	Runtime    *AgentRuntimePlan
	Workflow   *WorkflowAgentExecution
	Resource   AgentResourceSelection
	Ask        ExecutionAskHandler
	Runner     AgentRunner
}

type WorkflowAgentExecution struct {
	Reference WorkflowExecutionRef
	// Config is absent during pre-assignment compaction, which is Workflow
	// scoped but must retain the outgoing Session's request configuration.
	Config   *workflowruntime.CurrentNodeExecutionConfig
	OnRetire func()
}

func (a *Authority) StartAgentExecution(ctx context.Context, request AgentExecutionRequest) (ExecutionHandle, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if err := request.Descriptor.Validate(); err != nil {
		return nil, err
	}
	sessionID := request.Descriptor.SessionID()
	if request.Resource == nil {
		return nil, errors.New("agent resource selection is required")
	}
	if request.Runner == nil {
		return nil, errors.New("agent runner is required")
	}
	var handle ExecutionHandle
	err := a.withActivationAdmission(ctx, sessionID, func() error {
		var err error
		handle, err = a.startAgentExecutionUnderAdmission(ctx, request)
		return err
	})
	return handle, err
}

func (a *Authority) startAgentExecutionUnderAdmission(
	ctx context.Context,
	request AgentExecutionRequest,
) (ExecutionHandle, error) {
	resource, err := a.selectResource(ctx, request.Descriptor, request.Runtime, request.Resource, nil)
	if err != nil {
		return nil, err
	}
	execution, err := a.publishAgentExecution(resource, request.Workflow, request.Ask, executionAccepted)
	if err != nil {
		return nil, err
	}
	go func() {
		runErr := request.Runner(execution.ctx, execution.scope, AgentRuntimeBridge{
			authority: a,
			resource:  resource.ref,
		})
		execution.finish(runErr, nil)
	}()
	return execution, nil
}

func (a *Authority) publishAgentExecution(resource *agentResource, workflow *WorkflowAgentExecution, askHandler ExecutionAskHandler, admission executionAdmission) (*execution, error) {
	return a.prepareAgentExecution(resource, workflow, askHandler, admission, nil)
}

type preparedExecutionCommit func(*execution, func()) error

func (a *Authority) prepareAgentExecution(resource *agentResource, workflow *WorkflowAgentExecution, askHandler ExecutionAskHandler, admission executionAdmission, commit preparedExecutionCommit) (*execution, error) {
	sessionID := resource.ref.SessionID()
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, ErrAuthorityClosed
	}
	var workflowRef *WorkflowExecutionRef
	if workflow != nil {
		if err := workflow.Reference.Validate(); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		if err := validateWorkflowAgentExecution(workflow); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		ref := workflow.Reference
		workflowRef = &ref
		if a.workflowExecutionByCurrentNodeLocked(ref) != nil {
			a.mu.Unlock()
			return nil, fmt.Errorf("workflow current node %v is already live", ref.CurrentNode)
		}
	}
	resource.mu.Lock()
	if resource.current != nil {
		resource.mu.Unlock()
		a.mu.Unlock()
		return nil, errors.Join(ErrSessionRunActive, fmt.Errorf("session %s already has an agent execution", sessionID))
	}
	if workflowRef == nil && resource.engine.CurrentNodeExecutionConfigured() {
		resource.mu.Unlock()
		a.mu.Unlock()
		return nil, errors.Join(
			ErrSessionWorkflowActivationActive,
			fmt.Errorf("session %s cannot start an ordinary execution while its workflow activation remains active", sessionID),
		)
	}
	if resource.rejectsNewUseLocked() {
		resource.mu.Unlock()
		a.mu.Unlock()
		return nil, resource.unavailable()
	}
	scopeID := runtimeids.NewExecutionScopeID()
	scope := newAgentExecutionScope(scopeID, resource.ref, workflowRef)
	var workflowBinding *runtime.CurrentNodeExecutionBinding
	if workflow != nil && workflow.Config != nil {
		config := *workflow.Config
		config.ScopeID = scopeID
		var err error
		workflowBinding, err = resource.engine.BindCurrentNodeExecution(&config)
		if err != nil {
			resource.mu.Unlock()
			a.mu.Unlock()
			return nil, fmt.Errorf("bind workflow current node execution: %w", err)
		}
	}
	correlation, err := runtimeids.NewExecutionCorrelation(scope.ID(), resource.ref.Generation())
	if err != nil {
		bindingErr := workflowBinding.Close()
		resource.mu.Unlock()
		a.mu.Unlock()
		return nil, errors.Join(a.invariant(
			"create Agent execution correlation",
			fmt.Errorf("scope=%s resource=%v: %w", scope.ID(), resource.ref, err),
		), bindingErr)
	}
	if resource.localTools != nil {
		if err := resource.localTools.BindExecutionCorrelation(&correlation); err != nil {
			bindingErr := workflowBinding.Close()
			resource.mu.Unlock()
			a.mu.Unlock()
			return nil, errors.Join(fmt.Errorf("bind agent execution correlation: %w", err), bindingErr)
		}
	}
	runCtx, cancel := context.WithCancel(resource.ctx)
	execution := &execution{
		authority: a,
		resource:  resource,
		scope:     scope,
		ctx:       runCtx,
		cancel:    cancel,
		done:      make(chan struct{}),
		prompts:   newExecutionPromptStore(scope, a.options.PromptFeed),
		workflow:  workflowBinding,
		phase:     executionPhaseRunning,
		admission: admission,
	}
	if workflow != nil {
		execution.onRetire = workflow.OnRetire
	}
	register := func() {
		if resource.askBroker != nil {
			if askHandler == nil {
				askHandler = func(ctx context.Context, scope ExecutionScope, req tools.AskQuestionRequest) (tools.AskQuestionResolution, error) {
					return a.AwaitPromptResolution(ctx, scope.ID(), req)
				}
			}
			resource.askBroker.SetLifecycleAskHandler(func(ctx context.Context, req tools.AskQuestionRequest) (tools.AskQuestionResolution, error) {
				return askHandler(ctx, execution.scope, req)
			})
		}
		// The pin covers cleanup through the final log write, beyond current membership.
		resource.pins++
		resource.current = execution
		if admission == executionAccepted {
			resource.idleDeadline = nil
		}
		resource.signalLocked()
		a.byScope[scope.ID()] = execution
	}
	if commit == nil {
		register()
		resource.mu.Unlock()
		a.mu.Unlock()
		return execution, nil
	}
	resource.mu.Unlock()
	a.mu.Unlock()
	var registered bool
	err = commit(execution, func() {
		a.mu.Lock()
		resource.mu.Lock()
		register()
		registered = true
		resource.mu.Unlock()
		a.mu.Unlock()
	})
	if !registered {
		cancel()
		if resource.localTools != nil {
			err = errors.Join(err, resource.localTools.BindExecutionCorrelation(nil))
		}
		err = errors.Join(err, workflowBinding.Close())
		return nil, err
	}
	return execution, err
}

func validateWorkflowAgentExecution(request *WorkflowAgentExecution) error {
	if request == nil {
		return nil
	}
	if request.Config == nil {
		return nil
	}
	if !request.Config.Instructions.CurrentNode.Equal(request.Reference.CurrentNode) {
		return errors.New("workflow runtime config does not match execution current node")
	}
	return nil
}

type turnAdmission struct {
	resource *agentResource
	current  *execution
	release  func()
}

type turnAdmissionWait struct {
	wait func(context.Context) error
}

func (*turnAdmissionWait) Error() string { return "waiting for turn admission" }

func (a *Authority) admitSession(ctx context.Context, sessionID runtimeids.SessionID) (func(), error) {
	return a.acquireSessionAdmission(ctx, sessionID, false)
}

func (a *Authority) acquireSessionAdmission(ctx context.Context, sessionID runtimeids.SessionID, try bool) (func(), error) {
	var gate *sessionAdmissionGate
	if try {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		gate = a.tryLockSession(sessionID)
		if gate == nil {
			return nil, &turnAdmissionWait{wait: func(ctx context.Context) error {
				gate, err := a.lockSession(ctx, sessionID)
				if err != nil {
					return err
				}
				gate.unlock()
				return nil
			}}
		}
	} else {
		var err error
		gate, err = a.lockSession(ctx, sessionID)
		if err != nil {
			return nil, err
		}
	}
	if len(gate.blocks) != 0 {
		gate.unlock()
		return nil, sessionStartsBlockedError(sessionID)
	}
	return gate.unlock, nil
}

// Turn joining and execution removal share the turn lock, inside the Session gate.
func (a *Authority) admitCurrentTurn(ctx context.Context, sessionID runtimeids.SessionID) (*turnAdmission, error) {
	return a.acquireCurrentTurn(ctx, sessionID, false)
}

func (a *Authority) acquireCurrentTurn(ctx context.Context, sessionID runtimeids.SessionID, try bool) (*turnAdmission, error) {
	releaseGate, err := a.acquireSessionAdmission(ctx, sessionID, try)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	resource := a.resources[sessionID]
	a.mu.Unlock()
	var current *execution
	if resource != nil {
		if try {
			if !resource.turnMu.TryAcquire(1) {
				releaseGate()
				return nil, &turnAdmissionWait{wait: func(ctx context.Context) error {
					if err := resource.turnMu.Acquire(ctx, 1); err != nil {
						return context.Cause(ctx)
					}
					resource.unlockTurn()
					return nil
				}}
			}
		} else {
			resource.lockTurn()
		}
		resource.mu.Lock()
		current = resource.current
		resource.mu.Unlock()
	}
	return &turnAdmission{resource: resource, current: current, release: sync.OnceFunc(func() {
		if resource != nil {
			resource.unlockTurn()
		}
		releaseGate()
	})}, nil
}

type prepareExecution func(context.Context, runtimeids.SessionID) (ExecutionHandle, error)

func (a *Authority) admitAgentTurn(ctx context.Context, sessionID runtimeids.SessionID, prepare prepareExecution) (*turnAdmission, error) {
	for {
		var expected ExecutionHandle
		if prepare != nil {
			var err error
			expected, err = prepare(ctx, sessionID)
			if errors.Is(err, ErrExecutionNoLongerLive) {
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		admission, err := a.admitCurrentTurn(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		current := admission.current
		if current != nil && context.Cause(current.ctx) != nil {
			admission.release()
			if err := current.awaitDone(ctx); err != nil {
				return nil, err
			}
			continue
		}
		if expected != nil && (current == nil || current.scope.ID() != expected.Scope().ID()) {
			admission.release()
			continue
		}
		return admission, nil
	}
}

type agentTurnResult struct {
	accepted bool
	err      error
	owner    *execution
}

func (r agentTurnResult) retry(ctx context.Context) (bool, error) {
	if r.accepted || r.owner == nil {
		return false, r.err
	}
	var unavailable *runtime.LiveRunAdmissionUnavailable
	if errors.As(r.err, &unavailable) {
		return true, unavailable.Wait(ctx, r.owner.done)
	}
	if r.err == context.Canceled && context.Cause(r.owner.ctx) != nil && context.Cause(ctx) == nil {
		return true, r.owner.awaitDone(ctx)
	}
	return false, r.err
}

type turnOperation func(context.Context, *runtime.Engine, runtimeids.ExecutionScopeID, runtime.CommandAcceptance) error

func (a *turnAdmission) submit(
	ctx context.Context,
	accept runtime.CommandAcceptance,
	run turnOperation,
) agentTurnResult {
	defer a.release()
	current := a.current
	if current == nil {
		var err error
		current, err = a.resource.authority.publishAgentExecution(a.resource, nil, nil, executionProvisional)
		if err != nil {
			return agentTurnResult{err: err}
		}
	}
	a.resource.mu.Lock()
	notification := a.resource.changed
	a.resource.mu.Unlock()
	result := agentTurnResult{owner: current}
	admit := func(commit func() (bool, error)) (bool, error) {
		committed, err := accept(func() (bool, error) {
			if err := context.Cause(current.ctx); err != nil {
				return false, err
			}
			return commit()
		})
		if committed {
			result.accepted = true
			a.release()
		}
		return committed, err
	}
	runCtx, cancel := context.WithCancel(current.ctx)
	stop := context.AfterFunc(ctx, func() {
		cancel()
		if a.current == nil {
			a.release()
		}
	})
	result.err = a.resource.withEngine(runCtx, func(ctxRun context.Context, engine *runtime.Engine) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := context.Cause(ctxRun); err != nil {
			return err
		}
		return run(ctxRun, engine, current.scope.ID(), admit)
	})
	stop()
	cancel()
	a.release()
	if a.current == nil {
		// A provisional operation owns the execution until it can hand off
		// scheduled model work to the Runtime.
		if result.err == nil && current.hasScheduledModelWork() {
			go current.finish(nil, nil)
		} else {
			current.finish(result.err, nil)
			result.err = current.runErr
		}
		return result
	}
	var unavailable *runtime.LiveRunAdmissionUnavailable
	if errors.Is(result.err, runtime.ErrNoActiveLiveRun) && !errors.As(result.err, &unavailable) {
		result.err = &runtime.LiveRunAdmissionUnavailable{Ready: notification}
	}
	return result
}

func commitContinuation(commit func() (bool, error)) (bool, error) { return commit() }

// ContinuationInput is prepared outside Task admission. Resource identifies
// the generation selected for an ordinary candidate.
type ContinuationInput struct {
	Session     runtimeids.SessionID
	Resource    *runtimeids.SessionResourceRef
	Idle        bool
	HeadlessRun bool
	Workflow    *WorkflowSteerTarget
	Observe     func(runtime.Event)
	Message     runtime.QueuedUserInput
	Agent       *runtime.AgentSteer
	Capture     *runtime.QueuedInputCapture
}

type AcceptedContinuation struct {
	ExecutionHandle
	Item         runtime.QueuedUserMessage
	Capture      *runtime.QueuedInputCapture
	Started      bool
	SessionName  *string
	StopProgress func()
	engine       *runtime.Engine
}

func (r *AcceptedContinuation) ReportPromptHistoryPersistError(reason string) {
	r.engine.ReportPromptHistoryPersistError(reason)
}

func (a *Authority) AcceptContinuation(ctx context.Context, input ContinuationInput) (*AcceptedContinuation, bool, error) {
	for {
		var receipt *AcceptedContinuation
		var changed bool
		attempt := func(ctx context.Context) error {
			admission, err := a.acquireCurrentTurn(ctx, input.Session, true)
			if err != nil {
				return err
			}
			defer admission.release()
			current := admission.current
			if input.Workflow != nil {
				if current == nil || current != input.Workflow.workflow.Handle || context.Cause(current.ctx) != nil {
					return ErrExecutionNoLongerLive
				}
			} else if current != nil {
				if _, scoped := current.scope.Workflow(); scoped {
					return serverapi.ErrWorkflowSteerScopeClosed
				}
				if context.Cause(current.ctx) != nil {
					return &turnAdmissionWait{wait: current.awaitDone}
				}
			}
			if input.Idle {
				if current != nil || input.Resource == nil || admission.resource == nil || *input.Resource != admission.resource.ref {
					changed = true
					return nil
				}
				receipt, err = a.acceptIdleContinuation(ctx, admission.resource, input)
				return err
			}
			if current == nil || input.Workflow == nil && (input.Resource == nil || *input.Resource != admission.resource.ref) {
				changed = true
				return nil
			}
			accepted := &AcceptedContinuation{Started: input.Workflow != nil && input.Workflow.workflow.Resumed, Capture: input.Capture}
			result := admission.submit(ctx, commitContinuation, func(ctx context.Context, engine *runtime.Engine, _ runtimeids.ExecutionScopeID, accept runtime.CommandAcceptance) error {
				if input.Workflow != nil {
					accept = a.workflowContinuationAcceptance(current, engine, accept)
					if _, err := accept(func() (bool, error) { return false, nil }); err != nil {
						return err
					}
				}
				acceptObserved := func(commit func() (bool, error)) (bool, error) {
					return accept(func() (bool, error) {
						if input.Observe != nil {
							accepted.StopProgress = admission.resource.observeExecutionEvents(current.scope.ID(), input.Observe)
						}
						return commit()
					})
				}
				scope := current.scope.ID()
				accepted.Item, err = engine.QueueSteerForActiveRun(ctx, input.Message.ID, input.Message.ExecutionText, input.Agent, runtime.QueueInputOwner{Scope: &scope, Capture: input.Capture}, acceptObserved)
				accepted.SessionName, accepted.engine = engine.SessionName(), engine
				return err
			})
			if result.accepted {
				accepted.ExecutionHandle = result.owner
				receipt = accepted
				return result.err
			}
			if accepted.StopProgress != nil {
				accepted.StopProgress()
			}
			if context.Cause(current.ctx) != nil {
				if input.Workflow != nil {
					return ErrExecutionNoLongerLive
				}
				return &turnAdmissionWait{wait: current.awaitDone}
			}
			var unavailable *runtime.LiveRunAdmissionUnavailable
			if errors.As(result.err, &unavailable) {
				return &turnAdmissionWait{wait: func(ctx context.Context) error {
					return unavailable.Wait(ctx, current.done)
				}}
			}
			if result.err == nil {
				return errors.New("continuation returned without accepting input")
			}
			return result.err
		}
		var err error
		if owner := a.workflowSessionOwner(); owner != nil && input.Workflow == nil {
			err = owner.AdmitOrdinarySteer(ctx, input.Session, attempt)
		} else {
			err = attempt(ctx)
		}
		if wait, waiting := err.(*turnAdmissionWait); waiting {
			if err := wait.wait(ctx); err != nil {
				return nil, false, err
			}
			continue
		}
		if input.Workflow != nil && errors.Is(err, ErrExecutionNoLongerLive) {
			handle := input.Workflow.workflow.Handle
			if receipt == nil && input.Capture != nil && input.Workflow.caller == HumanLiveSteer {
				if selected, ok := handle.(*execution); ok && selected.ctx.Err() != nil {
					return nil, true, nil
				}
			}
			ref, _ := handle.Scope().Workflow()
			err = a.rejectSelectedWorkflowSteer(ctx, input.Session, input.Workflow.caller, ref.CurrentNode)
		}
		return receipt, changed, err
	}
}

func (a *Authority) PrepareIdleContinuation(ctx context.Context, id runtimeids.SessionID, request AgentExecutionRequest) (*runtimeids.SessionResourceRef, error) {
	for {
		release, err := a.admitSession(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, live := a.SessionExecution(id); live {
			release()
			return nil, nil
		}
		resource, err := a.selectResource(ctx, request.Descriptor, request.Runtime, request.Resource, nil)
		release()
		if wait, busy := err.(*replacementWait); busy {
			if err := wait.untilChange(ctx); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return &resource.ref, nil
	}
}

func (a *Authority) acceptIdleContinuation(ctx context.Context, resource *agentResource, input ContinuationInput) (*AcceptedContinuation, error) {
	receipt := &AcceptedContinuation{Started: true, Capture: input.Capture}
	execution, err := a.prepareAgentExecution(resource, nil, nil, executionAccepted, func(prepared *execution, register func()) error {
		return resource.withEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
			scope := prepared.scope.ID()
			owner := runtime.QueueInputOwner{Scope: &scope, Capture: input.Capture, HeadlessRun: input.HeadlessRun}
			item, err := engine.AdmitExecutionInput(ctx, runtimeinput.PendingWorkLaneSteer, input.Message, input.Agent, owner, func(commit func() (bool, error)) (bool, error) {
				if err := context.Cause(prepared.ctx); err != nil {
					return false, err
				}
				accepted, err := commit()
				if accepted {
					if input.Observe != nil {
						receipt.StopProgress = resource.observeExecutionEvents(prepared.scope.ID(), input.Observe)
					}
					register()
				}
				return accepted, err
			})
			receipt.Item = item
			receipt.SessionName, receipt.engine = engine.SessionName(), engine
			return err
		})
	})
	if execution == nil {
		if err == nil {
			err = errors.New("idle continuation returned without accepting input")
		}
		return nil, err
	}
	go execution.finish(err, nil)
	receipt.ExecutionHandle = execution
	return receipt, err
}

func (a *Authority) workflowContinuationAcceptance(current *execution, engine *runtime.Engine, accept runtime.CommandAcceptance) runtime.CommandAcceptance {
	return func(commit func() (bool, error)) (accepted bool, err error) {
		err = a.WithExactExecution(current, func() error {
			current.prompts.mu.RLock()
			closed := current.prompts.closed
			current.prompts.mu.RUnlock()
			if closed || context.Cause(current.ctx) != nil || engine.WorkflowCompleted() {
				return ErrExecutionNoLongerLive
			}
			var err error
			accepted, err = accept(commit)
			return err
		})
		return accepted, err
	}
}

func (a *Authority) RunCurrentTurn(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	accept runtime.CommandAcceptance,
	run func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error,
) error {
	return a.runCurrentTurn(ctx, descriptor, accept, nil, func(ctx context.Context, engine *runtime.Engine, _ runtimeids.ExecutionScopeID, accept runtime.CommandAcceptance) error {
		return run(ctx, engine, accept)
	})
}

func (a *Authority) runCurrentTurn(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	accept runtime.CommandAcceptance,
	prepare prepareExecution,
	run turnOperation,
) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := descriptor.Validate(); err != nil {
		return err
	}
	if accept == nil {
		return errors.New("turn acceptance is required")
	}
	if run == nil {
		return errors.New("turn callback is required")
	}
	for {
		admission, err := a.admitAgentTurn(ctx, descriptor.SessionID(), prepare)
		if err != nil {
			return err
		}
		if admission.resource == nil {
			admission.release()
			return runtimeUnavailableErr(descriptor.SessionID().String())
		}
		result := admission.submit(ctx, accept, run)
		if retry, err := result.retry(ctx); !retry || err != nil {
			return err
		}
	}
}

func (a *Authority) runIdleAgentTurn(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	accept runtime.CommandAcceptance,
	run func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error,
) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if err := descriptor.Validate(); err != nil {
		return err
	}
	if accept == nil || run == nil {
		return errors.New("agent turn acceptance and operation are required")
	}
	admission, err := a.admitCurrentTurn(ctx, descriptor.SessionID())
	if err != nil {
		return err
	}
	if admission.current != nil {
		admission.release()
		return ErrSessionRunActive
	}
	if admission.resource == nil {
		admission.release()
		return runtimeUnavailableErr(descriptor.SessionID().String())
	}
	return admission.submit(ctx, accept, func(ctx context.Context, engine *runtime.Engine, _ runtimeids.ExecutionScopeID, accept runtime.CommandAcceptance) error {
		return run(ctx, engine, accept)
	}).err
}
