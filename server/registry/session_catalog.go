package registry

import (
	"context"
	"fmt"
	"log"
	"sort"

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

func (r *RuntimeRegistry) WithSessionCatalogEventResolver(resolve func(context.Context, runtimeids.SessionID, sessioncontract.SessionGroup) (*workflowcontract.Event, error)) *RuntimeRegistry {
	if r == nil {
		return nil
	}
	r.sessionCatalogEvent = resolve
	return r
}

// SessionCatalogEntries reports registered Runtime generations in live groups,
// including draining generations that have released their Main View. The
// result is ordered by Session ID.
func (r *RuntimeRegistry) SessionCatalogEntries() []SessionCatalogEntrySnapshot {
	entries := make([]SessionCatalogEntrySnapshot, 0)
	r.forEachAuthorityEntry(func(entry *authorityRuntimeEntry) {
		group := sessionCatalogGroup(entry)
		if group == sessioncontract.SessionGroupInactive {
			return
		}
		entries = append(entries, SessionCatalogEntrySnapshot{
			SessionID: entry.ref.SessionID(),
			Group:     group,
		})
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
	lifecycle := entry.lifecycle.load()
	switch lifecycle {
	case authorityRuntimeEntryDraining:
		return sessioncontract.SessionGroupActive
	case authorityRuntimeEntryRetired:
		return sessioncontract.SessionGroupInactive
	case authorityRuntimeEntryReady:
	default:
		panic(fmt.Sprintf("authority runtime resource for session %q has unknown registry lifecycle %d", entry.ref.SessionID(), lifecycle))
	}
	view := entry.mainView.Load()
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

// publishSessionCatalogChange reports a group transition captured at the
// mutation owner, outside its publication locks. Routing metadata and event
// publication failures are diagnostics for the registry owner and never change
// Runtime work.
func (r *RuntimeRegistry) publishSessionCatalogChange(
	entry *authorityRuntimeEntry,
	previous sessioncontract.SessionGroup,
	current sessioncontract.SessionGroup,
) {
	if r == nil || entry == nil || previous == current {
		return
	}
	if r.sessionCatalogEvent == nil || r.workflowEventPublisher == nil {
		return
	}
	sessionID := entry.ref.SessionID()
	ctx := context.Background()
	event, err := r.sessionCatalogEvent(ctx, sessionID, current)
	if err != nil {
		log.Printf("resolve Session catalog event for Session %q: %v", sessionID, err)
		return
	}
	if event != nil {
		err = r.workflowEventPublisher(ctx, *event)
	}
	if err != nil {
		log.Printf("publish Home catalog group %s for Session %q: %v", current, sessionID, err)
	}
}
