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
	TaskID      workflow.TaskID
	WorkflowID  runtimeids.WorkflowID
	CurrentNode workflow.CurrentNodeReference
}

func (e *Engine) WorkflowSessionState() (*WorkflowSessionState, error) {
	if e == nil {
		return nil, nil
	}
	if execution, active := e.currentNodeExecutionConfig(); active {
		instructions := execution.Instructions
		if err := instructions.CurrentNode.Validate(); err != nil {
			return nil, fmt.Errorf("active Workflow execution has invalid Current Node: %w", err)
		}
		if instructions.WorkflowID.IsZero() {
			return nil, fmt.Errorf("active Workflow execution has no Workflow ID")
		}
		return &WorkflowSessionState{
			TaskID:      instructions.CurrentNode.TaskID,
			WorkflowID:  instructions.WorkflowID,
			CurrentNode: instructions.CurrentNode,
		}, nil
	}
	return nil, nil
}

func (e *Engine) WorkflowCompleted() bool {
	return e.workflowCompletion() != nil
}

func (e *Engine) workflowCompletion() *workflowruntime.CompletionResult {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.workflowTerminal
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
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.workflowTerminal == nil {
		e.workflowTerminal = &completion
	}
}
