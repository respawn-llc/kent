package workflowstore

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"

	"core/server/metadata/sqlitegen"
	"core/shared/runtimeids"
)

type LinkedWorkflowDeleteImpact struct {
	LinkID                  string
	ProjectID               string
	WorkflowID              runtimeids.WorkflowID
	Version                 int64
	TaskCount               int64
	CurrentNodeCount        int64
	PendingApprovalCount    int64
	DeleteFile              bool
	Path                    sql.NullString
	OtherProjectCount       int64
	DefaultReplacementCount int64
}

type LinkedWorkflowDeleteResult struct {
	Impact   LinkedWorkflowDeleteImpact
	Blockers LinkedWorkflowDeleteBlockers
	TaskAttentionResolution
}

type LinkedWorkflowDeleteBlockers struct {
	ImpactChanged    bool
	CurrentNodes     int64
	PendingApprovals int64
	DefaultRequired  int64
}

func (b LinkedWorkflowDeleteBlockers) Blocked() bool {
	return b != (LinkedWorkflowDeleteBlockers{})
}

func (i LinkedWorkflowDeleteImpact) Blockers(replacementDefault *string) LinkedWorkflowDeleteBlockers {
	b := LinkedWorkflowDeleteBlockers{CurrentNodes: i.CurrentNodeCount, PendingApprovals: i.PendingApprovalCount}
	if replacementDefault == nil {
		b.DefaultRequired = i.DefaultReplacementCount
	}
	return b
}

func (s *Store) PreviewLinkedWorkflowDelete(ctx context.Context, linkID string, deleteFile bool) (LinkedWorkflowDeleteImpact, error) {
	return linkedWorkflowDeleteImpact(ctx, s.queries, linkID, deleteFile)
}

func linkedWorkflowDeleteImpact(ctx context.Context, q *sqlitegen.Queries, linkID string, deleteFile bool) (LinkedWorkflowDeleteImpact, error) {
	row, err := q.GetLinkedWorkflowDeleteImpact(ctx, linkID)
	if err != nil {
		return LinkedWorkflowDeleteImpact{}, err
	}
	impact := LinkedWorkflowDeleteImpact{
		LinkID: row.LinkID, ProjectID: row.ProjectID, WorkflowID: row.WorkflowID, Version: row.Version,
		TaskCount: row.TaskCount, CurrentNodeCount: row.CurrentNodeCount, PendingApprovalCount: row.PendingApprovalCount,
		DeleteFile: deleteFile,
	}
	if deleteFile {
		impact.OtherProjectCount = row.OtherProjectCount
		impact.DefaultReplacementCount = row.DefaultReplacementCount
		impact.Path = row.Path
		if impact.Path.Valid && row.CanonicalRootPath.Valid {
			impact.Path.String = filepath.Join(row.CanonicalRootPath.String, impact.Path.String)
		}
	}
	return impact, nil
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
	impact, err := linkedWorkflowDeleteImpact(ctx, q, current.LinkID, current.DeleteFile)
	if err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	taskIDs, err := q.ListLinkedWorkflowTaskIDs(ctx, current.LinkID)
	if err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	result := LinkedWorkflowDeleteResult{Impact: impact, Blockers: impact.Blockers(replacementDefault)}
	result.Blockers.ImpactChanged = current != impact || !slices.Equal(taskIDs, admittedTaskIDs)
	if result.Blockers.Blocked() {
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
	if impact.DeleteFile {
		blocker, err := unlinkUnreferencedWorkflow(ctx, q, now, impact.ProjectID, impact.LinkID, replacementDefault)
		if err != nil {
			return LinkedWorkflowDeleteResult{}, err
		}
		if blocker != nil {
			result.Blockers.DefaultRequired = int64(blocker.Count)
			return result, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return LinkedWorkflowDeleteResult{}, err
	}
	return result, nil
}
