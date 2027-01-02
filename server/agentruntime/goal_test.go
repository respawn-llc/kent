package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"

	"core/prompts"
	"core/server/leases"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestFirstGoalSetOccupiesStartupGoalSlot(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte("Follow the project instructions."), 0o600); err != nil {
		t.Fatal(err)
	}
	store := mustCreateNamedTestSession(t, "workspace-goal", workspace)
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "finish the project", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatal(err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	request, err := PrepareInspectionRequest(t.Context(), engine, true)
	if err != nil {
		t.Fatal(err)
	}
	goalIndex, agentsIndex, environmentIndex := -1, -1, -1
	goalCount := 0
	for index, message := range llm.MessagesFromItems(request.Items) {
		if message.MessageType == nil {
			continue
		}
		switch *message.MessageType {
		case llm.MessageTypeGoal:
			goalCount++
			goalIndex = index
		case llm.MessageTypeActiveGoalContinuation:
			t.Fatal("first Goal set also included a Goal continuation reminder")
		case llm.MessageTypeAgentsMD:
			agentsIndex = index
		case llm.MessageTypeEnvironment:
			environmentIndex = index
		}
	}
	if goalCount != 1 || agentsIndex < 0 || !(agentsIndex < goalIndex && goalIndex < environmentIndex) {
		t.Fatalf("startup ordering: agents=%d, goal=%d, environment=%d, Goal notices=%d", agentsIndex, goalIndex, environmentIndex, goalCount)
	}
}

func TestGoalSetEmitsCommittedGoalFeedbackEvent(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	events := make([]Event, 0, 1)
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		OnEvent: func(evt Event) {
			events = append(events, evt)
		},
	})

	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}

	events = goalFeedbackEvents(events)
	if len(events) != 2 {
		t.Fatalf("events len = %d, want 2: %+v", len(events), events)
	}
	evt := events[0]
	if evt.Kind != EventConversationUpdated || !evt.CommittedTranscriptChanged {
		t.Fatalf("event = %+v, want committed conversation update", evt)
	}
	if facts := TranscriptCommittedRowFactsFromEvent(evt); len(facts) != 1 || facts[0].Notice == nil || facts[0].Notice.MessageType != llm.MessageTypeGoal {
		t.Fatalf("expected one committed goal notice, got %+v", facts)
	}
	statusEvt := events[1]
	if statusEvt.Kind != EventGoalStatusUpdated || statusEvt.GoalStatus == nil {
		t.Fatalf("status event = %+v, want goal status update", statusEvt)
	}
	if statusEvt.GoalStatus.State == nil || statusEvt.GoalStatus.State.Objective != "ship goal mode" || statusEvt.GoalStatus.State.Status != session.GoalStatusActive {
		t.Fatalf("status payload = %+v, want active goal", statusEvt.GoalStatus)
	}
}

func TestCommittedGoalReminderSurvivesCallerCancellation(t *testing.T) {
	engine := mustNewExecTestEngine(t, mustCreateTestSession(t), &fakeClient{}, Config{Model: "gpt-6-sol"})
	if err := engine.pauseRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("pause Runtime FIFO: %v", err)
	}
	caller, cancel := context.WithCancel(t.Context())
	result, err := engine.ApplyGoal(caller, CurrentGoalSet{Objective: "accepted after disconnect", Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err != nil || result.Disposition != GoalCommandApplied {
		t.Fatalf("SetGoal = %+v, %v", result, err)
	}
	cancel()
	if goal := engine.Goal(); goal == nil || goal.ID != result.ID {
		t.Fatalf("Goal not persisted before protected Runtime boundary: %+v", goal)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain accepted Goal mutation: %v", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Objective != "accepted after disconnect" {
		t.Fatalf("accepted Goal after Runtime boundary = %+v", goal)
	}
}

func TestExactGoalWriteCanBeInterruptedAtAcceptance(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	var engine *Engine
	var stopped bool
	var stopErr error
	engine = mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools:         []toolspec.ID{toolspec.ToolAskQuestion},
		CurrentNodeExecution: &workflowruntime.CurrentNodeExecutionConfig{ScopeID: runtimeids.NewExecutionScopeID()},
		RuntimeWriteAccepted: func() {
			stopped, stopErr = engine.TryInterruptActiveRun()
		},
	})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()
	result, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalSet{Objective: "active goal", Actor: session.GoalActorAgent})
	if err != nil || result.Disposition != GoalCommandApplied || !stopped || stopErr != nil {
		t.Fatalf("Goal commit = %v, %v; Stop = %v, %v", result.Disposition, err, stopped, stopErr)
	}
}

