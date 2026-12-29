package workflowsvc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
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

func TestSessionCatalogBurstPreservesWorkflowEventCapacity(t *testing.T) {
	broker := newWorkflowProjectEventBroker()
	sub := broker.subscribe(nil, nil)
	defer func() { _ = sub.Close() }()
	publish := func(project string, resource workflowcontract.EventResource, entity string) {
		t.Helper()
		if err := broker.PublishWorkflowEvent(t.Context(), workflowcontract.Event{
			ProjectID: &project, Resource: resource, Action: workflowcontract.EventActionUpdated, PrimaryEntityID: entity,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 * workflowProjectEventBufferSize {
		publish("first", workflowcontract.EventResourceSessionCatalog, "first")
		publish("second", workflowcontract.EventResourceSessionCatalog, "second")
	}
	for range workflowProjectEventBufferSize {
		publish("first", workflowcontract.EventResourceTask, "task")
	}
	counts := make(map[string]int)
	for range workflowProjectEventBufferSize + 2 {
		event, err := sub.Next(t.Context())
		if err != nil {
			t.Fatalf("catalog invalidations closed the Project stream: %v", err)
		}
		counts[event.PrimaryEntityId]++
	}
	if counts["first"] != 1 || counts["second"] != 1 || counts["task"] != workflowProjectEventBufferSize {
		t.Fatalf("unexpected event counts after burst: %v", counts)
	}
	publish("first", workflowcontract.EventResourceSessionCatalog, "first")
	event, err := sub.Next(t.Context())
	if err != nil || event.Resource != pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG {
		t.Fatalf("missing subsequent catalog invalidation: %v, %v", event, err)
	}
}

func TestSessionCatalogGroupVersionsFollowConcurrentDeliveryOrder(t *testing.T) {
	broker := newWorkflowProjectEventBroker()
	service := &Service{events: broker}
	sub := broker.subscribe(nil, nil)
	defer func() { _ = sub.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entry := workflowcontract.SessionGroupEntry{Category: sessioncontract.SessionCategoryMain, Group: sessioncontract.SessionGroupNeedsAttention}
	start := make(chan struct{})
	var writers sync.WaitGroup
	for range workflowProjectEventBufferSize {
		writers.Go(func() {
			<-start
			if err := service.PublishSessionGroupEntry(ctx, "project", entry); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	writers.Wait()
	for i := range workflowProjectEventBufferSize {
		got, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		version := got.GetSessionGroupEntry().GetEntryVersion()
		if version.GetEntries() != uint64(i+1) || version.GetPublisherId() != broker.publisherID {
			t.Fatalf("entry %d delivered with version %v", i+1, version)
		}
	}
}

func TestSessionCatalogInvalidationsPreserveGroupTransitions(t *testing.T) {
	broker := newWorkflowProjectEventBroker()
	service := &Service{events: broker}
	sub := broker.subscribe(nil, nil)
	defer func() { _ = sub.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, group := range []sessioncontract.SessionGroup{
		sessioncontract.SessionGroupNeedsAttention,
		sessioncontract.SessionGroupActive,
		sessioncontract.SessionGroupNeedsAttention,
	} {
		event := workflowcontract.SessionCatalogUpdate("project")
		if err := broker.PublishWorkflowEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
		entry := workflowcontract.SessionGroupEntry{Category: sessioncontract.SessionCategoryMain, Group: group}
		if err := service.PublishSessionGroupEntry(ctx, "project", entry); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []uint64{0, 1, 0, 2} {
		got, err := sub.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		entry := got.GetSessionGroupEntry()
		if (entry == nil) != (i == 0) || entry.GetEntryVersion().GetEntries() != want {
			t.Fatalf("event %d = %v, want entry version %d", i, got, want)
		}
	}
}
