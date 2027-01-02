package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"core/server/leases"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestHeadlessUserStepMustSucceedBeforeGoalWorkStarts(t *testing.T) {
	store := mustCreateTestSession(t)
	client := newScriptedGoalLoopClient()
	client.releaseCall(1)
	client.response = func(int, llm.Request) llm.Response { return finalTextResponse("answer") }
	var engine *Engine
	failure := errors.New("step publication failed")
	engine = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		StepLifecycle: func(_ string, step RunSnapshot) error {
			if step.ActiveKind == ActiveKindUserTurn && step.Status == RunStatusCompleted {
				if !engine.GoalLoopContinuationEnforced() {
					t.Error("user Step accepted without Goal admission")
				}
				if engine.GoalLoopRunning() {
					t.Error("Goal work started before successful publication")
				}
				return failure
			}
			return nil
		},
	})
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "work", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatal(err)
	}
	err := engine.SubmitHeadlessPrompt(t.Context(), "continue", nil, nil)
	if !errors.Is(err, failure) || engine.GoalLoopRunning() || engine.GoalLoopContinuationEnforced() {
		t.Fatalf("failed Step: err=%v goal running=%v", err, engine.GoalLoopRunning())
	}
}

func TestExplicitGoalStartSurvivesUserStepPublicationFailure(t *testing.T) {
	for _, action := range []string{"resume", "replace"} {
		t.Run(action, func(t *testing.T) {
			store := mustCreateTestSession(t)
			client := newScriptedGoalLoopClient()
			client.releaseCall(1)
			client.releaseCall(2)
			var engine *Engine
			failure := errors.New("step publication failed")
			engine = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
				Model: "gpt-6-sol", EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
				StepLifecycle: func(_ string, step RunSnapshot) error {
					if step.ActiveKind != ActiveKindUserTurn || step.Status != RunStatusCompleted {
						return nil
					}
					var err error
					if action == "resume" {
						if _, err = engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime); err == nil {
							_, err = engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser}, GoalStartOrContinue)
						}
					} else {
						_, err = engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "replacement", Actor: session.GoalActorUser}, GoalStartOrContinue)
					}
					if err != nil {
						t.Error(err)
					}
					return failure
				},
			})
			client.beforeReturn = func(call int) {
				if call == 2 {
					mustQueueAgentGoalCompletion(engine)
				}
			}
			if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "work", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Fatal(err)
			}
			if err := engine.SubmitHeadlessPrompt(t.Context(), "continue", nil, nil); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			waitEngineLifecycleTasks(t, engine)
			if client.callCount() != 2 || engine.Goal().Status != session.GoalStatusComplete {
				t.Fatalf("calls=%d goal=%+v", client.callCount(), engine.Goal())
			}
		})
	}
}

