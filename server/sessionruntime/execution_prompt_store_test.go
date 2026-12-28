package sessionruntime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"core/server/tools"
	"core/shared/runtimeids"
)

type promptAwaitTestResult struct {
	resolution tools.AskQuestionResolution
	err        error
}

func testQuestionResolution(answer string) tools.AskQuestionAnswer {
	return tools.AskQuestionAnswer{
		Freeform: &answer,
	}
}

func requireQuestionAnswer(
	t *testing.T,
	resolution tools.AskQuestionResolution,
	want string,
) {
	t.Helper()
	answer, ok := resolution.(tools.AskQuestionAnswer)
	if !ok || answer.Freeform == nil || *answer.Freeform != want {
		t.Fatalf("Question resolution = %+v, want freeform %q", resolution, want)
	}
}

func resolveAuthorityQuestionForTest(
	authority *Authority,
	sessionID runtimeids.SessionID,
	stepID runtimeids.StepID,
	toolCallID string,
	answer tools.AskQuestionAnswer,
) error {
	_, err := authority.ResolvePromptBatch(context.Background(), sessionID, stepID, []PromptAnswerCommand{{
		ToolCallID: runtimeids.ToolCallID(toolCallID),
		Payload:    PromptQuestionAnswerCommand{Answer: answer},
	}})
	return err
}

func TestExecutionPromptStoreClosePublishesLifecycleBeforeReleasingPrompt(t *testing.T) {
	feed := newGatedPromptFeed()
	store := newExecutionPromptStoreForTest(t, feed)
	request := tools.AskQuestionRequest{ToolCallID: "ask-1", Question: "Proceed?"}
	awaitDone := make(chan promptAwaitTestResult, 1)
	go func() {
		resolution, err := store.Await(context.Background(), request)
		awaitDone <- promptAwaitTestResult{resolution: resolution, err: err}
	}()
	<-feed.pendingStarted

	closeDone := make(chan struct{})
	go func() {
		_ = store.Close(context.Canceled)
		close(closeDone)
	}()
	select {
	case <-feed.resolutionStarted:
		t.Fatal("prompt resolution started before pending publication completed")
	case <-time.After(100 * time.Millisecond):
	}

	close(feed.allowPending)
	<-feed.pendingPublished
	select {
	case <-feed.resolutionStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prompt resolution publication")
	}
	select {
	case result := <-awaitDone:
		t.Fatalf("prompt returned before its resolution was published: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	close(feed.allowResolution)
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out closing prompt store")
	}
	select {
	case result := <-awaitDone:
		if result.err == nil {
			t.Fatalf("closed prompt result = %+v, want cancellation", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for closed prompt")
	}
}

func TestExecutionPromptStoreCloseFinalizesEveryApprovalOnce(t *testing.T) {
	feed := make(authorityPromptFeed, 4)
	store := newExecutionPromptStoreForTest(t, feed)
	stepID := promptBatchStepID(t)
	ids := []string{"approval-close-first", "approval-close-second"}
	waiters := []chan error{make(chan error, 1), make(chan error, 1)}
	for index, id := range ids {
		go func() {
			_, err := store.Await(context.Background(), tools.AskQuestionRequest{ToolCallID: runtimeids.ToolCallID(id), StepID: stepID.String(), Question: "Allow access?", Approval: true, ApprovalOptions: []tools.AskQuestionApprovalOption{{Decision: tools.AskQuestionApprovalDecisionAllowOnce}}})
			waiters[index] <- err
		}()
	}
	for range ids {
		if event := <-feed; event.resolved {
			t.Fatalf("Approval resolved before store close: %+v", event)
		}
	}
	_ = store.Close(context.Canceled)
	want := map[string]bool{ids[0]: true, ids[1]: true}
	first, second := <-feed, <-feed
	if !first.resolved || !second.resolved || first.requestID == second.requestID || !want[first.requestID] || !want[second.requestID] {
		t.Fatalf("Approval resolution publications = (%+v, %+v), want each once", first, second)
	}
	for index, done := range waiters {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Approval %q close error = %v", ids[index], err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("Approval %q remained blocked after close", ids[index])
		}
	}
	results, err := store.ResolvePromptBatch(context.Background(), stepID, []PromptAnswerCommand{promptApprovalAnswer(ids[0], tools.AskQuestionApprovalDecisionAllowOnce, nil), promptApprovalAnswer(ids[1], tools.AskQuestionApprovalDecisionAllowOnce, nil)})
	if err != nil {
		t.Fatalf("stale Approval submissions: %v", err)
	}
	requirePromptBatchResultSet(t, results, map[runtimeids.ToolCallID]PromptAnswerOutcome{runtimeids.ToolCallID(ids[0]): PromptAnswerOutcomeSkipped, runtimeids.ToolCallID(ids[1]): PromptAnswerOutcomeSkipped})
	select {
	case event := <-feed:
		t.Fatalf("duplicate Approval publication: %+v", event)
	default:
	}
}

type failingPromptFeed struct{ err error }

func (f failingPromptFeed) PromptPendingScope(ExecutionScope, tools.AskQuestionRequest, time.Time) error {
	return f.err
}

func (failingPromptFeed) PromptResolvedScope(ExecutionScope, string) error {
	return nil
}

func TestExecutionPromptStoreRejectsPromptWhenPendingPublicationFails(t *testing.T) {
	store := newExecutionPromptStoreForTest(t, failingPromptFeed{err: errors.New("task wake failed")})
	_, err := store.Await(context.Background(), tools.AskQuestionRequest{ToolCallID: "ask-failed", Question: "Proceed?"})
	if err == nil {
		t.Fatal("prompt succeeded after pending publication failure")
	}
	if store.hasPendingID("ask-failed") {
		t.Fatal("failed prompt remained pending in execution store")
	}
}

func TestPendingPublicationFailureReleasesClaimedApproval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		feed := newGatedPromptFeed()
		feed.pendingErr = errors.New("pending publication failed")
		store := newExecutionPromptStoreForTest(t, feed)
		step := promptBatchStepID(t)
		request := promptBatchApproval("target", step, time.Now()).snapshot.Request
		waiter := make(chan error, 1)
		go func() {
			_, err := store.Await(t.Context(), request)
			waiter <- err
		}()
		<-feed.pendingStarted
		submission := make(chan error, 1)
		go func() {
			_, err := store.ResolvePromptBatch(t.Context(), step, []PromptAnswerCommand{
				promptApprovalAnswer("target", tools.AskQuestionApprovalDecisionAllowOnce, nil),
			})
			submission <- err
		}()
		synctest.Wait()
		close(feed.allowPending)
		if err := <-waiter; !errors.Is(err, feed.pendingErr) {
			t.Fatalf("waiting tool: %v", err)
		}
		if err := <-submission; !errors.Is(err, feed.pendingErr) {
			t.Fatalf("claimed approval: %v", err)
		}
	})
}

