package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestPostTurnQueueDeliversOneItemPerTurnWhileSteersBatch(t *testing.T) {
	t.Parallel()
	testPostTurnQueueDeliversOneItemPerTurn(t, false)
}

func TestPostTurnQueueDoesNotConsumeAnotherItemOnProviderRetry(t *testing.T) {
	t.Parallel()
	testPostTurnQueueDeliversOneItemPerTurn(t, true)
}

func testPostTurnQueueDeliversOneItemPerTurn(t *testing.T, retryQueuedRequest bool) {
	t.Helper()
	started := make(chan int, 4)
	release := make(chan struct{})
	defer close(release)
	var call int
	client := &hookClient{response: finalTextResponse("done")}
	if retryQueuedRequest {
		client.errors = []error{nil, nil, &llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeUnknown}}
	}
	client.beforeReturn = func() error {
		call++
		started <- call
		<-release
		return nil
	}
	submitted := make(chan string, 10)
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		OnEvent: func(event Event) {
			if event.QueuedUserMessageStatus != nil && event.QueuedUserMessageStatus.Status == QueuedUserMessageSubmitted {
				submitted <- event.QueuedUserMessageStatus.QueueItemID
			}
		},
	})
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		done <- err
	}()
	waitCall := func(want int) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("provider request = %d, want %d", got, want)
			}
		case <-time.After(runtimeTestSynchronizationTimeout):
			t.Fatalf("provider request %d never started", want)
		}
	}
	waitCall(1)
	first, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("first queued"), nil)
	pendingWorkTestNoError(t, err)
	second, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("second queued"), nil)
	pendingWorkTestNoError(t, err)
	steerOne, err := engine.Steer(t.Context(), "first steer", nil)
	pendingWorkTestNoError(t, err)
	steerTwo, err := engine.Steer(t.Context(), "second steer", nil)
	pendingWorkTestNoError(t, err)
	release <- struct{}{}
	waitCall(2)
	want := map[string]bool{steerOne.ID: true, steerTwo.ID: true}
	for len(submitted) > 0 {
		id := <-submitted
		if id == first.ID || id == second.ID {
			t.Fatal("Queue item was drained at an in-turn steering boundary")
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Fatalf("eligible steers were not delivered together: %+v", want)
	}
	release <- struct{}{}
	waitCall(3)
	select {
	case id := <-submitted:
		if id != first.ID {
			t.Fatalf("first queued turn submitted %s, want %s", id, first.ID)
		}
	default:
		t.Fatal("first queued turn did not submit the first Queue item")
	}
	select {
	case id := <-submitted:
		t.Fatalf("first queued turn drained another item %s", id)
	default:
	}
	pending := pendingWorkTestSnapshot(t, engine)
	if len(pending.Items) != 1 || pending.Items[0].ID.String() != second.ID {
		t.Fatalf("second Queue item must remain pending: %+v", pending.Items)
	}
	release <- struct{}{}
	waitCall(4)
	if retryQueuedRequest {
		select {
		case id := <-submitted:
			t.Fatalf("provider retry consumed another Queue item %s", id)
		default:
		}
		release <- struct{}{}
		waitCall(5)
	}
	select {
	case id := <-submitted:
		if id != second.ID {
			t.Fatalf("next queued turn submitted %s, want %s", id, second.ID)
		}
	default:
		t.Fatal("next queued turn did not submit the remaining Queue item")
	}
	release <- struct{}{}
	pendingWorkTestNoError(t, <-done)
	waitEngineLifecycleTasks(t, engine)
}

