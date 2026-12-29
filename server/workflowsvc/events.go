package workflowsvc

import (
	"context"
	"io"
	"sync"
	"time"

	"core/shared/apicontract"
	"core/shared/protoapi"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/workflowcontract"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const workflowProjectEventBufferSize = 64

type workflowProjectEventBroker struct {
	mu          sync.Mutex
	subscribers map[*workflowProjectSubscription]struct{}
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
	return &workflowProjectEventBroker{subscribers: make(map[*workflowProjectSubscription]struct{})}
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
		ProjectId: event.ProjectID, WorkflowId: workflowID,
		Resource: resource, Action: action, PrimaryEntityId: event.PrimaryEntityID,
		RelatedIds: event.RelatedIDs,
		OccurredAt: timestamppb.New(time.UnixMilli(event.OccurredAtUnixMs)),
	}
	b.publish(projected)
	return nil
}

func (b *workflowProjectEventBroker) publish(event *pb.ProjectEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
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
	return event.ProjectId != nil &&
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
