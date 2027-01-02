package sessionruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"core/server/tools"
)

func TestQuestionBatchMetadataValidationIsIdenticalForDirectAndObservedResolution(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*tools.AskQuestionRequest)
	}{
		{name: "request origin", mutate: func(request *tools.AskQuestionRequest) { request.Origin = "" }},
		{name: "candidate identity", mutate: func(request *tools.AskQuestionRequest) {
			request.QuestionBatch = testQuestionBatch(t, "other", "ask-2")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := questionBatchValidationRequest(t)
			test.mutate(&request)
			directErr, observedErr := resolveMalformedQuestionBatch(t, request, false), resolveMalformedQuestionBatch(t, request, true)
			var directInvariant, observedInvariant PromptBatchInvariantError
			if !errors.As(directErr, &directInvariant) || !errors.As(observedErr, &observedInvariant) {
				t.Fatalf("errors = direct %v observed %v, want typed batch invariants", directErr, observedErr)
			}
			if directInvariant != observedInvariant {
				t.Fatalf("invariants differ: direct %+v observed %+v", directInvariant, observedInvariant)
			}
		})
	}
}
func questionBatchValidationRequest(t *testing.T) tools.AskQuestionRequest {
	t.Helper()
	return tools.AskQuestionRequest{
		ToolCallID: "ask-1", Question: "ask-1", Origin: tools.AskQuestionOriginModelTool,
		StepID: promptBatchStepID(t).String(), Suggestions: []string{"one", "two"},
		QuestionBatch: testQuestionBatch(t, "ask-1", "ask-2"),
	}
}
func resolveMalformedQuestionBatch(t *testing.T, request tools.AskQuestionRequest, watched bool) error {
	t.Helper()
	store, feed := newPromptBatchStore(t)
	stepID := promptBatchStepID(t)
	entry := promptBatchQuestion("ask-1", stepID, time.Unix(1, 0))
	entry.snapshot.Request = request
	installPromptBatchEntries(&store, entry)
	if watched {
		subscription, err := store.subscribePromptFollowUp(stepID, "ask-1")
		if err != nil {
			t.Fatalf("subscribe malformed watched resolution: %v", err)
		}
		defer func() { _ = subscription.Close() }()
	}
	wantFollowUps := len(store.promptFollowUps)
	_, err := store.ResolvePromptBatch(context.Background(), stepID, []PromptAnswerCommand{
		promptDeclined("ask-1"),
	})
	if err == nil {
		t.Fatal("malformed Question batch unexpectedly succeeded")
	}
	if !store.hasPendingID("ask-1") || len(feed.resolvedIDs()) != 0 || len(store.promptFollowUps) != wantFollowUps {
		t.Fatal("malformed Question batch mutated, published, or changed follow-up state")
	}
	return err
}
