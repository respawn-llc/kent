package sessionruntime

import (
	"context"
	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"errors"
	"fmt"
)

type AgentResourceSelection interface {
	agentResourceSelection()
}

type CurrentAgentResource struct{}

func (CurrentAgentResource) agentResourceSelection() {}

type OpenAgentResource struct{}

func (OpenAgentResource) agentResourceSelection() {}

type ReplaceAgentResource struct{}

func (ReplaceAgentResource) agentResourceSelection() {}

type RuntimeOpenRequest struct {
	SessionID runtimeids.SessionID
	Runtime   *AgentRuntimePlan
}

type runtimePlanResolver func(context.Context, *session.Store) (*AgentRuntimePlan, AgentResourceSelection, error)

func (a *Authority) OpenRuntime(ctx context.Context, request RuntimeOpenRequest) (runtimeids.SessionResourceRef, error) {
	return a.openRuntime(ctx, request, nil)
}

func (a *Authority) openRuntime(
	ctx context.Context,
	request RuntimeOpenRequest,
	resolvePlan runtimePlanResolver,
) (runtimeids.SessionResourceRef, error) {
	if a == nil {
		return runtimeids.SessionResourceRef{}, errors.New("session runtime authority is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return runtimeids.SessionResourceRef{}, err
	}
	descriptor, err := session.NewOpenSessionDescriptor(request.SessionID)
	if err != nil {
		return runtimeids.SessionResourceRef{}, err
	}
	var opened runtimeids.SessionResourceRef
	err = a.withActivationAdmission(ctx, request.SessionID, func() error {
		resource, err := a.selectResource(ctx, descriptor, request.Runtime, OpenAgentResource{}, resolvePlan)
		if err != nil {
			return err
		}
		resource.acceptRuntimeWrite()
		opened = resource.ref
		return nil
	})
	return opened, err
}

func (a *Authority) withActivationAdmission(ctx context.Context, id runtimeids.SessionID, activate func() error) error {
	for {
		release, err := a.admitSession(ctx, id)
		if err != nil {
			return err
		}
		err = activate()
		release()
		wait, busy := err.(*replacementWait)
		if !busy {
			return err
		}
		if err := wait.untilChange(ctx); err != nil {
			return err
		}
	}
}

type exactResourceRetirementClaim struct {
	engine           *runtime.Engine
	releaseAdmission func()
	state            AgentResourceState
	admitted         bool
	claimed          bool
}

func (a *Authority) claimExactResourceRetirement(resource *agentResource) exactResourceRetirementClaim {
	if resource == nil {
		return exactResourceRetirementClaim{}
	}
	sessionID := resource.ref.SessionID()
	gate, releaseGate := a.gateFor(sessionID)
	gate.lock.Lock()

	a.mu.Lock()
	admitted := a.resources[sessionID] == resource
	a.mu.Unlock()
	resource.mu.Lock()
	if !admitted {
		state := resource.state
		resource.mu.Unlock()
		gate.lock.Unlock()
		releaseGate()
		return exactResourceRetirementClaim{state: state}
	}
	if resource.state != AgentResourceReady {
		state := resource.state
		resource.mu.Unlock()
		gate.lock.Unlock()
		releaseGate()
		return exactResourceRetirementClaim{state: state, admitted: true}
	}

	engine := a.beginResourceRetirementLocked(resource)
	return exactResourceRetirementClaim{
		engine: engine,
		releaseAdmission: func() {
			gate.lock.Unlock()
			releaseGate()
		},
		state:    AgentResourceReady,
		admitted: true,
		claimed:  true,
	}
}

func (a *Authority) retireExactResource(ctx context.Context, resource *agentResource, reason runtime.QueuedUserMessageFailureReason) error {
	claim := a.claimExactResourceRetirement(resource)
	if !claim.admitted || claim.state == AgentResourceClosed {
		return nil
	}
	if !claim.claimed {
		return fmt.Errorf(
			"retire resource %s generation %d from state %d",
			resource.ref.SessionID(),
			resource.ref.Generation(),
			claim.state,
		)
	}
	defer claim.releaseAdmission()
	_, err := a.finishAdmittedResourceRetirement(ctx, resource, reason, claim.engine)
	return err
}

func (a *Authority) retireFailedRuntime(
	ctx context.Context,
	resource *agentResource,
	reason runtime.QueuedUserMessageFailureReason,
) error {
	claim := a.claimExactResourceRetirement(resource)
	if !claim.admitted || claim.state == AgentResourceClosed || claim.state == AgentResourceDraining {
		return nil
	}
	if !claim.claimed {
		return fmt.Errorf(
			"retire failed Runtime %s generation %d from state %d",
			resource.ref.SessionID(),
			resource.ref.Generation(),
			claim.state,
		)
	}
	claim.releaseAdmission()
	_, err := a.finishAdmittedResourceRetirement(ctx, resource, reason, claim.engine)
	return err
}

// closeAdmittedResourceLocked marks a resource Draining and waits for its
// existing use to finish. The caller must hold the Session gate and resource.mu.
func (a *Authority) closeAdmittedResourceLocked(ctx context.Context, resource *agentResource, reason runtime.QueuedUserMessageFailureReason) (bool, error) {
	engine := a.beginResourceRetirementLocked(resource)
	return a.finishAdmittedResourceRetirement(ctx, resource, reason, engine)
}

func (a *Authority) beginResourceRetirementLocked(resource *agentResource) *runtime.Engine {
	engine := resource.engine
	resource.state = AgentResourceDraining
	resource.signalLocked()
	resource.mu.Unlock()
	return engine
}

func (a *Authority) finishAdmittedResourceRetirement(
	ctx context.Context,
	resource *agentResource,
	reason runtime.QueuedUserMessageFailureReason,
	engine *runtime.Engine,
) (bool, error) {
	sessionID := resource.ref.SessionID()
	if engine != nil {
		engine.FailQueuedUserMessages(reason)
	}
	closeErr := resource.closeResource(ctx)
	resource.mu.Lock()
	closed := resource.state == AgentResourceClosed
	resource.mu.Unlock()
	if closed {
		a.mu.Lock()
		if a.resources[sessionID] == resource {
			delete(a.resources, sessionID)
		}
		a.mu.Unlock()
	}
	return closed, closeErr
}

// The Session gate serializes selection, replacement and publication.
func (a *Authority) selectResource(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	plan *AgentRuntimePlan,
	selection AgentResourceSelection,
	resolvePlan runtimePlanResolver,
) (*agentResource, error) {
	sessionID := descriptor.SessionID()
	var admittedStore *session.Store
	var resource *agentResource
	for {
		if resolvePlan != nil {
			var err error
			admittedStore, err = a.materializeRuntimeStore(descriptor)
			if err != nil {
				return nil, err
			}
			plan, selection, err = resolvePlan(ctx, admittedStore)
			if err != nil {
				return nil, err
			}
			if plan == nil {
				return nil, ErrAgentRuntimePlanRequired
			}
		}
		a.mu.Lock()
		resource = a.resources[sessionID]
		a.mu.Unlock()
		switch selection.(type) {
		case CurrentAgentResource:
			if resource == nil {
				return nil, errors.Join(serverapi.ErrRuntimeUnavailable, fmt.Errorf("session %s has no registered runtime", sessionID))
			}
			return resource, nil
		case ReplaceAgentResource:
			if resource != nil {
				if err := a.retireResourceForReplacement(ctx, resource); err != nil {
					return nil, err
				}
				// A Worktree transition can commit during preflight. Resolve
				// the winning target once the old generation has closed.
				continue
			}
		case OpenAgentResource:
		default:
			return nil, fmt.Errorf("unsupported agent resource selection %T", selection)
		}
		break
	}
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return nil, ErrAuthorityClosed
	}
	if resource != nil && plan != nil {
		if err := resource.withStoreUnderAdmission(ctx, func(_ context.Context, store *session.Store) error {
			return store.AdoptToolSelection(plan.options.ExplicitToolSelection)
		}); err != nil {
			return nil, err
		}
	}
	if resource == nil {
		if plan == nil {
			return nil, ErrAgentRuntimePlanRequired
		}
		var err error
		resource, err = a.buildAgentResource(ctx, descriptor, plan, admittedStore)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return nil, errors.Join(ErrAuthorityClosed, resource.closeResource(ctx))
		}
		// Shutdown joins registration before draining the published generations.
		a.lifecycleWG.Add(1)
		defer a.lifecycleWG.Done()
		a.resources[sessionID] = resource
		a.mu.Unlock()
		if err := resource.publishReady(ctx); err != nil {
			a.mu.Lock()
			if a.resources[sessionID] == resource {
				delete(a.resources, sessionID)
			}
			a.mu.Unlock()
			return nil, errors.Join(err, resource.closeResource(ctx))
		}
		resource.mu.Lock()
		resource.refreshIdleLocked()
		resource.updateIdleLocked(false)
		resource.mu.Unlock()
		a.launchLifecycleTask(resource.runIdleRetirement)
	}
	resource.mu.Lock()
	if resource.state != AgentResourceReady {
		resource.mu.Unlock()
		return nil, fmt.Errorf("session %s runtime is not ready", sessionID)
	}
	resource.signalLocked()
	resource.mu.Unlock()
	if a.options.Background != nil {
		a.options.Background.RetryTerminalEvents(sessionID.String())
	}
	return resource, nil
}