func TestStopRestoresSteerAndPostTurnQueueWithoutContinuation(t *testing.T) {
	t.Parallel()
	client := newBlockingThenQueuedClient()
	var mu sync.Mutex
	var restored []InterruptedHumanInput
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		OnEvent: func(event Event) {
			if event.HumanInputInterrupted != nil {
				mu.Lock()
				restored = append(restored, event.HumanInputInterrupted.Items...)
				mu.Unlock()
			}
		},
	})
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		done <- err
	}()
	pendingWorkTestWait(t, client.started, "held provider")
	steer, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "expanded steer", CanonicalPresentation: "/review steer"}, nil)
	pendingWorkTestNoError(t, err)
	queued, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "expanded queue", CanonicalPresentation: "/review queue"}, nil)
	pendingWorkTestNoError(t, err)
	stopped, err := engine.TryInterruptActiveRun()
	pendingWorkTestNoError(t, err)
	close(client.releaseC)
	if !stopped {
		t.Fatal("Stop did not stop the held provider")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped turn = %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	mu.Lock()
	items := append([]InterruptedHumanInput(nil), restored...)
	mu.Unlock()
	if len(items) != 2 || items[0].QueueItemID != steer.ID || items[1].QueueItemID != queued.ID ||
		items[0].Text != "/review steer" || items[1].Text != "/review queue" {
		t.Fatalf("restored inputs = %+v, want Steer then Queue", items)
	}
	if pending := pendingWorkTestSnapshot(t, engine); len(pending.Items) != 0 {
		t.Fatalf("Stop left Pending Work: %+v", pending.Items)
	}
	client.mu.Lock()
	calls := len(client.calls)
	client.mu.Unlock()
	if calls != 1 {
		t.Fatalf("Stop launched continuation: provider calls = %d", calls)
	}
	_, err = engine.Steer(t.Context(), "subsequent send", nil)
	pendingWorkTestNoError(t, err)
	waitEngineLifecycleTasks(t, engine)
}

func TestPostTurnQueueStartsAfterActiveTurnCompletes(t *testing.T) {
	t.Parallel()
	client := &fakeClient{responses: []llm.Response{{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("queued work handled"), Phase: textutil.Value(llm.MessagePhaseFinal)}}}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- engine.stepLifecycle.Run(context.Background(), exclusiveStepOptions{EmitRunState: true, ActiveKind: ActiveKindUserTurn}, func(context.Context, string) error {
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("active turn did not start")
	}
	queuedDone := make(chan struct {
		item QueuedUserMessage
		err  error
	}, 1)
	go func() {
		queued, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("queued input"), nil)
		queuedDone <- struct {
			item QueuedUserMessage
			err  error
		}{item: queued, err: err}
	}()
	var queued QueuedUserMessage
	select {
	case result := <-queuedDone:
		if result.err != nil || result.item.ID == "" {
			t.Fatalf("accepted queue item = %+v/%v", result.item, result.err)
		}
		queued = result.item
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("post-turn Queue acceptance waited for the protected Step boundary")
	}
	if queued.ID == "" {
		t.Fatal("post-turn Queue accepted an empty item")
	}
	if pending := pendingWorkTestSnapshot(t, engine); len(pending.Items) != 1 || pending.Items[0].ID.String() != queued.ID || pending.Items[0].Lane != runtimeinput.PendingWorkLaneQueue {
		t.Fatalf("Pending Work during protected Step = %+v, want accepted Queue item", pending.Items)
	}
	if calls := fakeClientCallCount(client); calls != 0 {
		t.Fatalf("queued work model calls during protected Step = %d, want none", calls)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("active turn completion: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if calls := fakeClientCallCount(client); calls != 1 {
		t.Fatalf("queued work model calls = %d, want 1", calls)
	}
	if engine.HasQueuedUserWork() {
		t.Fatal("post-turn Queue remained pending after the active turn completed")
	}
}

func TestPostTurnQueueStartsImmediatelyWhenRuntimeIsIdle(t *testing.T) {
	t.Parallel()
	client := &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value("queued work handled"),
			Phase:   textutil.Value(llm.MessagePhaseFinal),
		},
	}}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})

	queued, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("queued input"), nil)
	if err != nil {
		t.Fatalf("QueueUserMessage: %v", err)
	}
	if queued.ID == "" {
		t.Fatal("QueueUserMessage returned no Queue Item identity")
	}
	waitEngineLifecycleTasks(t, engine)
	if calls := fakeClientCallCount(client); calls != 1 {
		t.Fatalf("queued work model calls = %d, want 1", calls)
	}
	if engine.HasQueuedUserWork() {
		t.Fatal("idle Queue item remained pending after its immediate turn")
	}
}

