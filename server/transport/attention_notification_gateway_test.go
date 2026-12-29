package transport

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"core/internal/testharness/httpclient"
	testharness "core/internal/testharness/testsetup"
	"core/server/attentionnotify"
	"core/server/core"
	"core/server/registry"
	askquestion "core/server/tools"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/apicontract"
	remoteclient "core/shared/client"
	"core/shared/clientui"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/textutil"
)

func TestGatewayAttentionSubscriptionAllowsMissingProviderCredentials(t *testing.T) {
	app, server, _ := newGatewayTestServerWithAuth(t, false)
	defer func() { _ = app.Close() }()
	defer server.Close()
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	subscription, err := remote.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subscription.Close() }()
}

func TestGatewayAttentionReadsAllowMissingProviderCredentials(t *testing.T) {
	appCore, server, _ := newGatewayTestServerWithAuth(t, false)
	defer func() { _ = appCore.Close() }()
	defer server.Close()
	task := createGatewaySearchableTask(t, appCore)
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	_, err = remote.ListWorkflowAttention(t.Context(), &taskpb.AttentionListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	response, err := remote.ListWorkflowTaskAttention(t.Context(), &taskpb.TaskAttentionListRequest{TaskId: task.Id})
	if err != nil {
		t.Fatal(err)
	}
	if response == nil {
		t.Fatal("List Task attention returned nil response")
	}
}

func TestGatewayInboxCountOnSubscriptionAndTaskResolution(t *testing.T) {
	appCore, server, _ := newGatewayTestServerWithAuth(t, false)
	defer func() { _ = appCore.Close() }()
	defer server.Close()
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	subscribe := func() apicontract.AttentionNotificationSubscription {
		t.Helper()
		sub, err := remote.SubscribeAttentionNotifications(t.Context(), &taskpb.AttentionNotificationSubscribeRequest{IncludeInboxTaskCount: true})
		if err != nil {
			t.Fatal(err)
		}
		return sub
	}
	assertCount := func(sub apicontract.AttentionNotificationSubscription, want uint32) {
		t.Helper()
		event := nextGatewayAttentionEvent(t, sub)
		count, ok := event.Payload.(*taskpb.AttentionNotificationEvent_InboxTaskCount)
		if !ok || count.InboxTaskCount != want {
			t.Fatalf("Inbox count = %v, want %d", event, want)
		}
	}
	empty := subscribe()
	assertCount(empty, 0)
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}

	first := createGatewaySearchableTask(t, appCore)
	store := gatewayWorkflowStore(t, appCore)
	workflowID, err := runtimeids.ParseWorkflowID(first.WorkflowId)
	if err != nil {
		t.Fatal(err)
	}
	binding := testharness.ProjectForWorkspace(t, appCore.MetadataStore(), t.TempDir())
	if binding.ProjectID == first.ProjectId {
		t.Fatal("second Project fixture reused first Project")
	}
	if err := appCore.MetadataStore().SetProjectKey(t.Context(), binding.ProjectID, "TWO"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LinkWorkflowWithDefaultPolicy(t.Context(), binding.ProjectID, workflowID, workflowstore.WorkflowLinkDefaultAlways); err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateTask(t.Context(), workflowstore.CreateTaskRequest{
		ProjectID: binding.ProjectID, SourceWorkspaceID: binding.WorkspaceID, WorkflowID: &workflowID, Title: "Second Project Task",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, taskID := range []workflow.TaskID{workflow.TaskID(first.Id), second.ID} {
		started := startGatewayTaskCurrentNode(t, store, appCore.MetadataStore(), taskID, gatewayTaskExecutionCandidate(t, store, taskID))
		if err := store.InterruptCurrentNode(t.Context(), started, workflow.CurrentNodeInterruptionReason("server_restart"), workflow.NewCurrentNodeInterruptionDetail("server_restart", nil)); err != nil {
			t.Fatal(err)
		}
	}

	// A fresh subscription must project durable Inbox membership across
	// Projects without replaying the old alerts, then follow resolutions.
	sub := subscribe()
	defer func() { _ = sub.Close() }()
	assertCount(sub, 2)
	for i, id := range []string{first.Id, string(second.ID)} {
		if _, err := appCore.WorkflowClient().DeleteWorkflowTask(t.Context(), &taskpb.DeleteRequest{TaskId: id}); err != nil {
			t.Fatal(err)
		}
		if event := nextGatewayAttentionEvent(t, sub); event.GetResolved() == nil {
			t.Fatalf("Task resolution = %v", event)
		}
		assertCount(sub, uint32(1-i))
	}
}

func TestGatewayRemoteAttentionDesktopRouteIsRootGlobalAndKeepsQuestionsLiveOnly(t *testing.T) {
	appCore, _, broker, server := newGatewayAttentionTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()

	sessionOne := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, sessionOne.Meta().SessionID)
	sessionTwo := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, sessionTwo.Meta().SessionID)

	beginGatewayPendingPrompt(t, broker, sessionOne.Meta().SessionID, gatewayTaskBatchAskRequest("old-ask", "project-old", "task-old", sessionOne.Meta().SessionID))
	remote, err := remoteclient.DialRemote(context.Background(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer func() { _ = remote.Close() }()
	desktop, err := remote.SubscribeAttentionNotifications(context.Background(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	if event, err := desktop.Next(shortGatewayAttentionContext(t)); err == nil {
		t.Fatalf("desktop subscription replayed old pending attention: %+v", event)
	}

	beginGatewayPendingPrompt(t, broker, sessionOne.Meta().SessionID, gatewayTaskBatchAskRequest("ask-a", "project-a", "task-a", sessionOne.Meta().SessionID))
	beginGatewayPendingPrompt(t, broker, sessionTwo.Meta().SessionID, gatewayTaskBatchAskRequest("ask-b", "project-b", "task-b", sessionTwo.Meta().SessionID))
	first := nextGatewayAttentionEvent(t, desktop)
	second := nextGatewayAttentionEvent(t, desktop)
	if first.GetPending().GetTarget().GetWorkflowTask().GetSessionShortId() != sessionOne.Identity().ShortID.Int64() ||
		second.GetPending().GetTarget().GetWorkflowTask().GetSessionShortId() != sessionTwo.Identity().ShortID.Int64() {
		t.Fatalf("desktop Session identity projections = %v, %v", first, second)
	}
	if first.GetPending().GetTarget().GetWorkflowTask().GetProjectId() != "project-a" || second.GetPending().GetTarget().GetWorkflowTask().GetProjectId() != "project-b" {
		t.Fatalf("desktop cross-project events = %+v then %+v", first, second)
	}

	beginGatewayPendingPrompt(t, broker, sessionOne.Meta().SessionID, askquestion.AskQuestionRequest{ToolCallID: "generic-ask", StepID: gatewayAttentionStepID, Question: "Generic?"})
	if event := nextGatewayAttentionEvent(t, desktop); event.GetPending().GetTarget().GetSessionPrompt().GetProjectId() != "project-1" || event.GetPending().GetTarget().GetSessionPrompt().GetSessionId() != sessionOne.Meta().SessionID {
		t.Fatalf("desktop generic session prompt = %+v", event)
	}
}

func TestGatewaySessionAttentionRouteRequiresAttachedSession(t *testing.T) {
	appCore, _, _, server := newGatewayAttentionTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()
	sessionOne := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, sessionOne.Meta().SessionID)
	sessionTwo := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, sessionTwo.Meta().SessionID)

	conn := dialGateway(t, server)
	defer func() { _ = conn.Close() }()
	handshakeGateway(t, conn)
	method := attentionpb.File_kent_api_attention_attention_proto.Services().ByName("SessionService").Methods().ByName("Subscribe")
	var missing attentionpb.StartResult
	callGatewayDescriptor(t, conn, "attention-without-attach", method, &attentionpb.SubscribeRequest{SessionId: sessionOne.Meta().SessionID}, &missing)
	if missing.GetError() == nil {
		t.Fatalf("missing attach accepted: %+v", &missing)
	}
	_ = conn.Close()

	conn = dialGateway(t, server)
	defer func() { _ = conn.Close() }()
	handshakeGateway(t, conn)
	if result := attachGatewaySession(t, conn, "attach-session-one", sessionOne.Meta().SessionID); result.GetSuccess() == nil {
		t.Fatalf("attach Session one failed: %+v", result.GetError())
	}
	var wrong attentionpb.StartResult
	callGatewayDescriptor(t, conn, "attention-wrong-session", method, &attentionpb.SubscribeRequest{SessionId: sessionTwo.Meta().SessionID}, &wrong)
	if wrong.GetError() == nil {
		t.Fatalf("wrong attach accepted: %+v", &wrong)
	}
}

func TestGatewayRemoteSessionAttentionReceivesAuthorizedGenericPrompt(t *testing.T) {
	appCore, _, broker, server := newGatewayAttentionTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()
	sessionStore := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, sessionStore.Meta().SessionID)

	remote, err := remoteclient.DialRemote(context.Background(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer func() { _ = remote.Close() }()
	sub, err := remote.SubscribeSessionAttentionNotifications(context.Background(), &attentionpb.SubscribeRequest{SessionId: sessionStore.Meta().SessionID})
	if err != nil {
		t.Fatalf("SubscribeSessionAttentionNotifications: %v", err)
	}
	beginGatewayPendingPrompt(t, broker, sessionStore.Meta().SessionID, askquestion.AskQuestionRequest{ToolCallID: "generic-ask", StepID: gatewayAttentionStepID, Question: "Generic?"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pending, err := sub.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pending.GetPending() == nil || pending.GetPending().SessionId != sessionStore.Meta().SessionID {
		t.Fatalf("session prompt pending = %+v", pending)
	}
	if pending.GetPending().ShortId == nil || *pending.GetPending().ShortId != sessionStore.Identity().ShortID.Int64() {
		t.Fatalf("Session attention number = %v, want %v", pending.GetPending().ShortId, sessionStore.Identity())
	}
}

type gatewayAttentionDependencies struct {
	*core.Core
	attention apicontract.AttentionNotificationService
}

func (d *gatewayAttentionDependencies) AttentionNotificationClient() apicontract.AttentionNotificationService {
	return d.attention
}

func newGatewayAttentionTestServer(t *testing.T) (*core.Core, *registry.RuntimeRegistry, *attentionnotify.Broker, *httptest.Server) {
	t.Helper()
	appCore, _ := newGatewayTestCore(t, true, true)
	broker := attentionnotify.NewBroker()
	prompts := registry.NewRuntimeRegistry(appCore.MetadataStore()).WithAttentionNotifications(broker, testharness.SessionNavigationBinding)
	gateway, err := NewGateway(
		&gatewayAttentionDependencies{Core: appCore, attention: prompts},
		gatewayTestIdentity(),
	)
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	return appCore, prompts, broker, httptest.NewServer(gateway.Handler())
}

func beginGatewayPendingPrompt(t *testing.T, broker *attentionnotify.Broker, sessionID string, request askquestion.AskQuestionRequest) {
	t.Helper()
	kind := clientui.AttentionNotificationKindQuestion
	if request.Approval && !request.IsTaskScopedApprovalQuestion() {
		kind = clientui.AttentionNotificationKindApproval
	}
	target := clientui.AttentionNotificationTarget{Kind: clientui.AttentionNotificationTargetSessionPrompt, ProjectID: "project-1", SessionID: sessionID}
	if request.AttentionTarget != nil && request.AttentionTarget.Kind == clientui.AttentionNotificationTargetWorkflowTask {
		target = *request.AttentionTarget
	}
	notification := clientui.AttentionNotification{
		ID:         clientui.AttentionNotificationID{Kind: kind, UUID: string(request.ToolCallID)},
		OccurredAt: time.Now().UTC(), Revision: 1, Target: target,
	}
	if kind == clientui.AttentionNotificationKindApproval {
		notification.Approval = &clientui.AttentionNotificationApprovalState{Message: textutil.Value(request.Question)}
	} else {
		notification.Question = &clientui.AttentionNotificationQuestionState{
			Preview: request.Question, DisplayCount: 1,
		}
	}
	if err := broker.PublishPending(notification); err != nil {
		t.Fatalf("publish pending prompt: %v", err)
	}
}

func gatewayPromptResource(sessionID string) runtimeids.SessionResourceRef {
	id, err := runtimeids.ParseSessionID(sessionID)
	if err != nil {
		panic(err)
	}
	resource := runtimeids.NewSessionResourceRef(id, 1)

	return resource
}

func gatewayTaskBatchAskRequest(askID string, projectID string, taskID string, sessionID string) askquestion.AskQuestionRequest {
	currentNodeID := "node-" + taskID
	workflowID := runtimeids.NewWorkflowID()
	return askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(askID),
		StepID:     gatewayAttentionStepID,
		Question:   "Task question?",
		QuestionBatch: &askquestion.AskQuestionBatchMetadata{
			Origin:           askquestion.AskQuestionOriginModelTool,
			StepID:           gatewayAttentionStepID,
			ToolCallID:       runtimeids.ToolCallID(askID),
			BatchToolCallIDs: []string{askID},
			CandidateOrdinal: 0,
		},
		AttentionTarget: &clientui.AttentionNotificationTarget{
			Kind:          clientui.AttentionNotificationTargetWorkflowTask,
			ProjectID:     projectID,
			WorkflowID:    &workflowID,
			TaskID:        taskID,
			SessionID:     sessionID,
			CurrentNodeID: &currentNodeID,
			Focus: &clientui.AttentionNotificationTaskDetailFocus{
				Kind:   clientui.AttentionNotificationFocusQuestion,
				AskIDs: []string{askID},
			},
		},
	}
}

const gatewayAttentionStepID = "11111111-1111-4111-8111-111111111111"

func nextGatewayAttentionEvent(t *testing.T, sub apicontract.AttentionNotificationSubscription) *taskpb.AttentionNotificationEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	event, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return event
}

func shortGatewayAttentionContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}
