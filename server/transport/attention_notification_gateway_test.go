package transport

import (
	"context"
	"core/internal/testharness/idfixture"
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
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/timestamppb"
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

func TestGatewayRemoteAttentionBroadcastsAcrossProjectsAndSessionsLiveOnly(t *testing.T) {
	appCore, _, broker, server := newGatewayAttentionTestServer(t)
	defer func() { _ = appCore.Close() }()
	defer server.Close()

	sessionOne := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, sessionOne.Meta().SessionID)
	sessionTwo := createGatewayAuthoritativeSession(t, appCore)
	activateGatewayController(t, appCore, sessionTwo.Meta().SessionID)

	beginGatewayPendingPrompt(t, broker, sessionOne.Identity(), gatewayTaskBatchAskRequest("old-ask", "project-old", idfixture.UUID("task-old"), sessionOne.Meta().SessionID))
	remote, err := remoteclient.DialRemote(context.Background(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer func() { _ = remote.Close() }()
	sub, err := remote.SubscribeAttentionNotifications(context.Background(), &taskpb.AttentionNotificationSubscribeRequest{})
	if err != nil {
		t.Fatalf("SubscribeAttentionNotifications: %v", err)
	}
	defer func() { _ = sub.Close() }()
	if event, err := sub.Next(shortGatewayAttentionContext(t)); err == nil {
		t.Fatalf("subscription replayed old pending attention: %+v", event)
	}

	beginGatewayPendingPrompt(t, broker, sessionOne.Identity(), gatewayTaskBatchAskRequest("ask-a", "project-a", idfixture.UUID("task-a"), sessionOne.Meta().SessionID))
	beginGatewayPendingPrompt(t, broker, sessionTwo.Identity(), gatewayTaskBatchAskRequest("ask-b", "project-b", idfixture.UUID("task-b"), sessionTwo.Meta().SessionID))
	first := nextGatewayAttentionEvent(t, sub)
	second := nextGatewayAttentionEvent(t, sub)
	if first.GetPending().GetTarget().GetWorkflowTask().GetSessionShortId() != sessionOne.Identity().ShortID.Int64() ||
		second.GetPending().GetTarget().GetWorkflowTask().GetSessionShortId() != sessionTwo.Identity().ShortID.Int64() {
		t.Fatalf("Session identity projections = %v, %v", first, second)
	}
	if first.GetPending().GetTarget().GetWorkflowTask().GetProjectId() != "project-a" || second.GetPending().GetTarget().GetWorkflowTask().GetProjectId() != "project-b" {
		t.Fatalf("cross-project events = %+v then %+v", first, second)
	}

	beginGatewayPendingPrompt(t, broker, sessionOne.Identity(), askquestion.AskQuestionRequest{ToolCallID: "generic-ask", StepID: gatewayAttentionStepID, Question: "Generic?"})
	event := nextGatewayAttentionEvent(t, sub)
	target := event.GetPending().GetTarget().GetSessionPrompt()
	if target.GetProjectId() != "project-1" || target.GetSessionId() != sessionOne.Meta().SessionID ||
		target.GetShortId() != sessionOne.Identity().ShortID.Int64() {
		t.Fatalf("generic Session prompt = %+v", event)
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

func beginGatewayPendingPrompt(t *testing.T, broker *attentionnotify.Broker, identity runtimeids.SessionIdentity, request askquestion.AskQuestionRequest) {
	t.Helper()
	kind := taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION
	if request.IsInternalApproval() {
		kind = taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL
	}
	target := &taskpb.AttentionNotificationTarget{
		Target: &taskpb.AttentionNotificationTarget_SessionPrompt{SessionPrompt: &taskpb.SessionPromptAttentionTarget{
			ProjectId: "project-1", SessionId: identity.ID.String(), ShortId: protoapi.SessionShortIDToProto(identity.ShortID),
		}},
	}
	if request.AttentionTarget != nil {
		target = attentionnotify.WorkflowTaskTarget(*request.AttentionTarget, identity.ShortID)
	}
	notification := &taskpb.AttentionNotification{
		Id:         &taskpb.AttentionNotificationID{Kind: kind, Value: &taskpb.AttentionNotificationID_Uuid{Uuid: string(request.ToolCallID)}},
		OccurredAt: timestamppb.Now(), Revision: 1, Target: target,
	}
	if request.IsInternalApproval() {
		notification.State = &taskpb.AttentionNotification_Approval{Approval: &attentionpb.ApprovalState{Message: textutil.Value(request.Question)}}
	} else {
		notification.State = &taskpb.AttentionNotification_Question{Question: &attentionpb.QuestionState{
			Preview: request.Question, DisplayCount: 1,
		}}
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
	batch, err := askquestion.NewQuestionBatch([]string{askID})
	if err != nil {
		panic(err)
	}
	currentNodeID := "node-" + taskID
	workflowID := runtimeids.NewWorkflowID()
	return askquestion.AskQuestionRequest{
		ToolCallID:    runtimeids.ToolCallID(askID),
		StepID:        gatewayAttentionStepID,
		Question:      "Task question?",
		QuestionBatch: batch,
		AttentionTarget: &clientui.AttentionNotificationTarget{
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
	for _, taskID := range []runtimeids.TaskID{idfixture.ParseTaskID(first.Id), second.ID} {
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
	for i, id := range []string{first.Id, second.ID.String()} {
		if _, err := appCore.WorkflowClient().DeleteWorkflowTask(t.Context(), &taskpb.DeleteRequest{TaskId: id}); err != nil {
			t.Fatal(err)
		}
		if event := nextGatewayAttentionEvent(t, sub); event.GetResolved() == nil {
			t.Fatalf("Task resolution = %v", event)
		}
		assertCount(sub, uint32(1-i))
	}
}
