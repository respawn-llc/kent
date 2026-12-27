package workflowstore

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"

	"core/server/metadata/sqlitegen"
)

type LinkedWorkflowDeleteMode uint8

const (
	DeleteWorkflowTasksOnly LinkedWorkflowDeleteMode = iota + 1
	DeleteWorkflowTasksAndFile
)

type LinkedWorkflowDeleteBlockerKind uint8

const (
	LinkedWorkflowDeleteImpactChanged LinkedWorkflowDeleteBlockerKind = iota + 1
	LinkedWorkflowDeleteCurrentNodes
	LinkedWorkflowDeletePendingApprovals
	LinkedWorkflowDeleteDefaultRequired
)

type LinkedWorkflowDeleteBlocker struct {
	Kind  LinkedWorkflowDeleteBlockerKind
	Count int64
}

type LinkedWorkflowDeleteImpact struct {
	sqlitegen.GetLinkedWorkflowDeleteImpactRow
	Mode LinkedWorkflowDeleteMode
}

type LinkedWorkflowDeleteResult struct {
	Deleted  bool
	Impact   LinkedWorkflowDeleteImpact
	Blockers []LinkedWorkflowDeleteBlocker
	TaskAttentionResolution
}

func (i LinkedWorkflowDeleteImpact) Blockers(replacementDefault *string) []LinkedWorkflowDeleteBlocker {
	return slices.DeleteFunc([]LinkedWorkflowDeleteBlocker{
		{LinkedWorkflowDeleteCurrentNodes, i.CurrentNodeCount},
		{LinkedWorkflowDeletePendingApprovals, i.PendingApprovalCount},
		{LinkedWorkflowDeleteDefaultRequired, i.DefaultReplacementCount},
	}, func(b LinkedWorkflowDeleteBlocker) bool {
		return b.Count <= 0 || b.Kind == LinkedWorkflowDeleteDefaultRequired && replacementDefault != nil
	})
}

func (s *Store) PreviewLinkedWorkflowDelete(ctx context.Context, linkID string, mode LinkedWorkflowDeleteMode) (LinkedWorkflowDeleteImpact, error) {
	return linkedWorkflowDeleteImpact(ctx, s.queries, linkID, mode)
}

func linkedWorkflowDeleteImpact(ctx context.Context, q *sqlitegen.Queries, linkID string, mode LinkedWorkflowDeleteMode) (LinkedWorkflowDeleteImpact, error) {
	if mode != DeleteWorkflowTasksOnly && mode != DeleteWorkflowTasksAndFile {
		return LinkedWorkflowDeleteImpact{}, fmt.Errorf("invalid Workflow deletion mode: %d", mode)
	}
	row, err := q.GetLinkedWorkflowDeleteImpact(ctx, linkID)
	if err != nil {
		return LinkedWorkflowDeleteImpact{}, err
	}
	if mode == DeleteWorkflowTasksOnly {
		row.OtherProjectCount, row.DefaultReplacementCount = 0, 0
		row.Path = sql.NullString{}
	} else if row.Path.Valid && row.CanonicalRootPath.Valid {
		row.Path.String = filepath.Join(row.CanonicalRootPath.String, row.Path.String)
	}
	row.CanonicalRootPath = sql.NullString{}
	return LinkedWorkflowDeleteImpact{row, mode}, nil
}

func (s *Store) ListLinkedWorkflowTaskIDs(ctx context.Context, linkID string) ([]string, error) {
	return s.queries.ListLinkedWorkflowTaskIDs(ctx, linkID)
}

func (s *Store) DeleteLinkedWorkflowTasks(ctx context.Context, current LinkedWorkflowDeleteImpact, admittedTaskIDs []string, replacementDefault *string) (LinkedWorkflowDeleteResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if _, err := q.AcquireProjectDeleteWriteLock(ctx, current.ProjectID); err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	impact, err := linkedWorkflowDeleteImpact(ctx, q, current.LinkID, current.Mode)
	if err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	taskIDs, err := q.ListLinkedWorkflowTaskIDs(ctx, current.LinkID)
	if err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	result := LinkedWorkflowDeleteResult{Impact: impact, Blockers: impact.Blockers(replacementDefault)}
	if current != impact || !slices.Equal(taskIDs, admittedTaskIDs) {
		result.Blockers = append(result.Blockers, LinkedWorkflowDeleteBlocker{LinkedWorkflowDeleteImpactChanged, 1})
	}
	if len(result.Blockers) > 0 {
		return result, nil
	}
	result.TaskAttentionResolution, err = s.workflowTasksAttentionResolution(ctx, q, taskIDs)
	if err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	now := s.now().UnixMilli()
	if err := q.TouchLinkedWorkflowDependencySurvivors(ctx, sqlitegen.TouchLinkedWorkflowDependencySurvivorsParams{LinkID: impact.LinkID, UpdatedAtUnixMs: now}); err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	// Current nodes can restrict deletion of their Task-owned fanout rows.
	if err := q.DeleteLinkedWorkflowTaskCurrentNodes(ctx, impact.LinkID); err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	deleted, err := q.DeleteLinkedWorkflowTasks(ctx, impact.LinkID)
	if err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	if deleted != impact.TaskCount {
		return LinkedWorkflowDeleteResult{}, fmt.Errorf("delete Tasks for Workflow link %q: deleted %d, expected %d", impact.LinkID, deleted, impact.TaskCount)
	}
	if impact.Mode == DeleteWorkflowTasksAndFile {
		replacements, err := unlinkUnreferencedWorkflow(ctx, q, now, impact.ProjectID, impact.LinkID, replacementDefault)
		if err != nil {
			return LinkedWorkflowDeleteResult{}, err
		}
		if replacements > 0 {
			result.Blockers = append(result.Blockers, LinkedWorkflowDeleteBlocker{LinkedWorkflowDeleteDefaultRequired, replacements})
			return result, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	result.Deleted = true
	return result, nil
}
