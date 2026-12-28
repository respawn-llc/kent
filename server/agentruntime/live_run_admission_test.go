package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"core/server/tools"
	"core/shared/runtimeids"
)

func TestStoppedRunRejectsJoinBeforeFirstPromptPreview(t *testing.T) {
	store := mustCreateTestSession(t)
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	err := engine.stepLifecycle.Run(t.Context(), exclusiveStepOptions{ActiveKind: ActiveKindUserShell, EmitRunState: true}, func(ctx context.Context, _ string) error {
		_, _, accepted, err := engine.QueueSteerForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "late input", nil, QueueInputOwner{}, func(commit func() (bool, error)) (bool, error) {
			stopped, err := engine.TryInterruptActiveRun()
			if !stopped || err != nil {
				t.Fatalf("Stop: %t, %v", stopped, err)
			}
			return commit()
		})
		if accepted || !errors.Is(err, context.Canceled) {
			t.Fatalf("join after Stop: %t, %v", accepted, err)
		}
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || store.Meta().FirstPromptPreview != "" {
		t.Fatalf("interrupted Shell: %v, preview = %q", err, store.Meta().FirstPromptPreview)
	}
}

func TestQueueMessageForActiveRunCancellationPreventsAcceptance(t *testing.T) {
	eng := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	eng.liveRun.beginStep(&RunSnapshot{
		StepID:     "018fdd67-89ab-4cde-8123-456789abc002",
		Status:     RunStatusRunning,
		ActiveKind: ActiveKindUserTurn,
		StartedAt:  time.Now().UTC(),
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	type result struct {
		accepted bool
		err      error
	}
	done := make(chan result, 1)
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _, accepted, err := eng.QueueSteerForActiveRun(caller, runtimeids.NewQueueItemID().String(), "queued", nil, QueueInputOwner{}, func(commit func() (bool, error)) (bool, error) {
			close(entered)
			<-release
			return commit()
		})
		done <- result{accepted: accepted, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("queued message did not enter acceptance")
	}
	cancel()
	close(release)
	got := <-done
	if got.accepted || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("queue result accepted=%t err=%v, want unaccepted canceled operation", got.accepted, got.err)
	}
	if eng.HasQueuedUserWork() {
		t.Fatal("caller cancellation admitted queued message")
	}
}
