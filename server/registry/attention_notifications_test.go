package registry

import (
	"context"
	"core/internal/testharness/idfixture"
	"errors"
	"testing"
	"time"

	testharness "core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/attentionnotify"
	"core/server/llm"
	"core/server/runtimeview"
	askquestion "core/server/tools"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/apicontract"
	"core/shared/clientui"
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"core/shared/workflowcontract"
	"google.golang.org/protobuf/proto"
)

func TestCompletedAssistantTurnPublishesAttentionWithoutTranscriptSubscriber(t *testing.T) {
	node, err := workflow.NewCurrentNodeReference(idfixture.TaskID("notification-task"), "notification-node", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		status runtime.RunStatus
		kind   runtime.LiveRunResultKind
		work   bool
		want   bool
		config runtime.Config
	}{
		{"completed", runtime.RunStatusCompleted, runtime.LiveRunResultAssistantFinalAnswer, true, true, runtime.Config{}},
		{"few tools", runtime.RunStatusCompleted, runtime.LiveRunResultAssistantFinalAnswer, false, false, runtime.Config{}},
		{"interrupted", runtime.RunStatusInterrupted, runtime.LiveRunResultAssistantFinalAnswer, true, false, runtime.Config{}},
		{"no final", runtime.RunStatusCompleted, runtime.LiveRunResultNoFinalAnswer, true, false, runtime.Config{}},
		{"headless", runtime.RunStatusCompleted, runtime.LiveRunResultAssistantFinalAnswer, true, false, runtime.Config{HeadlessMode: true}},
		{"workflow", runtime.RunStatusCompleted, runtime.LiveRunResultAssistantFinalAnswer, true, false, runtime.Config{
			CurrentNodeExecution: &workflowruntime.CurrentNodeExecutionConfig{
				PromptContract: workflowruntime.PromptContract{
					Instructions: workflowruntime.TaskInstructions{CurrentNode: node, WorkflowID: runtimeids.NewWorkflowID()},
				},
				ScopeID: runtimeids.NewExecutionScopeID(),
			},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			broker := attentionnotify.NewBroker()
			registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
			cfg := test.config
			cfg.Model = "gpt-6-sol"
			engine := newRegistryRuntime(t, registryRuntimeFakeClient{}, askquestion.NewRegistry(), cfg, nil)
			if cfg.CurrentNodeExecution != nil {
				binding, err := engine.BindCurrentNodeExecution(cfg.CurrentNodeExecution)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = binding.Close() })
			}
			registerReady(t, registry, engine.SessionID(), engine)
			t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
			sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sub.Close() })
			stepID, err := runtimeids.ParseStepID(registryTestStepID)
			if err != nil {
				t.Fatal(err)
			}
			result := runtime.LiveRunResult{
				GroupID: runtimeids.NewLiveRunGroupID(), StepID: stepID,
				Status: test.status, ResultKind: test.kind, WorkPerformed: test.work,
				AssistantMessage: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("completed work")},
				StartedAt:        time.Now().Add(-time.Second), FinishedAt: time.Now(),
			}
			if err := registry.PublishAuthorityRuntimeEvent(registryTestResourceRef(engine.SessionID()), runtime.Event{
				Kind: runtime.EventLiveRunFinished, LiveRunResult: &result,
			}); err != nil {
				t.Fatal(err)
			}
			event, err := sub.Next(shortRegistryContext(t))
			if !test.want {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("excluded completion emitted attention: event=%+v err=%v", event, err)
				}
				return
			}
			if err != nil || event.GetSessionTurnEnd() == nil || event.GetSessionTurnEnd().SessionId != engine.SessionID() ||
				!event.GetSessionTurnEnd().CompletedAt.AsTime().Equal(result.FinishedAt) {
				t.Fatalf("completion attention = %+v, %v", event, err)
			}
		})
	}
}

