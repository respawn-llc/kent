package runtime

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"core/server/llm"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
)

func queuedUserText(id runtimeids.QueueItemID, text string) QueuedUserInput {
	return QueuedUserInput{ID: id.String(), ExecutionText: text, CanonicalPresentation: text}
}

func TestStopBeforeQueuedTurnClaimRemovesOnlyItsInput(t *testing.T) {
	var stoppedEvents []string
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &hookClient{response: finalTextResponse("done")}, tools.NewRegistry(), Config{Model: "gpt-6-sol", OnEvent: func(event Event) {
		if interrupted := event.HumanInputInterrupted; interrupted != nil {
			for _, item := range interrupted.Items {
				stoppedEvents = append(stoppedEvents, item.QueueItemID)
			}
		}
	}})
	engine.pauseQueuedUserAutoDrain()
	scope := runtimeids.NewExecutionScopeID()
	stoppedID := runtimeids.NewQueueItemID()
	unrelatedID := runtimeids.NewQueueItemID()
	binding := NewQueuedInputCapture()
	_, err := engine.AdmitExecutionInput(t.Context(), runtimeinput.PendingWorkLaneSteer, queuedUserText(stoppedID, "stop"), nil, QueueInputOwner{Scope: &scope, Capture: binding}, nil)
	pendingWorkTestNoError(t, err)
	_, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, queuedUserText(unrelatedID, "other"), nil)
	pendingWorkTestNoError(t, err)
	_, err = engine.TryInterruptActiveRunForExecution(scope)
	pendingWorkTestNoError(t, err)
	snapshot := pendingWorkTestSnapshot(t, engine)
	if pendingWorkTestContains(snapshot, stoppedID) || !pendingWorkTestContains(snapshot, unrelatedID) {
		t.Fatalf("pending inputs after scoped Stop = %+v", snapshot.Items)
	}
	if _, err := binding.Wait(t.Context(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped input capture = %v", err)
	}
	if !slices.Equal(stoppedEvents, []string{stoppedID.String()}) {
		t.Fatalf("interrupted inputs = %v", stoppedEvents)
	}
	engine.resumeQueuedUserAutoDrain()
	pendingWorkTestNoError(t, engine.WaitForScheduledQueuedUserWork(t.Context()))
	freshID := runtimeids.NewQueueItemID()
	_, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, queuedUserText(freshID, "fresh"), nil)
	pendingWorkTestNoError(t, err)
	pendingWorkTestNoError(t, engine.WaitForScheduledQueuedUserWork(t.Context()))
	seen := committedInputSteps(t, engine)
	if len(seen[stoppedID.String()]) != 0 || len(seen[freshID.String()]) != 1 {
		t.Fatalf("stopped/fresh input provenance = %v", seen)
	}
}

func committedInputSteps(t *testing.T, engine *Engine) map[string][]string {
	t.Helper()
	steps := make(map[string][]string)
	for _, fact := range TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, engine).Snapshot) {
		if fact.User != nil && fact.StepID != nil {
			for _, id := range fact.User.QueueItemIDs {
				steps[id] = append(steps[id], *fact.StepID)
			}
		}
	}
	return steps
}

func TestQueuedContinuationCaptureFollowsItsInputWithCompetingSteer(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{responses: []llm.Response{finalTextResponse("done")}}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	engine.pauseQueuedUserAutoDrain()
	first, second := runtimeids.NewQueueItemID(), runtimeids.NewQueueItemID()
	scope := runtimeids.NewExecutionScopeID()
	binding := NewQueuedInputCapture()
	_, err := engine.AdmitExecutionInput(t.Context(), runtimeinput.PendingWorkLaneSteer, queuedUserText(first, "continue"), nil, QueueInputOwner{Scope: &scope, Capture: binding}, nil)
	pendingWorkTestNoError(t, err)
	_, err = engine.AdmitExecutionInput(t.Context(), runtimeinput.PendingWorkLaneSteer, queuedUserText(second, "join"), nil, QueueInputOwner{Scope: &scope}, nil)
	pendingWorkTestNoError(t, err)
	engine.resumeQueuedUserAutoDrain()
	ctx, cancel := context.WithTimeout(t.Context(), runtimeTestSynchronizationTimeout)
	defer cancel()
	handle, err := binding.Wait(ctx, nil)
	pendingWorkTestNoError(t, err)
	outcome, err := handle.Wait(ctx)
	pendingWorkTestNoError(t, err)
	steps := committedInputSteps(t, engine)
	want := []string{outcome.StepID.String()}
	if !slices.Equal(want, steps[first.String()]) || !slices.Equal(want, steps[second.String()]) {
		t.Fatalf("captured Step %s has input provenance %v", outcome.StepID, steps)
	}
}

