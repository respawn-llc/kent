package workflowstore

import (
	"context"
	"database/sql"

	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/shared/serverapi"
)

func (s *Store) LocateWorkflowFile(ctx context.Context, file FileApplyRequest) (FileSourceStatus, error) {
	status := FileSourceStatus{Path: file.Path, Revision: &file.Definition.Revision, Outcome: FileSourceRead}
	id := file.Definition.ID
	lease, err := s.graphSaves.Acquire(ctx, id)
	if err != nil {
		return status, err
	}
	defer lease.Release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return status, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	source, err := metadata.ResolveWorkflowSource(ctx, q, id, file.Path, file.WorkspaceID, metadata.LocateWorkflowSource)
	if err != nil {
		return status.withSourceConflict(err)
	}
	if source.Applied == nil || len(source.AppliedHash) == 0 {
		return status, serverapi.ErrWorkflowNotFound
	}
	status = file.sourceStatus(source)
	if !source.Relocated {
		return status, nil
	}
	var workspaceID sql.NullString
	if source.Location.WorkspaceID != nil {
		workspaceID = sql.NullString{String: *source.Location.WorkspaceID, Valid: true}
	}
	if err := q.PutWorkflowSource(ctx, sqlitegen.PutWorkflowSourceParams{WorkflowID: id, Path: source.Location.Path,
		WorkspaceID: workspaceID, AppliedHash: source.AppliedHash}); err != nil {
		return status, err
	}
	return status, tx.Commit()
}
