package workflowview

import (
	"context"
	"core/shared/runtimeids"
	"fmt"

	"core/server/metadata/sqlitegen"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"
)

type taskLabelAssignmentReader interface {
	ListTaskAssignedLabelsByTasks(context.Context, []runtimeids.TaskID) ([]sqlitegen.ListTaskAssignedLabelsByTasksRow, error)
}

func loadTaskLabelsByTask(ctx context.Context, queries taskLabelAssignmentReader, taskIDs []runtimeids.TaskID) (map[runtimeids.TaskID][]*pb.ProjectLabel, error) {
	if len(taskIDs) > serverapi.WorkflowPaginationMaxLimit {
		return nil, fmt.Errorf(
			"task label projection requires at most %d task ids, got %d",
			serverapi.WorkflowPaginationMaxLimit,
			len(taskIDs),
		)
	}
	labelsByTaskID := make(map[runtimeids.TaskID][]*pb.ProjectLabel, len(taskIDs))
	for _, taskID := range taskIDs {
		labelsByTaskID[taskID] = []*pb.ProjectLabel{}
	}
	if len(taskIDs) == 0 {
		return labelsByTaskID, nil
	}
	rows, err := queries.ListTaskAssignedLabelsByTasks(ctx, taskIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		labelIDs, ok := labelsByTaskID[row.TaskID]
		if !ok {
			return nil, fmt.Errorf(
				"task label projection returned unrequested task_id %q",
				row.TaskID,
			)
		}
		labelsByTaskID[row.TaskID] = append(labelIDs, &pb.ProjectLabel{
			Id:   row.LabelID,
			Name: row.LabelName,
		})
	}
	return labelsByTaskID, nil
}

func taskLabelIDsByTask(labelsByTaskID map[runtimeids.TaskID][]*pb.ProjectLabel) map[runtimeids.TaskID][]string {
	labelIDsByTaskID := make(map[runtimeids.TaskID][]string, len(labelsByTaskID))
	for taskID, labels := range labelsByTaskID {
		labelIDs := make([]string, 0, len(labels))
		for _, label := range labels {
			labelIDs = append(labelIDs, label.Id)
		}
		labelIDsByTaskID[taskID] = labelIDs
	}
	return labelIDsByTaskID
}
