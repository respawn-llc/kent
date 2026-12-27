package workflowstore

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"

	"core/server/metadata/sqlitegen"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"google.golang.org/protobuf/proto"
)

type LinkedWorkflowDeleteImpact struct {
	sqlitegen.GetLinkedWorkflowDeleteImpactRow
	Mode pb.FileDeleteMode
}

type LinkedWorkflowDeleteResult struct {
	Deleted  bool
	Impact   LinkedWorkflowDeleteImpact
	Blockers *pb.FileDeletePreviewResponse_Blockers
	TaskAttentionResolution
}

func (i LinkedWorkflowDeleteImpact) Blockers(replacementDefault *string) *pb.FileDeletePreviewResponse_Blockers {
	b := &pb.FileDeletePreviewResponse_Blockers{CurrentNodes: i.CurrentNodeCount, PendingApprovals: i.PendingApprovalCount}
	if replacementDefault == nil {
		b.DefaultRequired = i.DefaultReplacementCount
	}
	return b
}

func (s *Store) PreviewLinkedWorkflowDelete(ctx context.Context, linkID string, mode pb.FileDeleteMode) (LinkedWorkflowDeleteImpact, error) {
	return linkedWorkflowDeleteImpact(ctx, s.queries, linkID, mode)
}

func linkedWorkflowDeleteImpact(ctx context.Context, q *sqlitegen.Queries, linkID string, mode pb.FileDeleteMode) (LinkedWorkflowDeleteImpact, error) {
	if mode != pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY && mode != pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_AND_FILE {
		return LinkedWorkflowDeleteImpact{}, fmt.Errorf("invalid Workflow file deletion mode: %v", mode)
	}
	row, err := q.GetLinkedWorkflowDeleteImpact(ctx, linkID)
	if err != nil {
		return LinkedWorkflowDeleteImpact{}, err
	}
	if mode == pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY {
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
	result.Blockers.ImpactChanged = current != impact || !slices.Equal(taskIDs, admittedTaskIDs)
	if !proto.Equal(result.Blockers, &pb.FileDeletePreviewResponse_Blockers{}) {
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
	if impact.Mode == pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_AND_FILE {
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
	result.Deleted = true
	return result, nil
}
