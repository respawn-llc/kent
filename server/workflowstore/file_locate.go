package workflowstore

import (
	"context"

	"core/server/metadata"
	"core/shared/serverapi"
)

func (s *Store) LocateWorkflowFile(ctx context.Context, file FileApplyRequest) (*FileRevision, error) {
	id := file.Definition.ID
	lease, err := s.graphSaves.Acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	source, err := metadata.ResolveWorkflowSource(ctx, q, id, file.Path, file.WorkspaceID, nil, metadata.LocateWorkflowSource)
	if err != nil {
		return nil, err
	}
	if source.Applied == nil || len(source.AppliedHash) == 0 {
		return nil, serverapi.ErrWorkflowNotFound
	}
	status := file.CompareRevision(source)
	if !source.Relocated {
		return status, nil
	}
	if err := source.Location.Save(ctx, q, id, source.AppliedHash); err != nil {
		return status, err
	}
	return status, tx.Commit()
}
