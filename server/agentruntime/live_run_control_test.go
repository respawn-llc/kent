package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"core/server/leases"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/runtimeinput"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"

	"core/shared/runtimeids"
	"github.com/google/uuid"
)

func TestLiveStopClearsOnlyStoppedSessionsClaims(t *testing.T) {
	owner := leases.New()
	t.Cleanup(owner.Close)
	store := mustCreateTestSession(t)
	id, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	pendingWorkTestNoError(t, err)
	other := runtimeids.NewSessionID()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var first sync.Once
	client := &hookClient{
		response: finalTextResponse("done"),
		beforeReturn: func() error {
			var err error
			first.Do(func() {
				close(started)
				<-release
				err = context.Canceled
			})
			return err
		},
	}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", Leases: owner,
	})
	const granted = "stopped-session-holding"
	const queued = "stopped-session-wait"
	grant := owner.Claim(id, granted, leases.Options{}).Grant
	otherGrant := owner.Claim(other, queued, leases.Options{}).Grant
	wait := time.Minute
	claim := owner.Claim(id, queued, leases.Options{Wait: &wait})
	if grant == nil || otherGrant == nil || claim.Pending == nil {
		t.Fatalf("claim setup failed: holder=%v other=%v pending=%v", grant, otherGrant, claim.Pending)
	}
	stopped, err := engine.TryInterruptActiveRun()
	pendingWorkTestNoError(t, err)
	if stopped || owner.Inspect(granted) == nil || len(owner.Inspect(queued).Queue) != 1 {
		t.Fatal("idle Stop changed the Session's claims")
	}
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "start")
		done <- err
	}()
	pendingWorkTestWait(t, started, "held provider")
	stopped, err = engine.TryInterruptActiveRun()
	pendingWorkTestNoError(t, err)
	if !stopped {
		t.Fatal("Stop did not stop active execution")
	}
	unblock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped turn error = %v, want context.Canceled", err)
	}
	if owner.Inspect(granted) != nil {
		t.Fatal("active Stop left the Session's grant held")
	}
	select {
	case result := <-claim.Pending:
		if !result.Canceled {
			t.Fatalf("pending claim result = %+v, want canceled", result)
		}
	default:
		t.Fatal("active Stop left the pending claim queued")
	}
	if view := owner.Inspect(queued); view == nil || len(view.Holders) != 1 || view.Holders[0].ID != otherGrant.ID {
		t.Fatalf("active Stop changed the other Session's claim: %+v", view)
	}
	waitEngineLifecycleTasks(t, engine)
	client.mu.Lock()
	calls := len(client.calls)
	client.mu.Unlock()
	if calls != 1 {
		t.Fatalf("provider calls after Stop = %d, want only the stopped turn", calls)
	}
	pendingWorkTestNoError(t, engine.Close())
	resumedClient := &hookClient{response: finalTextResponse("resumed")}
	resumed := mustNewTestEngine(t, store, resumedClient, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", Leases: owner,
	})
	_, err = resumed.SubmitUserMessage(t.Context(), "resume")
	pendingWorkTestNoError(t, err)
	resumedClient.mu.Lock()
	defer resumedClient.mu.Unlock()
	if len(resumedClient.calls) != 1 {
		t.Fatalf("provider calls after resuming = %d, want one turn", len(resumedClient.calls))
	}
	for _, message := range requestMessages(resumedClient.calls[0]) {
		if message.Role == llm.RoleDeveloper && strings.Contains(messageContent(message), granted) &&
			strings.Contains(messageContent(message), queued) {
			return
		}
	}
	t.Fatal("next authorized model work did not receive the loss notice")
}