func TestAgentGoalPersistsBeforeReminderDrainsAfterToolCompletion(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools:         []toolspec.ID{toolspec.ToolAskQuestion},
		CurrentNodeExecution: &workflowruntime.CurrentNodeExecutionConfig{ScopeID: runtimeids.NewExecutionScopeID()},
	})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()
	result, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalSet{Objective: "queued goal", Actor: session.GoalActorAgent})
	if err != nil || result.Disposition != GoalCommandApplied {
		t.Fatalf("ApplyGoalForStep = %+v, %v", result, err)
	}
	if g := engine.Goal(); g == nil || g.ID != result.ID {
		t.Fatalf("goal not persisted before drain: %+v", g)
	}
	assistant := llm.Message{
		Role:  llm.RoleAssistant,
		Phase: textutil.Value(llm.MessagePhaseCommentary),
		ToolCalls: []llm.ToolCall{{
			ID:   "call-shell",
			Name: string(toolspec.ToolExecCommand),
		}},
	}
	if err := seedMessages(engine, &stepID, steeringMessageEventNone, assistant); err != nil {
		t.Fatalf("append assistant tool call: %v", err)
	}
	call := assistant.ToolCalls[0]
	recordResultGroupTestCallStart(t, engine, stepID, call)
	toolResult := tools.Result{
		CallID:  "call-shell",
		Name:    toolspec.ToolExecCommand,
		Output:  json.RawMessage(`{"output":"ok","exit_code":0,"truncated":false}`),
		Summary: textutil.Value("ok"),
	}
	if err := reportAndFlushSingleResult(t, engine, stepID, call, toolResult); err != nil {
		t.Fatalf("append tool completion: %v", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain goal mutations: %v", err)
	}

	if g := engine.Goal(); g == nil || g.Objective != "queued goal" || g.Status != session.GoalStatusActive {
		t.Fatalf("goal after drain = %+v, want active 'queued goal'", g)
	}
	messages := engine.transcriptState.SnapshotMessages()
	assistantIdx, toolIdx, goalIdx := -1, -1, -1
	for idx, msg := range messages {
		if msg.Role == llm.RoleAssistant && len(msg.ToolCalls) == 1 && msg.ToolCalls[0].ID == "call-shell" {
			assistantIdx = idx
		}
		if msg.Role == llm.RoleTool && msg.ToolCallID != nil && *msg.ToolCallID == "call-shell" {
			toolIdx = idx
		}
		if msg.Role == llm.RoleDeveloper && msg.MessageType != nil && *msg.MessageType == llm.MessageTypeGoal {
			goalIdx = idx
		}
	}
	if assistantIdx < 0 || toolIdx < 0 || goalIdx < 0 {
		t.Fatalf("message indexes assistant/tool/goal = %d/%d/%d, messages=%+v", assistantIdx, toolIdx, goalIdx, messages)
	}
	if !(assistantIdx < toolIdx && toolIdx < goalIdx) {
		t.Fatalf("message order assistant/tool/goal = %d/%d/%d, want tool result before goal mutation", assistantIdx, toolIdx, goalIdx)
	}
}

func TestQueuedAgentShellGoalCompleteSeesQueuedSet(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()

	if _, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalSet{Objective: "queued goal", Actor: session.GoalActorAgent}); err != nil {
		t.Fatal(err)
	}
	accepted, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorAgent})
	if err != nil || accepted.Disposition != GoalCommandApplied {
		t.Fatalf("ApplyGoalForStep = %+v, %v", accepted, err)
	}
	if accepted.Objective != "queued goal" || accepted.Status != session.GoalStatusComplete {
		t.Fatalf("accepted completion = %+v, want completed 'queued goal'", accepted)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain goal mutations: %v", err)
	}
	if g := engine.Goal(); g == nil || g.Objective != "queued goal" || g.Status != session.GoalStatusComplete {
		t.Fatalf("goal after drain = %+v, want completed 'queued goal'", g)
	}
}

func TestQueuedAgentShellGoalSetRejectsPendingActiveGoal(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()

	if _, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalSet{Objective: "first goal", Actor: session.GoalActorAgent}); err != nil {
		t.Fatal(err)
	}
	var blocked session.GoalAgentOverwriteBlockedError
	if _, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalSet{Objective: "second goal", Actor: session.GoalActorAgent}); !errors.As(err, &blocked) {
		t.Fatalf("second set = %v, want overwrite blocked", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain goal mutations: %v", err)
	}
	if g := engine.Goal(); g == nil || g.Objective != "first goal" || g.Status != session.GoalStatusActive {
		t.Fatalf("goal after drain = %+v, want active first goal", g)
	}
}

func TestAgentShellGoalSetForEndedStepIsRejected(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	endedStepID, endPrevious := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	endPrevious()
	_, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()

	if _, err := engine.ApplyGoalForStep(goalStepIdentity(endedStepID), CurrentGoalSet{Objective: "stale background goal", Actor: session.GoalActorAgent}); !errors.Is(err, ErrAgentGoalStepInactive) {
		t.Fatalf("ApplyGoalForStep = %v, want inactive originating step", err)
	}
	if g := engine.Goal(); g != nil {
		t.Fatalf("stale background shell mutated goal: %+v", g)
	}
}

func TestUserGoalPersistsDuringActiveStep(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()

	accepted, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalSet{Objective: "queued user goal", Actor: session.GoalActorUser})
	if err != nil || accepted.Disposition != GoalCommandApplied {
		t.Fatalf("ApplyGoalForStep = %+v, %v", accepted, err)
	}
	if accepted.Objective != "queued user goal" || accepted.Status != session.GoalStatusActive {
		t.Fatalf("accepted goal = %+v, want active queued user goal", accepted)
	}
	if g := engine.Goal(); g == nil || g.ID != accepted.ID {
		t.Fatalf("goal not persisted before drain: %+v", g)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain goal mutations: %v", err)
	}
	if g := engine.Goal(); g == nil || g.Objective != "queued user goal" || g.Status != session.GoalStatusActive {
		t.Fatalf("goal after drain = %+v, want active queued user goal", g)
	}
}

func TestQueuedActiveGoalResumeKeepsGoalActive(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "queued resume goal", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	accepted, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser})
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Status != session.GoalStatusActive {
		t.Fatalf("accepted status = %q, want active", accepted.Status)
	}
	if !engine.GoalLoopRunning() {
		t.Fatal("accepted goal continuation must remain owned before reminder delivery")
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain goal mutations: %v", err)
	}
	if !engine.GoalLoopRunning() {
		t.Fatal("expected queued active resume to schedule goal loop restart")
	}
}

func TestGoalMutationDuringClosingActiveStepReturnsBusy(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer finish()
	engine.stepLifecycle.closeActiveStepQueueAndTakeRuntimeAbort(stepID)

	if _, err := engine.ApplyGoalForStep(goalStepIdentity(stepID), CurrentGoalSet{Objective: "late goal", Actor: session.GoalActorUser}); !errors.Is(err, ErrAgentBusy) {
		t.Fatalf("ApplyGoalForStep = %v, want busy", err)
	}
	if g := engine.Goal(); g != nil {
		t.Fatalf("goal applied while active-step queue is closing: %+v", g)
	}
}

