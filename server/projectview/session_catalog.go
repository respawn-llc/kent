package projectview

import (
	"context"
	"errors"
	"fmt"

	"core/server/metadata"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
)

// SessionGroupMembership is the live status group of every registered Runtime
// generation. Cold Sessions are absent; the catalog query scopes membership to
// the requested Project and category.
type SessionGroupMembership struct {
	NeedsAttention []runtimeids.SessionID
	Active         []runtimeids.SessionID
}

// SessionGroupCatalogSource supplies the live facts grouped catalog reads
// observe and owns their release when a Project is deleted.
type SessionGroupCatalogSource interface {
	SessionGroupMembership() SessionGroupMembership
	SessionGroupEntryVersion(projectID string, category sessioncontract.SessionCategory) *projectpb.SessionGroupEntryVersion
	ReleaseSessionGroupEntries(projectID string)
}

func (s *Service) listSessionGroupPage(
	ctx context.Context,
	req *projectpb.SessionPageRequest,
	category sessioncontract.SessionCategory,
	offset int,
	limit int,
) (*projectpb.SessionPageSuccess, error) {
	group, err := sessionGroupFromProto(req.Group)
	if err != nil {
		return nil, err
	}
	source := s.sessionGroupCatalog
	if source == nil {
		return nil, errors.New("Session group catalog source is required for a grouped page")
	}
	// Read the published version and membership on entry, before the row
	// query, so the page reports the facts that routed it.
	var entryVersion *projectpb.SessionGroupEntryVersion
	if group == sessioncontract.SessionGroupNeedsAttention {
		entryVersion = source.SessionGroupEntryVersion(req.ProjectId, category)
		if entryVersion == nil {
			return nil, errors.New("Needs Attention page requires a published entry version")
		}
	}
	membership := source.SessionGroupMembership()
	var filter metadata.SessionGroupFilter
	switch group {
	case sessioncontract.SessionGroupNeedsAttention:
		filter = metadata.KeepSessionIDs(membership.NeedsAttention)
	case sessioncontract.SessionGroupActive:
		filter = metadata.KeepSessionIDs(membership.Active)
	case sessioncontract.SessionGroupInactive:
		filter = metadata.DropSessionIDs(liveSessionIDs(membership))
	default:
		return nil, fmt.Errorf("unsupported Session group %q", group)
	}
	page, err := s.metadata.ListSessionGroupPage(ctx, req.ProjectId, category, filter, offset, limit)
	if err != nil {
		return nil, err
	}
	success, err := sessionPageToGenerated(page.SessionPage)
	if err != nil {
		return nil, err
	}
	success.GroupInfo = &projectpb.SessionGroupInfo{
		Group:        *req.Group,
		HasSessions:  page.HasSessions,
		EntryVersion: entryVersion,
	}
	return success, nil
}

func sessionGroupFromProto(group *projectpb.SessionGroup) (sessioncontract.SessionGroup, error) {
	if group == nil {
		return "", errors.New("Session group is required")
	}
	switch *group {
	case projectpb.SessionGroup_SESSION_GROUP_NEEDS_ATTENTION:
		return sessioncontract.SessionGroupNeedsAttention, nil
	case projectpb.SessionGroup_SESSION_GROUP_ACTIVE:
		return sessioncontract.SessionGroupActive, nil
	case projectpb.SessionGroup_SESSION_GROUP_INACTIVE:
		return sessioncontract.SessionGroupInactive, nil
	default:
		return "", fmt.Errorf("unknown Session group %d", *group)
	}
}

func liveSessionIDs(membership SessionGroupMembership) []runtimeids.SessionID {
	live := make([]runtimeids.SessionID, 0, len(membership.NeedsAttention)+len(membership.Active))
	seen := make(map[runtimeids.SessionID]struct{}, cap(live))
	for _, ids := range [][]runtimeids.SessionID{membership.NeedsAttention, membership.Active} {
		for _, sessionID := range ids {
			if _, ok := seen[sessionID]; ok {
				continue
			}
			seen[sessionID] = struct{}{}
			live = append(live, sessionID)
		}
	}
	return live
}
