package registry

import (
	"context"
	"errors"
	"log"

	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

// The caller holds catalogMu. Coalesce only the wakeup, retaining each
// changed Session until the worker takes its batch. No I/O runs under the lock.
func (r *RuntimeRegistry) enqueueSessionCatalogChange(id runtimeids.SessionID) {
	if r.catalogChanges == nil {
		return
	}
	if len(r.catalogChanges) == 0 {
		r.catalogWake <- struct{}{}
	}
	r.catalogChanges[id] = struct{}{}
}

// RunSessionCatalogUpdates isolates catalog delivery from live execution.
// Changes during a slow publication go into the next batch.
func (r *RuntimeRegistry) RunSessionCatalogUpdates(ctx context.Context) error {
	defer func() {
		r.catalogMu.Lock()
		r.catalogChanges = nil
		r.catalogMu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.catalogWake:
		}
		r.catalogMu.Lock()
		batch := r.catalogChanges
		r.catalogChanges = make(map[runtimeids.SessionID]struct{})
		r.catalogMu.Unlock()
		for id := range batch {
			if ctx.Err() != nil {
				return nil
			}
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