func TestGoalMutationsEmitGoalStatusEventsAfterFeedback(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	events := make([]Event, 0, 10)
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(evt Event) {
			events = append(events, evt)
		},
	})

	set, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertGoalFeedbackThenStatusEvent(t, events, 0, set.GoalState, false)

	paused, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("pause goal: %v", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertGoalFeedbackThenStatusEvent(t, events, 2, paused.GoalState, false)

	active, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("resume goal: %v", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertGoalFeedbackThenStatusEvent(t, events, 4, active.GoalState, false)

	complete, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorAgent}, GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("complete goal: %v", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertGoalFeedbackThenStatusEvent(t, events, 6, complete.GoalState, false)

	cleared, err := engine.ApplyGoal(t.Context(), CurrentGoalClear{Actor: session.GoalActorUser}, GoalPreserveRuntime)
	if err != nil {
		t.Fatalf("clear goal: %v", err)
	}
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertGoalFeedbackThenStatusEvent(t, events, 8, cleared.GoalState, true)
}

func TestGoalPersistenceAndReminderAdmissionHaveTheSameOrder(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	events := make([]Event, 0, 4)
	var eventsMu sync.Mutex
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		OnEvent: func(evt Event) {
			eventsMu.Lock()
			defer eventsMu.Unlock()
			events = append(events, evt)
		},
	})

	engine.outputMutationMu.Lock()
	outputLocked := true
	defer func() {
		if outputLocked {
			engine.outputMutationMu.Unlock()
		}
	}()
	firstDone := make(chan error, 1)
	go func() {
		_, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "first goal", Actor: session.GoalActorUser}, GoalPreserveRuntime)
		firstDone <- err
	}()
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if goal := store.Meta().Goal; goal == nil || goal.Objective != "first goal" {
		t.Fatalf("first mutation did not persist while feedback was blocked: %+v", goal)
	}

	secondDone := make(chan error, 1)
	go func() {
		_, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "second goal", Actor: session.GoalActorUser}, GoalPreserveRuntime)
		secondDone <- err
	}()
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if goal := store.Meta().Goal; goal == nil || goal.Objective != "second goal" {
		t.Fatalf("second mutation did not persist while feedback was blocked: %+v", goal)
	}
	eventsMu.Lock()
	if len(events) != 0 {
		t.Fatalf("events emitted while output boundary was blocked: %+v", events)
	}
	eventsMu.Unlock()

	engine.outputMutationMu.Unlock()
	outputLocked = false
	if err := engine.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatal(err)
	}

	eventsMu.Lock()
	gotEvents := goalFeedbackEvents(events)
	eventsMu.Unlock()
	if len(gotEvents) != 4 {
		t.Fatalf("events len = %d, want 4: %+v", len(gotEvents), gotEvents)
	}
	assertGoalStatusEventObjective(t, gotEvents, 0, "first goal")
	assertGoalStatusEventObjective(t, gotEvents, 2, "second goal")
}

func assertGoalStatusEventObjective(t *testing.T, events []Event, start int, objective string) {
	t.Helper()
	if events[start].Kind != EventConversationUpdated || !events[start].CommittedTranscriptChanged {
		t.Fatalf("event[%d] = %+v, want committed feedback", start, events[start])
	}
	status := events[start+1]
	if status.Kind != EventGoalStatusUpdated || status.GoalStatus == nil || status.GoalStatus.State == nil || status.GoalStatus.State.Objective != objective {
		t.Fatalf("event[%d] = %+v, want goal status objective %q", start+1, status, objective)
	}
}

func assertGoalFeedbackThenStatusEvent(t *testing.T, events []Event, start int, goal session.GoalState, cleared bool) {
	t.Helper()
	events = goalFeedbackEvents(events)
	if len(events) < start+2 {
		t.Fatalf("events len = %d, want at least %d: %+v", len(events), start+2, events)
	}
	feedback := events[start]
	if feedback.Kind != EventConversationUpdated || !feedback.CommittedTranscriptChanged {
		t.Fatalf("event[%d] = %+v, want committed goal feedback", start, feedback)
	}
	status := events[start+1]
	if status.Kind != EventGoalStatusUpdated || status.GoalStatus == nil {
		t.Fatalf("event[%d] = %+v, want goal status event", start+1, status)
	}
	if (status.GoalStatus.State == nil) != cleared {
		t.Fatalf("cleared = %t, want %t", (status.GoalStatus.State == nil), cleared)
	}
	if cleared {
		return
	}
	if status.GoalStatus.State.ID != goal.ID || status.GoalStatus.State.Objective != goal.Objective || status.GoalStatus.State.Status != goal.Status {
		t.Fatalf("goal status state = %+v, want %+v", status.GoalStatus.State, goal)
	}
}

func goalFeedbackEvents(events []Event) []Event {
	var feedback []Event
	for _, event := range events {
		if event.Kind == EventGoalStatusUpdated {
			feedback = append(feedback, event)
			continue
		}
		for _, entry := range TranscriptCommittedRowFactsFromEvent(event) {
			if entry.Notice != nil && entry.Notice.MessageType == llm.MessageTypeGoal {
				feedback = append(feedback, event)
				break
			}
		}
	}
	return feedback
}

func TestActiveGoalRequiresAskQuestionToolVisibilityBeforeModelTurn(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolExecCommand}})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	_, err := runStepLoopInActiveTestRun(t, t.Context(), engine)
	if !errors.Is(err, ErrGoalRequiresAskQuestion) {
		t.Fatalf("runStepLoop error = %v, want ErrGoalRequiresAskQuestion", err)
	}
	assertModelCallCount(t, client, 0)
}

