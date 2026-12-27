package workflowstore

import (
	"context"

	"core/server/metadata"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"
)

func (s *Store) LocateWorkflowFile(ctx context.Context, file FileApplyRequest) (*pb.FileSourceStatus, error) {
	status := file.readStatus()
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
	source, err := metadata.ResolveWorkflowSource(ctx, q, id, file.Path, file.WorkspaceID, nil, metadata.LocateWorkflowSource)
	if err != nil {
		return status, SetSourceConflict(status, err)
	}
	if source.Applied == nil || len(source.AppliedHash) == 0 {
		return status, serverapi.ErrWorkflowNotFound
	}
	status = file.sourceStatus(source)
	if !source.Relocated {
		return status, nil
	}
	if err := source.Location.Save(ctx, q, id, source.AppliedHash); err != nil {
		return status, err
	}
	return status, tx.Commit()
}
