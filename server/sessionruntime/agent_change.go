package sessionruntime

import (
	"context"

	"core/server/agentruntime"
	"core/server/sessionstore"
	"core/shared/runtimeids"
)

// Preflight validates before Stop; commit revalidates afterward. Admission stays
// closed until the old runtime has retired.
func (a *Authority) WithSessionAgentChange(ctx context.Context, sessionID runtimeids.SessionID, preflight func(context.Context, *session.Store, *runtime.Engine) (bool, error), commit func(context.Context, *session.Store, *runtime.Engine) (bool, error)) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	result, err := a.AcceptLifecycleTask(func(runCtx context.Context) error {
		block, err := a.TryBlockSessionStarts(runCtx, []runtimeids.SessionID{sessionID})
		if err != nil {
			return err
		}
		defer block.Release()
		runCtx = block.AuthorizeMaintenance(runCtx)
		var change bool
		err = a.withMaintenanceResource(runCtx, sessionID, func(ctx context.Context, store *session.Store, _ *agentResource, engine *runtime.Engine) (bool, error) {
			var err error
			change, err = preflight(ctx, store, engine)
			return false, err
		})
		if err != nil || !change {
			return err
		}
		// Do not retain an engine callback while waiting: abort finalization
		// may need to close that engine before execution completion.
		a.mu.Lock()
		resource := a.resources[sessionID]
		var current *execution
		if resource != nil {
			resource.mu.Lock()
			current = resource.current
			resource.mu.Unlock()
		}
		a.mu.Unlock()
		if _, err := a.InterruptSession(runCtx, sessionID); err != nil {
			return err
		}
		if current != nil {
			if err := current.awaitDone(runCtx); err != nil {
				return err
			}
			if err := current.stopErr; err != nil {
				return err
			}
		}
		return a.withMaintenanceResource(runCtx, sessionID, func(ctx context.Context, store *session.Store, _ *agentResource, engine *runtime.Engine) (bool, error) {
			if engine == nil {
				return commit(ctx, store, nil)
			}
			var retire bool
			err := engine.RunWhenIdleBeforeQueuedUserWork(ctx, runtime.ActiveKindRuntimeMaintenance, func() error {
				var err error
				retire, err = commit(ctx, store, engine)
				return err
			})
			return retire, err
		})
	})
	if err != nil {
		return err
	}
	return <-result
}
