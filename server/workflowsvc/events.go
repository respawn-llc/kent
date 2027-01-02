package workflowsvc

import (
	"context"
	"io"
	"sync"
	"time"

	"core/shared/apicontract"
	"core/shared/protoapi"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"
	"core/shared/workflowcontract"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const workflowProjectEventBufferSize = 8192

type workflowProjectEventBroker struct {
	mu          sync.Mutex
	subscribers map[*workflowProjectSubscription]struct{}
}

type workflowProjectSubscription struct {
	ready    chan struct{}
	pending  []*pb.ProjectEvent
	catalogs map[string]struct{}
	broker   *workflowProjectEventBroker
	err      error
}

func newWorkflowProjectEventBroker() *workflowProjectEventBroker {
	return &workflowProjectEventBroker{subscribers: make(map[*workflowProjectSubscription]struct{})}
}

func (b *workflowProjectEventBroker) Subscribe() *workflowProjectSubscription {
	sub := &workflowProjectSubscription{
		broker:   b,
		ready:    make(chan struct{}, 1),
		catalogs: make(map[string]struct{}),
	}
	b.mu.Lock()
	if b.subscribers == nil {
		sub.err = io.EOF
		close(sub.ready)
	} else {
		b.subscribers[sub] = struct{}{}
	}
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
	return b.Publish(projected)
}

func (b *workflowProjectEventBroker) Publish(event *pb.ProjectEvent) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subscribers == nil {
		return io.EOF
	}
	for sub := range b.subscribers {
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
	return nil
}

func isCatalogInvalidation(event *pb.ProjectEvent) bool {
	return event.ProjectId != nil &&
		event.Resource == pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG &&
		event.Action == pb.ProjectEventAction_WORKFLOW_PROJECT_EVENT_ACTION_UPDATED
}

func (b *workflowProjectEventBroker) Close(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		err = io.EOF
	}
	for sub := range b.subscribers {
		b.closeLocked(sub, err)
	}
	b.subscribers = nil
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
