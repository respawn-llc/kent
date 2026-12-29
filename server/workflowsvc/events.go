package workflowsvc

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"core/shared/apicontract"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/workflowcontract"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const workflowProjectEventBufferSize = 64

type sessionGroupEntryKey struct {
	projectID string
	category  sessioncontract.SessionCategory
}

type workflowProjectEventBroker struct {
	publisherID         string
	sessionGroupEntries map[sessionGroupEntryKey]uint64
	mu                  sync.Mutex
	subscribers         map[*workflowProjectSubscription]struct{}
}

type workflowProjectSubscription struct {
	projectID  *string
	workflowID *runtimeids.WorkflowID
	ready      chan struct{}
	pending    []*pb.ProjectEvent
	catalogs   map[string]struct{}
	broker     *workflowProjectEventBroker
	err        error
}

func newWorkflowProjectEventBroker() *workflowProjectEventBroker {
	return &workflowProjectEventBroker{
		publisherID:         uuid.NewString(),
		sessionGroupEntries: make(map[sessionGroupEntryKey]uint64),
		subscribers:         make(map[*workflowProjectSubscription]struct{}),
	}
}

func (b *workflowProjectEventBroker) subscribe(projectID *string, workflowID *runtimeids.WorkflowID) *workflowProjectSubscription {
	sub := &workflowProjectSubscription{
		broker:     b,
		projectID:  projectID,
		workflowID: workflowID,
		ready:      make(chan struct{}, 1),
		catalogs:   make(map[string]struct{}),
	}
	b.mu.Lock()
	b.subscribers[sub] = struct{}{}
	b.mu.Unlock()
	return sub
}

func (b *workflowProjectEventBroker) PublishWorkflowEvent(_ context.Context, event workflowcontract.Event) error {
	return b.publishProjectEvent(event, nil)
}

// PublishSessionGroupEntry updates the same in-memory Project projection that
// supplies Page versions, without a store call or a wait for client delivery.
func (s *Service) PublishSessionGroupEntry(_ context.Context, projectID string, entry workflowcontract.SessionGroupEntry) error {
	category, err := protoapi.SessionCategoryToProto(entry.Category)
	if err != nil {
		return err
	}
	group, err := sessionGroupToProto(entry.Group)
	if err != nil {
		return err
	}
	event := workflowcontract.SessionCatalogUpdate(projectID)
	event.OccurredAtUnixMs = time.Now().UnixMilli()
	return s.events.publishProjectEvent(event, &projectpb.SessionGroupEntry{Category: category, Group: group})
}

func (b *workflowProjectEventBroker) publishProjectEvent(event workflowcontract.Event, groupEntry *projectpb.SessionGroupEntry) error {
	if b == nil {
		return nil
	}
	resource, err := protoapi.WorkflowEventResource.Encode(string(event.Resource))
	if err != nil {
		return err
	}
	action, err := protoapi.WorkflowEventAction.Encode(string(event.Action))
	if err != nil {
		return err
	}
	var workflowID *string
	if event.WorkflowID != nil {
		value := event.WorkflowID.String()
		workflowID = &value
	}
	projected := &pb.ProjectEvent{
		SessionGroupEntry: groupEntry,
		ProjectId:         event.ProjectID, WorkflowId: workflowID,
		Resource: resource, Action: action, PrimaryEntityId: event.PrimaryEntityID,
		RelatedIds: event.RelatedIDs,
		OccurredAt: timestamppb.New(time.UnixMilli(event.OccurredAtUnixMs)),
	}
	b.publish(projected)
	return nil
}

func sessionGroupToProto(group sessioncontract.SessionGroup) (projectpb.SessionGroup, error) {
	switch group {
	case sessioncontract.SessionGroupNeedsAttention:
		return projectpb.SessionGroup_SESSION_GROUP_NEEDS_ATTENTION, nil
	case sessioncontract.SessionGroupActive:
		return projectpb.SessionGroup_SESSION_GROUP_ACTIVE, nil
	case sessioncontract.SessionGroupInactive:
		return projectpb.SessionGroup_SESSION_GROUP_INACTIVE, nil
	default:
		return projectpb.SessionGroup_SESSION_GROUP_UNSPECIFIED, errors.New("unknown session group")
	}
}