func TestConcurrentLiveSteerPendingOrderMatchesDeliveryAndStop(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var first sync.Once
			client := &hookClient{
				response: finalTextResponse("done"),
				beforeReturn: func() error {
					var err error
					first.Do(func() {
						close(started)
						<-release
						if stop {
							err = context.Canceled
						}
					})
					return err
				},
			}
			var mu sync.Mutex
			var restored []string
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
				Model: "gpt-6-sol",
				OnEvent: func(event Event) {
					if event.HumanInputInterrupted != nil {
						mu.Lock()
						for _, item := range event.HumanInputInterrupted.Items {
							restored = append(restored, item.Text)
						}
						mu.Unlock()
					}
				},
			})
			done := make(chan error, 1)
			go func() {
				_, err := engine.SubmitUserMessage(t.Context(), "start")
				done <- err
			}()
			pendingWorkTestWait(t, started, "held provider")
			const count = 64
			gate := make(chan struct{})
			results := make(chan error, count)
			for i := range count {
				go func() {
					<-gate
					_, _, accepted, err := engine.QueueUserMessageForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), fmt.Sprintf("input-%d", i), nil)
					if err == nil && !accepted {
						err = errors.New("live steer was not accepted")
					}
					results <- err
				}()
			}
			close(gate)
			for range count {
				pendingWorkTestNoError(t, <-results)
			}
			pending := pendingWorkTestSnapshot(t, engine)
			want := make([]string, 0, count)
			for _, item := range pending.Items {
				want = append(want, item.CanonicalInput)
			}
			if stop {
				stopped, err := engine.TryInterruptActiveRun()
				pendingWorkTestNoError(t, err)
				if !stopped {
					t.Fatal("Stop did not stop active execution")
				}
			}
			close(release)
			if err := <-done; err != nil && !(stop && errors.Is(err, context.Canceled)) {
				t.Fatal(err)
			}
			waitEngineLifecycleTasks(t, engine)
			var got []string
			if stop {
				mu.Lock()
				got = slices.Clone(restored)
				mu.Unlock()
			} else {
				client.mu.Lock()
				calls := slices.Clone(client.calls)
				client.mu.Unlock()
				if len(calls) != 2 {
					t.Fatalf("provider calls = %d, want initial and continuation", len(calls))
				}
				for _, message := range requestMessages(calls[1]) {
					if message.Role == llm.RoleUser && messageContent(message) != "start" {
						got = append(got, messageContent(message))
					}
				}
			}
			if len(want) != count || !slices.Equal(got, want) {
				t.Fatalf("observed order = %v\nPending Work order = %v", got, want)
			}
		})
	}
}

func TestLiveRunAdmissionUnavailableWaitRequiresAReadinessOrCompletionSignal(t *testing.T) {
	if err := (&LiveRunAdmissionUnavailable{}).Wait(context.Background(), nil); err == nil {
		t.Fatal("waiting without a readiness or completion signal succeeded")
	}

	ready := make(chan struct{})
	close(ready)
	if err := (&LiveRunAdmissionUnavailable{Ready: ready}).Wait(context.Background(), nil); err != nil {
		t.Fatalf("wait for readiness: %v", err)
	}

	executionDone := make(chan struct{})
	close(executionDone)
	if err := (&LiveRunAdmissionUnavailable{}).Wait(context.Background(), executionDone); err != nil {
		t.Fatalf("wait for execution completion: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := (&LiveRunAdmissionUnavailable{Ready: make(chan struct{})}).Wait(ctx, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("wait after cancellation = %v, want context.Canceled", err)
	}
}

func TestSteerInputRetriesAfterLiveRunStepBecomesReady(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	waitAtStart := sync.OnceFunc(func() { close(started); <-release })
	unblock := sync.OnceFunc(func() { close(release) })
	providerStarted := make(chan struct{})
	releaseProvider := make(chan struct{})
	var providerOnce sync.Once
	var providerReleaseOnce sync.Once
	client := &hookClient{
		response: finalTextResponse("done"),
		beforeReturn: func() error {
			providerOnce.Do(func() {
				close(providerStarted)
				<-releaseProvider
			})
			return nil
		},
	}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", StepLifecycle: func(_ string, snapshot RunSnapshot) error {
			if snapshot.Status == RunStatusRunning {
				waitAtStart()
			}
			return nil
		},
	})
	t.Cleanup(func() {
		unblock()
		providerReleaseOnce.Do(func() {
			close(releaseProvider)
		})
	})

	initialDone := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "initial")
		initialDone <- err
	}()
	select {
	case <-started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("initial turn did not reach Step startup")
	}

	input := plainQueuedUserInput("follow-up")
	_, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, input, func(func() (bool, error)) (bool, error) {
		return false, nil
	})
	var unavailable *LiveRunAdmissionUnavailable
	if err == nil || errors.As(err, &unavailable) {
		t.Fatalf("acceptance without a commit returned %v; want a non-retryable error", err)
	}

	_, err = engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, input, func(commit func() (bool, error)) (bool, error) {
		return commit()
	})
	if !errors.As(err, &unavailable) {
		t.Fatalf("SteerInput while Live Run was starting = %v, want unavailable admission", err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- unavailable.Wait(t.Context(), nil)
	}()
	unblock()
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("wait for Live Run readiness: %v", err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("Live Run readiness did not unblock the admission")
	}
	select {
	case <-providerStarted:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("Live Run did not reach provider execution")
	}

	queued, err := engine.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneSteer, input, func(commit func() (bool, error)) (bool, error) {
		return commit()
	})
	if err != nil {
		t.Fatalf("retry SteerInput after Live Run readiness: %v", err)
	}
	if queued.ID != input.ID {
		t.Fatalf("accepted queue item = %q, want %q", queued.ID, input.ID)
	}

	providerReleaseOnce.Do(func() {
		close(releaseProvider)
	})
	select {
	case err := <-initialDone:
		if err != nil {
			t.Fatalf("complete initial turn and accepted steer: %v", err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("accepted follow-up did not complete")
	}
	waitEngineLifecycleTasks(t, engine)
}

func TestLiveRunWaitIdleReturnsNoActive(t *testing.T) {
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})

	if _, err := eng.CaptureActiveRunResult(); !errors.Is(err, ErrNoActiveLiveRun) {
		t.Fatalf("capture idle error = %v, want ErrNoActiveLiveRun", err)
	}
}

