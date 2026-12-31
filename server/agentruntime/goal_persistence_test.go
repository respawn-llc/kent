package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
)

func TestGoalPersistenceDoesNotWaitForModelBoundary(t *testing.T) {
	engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Model: "gpt-6-sol"})
	if err := engine.pauseRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result, err := engine.ApplyGoal(ctx, CurrentGoalSet{Objective: "persist before the next step", Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("set while model boundary is blocked: %v", err)
	}
	if result.Disposition != GoalCommandApplied || result.ID == "" || engine.Goal() == nil || engine.Goal().ID != result.ID {
		t.Fatalf("set did not return its durable goal: %+v", result)
	}
	for _, message := range engine.transcriptRuntimeState().SnapshotMessages() {
		if message.MessageType != nil && *message.MessageType == llm.MessageTypeGoal {
			t.Fatal("goal reminder entered the protected model step")
		}
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestGoalNoticeCommitFailureKeepsGoalAndSurfacesRuntimeFeedback(t *testing.T) {
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	engine := mustNewExecTestEngine(t, store, &fakeClient{}, Config{Model: "gpt-6-sol"})
	if err := engine.pauseRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	result, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "keep the committed objective", Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err != nil || result.Disposition != GoalCommandApplied {
		t.Fatalf("SetGoal = %+v, %v", result, err)
	}
	gate.FailNext(errors.New("goal notice observer failed"))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := engine.drainRuntimeOperations(ctx); err != nil {
		t.Fatalf("notice failure blocked the queue: %v", err)
	}
	if goal := engine.Goal(); goal == nil || goal.ID != result.ID {
		t.Fatalf("notice failure changed committed goal: %+v", goal)
	}
	if snapshot := engine.ChatSnapshot(); snapshot.StreamingError == "" {
		t.Fatal("notice failure was not surfaced as Runtime feedback")
	}
	count := 0
	for _, message := range engine.transcriptRuntimeState().SnapshotMessages() {
		if message.MessageType != nil && *message.MessageType == llm.MessageTypeGoal {
			count++
		}
	}
	if count != 0 {
		t.Fatalf("goal notices = %d, want no uncommitted notice", count)
	}
}

func TestGoalSetContinuesNoticeAfterCommittedMetadataIssue(t *testing.T) {
	observer := &armedCommittedAppendFailObserver{}
	store := mustCreateFileTestSessionAt(t, t.TempDir(), withRuntimeTestPersistenceObserver(observer))
	engine := mustNewExecTestEngine(t, store, &fakeClient{}, Config{Model: "gpt-6-sol"})
	observer.armed = true

	result, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "continue after metadata issue", Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err == nil {
		t.Fatal("SetGoal succeeded without reporting metadata observer failure")
	}
	if result.Disposition != GoalCommandApplied {
		t.Fatalf("metadata disposition = %+v, want committed", result.Disposition)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain notice after metadata issue: %v", err)
	}
	if snapshot := engine.ChatSnapshot(); snapshot.StreamingError != "" {
		t.Fatalf("Set diagnostic surfaced duplicate Runtime feedback: %q", snapshot.StreamingError)
	}
	count := 0
	for _, message := range engine.transcriptRuntimeState().SnapshotMessages() {
		if message.MessageType != nil && *message.MessageType == llm.MessageTypeGoal {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("goal notices = %d, want one notice after metadata issue", count)
	}
}
