package runtime

import (
	"fmt"

	"core/server/llm"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
)

type WorkflowTurnResult struct {
	Assistant  llm.Message
	Completion *workflowruntime.CompletionResult
}

type WorkflowSessionState struct {
	WorkflowID  runtimeids.WorkflowID
	CurrentNode workflow.CurrentNodeReference
	Completed   bool
}

func (e *Engine) WorkflowSessionState() (*WorkflowSessionState, error) {
	state := e.currentNodeExecutionSnapshot()
	if state.config != nil {
		instructions := state.config.Instructions
		if err := instructions.CurrentNode.Validate(); err != nil {
			return nil, fmt.Errorf("active Workflow execution has invalid Current Node: %w", err)
		}
		if instructions.WorkflowID.IsZero() {
			return nil, fmt.Errorf("active Workflow execution has no Workflow ID")
		}
		return &WorkflowSessionState{
			WorkflowID:  instructions.WorkflowID,
			CurrentNode: instructions.CurrentNode,
			Completed:   state.completion != nil,
		}, nil
	}
	return nil, nil
}

func (e *Engine) WorkflowCompleted() bool {
	return e.workflowCompletion() != nil
}

func (e *Engine) workflowCompletion() *workflowruntime.CompletionResult {
	return e.currentNodeExecutionSnapshot().completion
}

// failQueuedUserWorkIfTerminal abandons queued user steering once the run has
// terminally completed, reporting whether it did so. It is the single place that
// ties workflow completion to queued-user-work failure, so scheduling and
// submission code can gate on terminal completion without inspecting workflow
// state directly.
func (e *Engine) failQueuedUserWorkIfTerminal() bool {
	if !e.WorkflowCompleted() {
		return false
	}
	e.FailQueuedUserMessages(QueuedUserMessageFailureTerminalWorkflowCompletion)
	return true
}

func (e *Engine) recordWorkflowCompletion(completion workflowruntime.CompletionResult) {
	state := e.currentNodeExecution
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.completion == nil {
		state.completion = &completion
	}
}