// A callback may itself need admission to move the Session. Release all
// admission locks before waiting and select the current generation again.
type replacementWait struct{ changed <-chan struct{} }

func (w *replacementWait) Error() string { return "waiting for runtime replacement" }

func (w *replacementWait) untilChange(ctx context.Context) error {
	select {
	case <-w.changed:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (a *Authority) retireResourceForReplacement(ctx context.Context, resource *agentResource) error {
	resource.mu.Lock()
	switch resource.state {
	case AgentResourceClosed:
		resource.mu.Unlock()
		a.mu.Lock()
		if a.resources[resource.ref.SessionID()] == resource {
			delete(a.resources, resource.ref.SessionID())
		}
		a.mu.Unlock()
		return nil
	case AgentResourceDraining, AgentResourceReady:
	default:
		state := resource.state
		resource.mu.Unlock()
		return fmt.Errorf(
			"session %s runtime generation %d cannot be replaced from state %d",
			resource.ref.SessionID(),
			resource.ref.Generation(),
			state,
		)
	}

	if resource.state == AgentResourceDraining || resource.inUseLocked() {
		changed := resource.changed
		resource.mu.Unlock()
		return &replacementWait{changed}
	}
	_, closeErr := a.closeAdmittedResourceLocked(ctx, resource, runtime.QueuedUserMessageFailureClosing)
	return closeErr
}
