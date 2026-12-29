package sessionruntime

import (
	"errors"
	"maps"
	"sort"
	"strings"
	"sync"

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

type TaskExecutionSnapshot struct {
	Executions []TaskExecution
}

type workflowTaskExecutionReadSnapshot struct {
	executions map[workflow.TaskID]TaskExecutionSnapshot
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

// CurrentWorkflowTaskExecutionSnapshots opportunistically refreshes the
// immutable read projection without waiting for live runtime ownership.
func (a *Authority) CurrentWorkflowTaskExecutionSnapshots() (map[workflow.TaskID]TaskExecutionSnapshot, error) {
	snapshots, err := a.TryWorkflowTaskExecutionSnapshots()
	var busy *WorkflowTaskSnapshotBusyError
	if !errors.As(err, &busy) {
		return snapshots, err
	}
	current := a.workflowTaskReads.Load()
	if current == nil {
		return map[workflow.TaskID]TaskExecutionSnapshot{}, nil
	}
	return cloneTaskExecutionSnapshots(current.executions), nil
}

// TryWorkflowTaskExecutionSnapshots lets an event-driven subscriber
// distinguish lock contention from a completed, unchanged projection.
func (a *Authority) TryWorkflowTaskExecutionSnapshots() (map[workflow.TaskID]TaskExecutionSnapshot, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if !a.mu.TryLock() {
		return nil, &WorkflowTaskSnapshotBusyError{owner: &a.mu}
	}
	snapshots, err := a.tryWorkflowTaskExecutionSnapshotsLocked()
	if err == nil {
		a.workflowTaskReads.Store(&workflowTaskExecutionReadSnapshot{executions: snapshots})
	}
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return cloneTaskExecutionSnapshots(snapshots), nil
}

func (a *Authority) tryWorkflowTaskExecutionSnapshotsLocked() (map[workflow.TaskID]TaskExecutionSnapshot, error) {
	snapshots := map[workflow.TaskID]TaskExecutionSnapshot{}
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
	sortTaskExecutionSnapshots(snapshots)
	return snapshots, nil
}

func (a *Authority) CurrentScopedTaskExecutionSnapshots(projectID string, workflowID runtimeids.WorkflowID, taskIDs []workflow.TaskID) (map[workflow.TaskID]TaskExecutionSnapshot, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if strings.TrimSpace(projectID) == "" || workflowID.IsZero() {
		return nil, errors.New("workflow execution scope is required")
	}
	snapshots := make(map[workflow.TaskID]TaskExecutionSnapshot, len(taskIDs))
	for _, taskID := range taskIDs {
		if strings.TrimSpace(string(taskID)) == "" {
			return nil, errors.New("workflow task id is required")
		}
		if _, duplicate := snapshots[taskID]; duplicate {
			return nil, errors.New("workflow task id is duplicated")
		}
		snapshots[taskID] = TaskExecutionSnapshot{Executions: []TaskExecution{}}
	}
	current, err := a.CurrentWorkflowTaskExecutionSnapshots()
	if err != nil {
		return nil, err
	}
	for taskID := range snapshots {
		snapshot := current[taskID]
		filtered := snapshot.Executions[:0]
		for _, execution := range snapshot.Executions {
			if execution.Ref.ProjectID == projectID && execution.Ref.WorkflowID == workflowID {
				filtered = append(filtered, execution)
			}
		}
		snapshots[taskID] = TaskExecutionSnapshot{Executions: filtered}
	}
	return snapshots, nil
}

func tryAppendTaskExecutionSnapshot(
	snapshots map[workflow.TaskID]TaskExecutionSnapshot,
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
	snapshot := snapshots[ref.CurrentNode.TaskID]
	snapshot.Executions = append(snapshot.Executions, target)
	snapshots[ref.CurrentNode.TaskID] = snapshot
	return true, nil
}

func cloneTaskExecutionSnapshots(source map[workflow.TaskID]TaskExecutionSnapshot) map[workflow.TaskID]TaskExecutionSnapshot {
	cloned := make(map[workflow.TaskID]TaskExecutionSnapshot, len(source))
	for taskID, snapshot := range source {
		executions := make([]TaskExecution, len(snapshot.Executions))
		for index, execution := range snapshot.Executions {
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
		cloned[taskID] = TaskExecutionSnapshot{Executions: executions}
	}
	return cloned
}

func sortTaskExecutionSnapshots(snapshots map[workflow.TaskID]TaskExecutionSnapshot) {
	for taskID, snapshot := range snapshots {
		sort.Slice(snapshot.Executions, func(i, j int) bool {
			return workflowExecutionLess(snapshot.Executions[i], snapshot.Executions[j])
		})
		snapshots[taskID] = snapshot
	}
}

func workflowExecutionLess(leftExecution TaskExecution, rightExecution TaskExecution) bool {
	left := leftExecution.Ref.CurrentNode
	right := rightExecution.Ref.CurrentNode
	if left.NodeID != right.NodeID {
		return left.NodeID < right.NodeID
	}
	leftBranch, leftScoped := left.TransitionBranchKey()
	rightBranch, rightScoped := right.TransitionBranchKey()
	if leftScoped != rightScoped {
		return !leftScoped
	}
	return leftBranch < rightBranch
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