func TestUserStepDuringStoppedGoalHandoff(t *testing.T) {
	for _, finish := range []string{"before publication", "after publication", "pause", "clear"} {
		t.Run(finish, func(t *testing.T) {
			store := mustCreateTestSession(t)
			client := newScriptedGoalLoopClient()
			var engine *Engine
			engine = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
				Model: "gpt-6-sol", EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
				StepLifecycle: func(_ string, step RunSnapshot) error {
					if finish == "before publication" && step.ActiveKind == ActiveKindUserTurn && step.Status == RunStatusCompleted {
						engine.finishGoalLoop()
					}
					return nil
				},
			})
			if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "work", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Fatal(err)
			}
			// Hold the prior runner at its deferred cleanup after Stop released its Step.
			loop := engine.goalLoop
			loop.Start(false)
			loop.Stop()
			client.beforeReturn = func(call int) {
				if call == 2 {
					mustQueueAgentGoalCompletion(engine)
				}
			}
			done := make(chan error, 1)
			go func() { done <- engine.SubmitHeadlessPrompt(t.Context(), "continue", nil, nil) }()
			client.waitStarted(t, 1)
			handle, err := engine.CaptureActiveRunResult()
			if err != nil {
				t.Fatal(err)
			}
			client.releaseCall(1)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if finish == "pause" || finish == "clear" {
				if finish == "pause" {
					_, err = engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime)
				} else {
					_, err = engine.ApplyGoal(t.Context(), CurrentGoalClear{Actor: session.GoalActorUser}, GoalPreserveRuntime)
				}
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-handle.Done():
				default:
					t.Error("inactive Goal held the Run open")
				}
				engine.finishGoalLoop()
				waitEngineLifecycleTasks(t, engine)
				if client.callCount() != 1 {
					t.Fatalf("provider calls = %d, want only the user turn", client.callCount())
				}
				return
			}
			if finish == "after publication" {
				engine.finishGoalLoop()
			}
			if err := client.waitStartedOrRunFinished(t.Context(), 2, handle); err != nil {
				t.Fatal(err)
			}
			client.releaseCall(2)
			if result, err := handle.Wait(t.Context()); err != nil || result.Status != RunStatusCompleted {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestHeadlessPauseAtCommitPreservesExplicitContinuation(t *testing.T) {
	t.Run("before warning", func(t *testing.T) { testGoalAtCommit(t, 1, session.GoalStatusPaused) })
	t.Run("after warning", func(t *testing.T) { testGoalAtCommit(t, 2, session.GoalStatusPaused) })
}

func TestHeadlessGoalSetAtCommitPreservesExplicitContinuation(t *testing.T) {
	t.Run("before warning", func(t *testing.T) { testGoalAtCommit(t, 1, session.GoalStatusActive) })
	t.Run("after warning", func(t *testing.T) { testGoalAtCommit(t, 2, session.GoalStatusActive) })
}

func testGoalAtCommit(t *testing.T, continuingCall int, status session.GoalStatus) {
	store := mustCreateTestSession(t)
	owner := leases.New()
	t.Cleanup(owner.Close)
	owner.Claim(store.Identity(), "held", leases.Options{})
	client := newScriptedGoalLoopClient()
	for call := 1; call <= 3; call++ {
		client.releaseCall(call)
	}
	events := &liveRunEventCollector{}
	var engine *Engine
	var progress []string
	setGoal := func() {
		if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "work", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Error(err)
		}
	}
	enabled := []toolspec.ID{toolspec.ToolAskQuestion}
	if status == session.GoalStatusActive {
		enabled = []toolspec.ID{toolspec.ToolExecCommand}
	}
	engine = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", Leases: owner, EnabledTools: enabled,
		OnEvent: func(event Event) {
			events.accept(event)
			if event.Kind == EventAssistantMessage && client.callCount() == continuingCall {
				if status == session.GoalStatusActive {
					setGoal()
				} else if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: status, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
					t.Error(err)
				}
			}
			if event.Kind == EventRunResponseAccepted || event.Kind == EventAssistantMessage && !event.RunProgressDeferred {
				progress = append(progress, messageContent(event.Message))
			}
		},
	})
	client.response = func(call int, _ llm.Request) llm.Response {
		if owner.Inspect("held") == nil {
			t.Errorf("lease cleared before call %d", call)
		}
		switch call {
		case continuingCall:
			response := commentaryResponse("continuing")
			if status == session.GoalStatusPaused {
				setGoal()
				response = finalTextResponse("continuing")
			}
			response.EndTurn = new(false)
			return response
		case 3:
			return finalTextResponse("retry")
		default:
			return finalTextResponse("first finish")
		}
	}
	err := engine.SubmitHeadlessPrompt(t.Context(), "continue", nil, nil)
	if status == session.GoalStatusActive {
		// The next model request must validate the newly active Goal.
		if !errors.Is(err, ErrGoalRequiresAskQuestion) || events.single(t).Status != RunStatusFailed ||
			client.callCount() != continuingCall || len(progress) != 1 || progress[0] != "continuing" {
			t.Fatalf("calls=%d progress=%v lease=%v err=%v", client.callCount(), progress, owner.Inspect("held"), err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	result := events.single(t)
	if client.callCount() != 3 || messageContent(result.AssistantMessage) != "retry" || owner.Inspect("held") != nil ||
		len(progress) != 2 || progress[0] != "continuing" || progress[1] != "retry" {
		t.Fatalf("calls=%d answer=%q progress=%v lease=%v", client.callCount(), messageContent(result.AssistantMessage), progress, owner.Inspect("held"))
	}
}

func TestPauseBeforeHeadlessUserCompletionRefusesProgress(t *testing.T) {
	store := mustCreateTestSession(t)
	owner := leases.New()
	t.Cleanup(owner.Close)
	owner.Claim(store.Identity(), "held", leases.Options{})
	client := newScriptedGoalLoopClient()
	client.releaseCall(1)
	client.releaseCall(2)
	var progress int
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", Leases: owner, EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(event Event) {
			if event.Kind == EventRunResponseAccepted {
				progress++
			}
		},
	})
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "work", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatal(err)
	}
	client.response = func(call int, _ llm.Request) llm.Response {
		if call == 1 {
			if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Error(err)
			}
			return finalTextResponse("candidate")
		}
		return finalTextResponse("")
	}
	if err := engine.SubmitHeadlessPrompt(t.Context(), "continue", nil, nil); err != nil {
		t.Fatal(err)
	}
	if progress != 0 || client.callCount() != 2 || owner.Inspect("held") != nil {
		t.Fatalf("progress=%d calls=%d claims=%v", progress, client.callCount(), owner.Inspect("held"))
	}
}

