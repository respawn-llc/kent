package registry

import (
	"context"
	"errors"

	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

func (r *RuntimeRegistry) PublishSessionCatalogUpdated(ctx context.Context, id runtimeids.SessionID) error {
	if r == nil || r.metadata == nil || r.workflowEventPublisher == nil {
		return errors.New("session catalog publisher requires metadata and workflow event publisher")
	}
	projectID, err := r.metadata.ResolveSessionProjectID(ctx, id.String())
	if err != nil {
		return err
	}
	return r.workflowEventPublisher(ctx, workflowcontract.Event{
		ProjectID: &projectID, Resource: workflowcontract.EventResourceSessionCatalog,
		Action: workflowcontract.EventActionUpdated, PrimaryEntityID: projectID,
	})
}