func TestWorkflowActiveGoalRequiresAskQuestionToolVisibilityBeforeModelTurn(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools:         []toolspec.ID{toolspec.ToolExecCommand},
		CurrentNodeExecution: &workflowruntime.CurrentNodeExecutionConfig{ScopeID: runtimeids.NewExecutionScopeID()},
	})
	engine.SetQuestionsEnabled(false)
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship workflow goal", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	if err := engine.requireAskQuestionWhenGoalActive(); !errors.Is(err, ErrGoalRequiresAskQuestion) {
		t.Fatalf("workflow active goal preflight error = %v, want ErrGoalRequiresAskQuestion", err)
	}
}

func TestActiveGoalAllowsModelTurnWithAskQuestionEnabled(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	if _, err := runStepLoopInActiveTestRun(t, t.Context(), engine); err != nil {
		t.Fatalf("runStepLoop: %v", err)
	}
	assertModelCallCount(t, client, 1)
}

func TestActiveGoalAllowsModelTurnWithQuestionsDisabledWhenAskQuestionToolVisible(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	engine.SetQuestionsEnabled(false)
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	if _, err := runStepLoopInActiveTestRun(t, t.Context(), engine); err != nil {
		t.Fatalf("runStepLoop with questions disabled: %v", err)
	}
	assertModelCallCount(t, client, 1)
}

func TestGoalResumeRequiresAskQuestionToolVisibilityAtEngineBoundary(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
	})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("pause goal: %v", err)
	}

	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser}, GoalPreserveRuntime); !errors.Is(err, ErrGoalRequiresAskQuestion) {
		t.Fatalf("resume goal error = %v, want ErrGoalRequiresAskQuestion", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusPaused {
		t.Fatalf("goal after failed resume = %+v, want paused", goal)
	}
}

func TestGoalResumeAllowsQuestionsDisabledWhenAskQuestionToolVisible(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("pause goal: %v", err)
	}
	engine.SetQuestionsEnabled(false)

	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("resume goal with questions disabled: %v", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusActive {
		t.Fatalf("goal after resume = %+v, want active", goal)
	}
}

func TestCanceledScheduledGoalDoesNotStartModelAfterStepAdmission(t *testing.T) {
	client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
	var engine *Engine
	engine = mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(event Event) {
			if event.RunState != nil && event.RunState.ActiveKind == ActiveKindGoalLoop && event.RunState.Status == RunStatusRunning {
				engine.CancelScheduledModelWork()
			}
		},
	})
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "continue working", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatal(err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatal(err)
	}
	if err := engine.WaitForGoalLoop(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertModelCallCount(t, client, 0)
}

func TestGoalTurnAppendsNudgePromptAndRunsModel(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	engine.goalLoop.Start(false)
	if _, err := engine.runGoalTurn(t.Context(), true); err != nil {
		t.Fatalf("runGoalTurn: %v", err)
	}
	assertModelCallCount(t, client, 1)
	events, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	messages := goalDeveloperMessages(t, events)
	if len(messages) < 2 {
		t.Fatalf("goal developer messages len = %d, want at least 2", len(messages))
	}
	if got := messageContent(messages[1]); got != prompts.RenderGoalNudgePrompt("ship goal mode", "active") {
		t.Fatalf("nudge prompt = %q", got)
	}
	if got := messages[1].CompactContent; clientui.GoalNudgeCompactLabel == "" || got == nil || *got != clientui.GoalNudgeCompactLabel {
		t.Fatalf("nudge compact content = %v, want non-empty shared label %q", got, clientui.GoalNudgeCompactLabel)
	}
}

func TestGoalBlankFinalUsesRegularContinuationNudge(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := &fakeClient{responses: []llm.Response{
		finalTextResponse(""),
		finalTextResponse("working"),
	}}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	engine.goalLoop.Start(false)
	msg, err := engine.runGoalTurn(t.Context(), true)
	if err != nil {
		t.Fatalf("runGoalTurn: %v", err)
	}
	if messageContent(msg) != "" {
		t.Fatalf("first assistant content = %q, want blank", messageContent(msg))
	}
	msg, err = engine.runGoalTurn(t.Context(), true)
	if err != nil {
		t.Fatalf("runGoalTurn continuation: %v", err)
	}
	if messageContent(msg) != "working" {
		t.Fatalf("assistant content = %q, want working", messageContent(msg))
	}
	assertModelCallCount(t, client, 2)
	secondReq := requestMessages(client.calls[1])
	foundNudge := false
	for _, reqMsg := range secondReq {
		if reqMsg.Role == llm.RoleDeveloper && messageContent(reqMsg) == prompts.RenderGoalNudgePrompt("ship goal mode", "active") {
			if reqMsg.MessageType == nil || *reqMsg.MessageType != llm.MessageTypeGoal {
				t.Fatalf("goal nudge message type = %v, want goal", reqMsg.MessageType)
			}
			foundNudge = true
		}
	}
	if !foundNudge {
		t.Fatalf("expected regular goal nudge in second request, got %+v", secondReq)
	}

	events, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	messages := goalDeveloperMessages(t, events)
	if len(messages) != 3 {
		t.Fatalf("goal developer messages len = %d, want set plus two regular nudges: %+v", len(messages), messages)
	}
}