func TestStopBeforeHeadlessStepPublicationDiscardsGoalContinuation(t *testing.T) {
	t.Run("before decision", func(t *testing.T) { testStopAtResponse(t, EventAssistantMessage, finalTextResponse("answer")) })
	t.Run("after decision", func(t *testing.T) { testStopAtResponse(t, EventRunResponseAccepted, finalTextResponse("answer")) })
}

func TestHeadlessStopKeepsCommittedProgress(t *testing.T) {
	for _, response := range []llm.Response{commentaryResponse("checking"), finalTextResponse("checking")} {
		response.EndTurn = new(false)
		testStopAtResponse(t, EventAssistantMessage, response)
	}
}

func testStopAtResponse(t *testing.T, stopAt EventKind, response llm.Response) {
	store := mustCreateTestSession(t)
	owner := leases.New()
	t.Cleanup(owner.Close)
	owner.Claim(store.Identity(), "held", leases.Options{})
	client := newScriptedGoalLoopClient()
	client.releaseCall(1)
	client.response = func(int, llm.Request) llm.Response { return response }
	continuing := response.EndTurn != nil && !*response.EndTurn
	var progress int
	var engine *Engine
	stopDone := make(chan bool, 1)
	var terminal RunStatus
	engine = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", Leases: owner, EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(event Event) {
			if event.RunState != nil && event.RunState.ActiveKind == ActiveKindUserTurn && event.RunState.Status != RunStatusRunning {
				terminal = event.RunState.Status
			}
			if event.Kind == stopAt {
				if !event.RunProgressDeferred && messageContent(event.Message) == messageContent(response.Assistant) {
					progress++
				}
				handle, err := engine.CaptureActiveRunResult()
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					stopped, err := engine.TryInterruptActiveRun()
					if err != nil {
						t.Error(err)
					}
					stopDone <- stopped
				}()
				<-handle.Done()
			}
		},
	})
	if !continuing {
		if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "work", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatal(err)
		}
	}
	err := engine.SubmitHeadlessPrompt(t.Context(), "continue", nil, nil)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	stopped := <-stopDone
	waitEngineLifecycleTasks(t, engine)
	if continuing && progress != 1 {
		t.Fatalf("committed progress delivered %d times", progress)
	}
	if terminal != RunStatusInterrupted {
		t.Fatalf("Step status after Stop = %v", terminal)
	}
	if !stopped || client.callCount() != 1 || engine.GoalLoopRunning() || owner.Inspect("held") != nil {
		t.Fatalf("stopped=%v calls=%d running=%v claims=%v", stopped, client.callCount(), engine.GoalLoopRunning(), owner.Inspect("held"))
	}
}

func TestHeadlessRunLeaseEscapeSelectsLatestCandidateAcrossGoalSteps(t *testing.T) {
	t.Run("terminal response refused in the Goal Step", func(t *testing.T) {
		testHeadlessGoalLeaseEscape(t, false)
	})
	t.Run("Goal hold drops after an accepted Step", func(t *testing.T) {
		testHeadlessGoalLeaseEscape(t, true)
	})
}

