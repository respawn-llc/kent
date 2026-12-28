package sessionruntime

import (
	"errors"
	"maps"
	"sort"
	"strings"

	"core/server/workflow"
	"core/shared/runtimeids"
)

type TaskScriptExecutionTarget struct {
	Path string
}

type TaskAgentExecutionTarget struct {
	SessionID runtimeids.SessionID
	ScopeID   runtimeids.ExecutionScopeID
}

type PendingPromptKind string

const (
	PendingPromptKindQuestion        PendingPromptKind = "question"
	PendingPromptKindSessionApproval PendingPromptKind = "session_approval"
)

type PendingPromptReference struct {
	StepID string
	Kind   PendingPromptKind
}

type PendingPromptReferences map[runtimeids.ToolCallID]PendingPromptReference

type TaskExecution struct {
	Ref            WorkflowExecutionRef
	Agent          *TaskAgentExecutionTarget
	Script         *TaskScriptExecutionTarget
	Queued         bool
	PendingPrompts PendingPromptReferences
}

type TaskExecutions map[workflow.TaskID][]TaskExecution

func (a *Authority) CurrentWorkflowTaskExecutionSnapshots() (TaskExecutions, error) {
	current, err := a.taskExecutions()
	if err != nil {
		return nil, err
	}
	out := make(TaskExecutions, len(current))
	for id, executions := range current {
		out[id] = cloneTaskExecutions(executions)
	}
	return out, nil
}

// taskExecutions returns the latest immutable projection without waiting for runtime ownership.
func (a *Authority) taskExecutions() (TaskExecutions, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if a.mu.TryLock() {
		snapshots, complete, err := a.tryWorkflowTaskExecutionSnapshotsLocked()
		a.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if complete {
			a.workflowTaskReads.Store(&snapshots)
		}
	}
	return *a.workflowTaskReads.Load(), nil
}

func (a *Authority) tryWorkflowTaskExecutionSnapshotsLocked() (TaskExecutions, bool, error) {
	snapshots := TaskExecutions{}
	for _, execution := range a.byScope {
		ref, live := execution.liveWorkflow()
		if !live {
			continue
		}
		if complete, err := tryAppendTaskExecutionSnapshot(snapshots, execution, ref); err != nil || !complete {
			return nil, complete, err
		}
	}
	for _, executions := range snapshots {
		sort.Slice(executions, func(i, j int) bool {
			return executions[i].Ref.CurrentNode.Less(executions[j].Ref.CurrentNode)
		})
	}
	return snapshots, true, nil
}

func (a *Authority) CurrentScopedTaskExecutions(projectID string, workflowID runtimeids.WorkflowID, taskID workflow.TaskID) ([]TaskExecution, error) {
	if strings.TrimSpace(projectID) == "" || workflowID.IsZero() {
		return nil, errors.New("workflow execution scope is required")
	}
	if strings.TrimSpace(string(taskID)) == "" {
		return nil, errors.New("workflow task id is required")
	}
	current, err := a.taskExecutions()
	if err != nil {
		return nil, err
	}
	executions := cloneTaskExecutions(current[taskID])
	filtered := executions[:0]
	for _, execution := range executions {
		if execution.Ref.ProjectID == projectID && execution.Ref.WorkflowID == workflowID {
			filtered = append(filtered, execution)
		}
	}
	return filtered, nil
}

func tryAppendTaskExecutionSnapshot(
	snapshots TaskExecutions,
	execution *execution,
	ref WorkflowExecutionRef,
) (bool, error) {
	var pendingPrompts PendingPromptReferences
	if _, agentExecution := execution.scope.Resource(); agentExecution {
		var acquired bool
		var err error
		pendingPrompts, acquired, err = execution.prompts.tryPendingReferences()
		if err != nil || !acquired {
			return acquired, err
		}
	}
	if execution.phase != executionPhaseQueued && execution.phase != executionPhaseRunning {
		return true, errors.New("live workflow execution has an invalid phase")
	}
	target := TaskExecution{
		Ref:    ref,
		Queued: execution.phase == executionPhaseQueued,
	}
	target.PendingPrompts = pendingPrompts
	if resource, ok := execution.scope.Resource(); ok {
		target.Agent = &TaskAgentExecutionTarget{SessionID: resource.SessionID(), ScopeID: execution.scope.ID()}
	} else {
		if execution.script == nil {
			return true, errors.New("live workflow script execution is missing its target")
		}
		target.Script = &TaskScriptExecutionTarget{Path: execution.script.Path}
	}
	if err := target.validate(); err != nil {
		return true, err
	}
	snapshots[ref.CurrentNode.TaskID] = append(snapshots[ref.CurrentNode.TaskID], target)
	return true, nil
}

func cloneTaskExecutions(source []TaskExecution) []TaskExecution {
	executions := make([]TaskExecution, len(source))
	for index, execution := range source {
		executions[index] = execution
		executions[index].PendingPrompts = maps.Clone(execution.PendingPrompts)
		if execution.Agent != nil {
			agent := *execution.Agent
			executions[index].Agent = &agent
		}
		if execution.Script != nil {
			script := *execution.Script
			executions[index].Script = &script
		}
	}
	return executions
}

func (e TaskExecution) validate() error {
	if (e.Agent == nil) == (e.Script == nil) {
		return errors.New("live workflow execution must have exactly one target")
	}
	if e.Agent != nil && e.Agent.SessionID.IsZero() {
		return errors.New("live workflow agent execution has no session id")
	}
	if e.Script != nil {
		if strings.TrimSpace(e.Script.Path) == "" {
			return errors.New("live workflow script execution has no executable path")
		}
		if len(e.PendingPrompts) != 0 {
			return errors.New("live workflow script execution cannot have pending prompts")
		}
	}
	if e.Queued && len(e.PendingPrompts) != 0 {
		return errors.New("queued workflow execution cannot have pending prompts")
	}
	return nil
}

func (e TaskExecution) HasPendingPromptKind(kind PendingPromptKind) bool {
	for _, prompt := range e.PendingPrompts {
		if prompt.Kind == kind {
			return true
		}
	}
	return false
}

func (e TaskExecution) HasPendingPrompts() bool {
	return len(e.PendingPrompts) != 0
}