func TestGoalDeveloperMessageVisibleInOngoingWithDetailPrompt(t *testing.T) {
	msg := llm.Message{
		Role:           llm.RoleDeveloper,
		MessageType:    textutil.Value(llm.MessageTypeGoal),
		Content:        textutil.Value(prompts.RenderGoalNudgePrompt("ship goal mode", "active")),
		CompactContent: textutil.Value(clientui.GoalNudgeCompactLabel),
	}

	entries := VisibleChatEntriesFromMessage(msg)
	if len(entries) != 1 {
		t.Fatalf("entries len = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Role != string(transcript.EntryRoleGoalFeedback) {
		t.Fatalf("goal role = %q, want %q", entry.Role, transcript.EntryRoleGoalFeedback)
	}
	if entry.Visibility != transcript.EntryVisibilityOngoing {
		t.Fatalf("goal visibility = %q, want ongoing", entry.Visibility)
	}
	if entry.Text != messageContent(msg) {
		t.Fatalf("goal detail text = %q, want full prompt", entry.Text)
	}
	if msg.CompactContent == nil || entry.CondensedText != *msg.CompactContent {
		t.Fatalf("goal condensed text = %q, want compact", entry.CondensedText)
	}
}
func TestSurfaceRunError(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})

	t.Run("ignores benign terminations", func(t *testing.T) {
		for _, benign := range []error{nil, context.Canceled, ErrAgentBusy, ErrEngineClosed} {
			engine.surfaceRunError(benign)
		}

		snapshot := engine.ChatSnapshot()
		for _, entry := range snapshot.Entries {
			if entry.Role == string(transcript.EntryRoleDeveloperErrorFeedback) {
				t.Fatalf("benign termination surfaced an error entry: %+v", entry)
			}
		}
		if snapshot.StreamingError != "" {
			t.Fatalf("benign termination set a streaming error banner: %q", snapshot.StreamingError)
		}
	})

	t.Run("persists operator feedback", func(t *testing.T) {
		if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}

		runErr := errors.New("provider down")
		engine.surfaceRunError(runErr)

		snapshot := engine.ChatSnapshot()
		found := false
		for _, entry := range snapshot.Entries {
			if entry.Role == string(transcript.EntryRoleDeveloperErrorFeedback) && entry.Text == runErr.Error() {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected surfaced run error entry, got %+v", snapshot.Entries)
		}
		if snapshot.StreamingError == "" {
			t.Fatal("expected streaming error banner to be set")
		}
	})

	t.Run("prefers user-facing message for stall", func(t *testing.T) {
		engine.surfaceRunError(fmt.Errorf("model generation failed after retries: %w", llm.ErrModelStreamStalled))

		snapshot := engine.ChatSnapshot()
		want := llm.UserFacingError(llm.ErrModelStreamStalled)
		if want == "" {
			t.Fatal("expected stall sentinel to have a user-facing message")
		}
		for _, entry := range snapshot.Entries {
			if entry.Role == string(transcript.EntryRoleDeveloperErrorFeedback) && entry.Text == want {
				return
			}
		}
		t.Fatalf("expected user-facing stall message entry, got %+v", snapshot.Entries)
	})
}

func TestGoalLoopStopsAfterPauseOrClearDuringActiveTurn(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Engine) error
	}{
		{
			name: "pause",
			mutate: func(engine *Engine) error {
				_, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime)
				return err
			},
		},
		{
			name: "clear",
			mutate: func(engine *Engine) error {
				_, err := engine.ApplyGoal(t.Context(), CurrentGoalClear{Actor: session.GoalActorUser}, GoalPreserveRuntime)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
			client := newScriptedGoalLoopClient()
			engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
			if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Fatalf("SetGoal: %v", err)
			}
			if err := engine.StartGoalLoop(); err != nil {
				t.Fatalf("StartGoalLoop: %v", err)
			}
			client.waitStarted(t, 1)

			if err := tt.mutate(engine); err != nil {
				t.Fatalf("mutate goal: %v", err)
			}
			client.releaseCall(1)
			waitGoalLoopRunning(t, engine, false)
			waitEngineLifecycleTasks(t, engine)
			if engine.HasActiveLiveRunGroup() {
				t.Fatal("Goal loop retained its Live Run after stopping")
			}
			if got := client.callCount(); got != 1 {
				t.Fatalf("model calls = %d, want 1", got)
			}
		})
	}
}

func TestGoalPausedOrClearedBeforeModelPreservesLease(t *testing.T) {
	for _, action := range []string{"pause", "clear"} {
		t.Run(action, func(t *testing.T) {
			store := mustCreateTestSession(t)
			owner := leases.New()
			t.Cleanup(owner.Close)
			if owner.Claim(store.Identity(), "held", leases.Options{}).Grant == nil {
				t.Fatal("could not acquire test lease")
			}
			client := &fakeClient{}
			events := &liveRunEventCollector{}
			var engine *Engine
			engine = mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
				Leases: owner, EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}, OnEvent: events.accept,
				StepLifecycle: func(_ string, snapshot RunSnapshot) error {
					if snapshot.ActiveKind != ActiveKindGoalLoop || snapshot.Status != RunStatusRunning {
						return nil
					}
					if action == "clear" {
						_, err := engine.ApplyGoal(t.Context(), CurrentGoalClear{Actor: session.GoalActorUser}, GoalPreserveRuntime)
						return err
					}
					_, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime)
					return err
				},
			})
			if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "continue working", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
				t.Fatal(err)
			}
			if err := engine.StartGoalLoop(); err != nil {
				t.Fatal(err)
			}
			waitEngineLifecycleTasks(t, engine)
			assertModelCallCount(t, client, 0)
			if result := events.single(t); result.Status != RunStatusCompleted || result.Error != nil {
				t.Fatalf("skipped Goal Step outcome = %+v", result)
			}
			if view := owner.Inspect("held"); view == nil || len(view.Holders) != 1 || view.Holders[0].Session.ID != store.Identity().ID {
				t.Fatalf("lease after Goal %s = %+v", action, view)
			}
		})
	}
}

func TestGoalLoopKeepsLiveRunActiveAcrossAutoContinuingTurns(t *testing.T) {
	synctest.Test(t, testGoalLoopKeepsLiveRunActiveAcrossAutoContinuingTurns)
}