func TestActiveSteeringObservesAcceptingRun(t *testing.T) {
	t.Parallel()
	for _, attributed := range []bool{false, true} {
		t.Run(fmt.Sprintf("agent=%t", attributed), func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var first sync.Once
			client := &hookClient{
				response: finalTextResponse("done"),
				beforeReturn: func() error {
					first.Do(func() { close(started); <-release })
					return nil
				},
			}
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
			done := make(chan error, 1)
			go func() {
				_, err := engine.SubmitUserMessage(t.Context(), "start")
				done <- err
			}()
			pendingWorkTestWait(t, started, "held provider")
			var handle *LiveRunWaitHandle
			var accepted bool
			var err error
			var message llm.Message
			var item QueuedUserMessage
			queueItemID := runtimeids.NewQueueItemID().String()
			if attributed {
				source := mustCreateTestSession(t)
				steer := NewAgentSteer(source.Identity(), "redirect")
				message = steer.Message()
				item, handle, accepted, err = engine.QueueAgentSteerForActiveRun(t.Context(), queueItemID, steer, nil)
			} else {
				message = llm.Message{Role: llm.RoleUser, Content: textutil.Value("redirect")}
				item, handle, accepted, err = engine.QueueUserMessageForActiveRun(t.Context(), queueItemID, "redirect", nil)
			}
			if err != nil || !accepted || handle == nil {
				t.Fatalf("steer: accepted=%t handle=%v err=%v", accepted, handle, err)
			}
			if item.ID != queueItemID || item.Disposition != runtimeinput.InputAdmissionPendingSteer {
				t.Fatalf("steering admission = %+v", item)
			}
			close(release)
			pendingWorkTestNoError(t, <-done)
			result, err := handle.Wait(t.Context())
			pendingWorkTestNoError(t, err)
			if result.Status != RunStatusCompleted || messageContent(result.AssistantMessage) != "done" {
				t.Fatalf("outcome = %+v", result)
			}
			client.mu.Lock()
			calls := slices.Clone(client.calls)
			client.mu.Unlock()
			if len(calls) != 2 {
				t.Fatalf("provider calls = %d", len(calls))
			}
			deliveries := 0
			for _, got := range requestMessages(calls[1]) {
				if got.Role == message.Role && messageContent(got) == messageContent(message) {
					deliveries++
				}
			}
			if deliveries != 1 {
				t.Fatalf("steering deliveries = %d", deliveries)
			}
		})
	}
}

