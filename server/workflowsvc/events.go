package workflowsvc

import (
	"context"
	"time"

	"core/server/internal/broadcast"
	"core/shared/protoapi"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/workflowcontract"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const workflowProjectEventBufferSize = 8192

type workflowProjectEventPublisher struct {
	events *broadcast.Broker[*pb.ProjectEvent]
}

func (p workflowProjectEventPublisher) PublishWorkflowEvent(_ context.Context, event workflowcontract.Event) error {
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
	return p.events.Publish(&pb.ProjectEvent{
		ProjectId: event.ProjectID, WorkflowId: workflowID,
		Resource: resource, Action: action, PrimaryEntityId: event.PrimaryEntityID,
		RelatedIds: event.RelatedIDs,
		OccurredAt: timestamppb.New(time.UnixMilli(event.OccurredAtUnixMs)),
	})
}