func TestPostTurnQueueDoesNotHoldCompletedLiveRun(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		autoStart bool
	}{
		{name: "staged input"},
		{name: "public Queue", autoStart: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, started, releaseProvider := newGatedHookClient(finalTextResponse("original answer"), finalTextResponse("queued answer"))
			defer releaseProvider()
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
			done := make(chan error, 1)
			go func() {
				_, err := engine.SubmitUserMessage(t.Context(), "start")
				done <- err
			}()
			pendingWorkTestWait(t, started, "held provider")
			waitCtx, cancelWait := context.WithTimeout(t.Context(), runtimeTestSynchronizationTimeout)
			defer cancelWait()
			handle, err := engine.CaptureActiveRunResult()
			pendingWorkTestNoError(t, err)
			var queued QueuedUserMessage
			if test.autoStart {
				queued, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("later"), nil)
			} else {
				queued, err = engine.QueueUserMessage(t.Context(), "later")
			}
			pendingWorkTestNoError(t, err)
			releaseProvider()
			pendingWorkTestNoError(t, <-done)
			waitEngineLifecycleTasks(t, engine)
			result, err := handle.Wait(waitCtx)
			pendingWorkTestNoError(t, err)
			if result.Status != RunStatusCompleted || result.ResultKind != LiveRunResultAssistantFinalAnswer ||
				messageContent(result.AssistantMessage) != "original answer" {
				t.Fatalf("original live result = %+v", result)
			}
			if engine.HasActiveLiveRunGroup() {
				t.Fatal("post-turn Queue retained a completed execution")
			}
			pending := pendingWorkTestSnapshot(t, engine)
			wantCalls := 1
			if test.autoStart {
				wantCalls = 2
				if len(pending.Items) != 0 {
					t.Fatalf("public Queue remained pending: %+v", pending.Items)
				}
			} else if len(pending.Items) != 1 || pending.Items[0].ID.String() != queued.ID {
				t.Fatalf("staged input = %+v, want accepted item still pending", pending.Items)
			}
			if calls := hookClientCallCount(client); calls != wantCalls {
				t.Fatalf("provider calls = %d, want %d", calls, wantCalls)
			}
		})
	}
}

func TestQueuedUserMessageCallerCancellationStopsWaitAndPreventsLaterAcceptance(t *testing.T) {
	t.Parallel()
	engine := mustNewExecTestEngine(t, mustCreateTestSession(t), &fakeClient{}, Config{Model: "gpt-6-sol"})
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	accepting := make(chan struct{})
	accept := func(commit func() (bool, error)) (bool, error) {
		close(accepting)
		<-caller.Done()
		return false, context.Cause(caller)
	}
	done := make(chan error, 1)
	go func() {
		_, err := engine.AdmitUserInput(caller, runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("canceled input"), accept)
		done <- err
	}()
	pendingWorkTestWait(t, accepting, "Queue acceptance")

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Queue wait = %v, want canceled", err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("canceled Queue caller remained blocked")
	}
	if engine.HasQueuedUserWork() {
		t.Fatal("canceled caller created Pending Work")
	}
}

