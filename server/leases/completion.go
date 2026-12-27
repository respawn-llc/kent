package leases

import (
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func (o *Owner) CheckCompletion(id runtimeids.SessionID) *serverapi.ResourceBlockers {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var blockers serverapi.ResourceBlockers
	for _, p := range o.pools {
		if p.held(id) != nil {
			blockers.Held = append(blockers.Held, p.name)
		}
		if p.waiting(id) != nil {
			blockers.Pending = append(blockers.Pending, p.name)
		}
	}
	if len(blockers.Held)+len(blockers.Pending) > 0 {
		return &blockers
	}
	return nil
}
