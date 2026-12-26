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
	return a.liveSessionWorkflowExecution(sessionID, binding.Reference)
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

func (s *WorkflowSteerTarget) WorkflowExecution() WorkflowSessionExecution { return s.workflow }

func (a *Authority) PrepareWorkflowSteer(ctx context.Context, id runtimeids.SessionID, caller LiveSteerCaller) (*WorkflowSteerTarget, error) {
	result := &WorkflowSteerTarget{caller: caller}
	if handle, live := a.SessionExecution(id); live {
		if _, workflow := handle.Scope().Workflow(); workflow {
			result.workflow.Handle = handle
			return result, nil
		}
	}
	owner := a.workflowSessionOwner()
	if owner == nil {
		return nil, nil
	}
	if caller == AgentLiveSteer {
		node, err := owner.ResolveSessionWorkflow(ctx, id)
		if err != nil || node == nil {
			return nil, err
		}
		handle, err := a.liveSessionWorkflowExecution(id, node.Reference)
		if err != nil {
			if errors.Is(err, ErrSessionWorkflowActivationActive) {
				needsResume, checkErr := owner.SessionWorkflowNeedsResume(ctx, id, node.Reference)
				if errors.Is(checkErr, ErrExecutionNoLongerLive) {
					return nil, serverapi.ErrWorkflowSteerScopeClosed
				}
				if checkErr != nil {
					return nil, checkErr
				}
				if needsResume {
					return nil, &serverapi.WorkflowSteerResumeRequired{TaskID: string(node.Reference.TaskID)}
				}
				return nil, err
			}
			return nil, a.rejectSelectedWorkflowSteer(ctx, id, caller, node.Reference)
		}
		result.workflow.Handle = handle
		return result, nil
	}
	execution, err := owner.EnsureSessionExecution(ctx, id)
	if errors.Is(err, ErrExecutionNoLongerLive) {
		err = serverapi.ErrWorkflowSteerScopeClosed
	}
	if err != nil || execution.Handle == nil {
		return nil, err
	}
	result.workflow = execution
	return result, nil
}

func (a *Authority) liveSessionWorkflowExecution(id runtimeids.SessionID, reference workflow.CurrentNodeReference) (ExecutionHandle, error) {
	handle, active := a.SessionExecution(id)
	if !active {
		return nil, ErrSessionWorkflowActivationActive
	}
	return a.ValidateLiveWorkflowAgentExecution(handle, id, reference)
}

func (a *Authority) rejectSelectedWorkflowSteer(ctx context.Context, id runtimeids.SessionID, caller LiveSteerCaller, selected workflow.CurrentNodeReference) error {
	if owner := a.workflowSessionOwner(); caller == AgentLiveSteer && owner != nil {
		needsResume, err := owner.SessionWorkflowNeedsResume(ctx, id, selected)
		if err != nil && !errors.Is(err, ErrExecutionNoLongerLive) {
			return err
		}
		if needsResume {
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