func testHeadlessGoalLeaseEscape(t *testing.T, deferred bool) {
	store := mustCreateTestSession(t)
	leasesOwner := leases.New()
	t.Cleanup(leasesOwner.Close)
	id := runtimeids.SessionIDFromProto(store.Meta().SessionID)
	other := runtimeids.NewSessionID()
	wait := time.Minute
	if leasesOwner.Claim(runtimeids.SessionIdentity{ID: id}, "held", leases.Options{}).Grant == nil ||
		leasesOwner.Claim(runtimeids.SessionIdentity{ID: other}, "queued", leases.Options{}).Grant == nil {
		t.Fatal("could not acquire test leases")
	}
	pending := leasesOwner.Claim(runtimeids.SessionIdentity{ID: id}, "queued", leases.Options{Wait: &wait}).Pending
	if pending == nil {
		t.Fatal("could not queue test claim")
	}
	events := &liveRunEventCollector{}
	client := newScriptedGoalLoopClient()
	var eng *Engine
	pause := func() error {
		_, err := eng.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime)
		return err
	}
	var goalStepEnding bool
	eng = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol", Leases: leasesOwner,
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(event Event) {
			events.accept(event)
			if !deferred {
				return
			}
			if event.RunState != nil && event.RunState.ActiveKind == ActiveKindGoalLoop &&
				event.RunState.Status == RunStatusCompleted {
				goalStepEnding = true
			}
			// Runtime activity publication follows completion and retaining the
			// Run on the Goal hold, while the Goal runner is still unwinding.
			if goalStepEnding && event.Kind == EventRuntimeActivityChanged {
				goalStepEnding = false
				if err := pause(); err != nil {
					t.Error(err)
				}
			}
		},
	})
	client.beforeReturn = func(call int) {
		if !deferred && call == 3 {
			if err := pause(); err != nil {
				t.Error(err)
			}
		}
	}
	blankCall, firstWarning := 4, 4
	if deferred {
		blankCall, firstWarning = 3, 3
	}
	client.response = func(call int, req llm.Request) llm.Response {
		warnings := 0
		for _, message := range requestMessages(req) {
			if message.Role == llm.RoleDeveloper && message.MessageType != nil &&
				*message.MessageType == llm.MessageTypeErrorFeedback {
				warnings++
			}
		}
		if want := max(0, call-firstWarning+1); warnings != want {
			t.Errorf("request %d contained %d finish warnings, want %d", call, warnings, want)
		}
		if call >= blankCall {
			return finalTextResponse("")
		}
		return finalTextResponse(fmt.Sprintf("reply %d", call))
	}
	if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- eng.SubmitHeadlessPrompt(t.Context(), "continue", nil, nil)
	}()
	client.waitStarted(t, 1)
	handle, err := eng.CaptureActiveRunResult()
	if err != nil {
		t.Fatal(err)
	}
	client.releaseCall(1)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for call := 2; call <= blankCall; call++ {
		if err := client.waitStartedOrRunFinished(t.Context(), call, handle); err != nil {
			t.Fatalf("provider call %d: %v", call, err)
		}
		client.releaseCall(call)
	}
	want := fmt.Sprintf("reply %d", blankCall-1)
	result, err := handle.Wait(t.Context())
	if err != nil || result.Status != RunStatusCompleted || messageContent(result.AssistantMessage) != want ||
		result.RetryProvenance == nil {
		t.Fatalf("Run result = %+v, %v", result, err)
	}
	waitEngineLifecycleTasks(t, eng)
	if result.Cleanup == nil || len(result.Cleanup.Released) != 1 || result.Cleanup.Released[0] != "held" ||
		len(result.Cleanup.Canceled) != 1 || result.Cleanup.Canceled[0] != "queued" {
		t.Fatalf("Run cleanup = %+v", result.Cleanup)
	}
	if event := events.single(t); event.GroupID != result.GroupID || messageContent(event.AssistantMessage) != want {
		t.Fatalf("observed Run result = %+v", event)
	}
	if view := leasesOwner.Inspect("queued"); leasesOwner.Inspect("held") != nil || view == nil ||
		len(view.Holders) != 1 || view.Holders[0].Session.ID != other {
		t.Fatal("empty exit did not clear only the completing Session's claims")
	}
	select {
	case result := <-pending:
		if !result.Canceled {
			t.Fatalf("pending claim after empty exit = %+v, want canceled", result)
		}
	default:
		t.Fatal("empty exit did not cancel the Session's pending claim")
	}
}

