package workflowstore

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
)

func validateFanoutTargets(taskID runtimeids.TaskID, targets []workflow.CurrentNode) error {
	if len(targets) < 2 {
		return errors.New("fan-out requires multiple target branches")
	}
	seenBranchKeys := make(map[workflow.TransitionBranchKey]struct{}, len(targets))
	for _, target := range targets {
		branchKey, branchScoped := target.Reference.TransitionBranchKey()
		if !branchScoped || strings.TrimSpace(string(branchKey)) == "" {
			return errors.New("fan-out target branch must be present")
		}
		if _, exists := seenBranchKeys[branchKey]; exists {
			return fmt.Errorf("fan-out transition branch key %q is duplicated", branchKey)
		}
		seenBranchKeys[branchKey] = struct{}{}
		if target.Reference.TaskID != taskID {
			return errors.New("fan-out target task must match its source")
		}
	}
	return nil
}

func insertTaskFanoutTargets(
	ctx context.Context,
	q *sqlitegen.Queries,
	taskID runtimeids.TaskID,
	targets []workflow.CurrentNode,
	associatedAt time.Time,
) error {
	if err := validateFanoutTargets(taskID, targets); err != nil {
		return err
	}
	if err := q.InsertTaskActiveFanout(ctx, taskID); err != nil {
		return err
	}
	for _, target := range targets {
		branchKey, _ := target.Reference.TransitionBranchKey()
		if err := q.InsertTaskActiveFanoutBranch(ctx, sqlitegen.InsertTaskActiveFanoutBranchParams{
			TaskID:              taskID,
			TransitionBranchKey: string(branchKey),
		}); err != nil {
			return err
		}
		if err := insertTaskCurrentNode(ctx, q, target, associatedAt); err != nil {
			return err
		}
	}
	return nil
}