func testGoalLoopKeepsLiveRunActiveAcrossAutoContinuingTurns(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	client.beforeReturn = func(call int) {
		if call == 2 {
			mustQueueAgentGoalCompletion(engine)
		}
	}
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	client.waitStarted(t, 1)
	if !engine.HasActiveLiveRunGroup() {
		t.Fatal("Goal turn has no active Live Run")
	}

	handle, err := engine.CaptureActiveRunResult()
	if err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() {
		_, err := handle.Wait(t.Context())
		waitDone <- err
	}()

	client.releaseCall(1)
	client.waitStarted(t, 2)
	assertWaitStillBlocked(t, waitDone)
	if !engine.HasActiveLiveRunGroup() {
		t.Fatal("Goal continuation lost its active Live Run")
	}

	client.releaseCall(2)
	waitGoalLoopRunning(t, engine, false)
	if err := <-waitDone; !errors.Is(err, ErrLiveRunNoFinalAnswer) {
		t.Fatalf("Goal wait error = %v, want %v", err, ErrLiveRunNoFinalAnswer)
	}
	if engine.HasActiveLiveRunGroup() {
		t.Fatal("completed Goal loop retained its Live Run")
	}
}

func TestGoalLoopInterruptSuspendsUntilResumeRestarts(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	client.beforeReturn = func(call int) {
		if call == 2 {
			mustQueueAgentGoalCompletion(engine)
		}
	}
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	client.waitStarted(t, 1)

	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	waitGoalLoopRunning(t, engine, false)
	if got := client.callCount(); got != 1 {
		t.Fatalf("model calls after interrupt = %d, want 1", got)
	}

	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("resume goal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop after resume: %v", err)
	}
	client.waitStarted(t, 2)
	client.releaseCall(2)
	waitGoalLoopRunning(t, engine, false)
	if got := client.callCount(); got != 2 {
		t.Fatalf("model calls after resume = %d, want 2", got)
	}
}

func TestStoppedGoalContinuesAfterSuccessfulUserTurn(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	client.beforeReturn = func(call int) {
		if call == 3 {
			mustQueueAgentGoalCompletion(engine)
		}
	}
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatal(err)
	}
	client.waitStarted(t, 1)
	if err := engine.Interrupt(); err != nil {
		t.Fatal(err)
	}
	waitGoalLoopRunning(t, engine, false)

	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(context.Background(), "continue")
		done <- err
	}()
	client.waitStarted(t, 2)
	client.releaseCall(2)
	if err := <-done; err != nil {
		t.Fatalf("SubmitUserMessage: %v", err)
	}
	client.waitStarted(t, 3)
	client.releaseCall(3)
	waitGoalLoopRunning(t, engine, false)
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusComplete {
		t.Fatalf("Goal did not complete after its continuation: %+v", goal)
	}
}

func TestInterruptedUserTurnDoesNotStartActiveGoal(t *testing.T) {
	synctest.Test(t, testInterruptedUserTurnDoesNotStartActiveGoal)
}

func testInterruptedUserTurnDoesNotStartActiveGoal(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(context.Background(), "continue")
		done <- err
	}()
	client.waitStarted(t, 1)
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("SubmitUserMessage err = %v, want context canceled", err)
	}
	client.assertNotStarted(t, 2)
}

func TestGoalLoopResumeDuringInterruptedTurnDoesNotLaunchDuplicateLoop(t *testing.T) {
	synctest.Test(t, testGoalLoopResumeDuringInterruptedTurnDoesNotLaunchDuplicateLoop)
}

func testGoalLoopResumeDuringInterruptedTurnDoesNotLaunchDuplicateLoop(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	client.ignoreCancelUntilRelease = true
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	t.Cleanup(func() {
		client.releaseCall(1)
		client.releaseCall(2)
	})
	client.beforeReturn = func(call int) {
		if call == 2 {
			mustQueueAgentGoalCompletion(engine)
		}
	}
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	client.waitStarted(t, 1)

	if err := engine.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser}, GoalStartOrContinue); err != nil {
		t.Fatal(err)
	}
	client.assertNotStarted(t, 2)

	client.releaseCall(1)
	client.waitStarted(t, 2)
	client.releaseCall(2)
	waitGoalLoopRunning(t, engine, false)
	if got := client.callCount(); got != 2 {
		t.Fatalf("model calls after resumed interrupted turn = %d, want 2", got)
	}
}

func TestGoalResumeWhileInterruptIsPublishingSchedulesRestart(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	client.ignoreCancelUntilRelease = true
	publicationStarted, releasePublication := make(chan struct{}), make(chan struct{})
	releaseInterrupt := sync.OnceFunc(func() { close(releasePublication) })
	defer releaseInterrupt()
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(event Event) {
			if event.Kind == EventConversationUpdated && event.CommittedTranscriptChanged &&
				textutil.EqualOptional(event.Message.MessageType, textutil.Value(llm.MessageTypeInterruption)) {
				close(publicationStarted)
				<-releasePublication
			}
		},
	})
	client.beforeReturn = func(call int) {
		if call == 2 {
			mustQueueAgentGoalCompletion(engine)
		}
	}
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	client.waitStarted(t, 1)

	released := map[int]bool{}
	releaseCall := func(call int) {
		if released[call] {
			return
		}
		released[call] = true
		client.releaseCall(call)
	}
	defer releaseCall(2)
	defer releaseCall(1)

	interruptDone := make(chan error, 1)
	go func() {
		interruptDone <- engine.Interrupt()
	}()
	pendingWorkTestWait(t, publicationStarted, "committed interruption publication")
	if engine.GoalLoopContinuationEnforced() {
		t.Fatal("Goal continuation remained enforced during interrupt publication")
	}

	accepted, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusActive, Actor: session.GoalActorUser}, GoalStartOrContinue)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Status != session.GoalStatusActive {
		t.Fatalf("accepted status = %q, want active", accepted.Status)
	}

	releaseInterrupt()
	if err := <-interruptDone; err != nil {
		t.Fatalf("Interrupt: %v", err)
	}

	releaseCall(1)
	client.waitStarted(t, 2)
	events, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	messages := goalDeveloperMessages(t, events)
	if len(messages) != 2 {
		t.Fatalf("goal developer messages after interrupt race resume = %d, want set+resume", len(messages))
	}
	releaseCall(2)
	waitGoalLoopRunning(t, engine, false)
	if got := client.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want one interrupted call and one resumed call", got)
	}
}

