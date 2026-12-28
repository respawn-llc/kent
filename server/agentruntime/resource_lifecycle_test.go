package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"core/server/leases"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/runtimeids"
)

func TestInteractiveLeaseFollowUpPreservesSubmittedAnswer(t *testing.T) {
	owner := leases.New()
	t.Cleanup(owner.Close)
	store := mustCreateTestSession(t)
	id := runtimeids.SessionIDFromProto(store.Meta().SessionID)
	client := newScriptedGoalLoopClient()
	original := runtimeids.NewSessionID().String()
	followUp := runtimeids.NewSessionID().String()
	client.response = func(call int, _ llm.Request) llm.Response {
		if call == 1 {
			owner.Claim(id, "device", leases.Options{})
			return finalTextResponse(original)
		}
		if !owner.Release(id, "device", nil) {
			t.Error("follow-up could not release grant")
		}
		return finalTextResponse(followUp)
	}
	client.releaseCall(1)
	client.releaseCall(2)
	reviewer := newScriptedGoalLoopClient()
	reviewer.response = func(int, llm.Request) llm.Response { return finalTextResponse(`{"suggestions":[]}`) }
	defer reviewer.releaseCall(1)
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol", Leases: owner,
		Reviewer: ReviewerConfig{Frequency: "all", Model: "gpt-6-sol", Client: reviewer}})
	client.beforeReturn = func(call int) {
		if call == 2 && !engine.ReviewerActive() {
			t.Error("the original answer had no active review during the reminder")
		}
	}
	answer, err := engine.SubmitUserMessage(t.Context(), "work")
	if err != nil || messageContent(answer) != original || owner.Inspect("device") != nil {
		t.Fatalf("answer after follow-up = %v, want %v; err=%v", messageContent(answer), original, err)
	}
	reviewer.releaseCall(1)
	waitEngineLifecycleTasks(t, engine)
	if reviewer.callCount() != 1 {
		t.Fatalf("reviews = %d, want one", reviewer.callCount())
	}
}

func TestSteerDuringLeaseFollowUpSuppliesRunAnswer(t *testing.T) {
	owner := leases.New()
	t.Cleanup(owner.Close)
	store := mustCreateTestSession(t)
	id := runtimeids.SessionIDFromProto(store.Meta().SessionID)
	client := newScriptedGoalLoopClient()
	answer := runtimeids.NewSessionID().String()
	client.response = func(call int, _ llm.Request) llm.Response {
		switch call {
		case 1:
			owner.Claim(id, "device", leases.Options{})
		case 2:
			owner.Release(id, "device", nil)
		default:
			return finalTextResponse(answer)
		}
		return finalTextResponse(runtimeids.NewSessionID().String())
	}
	client.releaseCall(1)
	client.releaseCall(3)
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol", Leases: owner})
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "work")
		done <- err
	}()
	client.waitStarted(t, 2)
	_, handle, accepted, err := engine.QueueUserMessageForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "new request", nil)
	client.releaseCall(2)
	if err != nil || !accepted {
		t.Fatalf("steer accepted=%v err=%v", accepted, err)
	}
	result, err := handle.Wait(t.Context())
	if submitErr := <-done; submitErr != nil || err != nil || messageContent(result.AssistantMessage) != answer {
		t.Fatalf("run answer=%v want=%v submit=%v wait=%v", messageContent(result.AssistantMessage), answer, submitErr, err)
	}
}

