package workflowview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"core/server/metadata/sqlitegen"
	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
)

type TaskStatusLiveObservationSource interface {
	ObserveWorkflowTaskExecutions([]workflow.TaskID) (workflowexecution.WorkflowTaskExecutionObservation, error)
}

type TaskStatusObservation struct {
	Live               workflowexecution.WorkflowTaskExecutionObservation
	LiveTaskStatesJSON string
}

type TaskStatusProjectionResult struct {
	Task           sqlitegen.TaskRecord
	Definition     definitionSnapshot
	Status         *taskpb.TaskStatus
	CurrentNodes   []workflow.CurrentNode
	LiveExecutions []sessionruntime.TaskExecution
	Actions        *taskpb.TaskActions
	AttentionCount int
}

type TaskStatusProjection struct {
	workflowStore   *workflowstore.Store
	liveObservation TaskStatusLiveObservationSource
}

func NewTaskStatusProjection(
	workflowStore *workflowstore.Store,
	liveObservation TaskStatusLiveObservationSource,
) (*TaskStatusProjection, error) {
	if workflowStore == nil {
		return nil, errors.New("workflow store is required")
	}
	if liveObservation == nil {
		return nil, errors.New("workflow task live observation source is required")
	}
	return &TaskStatusProjection{
		workflowStore:   workflowStore,
		liveObservation: liveObservation,
	}, nil
}

func (p *TaskStatusProjection) Observe(taskIDs []workflow.TaskID) (TaskStatusObservation, error) {
	if p == nil || p.liveObservation == nil {
		return TaskStatusObservation{}, errors.New("task status projection live observation is required")
	}
	observation, err := p.liveObservation.ObserveWorkflowTaskExecutions(taskIDs)
	if err != nil {
		return TaskStatusObservation{}, err
	}
	liveTaskStatesJSON, err := taskStatusLiveStatesJSON(observation)
	if err != nil {
		return TaskStatusObservation{}, err
	}
	return TaskStatusObservation{
		Live:               observation,
		LiveTaskStatesJSON: liveTaskStatesJSON,
	}, nil
}

type taskStatusLiveState struct {
	TaskID             string `json:"task_id"`
	HasRunning         bool   `json:"has_running"`
	HasQueued          bool   `json:"has_queued"`
	WaitingQuestion    bool   `json:"waiting_question"`
	HasWaitingApproval bool   `json:"has_waiting_approval"`
}

func taskStatusLiveStatesJSON(observation workflowexecution.WorkflowTaskExecutionObservation) (string, error) {
	statesByTask := make(map[workflow.TaskID]taskStatusLiveState)
	for taskID, references := range observation.ConcurrencyQueued {
		if len(references) == 0 {
			continue
		}
		statesByTask[taskID] = taskStatusLiveState{
			TaskID:    string(taskID),
			HasQueued: true,
		}
	}
	for taskID, snapshot := range observation.Executions {
		if len(snapshot.Executions) == 0 {
			continue
		}
		state := statesByTask[taskID]
		state.TaskID = string(taskID)
		for _, execution := range snapshot.Executions {
			state.HasRunning = state.HasRunning || !execution.Queued
			state.HasQueued = state.HasQueued || execution.Queued
			state.WaitingQuestion = state.WaitingQuestion ||
				execution.HasPendingPromptKind(sessionruntime.PendingPromptKindQuestion)
			state.HasWaitingApproval = state.HasWaitingApproval ||
				execution.HasPendingPromptKind(sessionruntime.PendingPromptKindSessionApproval)
		}
		statesByTask[taskID] = state
	}
	states := make([]taskStatusLiveState, 0, len(statesByTask))
	for _, state := range statesByTask {
		states = append(states, state)
	}
	sort.Slice(states, func(i, j int) bool { return states[i].TaskID < states[j].TaskID })
	raw, err := json.Marshal(states)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (p *TaskStatusProjection) project(
	ctx context.Context,
	observation TaskStatusObservation,
	queries *sqlitegen.Queries,
	taskIDs []workflow.TaskID,
	definition *definitionSnapshot,
) ([]TaskStatusProjectionResult, error) {
	if len(taskIDs) == 0 {
		return []TaskStatusProjectionResult{}, nil
	}
	currentNodesByTask, err := p.workflowStore.ListCurrentNodesByTaskWithQueries(ctx, queries, taskIDs)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(taskIDs)
	if err != nil {
		return nil, err
	}
	rows, err := queries.ListWorkflowTaskStatusProjectionByTasks(ctx, sqlitegen.ListWorkflowTaskStatusProjectionByTasksParams{
		TaskIdsJson: string(encoded), LiveTaskStatesJson: observation.LiveTaskStatesJSON,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) != len(taskIDs) {
		return nil, fmt.Errorf("workflow projection returned %d tasks for %d IDs", len(rows), len(taskIDs))
	}
	results := make([]TaskStatusProjectionResult, len(rows))
	for i, row := range rows {
		task := row.TaskRecord
		taskID := taskIDs[i]
		if task.ID != string(taskID) {
			return nil, fmt.Errorf("workflow projection returned task %q for %q", task.ID, taskID)
		}
		if row.PendingCount != row.ValidCount {
			return nil, fmt.Errorf("workflow Task %q has a blank pending Transition Approval ID", taskID)
		}
		status, err := decodeStatus(taskStatusInput{TaskID: task.ID, Kind: row.Kind,
			NodeIDsJSON: row.NodeIdsJson, AttentionTypesJSON: row.AttentionTypesJson})
		if err != nil {
			return nil, err
		}
		if definition == nil || definition.domain.ID != task.WorkflowID {
			snapshot, err := p.definition(ctx, queries, task.WorkflowID)
			if err != nil {
				return nil, err
			}
			definition = &snapshot
		}
		currentNodes := currentNodesByTask[taskID]
		quiescent := observation.Live.Quiescence[taskID]
		liveExecutions := append([]sessionruntime.TaskExecution(nil), observation.Live.Executions[taskID].Executions...)
		results[i] = TaskStatusProjectionResult{
			Task:           task,
			Definition:     *definition,
			Status:         status,
			CurrentNodes:   currentNodes,
			LiveExecutions: liveExecutions,
			Actions: taskActions(!definition.executionValidation.HasBlockingErrors(), status,
				currentNodes, liveExecutions, observation.Live.ConcurrencyQueued[taskID], quiescent),
			AttentionCount: taskStatusAttentionCount(currentNodes, liveExecutions, int(row.PendingCount)),
		}
	}
	return results, nil
}

func taskStatusAttentionCount(currentNodes []workflow.CurrentNode, executions []sessionruntime.TaskExecution, pendingApprovalCount int) int {
	count := pendingApprovalCount
	for _, currentNode := range currentNodes {
		if currentNode.Scheduling == nil || currentNode.Scheduling.Interruption == nil {
			continue
		}
		if workflow.IsActionableCurrentNodeInterruptionReason(currentNode.Scheduling.Interruption.Reason) {
			count++
		}
	}
	for _, execution := range executions {
		count += len(execution.PendingPrompts)
	}
	return count
}

func (p *TaskStatusProjection) definition(
	ctx context.Context,
	queries *sqlitegen.Queries,
	workflowID runtimeids.WorkflowID,
) (definitionSnapshot, error) {
	if workflowID.IsZero() {
		return definitionSnapshot{}, errors.New("workflow id is required")
	}
	domain, record, err := workflowstore.GetDefinitionWithQueries(ctx, queries, workflowID)
	if err != nil {
		return definitionSnapshot{}, err
	}
	return projectDefinitionSnapshot(domain, record, p.workflowStore.TargetAgentCatalog())
}
