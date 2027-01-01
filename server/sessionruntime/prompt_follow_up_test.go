package sessionruntime

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func TestPromptFollowUpSingleOwnerLifecycle(t *testing.T) {
	t.Run("retiring approval rejects new watches", func(t *testing.T) {
		store, _ := newPromptBatchStore(t)
		stepID := promptBatchStepID(t)
		entry := promptBatchApproval("approve", stepID, time.Unix(1, 0))
		entry.approval = newApprovalPromptLifecycle()
		installPromptBatchEntries(&store, entry)
		store.mu.Lock()
		store.closeLocked(context.Canceled)
		store.mu.Unlock()
		if _, err := store.subscribePromptFollowUp(stepID, "approve"); !errors.Is(err, serverapi.ErrPromptNotFound) {
			t.Fatalf("subscription during approval retirement: %v", err)
		}
	})
	t.Run("no successor", func(t *testing.T) {
		store, stepID, subscription := newWatchedPrompt(t, []string{"ask-1"})
		resolveWatchedPrompt(t, store, stepID)
		requirePromptFollowUpTerminal(t, subscription, promptpb.FollowUpKind_FOLLOW_UP_KIND_NO_PREPARED_SUCCESSOR)
	})
	t.Run("successor ready", func(t *testing.T) {
		store, stepID, subscription := newWatchedPrompt(t, []string{"ask-1", "ask-2"})
		resolveWatchedPrompt(t, store, stepID)
		request := questionBatchValidationRequest(t)
		request.ToolCallID = "ask-2"
		done := make(chan struct{})
		go func() { _, _ = store.Await(context.Background(), request); close(done) }()
		requirePromptPending(t, store, "ask-2")
		requirePromptFollowUpTerminal(t, subscription, promptpb.FollowUpKind_FOLLOW_UP_KIND_SUCCESSOR_READY)
		if err := store.Close(context.Canceled); err != nil {
			t.Fatalf("Close: %v", err)
		}
		<-done
	})
	t.Run("duplicate rejected", func(t *testing.T) {
		store, stepID, subscription := newWatchedPrompt(t, []string{"ask-1"})
		if _, err := store.subscribePromptFollowUp(stepID, "ask-1"); err == nil {
			t.Fatal("concurrent duplicate follow-up subscription succeeded")
		}
		if err := subscription.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := subscription.Next(context.Background()); !errors.Is(err, io.EOF) {
			t.Fatalf("closed subscription Next error = %v, want EOF", err)
		}
		_ = subscribePromptFollowUpForTest(t, store, stepID, "ask-1").Close()
	})
	t.Run("unknown and resolved keys rejected", func(t *testing.T) {
		store, _ := newPromptBatchStore(t)
		stepID := promptBatchStepID(t)
		if _, err := store.subscribePromptFollowUp(stepID, "unknown"); !errors.Is(err, serverapi.ErrPromptNotFound) {
			t.Fatalf("unknown subscription error = %v", err)
		}
		request := questionBatchValidationRequest(t)
		request.QuestionBatch = nil
		installPromptBatchEntries(&store, promptBatchEntry(request, time.Unix(1, 0)))
		resolveWatchedPrompt(t, &store, stepID)
		if _, err := store.subscribePromptFollowUp(stepID, "ask-1"); !errors.Is(err, serverapi.ErrPromptNotFound) {
			t.Fatalf("resolved subscription error = %v", err)
		}
	})
	t.Run("retirement preserves unread event", func(t *testing.T) {
		store, stepID, subscription := newWatchedPrompt(t, []string{"ask-1", "ask-2"})
		other := questionBatchValidationRequest(t)
		other.StepID = "fbd37ea2-f1e6-44e0-a0ce-031100b5ff62"
		other.ToolCallID = "ask-2"
		installPromptBatchEntries(store, promptBatchEntry(other, time.Now()))
		resolveWatchedPrompt(t, store, stepID)
		if err := store.Close(context.Canceled); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requirePromptFollowUpTerminal(t, subscription, promptpb.FollowUpKind_FOLLOW_UP_KIND_EXECUTION_CLOSED)
	})
}
func newWatchedPrompt(t *testing.T, toolCallIDs []string) (*executionPromptStore, runtimeids.StepID, serverapi.PromptFollowUpSubscription) {
	t.Helper()
	store, _ := newPromptBatchStore(t)
	stepID := promptBatchStepID(t)
	request := questionBatchValidationRequest(t)
	request.QuestionBatch = testQuestionBatch(t, toolCallIDs...)
	installPromptBatchEntries(&store, promptBatchEntry(request, time.Unix(1, 0)))
	return &store, stepID, subscribePromptFollowUpForTest(t, &store, stepID, "ask-1")
}
func resolveWatchedPrompt(t *testing.T, store *executionPromptStore, stepID runtimeids.StepID) {
	t.Helper()
	selected := 1
	if _, err := store.ResolvePromptBatch(context.Background(), stepID, []PromptAnswerCommand{
		promptQuestionAnswer("ask-1", &selected, nil),
	}); err != nil {
		t.Fatalf("ResolvePromptBatch: %v", err)
	}
}
func subscribePromptFollowUpForTest(t *testing.T, store *executionPromptStore, stepID runtimeids.StepID, toolCallID runtimeids.ToolCallID) serverapi.PromptFollowUpSubscription {
	t.Helper()
	subscription, err := store.subscribePromptFollowUp(stepID, toolCallID)
	if err != nil {
		t.Fatalf("SubscribePromptFollowUp: %v", err)
	}
	return subscription
}
func requirePromptFollowUpTerminal(t *testing.T, subscription serverapi.PromptFollowUpSubscription, want promptpb.FollowUpKind) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event, err := subscription.Next(ctx)
	if err != nil || event.Kind != want {
		t.Fatalf("follow-up event = %+v, error %v, want %q", event, err, want)
	}
}