func TestStopReleasesRetainedRunClaimsDuringMaintenance(t *testing.T) {
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	owner := leases.New()
	t.Cleanup(owner.Close)
	id := store.Identity().ID
	owner.Claim(id, "held", leases.Options{})
	owner.Claim(runtimeids.NewSessionID(), "busy", leases.Options{})
	pending := owner.Claim(id, "busy", leases.Options{Wait: new(time.Minute)}).Pending
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol", Leases: owner})
	scheduled, started, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	done := make(chan error, 1)
	var handle *LiveRunWaitHandle
	err := engine.stepLifecycle.Run(t.Context(), exclusiveStepOptions{
		EmitRunState: true, ActiveKind: ActiveKindUserTurn,
	}, func(context.Context, string) error {
		go func() {
			done <- engine.RunExecutionTargetTransition(t.Context(), func() { close(scheduled) }, func() error {
				close(started)
				<-release
				return nil
			})
		}()
		pendingWorkTestWait(t, scheduled, "workspace transition")
		var err error
		_, handle, _, err = engine.QueueUserMessageForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "continue", nil)
		return err
	})
	pendingWorkTestNoError(t, err)
	pendingWorkTestWait(t, started, "maintenance")
	persisting, allowPersistence := gate.BlockNext()
	defer allowPersistence()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if stopped, err := engine.TryInterruptActiveRun(); err != nil || !stopped {
			t.Errorf("Stop: stopped=%v err=%v", stopped, err)
		}
	}()
	pendingWorkTestWait(t, returned, "Stop admission during blocked persistence")
	if _, err := handle.Wait(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("retained Run: %v", err)
	}
	if owner.Inspect("held") != nil || len(owner.Inspect("busy").Queue) != 0 {
		t.Fatal("interrupted Run retained resource claims")
	}
	if result := <-pending; !result.Canceled {
		t.Fatalf("wait outcome: %+v", result)
	}
	unblock()
	pendingWorkTestWait(t, persisting, "claim loss persistence")
	allowPersistence()
	pendingWorkTestNoError(t, <-done)
}

func startRetainedGoalRunWithLease(t *testing.T, store *session.Store, client llm.Client) *Engine {
	t.Helper()
	owner := leases.New()
	t.Cleanup(owner.Close)
	owner.Claim(store.Identity().ID, "held", leases.Options{})
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol", Leases: owner})
	engine.goalLoopState().Start(false)
	pendingWorkTestNoError(t, engine.stepLifecycle.Run(t.Context(), exclusiveStepOptions{
		EmitRunState: true, ActiveKind: ActiveKindGoalLoop,
	}, func(context.Context, string) error { return nil }))
	return engine
}

func TestRetainedStopNoticeSurvivesImmediateRuntimeClose(t *testing.T) {
	store := mustCreateFileTestSession(t)
	engine := startRetainedGoalRunWithLease(t, store, &fakeClient{})
	if stopped, err := engine.TryInterruptActiveRun(); err != nil || !stopped {
		t.Fatalf("Stop: stopped=%v err=%v", stopped, err)
	}
	engine.finishGoalLoop()
	pendingWorkTestNoError(t, engine.Close())
	client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
	resumed := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	_, err := resumed.SubmitUserMessage(t.Context(), "continue")
	pendingWorkTestNoError(t, err)
	for _, msg := range requestMessages(client.calls[0]) {
		if msg.Role == llm.RoleDeveloper && msg.MessageType != nil && *msg.MessageType == llm.MessageTypeErrorFeedback {
			return
		}
	}
	t.Fatal("next model request missed the resource loss notice")
}

func TestRetainedStopPublicationHandsOffBackgroundCompletion(t *testing.T) {
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
	engine := startRetainedGoalRunWithLease(t, store, client)
	persisting, allowPersistence := gate.BlockNext()
	defer allowPersistence()
	if stopped, err := engine.TryInterruptActiveRun(); err != nil || !stopped {
		t.Fatalf("Stop: stopped=%v err=%v", stopped, err)
	}
	pendingWorkTestWait(t, persisting, "claim loss persistence")
	engine.finishGoalLoop()
	done := make(chan error, 1)
	go func() {
		done <- engine.RunBackgroundShellContinuation(t.Context(), BackgroundShellEvent{
			Type: BackgroundShellEventCompleted, ID: "shell", State: "completed",
		})
	}()
	allowPersistence()
	pendingWorkTestNoError(t, <-done)
	waitEngineLifecycleTasks(t, engine)
	if len(client.calls) != 1 {
		t.Fatalf("background provider calls = %d, want one", len(client.calls))
	}
}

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
