package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"core/server/llm"
	"core/server/tools"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
)

func TestPendingWorkProjectsAcceptedMessageAndCompactionOrder(t *testing.T) {
	engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
	releaseMaintenance := pendingWorkTestHoldMaintenance(t, engine)

	firstSteer := pendingWorkTestMust(t, func() (QueuedUserMessage, error) {
		return engine.Steer(context.Background(), "first steer", nil)
	})
	guidance := "keep details"
	admission := runtimeinput.ManualCompactionAdmission{
		Guidance: &guidance,
	}
	completeManualEligibilityAgentStep(t, engine)
	if err := engine.CompactContextAdmissionWithAcceptance(
		context.Background(),
		admission,
		nil,
	); err != nil {
		t.Fatal(err)
	}
	selector := "feature/pending-work"
	operationID := clientui.NewWorktreeTransitionID()
	worktree := runtimeinput.PendingWorkWorktreeTransition{
		Transition: runtimeinput.PendingWorkWorktreeTransitionEnter, Selector: &selector}
	if _, err := engine.ScheduleWorktreeTransition(context.Background(), operationID, worktree, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	secondSteer := pendingWorkTestMust(t, func() (QueuedUserMessage, error) {
		return engine.Steer(context.Background(), "second steer", nil)
	})
	queued := pendingWorkTestMust(t, func() (QueuedUserMessage, error) {
		return engine.QueueUserMessage(context.Background(), "post-turn queue")
	})

	snapshot := pendingWorkTestSnapshot(t, engine)
	if len(snapshot.Items) != 5 {
		t.Fatalf("Pending Work = %+v", snapshot.Items)
	}
	if snapshot.Items[0].ID.String() != queued.ID ||
		snapshot.Items[1].ID.String() != firstSteer.ID ||
		snapshot.Items[2].Kind != runtimeinput.PendingWorkItemKindManualCompaction ||
		snapshot.Items[3].ID.String() != operationID.String() ||
		snapshot.Items[4].ID.String() != secondSteer.ID {
		t.Fatalf("Pending Work order = %+v", snapshot.Items)
	}
	if snapshot.Items[2].CanonicalInput != "/compact keep details" ||
		snapshot.Items[3].CanonicalInput != "/wt switch feature/pending-work" {
		t.Fatalf("Pending Work projection = %+v", snapshot.Items)
	}

	releaseMaintenance()
}

func TestOperationalWorkStartsInAcceptanceOrder(t *testing.T) {
	for _, compactFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("compactFirst=%t", compactFirst), func(t *testing.T) {
			starts := make(chan runtimeinput.PendingWorkItemKind, 2)
			client := &hookClient{response: finalTextResponse("summary"), beforeReturn: func() error {
				starts <- runtimeinput.PendingWorkItemKindManualCompaction
				return nil
			}}
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol", CompactionMode: "local"})
			completeManualEligibilityAgentStep(t, engine)
			release := pendingWorkTestHoldStep(t, engine, ActiveKindUserTurn)
			for _, compact := range []bool{compactFirst, !compactFirst} {
				if compact {
					pendingWorkTestNoError(t, requestManualCompaction(engine, t.Context(), ""))
				} else {
					leave := runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave}
					_, err := engine.ScheduleWorktreeTransition(t.Context(), clientui.NewWorktreeTransitionID(), leave, func(context.Context) error {
						starts <- runtimeinput.PendingWorkItemKindWorktreeTransition
						return nil
					})
					pendingWorkTestNoError(t, err)
				}
			}
			accepted := pendingWorkTestSnapshot(t, engine).Items
			release()
			waitEngineLifecycleTasks(t, engine)
			if len(accepted) != 2 || len(starts) != 2 || <-starts != accepted[0].Kind || <-starts != accepted[1].Kind {
				t.Fatalf("start order diverged from accepted operations: %+v", accepted)
			}
		})
	}
}

func TestPendingWorkProjectsShellAction(t *testing.T) {
	engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
	release := pendingWorkTestHoldMaintenance(t, engine)
	defer release()
	command := runtimeinput.ShellCommand{Command: "echo pending"}
	id := runtimeids.NewQueueItemID()
	_, err := engine.QueueShellInput(t.Context(), id, command, runtimeinput.PendingWorkLaneQueue, runtimeids.NewExecutionScopeID(), nil)
	pendingWorkTestNoError(t, err)
	work := pendingWorkTestSnapshot(t, engine)
	if len(work.Items) != 1 || work.Items[0].ID != id ||
		work.Items[0].Kind != runtimeinput.PendingWorkItemKindShell ||
		work.Items[0].Shell == nil || *work.Items[0].Shell != command ||
		work.Items[0].CanonicalInput != command.CanonicalInput() {
		t.Fatalf("Shell Pending Work = %+v", work)
	}
	restored, err := engine.RemovePendingWork(t.Context(), id)
	pendingWorkTestNoError(t, err)
	if restored.Kind != runtimeinput.PendingWorkItemKindShell || restored.CanonicalInput != command.CanonicalInput() {
		t.Fatalf("Shell restoration = %+v", restored)
	}
}

