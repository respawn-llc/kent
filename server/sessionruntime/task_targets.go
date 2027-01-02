package sessionruntime

import (
	"errors"
	"maps"
	"sort"
	"strings"
	"sync"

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

type TaskExecutions map[runtimeids.TaskID][]TaskExecution

func (a *Authority) CurrentWorkflowTaskExecutionSnapshots() (TaskExecutions, error) {
	current, err := a.taskExecutions()
	if err != nil {
		return nil, err
	}
	return cloneTaskExecutionSnapshots(current), nil
}

func cloneTaskExecutionSnapshots(current TaskExecutions) TaskExecutions {
	out := make(TaskExecutions, len(current))
	for id, executions := range current {
		out[id] = cloneTaskExecutions(executions)
	}
	return out
}

// WorkflowTaskSnapshotBusyError identifies the owner that prevented a
// nonblocking projection. A subscription may wait for its release outside
// the read path, without holding the other execution or prompt locks.
type WorkflowTaskSnapshotBusyError struct {
	owner sync.Locker
}

func (*WorkflowTaskSnapshotBusyError) Error() string { return "workflow task snapshot is busy" }

func (e *WorkflowTaskSnapshotBusyError) WaitForRelease() {
	e.owner.Lock()
	e.owner.Unlock()
}

// taskExecutions returns the latest immutable projection without waiting for runtime ownership.
func (a *Authority) taskExecutions() (TaskExecutions, error) {
	snapshots, err := a.tryTaskExecutions()
	var busy *WorkflowTaskSnapshotBusyError
	if errors.As(err, &busy) {
		return *a.workflowTaskReads.Load(), nil
	}
	return snapshots, err
}

// TryWorkflowTaskExecutionSnapshots lets an event-driven subscriber distinguish
// lock contention from a completed, unchanged projection.
func (a *Authority) TryWorkflowTaskExecutionSnapshots() (TaskExecutions, error) {
	snapshots, err := a.tryTaskExecutions()
	if err != nil {
		return nil, err
	}
	return cloneTaskExecutionSnapshots(snapshots), nil
}

func (a *Authority) tryTaskExecutions() (TaskExecutions, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if !a.mu.TryLock() {
		return nil, &WorkflowTaskSnapshotBusyError{owner: &a.mu}
	}
	defer a.mu.Unlock()
	snapshots := TaskExecutions{}
	for _, execution := range a.byScope {
		ref, live := execution.liveWorkflow()
		if !live {
			continue
		}
		complete, err := tryAppendTaskExecutionSnapshot(snapshots, execution, ref)
		if err != nil {
			return nil, err
		}
		if !complete {
			return nil, &WorkflowTaskSnapshotBusyError{owner: execution.prompts.mu.RLocker()}
		}
	}
	for _, executions := range snapshots {
		sort.Slice(executions, func(i, j int) bool {
			return executions[i].Ref.CurrentNode.Less(executions[j].Ref.CurrentNode)
		})
	}
	a.workflowTaskReads.Store(&snapshots)
	return snapshots, nil
}

func (a *Authority) CurrentScopedTaskExecutions(projectID string, workflowID runtimeids.WorkflowID, taskID runtimeids.TaskID) ([]TaskExecution, error) {
	if strings.TrimSpace(projectID) == "" || workflowID.IsZero() {
		return nil, errors.New("workflow execution scope is required")
	}
	if taskID.IsZero() {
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
