package registry

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"

	"core/server/metadata"
	"core/shared/protoapi"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/workflowcontract"
)

// SessionCatalogEntrySnapshot is the live catalog status group of one
// registered Runtime generation.
type SessionCatalogEntrySnapshot struct {
	SessionID runtimeids.SessionID
	Group     sessioncontract.SessionGroup
}

// Read the initial scope once during registration. Visibility changes update
// this immutable projection on commit. Draining and retirement never need a
// database connection, including when a metadata writer is blocked.
func (r *RuntimeRegistry) loadSessionCatalogRoute(ctx context.Context, entry *authorityRuntimeEntry) {
	if r.metadata == nil || r.workflowEventPublisher == nil {
		return
	}
	id := entry.ref.SessionID()
	route, err := r.metadata.SessionCatalogRouting(ctx, id)
	if errors.Is(err, sessioncontract.ErrSessionNotFound) {
		return
	}
	if err != nil {
		log.Printf("read catalog routing for Session %q: %v", id, err)
		return
	}
	// A visibility commit can win the race with this read.
	entry.catalogRoute.CompareAndSwap(nil, &route)
}

func (r *RuntimeRegistry) SessionCatalogVisibilityChanged(ctx context.Context, change metadata.SessionCatalogVisibility) error {
	event := workflowcontract.SessionCatalogUpdate(change.ProjectID)
	if entry := r.authorityEntryBySession(change.SessionID.String()); entry != nil {
		entry.catalogRoute.Store(&change.SessionCatalogRouting)
		if change.LaunchVisible {
			event.SessionGroupEntry = &workflowcontract.SessionGroupEntry{
				Category: change.Category, Group: sessionCatalogGroup(entry),
			}
		}
	}
	return r.workflowEventPublisher(ctx, event)
}

// SessionCatalogEntries reports registered Runtime generations in live groups,
// including draining generations that have released their Main View. The
// result is ordered by Session ID.
func (r *RuntimeRegistry) SessionCatalogEntries() []SessionCatalogEntrySnapshot {
	entries := make([]SessionCatalogEntrySnapshot, 0)
	r.authorityBySession.Range(func(_, value any) bool {
		entry := value.(*authorityRuntimeEntry)
		group := sessionCatalogGroup(entry)
		if group == sessioncontract.SessionGroupInactive {
			return true
		}
		entries = append(entries, SessionCatalogEntrySnapshot{
			SessionID: entry.ref.SessionID(),
			Group:     group,
		})
		return true
	})
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].SessionID.String() < entries[j].SessionID.String()
	})
	return entries
}

// sessionCatalogGroup is the single translation from registered Runtime facts
// to a catalog status group. Draining is Active until retirement, and a Ready
// generation without a published Main View is Inactive.
func sessionCatalogGroup(entry *authorityRuntimeEntry) sessioncontract.SessionGroup {
	// Read phase last. Draining is published before clearing mainView,
	// so observing that clear cannot look like an idle Ready Session.
	view := entry.mainView.Load()
	lifecycle := entry.phase.Load()
	switch lifecycle {
	case authorityRuntimeEntryDraining:
		return sessioncontract.SessionGroupActive
	case authorityRuntimeEntryRetired:
		return sessioncontract.SessionGroupInactive
	case authorityRuntimeEntryInitializing, authorityRuntimeEntryReady:
	default:
		panic(fmt.Sprintf("authority runtime resource for session %q has unknown registry lifecycle %d", entry.ref.SessionID(), lifecycle))
	}
	if view == nil {
		return sessioncontract.SessionGroupInactive
	}
	if view.GetActivity().GetState() == runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT {
		return sessioncontract.SessionGroupNeedsAttention
	}
	if protoapi.RuntimeActivityActiveForControl(view.GetActivity()) {
		return sessioncontract.SessionGroupActive
	}
	return sessioncontract.SessionGroupInactive
}

// Publish the transition captured at the mutation owner after releasing
// publication locks. The Project broker only updates in-memory subscribers.
func (r *RuntimeRegistry) publishSessionCatalogChange(
	ctx context.Context,
	entry *authorityRuntimeEntry,
	previous, current sessioncontract.SessionGroup,
) {
	if previous == current || r.workflowEventPublisher == nil {
		return
	}
	route := entry.catalogRoute.Load()
	if route == nil || !route.LaunchVisible {
		return
	}
	event := workflowcontract.SessionCatalogUpdate(route.ProjectID)
	event.SessionGroupEntry = &workflowcontract.SessionGroupEntry{Category: route.Category, Group: current}
	if err := r.workflowEventPublisher(ctx, event); err != nil {
		log.Printf("publish Session catalog group %s for Session %q: %v", current, entry.ref.SessionID(), err)
	}
}