func TestGoalLoopRetriesWhenExclusiveStepIsBusy(t *testing.T) {
	synctest.Test(t, testGoalLoopRetriesWhenExclusiveStepIsBusy)
}

func testGoalLoopRetriesWhenExclusiveStepIsBusy(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	_, finish := holdActiveTestRun(t, engine, ActiveKindRuntimeMaintenance)
	defer finish()
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	synctest.Wait()
	if !engine.GoalLoopRunning() || client.callCount() != 0 {
		t.Fatal("goal loop did not wait for the busy Step")
	}
	finish()
	client.waitStarted(t, 1)
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorAgent}, GoalPreserveRuntime); err != nil {
		t.Fatalf("complete Goal after protected Step: %v", err)
	}
	client.releaseCall(1)
	waitGoalLoopRunning(t, engine, false)
	if got := client.callCount(); got != 1 {
		t.Fatalf("model calls = %d, want 1", got)
	}
	for _, entry := range engine.ChatSnapshot().Entries {
		if entry.Role == string(transcript.EntryRoleDeveloperErrorFeedback) {
			t.Fatalf("did not expect busy retry to persist goal-loop error, entries=%+v", engine.ChatSnapshot().Entries)
		}
	}
}

func TestManualCompactionSubmittedDuringGoalTurnRunsBeforeNextGoalTurn(t *testing.T) {
	synctest.Test(t, testManualCompactionSubmittedDuringGoalTurnRunsBeforeNextGoalTurn)
}

func testManualCompactionSubmittedDuringGoalTurnRunsBeforeNextGoalTurn(t *testing.T) {
	store := mustCreateNamedTestSession(t, "workspace-x", "/tmp/workspace-x")
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	var eventsMu sync.Mutex
	var events []Event
	engine.cfg.OnEvent = func(event Event) {
		eventsMu.Lock()
		events = append(events, event)
		eventsMu.Unlock()
	}
	client.beforeReturn = func(call int) {
		if call == 3 {
			mustQueueAgentGoalCompletion(engine)
		}
	}
	if _, err := engine.ApplyGoal(context.Background(), CurrentGoalSet{Objective: "ship goal mode", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("StartGoalLoop: %v", err)
	}
	client.waitStarted(t, 1)

	compactDone := make(chan error, 2)
	go func() { compactDone <- requestManualCompaction(engine, context.Background(), "preserve active goal") }()
	go func() { compactDone <- requestManualCompaction(engine, context.Background(), "duplicate request") }()
	synctest.Wait()
	client.releaseCall(1)

	client.waitStarted(t, 2)
	if active := engine.ActiveRun(); active == nil || active.ActiveKind != ActiveKindCompaction {
		t.Fatalf("second model request active run = %+v, want compaction before the next goal turn", active)
	}
	client.releaseCall(2)
	first, second := <-compactDone, <-compactDone
	if first != nil || second != nil {
		t.Fatalf("duplicate compact scheduling errors = (%v, %v), want both accepted", first, second)
	}

	client.waitStarted(t, 3)
	client.releaseCall(3)
	waitGoalLoopRunning(t, engine, false)
	waitEngineLifecycleTasks(t, engine)
	if got := engine.CompactionCount(); got != 1 {
		t.Fatalf("compaction count = %d, want 1", got)
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	completed, failed := 0, 0
	for _, event := range events {
		switch event.Kind {
		case EventCompactionCompleted:
			completed++
		case EventCompactionFailed:
			failed++
		}
	}
	if completed != 1 || failed != 0 {
		t.Fatalf("compaction completion/failure events = %d/%d, want 1/0", completed, failed)
	}
}

func TestNewDoesNotRestartPersistedActiveGoalLoop(t *testing.T) {
	store := mustCreateNamedFileTestSession(t, "workspace-x", "/tmp/workspace-x")
	if _, _, err := store.SetGoal("ship goal mode", session.GoalActorUser); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	reopenedStore := mustOpenFileTestSession(t, store.Dir())
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, reopenedStore, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	defer func() { _ = engine.Close() }()
	waitGoalLoopRunning(t, engine, false)
	if got := client.callCount(); got != 0 {
		t.Fatalf("model calls after reopen = %d, want 0", got)
	}
	events, err := collectTestEventRecords(reopenedStore)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if messages := goalDeveloperMessages(t, events); len(messages) != 0 {
		t.Fatalf("reopened session appended goal messages: %+v", messages)
	}
}

func TestNewOpensPersistedActiveGoalWhenAskQuestionDisabled(t *testing.T) {
	store := mustCreateNamedFileTestSession(t, "workspace-x", "/tmp/workspace-x")
	if _, _, err := store.SetGoal("ship goal mode", session.GoalActorUser); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	reopenedStore := mustOpenFileTestSession(t, store.Dir())
	client := newScriptedGoalLoopClient()
	engine := mustNewTestEngine(t, reopenedStore, client, newTestToolRegistry(t), Config{EnabledTools: []toolspec.ID{toolspec.ToolExecCommand}})
	defer func() { _ = engine.Close() }()

	goal := engine.Goal()
	if goal == nil || goal.Status != session.GoalStatusActive || goal.Objective != "ship goal mode" {
		t.Fatalf("goal after reopen = %+v", goal)
	}
	waitGoalLoopRunning(t, engine, false)
	if got := client.callCount(); got != 0 {
		t.Fatalf("model calls = %d, want 0", got)
	}
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalStatus{Status: session.GoalStatusPaused, Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("pause goal after soft reopen: %v", err)
	}
	if goal := engine.Goal(); goal == nil || goal.Status != session.GoalStatusPaused {
		t.Fatalf("goal after pause = %+v", goal)
	}
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalClear{Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("clear goal after soft reopen: %v", err)
	}
	if goal := engine.Goal(); goal != nil {
		t.Fatalf("goal after clear = %+v, want nil", goal)
	}
}

func goalDeveloperMessages(t *testing.T, events []testPersistedEvent) []llm.Message {
	t.Helper()
	out := []llm.Message{}
	for _, evt := range events {
		if evt.Kind != "message" {
			continue
		}
		msg := persistedMessageForTest(t, evt)
		if msg.Role == llm.RoleDeveloper && msg.MessageType != nil && *msg.MessageType == llm.MessageTypeGoal {
			out = append(out, msg)
		}
	}
	return out
}

func mustQueueAgentGoalCompletion(engine *Engine) {
	_, err := engine.ApplyGoalForStep(goalStepIdentity(engine.ActiveRun().StepID), CurrentGoalStatus{Status: session.GoalStatusComplete, Actor: session.GoalActorAgent})
	if err != nil {
		panic(fmt.Sprintf("queue active-Step Goal completion: %v", err))
	}
}

func goalStepIdentity(value string) runtimeids.StepID {
	identity, err := runtimeids.ParseStepID(value)
	if err != nil {
		panic(err)
	}
	return identity
}

type scriptedGoalLoopClient struct {
	mu                       sync.Mutex
	calls                    int
	started                  map[int]chan struct{}
	release                  map[int]chan struct{}
	releaseOnce              map[int]*sync.Once
	beforeReturn             func(int)
	response                 func(int, llm.Request) llm.Response
	ignoreCancelUntilRelease bool
}

func newScriptedGoalLoopClient() *scriptedGoalLoopClient {
	return &scriptedGoalLoopClient{
		started:     map[int]chan struct{}{},
		release:     map[int]chan struct{}{},
		releaseOnce: map[int]*sync.Once{},
	}
}

func (c *scriptedGoalLoopClient) Generate(ctx context.Context, req llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	started := c.channelLocked(c.started, call)
	release := c.channelLocked(c.release, call)
	beforeReturn := c.beforeReturn
	close(started)
	c.mu.Unlock()

	if c.ignoreCancelUntilRelease {
		<-release
		if err := ctx.Err(); err != nil {
			return llm.Response{}, err
		}
	} else {
		select {
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		case <-release:
		}
	}
	if beforeReturn != nil {
		beforeReturn(call)
	}
	if c.response != nil {
		return c.response(call, req), nil
	}
	return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(fmt.Sprintf("reply %d", call)), Phase: textutil.Value(llm.MessagePhaseFinal)}}, nil
}

