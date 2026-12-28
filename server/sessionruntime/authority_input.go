package sessionruntime

import (
	"context"
	"errors"

	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
)

func (a *Authority) prepareSessionExecution(ctx context.Context, sessionID runtimeids.SessionID) (ExecutionHandle, error) {
	// A Workflow assignment can reach an ordinary Chat turn while it is running.
	// Join that turn; only an idle Session needs Workflow reactivation.
	if current, live := a.SessionExecution(sessionID); live {
		return current, nil
	}
	owner := a.workflowSessionOwner()
	if owner == nil {
		return nil, nil
	}
	// Workflow admission may start an execution through this Authority. It must
	// never run while we hold the Session admission gate.
	execution, err := owner.EnsureSessionExecution(ctx, sessionID)
	return execution.Handle, err
}

func (a *Authority) workflowSessionOwner() WorkflowSessionExecutionOwner {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.workflowSessions
}

func (a *Authority) CompactSession(ctx context.Context, descriptor session.SessionDescriptor, admission runtimeinput.ManualCompactionAdmission, accept runtime.CommandAcceptance) error {
	return a.runIdleAgentTurn(ctx, descriptor, accept, func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
		return engine.CompactContextAdmissionWithAcceptance(ctx, admission, accept)
	})
}

func (a *Authority) queuedSessionExecution(ctx context.Context, sessionID runtimeids.SessionID) (ExecutionHandle, error) {
	owner := a.workflowSessionOwner()
	if owner == nil {
		return nil, nil
	}
	binding, err := owner.ResolveSessionWorkflow(ctx, sessionID)
	if err != nil || binding == nil {
		return nil, err
	}
	return a.LiveWorkflowAgentExecution(sessionID, binding.Reference)
}

type LiveSteerCaller uint8

const (
	HumanLiveSteer LiveSteerCaller = iota + 1
	AgentLiveSteer
)

type WorkflowSteerTarget struct {
	caller   LiveSteerCaller
	workflow WorkflowSessionExecution
}

type WorkflowSteerSelection struct {
	Reference   workflow.CurrentNodeReference
	Live        ExecutionHandle
	NeedsResume bool
}

func (a *Authority) SelectWorkflowSteer(ctx context.Context, id runtimeids.SessionID) (*WorkflowSteerSelection, error) {
	if owner := a.workflowSessionOwner(); owner != nil {
		return owner.SelectWorkflowSteer(ctx, id)
	}
	if handle, live := a.SessionExecution(id); live {
		if ref, scoped := handle.Scope().Workflow(); scoped {
			return &WorkflowSteerSelection{Reference: ref.CurrentNode, Live: handle}, nil
		}
	}
	return nil, nil
}

func (s *WorkflowSteerTarget) WorkflowExecution() WorkflowSessionExecution { return s.workflow }

func (a *Authority) PrepareWorkflowSteer(ctx context.Context, id runtimeids.SessionID, caller LiveSteerCaller) (*WorkflowSteerTarget, error) {
	selected, err := a.SelectWorkflowSteer(ctx, id)
	if err != nil || selected == nil {
		return nil, err
	}
	return a.PrepareSelectedWorkflowSteer(ctx, id, caller, *selected)
}

func (a *Authority) PrepareSelectedWorkflowSteer(ctx context.Context, id runtimeids.SessionID, caller LiveSteerCaller, selected WorkflowSteerSelection) (*WorkflowSteerTarget, error) {
	result := &WorkflowSteerTarget{caller: caller}
	if selected.Live != nil {
		result.workflow.Handle = selected.Live
		return result, nil
	}
	if caller == AgentLiveSteer {
		if selected.NeedsResume {
			return nil, &serverapi.WorkflowSteerResumeRequired{TaskID: string(selected.Reference.TaskID)}
		}
		return nil, ErrSessionWorkflowActivationActive
	}
	execution, err := a.workflowSessionOwner().EnsureSelectedSessionExecution(ctx, id, selected.Reference)
	if errors.Is(err, ErrExecutionNoLongerLive) {
		err = serverapi.ErrWorkflowSteerScopeClosed
	}
	if err != nil || execution.Handle == nil {
		return nil, err
	}
	result.workflow = execution
	return result, nil
}

func (a *Authority) rejectSelectedWorkflowSteer(ctx context.Context, id runtimeids.SessionID, caller LiveSteerCaller, selected workflow.CurrentNodeReference) error {
	if caller == AgentLiveSteer {
		target, err := a.SelectWorkflowSteer(ctx, id)
		if err != nil && !errors.Is(err, ErrExecutionNoLongerLive) {
			return err
		}
		if target != nil && target.Reference.Equal(selected) && target.NeedsResume {
			return &serverapi.WorkflowSteerResumeRequired{TaskID: string(selected.TaskID)}
		}
	}
	return serverapi.ErrWorkflowSteerScopeClosed
}

func (a *Authority) SubmitAgentInput(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	lane runtimeinput.PendingWorkLane,
	input runtime.QueuedUserInput,
	accept runtime.CommandAcceptance,
) (runtime.QueuedUserMessage, error) {
	return a.submitAgentInput(ctx, descriptor, accept, lane,
		func(ctx context.Context, engine *runtime.Engine, scope runtimeids.ExecutionScopeID, accept runtime.CommandAcceptance) (runtime.QueuedUserMessage, error) {
			return engine.AdmitExecutionInput(ctx, lane, input, nil, runtime.QueueInputOwner{Scope: &scope}, accept)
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
		func(ctx context.Context, engine *runtime.Engine, _ runtimeids.ExecutionScopeID, accept runtime.CommandAcceptance) (runtime.QueuedUserMessage, error) {
			return engine.QueueShellInput(ctx, id, command, lane, accept)
		})
}

func (a *Authority) submitAgentInput(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	accept runtime.CommandAcceptance,
	lane runtimeinput.PendingWorkLane,
	submit func(context.Context, *runtime.Engine, runtimeids.ExecutionScopeID, runtime.CommandAcceptance) (runtime.QueuedUserMessage, error),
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
	err := a.runCurrentTurn(ctx, descriptor, accept, prepare, func(ctx context.Context, engine *runtime.Engine, scope runtimeids.ExecutionScopeID, accept runtime.CommandAcceptance) error {
		var err error
		result, err = submit(ctx, engine, scope, accept)
		return err
	})
	return result, err
}
