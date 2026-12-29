package registry

import (
	"context"
	"errors"
	"fmt"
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
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"core/shared/workflowcontract"
)

func TestCompletedAssistantTurnPublishesAttentionWithoutTranscriptSubscriber(t *testing.T) {
	node, err := workflow.NewCurrentNodeReference("notification-task", "notification-node", nil)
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

func TestRuntimeRegistryDeliversGenericPromptAttentionToDesktopRootStream(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	sessionSub, err := registry.SubscribeSessionAttentionNotifications(context.Background(), &attentionpb.SubscribeRequest{SessionId: engine.SessionID()})
	if err != nil {
		t.Fatalf("SubscribeSessionAttentionNotifications: %v", err)
	}
	desktopSub, err := registry.SubscribeAttentionNotifications(context.Background(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}

	projectPendingPromptForTest(registry, engine.SessionID(), askquestion.AskQuestionRequest{ToolCallID: "ask-1", StepID: registryTestStepID, Question: "Proceed?"})
	pending := nextRegistryAttentionEvent(t, sessionSub).GetPending()
	if pending == nil || pending.Id.Kind != attentionpb.Kind_ATTENTION_KIND_QUESTION || pending.Id.Uuid != "ask-1" || pending.SessionId != engine.SessionID() {
		t.Fatalf("pending event = %+v", pending)
	}
	desktopPending := nextRegistryAttentionEvent(t, desktopSub)
	if desktopPending.GetPending().GetTarget().GetSessionPrompt().GetProjectId() != "project-1" ||
		desktopPending.GetPending().GetTarget().GetSessionPrompt().GetSessionId() != engine.SessionID() {
		t.Fatalf("desktop pending = %+v", desktopPending)
	}
	if question := desktopPending.GetPending().GetQuestion(); question == nil || question.DisplayCount != 1 {
		t.Fatalf("ordinary Session question state = %v", desktopPending)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	resolved := nextRegistryAttentionEvent(t, sessionSub).GetResolved()
	if resolved == nil || resolved.Id.Kind != attentionpb.Kind_ATTENTION_KIND_QUESTION || resolved.Id.Uuid != "ask-1" {
		t.Fatalf("resolved event = %+v", resolved)
	}
	for {
		event := nextRegistryAttentionEvent(t, desktopSub)
		if event.GetResolved() != nil {
			if event.GetResolved().GetId().GetUuid() != "ask-1" {
				t.Fatalf("desktop resolved = %+v", event)
			}
			break
		}
	}
}

func TestRuntimeRegistryPublishesGenericApprovalToSessionAttention(t *testing.T) {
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
	sessionSub, err := registry.SubscribeSessionAttentionNotifications(t.Context(), &attentionpb.SubscribeRequest{SessionId: sessionID})
	if err != nil {
		t.Fatalf("SubscribeSessionAttentionNotifications: %v", err)
	}
	defer sessionSub.Close()
	desktopSub, err := registry.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer desktopSub.Close()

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
	registry.publishAttentionPending(sessionID, runtimeview.PendingPromptSnapshot{Request: req, CreatedAt: time.Now()})

	pending, err := sessionSub.Next(shortRegistryContext(t))
	if err != nil {
		t.Fatalf("generic approval attention: %v", err)
	}
	if pending.GetPending() == nil ||
		pending.GetPending().Id.Kind != attentionpb.Kind_ATTENTION_KIND_APPROVAL ||
		pending.GetPending().SessionId != sessionID ||
		pending.GetPending().GetApproval() == nil ||
		len(pending.GetPending().GetApproval().AccessTargets) != 1 ||
		pending.GetPending().GetApproval().AccessTargets[0].RequestedPath != "../outside.txt" {
		t.Fatalf("generic approval attention = %+v", pending)
	}
	desktop := nextRegistryAttentionEvent(t, desktopSub).GetPending()
	if target := desktop.GetTarget().GetSessionPrompt(); target.GetSessionId() != sessionID || target.GetShortId() != identity.ShortID.Int64() {
		t.Fatalf("Desktop approval Session target = %+v, want identity %+v", target, identity)
	}
	if targets := desktop.GetApproval().GetAccessTargets(); len(targets) != 1 || targets[0].GetRequestedPath() != req.AccessTargets[0].RequestedPath {
		t.Fatalf("Desktop file approval targets = %+v", targets)
	}
	newSub, err := registry.SubscribeSessionAttentionNotifications(t.Context(), &attentionpb.SubscribeRequest{SessionId: sessionID})
	if err != nil {
		t.Fatalf("SubscribeSessionAttentionNotifications: %v", err)
	}
	defer newSub.Close()
	if event, err := newSub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("new subscription replayed a pending approval: event=%+v, err=%v", event, err)
	}
}

func TestInboxSubscriptionTracksMaterializedBatchQuestionsWithoutExtraAlerts(t *testing.T) {
	broker := attentionnotify.NewBroker(attentionnotify.WithBufferSize(1))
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

func TestRuntimeRegistryResolvesTaskQuestionAttentionWhenLastCandidateFinishes(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	desktopSub, err := registry.SubscribeAttentionNotifications(context.Background(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	req := taskBatchAskRequest(engine.SessionID(), "ask-1")
	projectPendingPromptForTest(registry, engine.SessionID(), req)

	pending := nextRegistryAttentionEvent(t, desktopSub)
	if pending.GetPending().GetId().GetUuid() != registryTestStepID ||
		pending.GetPending().GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION {
		t.Fatalf("pending id = %v", pending.GetPending().GetId())
	}
	if pending.GetPending().GetQuestion().GetDisplayCount() != 2 {
		t.Fatalf("question state = %+v", pending)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	if event, err := desktopSub.Next(shortRegistryContext(t)); err == nil {
		t.Fatalf("task question resolved with a candidate still outstanding: %+v", event)
	}
	finishTaskQuestionCandidate(t, registry, engine.SessionID(), "ask-2")
	resolved := nextRegistryAttentionEvent(t, desktopSub)
	if !resolvedQuestionIDMatches(resolved, registryTestStepID) {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

func TestRuntimeRegistryPublishesTaskApprovalPromptAsDurablyClearedQuestionAttention(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	desktopSub, err := registry.SubscribeAttentionNotifications(context.Background(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	target := clientui.AttentionNotificationTarget{
		Kind:        clientui.AttentionNotificationTargetWorkflowTask,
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

	pending := nextRegistryAttentionEvent(t, desktopSub)
	if pending.GetPending() == nil ||
		pending.GetPending().GetId().GetKind() != taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION ||
		pending.GetPending().GetTarget().GetWorkflowTask() == nil {
		t.Fatalf("pending approval question event = %+v", pending)
	}
	question := pending.GetPending().GetQuestion()
	if question == nil || question.Preview != req.Question || question.DisplayCount != 1 || question.GetAccessFileCount() != 2 {
		t.Fatalf("pending approval question state = %+v", question)
	}
	if workflow := pending.GetPending().GetTarget().GetWorkflowTask(); workflow.GetTaskShortId() != target.TaskShortID || workflow.GetTaskTitle() != target.TaskTitle {
		t.Fatalf("pending approval Task identity = %+v", workflow)
	}
	if pending.GetPending().GetApproval() != nil {
		t.Fatalf("task-scoped approval prompt must not publish approval attention: %+v", pending)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "approval-1")
	if event, err := desktopSub.Next(shortRegistryContext(t)); err == nil {
		t.Fatalf("prompt response resolved task approval before durable clear: %+v", event)
	}
	registry.MarkTaskApprovalQuestionCleared(target, "approval-1")
	resolved := nextRegistryAttentionEvent(t, desktopSub)
	if !resolvedQuestionIDMatches(resolved, "approval-1") {
		t.Fatalf("durable clear resolved event = %+v", resolved)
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
	desktopSub, err := registry.SubscribeAttentionNotifications(context.Background(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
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

	pending := nextRegistryAttentionEvent(t, desktopSub)
	if pending.GetPending() == nil || pending.GetPending().GetQuestion().GetDisplayCount() != 1 {
		t.Fatalf("expected attention for the one waiting Question, got %+v", pending)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	resolved := nextRegistryAttentionEvent(t, desktopSub)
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

func TestRuntimeRegistrySessionAttentionDoesNotReplayPendingPrompts(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	for i := 0; i < 65; i++ {
		projectPendingPromptForTest(registry, engine.SessionID(), askquestion.AskQuestionRequest{ToolCallID: runtimeids.ToolCallID(fmt.Sprintf("ask-%d", i)), StepID: registryTestStepID, Question: "Proceed?"})
	}

	sub, err := registry.SubscribeSessionAttentionNotifications(context.Background(), &attentionpb.SubscribeRequest{SessionId: engine.SessionID()})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if event, err := sub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("subscription replayed pending prompts: event=%+v, err=%v", event, err)
	}
}

func TestRuntimeRegistrySessionAttentionOnlyReceivesNewTaskQuestionBatchEvents(t *testing.T) {
	broker := attentionnotify.NewBroker()
	registry := NewRuntimeRegistry(testharness.OpenStore(t, t.TempDir())).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	engine := newRegistryTestRuntime(t, nil)
	registerReady(t, registry, engine.SessionID(), engine)
	t.Cleanup(func() { closeRuntime(registry, engine.SessionID(), engine) })
	req := taskBatchAskRequest(engine.SessionID(), "ask-1")
	projectPendingPromptForTest(registry, engine.SessionID(), req)

	sub, err := registry.SubscribeSessionAttentionNotifications(context.Background(), &attentionpb.SubscribeRequest{SessionId: engine.SessionID()})
	if err != nil {
		t.Fatalf("SubscribeSessionAttentionNotifications: %v", err)
	}
	defer sub.Close()
	if event, err := sub.Next(shortRegistryContext(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("subscription replayed a question batch: event=%+v, err=%v", event, err)
	}
	finishTaskQuestionCandidate(t, registry, engine.SessionID(), "ask-2")
	if event, err := sub.Next(shortRegistryContext(t)); err == nil {
		t.Fatalf("skip published duplicate pending attention: %+v", event)
	}
	resolvePendingPromptForTest(registry, engine.SessionID(), "ask-1")
	resolved := nextRegistryAttentionEvent(t, sub).GetResolved()
	if resolved == nil || resolved.Id.Kind != attentionpb.Kind_ATTENTION_KIND_QUESTION || resolved.Id.Uuid != registryTestStepID {
		t.Fatalf("resolved event = %+v", resolved)
	}
}

func nextRegistryAttentionEvent[T any](t *testing.T, sub interface {
	Next(context.Context) (T, error)
}) T {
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
	return askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(id),
		StepID:     registryTestStepID,
		Question:   "Proceed?",
		QuestionBatch: &askquestion.AskQuestionBatchMetadata{
			Origin:           askquestion.AskQuestionOriginModelTool,
			StepID:           registryTestStepID,
			ToolCallID:       runtimeids.ToolCallID(id),
			BatchToolCallIDs: []string{"ask-1", "ask-2"},
			CandidateOrdinal: 0,
		},
		AttentionTarget: &clientui.AttentionNotificationTarget{
			Kind:          clientui.AttentionNotificationTargetWorkflowTask,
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
