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
	execution, err := owner.EnsureSessionExecution(ctx, sessionID, nil)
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
	return a.liveSessionWorkflowExecution(sessionID, binding.Reference)
}

type LiveSteerCaller uint8

const (
	HumanLiveSteer LiveSteerCaller = iota + 1
	AgentLiveSteer
)

type SteerContinuation struct {
	caller   LiveSteerCaller
	workflow WorkflowSessionExecution
}

func (s *SteerContinuation) WorkflowExecution() WorkflowSessionExecution { return s.workflow }

func (a *Authority) PrepareSteerContinuation(ctx context.Context, id runtimeids.SessionID, caller LiveSteerCaller) (*SteerContinuation, error) {
	result := &SteerContinuation{caller: caller}
	owner := a.workflowSessionOwner()
	if owner == nil {
		return result, nil
	}
	node, err := owner.ResolveSessionWorkflow(ctx, id)
	if err != nil || node == nil {
		return result, err
	}
	if caller == AgentLiveSteer {
		handle, err := a.liveSessionWorkflowExecution(id, node.Reference)
		if err != nil {
			if errors.Is(err, ErrSessionWorkflowActivationActive) && node.Scheduling.Interruption != nil {
				return nil, &serverapi.WorkflowSteerResumeRequired{TaskID: string(node.Reference.TaskID)}
			}
			if errors.Is(err, ErrExecutionNoLongerLive) {
				return nil, a.rejectSelectedWorkflowSteer(ctx, id, caller, node.Reference)
			}
			return nil, err
		}
		result.workflow.Handle = handle
		return result, nil
	}
	result.workflow, err = owner.EnsureSessionExecution(ctx, id, &node.Reference)
	if errors.Is(err, ErrExecutionNoLongerLive) {
		err = serverapi.ErrWorkflowSteerScopeClosed
	}
	return result, err
}

func (a *Authority) liveSessionWorkflowExecution(id runtimeids.SessionID, reference workflow.CurrentNodeReference) (ExecutionHandle, error) {
	handle, active := a.SessionExecution(id)
	if !active {
		return nil, ErrSessionWorkflowActivationActive
	}
	return a.ValidateLiveWorkflowAgentExecution(handle, id, reference)
}

func (a *Authority) rejectSelectedWorkflowSteer(ctx context.Context, id runtimeids.SessionID, caller LiveSteerCaller, selected workflow.CurrentNodeReference) error {
	if caller == AgentLiveSteer {
		node, err := a.workflowSessionOwner().ResolveSessionWorkflow(ctx, id)
		if err != nil {
			return err
		}
		if node != nil && node.Reference.Equal(selected) && node.Scheduling.Interruption != nil {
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
