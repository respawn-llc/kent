package registry

import (
	"context"
	"errors"
	"log"

	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

// RunSessionCatalogUpdates delivers best-effort invalidations in the server
// lifecycle, independently of the execution that changed the read model.
func (r *RuntimeRegistry) RunSessionCatalogUpdates(ctx context.Context) error {
	defer r.catalogUpdatesClosed.Store(true)
	for {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case id := <-r.catalogChanges:
			if err := r.PublishSessionCatalogUpdated(ctx, id); err != nil && ctx.Err() == nil {
				log.Printf("publish session catalog status for session %s: %v", id, err)
			}
		}
	}
}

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
