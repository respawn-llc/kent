package sessionruntime

import (
	"context"
	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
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
		prompts:   newExecutionPromptStore(a, scope, a.options.PromptFeed),
		workflow:  workflowBinding,
		phase:     executionPhaseRunning,
		admission: admission,
	}
	if workflow != nil {
		execution.onRetire = workflow.OnRetire
	}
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
	resource.mu.Unlock()
	a.byScope[scope.ID()] = execution
	a.mu.Unlock()
	return execution, nil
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

func (a *Authority) admitSession(ctx context.Context, sessionID runtimeids.SessionID) (func(), error) {
	gate, releaseReference := a.gateFor(sessionID)
	if err := gate.lock.LockContext(ctx); err != nil {
		releaseReference()
		return nil, err
	}
	if len(gate.blocks) != 0 {
		gate.lock.Unlock()
		releaseReference()
		return nil, sessionStartsBlockedError(sessionID)
	}
	return func() {
		gate.lock.Unlock()
		releaseReference()
	}, nil
}

// Turn joining and execution removal share the turn lock, inside the Session gate.
func (a *Authority) admitCurrentTurn(ctx context.Context, sessionID runtimeids.SessionID) (*turnAdmission, error) {
	releaseGate, err := a.admitSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	resource := a.resources[sessionID]
	a.mu.Unlock()
	var current *execution
	if resource != nil {
		resource.turnMu.Lock()
		resource.mu.Lock()
		current = resource.current
		resource.mu.Unlock()
	}
	return &turnAdmission{resource: resource, current: current, release: sync.OnceFunc(func() {
		if resource != nil {
			resource.turnMu.Unlock()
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

type turnOperation func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error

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
		return run(ctxRun, engine, admit)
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

// ContinueAgentExecution chooses active steering or idle launch at the same
// boundary as RunCurrentTurn. changed asks the caller to refresh preparation
// outside the joining locks; no input has been accepted in that case.
type ContinuationCandidate interface {
	continuationCandidate()
}

type ActiveContinuation struct {
	Resource runtimeids.SessionResourceRef
	Join     func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error
}

func (ActiveContinuation) continuationCandidate() {}

type IdleContinuation struct {
	Request AgentExecutionRequest
}

func (IdleContinuation) continuationCandidate() {}

type ActiveSteerContinuation struct{ ActiveContinuation }

type IdleSteerContinuation struct {
	IdleContinuation
	Accept func(context.Context, ExecutionHandle) error
}

type WorkflowContinuation struct {
	Target *WorkflowSteerTarget
	Join   func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error
}

func (WorkflowContinuation) continuationCandidate() {}

func commitContinuation(commit func() (bool, error)) (bool, error) { return commit() }

func (a *Authority) ContinueAgentExecution(ctx context.Context, candidate ContinuationCandidate) (handle ExecutionHandle, changed bool, err error) {
	if a == nil {
		return nil, false, errors.New("session runtime authority is required")
	}
	switch candidate := candidate.(type) {
	case WorkflowContinuation:
		handle, err := a.continueWorkflowExecution(ctx, candidate)
		return handle, false, err
	case ActiveSteerContinuation:
		return a.continueOrdinarySteer(ctx, candidate.Resource.SessionID(), candidate.ActiveContinuation, nil)
	case IdleSteerContinuation:
		if candidate.Accept == nil {
			return nil, false, errors.New("idle Steer acceptance is required")
		}
		return a.continueOrdinarySteer(ctx, candidate.Request.Descriptor.SessionID(), candidate.IdleContinuation, candidate.Accept)
	default:
		return a.continueAgentExecution(ctx, candidate, false)
	}
}

func (a *Authority) continueOrdinarySteer(ctx context.Context, id runtimeids.SessionID, candidate ContinuationCandidate, acceptInitial func(context.Context, ExecutionHandle) error) (handle ExecutionHandle, changed bool, err error) {
	admit := func(ctx context.Context) error {
		var err error
		handle, changed, err = a.continueAgentExecution(ctx, candidate, true)
		if err == nil && !changed && acceptInitial != nil {
			err = acceptInitial(ctx, handle)
		}
		return err
	}
	if owner := a.workflowSessionOwner(); owner != nil {
		err = owner.AdmitOrdinarySteer(ctx, id, admit)
	} else {
		err = admit(ctx)
	}
	return handle, changed, err
}

func (a *Authority) continueAgentExecution(ctx context.Context, candidate ContinuationCandidate, ordinarySteer bool) (handle ExecutionHandle, changed bool, err error) {
	var request AgentExecutionRequest
	var preparedResource *runtimeids.SessionResourceRef
	var join turnOperation
	switch candidate := candidate.(type) {
	case ActiveContinuation:
		preparedResource, join = &candidate.Resource, candidate.Join
	case IdleContinuation:
		request = candidate.Request
	default:
		return nil, false, errors.New("continuation candidate is required")
	}
	var id runtimeids.SessionID
	if preparedResource != nil {
		if err := preparedResource.Validate(); err != nil {
			return nil, false, err
		}
		if join == nil {
			return nil, false, errors.New("continuation join callback is required")
		}
		id = preparedResource.SessionID()
	} else {
		if err := request.Descriptor.Validate(); err != nil {
			return nil, false, err
		}
		if request.Resource == nil || request.Runner == nil {
			return nil, false, errors.New("idle continuation execution request is required")
		}
		id = request.Descriptor.SessionID()
	}
	for {
		var admission *turnAdmission
		var err error
		if ordinarySteer {
			admission, err = a.admitCurrentTurn(ctx, id)
		} else {
			admission, err = a.admitAgentTurn(ctx, id, a.prepareSessionExecution)
		}
		if err != nil {
			return nil, false, err
		}
		if ordinarySteer && admission.current != nil {
			if _, scoped := admission.current.scope.Workflow(); scoped {
				admission.release()
				return nil, false, serverapi.ErrWorkflowSteerScopeClosed
			}
			if context.Cause(admission.current.ctx) != nil {
				admission.release()
				if err := admission.current.awaitDone(ctx); err != nil {
					return nil, false, err
				}
				return nil, true, nil
			}
		}
		if admission.current == nil {
			if preparedResource != nil {
				admission.release()
				return nil, true, nil
			}
			handle, err := a.startAgentExecutionUnderAdmission(ctx, request)
			admission.release()
			if wait, busy := err.(*replacementWait); busy {
				if err := wait.untilChange(ctx); err != nil {
					return nil, false, err
				}
				return nil, true, nil
			}
			return handle, false, err
		}
		if preparedResource == nil || *preparedResource != admission.resource.ref {
			admission.release()
			return nil, true, nil
		}
		result := admission.submit(ctx, commitContinuation, join)
		if result.accepted {
			return result.owner, false, result.err
		}
		if retry, err := result.retry(ctx); !retry || err != nil {
			if err == nil {
				return nil, false, errors.New("continuation returned without accepting input")
			}
			return nil, false, err
		}
		if ordinarySteer {
			return nil, true, nil
		}
	}
}

func (a *Authority) continueWorkflowExecution(ctx context.Context, candidate WorkflowContinuation) (ExecutionHandle, error) {
	if candidate.Target == nil || candidate.Join == nil {
		return nil, errors.New("Workflow continuation requires a selected execution and join callback")
	}
	selected := candidate.Target.workflow.Handle
	resource, _ := selected.Scope().Resource()
	ref, _ := selected.Scope().Workflow()
	id := resource.SessionID()
	reject := func() error {
		return a.rejectSelectedWorkflowSteer(ctx, id, candidate.Target.caller, ref.CurrentNode)
	}
	for {
		admission, err := a.admitCurrentTurn(ctx, id)
		if err != nil {
			return nil, err
		}
		current := admission.current
		if current == nil || current != selected || context.Cause(current.ctx) != nil {
			admission.release()
			return nil, reject()
		}
		result := admission.submit(ctx, commitContinuation, func(joinCtx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
			checkOpen := func(operation func() error) error {
				return a.WithExactExecution(selected, func() error {
					current.prompts.mu.RLock()
					closed := current.prompts.closed
					current.prompts.mu.RUnlock()
					if closed || context.Cause(current.ctx) != nil || engine.WorkflowTerminalState().Completed {
						return ErrExecutionNoLongerLive
					}
					return operation()
				})
			}
			if err := checkOpen(func() error { return nil }); err != nil {
				return err
			}
			return candidate.Join(joinCtx, engine, func(commit func() (bool, error)) (accepted bool, err error) {
				err = checkOpen(func() error {
					var commitErr error
					accepted, commitErr = accept(commit)
					return commitErr
				})
				return accepted, err
			})
		})
		if result.accepted {
			return result.owner, result.err
		}
		if errors.Is(result.err, ErrExecutionNoLongerLive) || context.Cause(current.ctx) != nil {
			return nil, reject()
		}
		if retry, err := result.retry(ctx); !retry || err != nil {
			if err == nil {
				err = errors.New("Workflow continuation returned without accepting input")
			}
			return nil, err
		}
	}
}

func (a *Authority) RunCurrentTurn(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	accept runtime.CommandAcceptance,
	run func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error,
) error {
	return a.runCurrentTurn(ctx, descriptor, accept, nil, run)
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
	return admission.submit(ctx, accept, run).err
}
