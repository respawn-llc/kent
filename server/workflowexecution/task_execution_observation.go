package workflowexecution

import (
	"errors"
	"fmt"
	"maps"

	"core/server/sessionruntime"
	"core/server/workflow"
)

// WorkflowTaskExecutionObservation is a stale-tolerant read-model snapshot.
// Runtime and Controller facts may come from different completed refreshes.
type WorkflowTaskExecutionObservation struct {
	Executions        sessionruntime.TaskExecutions
	ConcurrencyQueued map[workflow.TaskID]bool
	Quiescence        map[workflow.TaskID]bool
}

type workflowTaskControllerReadSnapshot struct {
	concurrencyQueued map[workflow.TaskID]bool
	quiescence        map[workflow.TaskID]bool
	closed            bool
}

// ObserveWorkflowTaskExecutions opportunistically refreshes the Controller
// projection without waiting for lifecycle ownership.
func (c *CurrentNodeController) ObserveWorkflowTaskExecutions(taskIDs []workflow.TaskID) (WorkflowTaskExecutionObservation, error) {
	if c == nil {
		return WorkflowTaskExecutionObservation{}, errors.New("current node workflow controller is required")
	}
	selected := make(map[workflow.TaskID]struct{}, len(taskIDs))
	for _, taskID := range taskIDs {
		if taskID == "" {
			return WorkflowTaskExecutionObservation{}, errors.New("workflow task id is required")
		}
		if _, exists := selected[taskID]; exists {
			return WorkflowTaskExecutionObservation{}, fmt.Errorf("workflow task id %q is duplicated", taskID)
		}
		selected[taskID] = struct{}{}
	}

	executions, err := c.authority.CurrentWorkflowTaskExecutionSnapshots()
	if err != nil {
		return WorkflowTaskExecutionObservation{}, err
	}
	if c.mu.TryLock() {
		snapshot := &workflowTaskControllerReadSnapshot{
			concurrencyQueued: map[workflow.TaskID]bool{},
			quiescence:        map[workflow.TaskID]bool{},
			closed:            c.closed,
		}
		if c.agentCapacityActive >= c.agentConcurrency {
			for id, task := range c.automaticQueue.tasks {
				if task.agents.Len() > 0 {
					snapshot.concurrencyQueued[id] = true
				}
			}
		}
		for taskID := range selected {
			snapshot.quiescence[taskID] = !c.closed && c.taskExecutionQuiescentLocked(taskID)
		}
		c.mu.Unlock()
		c.taskExecutionReads.Store(snapshot)
	}
	current := c.taskExecutionReads.Load()
	if current.closed {
		return WorkflowTaskExecutionObservation{}, errors.New("current node workflow controller is closed")
	}
	observation := WorkflowTaskExecutionObservation{
		Executions:        executions,
		ConcurrencyQueued: maps.Clone(current.concurrencyQueued),
		Quiescence:        make(map[workflow.TaskID]bool, len(selected)),
	}
	for taskID := range selected {
		observation.Quiescence[taskID] = current.quiescence[taskID] && len(observation.Executions[taskID]) == 0
	}
	return observation, nil
}