func TestCapturedActiveRunResultSurvivesFastCompletion(t *testing.T) {
	store := mustCreateTestSession(t)
	client := &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("fast final"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}}}
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})

	var handle *LiveRunWaitHandle
	var captureErr error
	assistant, err := eng.SubmitUserMessageWithHooks(context.Background(), "fast prompt", func() {
		handle, captureErr = eng.CaptureActiveRunResult()
	}, nil)
	if err != nil {
		t.Fatalf("SubmitUserMessageWithHooks: %v", err)
	}
	if messageContent(assistant) != "fast final" {
		t.Fatalf("assistant content = %q, want fast final", messageContent(assistant))
	}
	if captureErr != nil || handle == nil {
		t.Fatalf("CaptureActiveRunResult handle=%v err=%v, want captured active run", handle, captureErr)
	}
	result, err := handle.Wait(t.Context())
	if err != nil {
		t.Fatalf("captured live wait after fast completion: %v", err)
	}
	if messageContent(result.AssistantMessage) != "fast final" {
		t.Fatalf("captured final = %q, want fast final", messageContent(result.AssistantMessage))
	}
}

func TestTryInterruptActiveRunRecoversOrphanedRunningGroup(t *testing.T) {
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("recovered"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}}}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	eng.liveRun.beginStep(&RunSnapshot{
		StepID:     "018fdd67-89ab-4cde-8123-456789abc002",
		Status:     RunStatusRunning,
		ActiveKind: ActiveKindUserTurn,
		StartedAt:  time.Now().UTC(),
	}, exclusiveStepOptions{})

	stopped, err := eng.TryInterruptActiveRun()
	if err != nil {
		t.Fatalf("TryInterruptActiveRun: %v", err)
	}
	if !stopped || eng.HasActiveLiveRunGroup() {
		t.Fatal("orphaned running group was not interrupted")
	}
	found := false
	for _, entry := range eng.ChatSnapshot().Entries {
		found = found || entry.Role == string(transcript.EntryRoleDeveloperErrorFeedback)
	}
	if !found {
		t.Fatal("runtime invariant recovery did not publish transcript diagnostics")
	}
	if _, err := eng.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatalf("recovered runtime rejected next turn: %v", err)
	}
	if eng.ActiveRun() != nil || eng.HasActiveLiveRunGroup() {
		t.Fatal("next turn did not finish after invariant recovery")
	}
}

func TestTryInterruptActiveRunPanicsForOrphanedRunningGroupInDebug(t *testing.T) {
	eng := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol", Debug: true})
	eng.liveRun.beginStep(&RunSnapshot{
		StepID: uuid.NewString(), Status: RunStatusRunning, ActiveKind: ActiveKindUserTurn, StartedAt: time.Now().UTC(),
	}, exclusiveStepOptions{})
	defer func() {
		if recover() == nil {
			t.Fatal("orphaned running group did not trip debug invariant")
		}
	}()
	_, _ = eng.TryInterruptActiveRun()
}

func TestTryInterruptActiveRunCancelsCompactionStep(t *testing.T) {
	client := &heldRuntimeCompactionClient{
		fakeCompactionClient: &fakeCompactionClient{},
		started:              make(chan struct{}),
		release:              make(chan struct{}),
	}
	finishes := make(chan Event, 2)
	eng := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol", OnEvent: func(event Event) {
		if event.Kind == EventRunStateChanged {
			finishes <- event
		}
	}})
	eng.compaction.SetManualCompactionEligible(true)
	pendingWorkTestNoError(t, requestManualCompaction(eng, t.Context(), ""))
	pendingWorkTestWait(t, client.started, "standalone compaction")
	active := eng.ActiveStepSnapshot()
	if active == nil || active.ActiveKind != ActiveKindCompaction {
		t.Fatalf("expected live compaction, got %+v", active)
	}

	stopped, err := eng.TryInterruptActiveRun()
	if err != nil {
		t.Fatalf("TryInterruptActiveRun: %v", err)
	}
	if !stopped {
		t.Fatal("compaction live stop reported idle")
	}
	waitEngineLifecycleTasks(t, eng)
	if stopped, err := eng.TryInterruptActiveRun(); stopped || err != nil {
		t.Fatalf("idle Stop = %t, %v", stopped, err)
	}
	select {
	case finish := <-finishes:
		if finish.RunState.Status != RunStatusInterrupted ||
			finish.RunState.ActiveKind != ActiveKindCompaction || finish.StepID == nil || *finish.StepID != active.StepID {
			t.Fatalf("unexpected compaction settlement: %+v", finish.RunState)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("standalone compaction Stop delivered no interrupted finish")
	}
	select {
	case event := <-finishes:
		t.Fatalf("extra run-state event: %+v", event.RunState)
	default:
	}
}

