package workflowstore

import (
	"context"

	"core/shared/workflowcontract"
)

func (s *Store) PublishSessionCatalogUpdate(ctx context.Context, projectID string) error {
	return s.PublishWorkflowEvent(ctx, workflowcontract.SessionCatalogUpdate(projectID))
}