func TestIdleInputAdmissionStartsTurnBeforeModelCompletes(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	client := &hookClient{response: finalTextResponse("done"), beforeReturn: func() error {
		started <- struct{}{}
		<-release
		return nil
	}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	item, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput("start"), nil)
	pendingWorkTestNoError(t, err)
	if item.Disposition != runtimeinput.InputAdmissionStartedTurn {
		t.Fatalf("idle admission = %v, want started turn", item.Disposition)
	}
}

func TestQueueAdmittedBehindStartingSteerRunsInLaterTurn(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	client := &hookClient{response: finalTextResponse("done"), beforeReturn: func() error {
		started <- struct{}{}
		<-release
		return nil
	}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	engine.pauseQueuedUserAutoDrain()
	first, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput("start"), nil)
	pendingWorkTestNoError(t, err)
	queueID := runtimeids.NewQueueItemID()
	later, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, queuedUserText(queueID, "later"), nil)
	engine.resumeQueuedUserAutoDrain()
	pendingWorkTestNoError(t, err)
	if first.Disposition != runtimeinput.InputAdmissionStartedTurn || later.Disposition != runtimeinput.InputAdmissionPendingQueue {
		t.Fatalf("input dispositions = %v, %v", first.Disposition, later.Disposition)
	}
	select {
	case <-started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("Steer did not reach the model")
	}
	if !pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), queueID) {
		t.Fatal("Queue input was consumed by the Steer turn")
	}
	close(release)
	select {
	case <-started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("Queue input did not start a subsequent turn")
	}
	pendingWorkTestNoError(t, engine.WaitForScheduledQueuedUserWork(t.Context()))
	if pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), queueID) {
		t.Fatal("Queue input is still pending after its turn")
	}
}

func TestBusyInputAdmissionCapturesPendingLane(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	client := &hookClient{response: finalTextResponse("done"), beforeReturn: func() error {
		started <- struct{}{}
		<-release
		return nil
	}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	_, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput("start"), nil)
	pendingWorkTestNoError(t, err)
	select {
	case <-started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("model request did not start")
	}
	queue, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("queue"), nil)
	pendingWorkTestNoError(t, err)
	steer, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput("steer"), func(commit func() (bool, error)) (bool, error) {
		committed, err := commit()
		if err == nil && committed {
			err = engine.Interrupt()
		}
		return committed, err
	})
	pendingWorkTestNoError(t, err)
	if steer.Disposition != runtimeinput.InputAdmissionPendingSteer || queue.Disposition != runtimeinput.InputAdmissionPendingQueue {
		t.Fatalf("busy dispositions = %v, %v", steer.Disposition, queue.Disposition)
	}
}

func TestIdleExplicitQueueAdmissionStartsTurn(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	client := &hookClient{response: finalTextResponse("done"), beforeReturn: func() error {
		<-release
		return nil
	}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	item, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("start"), nil)
	pendingWorkTestNoError(t, err)
	if item.Disposition != runtimeinput.InputAdmissionStartedTurn {
		t.Fatalf("idle queue = %v, want started turn", item.Disposition)
	}
}

func TestRapidInputAdmissionBehindScheduledTurnIsPending(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	client := &hookClient{response: finalTextResponse("done"), beforeReturn: func() error {
		<-release
		return nil
	}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	engine.pauseQueuedUserAutoDrain()
	defer engine.resumeQueuedUserAutoDrain()
	first, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput("first"), nil)
	pendingWorkTestNoError(t, err)
	second, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput("second"), nil)
	pendingWorkTestNoError(t, err)
	if first.Disposition != runtimeinput.InputAdmissionStartedTurn || second.Disposition != runtimeinput.InputAdmissionPendingSteer {
		t.Fatalf("rapid admissions = %v, %v", first.Disposition, second.Disposition)
	}
}