func TestStopDuringCompactionRestoresRetainedLiveRunContinuation(t *testing.T) {
	client := &heldRuntimeCompactionClient{
		fakeCompactionClient: &fakeCompactionClient{
			responses: []llm.Response{finalTextResponse("unexpected continuation")},
		},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	var mu sync.Mutex
	var restored []InterruptedHumanInput
	eng := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		OnEvent: func(event Event) {
			if event.HumanInputInterrupted != nil {
				mu.Lock()
				restored = append(restored, event.HumanInputInterrupted.Items...)
				mu.Unlock()
			}
		},
	})
	type cancellationObservation struct {
		pending runtimeinput.PendingWork
		err     error
	}
	pendingAtCancellation := make(chan cancellationObservation, 1)
	client.onCancel = func() {
		pending, err := eng.PendingWorkSnapshot()
		pendingAtCancellation <- cancellationObservation{pending: pending, err: err}
	}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- eng.stepLifecycle.Run(t.Context(), exclusiveStepOptions{
			EmitRunState: true, ActiveKind: ActiveKindUserTurn,
		}, func(context.Context, string) error {
			close(started)
			<-release
			return nil
		})
	}()
	pendingWorkTestWait(t, started, "Agent Step")
	handle, err := eng.CaptureActiveRunResult()
	pendingWorkTestNoError(t, err)
	eng.compaction.SetManualCompactionEligible(true)
	pendingWorkTestNoError(t, requestManualCompaction(eng, t.Context(), ""))
	steer, err := eng.Steer(t.Context(), "retained steer", nil)
	pendingWorkTestNoError(t, err)
	queued, err := eng.QueueUserMessage(t.Context(), "retained queue")
	pendingWorkTestNoError(t, err)
	close(release)
	pendingWorkTestNoError(t, <-done)
	pendingWorkTestWait(t, client.started, "compaction before continuation")

	stopped, err := eng.TryInterruptActiveRun()
	pendingWorkTestNoError(t, err)
	if !stopped {
		t.Fatal("Stop did not interrupt compaction")
	}
	waitEngineLifecycleTasks(t, eng)
	observed := <-pendingAtCancellation
	pendingWorkTestNoError(t, observed.err)
	for _, item := range observed.pending.Items {
		if item.ID.String() == steer.ID || item.ID.String() == queued.ID {
			t.Fatalf("compaction cancellation could release retained input: %+v", observed.pending.Items)
		}
	}
	if _, err := handle.Wait(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("retained Live Run outcome = %v, want cancellation", err)
	}
	mu.Lock()
	items := slices.Clone(restored)
	mu.Unlock()
	if len(items) != 2 || items[0].QueueItemID != steer.ID || items[1].QueueItemID != queued.ID {
		t.Fatalf("restored inputs = %+v, want retained Steer and Queue in acceptance order", items)
	}
	if pending := pendingWorkTestSnapshot(t, eng); len(pending.Items) != 0 {
		t.Fatalf("Stop left Pending Work: %+v", pending.Items)
	}
	client.mu.Lock()
	calls := len(client.calls)
	client.mu.Unlock()
	if calls != 0 {
		t.Fatalf("Stop launched continuation: provider calls = %d", calls)
	}
}