func (c *scriptedGoalLoopClient) waitStartedOrRunFinished(ctx context.Context, call int, run *LiveRunWaitHandle) error {
	c.mu.Lock()
	started := c.channelLocked(c.started, call)
	c.mu.Unlock()
	select {
	case <-started:
		return nil
	case <-run.Done():
		result, err := run.Wait(ctx)
		content, _ := textutil.OptionalValue(result.AssistantMessage.Content)
		return fmt.Errorf("Run ended early with status %v and answer %q: %v", result.Status, content, err)
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (c *scriptedGoalLoopClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{
		ProviderID:           "openai",
		SupportsResponsesAPI: true,
		IsOpenAIFirstParty:   true,
	}, nil
}

func (c *scriptedGoalLoopClient) waitStarted(t *testing.T, call int) {
	t.Helper()
	c.mu.Lock()
	started := c.channelLocked(c.started, call)
	c.mu.Unlock()
	<-started
}

func (c *scriptedGoalLoopClient) assertNotStarted(t *testing.T, call int) {
	t.Helper()
	synctest.Wait()
	c.mu.Lock()
	started := c.channelLocked(c.started, call)
	c.mu.Unlock()
	select {
	case <-started:
		t.Fatalf("goal loop call %d started before previous interrupted turn finished", call)
	default:
	}
}

func (c *scriptedGoalLoopClient) releaseCall(call int) {
	c.mu.Lock()
	release := c.channelLocked(c.release, call)
	once, ok := c.releaseOnce[call]
	if !ok {
		once = &sync.Once{}
		c.releaseOnce[call] = once
	}
	c.mu.Unlock()
	once.Do(func() { close(release) })
}

func (c *scriptedGoalLoopClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *scriptedGoalLoopClient) channelLocked(channels map[int]chan struct{}, call int) chan struct{} {
	ch, ok := channels[call]
	if !ok {
		ch = make(chan struct{})
		channels[call] = ch
	}
	return ch
}

func waitGoalLoopRunning(t *testing.T, engine *Engine, want bool) {
	t.Helper()
	if !want {
		if err := engine.WaitForGoalLoop(t.Context()); err != nil {
			t.Fatalf("wait for Goal loop: %v", err)
		}
	}
	if running := engine.goalLoop.Running(); running != want {
		t.Fatalf("goalLoopRunning = %t, want %t", running, want)
	}
}

func assertWaitStillBlocked(t *testing.T, waitDone <-chan error) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-waitDone:
		t.Fatalf("live wait completed before auto-continuing goal turn finished: %v", err)
	default:
	}
}
