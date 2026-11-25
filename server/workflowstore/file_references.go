package workflowstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/shared/runtimeids"
)

type fileReferences struct {
	before  workflow.Definition
	renames workflowfile.Renames
}

type referenceUpdates struct {
	prior  []sqlitegen.UpdateWorkflowPriorParametersParams
	remove []sqlitegen.DeleteWorkflowBranchSessionParams
	insert []sqlitegen.UpsertBranchSessionWorkflowNodeAssociationParams
}

func (u *referenceUpdates) apply(ctx context.Context, q *sqlitegen.Queries) error {
	if u == nil {
		return nil
	}
	for _, v := range u.prior {
		if err := q.UpdateWorkflowPriorParameters(ctx, v); err != nil {
			return err
		}
	}
	for _, v := range u.remove {
		if err := q.DeleteWorkflowBranchSession(ctx, v); err != nil {
			return err
		}
	}
	for _, v := range u.insert {
		if err := q.UpsertBranchSessionWorkflowNodeAssociation(ctx, v); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) fileImpact(ctx context.Context, q *sqlitegen.Queries, edit *fileReferences, next workflow.Definition) ([]WorkflowGraphSaveBlocker, *referenceUpdates, error) {
	if edit == nil {
		return nil, nil, nil
	}
	block := func(message string) ([]WorkflowGraphSaveBlocker, *referenceUpdates, error) {
		return []WorkflowGraphSaveBlocker{{Code: "file_task_reference", Message: message, Count: 1}}, nil, nil
	}
	active, err := q.WorkflowActiveBranchKeys(ctx, next.ID)
	if err != nil {
		return nil, nil, err
	}
	byTask := map[string][]workflow.TransitionBranchKey{}
	for _, row := range active {
		byTask[row.TaskID] = append(byTask[row.TaskID], workflow.TransitionBranchKey(row.TransitionBranchKey))
	}
	for task, keys := range byTask {
		old, ok := workflow.ResolveFanoutJoin(edit.before, keys)
		after, valid := workflow.ResolveFanoutJoin(next, keys)
		if !ok || !valid || old.FanoutID != after.FanoutID || workflow.NodeIDOf(old.Join) != workflow.NodeIDOf(after.Join) {
			return block(fmt.Sprintf("Task %s needs its original Fan-Out and Join", task))
		}
		for _, key := range keys {
			a, b := old.InitialEdges[key], after.InitialEdges[key]
			if a.ID != b.ID || a.TargetNodeID != b.TargetNodeID || old.BranchJoinEdges[key].ID != after.BranchJoinEdges[key].ID {
				return block(fmt.Sprintf("Task %s needs its original branch %s", task, key))
			}
		}
	}
	updates := &referenceUpdates{}
	if len(edit.renames.Branches) > 0 {
		scopes, err := q.WorkflowLiveBranchScopes(ctx, next.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, scope := range scopes {
			if _, ok := byTask[scope.TaskID]; ok {
				continue
			} // Already checked against its complete active Fan-Out.
			for a, b := range edit.renames.Branches {
				if a.Branch != b.Branch && string(a.Branch) == scope.TransitionBranchKey.String {
					return block(fmt.Sprintf("Task %s has a saved branch scope without an originating Fan-Out", scope.TaskID))
				}
			}
		}
		sessions, err := q.WorkflowSavedBranchSessions(ctx, next.ID)
		if err != nil {
			return nil, nil, err
		}
		if reason, err := updates.planSessions(edit, next, sessions); err != nil {
			return nil, nil, err
		} else if reason != "" {
			return block(reason)
		}
	}
	if len(edit.renames.Transitions) == 0 {
		return nil, updates, nil
	}
	rows, err := q.WorkflowPriorParameters(ctx, next.ID)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		v, err := priorValuesFromJSON(s.priorValuesContract, row.PriorNodeValuesJson)
		if err != nil {
			return nil, nil, err
		}
		before := v.TransitionParameters
		v.TransitionParameters = maps.Clone(before)
		for a := range edit.renames.Transitions {
			delete(v.TransitionParameters, workflow.ModelKey(a))
		}
		changed := false
		for a, b := range edit.renames.Transitions {
			vals, ok := before[workflow.ModelKey(a)]
			if !ok {
				continue
			}
			if _, exists := v.TransitionParameters[workflow.ModelKey(b)]; exists {
				return block(fmt.Sprintf("Task %s has earlier Parameters for both %s and %s", row.TaskID, a, b))
			}
			v.TransitionParameters[workflow.ModelKey(b)] = vals
			changed = true
		}
		if changed {
			raw, err := json.Marshal(v)
			if err != nil {
				return nil, nil, err
			}
			updates.prior = append(updates.prior, sqlitegen.UpdateWorkflowPriorParametersParams{TaskID: row.TaskID, NodeID: row.NodeID, TransitionBranchKey: row.TransitionBranchKey, PriorNodeValuesJson: string(raw)})
		}
	}
	return nil, updates, nil
}

func (u *referenceUpdates) planSessions(edit *fileReferences, next workflow.Definition, rows []sqlitegen.WorkflowSavedBranchSessionsRow) (string, error) {
	parents := map[workflow.TransitionGroupID]workflowfile.Key{}
	for _, g := range edit.before.TransitionGroups {
		parents[g.ID] = workflowfile.Key(g.TransitionID)
	}
	type address struct {
		session string
		node    workflow.NodeID
		branch  workflow.TransitionBranchKey
	}
	destinations := map[address]bool{}
	for _, row := range rows {
		nodeText, err := runtimeids.GraphEntityIDText(row.NodeID)
		if err != nil {
			return "", err
		}
		node := workflow.NodeID(nodeText)
		branch := workflow.TransitionBranchKey(row.TransitionBranchKey.String)
		dst := address{row.SessionID, node, branch}
		reason := fmt.Sprintf("Session %s has an ambiguous saved branch %s at Node %s", row.SessionID, branch, node)
		for a, b := range edit.renames.Branches {
			if a.Branch == b.Branch || a.Branch != workflowfile.Key(branch) {
				continue
			}
			owners := workflow.BranchScopeOwners(edit.before, node, branch)
			if len(owners) != 1 {
				if row.IsDone != 0 {
					continue
				}
				return reason, nil
			}
			for owner := range owners {
				if parents[owner] != a.Transition {
					continue
				}
				after := workflow.BranchScopeOwners(next, node, workflow.TransitionBranchKey(b.Branch))
				if _, ok := after[owner]; !ok || len(after) != 1 {
					if row.IsDone != 0 {
						continue
					}
					return reason, nil
				}
				dst.branch = workflow.TransitionBranchKey(b.Branch)
				u.remove = append(u.remove, sqlitegen.DeleteWorkflowBranchSessionParams{SessionID: row.SessionID, NodeID: row.NodeID, TransitionBranchKey: row.TransitionBranchKey})
				u.insert = append(u.insert, sqlitegen.UpsertBranchSessionWorkflowNodeAssociationParams{SessionID: row.SessionID, NodeID: row.NodeID, AssociatedAtUnixMs: row.AssociatedAtUnixMs, TransitionBranchKey: sql.NullString{String: string(dst.branch), Valid: true}})
			}
		}
		if destinations[dst] {
			return reason, nil
		}
		destinations[dst] = true
	}
	return "", nil
}
