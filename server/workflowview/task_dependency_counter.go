package workflowview

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"fmt"

	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
)

// TaskDependencyCounter is the startup-time dependency counter used by the
// workflow runner and persisted inspection before the recovered Controller
// exists. Its satisfaction implementation is shared with TaskDependencies.
type TaskDependencyCounter struct {
	queries *sqlitegen.Queries
}

func NewTaskDependencyCounter(metadataStore *metadata.Store) (*TaskDependencyCounter, error) {
	if metadataStore == nil || metadataStore.Queries() == nil {
		return nil, errors.New("metadata store is required")
	}
	return &TaskDependencyCounter{queries: metadataStore.Queries()}, nil
}

func (c *TaskDependencyCounter) CountUnsatisfiedBlockers(ctx context.Context, taskID runtimeids.TaskID) (int, error) {
	if c == nil {
		return 0, errors.New("task dependency counter is required")
	}
	progress, err := taskDependencyProgress(ctx, c.queries, []runtimeids.TaskID{taskID})
	if err != nil {
		return 0, err
	}
	item := progress[taskID]
	return int(item.GetTotalCount() - item.GetSatisfiedCount()), nil
}

func taskDependencyProgress(ctx context.Context, queries *sqlitegen.Queries, taskIDs []runtimeids.TaskID) (map[runtimeids.TaskID]*taskpb.DependencyProgress, error) {
	rows, err := queries.ListTaskDependencyProgressByTasks(ctx, taskIDs)
	if err != nil {
		return nil, err
	}
	progress := make(map[runtimeids.TaskID]*taskpb.DependencyProgress, len(rows))
	for _, row := range rows {
		total, satisfied := row.DependencyTotalCount, row.DependencySatisfiedCount
		if total < 1 || total > workflow.MaxTaskDependencies || satisfied < 0 || satisfied > total {
			return nil, fmt.Errorf("task %q dependency aggregate is invalid: satisfied=%d total=%d", row.TaskID, satisfied, total)
		}
		progress[row.TaskID] = &taskpb.DependencyProgress{SatisfiedCount: int32(satisfied), TotalCount: int32(total)}
	}
	return progress, nil
}
