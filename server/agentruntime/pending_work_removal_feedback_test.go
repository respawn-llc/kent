package runtime

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
)

func TestRemovedPendingOperationProducesNoFailureFeedback(t *testing.T) {
	for _, beforeLaunch := range []bool{false, true} {
		name := "waiting for active Step"
		if beforeLaunch {
			name = "before launch"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &fakeCompactionClient{}
				var mu sync.Mutex
				var events []Event
				engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
					Model: "gpt-6-sol", CompactionMode: "local",
					OnEvent: func(event Event) {
						mu.Lock()
						defer mu.Unlock()
						events = append(events, event)
					},
				})
				completeManualEligibilityAgentStep(t, engine)
				release := pendingWorkTestHoldStep(t, engine, ActiveKindUserTurn)
				reached, proceed := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(proceed) })
				defer unblock()
				before := engine.ChatSnapshot()
				var accept CommandAcceptance
				if beforeLaunch {
					accept = func(commit func() (bool, error)) (bool, error) {
						committed, err := commit()
						close(reached)
						<-proceed
						return committed, err
					}
				}
				admitted := make(chan error, 1)
				go func() {
					_, err := engine.CompactContextAdmissionWithAcceptance(t.Context(), runtimeinput.ManualCompactionAdmission{}, accept)
					admitted <- err
				}()
				if beforeLaunch {
					pendingWorkTestWait(t, reached, "compaction reservation committed")
				} else {
					pendingWorkTestNoError(t, <-admitted)
					synctest.Wait()
				}
				pending := pendingWorkTestSnapshot(t, engine).Items
				if len(pending) != 1 || pending[0].Kind != runtimeinput.PendingWorkItemKindManualCompaction {
					t.Fatalf("pending compaction = %+v", pending)
				}
				id := pending[0].ID
				restored, err := engine.RemovePendingWork(t.Context(), id)
				pendingWorkTestNoError(t, err)
				if restored.Kind != runtimeinput.PendingWorkItemKindManualCompaction || restored.CanonicalInput != "/compact" {
					t.Fatalf("removal response = %+v", restored)
				}
				if pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), id) {
					t.Fatal("removed operation remains pending")
				}
				unblock()
				if beforeLaunch {
					pendingWorkTestNoError(t, <-admitted)
				}
				release()
				waitEngineLifecycleTasks(t, engine)
				client.mu.Lock()
				defer client.mu.Unlock()
				if len(client.calls) != 0 || len(client.compactionCalls) != 0 {
					t.Fatal("removed compaction reached provider execution")
				}
				after := engine.ChatSnapshot()
				if len(after.Entries) != len(before.Entries) || after.StreamingError != "" {
					t.Fatalf("removed operation produced chat feedback: %+v", after)
				}
				mu.Lock()
				defer mu.Unlock()
				for _, event := range events {
					switch event.Kind {
					case EventCompactionStarted, EventCompactionCompleted, EventCompactionFailed,
						EventStreamingErrorUpdated, EventLocalEntryAdded, EventPendingWorkRestored:
						t.Errorf("removed operation emitted %s", event.Kind)
					}
				}
			})
		})
	}
}

func TestRemovedPendingWorktreeDoesNotExecute(t *testing.T) {
	engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
	release := sync.OnceFunc(pendingWorkTestHoldStep(t, engine, ActiveKindUserTurn))
	t.Cleanup(release)
	before := engine.ChatSnapshot()
	var mu sync.Mutex
	var events []Event
	engine.cfg.OnEvent = func(event Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}
	executed := make(chan struct{}, 1)
	operationID := clientui.NewWorktreeTransitionID()
	_, err := engine.ScheduleWorktreeTransition(t.Context(), operationID,
		runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave},
		func(context.Context) error { executed <- struct{}{}; return nil })
	pendingWorkTestNoError(t, err)
	id, err := runtimeids.ParseQueueItemID(operationID.String())
	pendingWorkTestNoError(t, err)
	restored, err := engine.RemovePendingWork(t.Context(), id)
	pendingWorkTestNoError(t, err)
	if restored.Kind != runtimeinput.PendingWorkItemKindWorktreeTransition || restored.CanonicalInput != "/wt leave" {
		t.Fatalf("removal response = %+v", restored)
	}
	if pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), id) {
		t.Fatal("removed Worktree remains pending")
	}
	release()
	waitEngineLifecycleTasks(t, engine)
	if len(executed) != 0 {
		t.Fatal("removed Worktree transition executed")
	}
	after := engine.ChatSnapshot()
	if len(after.Entries) != len(before.Entries) || after.StreamingError != "" {
		t.Fatalf("removed Worktree produced chat feedback: %+v", after)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, event := range events {
		switch event.Kind {
		case EventStreamingErrorUpdated, EventLocalEntryAdded, EventPendingWorkRestored:
			t.Errorf("removed Worktree emitted %s", event.Kind)
		}
	}
}
