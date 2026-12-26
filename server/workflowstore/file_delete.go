package workflowstore

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"core/server/metadata/sqlitegen"
	"core/shared/runtimeids"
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
	LinkedWorkflowDeleteTaskBusy
	LinkedWorkflowDeleteDefaultRequired
	LinkedWorkflowDeleteSourceChanged
)

type LinkedWorkflowDeleteBlocker struct {
	Kind  LinkedWorkflowDeleteBlockerKind
	Count int64
}

type LinkedWorkflowDeleteImpact struct {
	Mode                    LinkedWorkflowDeleteMode
	LinkID                  string
	ProjectID               string
	WorkflowID              runtimeids.WorkflowID
	Version                 int64
	TaskCount               int64
	CurrentNodeCount        int64
	PendingApprovalCount    int64
	OtherProjectCount       int64
	DefaultReplacementCount int64
	SourcePath              *string
}

type LinkedWorkflowDeleteResult struct {
	Deleted  bool
	Impact   LinkedWorkflowDeleteImpact
	Blockers []LinkedWorkflowDeleteBlocker
	TaskAttentionResolution
}

func (i LinkedWorkflowDeleteImpact) Blockers(replacementDefault *string) []LinkedWorkflowDeleteBlocker {
	var blockers []LinkedWorkflowDeleteBlocker
	if i.CurrentNodeCount > 0 {
		blockers = append(blockers, LinkedWorkflowDeleteBlocker{LinkedWorkflowDeleteCurrentNodes, i.CurrentNodeCount})
	}
	if i.PendingApprovalCount > 0 {
		blockers = append(blockers, LinkedWorkflowDeleteBlocker{LinkedWorkflowDeletePendingApprovals, i.PendingApprovalCount})
	}
	if i.DefaultReplacementCount > 0 && replacementDefault == nil {
		blockers = append(blockers, LinkedWorkflowDeleteBlocker{LinkedWorkflowDeleteDefaultRequired, i.DefaultReplacementCount})
	}
	return blockers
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
	impact := LinkedWorkflowDeleteImpact{
		Mode: mode, LinkID: row.LinkID, ProjectID: row.ProjectID, WorkflowID: row.WorkflowID, Version: row.Version,
		TaskCount: row.TaskCount, CurrentNodeCount: row.CurrentNodeCount, PendingApprovalCount: row.PendingApprovalCount,
	}
	if mode == DeleteWorkflowTasksAndFile {
		impact.OtherProjectCount, impact.DefaultReplacementCount = row.OtherProjectCount, row.DefaultReplacementCount
		if row.Path.Valid {
			path := row.Path.String
			if row.CanonicalRootPath.Valid {
				path = filepath.Join(row.CanonicalRootPath.String, path)
			}
			impact.SourcePath = &path
		}
	}
	return impact, nil
}

func (s *Store) ListLinkedWorkflowTaskIDs(ctx context.Context, linkID string) ([]string, error) {
	return s.queries.ListLinkedWorkflowTaskIDs(ctx, linkID)
}

func (i LinkedWorkflowDeleteImpact) Matches(other LinkedWorkflowDeleteImpact) bool {
	path, otherPath := i.SourcePath, other.SourcePath
	i.SourcePath, other.SourcePath = nil, nil
	return i == other && (path == nil && otherPath == nil || path != nil && otherPath != nil && *path == *otherPath)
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
	if !current.Matches(impact) || !slices.Equal(taskIDs, admittedTaskIDs) {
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
	if err := q.DeleteLinkedWorkflowTaskPendingApprovals(ctx, impact.LinkID); err != nil {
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
