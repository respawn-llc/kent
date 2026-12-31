package workflowsvc

import (
	"context"
	"errors"

	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowruntime"
	"core/server/workflowstore"
)

type initialBranchControllerRunner struct{}

type pendingAgentControllerRunner struct {
	prepare    func(context.Context, []workflowstore.CurrentNodeStartContext) ([]workflowstore.PlannedCurrentNodeSession, error)
	assignment func(workflow.CurrentNodeReference) workflowexecution.CurrentNodeAssignment
}

func (r pendingAgentControllerRunner) PrepareCurrentNode(ctx context.Context, input workflowstore.CurrentNodeStartContext, _ workflowruntime.TaskPromptDelivery) (workflowexecution.CurrentNodePreparation, error) {
	if r.prepare != nil {
		sessions, err := r.prepare(ctx, []workflowstore.CurrentNodeStartContext{input})
		if err != nil {
			return workflowexecution.CurrentNodePreparation{}, err
		}
		if r.assignment != nil {
			return workflowexecution.NewAgentPreparation(&sessions[0], r.assignment(input.CurrentNode.Reference)), nil
		}
		return workflowexecution.NewAgentPreparation(&sessions[0], pendingAgentAssignment), nil
	}
	if input.CurrentNode.SessionID == nil {
		return workflowexecution.CurrentNodePreparation{}, errors.New("pending runner requires an existing Session")
	}
	session := &workflowstore.PlannedCurrentNodeSession{CurrentNode: input.CurrentNode.Reference, SessionID: *input.CurrentNode.SessionID}
	return workflowexecution.NewAgentPreparation(session, pendingAgentAssignment), nil
}

func pendingAgentAssignment(context.Context) (workflowexecution.AgentStart, error) {
	return func(ctx context.Context, _ workflowruntime.TaskPromptDelivery, _ func(), _ *workflowexecution.CurrentNodeController) (sessionruntime.ExecutionHandle, error) {
		// Keep the admitted start pending until controller cleanup. A failed start
		// would re-interrupt the node and make a later Resume legitimately apply.
		<-ctx.Done()
		return nil, ctx.Err()
	}, nil
}

func (initialBranchControllerRunner) PrepareCurrentNode(context.Context, workflowstore.CurrentNodeStartContext, workflowruntime.TaskPromptDelivery) (workflowexecution.CurrentNodePreparation, error) {
	return workflowexecution.CurrentNodePreparation{}, errors.New("runner must not prepare after branch preparation failure")
}

func (pendingAgentControllerRunner) PrepareScriptPublication(
	context.Context,
	workflow.CurrentNodeReference,
	*workflowexecution.CurrentNodeController,
) (workflowexecution.CurrentNodeScriptPublication, error) {
	return nil, nil
}

func (initialBranchControllerRunner) PrepareScriptPublication(
	context.Context,
	workflow.CurrentNodeReference,
	*workflowexecution.CurrentNodeController,
) (workflowexecution.CurrentNodeScriptPublication, error) {
	return nil, errors.New("runner must not prepare publication after branch preparation failure")
}
