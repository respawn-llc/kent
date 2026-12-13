package workflowstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	for _, v := range u.prior {
		if err := q.UpdateWorkflowPriorParameters(ctx, v); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) fileImpact(ctx context.Context, q *sqlitegen.Queries, edit *fileReferences, next workflow.Definition, updates *referenceUpdates) ([]WorkflowGraphSaveBlocker, error) {
	if b, err := edit.activeFanouts(ctx, q, next); err != nil || b != nil {
		return b, err
	}
	if len(edit.renames.Branches) > 0 {
		if b, err := edit.liveScopes(ctx, q); err != nil || b != nil {
			return b, err
		}
		if b, err := edit.savedSessions(ctx, q, next); err != nil || b != nil {
			return b, err
		}
	}
	if len(edit.renames.Transitions) == 0 {
		return nil, nil
	}
	return s.priorMoves(ctx, q, next.ID, edit.renames.Transitions, updates)
}

func blockReference(ref FileReferenceConflict) ([]WorkflowGraphSaveBlocker, error) {
	return []WorkflowGraphSaveBlocker{{Code: "file_task_reference", FileReference: &ref, Count: 1}}, nil
}

func (edit *fileReferences) activeFanouts(ctx context.Context, q *sqlitegen.Queries, next workflow.Definition) ([]WorkflowGraphSaveBlocker, error) {
	active, err := q.WorkflowActiveBranchKeys(ctx, next.ID)
	if err != nil {
		return nil, err
	}
	byTask := map[string][]workflow.TransitionBranchKey{}
	arrivals := map[sqlitegen.WorkflowBranchArrivalParams]bool{}
	for _, row := range active {
		key := workflow.TransitionBranchKey(row.TransitionBranchKey)
		byTask[row.TaskID] = append(byTask[row.TaskID], key)
		if row.ArrivalState == "arrived" {
			arrivals[sqlitegen.WorkflowBranchArrivalParams{TaskID: row.TaskID, TransitionBranchKey: row.TransitionBranchKey}] = true
		}
	}
	var wiring workflow.DerivedWiring
	if len(arrivals) > 0 {
		wiring = workflow.DeriveWiring(next)
	}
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
			return blockReference(ref)
		}
		for _, key := range keys {
			a, b := old.InitialEdges[key], after.InitialEdges[key]
			ref.Branch = &workflow.BranchKey{Transition: workflow.ModelKey(old.Fanout.TransitionID), Branch: workflow.ModelKey(key)}
			if a.ID != b.ID || a.TargetNodeID != b.TargetNodeID || old.BranchJoinEdges[key].ID != after.BranchJoinEdges[key].ID {
				ref.Reason = FileBranchIdentity
				return blockReference(ref)
			}
			arrival := sqlitegen.WorkflowBranchArrivalParams{TaskID: task, TransitionBranchKey: string(key)}
			if !arrivals[arrival] {
				continue
			}
			fields := wiring.RequiredProviderFieldsForJoinEdge(after.BranchJoinEdges[key].ID)
			if len(fields) == 0 {
				continue
			}
			raw, err := q.WorkflowBranchArrival(ctx, arrival)
			if err != nil {
				return nil, err
			}
			var values map[string]string
			if err := workflow.UnmarshalString(raw.String, &values); err != nil {
				return nil, err
			}
			for _, field := range fields {
				if _, ok := requiredArrivalValue(values, field.Name); ok {
					continue
				}
				ref.Parameter = &field.Name
				ref.Reason = FileMissingJoinValue
				return blockReference(ref)
			}
		}
	}
	return nil, nil
}

func (edit *fileReferences) liveScopes(ctx context.Context, q *sqlitegen.Queries) ([]WorkflowGraphSaveBlocker, error) {
	for a := range edit.renames.Branches {
		task, err := q.WorkflowUnresolvedBranchScope(ctx, sqlitegen.WorkflowUnresolvedBranchScopeParams{WorkflowID: edit.before.ID, BranchKey: sql.NullString{String: string(a.Branch), Valid: true}})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return blockReference(FileReferenceConflict{Reason: FileUnknownFanout, TaskID: workflow.TaskID(task), Branch: &a})
	}
	return nil, nil
}

func (edit *fileReferences) savedSessions(ctx context.Context, q *sqlitegen.Queries, next workflow.Definition) ([]WorkflowGraphSaveBlocker, error) {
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
					return nil, err
				}
				session, err := q.OngoingBranchSession(ctx, sqlitegen.OngoingBranchSessionParams{WorkflowID: next.ID, NodeID: id, BranchKey: sql.NullString{String: string(branch.Branch), Valid: true}})
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return nil, err
				}
				return blockReference(FileReferenceConflict{Reason: FileSavedSession, TaskID: workflow.TaskID(session.TaskID), SessionID: &session.SessionID, NodeID: &node, Branch: &branch})
			}
		}
	}
	return nil, nil
}

func (s *Store) priorMoves(ctx context.Context, q *sqlitegen.Queries, id runtimeids.WorkflowID, moves map[workflow.ModelKey]workflow.ModelKey, updates *referenceUpdates) ([]WorkflowGraphSaveBlocker, error) {
	keys, err := json.Marshal(slices.Collect(maps.Keys(moves)))
	if err != nil {
		return nil, err
	}
	rows, err := q.WorkflowPriorParameters(ctx, sqlitegen.WorkflowPriorParametersParams{WorkflowID: id, KeysJson: string(keys)})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		v, err := priorValuesFromJSON(s.priorValuesContract, row.PriorNodeValuesJson)
		if err != nil {
			return nil, err
		}
		before := v.TransitionParameters
		for a, b := range moves {
			_, moving := before[a]
			_, occupied := before[b]
			_, vacated := moves[b]
			if moving && occupied && !vacated {
				return blockReference(FileReferenceConflict{Reason: FileParameterCollision, TaskID: workflow.TaskID(row.TaskID), Transition: &a, Destination: &b})
			}
		}
		if updates != nil {
			v.TransitionParameters = make(map[workflow.ModelKey]map[string]string, len(before))
			for k, vals := range before {
				if dest, ok := moves[k]; ok {
					k = dest
				}
				v.TransitionParameters[k] = vals
			}
			raw, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			updates.prior = append(updates.prior, sqlitegen.UpdateWorkflowPriorParametersParams{TaskID: row.TaskID, NodeID: row.NodeID, TransitionBranchKey: row.TransitionBranchKey, PriorNodeValuesJson: string(raw)})
		}
	}
	return nil, nil
}
