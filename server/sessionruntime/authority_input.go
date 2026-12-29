package sessionruntime

import (
	"context"
	"errors"

	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
)

func (a *Authority) prepareSessionExecution(ctx context.Context, sessionID runtimeids.SessionID) (ExecutionHandle, error) {
	// A Workflow assignment can reach an ordinary Chat turn while it is running.
	// Join that turn; only an idle Session needs Workflow reactivation.
	if current, live := a.SessionExecution(sessionID); live {
		return current, nil
	}
	a.mu.Lock()
	owner := a.workflowSessions
	a.mu.Unlock()
	if owner == nil {
		return nil, nil
	}
	// Workflow admission may start an execution through this Authority. It must
	// never run while we hold the Session admission gate.
	return owner.EnsureSessionExecution(ctx, sessionID)
}

func (a *Authority) CompactSession(ctx context.Context, descriptor session.SessionDescriptor, admission runtimeinput.ManualCompactionAdmission, accept runtime.CommandAcceptance) error {
	return a.runIdleAgentTurn(ctx, descriptor, accept, func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
		return engine.CompactContextAdmissionWithAcceptance(ctx, admission, accept)
	})
}

func (a *Authority) queuedSessionExecution(ctx context.Context, sessionID runtimeids.SessionID) (ExecutionHandle, error) {
	a.mu.Lock()
	owner := a.workflowSessions
	a.mu.Unlock()
	if owner == nil {
		return nil, nil
	}
	binding, err := owner.ResolveSessionWorkflow(ctx, sessionID)
	if err != nil || binding == nil {
		return nil, err
	}
	handle, active := a.SessionExecution(sessionID)
	if !active {
		return nil, ErrSessionWorkflowActivationActive
	}
	return a.ValidateLiveWorkflowAgentExecution(handle, sessionID, *binding)
}

func (a *Authority) SubmitAgentInput(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	lane runtimeinput.PendingWorkLane,
	input runtime.QueuedUserInput,
	accept runtime.CommandAcceptance,
) (runtime.QueuedUserMessage, error) {
	return a.submitAgentInput(ctx, descriptor, accept, lane,
		func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) (runtime.QueuedUserMessage, error) {
			return engine.AdmitUserInput(ctx, lane, input, accept)
		})
}

func (a *Authority) AdmitShellInput(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	id runtimeids.QueueItemID,
	command runtimeinput.ShellCommand,
	lane runtimeinput.PendingWorkLane,
	accept runtime.CommandAcceptance,
) (runtime.QueuedUserMessage, error) {
	return a.submitAgentInput(ctx, descriptor, accept, lane,
		func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) (runtime.QueuedUserMessage, error) {
			return engine.QueueShellInput(ctx, id, command, lane, accept)
		})
}

func (a *Authority) submitAgentInput(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	accept runtime.CommandAcceptance,
	lane runtimeinput.PendingWorkLane,
	submit func(context.Context, *runtime.Engine, runtime.CommandAcceptance) (runtime.QueuedUserMessage, error),
) (runtime.QueuedUserMessage, error) {
	var result runtime.QueuedUserMessage
	prepare := a.prepareSessionExecution
	switch lane {
	case runtimeinput.PendingWorkLaneSteer:
	case runtimeinput.PendingWorkLaneQueue:
		prepare = a.queuedSessionExecution
	default:
		return result, errors.New("invalid Pending Work lane")
	}
	err := a.runCurrentTurn(ctx, descriptor, accept, prepare, func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
		var err error
		result, err = submit(ctx, engine, accept)
		return err
	})
	return result, err
}
