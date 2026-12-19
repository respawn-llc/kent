package registry

import (
	"fmt"

	"core/server/agentruntime"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type catalogExecutionFact struct {
	resource   runtimeids.SessionResourceRef
	base       projectpb.SessionStatus
	compacting bool
}

// SessionCatalogStatus reads independently published execution and pending
// prompt facts. It never acquires or retains a runtime resource.
func (r *RuntimeRegistry) SessionCatalogStatus(id runtimeids.SessionID) projectpb.SessionStatus {
	var first *PendingPromptSnapshot
	for _, prompt := range r.pendingPrompts.load(id.String()) {
		if first == nil || serverapi.PendingPromptPrecedes(prompt.CreatedAt, string(prompt.Request.ToolCallID), first.CreatedAt, string(first.Request.ToolCallID)) {
			first = &prompt
		}
	}
	if first != nil {
		if first.Request.Approval {
			return projectpb.SessionStatus_SESSION_STATUS_WAITING_FOR_APPROVAL
		}
		return projectpb.SessionStatus_SESSION_STATUS_WAITING_FOR_QUESTION
	}
	if fact, ok := r.catalogExecutionFact(id); ok {
		if fact.compacting {
			return projectpb.SessionStatus_SESSION_STATUS_COMPACTING
		}
		return fact.base
	}
	return projectpb.SessionStatus_SESSION_STATUS_IDLE
}

func (r *RuntimeRegistry) catalogExecutionFact(id runtimeids.SessionID) (catalogExecutionFact, bool) {
	value, ok := r.catalogExecution.Load(id)
	if !ok {
		return catalogExecutionFact{}, false
	}
	return value.(catalogExecutionFact), true
}

func (r *RuntimeRegistry) recordSessionCatalogExecution(ref runtimeids.SessionResourceRef, change runtime.SessionCatalogExecutionChange) {
	r.catalogMu.Lock()
	defer r.catalogMu.Unlock()
	id := ref.SessionID()
	entry := r.authorityEntryBySession(id.String())
	fact, present := r.catalogExecutionFact(id)
	if entry != nil && entry.ref != ref {
		return
	}
	// Draining closes the published Runtime feed before joining its stopped
	// work. Allow an already recorded execution of that generation to settle.
	if entry == nil && (!present || fact.resource != ref) {
		return
	}
	previous := r.SessionCatalogStatus(id)
	if !present {
		fact.base = projectpb.SessionStatus_SESSION_STATUS_IDLE
	}
	fact.resource = ref
	if change.State != nil {
		switch *change.State {
		case runtime.SessionCatalogExecutionWorking:
			fact.base = projectpb.SessionStatus_SESSION_STATUS_WORKING
		case runtime.SessionCatalogExecutionError:
			fact.base = projectpb.SessionStatus_SESSION_STATUS_ERROR
		case runtime.SessionCatalogExecutionStopped:
			fact.base = projectpb.SessionStatus_SESSION_STATUS_STOPPED
		case runtime.SessionCatalogExecutionIdle:
			fact.base = projectpb.SessionStatus_SESSION_STATUS_IDLE
		default:
			panic(fmt.Sprintf("unknown session catalog execution state %v", *change.State))
		}
	}
	if change.Compacting != nil {
		fact.compacting = *change.Compacting
	}
	if fact.base == projectpb.SessionStatus_SESSION_STATUS_IDLE && !fact.compacting {
		r.catalogExecution.Delete(id)
	} else {
		r.catalogExecution.Store(id, fact)
	}
	if entry != nil {
		r.signalSessionCatalogStatusLocked(entry)
	} else if r.SessionCatalogStatus(id) != previous {
		r.enqueueSessionCatalogChange(id)
	}
}

func (r *RuntimeRegistry) sessionCatalogStatusChanged(ref runtimeids.SessionResourceRef) {
	r.catalogMu.Lock()
	defer r.catalogMu.Unlock()
	if entry := r.authorityEntryByRef(ref); entry != nil {
		r.signalSessionCatalogStatusLocked(entry)
	}
}

func (r *RuntimeRegistry) signalSessionCatalogStatusLocked(entry *authorityRuntimeEntry) {
	id := entry.ref.SessionID()
	status := r.SessionCatalogStatus(id)
	if status == entry.catalogStatus {
		return
	}
	entry.catalogStatus = status
	r.enqueueSessionCatalogChange(id)
}

func (r *RuntimeRegistry) enqueueSessionCatalogChange(id runtimeids.SessionID) {
	if r.catalogUpdatesClosed.Load() {
		return
	}
	// Saturation may drop notification, never the already published fact.
	select {
	case r.catalogChanges <- id:
	default:
	}
}
