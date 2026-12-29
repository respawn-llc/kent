package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"core/server/llm"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/transcriptmodel"
)

func TestReviewerStartupFailureSurfacesWithoutReenteringProtectedRuntimeFIFO(t *testing.T) {
	engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Model: "gpt-6-sol"})
	startupErr := errors.New("publish Reviewer activity")
	done := make(chan error, 1)
	go func() {
		done <- engine.stepLifecycle.Run(
			t.Context(),
			exclusiveStepOptions{ActiveKind: ActiveKindUserTurn},
			func(_ context.Context, stepID string) error {
				engine.surfaceRunErrorForStep(stepID, startupErr)
				return nil
			},
		)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("protected Agent Step: %v", err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("Reviewer startup failure re-entered the protected Runtime FIFO")
	}
	if engine.HasPendingRuntimeOperations() {
		t.Fatal("Reviewer startup failure queued a Runtime FIFO operation")
	}
	entries := engine.ChatSnapshot().Entries
	if len(entries) != 1 ||
		entries[0].Role != string(transcript.EntryRoleDeveloperErrorFeedback) ||
		entries[0].Text != startupErr.Error() {
		t.Fatalf("Reviewer startup diagnostic entries = %+v, want one developer error", entries)
	}
}

func TestReviewerPreparationFailureLeavesActivityInactive(t *testing.T) {
	reviewerClient := &fakeClient{}
	cfg := reviewerPromptConfig(filepath.Join(t.TempDir(), "missing-reviewer-prompt.md"))
	cfg.Reviewer.Frequency = "all"
	cfg.Reviewer.Client = reviewerClient
	engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{responses: []llm.Response{finalTextResponse("done")}}, cfg)

	if _, err := engine.SubmitUserMessage(t.Context(), "hello"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	assertModelCallCount(t, reviewerClient, 0)
	var reviewerErrors int
	for _, entry := range engine.ChatSnapshot().Entries {
		if entry.ReviewerError != nil {
			reviewerErrors++
		}
	}
	if reviewerErrors != 1 {
		t.Fatalf("Reviewer error rows = %d, want 1", reviewerErrors)
	}
	if got := engine.ReviewerActivity(); got != runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE {
		t.Fatalf("Reviewer activity after preparation failure = %q, want inactive", got)
	}
}

func TestPreparedReviewerReservationBlocksRetirementBeforeInvocation(t *testing.T) {
	engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Model: "gpt-6-sol"})
	stepID := typedTestStepID(t, "reviewer-reservation")

	if !engine.reserveReviewerActivity(stepID) {
		t.Fatal("reserve Reviewer activity returned false")
	}
	if engine.ReviewerActivity() != runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE {
		t.Fatalf("reserved Reviewer activity = %q, want inactive", engine.ReviewerActivity())
	}
	if engine.BeginRetirement() {
		t.Fatal("BeginRetirement succeeded while prepared Reviewer work was reserved")
	}
	engine.releaseReviewerActivity(stepID)
}