func batchedPromptRequest(id string, ordinal int) tools.AskQuestionRequest {
	return tools.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(id),
		Question:   id,
		Origin:     tools.AskQuestionOriginModelTool,
		StepID:     "step-1",
		QuestionBatch: &tools.AskQuestionBatchMetadata{BatchToolCallIDs: []string{"ask-1", "ask-2"},
			CandidateOrdinal: ordinal,
		},
	}
}

func requirePromptPending(t *testing.T, store *executionPromptStore, requestID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !store.hasPendingID(requestID) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for prompt %q", requestID)
		}
		time.Sleep(time.Millisecond)
	}
}

func newExecutionPromptStoreForTest(t *testing.T, feed ExecutionPromptFeed) executionPromptStore {
	t.Helper()
	sessionID := runtimeids.NewSessionID()
	resource := runtimeids.NewSessionResourceRef(sessionID, 1)

	scope := newAgentExecutionScope(runtimeids.NewExecutionScopeID(), resource, nil)
	return newExecutionPromptStore(scope, feed)
}

func (s *executionPromptStore) hasPending() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pending) != 0
}

func (s *executionPromptStore) hasPendingID(requestID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pending[requestID] != nil
}

type gatedPromptFeed struct {
	pendingErr        error
	pendingStarted    chan struct{}
	allowPending      chan struct{}
	pendingPublished  chan struct{}
	resolutionStarted chan struct{}
	allowResolution   chan struct{}
}

func newGatedPromptFeed() *gatedPromptFeed {
	return &gatedPromptFeed{
		pendingStarted:    make(chan struct{}),
		allowPending:      make(chan struct{}),
		pendingPublished:  make(chan struct{}),
		resolutionStarted: make(chan struct{}),
		allowResolution:   make(chan struct{}),
	}
}

func (f *gatedPromptFeed) PromptPendingScope(
	_ ExecutionScope,
	_ tools.AskQuestionRequest,
	_ time.Time,
) error {
	close(f.pendingStarted)
	<-f.allowPending
	close(f.pendingPublished)
	return f.pendingErr
}

func (f *gatedPromptFeed) PromptResolvedScope(
	_ ExecutionScope,
	_ string,
) error {
	close(f.resolutionStarted)
	<-f.allowResolution
	return nil
}
