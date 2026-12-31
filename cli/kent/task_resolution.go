package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"core/shared/apicontract"
	"core/shared/config"
	"core/shared/protoapi"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type workflowTaskNotFoundError struct{ error }

const taskProjectFlagHelp = "Disambiguate a shared Task Short ID with a Project key, UUID, or Workspace path"

func (e workflowTaskNotFoundError) Unwrap() error { return serverapi.ErrWorkflowTaskNotFound }

type workflowTaskSelectorKind uint8

const (
	workflowTaskSelectorTaskID workflowTaskSelectorKind = iota
	workflowTaskSelectorShortID
)

type workflowTaskSelector struct {
	kind  workflowTaskSelectorKind
	value string
}

func classifyWorkflowTaskSelector(ref string) (workflowTaskSelector, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return workflowTaskSelector{}, errors.New("task id is required")
	}
	upper := strings.ToUpper(trimmed)
	if key, sequence, ok := strings.Cut(upper, "-"); ok && protoapi.IsProjectKey(key) && sequence != "" {
		decimal := true
		for _, digit := range sequence {
			if digit < '0' || digit > '9' {
				decimal = false
				break
			}
		}
		if decimal {
			return workflowTaskSelector{kind: workflowTaskSelectorShortID, value: upper}, nil
		}
	}
	taskID, err := runtimeids.ParseTaskID(ref)
	if err != nil {
		return workflowTaskSelector{}, err
	}
	return workflowTaskSelector{kind: workflowTaskSelectorTaskID, value: taskID.String()}, nil
}

func workflowTaskList(ctx context.Context, remote apicontract.WorkflowService, req *taskpb.ListRequest) (*taskpb.ListSuccess, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, workflowCommandTimeout)
	defer cancel()
	return remote.ListWorkflowTasks(rpcCtx, req)
}

func resolveWorkflowTaskID(
	ctx context.Context,
	cfg config.Connection,
	projects apicontract.ProjectViewService,
	workflows apicontract.WorkflowService,
	projectRef *string,
	ref string,
) (string, error) {
	task, err := resolveWorkflowTask(ctx, cfg, projects, workflows, projectRef, ref)
	if err != nil {
		return "", err
	}
	return task.Summary.Id, nil
}

func resolveWorkflowTask(
	ctx context.Context,
	cfg config.Connection,
	projects apicontract.ProjectViewService,
	workflows apicontract.WorkflowService,
	projectRef *string,
	ref string,
) (*taskpb.TaskDetail, error) {
	selector, err := classifyWorkflowTaskSelector(ref)
	if err != nil {
		return nil, err
	}
	if selector.kind == workflowTaskSelectorTaskID {
		detail, err := getWorkflowTaskByID(ctx, workflows, selector.value)
		if err != nil && isWorkflowTaskNotFound(err) {
			return nil, workflowTaskNotFoundError{err}
		}
		return detail, err
	}
	detail, err := getWorkflowTaskByShortID(ctx, workflows, selector.value)
	if errors.Is(err, serverapi.ErrWorkflowTaskShortIDAmbiguous) {
		if projectRef == nil {
			return nil, fmt.Errorf("%w; use --project or the full Task UUID", err)
		}
		if strings.TrimSpace(*projectRef) == "" {
			return nil, fmt.Errorf("%w; provide a Project with --project or use the full Task UUID", err)
		}
		projectID, projectErr := resolveWorkflowProjectID(ctx, cfg, projects, *projectRef)
		if projectErr != nil {
			return nil, fmt.Errorf("%w; use a Project with a matching Task or the full Task UUID", projectErr)
		}
		detail, err = getWorkflowTaskByProjectShortID(ctx, workflows, projectID, selector.value)
		if isWorkflowTaskNotFound(err) {
			return nil, workflowTaskNotFoundError{fmt.Errorf("task %q not found in the selected Project; use a Project with a matching Task or the full Task UUID", selector.value)}
		}
		return detail, err
	}
	if err != nil {
		if isWorkflowTaskNotFound(err) {
			return nil, workflowTaskNotFoundError{fmt.Errorf("task %q not found", selector.value)}
		}
		return nil, err
	}
	return detail, nil
}

func isWorkflowTaskNotFound(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, serverapi.ErrWorkflowTaskNotFound)
}

func getWorkflowTaskByID(ctx context.Context, remote apicontract.WorkflowService, taskID string) (*taskpb.TaskDetail, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, workflowCommandTimeout)
	defer cancel()
	resp, err := remote.GetWorkflowTask(rpcCtx, &taskpb.GetRequest{TaskId: &taskID})
	if err != nil {
		return nil, err
	}
	return resp.Task, nil
}

func getWorkflowTaskByProjectShortID(ctx context.Context, remote apicontract.WorkflowService, projectID string, shortID string) (*taskpb.TaskDetail, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, workflowCommandTimeout)
	defer cancel()
	resp, err := remote.GetWorkflowTask(rpcCtx, &taskpb.GetRequest{ProjectId: &projectID, ShortId: &shortID})
	if err != nil {
		return nil, err
	}
	return resp.Task, nil
}

func getWorkflowTaskByShortID(ctx context.Context, remote apicontract.WorkflowService, shortID string) (*taskpb.TaskDetail, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, workflowCommandTimeout)
	defer cancel()
	resp, err := remote.GetWorkflowTask(rpcCtx, &taskpb.GetRequest{ShortId: &shortID})
	if err != nil {
		return nil, err
	}
	return resp.Task, nil
}
