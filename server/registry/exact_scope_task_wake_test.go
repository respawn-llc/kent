package registry

import (
	"context"
	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"errors"
	"sync"
	"testing"
	"time"

	"core/server/attentionnotify"
	"core/server/authservice"
	"core/server/launch"
	"core/server/llm"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	askquestion "core/server/tools"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/clientui"
	"core/shared/config"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/workflowcontract"
)

type exactScopeTaskWakeClient struct{}

func (exactScopeTaskWakeClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	return llm.Response{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value("done"),
			Phase:   textutil.Value(llm.MessagePhaseFinal),
		},
	}, nil
}

func (exactScopeTaskWakeClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true}, nil
}

type exactScopeTaskWakeEvents struct {
	mu     sync.Mutex
	events []workflowcontract.Event
}

func (p *exactScopeTaskWakeEvents) publish(_ context.Context, event workflowcontract.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return nil
}

func (p *exactScopeTaskWakeEvents) snapshot() []workflowcontract.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]workflowcontract.Event(nil), p.events...)
}

func TestPromptPendingScopePublishesTaskWakeOnlyFromWorkflowScope(t *testing.T) {
	persistenceRoot := t.TempDir()
	workspaceRoot := t.TempDir()
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	store, err := session.Create(
		persistenceRoot,
		"exact-scope-test",
		workspaceRoot,
		sessioncontract.SessionCategoryMain,
		persistence.Options()...,
	)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatalf("parse session id: %v", err)
	}

	settings := config.DefaultOnboardingSettings()
	settings.Model = "gpt-6-sol"
	settings = testsetup.ProviderSettings(settings)
	plan := sessionfixture.WorkspacePlan(t, workspaceRoot, "exact-scope-test", exactScopeTaskWakeClient{}, launch.RuntimeSettings{
		ActiveSettings: settings, QuestionsEnabled: true, AutoCompactionEnabled: true,
	})
	events := &exactScopeTaskWakeEvents{}
	wakeFailure := errors.New("Workflow notification failed")
	registry := NewRuntimeRegistry(nil).WithWorkflowEventPublisher(func(ctx context.Context, event workflowcontract.Event) error {
		if event.Action == workflowcontract.EventActionQuestionWaiting && event.RelatedIDs[1] == "failed-wake" {
			return wakeFailure
		}
		return events.publish(ctx, event)
	})
	loaders := testsetup.StaticConfigLoaders(testsetup.ProgrammaticConfigAt(persistenceRoot, workspaceRoot, settings, testsetup.OmitReviewerContextWindow))
	authority := sessionfixture.Authority(t, sessionruntime.AuthorityOptions{
		ConnectionResolver: authservice.NewConnectionResolver(persistenceRoot, nil, nil, loaders),
		OpenRunLog:         testsetup.OpenMemoryRunLog,
		ResourceLifecycle:  registry,
		StoreOptions:       persistence.Options(),
	})
	_, err = authority.OpenRuntime(context.Background(), sessionruntime.RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: &plan,
	})
	if err != nil {
		t.Fatalf("open runtime: %v", err)
	}
	descriptor, err := session.NewOpenSessionDescriptor(sessionID)
	if err != nil {
		t.Fatalf("new session descriptor: %v", err)
	}
	node, err := workflow.NewCurrentNodeReference("task-exact-scope", "node-exact-scope", nil)
	if err != nil {
		t.Fatalf("new current node: %v", err)
	}
	workflowRef := sessionruntime.WorkflowExecutionRef{
		ProjectID:   "project-exact-scope",
		WorkflowID:  runtimeids.NewWorkflowID(),
		CurrentNode: node,
	}
	request := askquestion.AskQuestionRequest{
		ToolCallID: "ask-exact-scope",
		StepID:     registryTestStepID,
		Question:   "Continue?",
	}
	workflowID := workflowRef.WorkflowID
	request.AttentionTarget = &clientui.AttentionNotificationTarget{
		Kind:       clientui.AttentionNotificationTargetWorkflowTask,
		ProjectID:  workflowRef.ProjectID,
		WorkflowID: &workflowID,
		TaskID:     string(workflowRef.CurrentNode.TaskID),
		SessionID:  sessionID.String(),
	}
	workflowPromptDone := make(chan error, 1)
	workflowHandle, err := authority.StartAgentExecution(context.Background(), sessionruntime.AgentExecutionRequest{
		Descriptor: descriptor,
		Runtime:    &plan,
		Workflow: &sessionruntime.WorkflowAgentExecution{
			Reference: workflowRef,
			Config: &workflowruntime.CurrentNodeExecutionConfig{
				PromptContract: workflowruntime.PromptContract{
					Instructions: workflowruntime.TaskInstructions{
						CurrentNode: workflowRef.CurrentNode,
						WorkflowID:  workflowRef.WorkflowID,
					},
				},
			},
		},
		Resource: sessionruntime.OpenAgentResource{},
		Runner: func(ctx context.Context, scope sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
			err := registry.PromptPendingScope(scope, request, time.Now().UTC())
			workflowPromptDone <- err
			<-ctx.Done()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("start workflow execution: %v", err)
	}
	if err := <-workflowPromptDone; err != nil {
		t.Fatalf("workflow prompt projection: %v", err)
	}
	t.Run("inbox_refresh_after_prompt_ownership_release", func(t *testing.T) {
		broker := attentionnotify.NewBroker()
		watcher := NewRuntimeRegistry(nil).WithAttentionNotifications(broker, testsetup.SessionNavigationBinding)
		watcher.WithInboxTaskCount(func(context.Context) (uint32, error) {
			snapshots, err := authority.TryWorkflowTaskExecutionSnapshots()
			return uint32(len(snapshots)), err
		})
		reader := subscribeInbox(t, watcher)
		leavePending := errors.New("retain the execution")
		err := authority.WithWorkflowManualMoveSelection(node.TaskID, func(sessionruntime.WorkflowInterruptSelection) error {
			if err := broker.PublishSessionTurnEnd(&attentionpb.SessionTurnEnd{SessionId: sessionID.String(), ProjectId: workflowRef.ProjectID}); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			event, err := reader.Next(ctx)
			if err != nil {
				return err
			}
			if event.GetSessionTurnEnd() == nil {
				return errors.New("a contended count displaced the queued alert")
			}
			return leavePending
		})
		if !errors.Is(err, leavePending) {
			t.Fatal(err)
		}
		// No other alert or prompt change should be needed to obtain the count.
		reader.count(t, 1)
	})
	projected := events.snapshot()
	if len(projected) != 1 {
		t.Fatalf("workflow wake events = %+v, want one", projected)
	}
	event := projected[0]
	if event.ProjectID == nil || *event.ProjectID != workflowRef.ProjectID ||
		event.WorkflowID == nil || *event.WorkflowID != workflowRef.WorkflowID ||
		event.Resource != workflowcontract.EventResourceTask ||
		event.Action != workflowcontract.EventActionQuestionWaiting ||
		event.PrimaryEntityID != string(workflowRef.CurrentNode.TaskID) ||
		len(event.RelatedIDs) != 2 ||
		event.RelatedIDs[0] != sessionID.String() ||
		event.RelatedIDs[1] != string(request.ToolCallID) {
		t.Fatalf("workflow wake event = %+v", event)
	}
	if err := registry.PromptResolvedScope(workflowHandle.Scope(), string(request.ToolCallID)); err != nil {
		t.Fatalf("resolve workflow prompt projection: %v", err)
	}
	projected = events.snapshot()
	if len(projected) != 2 {
		t.Fatalf("workflow prompt events = %+v, want waiting and cleared", projected)
	}
	cleared := projected[1]
	if cleared.ProjectID == nil || *cleared.ProjectID != workflowRef.ProjectID ||
		cleared.WorkflowID == nil || *cleared.WorkflowID != workflowRef.WorkflowID ||
		cleared.Resource != workflowcontract.EventResourceTask ||
		cleared.Action != workflowcontract.EventActionQuestionCleared ||
		cleared.PrimaryEntityID != string(workflowRef.CurrentNode.TaskID) ||
		len(cleared.RelatedIDs) != 2 ||
		cleared.RelatedIDs[0] != sessionID.String() ||
		cleared.RelatedIDs[1] != string(request.ToolCallID) {
		t.Fatalf("workflow cleared event = %+v", cleared)
	}
	failed := request
	failed.ToolCallID = "failed-wake"
	if err := registry.PromptPendingScope(workflowHandle.Scope(), failed, time.Now().UTC()); !errors.Is(err, wakeFailure) {
		t.Fatalf("workflow wake failure: %v", err)
	}
	if pending := registry.ListPendingPrompts(sessionID.String()); len(pending) != 0 {
		t.Fatalf("pending after failed publication: %+v", pending)
	}
	beforeNonWorkflow := len(events.snapshot())
	if err := workflowHandle.Stop(t.Context()); err != nil {
		t.Fatalf("stop workflow execution: %v", err)
	}

	nonWorkflowRequest := request
	nonWorkflowRequest.AttentionTarget = nil
	nonWorkflowPromptDone := make(chan error, 1)
	nonWorkflowHandle, err := authority.StartAgentExecution(context.Background(), sessionruntime.AgentExecutionRequest{
		Descriptor: descriptor,
		Runtime:    &plan,
		Resource:   sessionruntime.ReplaceAgentResource{},
		Runner: func(ctx context.Context, scope sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
			err := registry.PromptPendingScope(scope, nonWorkflowRequest, time.Now().UTC())
			nonWorkflowPromptDone <- err
			<-ctx.Done()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("start non-workflow execution: %v", err)
	}
	if err := <-nonWorkflowPromptDone; err != nil {
		t.Fatalf("non-workflow prompt projection: %v", err)
	}
	if projected := events.snapshot(); len(projected) != beforeNonWorkflow {
		t.Fatalf("non-workflow wake events = %+v, want workflow event only", projected)
	}
	nonWorkflowResource, ok := nonWorkflowHandle.Scope().Resource()
	if !ok {
		t.Fatal("non-workflow execution has no session resource")
	}
	if err := registry.ResourceDraining(context.Background(), registryTestResource(nonWorkflowResource)); err != nil {
		t.Fatalf("drain non-workflow prompt feed: %v", err)
	}
	unpublishedRequest := nonWorkflowRequest
	unpublishedRequest.ToolCallID = "ask-unpublished"
	if err := registry.PromptPendingScope(
		nonWorkflowHandle.Scope(),
		unpublishedRequest,
		time.Now().UTC(),
	); !errors.Is(err, serverapi.ErrStreamUnavailable) {
		t.Fatalf("prompt publication after feed drain = %v, want stream unavailable", err)
	}
	if err := nonWorkflowHandle.Stop(t.Context()); err != nil {
		t.Fatalf("stop non-workflow execution: %v", err)
	}
}
