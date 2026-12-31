package workflowview

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"fmt"
	"sort"
	"strings"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/shared/protoapi"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"

	"google.golang.org/protobuf/types/known/emptypb"
)

type TaskDependencies struct {
	*TaskDependencyCounter
	projection *TaskStatusProjection
}

func NewTaskDependencies(projection *TaskStatusProjection, counter *TaskDependencyCounter) (*TaskDependencies, error) {
	if projection == nil {
		return nil, errors.New("task status projection is required")
	}
	if counter == nil {
		return nil, errors.New("task dependency counter is required")
	}
	return &TaskDependencies{TaskDependencyCounter: counter, projection: projection}, nil
}

func (d *TaskDependencies) ListTaskDependencies(ctx context.Context, taskID runtimeids.TaskID, requested *taskpb.DependencyDirection) (*taskpb.DependencyListSuccess, error) {
	if d == nil {
		return nil, errors.New("task dependencies are required")
	}
	subject, err := d.queries.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	observation, err := d.projection.Observe(nil)
	if err != nil {
		return nil, err
	}
	facts, err := d.projectTaskDependencies(ctx, subject.ID, observation)
	if err != nil {
		return nil, err
	}
	result := &taskpb.DependencyListSuccess{
		TaskId: subject.ID.String(), ShortId: subject.ShortID,
		Directions: make([]*taskpb.DependencyListDirection, 0, len(facts.Directions)),
	}
	for _, direction := range facts.Directions {
		if direction.TotalCount == 0 || (requested != nil && *requested != direction.Direction) {
			continue
		}
		result.Directions = append(result.Directions, &taskpb.DependencyListDirection{
			Direction: direction.Direction, TotalCount: direction.TotalCount,
			UnsatisfiedCount: direction.UnsatisfiedCount, Items: direction.Items,
		})
	}
	return result, nil
}

func (d *TaskDependencies) projectTaskDependencies(
	ctx context.Context,
	taskID runtimeids.TaskID,
	observation TaskStatusObservation,
) (*taskpb.TaskDependencies, error) {
	rows, err := d.queries.ListTaskDependencyProjectionRows(ctx, sqlitegen.ListTaskDependencyProjectionRowsParams{
		TaskID: taskID, LiveTaskStatesJson: observation.LiveTaskStatesJSON,
	})
	if err != nil {
		return nil, fmt.Errorf("list task dependencies for %q: %w", taskID, err)
	}
	if len(rows) > workflow.MaxTaskDependencies*2 {
		return nil, fmt.Errorf("task %q exceeds dependency limit %d per direction", taskID, workflow.MaxTaskDependencies)
	}
	result := &taskpb.TaskDependencies{}
	blockers := &taskpb.DependencyDirectionProjection{
		Direction:        taskpb.DependencyDirection_DEPENDENCY_DIRECTION_BLOCKED_BY,
		UnsatisfiedCount: &result.UnsatisfiedBlockerCount,
	}
	blocks := &taskpb.DependencyDirectionProjection{Direction: taskpb.DependencyDirection_DEPENDENCY_DIRECTION_BLOCKS}
	result.Directions = []*taskpb.DependencyDirectionProjection{blockers, blocks}
	seen := make(map[runtimeids.TaskID]struct{}, len(rows))
	for _, row := range rows {
		direction, err := protoapi.TaskDependencyDirection.Encode(row.Direction)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(row.ShortID.String) == "" || !row.Title.Valid || row.WorkflowID == nil {
			return nil, fmt.Errorf("task %q dependency projection returned incomplete related Task %q", taskID, row.TaskID)
		}
		if _, duplicate := seen[row.TaskID]; duplicate {
			return nil, fmt.Errorf("workflow task id %q is duplicated", row.TaskID)
		}
		seen[row.TaskID] = struct{}{}
		status, err := decodeStatus(taskStatusInput{TaskID: row.TaskID, Kind: row.Kind,
			NodeIDsJSON: row.NodeIdsJson, AttentionTypesJSON: row.AttentionTypesJson})
		if err != nil {
			return nil, err
		}
		item := &taskpb.DependencyItem{
			TaskId: row.TaskID.String(), ShortId: row.ShortID.String, Title: row.Title.String,
			WorkflowId: row.WorkflowID.String(), Status: status,
		}
		if direction == blockers.Direction {
			satisfaction := taskpb.DependencySatisfaction_DEPENDENCY_SATISFACTION_SATISFIED
			if !taskDone(item.Status) {
				result.UnsatisfiedBlockerCount++
				satisfaction = taskpb.DependencySatisfaction_DEPENDENCY_SATISFACTION_UNSATISFIED
			}
			item.Satisfaction = &satisfaction
			blockers.Items = append(blockers.Items, item)
		} else {
			blocks.Items = append(blocks.Items, item)
		}
	}
	for _, direction := range result.Directions {
		// The query orders each direction by Short ID. Keep that order within
		// each status group.
		items := direction.Items
		sort.SliceStable(items, func(i, j int) bool {
			return !taskDone(items[i].Status) && taskDone(items[j].Status)
		})
		direction.TotalCount = int32(len(items))
		direction.AddAvailability, err = addAvailability(len(items))
		if err != nil {
			return nil, err
		}
	}
	result.BlockerCount = blockers.TotalCount
	result.DirectlyBlockedTaskCount = blocks.TotalCount
	return result, nil
}

func addAvailability(count int) (*taskpb.DependencyAddAvailability, error) {
	availability, err := (workflow.TaskDependencyPolicy{}).AddAvailability(int64(count))
	if err != nil {
		return nil, err
	}
	switch availability.Kind {
	case workflow.TaskDependencyAddAvailable:
		return &taskpb.DependencyAddAvailability{
			Availability: &taskpb.DependencyAddAvailability_Available{
				Available: &taskpb.DependencyAvailable{RemainingCapacity: int32(*availability.RemainingCapacity)},
			},
		}, nil
	case workflow.TaskDependencyAddLimitReached:
		return &taskpb.DependencyAddAvailability{
			Availability: &taskpb.DependencyAddAvailability_LimitReached{LimitReached: &emptypb.Empty{}},
		}, nil
	default:
		return nil, fmt.Errorf("task dependency availability has invalid kind %q", availability.Kind)
	}
}