func TestDiscardDuringWorktreeBoundarySkipsQueuedProviderRequest(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	client := &fakeClient{responses: []llm.Response{finalTextResponse("reply")}}
	var completed []ActiveKind
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t, tools.HandlerRegistration{
		ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand, out: mustJSON("shell output")},
	}), Config{
		Model: "gpt-6-sol",
		StepLifecycle: func(_ string, snapshot RunSnapshot) error {
			if snapshot.Status == RunStatusCompleted && (snapshot.ActiveKind == ActiveKindUserTurn || snapshot.ActiveKind == ActiveKindUserShell) {
				completed = append(completed, snapshot.ActiveKind)
			}
			if snapshot.Status == RunStatusRunning && snapshot.ActiveKind == ActiveKindUserTurn {
				close(started)
				<-release
			}
			return nil
		},
	})
	input, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("discard before provider"), nil)
	pendingWorkTestNoError(t, err)
	pendingWorkTestWait(t, started, "model Step admission")
	_, err = engine.QueueShellInput(t.Context(), runtimeids.NewQueueItemID(), runtimeinput.ShellCommand{Command: "pwd"}, runtimeinput.PendingWorkLaneQueue, runtimeids.NewExecutionScopeID(), nil)
	pendingWorkTestNoError(t, err)
	discarded := make(chan error, 1)
	_, err = engine.ScheduleWorktreeTransition(t.Context(), clientui.NewWorktreeTransitionID(),
		runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionLeave},
		func(ctx context.Context) error {
			_, err := engine.RemovePendingWork(ctx, mustQueueItemID(input.ID))
			discarded <- err
			return err
		})
	pendingWorkTestNoError(t, err)
	unblock()
	waitEngineLifecycleTasks(t, engine)
	pendingWorkTestNoError(t, <-discarded)
	if calls := fakeClientCallCount(client); calls != 0 {
		t.Fatalf("provider requests after discard: %d", calls)
	}
	if len(completed) != 1 || completed[0] != ActiveKindUserShell {
		t.Fatalf("completed Steps after discard: %v, want only Shell", completed)
	}
}

func TestDiscardedShellCannotStartModelWorkUnderShellStep(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	client := &fakeClient{responses: []llm.Response{finalTextResponse("reply")}}
	var turns int
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		StepLifecycle: func(_ string, snapshot RunSnapshot) error {
			if snapshot.Status == RunStatusRunning {
				switch snapshot.ActiveKind {
				case ActiveKindUserShell:
					close(started)
					<-release
				case ActiveKindUserTurn:
					turns++
				}
			}
			return nil
		},
	})
	id := runtimeids.NewQueueItemID()
	_, err := engine.QueueShellInput(t.Context(), id, runtimeinput.ShellCommand{Command: "pwd"}, runtimeinput.PendingWorkLaneQueue, runtimeids.NewExecutionScopeID(), nil)
	pendingWorkTestNoError(t, err)
	pendingWorkTestWait(t, started, "Shell Step admission")
	_, err = engine.RemovePendingWork(t.Context(), id)
	pendingWorkTestNoError(t, err)
	_, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("next turn"), nil)
	pendingWorkTestNoError(t, err)
	unblock()
	waitEngineLifecycleTasks(t, engine)
	if turns != 1 || fakeClientCallCount(client) != 1 {
		t.Fatalf("model turns = %d, provider requests = %d", turns, fakeClientCallCount(client))
	}
}

func TestQueueAdmittedDuringFailedStepCleanupStartsNextTurn(t *testing.T) {
	client := &fakeClient{responses: []llm.Response{finalTextResponse("reply")}}
	failed, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	first := true
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		StepLifecycle: func(_ string, snapshot RunSnapshot) error {
			if first && snapshot.Status == RunStatusRunning {
				first = false
				return errors.New("step admission failed")
			}
			if snapshot.Status == RunStatusFailed {
				close(failed)
				<-release
			}
			return nil
		},
	})
	queued, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("discarded"), nil)
	pendingWorkTestNoError(t, err)
	pendingWorkTestWait(t, failed, "failed Step publication")
	_, err = engine.RemovePendingWork(t.Context(), mustQueueItemID(queued.ID))
	pendingWorkTestNoError(t, err)
	_, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("next turn"), nil)
	pendingWorkTestNoError(t, err)
	unblock()
	waitEngineLifecycleTasks(t, engine)
	if fakeClientCallCount(client) != 1 || engine.HasQueuedUserWork() {
		t.Fatal("input accepted during failed Step publication lost its worker")
	}
}