func TestStopDuringCompactionStopsRetainedGoalLoop(t *testing.T) {
	client := &goalCompactionClient{
		heldRuntimeCompactionClient: &heldRuntimeCompactionClient{
			fakeCompactionClient: &fakeCompactionClient{},
			started:              make(chan struct{}),
			release:              make(chan struct{}),
		},
		goal: newScriptedGoalLoopClient(),
	}
	eng := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	_, err := eng.SetGoal(t.Context(), "retain goal across compaction", session.GoalActorUser)
	pendingWorkTestNoError(t, err)
	pendingWorkTestNoError(t, eng.StartGoalLoop())
	client.goal.waitStarted(t, 1)
	handle, err := eng.CaptureActiveRunResult()
	pendingWorkTestNoError(t, err)
	eng.compaction.SetManualCompactionEligible(true)
	pendingWorkTestNoError(t, requestManualCompaction(eng, t.Context(), ""))
	client.goal.releaseCall(1)
	pendingWorkTestWait(t, client.started, "compaction between Goal Steps")

	stopped, err := eng.TryInterruptActiveRun()
	pendingWorkTestNoError(t, err)
	if !stopped {
		t.Fatal("Stop did not interrupt compaction")
	}
	waitGoalLoopRunning(t, eng, false)
	if goal := eng.Goal(); goal == nil || goal.Status != session.GoalStatusActive {
		t.Fatalf("Stop changed the Active Goal: %+v", goal)
	}
	if _, err := handle.Wait(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("retained Goal Live Run outcome = %v, want cancellation", err)
	}
	if calls := client.goal.callCount(); calls != 1 {
		t.Fatalf("Stop launched Goal continuation: provider calls = %d", calls)
	}
}

type goalCompactionClient struct {
	*heldRuntimeCompactionClient
	goal *scriptedGoalLoopClient
}

func (c *goalCompactionClient) Generate(ctx context.Context, request llm.Request, callbacks llm.StreamCallbacks) (llm.Response, error) {
	return c.goal.Generate(ctx, request, callbacks)
}

func TestExclusiveStepEmitRunStateControlsActiveLiveRunGroup(t *testing.T) {
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	lifecycle := eng.stepLifecycle

	for _, test := range []struct {
		name        string
		options     exclusiveStepOptions
		wantActive  bool
		waitMessage string
	}{
		{
			name:        "emit run state",
			options:     exclusiveStepOptions{EmitRunState: true, ActiveKind: ActiveKindUserTurn},
			wantActive:  true,
			waitMessage: "live run step",
		},
		{
			name:        "maintenance",
			options:     exclusiveStepOptions{EmitRunState: false, ActiveKind: ActiveKindCompaction},
			wantActive:  false,
			waitMessage: "maintenance step",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- lifecycle.Run(context.Background(), test.options, func(context.Context, string) error {
					close(started)
					<-release
					return nil
				})
			}()

			select {
			case <-started:
			case <-time.After(runtimeTestSynchronizationTimeout):
				t.Fatalf("timed out waiting for %s", test.waitMessage)
			}
			if active := eng.HasActiveLiveRunGroup(); active != test.wantActive {
				t.Fatalf("active live-run group = %t, want %t", active, test.wantActive)
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", test.waitMessage, err)
			}
			if eng.HasActiveLiveRunGroup() {
				t.Fatal("live-run group stayed active after idle completion")
			}
		})
	}
}

func TestCapturedRunWaitsIndependentlyAndRetainsTheFinalAnswer(t *testing.T) {
	store := mustCreateTestSession(t)
	modelEntered := make(chan struct{})
	releaseModel := make(chan struct{})
	client := &hookClient{
		response: llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("final answer"), Phase: textutil.Value(llm.MessagePhaseFinal)}},
		beforeReturn: func() error {
			close(modelEntered)
			<-releaseModel
			return nil
		},
	}
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	submitDone := make(chan error, 1)
	go func() {
		_, err := eng.SubmitUserMessage(context.Background(), "hello")
		submitDone <- err
	}()

	select {
	case <-modelEntered:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for model")
	}
	handle, err := eng.CaptureActiveRunResult()
	if err != nil {
		t.Fatalf("CaptureActiveRunResult: %v", err)
	}
	observer, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := handle.Wait(observer); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled observation: %v", err)
	}
	select {
	case <-handle.Done():
		t.Fatal("observer cancellation completed the execution")
	default:
	}
	close(releaseModel)
	if err := <-submitDone; err != nil {
		t.Fatalf("SubmitUserMessage: %v", err)
	}
	waited, err := handle.Wait(t.Context())
	if err != nil {
		t.Fatalf("captured live run result: %v", err)
	}
	if waited.ResultKind != LiveRunResultAssistantFinalAnswer || messageContent(waited.AssistantMessage) != "final answer" {
		t.Fatalf("wait result = %+v", waited)
	}
	again, err := handle.Wait(t.Context())
	if err != nil || again.GroupID != waited.GroupID || again.StepID != waited.StepID || !again.FinishedAt.Equal(waited.FinishedAt) || messageContent(again.AssistantMessage) != "final answer" {
		t.Fatalf("second observation = %+v, %v", again, err)
	}
}

