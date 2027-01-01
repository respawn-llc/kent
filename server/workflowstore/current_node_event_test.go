package workflowstore

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"testing"
	"time"

	"core/shared/workflowcontract"
)

type recordingCurrentNodeEventPublisher struct {
	events []workflowcontract.Event
	err    error
}

func (p *recordingCurrentNodeEventPublisher) PublishWorkflowEvent(_ context.Context, event workflowcontract.Event) error {
	p.events = append(p.events, event)
	return p.err
}

func TestWorkflowEventPublicationSnapshotsRelatedIDs(t *testing.T) {
	ctx, store, _ := newTestStoreContext(t)
	WithNow(func() time.Time { return time.UnixMilli(42) })(store)
	publisher := &recordingCurrentNodeEventPublisher{}
	store.SetWorkflowEventPublisher(publisher)
	ids := []string{"session-1"}
	if err := store.PublishWorkflowEvent(ctx, workflowcontract.Event{
		Resource: workflowcontract.EventResourceTask, Action: workflowcontract.EventActionStarted,
		PrimaryEntityID: "task-1", RelatedIDs: ids,
	}); err != nil {
		t.Fatal(err)
	}
	ids[0] = "mutated"
	event := publisher.events[0]
	if event.OccurredAtUnixMs != 42 || len(event.RelatedIDs) != 1 || event.RelatedIDs[0] != "session-1" {
		t.Fatalf("published event = %+v", event)
	}
}

func TestCurrentNodeTaskEventPublicationUsesCommittedTaskIdentity(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createMaterializedCurrentNodeWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	publisher := &recordingCurrentNodeEventPublisher{}
	store.SetWorkflowEventPublisher(publisher)

	if err := store.publishCurrentNodeTaskEvent(ctx, runtimeids.TaskID(task.ID), workflowcontract.EventActionCompleted); err != nil {
		t.Fatalf("publishCurrentNodeTaskEvent: %v", err)
	}
	if len(publisher.events) != 1 || publisher.events[0].PrimaryEntityID != task.ID.String() ||
		publisher.events[0].Resource != workflowcontract.EventResourceTask ||
		publisher.events[0].Action != workflowcontract.EventActionCompleted {
		t.Fatalf("published events = %+v", publisher.events)
	}
}

func TestCurrentNodeTaskEventPublicationErrorIsReturnedAfterCommit(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createMaterializedCurrentNodeWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	publisher := &recordingCurrentNodeEventPublisher{err: errors.New("wake unavailable")}
	store.SetWorkflowEventPublisher(publisher)

	err := store.publishCurrentNodeTaskEvent(ctx, runtimeids.TaskID(task.ID), workflowcontract.EventActionCompleted)
	if err == nil {
		t.Fatal("publication error was swallowed")
	}
}

func TestCompleteCurrentNodePublishesCompletionEventAfterCommittedMutation(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createMaterializedCurrentNodeWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	publisher := &recordingCurrentNodeEventPublisher{}
	store.SetWorkflowEventPublisher(publisher)

	if _, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       source.Reference,
		TransitionID: "review",
		OutputValues: map[string]string{"summary": "completed"},
	}); err != nil {
		t.Fatalf("CompleteCurrentNode: %v", err)
	}
	if len(publisher.events) != 1 ||
		publisher.events[0].PrimaryEntityID != task.ID.String() ||
		publisher.events[0].Action != workflowcontract.EventActionCompleted {
		t.Fatalf("completion events = %+v, want one completed task event", publisher.events)
	}
}

func TestCompleteCurrentNodeReturnsCommittedResultWithPublicationDiagnostic(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createMaterializedCurrentNodeWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	publicationErr := errors.New("wake unavailable")
	store.SetWorkflowEventPublisher(&recordingCurrentNodeEventPublisher{err: publicationErr})

	outcome, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       source.Reference,
		TransitionID: "review",
		OutputValues: map[string]string{"summary": "completed"},
	})
	if err != nil {
		t.Fatalf("CompleteCurrentNode: %v", err)
	}
	if !outcome.CommitReceipt.Committed {
		t.Fatal("completion outcome did not report its committed receipt")
	}
	if !errors.Is(outcome.PostCommitDiagnostic, publicationErr) {
		t.Fatalf("post-commit diagnostic = %v, want %v", outcome.PostCommitDiagnostic, publicationErr)
	}
	if len(outcome.Mutation.Removed) != 1 || !outcome.Mutation.Removed[0].Equal(source.Reference) {
		t.Fatalf("committed completion result = %+v, want removed source", outcome.CurrentNodeCompletionResult)
	}
}