func TestCanceledInputDoesNotBecomeFirstPromptPreview(t *testing.T) {
	store := mustCreateFileTestSessionAt(t, t.TempDir())
	client := &fakeClient{responses: []llm.Response{finalTextResponse("reply")}}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	_, err := engine.AdmitUserInput(ctx, runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput("first"), func(commit func() (bool, error)) (bool, error) {
		stop()
		return commit()
	})
	if !errors.Is(err, context.Canceled) || engine.HasQueuedUserWork() {
		t.Fatalf("canceled input: %v, queued=%t", err, engine.HasQueuedUserWork())
	}
	_, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("second"), nil)
	pendingWorkTestNoError(t, err)
	waitEngineLifecycleTasks(t, engine)
	if got := mustOpenFileTestSession(t, store.Dir()).Meta().FirstPromptPreview; got != "second" {
		t.Fatalf("first prompt preview = %q, want %q", got, "second")
	}
}

func TestFirstPromptRemainsAcceptedWhenCanceledAfterPreviewCommit(t *testing.T) {
	observer := newCallbackPersistenceObserver(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(observer))
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observer.Arm(cancel)
	item, err := engine.QueueUserMessage(ctx, "first")
	pendingWorkTestNoError(t, err)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("cancellation did not race the first prompt write")
	}
	if !pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), mustQueueItemID(item.ID)) {
		t.Fatal("accepted input is missing from Pending Work")
	}
	if got := mustOpenFileTestSession(t, store.Dir()).Meta().FirstPromptPreview; got != "first" {
		t.Fatalf("first prompt preview = %q, want %q", got, "first")
	}
}

func TestStopRestoresFirstPromptAcceptedDuringPreviewCommit(t *testing.T) {
	observer := newCallbackPersistenceObserver(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(observer))
	restored := make(chan InterruptedHumanInput, 1)
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		OnEvent: func(event Event) {
			if event.HumanInputInterrupted != nil {
				for _, item := range event.HumanInputInterrupted.Items {
					restored <- item
				}
			}
		},
	})
	shellStarted := make(chan struct{})
	shellDone := make(chan error, 1)
	go func() {
		shellDone <- engine.stepLifecycle.Run(t.Context(), exclusiveStepOptions{ActiveKind: ActiveKindUserShell, EmitRunState: true}, func(ctx context.Context, _ string) error {
			close(shellStarted)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	pendingWorkTestWait(t, shellStarted, "Shell Step")
	run, err := engine.CaptureActiveRunResult()
	pendingWorkTestNoError(t, err)

	persisted, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	observer.Arm(func() {
		close(persisted)
		<-release
	})
	id := runtimeids.NewQueueItemID()
	submitted := make(chan error, 1)
	go func() {
		_, err := engine.QueueSteerForActiveRun(t.Context(), id.String(), "first", nil, QueueInputOwner{}, nil)
		submitted <- err
	}()
	pendingWorkTestWait(t, persisted, "committed first-prompt preview")
	stopped := make(chan error, 1)
	go func() {
		_, err := engine.TryInterruptActiveRun()
		stopped <- err
	}()
	pendingWorkTestWait(t, run.Done(), "interrupted Live Run")
	unblock()
	pendingWorkTestNoError(t, <-submitted)
	pendingWorkTestNoError(t, <-stopped)
	if err := <-shellDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted Shell: %v", err)
	}
	select {
	case got := <-restored:
		if got.QueueItemID != id.String() {
			t.Fatalf("restored input = %s, want %s", got.QueueItemID, id)
		}
	default:
		t.Fatal("Stop did not restore the accepted input")
	}
	if engine.HasQueuedUserWork() {
		t.Fatal("interrupted input is still pending")
	}
}

func TestStopDuringQueuePublicationCannotRemoveLaterInput(t *testing.T) {
	client := newBlockingThenQueuedClient()
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		done <- err
	}()
	pendingWorkTestWait(t, client.started, "held provider")
	input := plainQueuedUserInput("initial input")
	id := mustQueueItemID(input.ID)
	_, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, input, func(commit func() (bool, error)) (bool, error) {
		accepted, err := commit()
		if !accepted || err != nil {
			t.Fatalf("queue acceptance = %v, %v", accepted, err)
		}
		stopped, err := engine.TryInterruptActiveRun()
		if !stopped || err != nil {
			t.Fatalf("Stop = %v, %v", stopped, err)
		}
		if pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), id) {
			t.Error("Stop left a committed Queue item eligible while the acceptance caller was returning")
			_, err = engine.RemovePendingWork(t.Context(), id)
			pendingWorkTestNoError(t, err)
		}
		input.ExecutionText = "later input"
		input.CanonicalPresentation = input.ExecutionText
		_, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, input, nil)
		pendingWorkTestNoError(t, err)
		return true, nil
	})
	close(client.releaseC)
	pendingWorkTestNoError(t, err)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("initial turn: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if calls := client.callCount(); calls != 2 {
		t.Fatalf("provider requests = %d, want the initial turn and the later input", calls)
	}
}

