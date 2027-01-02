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

// Group transitions are published by the in-memory owner of the entry
// versions returned by Page. They never go through the workflow store sink.
func (r *RuntimeRegistry) WithSessionGroupPublisher(publish func(context.Context, string, workflowcontract.SessionGroupEntry) error) *RuntimeRegistry {
	if r != nil {
		r.sessionGroupPublisher = publish
	}
	return r
}

// Read the initial scope once during registration. Routing changes update
// this immutable projection on commit. Draining and retirement never need a
// database connection, including when a metadata writer is blocked.
func (r *RuntimeRegistry) loadSessionCatalogRoute(ctx context.Context, entry *authorityRuntimeEntry) error {
	if r.sessionGroupPublisher == nil {
		return nil
	}
	// The authority makes the Session durable before publishing ResourceReady.
	// Even a hidden Session must have a route at this point.
	route, err := r.metadata.SessionCatalogRouting(ctx, entry.ref.SessionID())
	if err != nil {
		return err
	}
	// A committed routing change can win the race with this read.
	entry.catalogRoute.CompareAndSwap(nil, &route)
	return nil
}

func (r *RuntimeRegistry) SessionCatalogVisibilityChanged(ctx context.Context, change metadata.SessionCatalogVisibility) error {
	entry := r.authorityEntryBySession(change.SessionID.String())
	if entry != nil {
		entry.catalogRoute.Store(&change.SessionCatalogRouting)
	}
	if !change.LaunchVisible {
		return nil
	}
	err := r.publishSessionCatalogArrival(ctx, entry, change.SessionCatalogRouting)
	if change.PreviousProjectID != nil {
		// Refresh the source Project after removing a row without advancing
		// its Needs Attention entry version.
		err = errors.Join(err, r.invalidateSessionCatalog(ctx, *change.PreviousProjectID))
	}
	return err
}

func (r *RuntimeRegistry) publishSessionCatalogArrival(ctx context.Context, entry *authorityRuntimeEntry, route metadata.SessionCatalogRouting) error {
	if entry == nil {
		return r.invalidateSessionCatalog(ctx, route.ProjectID)
	}
	if r.sessionGroupPublisher == nil {
		return errors.New("Session group publisher is required for catalog visibility")
	}
	return r.sessionGroupPublisher(ctx, route.ProjectID, workflowcontract.SessionGroupEntry{
		Category: route.Category, Group: sessionCatalogGroup(entry),
	})
}

func (r *RuntimeRegistry) invalidateSessionCatalog(ctx context.Context, projectID string) error {
	if r.workflowEventPublisher == nil {
		return errors.New("workflow publisher is required for catalog visibility")
	}
	return r.workflowEventPublisher(ctx, workflowcontract.SessionCatalogUpdate(projectID))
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
	if previous == current || r.sessionGroupPublisher == nil {
		return
	}
	route := entry.catalogRoute.Load()
	if route == nil || !route.LaunchVisible {
		return
	}
	group := workflowcontract.SessionGroupEntry{Category: route.Category, Group: current}
	if err := r.sessionGroupPublisher(ctx, route.ProjectID, group); err != nil {
		log.Printf("publish Session catalog group %s for Session %q: %v", current, entry.ref.SessionID(), err)
	}
}
