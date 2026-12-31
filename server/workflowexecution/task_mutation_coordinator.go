package workflowexecution

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"fmt"
	"sort"

	"core/server/mutationlane"
)

type taskMutationContextKey struct{}

type activeTaskMutation struct {
	coordinator *TaskMutationCoordinator
	taskID      runtimeids.TaskID
	parent      *activeTaskMutation
}

// TaskMutationCoordinator serializes lifecycle mutations for one Task while
// allowing unrelated Tasks to proceed independently.
type TaskMutationCoordinator struct {
	lanes *mutationlane.MutationLaneRegistry[runtimeids.TaskID]
}

func NewTaskMutationCoordinator() *TaskMutationCoordinator {
	return &TaskMutationCoordinator{
		lanes: mutationlane.NewMutationLaneRegistry[runtimeids.TaskID](),
	}
}

func (c *TaskMutationCoordinator) Run(
	ctx context.Context,
	taskID runtimeids.TaskID,
	operation func(context.Context) error,
) error {
	if c == nil {
		return errors.New("task mutation coordinator is required")
	}
	if ctx == nil {
		return errors.New("task mutation context is required")
	}
	if operation == nil {
		return errors.New("task mutation operation is required")
	}
	if taskID.IsZero() {
		return errors.New("workflow task id is required")
	}
	active, _ := ctx.Value(taskMutationContextKey{}).(*activeTaskMutation)
	if active.owns(c, taskID) {
		return operation(ctx)
	}
	if c.lanes == nil {
		return errors.New("task mutation coordinator is uninitialized")
	}
	lease, err := c.lanes.Acquire(ctx, taskID)
	if err != nil {
		return err
	}
	defer lease.Release()
	return operation(context.WithValue(ctx, taskMutationContextKey{}, &activeTaskMutation{
		coordinator: c,
		taskID:      taskID,
		parent:      active,
	}))
}

func (m *activeTaskMutation) owns(c *TaskMutationCoordinator, taskID runtimeids.TaskID) bool {
	for current := m; current != nil; current = current.parent {
		if current.coordinator == c && current.taskID == taskID {
			return true
		}
	}
	return false
}

func (c *TaskMutationCoordinator) RunMany(
	ctx context.Context,
	taskIDs []runtimeids.TaskID,
	operation func(context.Context) error,
) error {
	if operation == nil {
		return errors.New("task mutation operation is required")
	}
	ordered := append([]runtimeids.TaskID(nil), taskIDs...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].String() < ordered[j].String() })
	for index, taskID := range ordered {
		if taskID.IsZero() {
			return fmt.Errorf("workflow task id at index %d is required", index)
		}
		if index > 0 && taskID == ordered[index-1] {
			return fmt.Errorf("workflow task id %q is duplicated", taskID)
		}
	}
	var run func(context.Context, int) error
	run = func(ctx context.Context, index int) error {
		if index == len(ordered) {
			return operation(ctx)
		}
		return c.Run(ctx, ordered[index], func(ctx context.Context) error {
			return run(ctx, index+1)
		})
	}
	return run(ctx, 0)
}
func RunTaskMutation[T any](
	ctx context.Context,
	coordinator *TaskMutationCoordinator,
	taskID runtimeids.TaskID,
	operation func(context.Context) (T, error),
) (T, error) {
	var result T
	if operation == nil {
		return result, errors.New("task mutation operation is required")
	}
	err := coordinator.Run(ctx, taskID, func(ctx context.Context) error {
		var err error
		result, err = operation(ctx)
		return err
	})
	return result, err
}
