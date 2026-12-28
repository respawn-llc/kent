package workflowsvc

import (
	"context"
	"errors"
	"testing"

	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/workflowcontract"
)

func workflowEventID() *runtimeids.WorkflowID {
	value := runtimeids.NewWorkflowID()
	return &value
}

func TestWorkflowProjectEventBrokerRetainsBoundAndClosesOnGap(t *testing.T) {
	broker := newWorkflowProjectEventBroker()
	sub := broker.subscribe(stringPtr("project-1"), nil)
	defer func() { _ = sub.Close() }()

	for index := 0; index <= workflowProjectEventBufferSize; index++ {
		if err := broker.PublishWorkflowEvent(context.Background(), workflowcontract.Event{
			ProjectID:        stringPtr("project-1"),
			WorkflowID:       workflowEventID(),
			Resource:         workflowcontract.EventResourceTask,
			Action:           workflowcontract.EventActionUpdated,
			PrimaryEntityID:  "task-1",
			OccurredAtUnixMs: int64(index + 1),
		}); err != nil {
			t.Fatalf("publish %d: %v", index, err)
		}
	}

	for index := 0; index < workflowProjectEventBufferSize; index++ {
		if _, err := sub.Next(context.Background()); err != nil {
			t.Fatalf("Next buffered event %d: %v", index, err)
		}
	}
	if _, err := sub.Next(context.Background()); !errors.Is(err, serverapi.ErrStreamGap) {
		t.Fatalf("Next overflow error = %v, want stream gap", err)
	}
}
