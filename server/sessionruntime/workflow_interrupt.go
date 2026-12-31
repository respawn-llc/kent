package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"core/server/workflow"
	"core/shared/runtimeids"
)

// WorkflowInterruptSelection separates running scopes that authorize Interrupt
// from finalizing and queued scopes that require their own lifecycle handling.
type WorkflowInterruptSelection struct {
	Interruptible []WorkflowExecutionSelection
	Finalizing    []WorkflowExecutionSelection
	Queued        []WorkflowExecutionSelection
}

type WorkflowExecutionSelection struct {
	Handle      ExecutionHandle
	CurrentNode workflow.CurrentNodeReference
}

// WithWorkflowManualMoveSelection selects one Task's exact workflow executions
// and closes Question admission without retaining Authority-wide ownership
// while the controller establishes its interruption fence.
func (a *Authority) WithWorkflowManualMoveSelection(
	taskID workflow.TaskID,
	operation func(WorkflowInterruptSelection) error,
) error {
	return a.withWorkflowSelection(taskID, nil, operation)
}

// WithWorkflowInterruptSelection linearizes Task Interrupt selection against
// phase changes and retirement only for the selected Task's exact executions.
// A queued scope never authorizes Interrupt. Pending prompts remain part of
// their running exact execution and are closed by ordinary interruption.
func (a *Authority) WithWorkflowInterruptSelection(
	taskID workflow.TaskID,
	sessionID *runtimeids.SessionID,
	operation func(WorkflowInterruptSelection) error,
) error {
	if operation == nil {
		return errors.New("workflow interrupt selection operation is required")
	}
	return a.withWorkflowSelection(taskID, sessionID, func(selection WorkflowInterruptSelection) error {
		if len(selection.Interruptible) == 0 {
			return ErrExecutionNoLongerLive
		}
		return operation(selection)
	})
}

func (a *Authority) withWorkflowSelection(taskID workflow.TaskID, sessionID *runtimeids.SessionID, operation func(WorkflowInterruptSelection) error) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if strings.TrimSpace(string(taskID)) == "" {
		return errors.New("workflow task id is required")
	}
	if operation == nil {
		return errors.New("workflow manual move selection operation is required")
	}
	a.mu.Lock()
	executions := a.workflowTaskExecutionsLocked(taskID)
	if sessionID != nil {
		filtered := executions[:0]
		for _, execution := range executions {
			resource, agent := execution.scope.Resource()
			if agent && resource.SessionID() == *sessionID {
				filtered = append(filtered, execution)
			}
		}
		executions = filtered
	}
	a.mu.Unlock()
	lockExactExecutions(executions)
	defer unlockExactExecutions(executions)
	a.mu.Lock()
	executions = a.liveExactExecutionsLocked(executions)
	selection := WorkflowInterruptSelection{}
	for _, execution := range executions {
		execution.prompts.mu.Lock()
		for _, entry := range execution.prompts.pending {
			if entry == nil {
				panic(fmt.Sprintf("workflow execution scope %s has a nil pending prompt", execution.scope.ID()))
			}
		}
		ref, _ := execution.scope.Workflow()
		selected := WorkflowExecutionSelection{
			Handle:      execution,
			CurrentNode: ref.CurrentNode,
		}
		switch execution.phase {
		case executionPhaseQueued:
			if sessionID == nil {
				selection.Queued = append(selection.Queued, selected)
			}
		case executionPhaseRunning:
			selection.Interruptible = append(selection.Interruptible, selected)
		case executionPhaseFinalizing:
			selection.Finalizing = append(selection.Finalizing, selected)
		default:
			panic(fmt.Sprintf("workflow execution scope %s has invalid phase %d", execution.scope.ID(), execution.phase))
		}
	}
	a.mu.Unlock()
	if err := operation(selection); err != nil {
		for index := len(executions) - 1; index >= 0; index-- {
			executions[index].prompts.mu.Unlock()
		}
		return err
	}
	closures := make([]executionPromptClosure, len(executions))
	for i, item := range executions {
		closures[i] = item.prompts.closeLocked(context.Canceled)
	}
	for index := len(executions) - 1; index >= 0; index-- {
		executions[index].prompts.mu.Unlock()
	}
	var publicationErr error
	for i, item := range executions {
		publicationErr = errors.Join(publicationErr, item.prompts.publishClosure(closures[i]))
	}
	for i, item := range executions {
		item.prompts.releaseClosure(closures[i])
	}
	for i, item := range executions {
		publicationErr = errors.Join(publicationErr, item.prompts.closeApprovals(closures[i], true))
	}
	return publicationErr
}

func (a *Authority) liveExactExecutionsLocked(executions []*execution) []*execution {
	return slices.DeleteFunc(slices.Clone(executions), func(execution *execution) bool { return a.byScope[execution.scope.ID()] != execution })
}