func TestPendingWorkCapacityRejectsWithoutMutation(t *testing.T) {
	engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
	releaseMaintenance := pendingWorkTestHoldMaintenance(t, engine)
	for index := range runtimeinput.PendingWorkCapacity {
		if _, err := engine.QueueUserMessage(t.Context(), fmt.Sprintf("pending %d", index)); err != nil {
			t.Fatal(err)
		}
	}
	before := pendingWorkTestSnapshot(t, engine)
	if len(before.Items) != runtimeinput.PendingWorkCapacity {
		t.Fatalf("Pending Work contains %d items, want %d", len(before.Items), runtimeinput.PendingWorkCapacity)
	}

	_, err := engine.AdmitUserInput(context.Background(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("rejected"), nil)
	var typed *serverapi.PendingWorkCapacityError
	if !errors.Is(err, runtimeinput.ErrPendingWorkCapacity) || !errors.As(err, &typed) {
		t.Fatalf("capacity error = %T %v", err, err)
	}
	after := pendingWorkTestSnapshot(t, engine)
	if len(after.Items) != len(before.Items) {
		t.Fatalf("Pending Work changed from %d to %d", len(before.Items), len(after.Items))
	}
	for index := range before.Items {
		if after.Items[index].ID != before.Items[index].ID {
			t.Fatalf("item %d changed from %s to %s", index, before.Items[index].ID, after.Items[index].ID)
		}
	}
	_, err = engine.RemovePendingWork(t.Context(), before.Items[0].ID)
	pendingWorkTestNoError(t, err)
	leave := runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave}
	run := func(context.Context) error { return nil }
	admittedID := clientui.NewWorktreeTransitionID()
	_, err = engine.ScheduleWorktreeTransition(t.Context(), admittedID, leave, run)
	pendingWorkTestNoError(t, err)
	admittedQueueID := pendingWorkTestMust(t, func() (runtimeids.QueueItemID, error) {
		return runtimeids.ParseQueueItemID(admittedID.String())
	})
	_, err = engine.RemovePendingWork(t.Context(), admittedQueueID)
	pendingWorkTestNoError(t, err)
	reached, unblock, results := make(chan struct{}, 2), make(chan struct{}), make(chan error, 2)
	accept := CommandAcceptance(func(commit func() (bool, error)) (bool, error) { reached <- struct{}{}; <-unblock; return commit() })
	for range 2 {
		go func() {
			_, err := engine.ScheduleWorktreeTransitionWithAcceptance(
				t.Context(), clientui.NewWorktreeTransitionID(), leave, accept, run)
			results <- err
		}()
	}
	pendingWorkTestWait(t, reached, "first acceptance")
	pendingWorkTestWait(t, reached, "second acceptance")
	close(unblock)
	pendingWorkTestNoError(t, <-results)
	pendingWorkTestNoError(t, <-results)
	concurrent := pendingWorkTestSnapshot(t, engine)
	if len(concurrent.Items) != runtimeinput.PendingWorkCapacity+1 {
		t.Fatalf("concurrent Pending Work = %+v", concurrent.Items)
	}
	releaseMaintenance()
}

