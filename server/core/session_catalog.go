package core

import (
	"context"
	"errors"

	"core/server/projectview"
	"core/server/registry"
	"core/server/sessionlaunch"
	"core/server/sessionruntime"
	"core/server/workflowstore"
	"core/shared/runtimeids"
)

func bindSessionCatalog(projects *projectview.Service, r *registry.RuntimeRegistry, store *workflowstore.Store, a *sessionruntime.Authority) (*sessionlaunch.SettingsBroadcaster, error) {
	if projects == nil || r == nil || store == nil || a == nil {
		return nil, errors.New("session catalog requires project service, runtime registry, workflow store and runtime authority")
	}
	r.WithWorkflowEventPublisher(store.PublishWorkflowEvent)
	projects.WithSessionCatalogRuntime(r)
	if _, err := a.AcceptLifecycleTask(r.RunSessionCatalogUpdates); err != nil {
		return nil, err
	}
	return sessionlaunch.NewSettingsBroadcaster(func(id runtimeids.SessionID) error {
		return r.PublishSessionCatalogUpdated(context.Background(), id)
	}), nil
}