func TestConcurrentQueueRemovalDoesNotKeepLaterSendRunning(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			client, started, release := newGatedHookClient(finalTextResponse("initial"), finalTextResponse("later"))
			defer release()
			holdNextAcceptance := make(chan struct{}, 1)
			accepted := make(chan string, 1)
			releaseAdmission := make(chan struct{})
			finishAdmission := sync.OnceFunc(func() { close(releaseAdmission) })
			defer finishAdmission()
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
				Model: "gpt-6-sol",
				OnEvent: func(event Event) {
					status := event.QueuedUserMessageStatus
					if status == nil || status.Status != QueuedUserMessageAccepted {
						return
					}
					select {
					case <-holdNextAcceptance:
						// The item is in Pending Work, but admission has not scheduled it yet.
						accepted <- status.QueueItemID
						<-releaseAdmission
					default:
					}
				},
			})
			waitDone := func(done <-chan error, operation string) {
				t.Helper()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("%s: %v", operation, err)
					}
				case <-time.After(runtimeTestSynchronizationTimeout):
					t.Fatalf("%s did not finish", operation)
				}
			}
			initialDone := make(chan error, 1)
			go func() {
				_, err := engine.SubmitUserMessage(t.Context(), "start")
				initialDone <- err
			}()
			pendingWorkTestWait(t, started, "held provider")
			holdNextAcceptance <- struct{}{}
			admitted := make(chan error, 1)
			go func() {
				_, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("queued"), nil)
				admitted <- err
			}()
			var queuedID string
			select {
			case queuedID = <-accepted:
			case <-time.After(runtimeTestSynchronizationTimeout):
				t.Fatal("Queue was not accepted")
			}
			id := mustQueueItemID(queuedID)
			removed := make(chan error, 1)
			go func() {
				if fail {
					failed := engine.FailQueuedUserMessages(QueuedUserMessageFailureTerminalWorkflowCompletion)
					if len(failed) != 1 || failed[0].ID != queuedID {
						removed <- fmt.Errorf("failed inputs = %+v, want accepted Queue item %s", failed, queuedID)
						return
					}
					removed <- nil
				} else {
					_, err := engine.RemovePendingWork(t.Context(), id)
					removed <- err
				}
			}()
			waitDone(removed, "Queue removal")
			finishAdmission()
			waitDone(admitted, "Queue admission")
			release()
			waitDone(initialDone, "initial Send")
			laterDone := make(chan error, 1)
			go func() {
				engine.lifecycleWG.Wait()
				_, err := engine.Steer(t.Context(), "subsequent send", nil)
				if err == nil {
					engine.lifecycleWG.Wait()
				}
				laterDone <- err
			}()
			waitDone(laterDone, "subsequent Send")
			if engine.HasQueuedUserWork() || engine.HasScheduledQueuedUserWork() {
				t.Fatal("removed Queue kept the subsequent Send running")
			}
		})
	}
}