func TestSessionQuestionBatchAttentionSurvivesGapBetweenAdmissions(t *testing.T) {
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).
		WithAttentionNotifications(attentionnotify.NewBroker(), testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	sessionID := engine.SessionID()
	registerReady(t, registry, sessionID, engine)
	t.Cleanup(func() { closeRuntime(registry, sessionID, engine) })
	desktop, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer desktop.Close()
	ref := registryTestResourceRef(sessionID)
	stepID := registryTestStepID
	ids := []string{"ask-a", "ask-b"}
	batch, err := askquestion.NewQuestionBatch(ids)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.PublishAuthorityRuntimeEvent(ref, runtime.Event{
		Kind: runtime.EventToolCallStarted, StepID: &stepID, PreparedQuestionBatch: batch,
	}); err != nil {
		t.Fatal(err)
	}
	scope := runtimeids.NewExecutionScopeID()
	admit := func(index int) {
		projectPendingPromptResourceForTest(registry, ref, scope, askquestion.AskQuestionRequest{
			ToolCallID: runtimeids.ToolCallID(ids[index]), StepID: stepID, Question: "Choose an option", QuestionBatch: batch,
		}, time.Now().UTC())
	}
	admit(0)
	member := nextRegistryAttentionEvent(t, desktop).GetPending().GetId()
	first, err := desktop.Next(shortRegistryContext(t))
	pending := first.GetPending()
	if err != nil || pending.GetQuestion().GetDisplayCount() != 2 ||
		pending.GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_SESSION_QUESTION_BATCH ||
		pending.GetTarget().GetSessionPrompt().GetSessionId() != sessionID {
		t.Fatalf("first Desktop alert = %v, %v; want two Questions targeting the Session", first, err)
	}
	if err := protoapi.Validate(first); err != nil {
		t.Fatal(err)
	}
	batchID := pending.GetId().GetBatchUuid()
	if member.GetUuid() != ids[0] || member.GetQuestionBatchNotificationId() != batchID {
		t.Fatalf("first Question = %v, want member of %v", member, batchID)
	}
	resolvePendingPromptResourceForTest(registry, ref, scope, ids[0])
	if resolved := nextRegistryAttentionEvent(t, desktop).GetResolved().GetId(); resolved.GetQuestionBatchNotificationId() != batchID || resolved.GetUuid() != ids[0] {
		t.Fatalf("first Question resolution = %v", resolved)
	}
	admit(1)
	wake, err := desktop.Next(shortRegistryContext(t))
	if err != nil || wake.GetPending().GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION ||
		wake.GetPending().GetId().GetQuestionBatchNotificationId() != batchID ||
		wake.GetPending().GetId().GetUuid() != ids[1] {
		t.Fatalf("Session wake = %v, %v; want pending Question B", wake, err)
	}
	if event, err := desktop.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Desktop event during batch = %v, %v; want silence", event, err)
	}
	resolvePendingPromptResourceForTest(registry, ref, scope, ids[1])
	if resolved := nextRegistryAttentionEvent(t, desktop).GetResolved().GetId(); resolved.GetQuestionBatchNotificationId() != batchID || resolved.GetUuid() != ids[1] {
		t.Fatalf("second Question resolution = %v", resolved)
	}
	last, err := desktop.Next(shortRegistryContext(t))
	resolvedID := last.GetResolved().GetId()
	if err != nil || resolvedID == nil || resolvedID.GetKind() != pending.GetId().GetKind() ||
		resolvedID.GetBatchUuid() != pending.GetId().GetBatchUuid() {
		t.Fatalf("Desktop dismissal = %v, %v; want %v", last, err, pending.GetId())
	}
	if err := protoapi.Validate(last); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeRegistryDeliversSessionQuestionAttention(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer sub.Close()

	projectPendingPromptForTest(registry, engine.SessionID(), askquestion.AskQuestionRequest{ToolCallID: "ask-1", StepID: registryTestStepID, Question: "Proceed?"})
	pending := nextRegistryAttentionEvent(t, sub).GetPending()
	if pending.GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION || pending.GetId().GetUuid() != "ask-1" {
		t.Fatalf("pending question = %+v", pending)
	}
	if target := pending.GetTarget().GetSessionPrompt(); target.GetProjectId() != "project-1" || target.GetSessionId() != engine.SessionID() {
		t.Fatalf("pending question Session target = %+v", target)
	}
	if question := pending.GetQuestion(); question.GetDisplayCount() != 1 {
		t.Fatalf("pending question state = %+v", question)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	resolved := nextRegistryAttentionEvent(t, sub)
	if !resolvedQuestionIDMatches(resolved, "ask-1") || resolved.GetResolved().GetSessionId() != engine.SessionID() {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

func TestRuntimeRegistryDeliversSessionApprovalAttention(t *testing.T) {
	persistenceRoot := t.TempDir()
	store := testharness.OpenStore(t, persistenceRoot)
	session := newRegistryTestSession(t, persistenceRoot, "workspace", t.TempDir())
	testharness.ImportSessionProjectWorkspaceContext(t, store, session)
	sessionID := session.Meta().SessionID
	identity, err := store.SessionIdentity(t.Context(), runtimeids.SessionIDFromProto(sessionID))
	if err != nil || identity.ShortID == nil {
		t.Fatalf("persisted Session identity = %+v, %v", identity, err)
	}
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(store).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer sub.Close()

	req := askquestion.AskQuestionRequest{
		ToolCallID:    "approval-1",
		StepID:        registryTestStepID,
		Approval:      true,
		AccessTargets: []askquestion.FileAccessTarget{{RequestedPath: "../outside.txt", ResolvedPath: "/outside.txt"}},
		ApprovalOptions: []askquestion.AskQuestionApprovalOption{
			{Decision: askquestion.AskQuestionApprovalDecisionAllowOnce},
			{Decision: askquestion.AskQuestionApprovalDecisionDeny},
		},
	}
	snapshot := runtimeview.PendingPromptSnapshot{Request: req, CreatedAt: time.Now()}
	registry.publishAttentionPending(identity, snapshot)
	pending := nextRegistryAttentionEvent(t, sub).GetPending()
	if pending.GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL || pending.GetId().GetUuid() != "approval-1" {
		t.Fatalf("pending approval = %+v", pending)
	}
	if target := pending.GetTarget().GetSessionPrompt(); target.GetSessionId() != sessionID || target.GetShortId() != identity.ShortID.Int64() {
		t.Fatalf("approval Session target = %+v, want identity %+v", target, identity)
	}
	if targets := pending.GetApproval().GetAccessTargets(); len(targets) != 1 || targets[0].GetRequestedPath() != req.AccessTargets[0].RequestedPath {
		t.Fatalf("approval file targets = %+v", targets)
	}
	newSub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer newSub.Close()
	if event, err := newSub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("new subscription replayed a pending approval: event=%+v, err=%v", event, err)
	}
	registry.publishAttentionResolved(sessionID, snapshot)
	resolved := nextRegistryAttentionEvent(t, newSub).GetResolved()
	if !proto.Equal(resolved.GetId(), pending.GetId()) || resolved.GetSessionId() != sessionID {
		t.Fatalf("resolved approval = %+v", resolved)
	}
}

func TestRuntimeRegistryAttentionContinuesAfterSessionDeletion(t *testing.T) {
	persistenceRoot := t.TempDir()
	store := testharness.OpenStore(t, persistenceRoot)
	session := newRegistryTestSession(t, persistenceRoot, "workspace", t.TempDir())
	testharness.ImportSessionProjectWorkspaceContext(t, store, session)
	sessionID := session.Meta().SessionID
	identity, err := store.SessionIdentity(t.Context(), runtimeids.SessionIDFromProto(sessionID))
	if err != nil || identity.ShortID == nil {
		t.Fatalf("persisted Session identity = %+v, %v", identity, err)
	}
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(store).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	registry.publishAttentionPending(identity, runtimeview.PendingPromptSnapshot{
		Request:   askquestion.AskQuestionRequest{ToolCallID: "ask-deleted", StepID: registryTestStepID, Question: "Proceed?"},
		CreatedAt: time.Now(),
	})
	if err := store.DeleteSession(t.Context(), sessionID); err != nil {
		t.Fatal(err)
	}
	otherSession := runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}
	registry.publishAttentionPending(otherSession, runtimeview.PendingPromptSnapshot{
		Request:   askquestion.AskQuestionRequest{ToolCallID: "ask-other", StepID: registryTestStepID, Question: "Proceed?"},
		CreatedAt: time.Now(),
	})

	first := nextRegistryAttentionEvent(t, sub).GetPending().GetTarget().GetSessionPrompt()
	if first.GetSessionId() != sessionID || first.GetShortId() != identity.ShortID.Int64() {
		t.Fatalf("queued prompt lost its Session identity: %+v", first)
	}
	second := nextRegistryAttentionEvent(t, sub).GetPending().GetTarget().GetSessionPrompt()
	if second.GetSessionId() != otherSession.ID.String() {
		t.Fatalf("next pending prompt has Session %q, want %q", second.GetSessionId(), otherSession.ID)
	}
}

func TestRuntimeRegistryResolvesTaskQuestionAttentionWhenLastCandidateFinishes(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer sub.Close()
	req := taskBatchAskRequest(engine.SessionID(), "ask-1")
	projectPendingPromptForTest(registry, engine.SessionID(), req)

	pending := nextRegistryAttentionEvent(t, sub)
	if pending.GetPending().GetId().GetUuid() != registryTestStepID ||
		pending.GetPending().GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION {
		t.Fatalf("pending id = %v", pending.GetPending().GetId())
	}
	if pending.GetPending().GetQuestion().GetDisplayCount() != 2 {
		t.Fatalf("question state = %+v", pending)
	}
	if target := pending.GetPending().GetTarget().GetWorkflowTask(); target.GetSessionId() != engine.SessionID() {
		t.Fatalf("pending question batch target = %+v", target)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	if event, err := sub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("task question resolved with a candidate still outstanding: event=%+v err=%v", event, err)
	}
	finishTaskQuestionCandidate(t, registry, engine.SessionID(), "ask-2")
	resolved := nextRegistryAttentionEvent(t, sub)
	if !resolvedQuestionIDMatches(resolved, registryTestStepID) || resolved.GetResolved().GetSessionId() != engine.SessionID() {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

func TestRuntimeRegistryResolvesTaskApprovalQuestionAttentionWithExactPrompt(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer sub.Close()
	target := clientui.AttentionNotificationTarget{
		ProjectID:   "project-1",
		WorkflowID:  registryTestWorkflowID(),
		TaskID:      "task-1",
		TaskShortID: "KENT-1",
		TaskTitle:   "Review build output",
		SessionID:   engine.SessionID(),
		Focus: &clientui.AttentionNotificationTaskDetailFocus{
			Kind:   clientui.AttentionNotificationFocusQuestion,
			AskIDs: []string{"approval-1"},
		},
	}
	req := askquestion.AskQuestionRequest{
		ToolCallID:      "approval-1",
		StepID:          registryTestStepID,
		Question:        "Approve protected path?",
		Approval:        true,
		AttentionTarget: &target,
		AccessTargets: []askquestion.FileAccessTarget{
			{RequestedPath: "../outside-a.txt", ResolvedPath: "/outside-a.txt"},
			{RequestedPath: "../outside-b.txt", ResolvedPath: "/outside-b.txt"},
		},
		ApprovalOptions: []askquestion.AskQuestionApprovalOption{
			{Decision: askquestion.AskQuestionApprovalDecisionAllowOnce},
			{Decision: askquestion.AskQuestionApprovalDecisionDeny},
		},
	}
	projectPendingPromptForTest(registry, engine.SessionID(), req)

	pending := nextRegistryAttentionEvent(t, sub)
	if pending.GetPending() == nil ||
		pending.GetPending().GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION ||
		pending.GetPending().GetTarget().GetWorkflowTask() == nil {
		t.Fatalf("pending approval question event = %+v", pending)
	}
	question := pending.GetPending().GetQuestion()
	if question == nil || question.Preview != req.Question || question.DisplayCount != 1 || question.GetAccessFileCount() != 2 {
		t.Fatalf("pending approval question state = %+v", question)
	}
	if workflow := pending.GetPending().GetTarget().GetWorkflowTask(); workflow.GetTaskShortId() != target.TaskShortID ||
		workflow.GetTaskTitle() != target.TaskTitle || workflow.GetSessionId() != engine.SessionID() {
		t.Fatalf("pending approval Task identity = %+v", workflow)
	}
	if pending.GetPending().GetApproval() != nil {
		t.Fatalf("task-scoped approval prompt must not publish approval attention: %+v", pending)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "approval-1")
	resolved := nextRegistryAttentionEvent(t, sub)
	if !resolvedQuestionIDMatches(resolved, "approval-1") || resolved.GetResolved().GetSessionId() != engine.SessionID() {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

type recordingWorkflowEventPublisher struct {
	events []workflowcontract.Event
}

func (p *recordingWorkflowEventPublisher) PublishWorkflowEvent(_ context.Context, event workflowcontract.Event) error {
	p.events = append(p.events, event)
	return nil
}

func TestRuntimeRegistryDisabledTaskQuestionLeavesSiblingAttentionIntact(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer sub.Close()
	rejected := taskBatchAskRequest(engine.SessionID(), "ask-2")
	ref := registryTestResourceRef(engine.SessionID())
	if err := registry.PublishAuthorityRuntimeEvent(ref, runtime.Event{
		Kind: runtime.EventToolCallStarted, StepID: &rejected.StepID, PreparedQuestionBatch: rejected.QuestionBatch,
	}); err != nil {
		t.Fatal(err)
	}
	finishTaskQuestionCandidate(t, registry, engine.SessionID(), "ask-2")

	waiting := taskBatchAskRequest(engine.SessionID(), "ask-1")
	projectPendingPromptForTest(registry, engine.SessionID(), waiting)

	pending := nextRegistryAttentionEvent(t, sub)
	if pending.GetPending() == nil || pending.GetPending().GetQuestion().GetDisplayCount() != 1 {
		t.Fatalf("expected attention for the one waiting Question, got %+v", pending)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	resolved := nextRegistryAttentionEvent(t, sub)
	if !resolvedQuestionIDMatches(resolved, registryTestStepID) {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

func TestRuntimeRegistryInterruptedRunClearsTaskQuestionAttentionWithUnstartedSibling(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	sub, err := registry.SubscribeAttentionNotifications(context.Background(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	waiting := taskBatchAskRequest(engine.SessionID(), "ask-1")
	projectPendingPromptForTest(registry, engine.SessionID(), waiting)
	if pending := nextRegistryAttentionEvent(t, sub); pending.GetPending() == nil {
		t.Fatalf("pending event = %+v", pending)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	if event, err := sub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unstarted sibling should keep the batch open: event=%+v err=%v", event, err)
	}
	if err := registry.PublishAuthorityRuntimeEvent(registryTestResourceRef(engine.SessionID()), runtime.Event{
		Kind: runtime.EventRunStateChanged, StepID: &waiting.StepID,
		RunState: &runtime.RunState{ActiveKind: runtime.ActiveKindWorkflowTurn, Status: runtime.RunStatusInterrupted, FinishedAt: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	if resolved := nextRegistryAttentionEvent(t, sub); !resolvedQuestionIDMatches(resolved, waiting.StepID) {
		t.Fatalf("interrupted run resolved event = %+v", resolved)
	}
	finishTaskQuestionCandidate(t, registry, engine.SessionID(), "ask-2")
	if event, err := sub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("late finish emitted attention: event=%+v err=%v", event, err)
	}
}

func finishTaskQuestionCandidate(t *testing.T, registry *RuntimeRegistry, sessionID string, toolCallID runtimeids.ToolCallID) {
	t.Helper()
	stepID := registryTestStepID
	if err := registry.PublishAuthorityRuntimeEvent(registryTestResourceRef(sessionID), runtime.Event{
		Kind: runtime.EventQuestionCandidateFinished, StepID: &stepID, FinishedQuestionCandidate: &toolCallID,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeRegistryAttentionOnlyReceivesNewTaskQuestionBatchEvents(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	req := taskBatchAskRequest(engine.SessionID(), "ask-1")
	projectPendingPromptForTest(registry, engine.SessionID(), req)

	sub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer sub.Close()
	if event, err := sub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("subscription replayed a question batch: event=%+v, err=%v", event, err)
	}
	finishTaskQuestionCandidate(t, registry, engine.SessionID(), "ask-2")
	if event, err := sub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("skip published duplicate pending attention: event=%+v err=%v", event, err)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	resolved := nextRegistryAttentionEvent(t, sub)
	if !resolvedQuestionIDMatches(resolved, registryTestStepID) || resolved.GetResolved().GetSessionId() != engine.SessionID() {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

func nextRegistryAttentionEvent(t *testing.T, sub apicontract.AttentionNotificationSubscription) *taskpb.AttentionNotificationEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return event
}

func resolvedQuestionIDMatches(event *taskpb.AttentionNotificationEvent, id string) bool {
	return event.GetResolved().GetId().GetKind() == taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION &&
		event.GetResolved().GetId().GetUuid() == id
}

func registryTestWorkflowID() *runtimeids.WorkflowID {
	workflowID := testharness.WorkflowIDValue("registry-workflow-task")
	return &workflowID
}

func shortRegistryContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func taskBatchAskRequest(sessionID, id string) askquestion.AskQuestionRequest {
	currentNodeID := "node-1"
	batch, err := askquestion.NewQuestionBatch([]string{"ask-1", "ask-2"})
	if err != nil {
		panic(err)
	}
	return askquestion.AskQuestionRequest{
		ToolCallID:    runtimeids.ToolCallID(id),
		StepID:        registryTestStepID,
		Question:      "Proceed?",
		QuestionBatch: batch,
		AttentionTarget: &clientui.AttentionNotificationTarget{
			WorkflowID:    registryTestWorkflowID(),
			TaskID:        "task-1",
			SessionID:     sessionID,
			CurrentNodeID: &currentNodeID,
			Focus: &clientui.AttentionNotificationTaskDetailFocus{
				Kind:   clientui.AttentionNotificationFocusQuestion,
				AskIDs: []string{"ask-1", "ask-2"},
			},
		},
	}
}

type inboxReader struct {
	apicontract.AttentionNotificationSubscription
	registry     *RuntimeRegistry
	lastSequence uint64
}

func subscribeInbox(t *testing.T, registry *RuntimeRegistry) *inboxReader {
	t.Helper()
	r := &inboxReader{registry: registry}
	r.subscribe(t)
	return r
}

func (r *inboxReader) subscribe(t *testing.T) {
	t.Helper()
	sub, err := r.registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{IncludeInboxTaskCount: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	r.AttentionNotificationSubscription = sub
}

func (r *inboxReader) next(t *testing.T) *taskpb.AttentionNotificationEvent {
	t.Helper()
	event := nextRegistryAttentionEvent(t, r)
	if event.Sequence <= r.lastSequence {
		t.Fatalf("out-of-order event %v after sequence %d", event, r.lastSequence)
	}
	r.lastSequence = event.Sequence
	return event
}

func (r *inboxReader) count(t *testing.T, want uint32) {
	t.Helper()
	event := r.next(t)
	count, ok := event.Payload.(*taskpb.AttentionNotificationEvent_InboxTaskCount)
	if !ok || count.InboxTaskCount != want {
		t.Fatalf("count frame = %v, want %d", event, want)
	}
}

func TestInboxSubscriptionCanceledReadDoesNotConsumeSnapshot(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	registry.WithInboxTaskCount(func(ctx context.Context) (uint32, error) {
		reads++
		if reads == 1 {
			cancel()
			return 0, ctx.Err()
		}
		return 2, nil
	})
	reader := subscribeInbox(t, registry)
	if event, err := reader.Next(ctx); event != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted projection: event=%v err=%v", event, err)
	}
	reader.count(t, 2)
}

func TestInboxSubscriptionPreservesAlertsAcrossCountReads(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	reads := 0
	registry.WithInboxTaskCount(func(context.Context) (uint32, error) {
		reads++
		switch reads {
		case 1:
			// A Task starts waiting during the initial projection.
			projectPendingPromptForTest(registry, engine.SessionID(), taskBatchAskRequest(engine.SessionID(), "ask-1"))
			return 0, nil
		case 2:
			return 1, nil
		case 3:
			return 0, errors.New("temporary projection failure")
		default:
			return 0, nil
		}
	})
	reader := subscribeInbox(t, registry)
	reader.count(t, 0)
	if event := reader.next(t); event.GetPending() == nil {
		t.Fatalf("missed pending alert during registration: %v", event)
	}
	reader.count(t, 1)
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	finishTaskQuestionCandidate(t, registry, engine.SessionID(), "ask-2")
	if !resolvedQuestionIDMatches(reader.next(t), registryTestStepID) {
		t.Fatal("missing Task resolution")
	}

	// A failed refresh must not replace the badge with zero or interrupt
	// delivery. The next change reads the complete projection again.
	projectPendingPromptForTest(registry, engine.SessionID(), askquestion.AskQuestionRequest{ToolCallID: "session", StepID: registryTestStepID, Question: "Proceed?"})
	if event := reader.next(t); event.GetPending().GetTarget().GetSessionPrompt() == nil {
		t.Fatalf("expected a standalone Session alert after the failed count: %v", event)
	}
	reader.count(t, 0)
	resolvePendingPromptForTest(registry, engine.SessionID(), "session")
	if !resolvedQuestionIDMatches(reader.next(t), "session") {
		t.Fatal("missing Session resolution")
	}
	sendTurn := func() {
		t.Helper()
		if err := broker.PublishSessionTurnEnd(&attentionpb.SessionTurnEnd{SessionId: engine.SessionID(), ProjectId: "project-1"}); err != nil {
			t.Fatal(err)
		}
	}
	sendTurn()
	if event := reader.next(t); event.GetSessionTurnEnd() == nil {
		t.Fatalf("unchanged count should not emit another frame: %v", event)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	reader.subscribe(t)
	// The native alert ID incorporates the sequence. Reconnection must not
	// reuse an earlier alert ID merely because the stream was replaced.
	snapshot := nextRegistryAttentionEvent(t, reader)
	if count, ok := snapshot.Payload.(*taskpb.AttentionNotificationEvent_InboxTaskCount); !ok || count.InboxTaskCount != 0 {
		t.Fatalf("reconnected snapshot: %v", snapshot)
	}
	sendTurn()
	if event := reader.next(t); event.GetSessionTurnEnd() == nil {
		t.Fatalf("unexpected replay: %v", event)
	}
}

func TestInboxSubscriptionTracksMaterializedBatchQuestionsWithoutExtraAlerts(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	id := engine.SessionID()
	registerReady(t, registry, id, engine)
	t.Cleanup(func() { closeRuntime(registry, id, engine) })
	registry.WithInboxTaskCount(func(context.Context) (uint32, error) {
		if len(registry.ListPendingPrompts(id)) > 0 {
			return 1, nil
		}
		return 0, nil
	})
	reader := subscribeInbox(t, registry)
	reader.count(t, 0)
	projectPendingPromptForTest(registry, id, taskBatchAskRequest(id, "ask-1"))
	if reader.next(t).GetPending() == nil {
		t.Fatal("missing batch alert")
	}
	reader.count(t, 1)
	resolvePendingPromptForTest(registry, id, "ask-1")
	reader.count(t, 0)
	projectPendingPromptForTest(registry, id, taskBatchAskRequest(id, "ask-2"))
	reader.count(t, 1)
	resolvePendingPromptForTest(registry, id, "ask-2")
	if !resolvedQuestionIDMatches(reader.next(t), registryTestStepID) {
		t.Fatal("missing batch resolution")
	}
	reader.count(t, 0)
}