func TestHeadlessRunLeaseRefusesFinalDuringUnacceptedSteer(t *testing.T) {
	t.Run("nonblank candidate", func(t *testing.T) {
		testHeadlessRunLeaseRefusesFinalDuringUnacceptedSteer(t, "candidate offered during Steer admission")
	})
	t.Run("no candidate", func(t *testing.T) {
		testHeadlessRunLeaseRefusesFinalDuringUnacceptedSteer(t, "")
	})
}

func testHeadlessRunLeaseRefusesFinalDuringUnacceptedSteer(t *testing.T, candidate string) {
	store := mustCreateTestSession(t)
	owner := leases.New()
	t.Cleanup(owner.Close)
	if owner.Claim(store.Identity(), "held", leases.Options{}).Grant == nil {
		t.Fatal("could not acquire test lease")
	}
	client := newScriptedGoalLoopClient()
	client.response = func(call int, _ llm.Request) llm.Response {
		if call == 1 {
			return finalTextResponse(candidate)
		}
		return finalTextResponse("")
	}
	events := &liveRunEventCollector{}
	progress := make(chan struct{}, 1)
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", Leases: owner,
		OnEvent: func(event Event) {
			events.accept(event)
			if event.Kind == EventRunResponseAccepted {
				progress <- struct{}{}
			}
		},
	})
	done := make(chan error, 1)
	go func() {
		done <- eng.SubmitHeadlessPrompt(t.Context(), "finish silently", nil, nil)
	}()
	client.waitStarted(t, 1)
	handle, err := eng.CaptureActiveRunResult()
	if err != nil {
		t.Fatal(err)
	}
	admitting, decline := make(chan struct{}), make(chan struct{})
	declineSteer := sync.OnceFunc(func() { close(decline) })
	defer declineSteer()
	steerDone := make(chan error, 1)
	go func() {
		_, err := eng.QueueSteerForActiveRun(t.Context(), runtimeids.NewQueueItemID().String(), "possible continuation", nil, QueueInputOwner{}, func(func() (bool, error)) (bool, error) {
			close(admitting)
			<-decline
			return false, nil
		})
		steerDone <- err
	}()
	pendingWorkTestWait(t, admitting, "Steer admission")
	secondRequest := make(chan error, 1)
	go func() { secondRequest <- client.waitStartedOrRunFinished(t.Context(), 2, handle) }()
	client.releaseCall(1)
	select {
	case err := <-done:
		t.Fatalf("blocked final finished its Step during unaccepted Steer admission: %v", err)
	case err := <-secondRequest:
		if err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-progress:
		t.Fatal("blocked final was sent as accepted progress")
	default:
	}
	declineSteer()
	if err := <-steerDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("declined Steer error = %v, want canceled", err)
	}
	client.releaseCall(2)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	result, err := handle.Wait(t.Context())
	if result.Status != RunStatusCompleted {
		t.Fatalf("Run result = %+v, %v", result, err)
	}
	if candidate == "" {
		if !errors.Is(err, ErrLiveRunNoFinalAnswer) || result.ResultKind != LiveRunResultNoFinalAnswer {
			t.Fatalf("empty Run result = %+v, %v", result, err)
		}
	} else if err != nil || result.ResultKind != LiveRunResultAssistantFinalAnswer || result.RetryProvenance == nil ||
		messageContent(result.AssistantMessage) != candidate {
		t.Fatalf("Run result with saved candidate = %+v, %v", result, err)
	}
	waitEngineLifecycleTasks(t, eng)
	if event := events.single(t); event.GroupID != result.GroupID || event.ResultKind != result.ResultKind {
		t.Fatalf("observed Run result = %+v", event)
	}
	if owner.Inspect("held") != nil {
		t.Fatal("empty exit left the Session's grant held")
	}
}

