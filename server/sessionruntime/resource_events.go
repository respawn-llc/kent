package sessionruntime

import (
	"slices"
	"sync"

	"core/server/agentruntime"
	"core/shared/runtimeids"
)

type resourceEventObserver struct {
	mu      sync.Mutex
	deliver func(runtime.Event)
	scopeID runtimeids.ExecutionScopeID
}

func (o *resourceEventObserver) publish(event runtime.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.deliver != nil {
		o.deliver(event)
	}
}

func (resource *agentResource) observeExecutionEvents(scopeID runtimeids.ExecutionScopeID, deliver func(runtime.Event)) func() {
	observer := &resourceEventObserver{deliver: deliver, scopeID: scopeID}
	resource.eventMu.Lock()
	resource.eventObservers = append(resource.eventObservers, observer)
	resource.eventMu.Unlock()
	return sync.OnceFunc(func() {
		observer.mu.Lock()
		observer.deliver = nil
		observer.mu.Unlock()
		resource.eventMu.Lock()
		resource.eventObservers = slices.DeleteFunc(resource.eventObservers, func(item *resourceEventObserver) bool { return item == observer })
		resource.eventMu.Unlock()
	})
}

func (r *agentResource) publishObservedEvent(event runtime.Event) {
	// Event producers may hold the resource's execution lock (notably Stop).
	// Delivery membership is independent from execution-state synchronization.
	r.eventMu.Lock()
	observers := slices.Clone(r.eventObservers)
	r.eventMu.Unlock()
	for _, observer := range observers {
		observer.publish(event)
	}
}

func (r *agentResource) removeExecutionEventObservers(scopeID runtimeids.ExecutionScopeID) {
	r.eventMu.Lock()
	defer r.eventMu.Unlock()
	r.eventObservers = slices.DeleteFunc(r.eventObservers, func(observer *resourceEventObserver) bool {
		return observer.scopeID == scopeID
	})
}
