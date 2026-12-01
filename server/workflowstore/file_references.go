package workflowstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/shared/runtimeids"
)

type fileReferences struct {
	before  workflow.Definition
	renames workflow.KeyPairs
}

type referenceUpdates struct {
	prior []sqlitegen.UpdateWorkflowPriorParametersParams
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
	return nil
}
func (s *Store) fileImpact(ctx context.Context, q *sqlitegen.Queries, edit *fileReferences, next workflow.Definition) ([]WorkflowGraphSaveBlocker, *referenceUpdates, error) {
	if edit == nil {
		return nil, nil, nil
	}
	block := func(ref FileReferenceConflict, message string) ([]WorkflowGraphSaveBlocker, *referenceUpdates, error) {
		return []WorkflowGraphSaveBlocker{{Code: "file_task_reference", FileReference: &ref, Message: message, Count: 1}}, nil, nil
	}
	active, err := q.WorkflowActiveBranchKeys(ctx, next.ID)
	if err != nil {
		return nil, nil, err
	}
	byTask := map[string][]workflow.TransitionBranchKey{}
	arrivals := map[string]map[workflow.TransitionBranchKey]map[string]string{}
	for _, row := range active {
		key := workflow.TransitionBranchKey(row.TransitionBranchKey)
		byTask[row.TaskID] = append(byTask[row.TaskID], key)
		if row.ArrivalValuesJson.Valid {
			var values map[string]string
			if err := workflow.UnmarshalString(row.ArrivalValuesJson.String, &values); err != nil {
				return nil, nil, err
			}
			if arrivals[row.TaskID] == nil {
				arrivals[row.TaskID] = map[workflow.TransitionBranchKey]map[string]string{}
			}
			arrivals[row.TaskID][key] = values
		}
	}
	wiring := workflow.DeriveWiring(next)
	for task, keys := range byTask {
		old, ok := workflow.ResolveFanoutJoin(edit.before, keys)
		after, valid := workflow.ResolveFanoutJoin(next, keys)
		ref := FileReferenceConflict{Reason: FileFanoutIdentity, TaskID: workflow.TaskID(task)}
		if !ok || !valid || old.Fanout.ID != after.Fanout.ID || workflow.NodeIDOf(old.Join) != workflow.NodeIDOf(after.Join) {
			if ok {
				ref.Transition = new(workflow.ModelKey(old.Fanout.TransitionID))
				if slices.ContainsFunc(next.TransitionGroups, func(g workflow.TransitionGroup) bool { return g.ID == old.Fanout.ID }) {
					for key, e := range old.InitialEdges {
						if !slices.ContainsFunc(next.Edges, func(c workflow.Edge) bool {
							return c.ID == e.ID && c.TransitionGroupID == old.Fanout.ID && c.Key == e.Key
						}) {
							ref.Reason = FileBranchIdentity
							ref.Branch = &workflow.BranchKey{Transition: *ref.Transition, Branch: workflow.ModelKey(key)}
							break
						}
					}
				}
			}
			return block(ref, fmt.Sprintf("Task %s needs its original Fan-Out and Join", task))
		}
		for _, key := range keys {
			a, b := old.InitialEdges[key], after.InitialEdges[key]
			ref.Branch = &workflow.BranchKey{Transition: workflow.ModelKey(old.Fanout.TransitionID), Branch: workflow.ModelKey(key)}
			if a.ID != b.ID || a.TargetNodeID != b.TargetNodeID || old.BranchJoinEdges[key].ID != after.BranchJoinEdges[key].ID {
				ref.Reason = FileBranchIdentity
				return block(ref, fmt.Sprintf("Task %s needs its original branch %s", task, key))
			}
			if values, arrived := arrivals[task][key]; arrived {
				for _, field := range wiring.RequiredProviderFieldsForJoinEdge(after.BranchJoinEdges[key].ID) {
					if _, ok := requiredArrivalValue(values, field.Name); ok {
						continue
					}
					ref.Parameter = &field.Name
					ref.Reason = FileMissingJoinValue
					return block(ref, fmt.Sprintf("Task %s arrived without required value %s", task, field.Name))
				}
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
					return block(FileReferenceConflict{Reason: FileUnknownFanout, TaskID: workflow.TaskID(scope.TaskID), Branch: &a}, fmt.Sprintf("Task %s has a saved branch scope without an originating Fan-Out", scope.TaskID))
				}
			}
		}
		oldKeys, newKeys := map[workflow.BranchKey]bool{}, map[workflow.BranchKey]bool{}
		for a, b := range edit.renames.Branches {
			oldKeys[a] = true
			newKeys[b] = true
		}
		for _, scopes := range []map[workflow.BranchKey][]workflow.NodeID{workflow.BranchSessionScopes(edit.before, oldKeys), workflow.BranchSessionScopes(next, newKeys)} {
			for branch, nodes := range scopes {
				for _, node := range nodes {
					id, err := runtimeids.GraphEntityIDBlob(string(node))
					if err != nil {
						return nil, nil, err
					}
					session, err := q.OngoingBranchSession(ctx, sqlitegen.OngoingBranchSessionParams{WorkflowID: next.ID, NodeID: id, BranchKey: sql.NullString{String: string(branch.Branch), Valid: true}})
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					if err != nil {
						return nil, nil, err
					}
					return []WorkflowGraphSaveBlocker{{Code: "file_task_reference", Count: 1, FileReference: &FileReferenceConflict{Reason: FileSavedSession, TaskID: workflow.TaskID(session.TaskID), SessionID: &session.SessionID, NodeID: &node, Branch: &branch}}}, nil, nil
				}
			}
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
				return block(FileReferenceConflict{Reason: FileParameterCollision, TaskID: workflow.TaskID(row.TaskID), Transition: &a, Destination: &b}, fmt.Sprintf("Task %s has earlier Parameters for both %s and %s", row.TaskID, a, b))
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
