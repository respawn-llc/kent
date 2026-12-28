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
	ch         chan *pb.ProjectEvent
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
		ch:         make(chan *pb.ProjectEvent, workflowProjectEventBufferSize),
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
	occurredAt := event.OccurredAtUnixMs
	if occurredAt == 0 {
		occurredAt = time.Now().UTC().UnixMilli()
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
		RelatedIds: append([]string(nil), event.RelatedIDs...),
		OccurredAt: timestamppb.New(time.UnixMilli(occurredAt)),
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
		select {
		case sub.ch <- event:
		default:
			b.closeLocked(sub, serverapi.ErrStreamGap)
		}
	}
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
		close(sub.ch)
	}
}

func (s *workflowProjectSubscription) Next(ctx context.Context) (*pb.ProjectEvent, error) {
	if s == nil {
		return nil, io.EOF
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case event, ok := <-s.ch:
		if ok {
			return event, nil
		}
		// Receiving the closed channel observes the terminal error.
		return nil, s.err
	}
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
