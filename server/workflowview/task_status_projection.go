package workflowview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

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

func (p *TaskStatusProjection) Project(
	ctx context.Context,
	observation TaskStatusObservation,
	queries *sqlitegen.Queries,
	taskIDs []workflow.TaskID,
) (map[workflow.TaskID]TaskStatusProjectionResult, error) {
	if p == nil {
		return nil, errors.New("task status projection is required")
	}
	if queries == nil {
		return nil, errors.New("workflow queries are required")
	}
	encodedTaskIDs, err := encodeTaskIDs(taskIDs)
	if err != nil {
		return nil, err
	}
	ids := encodedTaskIDs.values
	statuses, err := projectedStatuses(ctx, queries, encodedTaskIDs, observation.LiveTaskStatesJSON)
	if err != nil {
		return nil, err
	}
	currentNodesByTask, err := p.workflowStore.ListCurrentNodesByTaskWithQueries(ctx, queries, ids)
	if err != nil {
		return nil, err
	}
	tasksByID, err := tasksByTask(ctx, queries, encodedTaskIDs)
	if err != nil {
		return nil, err
	}
	approvalCounts, err := pendingApprovalCounts(ctx, queries, encodedTaskIDs)
	if err != nil {
		return nil, err
	}
	results := make(map[workflow.TaskID]TaskStatusProjectionResult, len(ids))
	definitions := make(map[runtimeids.WorkflowID]definitionSnapshot)
	for _, taskID := range ids {
		task := tasksByID[taskID]
		definition, exists := definitions[task.WorkflowID]
		if !exists {
			definition, err = p.definition(ctx, queries, task.WorkflowID)
			if err != nil {
				return nil, err
			}
			definitions[task.WorkflowID] = definition
		}
		status := statuses[taskID]
		currentNodes, exists := currentNodesByTask[taskID]
		if !exists {
			return nil, fmt.Errorf("workflow current node projection omitted task %q", taskID)
		}
		quiescent := observation.Live.Quiescence[taskID]
		liveExecutions := append([]sessionruntime.TaskExecution(nil), observation.Live.Executions[taskID].Executions...)
		results[taskID] = TaskStatusProjectionResult{
			Task:           task,
			Definition:     definition,
			Status:         status,
			CurrentNodes:   append([]workflow.CurrentNode(nil), currentNodes...),
			LiveExecutions: liveExecutions,
			Actions: taskActions(!definition.executionValidation.HasBlockingErrors(), status,
				currentNodes, liveExecutions, observation.Live.ConcurrencyQueued[taskID], quiescent),
			AttentionCount: taskStatusAttentionCount(currentNodes, liveExecutions, approvalCounts[taskID]),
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

func tasksByTask(
	ctx context.Context,
	queries *sqlitegen.Queries,
	encodedTaskIDs taskIDsEncoding,
) (map[workflow.TaskID]sqlitegen.TaskRecord, error) {
	rows, err := queries.ListTasksByIDs(ctx, encodedTaskIDs.json)
	if err != nil {
		return nil, err
	}
	requested := encodedTaskIDs.requested
	tasks := make(map[workflow.TaskID]sqlitegen.TaskRecord, len(encodedTaskIDs.values))
	for _, row := range rows {
		taskID := workflow.TaskID(row.ID)
		if _, ok := requested[taskID]; !ok {
			return nil, fmt.Errorf("workflow task query returned unrequested task %q", taskID)
		}
		if _, duplicate := tasks[taskID]; duplicate {
			return nil, fmt.Errorf("workflow task query returned duplicate task %q", taskID)
		}
		tasks[taskID] = row
	}
	for _, taskID := range encodedTaskIDs.values {
		if _, exists := tasks[taskID]; !exists {
			return nil, fmt.Errorf("workflow task query omitted task %q", taskID)
		}
	}
	return tasks, nil
}

func projectedStatuses(
	ctx context.Context,
	queries *sqlitegen.Queries,
	taskIDs taskIDsEncoding,
	liveTaskStatesJSON string,
) (map[workflow.TaskID]*taskpb.TaskStatus, error) {
	if len(taskIDs.values) == 0 {
		return map[workflow.TaskID]*taskpb.TaskStatus{}, nil
	}
	requested := taskIDs.requested
	rows, err := queries.ListWorkflowTaskStatusProjectionByTasks(ctx, sqlitegen.ListWorkflowTaskStatusProjectionByTasksParams{
		TaskIdsJson:        taskIDs.json,
		LiveTaskStatesJson: liveTaskStatesJSON,
	})
	if err != nil {
		return nil, err
	}
	statuses := make(map[workflow.TaskID]*taskpb.TaskStatus, len(taskIDs.values))
	for _, row := range rows {
		taskID := workflow.TaskID(row.TaskID)
		if _, ok := requested[taskID]; !ok {
			return nil, fmt.Errorf("workflow task status projection returned unrequested task %q", taskID)
		}
		if _, duplicate := statuses[taskID]; duplicate {
			return nil, fmt.Errorf("workflow task status projection returned duplicate task %q", taskID)
		}
		status, err := decodeStatus(taskStatusInput{
			TaskID:             row.TaskID,
			Kind:               row.Kind,
			NodeIDsJSON:        row.NodeIdsJson,
			AttentionTypesJSON: row.AttentionTypesJson,
		})
		if err != nil {
			return nil, err
		}
		statuses[taskID] = status
	}
	for taskID := range requested {
		if _, ok := statuses[taskID]; !ok {
			return nil, fmt.Errorf("workflow task status projection omitted task %q", taskID)
		}
	}
	return statuses, nil
}

func pendingApprovalCounts(
	ctx context.Context,
	queries *sqlitegen.Queries,
	encodedTaskIDs taskIDsEncoding,
) (map[workflow.TaskID]int, error) {
	rows, err := queries.ListTaskPendingApprovalsByTasks(ctx, encodedTaskIDs.json)
	if err != nil {
		return nil, err
	}
	requested := encodedTaskIDs.requested
	approvals := make(map[workflow.TaskID]int, len(encodedTaskIDs.values))
	for _, row := range rows {
		taskID := workflow.TaskID(row.SourceTaskID)
		if _, ok := requested[taskID]; !ok {
			return nil, fmt.Errorf("workflow pending approval query returned unrequested task %q", taskID)
		}
		if strings.TrimSpace(row.ID) == "" {
			return nil, fmt.Errorf("workflow Task %q has a blank pending Transition Approval ID", taskID)
		}
		approvals[taskID]++
	}
	return approvals, nil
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

type taskIDsEncoding struct {
	values    []workflow.TaskID
	requested map[workflow.TaskID]struct{}
	json      string
}

func encodeTaskIDs(
	taskIDs []workflow.TaskID,
) (taskIDsEncoding, error) {
	seen := make(map[workflow.TaskID]struct{}, len(taskIDs))
	for _, taskID := range taskIDs {
		if strings.TrimSpace(string(taskID)) == "" {
			return taskIDsEncoding{}, errors.New("workflow task id is required")
		}
		if _, exists := seen[taskID]; exists {
			return taskIDsEncoding{}, fmt.Errorf("workflow task id %q is duplicated", taskID)
		}
		seen[taskID] = struct{}{}
	}
	if taskIDs == nil {
		taskIDs = []workflow.TaskID{}
	}
	raw, err := json.Marshal(taskIDs)
	if err != nil {
		return taskIDsEncoding{}, fmt.Errorf("encode workflow task ids: %w", err)
	}
	return taskIDsEncoding{values: taskIDs, requested: seen, json: string(raw)}, nil
}