func TestTryInterruptActiveRunCancelsActiveStepAndWaiters(t *testing.T) {
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	lifecycle := eng.stepLifecycle
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- lifecycle.Run(context.Background(), exclusiveStepOptions{EmitRunState: true, ActiveKind: ActiveKindUserTurn}, func(stepCtx context.Context, stepID string) error {
			close(started)
			<-stepCtx.Done()
			return stepCtx.Err()
		})
	}()
	select {
	case <-started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for active step")
	}
	handle, err := eng.CaptureActiveRunResult()
	if err != nil {
		t.Fatalf("CaptureActiveRunResult: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() {
		_, err := handle.Wait(t.Context())
		waitDone <- err
	}()
	stopped, err := eng.TryInterruptActiveRun()
	if err != nil || !stopped {
		t.Fatalf("TryInterruptActiveRun stopped=%t err=%v, want active stop", stopped, err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("active step error = %v, want context canceled", err)
	}
	if err := <-waitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v, want context canceled", err)
	}
}

func TestInstantStopBroadcastsRemovedHumanInputInAcceptanceOrder(t *testing.T) {
	toolCall := llm.ToolCall{
		ID:    "hold-before-interrupt",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"pwd"}`),
	}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("working", toolCall),
		finalTextResponse("must not run"),
	}}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	var (
		eventsMu sync.Mutex
		events   []Event
	)
	eng := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t, tools.HandlerRegistration{
		ID: toolspec.ToolExecCommand,
		Handler: blockingTool{
			name:    toolspec.ToolExecCommand,
			started: toolStarted,
			release: releaseTool,
		},
	}), Config{
		Model: "gpt-6-sol",
		OnEvent: func(event Event) {
			eventsMu.Lock()
			events = append(events, event)
			eventsMu.Unlock()
		},
	})

	initialDone := make(chan error, 1)
	go func() {
		_, err := eng.SubmitUserMessage(t.Context(), "start")
		initialDone <- err
	}()
	select {
	case <-toolStarted:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("preceding Agent Step did not reach its held tool")
	}

	type queuedResult struct {
		item     QueuedUserMessage
		accepted bool
		err      error
	}
	firstApplying := make(chan struct{})
	releaseFirstApplication := make(chan struct{})
	firstDone := make(chan queuedResult, 1)
	go func() {
		item, _, accepted, err := eng.QueueUserMessageForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "first", func(commit func() (bool, error)) (bool, error) {
			close(firstApplying)
			<-releaseFirstApplication
			return commit()
		})
		firstDone <- queuedResult{item: item, accepted: accepted, err: err}
	}()
	select {
	case <-firstApplying:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("first queued input did not enter acceptance during the protected Step")
	}

	close(releaseFirstApplication)
	first := <-firstDone
	if first.err != nil || !first.accepted {
		t.Fatalf("queue first input accepted=%t err=%v", first.accepted, first.err)
	}
	secondDone := make(chan queuedResult, 1)
	go func() {
		item, _, accepted, err := eng.QueueUserMessageForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "second", nil)
		secondDone <- queuedResult{item: item, accepted: accepted, err: err}
	}()
	transitionStarted := make(chan struct{})
	transitionScheduled := make(chan struct{})
	releaseTransition := make(chan struct{})
	transitionDone := make(chan error, 1)
	go func() {
		transitionDone <- eng.RunExecutionTargetTransition(t.Context(), func() { close(transitionScheduled) }, func() error {
			close(transitionStarted)
			<-releaseTransition
			return nil
		})
	}()
	second := <-secondDone
	if second.err != nil || !second.accepted {
		t.Fatalf("queue second input accepted=%t err=%v", second.accepted, second.err)
	}
	pendingWorkTestWait(t, transitionScheduled, "Worktree transition scheduling")
	close(releaseTool)
	select {
	case <-transitionStarted:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("Worktree transition did not hold the next provider boundary")
	}

	stopped, err := eng.TryInterruptActiveRun()
	if err != nil || !stopped {
		t.Fatalf("TryInterruptActiveRun stopped=%t err=%v, want active stop", stopped, err)
	}
	close(releaseTransition)
	if err := <-transitionDone; err != nil {
		t.Fatalf("Worktree transition: %v", err)
	}
	if err := <-initialDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("preceding Agent turn error = %v, want success or context cancellation", err)
	}

	eventsMu.Lock()
	defer eventsMu.Unlock()
	var interruptions []HumanInputInterruptedEvent
	for _, event := range events {
		if event.HumanInputInterrupted != nil {
			interruptions = append(interruptions, *event.HumanInputInterrupted)
		}
		if event.QueuedUserMessageStatus != nil &&
			event.QueuedUserMessageStatus.Status == QueuedUserMessageFailed &&
			(event.QueuedUserMessageStatus.QueueItemID == first.item.ID ||
				event.QueuedUserMessageStatus.QueueItemID == second.item.ID) {
			t.Fatalf("Instant Stop emitted obsolete queued-message failure: %+v", event.QueuedUserMessageStatus)
		}
	}
	if len(interruptions) != 1 {
		t.Fatalf("human-input interruption events = %+v, want one", interruptions)
	}
	items := interruptions[0].Items
	if len(items) != 2 ||
		items[0].QueueItemID != first.item.ID || items[0].Text != "first" ||
		items[1].QueueItemID != second.item.ID || items[1].Text != "second" {
		t.Fatalf("interrupted inputs = %+v, want accepted inputs in server order", items)
	}
}

func TestTryInterruptActiveRunStopsGoalWorkWithoutPausingGoal(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := eng.SetGoal(t.Context(), "interrupt ordinary goal Agent Turn", session.GoalActorUser); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := eng.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	client.waitStarted(t, 1)

	stopped, err := eng.TryInterruptActiveRun()
	if err != nil || !stopped {
		t.Fatalf("TryInterruptActiveRun stopped=%t err=%v, want active goal stop", stopped, err)
	}
	waitGoalLoopRunning(t, eng, false)
	if goal := eng.Goal(); goal == nil || goal.Status != session.GoalStatusActive {
		t.Fatalf("Stop changed the Active Goal: %+v", goal)
	}
	if got := client.callCount(); got != 1 {
		t.Fatalf("model calls after goal interrupt = %d, want 1", got)
	}
}

func TestTryInterruptActiveRunPreservesDifferentLiveGroupDuringActiveStep(t *testing.T) {
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	eng.liveRun.beginStep(&RunSnapshot{
		StepID:     uuid.NewString(),
		Status:     RunStatusRunning,
		ActiveKind: ActiveKindGoalLoop,
		StartedAt:  time.Now().UTC(),
	}, exclusiveStepOptions{})
	stale, err := eng.CaptureActiveRunResult()
	if err != nil {
		t.Fatal(err)
	}

	err = withActiveTestRun(t, eng, ActiveKindUserTurn, func(ctx context.Context, _ string) error {
		stopped, err := eng.TryInterruptActiveRun()
		if err != nil || !stopped {
			return fmt.Errorf("TryInterruptActiveRun stopped=%t err=%v, want exact active Step interrupted", stopped, err)
		}
		if !errors.Is(context.Cause(ctx), context.Canceled) {
			return errors.New("exact active Agent Turn was not canceled")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-stale.Done():
		t.Fatal("stale goal live-run group was completed by a succeeding Agent-Turn interrupt")
	default:
	}
}

func TestTryInterruptActiveRunIdleNoops(t *testing.T) {
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})

	stopped, err := eng.TryInterruptActiveRun()
	if err != nil || stopped {
		t.Fatalf("TryInterruptActiveRun idle stopped=%t err=%v, want no-op", stopped, err)
	}
}