func TestEnginePublishesLiveRunTerminalFactsThroughSubmitSeam(t *testing.T) {
	t.Parallel()
	t.Run("completed final answer", func(t *testing.T) {
		store := mustCreateTestSession(t)
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{finalTextResponse("done")}}, tools.NewRegistry(), Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})

		if _, err := eng.SubmitUserMessage(t.Context(), "finish"); err != nil {
			t.Fatalf("SubmitUserMessage: %v", err)
		}
		result := events.single(t)
		if result.Status != RunStatusCompleted ||
			result.ResultKind != LiveRunResultAssistantFinalAnswer ||
			messageContent(result.AssistantMessage) != "done" {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("runtime failure", func(t *testing.T) {
		store := mustCreateTestSession(t)
		failure := errors.Join(llm.ErrInvalidRequest, errors.New("provider failed"))
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, &fakeClient{errors: []error{failure}}, tools.NewRegistry(), Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})

		if _, err := eng.SubmitUserMessage(t.Context(), "fail"); !errors.Is(err, failure) {
			t.Fatalf("SubmitUserMessage error = %v, want %v", err, failure)
		}
		result := events.single(t)
		if result.Status != RunStatusFailed ||
			!errors.Is(result.Error, failure) {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("completed blank final", func(t *testing.T) {
		store := mustCreateTestSession(t)
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Phase:   textutil.Value(llm.MessagePhaseFinal),
				Content: textutil.Value(""),
			},
			Usage: llm.Usage{WindowTokens: 200_000},
		}}}, tools.NewRegistry(), Config{
			Model:        "gpt-6-sol",
			OnEvent:      events.accept,
			EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		})

		message, err := eng.SubmitUserMessage(t.Context(), "finish silently")
		if err != nil {
			t.Fatalf("SubmitUserMessage: %v", err)
		}
		if message.Content != nil {
			t.Fatalf("blank final content = %#v, want absent", message.Content)
		}
		result := events.single(t)
		if result.Status != RunStatusCompleted ||
			result.ResultKind != LiveRunResultNoFinalAnswer ||
			result.NoFinalReason != LiveRunNoFinalAnswerReasonUnknown {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("active goal remains in the same run after the first reply", func(t *testing.T) {
		store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
		events := &liveRunEventCollector{}
		client := newScriptedGoalLoopClient()
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model:        "gpt-6-sol",
			OnEvent:      events.accept,
			EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		})
		client.beforeReturn = func(call int) {
			if call == 2 {
				mustQueueAgentGoalCompletion(eng)
			}
		}
		if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(t.Context(), "continue")
			done <- err
		}()
		client.waitStarted(t, 1)
		first, err := eng.CaptureActiveRunResult()
		if err != nil {
			t.Fatal(err)
		}
		client.releaseCall(1)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		client.waitStarted(t, 2)
		duringGoal, err := eng.CaptureActiveRunResult()
		if err != nil {
			t.Fatal(err)
		}
		if got := events.count(); got != 0 {
			t.Fatalf("Run finished while Goal work was executing: %d terminal events", got)
		}
		client.releaseCall(2)
		waitEngineLifecycleTasks(t, eng)
		result := events.single(t)
		if result.Status != RunStatusCompleted || result.ResultKind != LiveRunResultAssistantFinalAnswer || messageContent(result.AssistantMessage) != "reply 1" {
			t.Fatalf("result = %+v", result)
		}
		for _, observer := range []*LiveRunWaitHandle{first, duringGoal} {
			waited, err := observer.Wait(t.Context())
			if err != nil || waited.GroupID != result.GroupID || waited.StepID != result.StepID || messageContent(waited.AssistantMessage) != "reply 1" {
				t.Fatalf("Goal continuation observation = %+v, %v", waited, err)
			}
		}
	})

	t.Run("a Goal saved mid-turn cannot erase a completed reply", func(t *testing.T) {
		store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
		events := &liveRunEventCollector{}
		client := newScriptedGoalLoopClient()
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model: "gpt-6-sol", OnEvent: events.accept,
			EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
		})
		done := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(t.Context(), "continue")
			done <- err
		}()
		client.waitStarted(t, 1)
		if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "ship the feature", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatal(err)
		}
		client.releaseCall(1)
		if err := <-done; err != nil {
			t.Fatalf("completed reply returned an error: %v", err)
		}
		result := events.single(t)
		if result.Status != RunStatusCompleted || result.ResultKind != LiveRunResultAssistantFinalAnswer || result.Error != nil {
			t.Fatalf("completed reply result = %+v", result)
		}
		if got := client.callCount(); got != 1 {
			t.Fatalf("provider calls = %d, want only the user turn", got)
		}
		if !slices.ContainsFunc(eng.ChatSnapshot().Entries, func(entry ChatEntry) bool {
			return entry.Role == string(transcript.EntryRoleDeveloperErrorFeedback)
		}) {
			t.Fatal("Goal admission failure did not appear in the transcript")
		}
	})

	t.Run("interruption is excluded", func(t *testing.T) {
		store := mustCreateTestSession(t)
		started := make(chan struct{})
		client := &interruptibleLiveRunClient{started: started}
		events := &liveRunEventCollector{}
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})
		done := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(context.Background(), "interrupt")
			done <- err
		}()
		<-started
		stopped, err := eng.TryInterruptActiveRun()
		if err != nil || !stopped {
			t.Fatalf("TryInterruptActiveRun stopped=%t err=%v", stopped, err)
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("SubmitUserMessage error = %v, want context canceled", err)
		}
		if got := events.count(); got != 0 {
			t.Fatalf("interruption published live-run terminal facts: %+v", events.snapshot())
		}
	})

	t.Run("non-error no-final shell run is excluded", func(t *testing.T) {
		store := mustCreateTestSession(t)
		events := &liveRunEventCollector{}
		eng := mustNewExecTestEngine(t, store, &fakeClient{}, Config{
			Model:   "gpt-6-sol",
			OnEvent: events.accept,
		})
		if err := executeTestShell(t.Context(), eng, "pwd"); err != nil {
			t.Fatalf("SubmitUserShellCommand: %v", err)
		}
		if got := events.count(); got != 0 {
			t.Fatalf("shell run published %d live-run terminal facts", got)
		}
	})

	t.Run("terminal callback does not hold waiters", func(t *testing.T) {
		store := mustCreateTestSession(t)
		client := &fakeClient{responses: []llm.Response{
			finalTextResponse("first"),
		}}
		endedStarted := make(chan struct{}, 1)
		releaseEnded := make(chan struct{})
		callbackStarted := make(chan struct{})
		releaseCallback := make(chan struct{})
		var terminalCallbacks int
		var callbackMu sync.Mutex
		eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
			Model: "gpt-6-sol",
			StepLifecycle: func(_ string, snapshot RunSnapshot) error {
				if snapshot.Status != RunStatusRunning {
					endedStarted <- struct{}{}
					<-releaseEnded
				}
				return nil
			},
			OnEvent: func(event Event) {
				if event.Kind != EventLiveRunFinished {
					return
				}
				callbackMu.Lock()
				terminalCallbacks++
				index := terminalCallbacks
				callbackMu.Unlock()
				if index == 1 {
					close(callbackStarted)
					<-releaseCallback
				}
			},
		})

		firstDone := make(chan error, 1)
		go func() {
			_, err := eng.SubmitUserMessage(context.Background(), "first")
			firstDone <- err
		}()
		<-endedStarted
		waitHandle, err := eng.CaptureActiveRunResult()
		if err != nil {
			t.Fatalf("capture active live-run waiter: %v", err)
		}
		waitDone := make(chan error, 1)
		go func() {
			_, err := waitHandle.Wait(t.Context())
			waitDone <- err
		}()
		close(releaseEnded)
		<-callbackStarted
		if err := <-waitDone; err != nil {
			t.Fatalf("live-run waiter: %v", err)
		}
		close(releaseCallback)
		if err := <-firstDone; err != nil {
			t.Fatalf("first SubmitUserMessage: %v", err)
		}
		waitEngineLifecycleTasks(t, eng)
	})
}

type liveRunEventCollector struct {
	mu      sync.Mutex
	results []LiveRunResult
}

func (c *liveRunEventCollector) accept(event Event) {
	if event.Kind != EventLiveRunFinished || event.LiveRunResult == nil {
		return
	}
	c.mu.Lock()
	c.results = append(c.results, *event.LiveRunResult)
	c.mu.Unlock()
}

func (c *liveRunEventCollector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.results)
}

func (c *liveRunEventCollector) snapshot() []LiveRunResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]LiveRunResult(nil), c.results...)
}

func (c *liveRunEventCollector) single(t *testing.T) LiveRunResult {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.results) != 1 {
		t.Fatalf("live-run terminal facts = %d, want 1", len(c.results))
	}
	return c.results[0]
}

type interruptibleLiveRunClient struct {
	started chan<- struct{}
}

func (c *interruptibleLiveRunClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	close(c.started)
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func (*interruptibleLiveRunClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{
		ProviderID:           "openai",
		SupportsResponsesAPI: true,
		IsOpenAIFirstParty:   true,
	}, nil
}