func (b *workflowProjectEventBroker) sessionGroupEntryVersion(projectID string, category sessioncontract.SessionCategory) *projectpb.SessionGroupEntryVersion {
	b.mu.Lock()
	defer b.mu.Unlock()
	return &projectpb.SessionGroupEntryVersion{
		PublisherId: b.publisherID,
		Entries:     b.sessionGroupEntries[sessionGroupEntryKey{projectID: projectID, category: category}],
	}
}

func (b *workflowProjectEventBroker) releaseSessionGroupEntries(projectID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range b.sessionGroupEntries {
		if key.projectID == projectID {
			delete(b.sessionGroupEntries, key)
		}
	}
}

func (b *workflowProjectEventBroker) publish(event *pb.ProjectEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Assign versions under the publication lock so concurrent entries reach
	// subscribers in version order, even after a period with no observers.
	if entry := event.SessionGroupEntry; entry != nil && entry.Group == projectpb.SessionGroup_SESSION_GROUP_NEEDS_ATTENTION {
		key := sessionGroupEntryKey{projectID: event.GetProjectId(), category: protoapi.SessionCategoryFromProto(entry.Category)}
		b.sessionGroupEntries[key]++
		entry.EntryVersion = &projectpb.SessionGroupEntryVersion{PublisherId: b.publisherID, Entries: b.sessionGroupEntries[key]}
	}
	for sub := range b.subscribers {
		if !workflowSubscriptionMatches(sub, event) {
			continue
		}
		// A catalog invalidation asks subscribers to read the latest page.
		// One pending read per Project suffices and must not consume any of
		// the bounded slots reserved for ordered Workflow events.
		if isCatalogInvalidation(event) {
			id := event.GetProjectId()
			if _, pending := sub.catalogs[id]; pending {
				continue
			}
			sub.catalogs[id] = struct{}{}
		} else if len(sub.pending)-len(sub.catalogs) >= workflowProjectEventBufferSize {
			b.closeLocked(sub, serverapi.ErrStreamGap)
			continue
		}
		sub.pending = append(sub.pending, event)
		if len(sub.pending) == 1 {
			sub.ready <- struct{}{}
		}
	}
}

func isCatalogInvalidation(event *pb.ProjectEvent) bool {
	// Only plain invalidations are interchangeable. A group entry carries
	// an ordered transition and may advance the Needs Attention version.
	return event.ProjectId != nil && event.SessionGroupEntry == nil &&
		event.Resource == pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG &&
		event.Action == pb.ProjectEventAction_WORKFLOW_PROJECT_EVENT_ACTION_UPDATED
}

func workflowProjectEventMatches(subscribedProjectID *string, eventProjectID *string) bool {
	return subscribedProjectID == nil || (eventProjectID != nil && *subscribedProjectID == *eventProjectID)
}

func workflowSubscriptionMatches(sub *workflowProjectSubscription, event *pb.ProjectEvent) bool {
	if sub.workflowID != nil {
		return event.ProjectId == nil && event.WorkflowId != nil && sub.workflowID.String() == *event.WorkflowId
	}
	return workflowProjectEventMatches(sub.projectID, event.ProjectId)
}

func (b *workflowProjectEventBroker) closeLocked(sub *workflowProjectSubscription, err error) {
	if _, active := b.subscribers[sub]; active {
		delete(b.subscribers, sub)
		sub.err = err
		close(sub.ready)
	}
}

func (s *workflowProjectSubscription) Next(ctx context.Context) (*pb.ProjectEvent, error) {
	if s == nil {
		return nil, io.EOF
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ready:
	}
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if len(s.pending) == 0 {
		return nil, s.err
	}
	event := s.pending[0]
	s.pending[0] = nil
	s.pending = s.pending[1:]
	if isCatalogInvalidation(event) {
		delete(s.catalogs, event.GetProjectId())
	}
	if len(s.pending) > 0 && s.err == nil {
		s.ready <- struct{}{}
	}
	return event, nil
}

func (s *workflowProjectSubscription) Close() error {
	if s == nil {
		return nil
	}
	s.broker.mu.Lock()
	s.broker.closeLocked(s, io.EOF)
	s.broker.mu.Unlock()
	return nil
}

var _ apicontract.WorkflowEventSubscription = (*workflowProjectSubscription)(nil)