func TestRemovePendingWorkRestoresTypedMessageAndCompactionInput(t *testing.T) {
	engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
	releaseMaintenance := pendingWorkTestHoldMaintenance(t, engine)

	message := pendingWorkTestMust(t, func() (QueuedUserMessage, error) {
		return engine.AdmitUserInput(context.Background(), runtimeinput.PendingWorkLaneSteer, QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "expanded restore message",
			CanonicalPresentation: "/review restore message",
		}, nil)
	})
	messageID := pendingWorkTestMust(t, func() (runtimeids.QueueItemID, error) {
		return runtimeids.ParseQueueItemID(message.ID)
	})
	restoration, err := engine.RemovePendingWork(context.Background(), messageID)
	if err != nil || restoration.Kind != runtimeinput.PendingWorkItemKindMessage ||
		restoration.CanonicalInput != "/review restore message" {
		t.Fatalf("message removal = %+v/%v", restoration, err)
	}

	guidance := "tighten spacing"
	admission := runtimeinput.ManualCompactionAdmission{
		Guidance: &guidance,
	}
	completeManualEligibilityAgentStep(t, engine)
	if err := engine.CompactContextAdmissionWithAcceptance(
		context.Background(),
		admission,
		nil,
	); err != nil {
		t.Fatal(err)
	}
	var compaction runtimeinput.PendingWorkItem
	for _, item := range pendingWorkTestSnapshot(t, engine).Items {
		if item.Kind == runtimeinput.PendingWorkItemKindManualCompaction {
			compaction = item
		}
	}
	if compaction.ID.IsZero() {
		t.Fatal("manual compaction is absent from Pending Work")
	}
	restoration, err = engine.RemovePendingWork(context.Background(), compaction.ID)
	if err != nil || restoration.Kind != runtimeinput.PendingWorkItemKindManualCompaction ||
		restoration.CanonicalInput != "/compact tighten spacing" {
		t.Fatalf("compaction removal = %+v/%v", restoration, err)
	}
	if _, err := engine.RemovePendingWork(context.Background(), compaction.ID); !errors.Is(err, runtimeinput.ErrPendingWorkNotPending) {
		t.Fatalf("repeated removal = %v", err)
	}

	releaseMaintenance()
}

func TestStoppedHumanInputPublishesPendingWorkChangedWithoutBlockingList(t *testing.T) {
	var interruption *HumanInputInterruptedEvent
	var firstChange sync.Once
	changed, unblock, delivered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol"})
	releaseMaintenance := pendingWorkTestHoldMaintenance(t, engine)
	stoppedRun, otherRun := &liveRunGroup{}, &liveRunGroup{}
	queue := func(text string, run *liveRunGroup) QueuedUserMessage {
		return pendingWorkTestMust(t, func() (QueuedUserMessage, error) {
			return enqueueTestMessage(engine.messageFlow.queue, QueuedUserMessage{
				ID:                    runtimeids.NewQueueItemID().String(),
				Message:               &llm.Message{Role: llm.RoleUser, Content: &text},
				CanonicalPresentation: text,
			}, queuedUserMessageAssociation{run: run, steerAdmission: engine.nextPendingWorkSteerAdmission()})
		})
	}
	first, second := queue("stopped", stoppedRun), queue("retained", otherRun)
	engine.cfg.OnEvent = func(event Event) {
		switch event.Kind {
		case EventHumanInputInterrupted:
			interruption = event.HumanInputInterrupted
		case EventPendingWorkChanged:
			firstChange.Do(func() {
				close(changed)
				<-unblock
				close(delivered)
			})
		}
	}

	go engine.failStoppedLiveRunQueueItems(stoppedRun)
	pendingWorkTestWait(t, changed, "Pending Work Changed")

	if interruption == nil || len(interruption.Items) != 1 || interruption.Items[0].QueueItemID != first.ID {
		t.Fatalf("interruption = %+v", interruption)
	}
	current := pendingWorkTestSnapshot(t, engine)
	if len(current.Items) != 1 || current.Items[0].ID.String() != second.ID {
		t.Fatalf("current Pending Work = %+v", current.Items)
	}
	close(unblock)
	pendingWorkTestWait(t, delivered, "Pending Work Changed delivery")

	releaseMaintenance()
}

func pendingWorkTestEngine(t *testing.T, cfg Config) *Engine {
	t.Helper()
	return mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, tools.NewRegistry(), cfg)
}

func pendingWorkTestHoldMaintenance(t *testing.T, engine *Engine) func() {
	return pendingWorkTestHoldStep(t, engine, ActiveKindRuntimeMaintenance)
}

func pendingWorkTestHoldStep(t *testing.T, engine *Engine, kind ActiveKind) func() {
	t.Helper()
	_, finish := holdActiveTestRun(t, engine, kind)
	return finish
}

func pendingWorkTestSnapshot(t *testing.T, engine *Engine) runtimeinput.PendingWork {
	t.Helper()
	snapshot := pendingWorkTestMust(t, engine.PendingWorkSnapshot)
	return snapshot
}

func pendingWorkTestContains(pending runtimeinput.PendingWork, id runtimeids.QueueItemID) bool {
	for _, item := range pending.Items {
		if item.ID == id {
			return true
		}
	}
	return false
}

func pendingWorkTestMust[T any](t *testing.T, operation func() (T, error)) T {
	t.Helper()
	value, err := operation()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func pendingWorkTestNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func pendingWorkTestWait(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatalf("%s did not complete", name)
	}
}
