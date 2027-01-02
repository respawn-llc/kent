package runtimeview

import (
	"context"
	"core/internal/testharness/idfixture"
	"errors"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/protoapi"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
)

const (
	projectionWorkspaceID  = "10000000-0000-4000-8000-000000000001"
	projectionStepID       = "10000000-0000-4000-8000-000000000003"
	projectionParentID     = "10000000-0000-4000-8000-000000000006"
	projectionWorkflowTask = "10000000-0000-4000-8000-000000000008"
	projectionWorkflowID   = "10000000-0000-4000-8000-000000000009"
)

type projectionFastClient struct{}

func (projectionFastClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	return llm.Response{}, errors.New("not implemented")
}

func (projectionFastClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true, SupportsFastMode: true, IsOpenAIFirstParty: true}, nil
}

type projectionUnavailableFastClient struct{}

func (projectionUnavailableFastClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	return llm.Response{}, errors.New("not implemented")
}

func (projectionUnavailableFastClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "azure-openai", SupportsResponsesAPI: true}, nil
}

type projectionBlockingClient struct {
	started chan struct{}
	release chan struct{}
}

func newProjectionBlockingClient() *projectionBlockingClient {
	return &projectionBlockingClient{started: make(chan struct{}), release: make(chan struct{})}
}

func (c *projectionBlockingClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	select {
	case <-c.started:
	default:
		close(c.started)
	}
	select {
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	case <-c.release:
		return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)}}, nil
	}
}

func (c *projectionBlockingClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true, IsOpenAIFirstParty: true}, nil
}

type projectionUsageClient struct{}

func (projectionUsageClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{InputTokens: textutil.Value(900), OutputTokens: textutil.Value(100), WindowTokens: 400_000, ContextUsage: &llm.ContextUsage{Tokens: 900, MeasurementPoint: llm.ContextMeasurementInput}},
	}, nil
}

func (projectionUsageClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true, IsOpenAIFirstParty: true}, nil
}

func newRuntimeViewStore(t *testing.T) *session.Store {
	t.Helper()
	dir := t.TempDir()
	store := newRuntimeViewSession(t, sessiontest.NewMemoryPersistence(session.EventLogVersionV2), dir, projectionWorkspaceID, dir)
	return store
}

func newRuntimeViewEngine(t *testing.T, store *session.Store, client llm.Client, cfg ...runtime.Config) *runtime.Engine {
	t.Helper()
	engineConfig := runtime.Config{Model: "gpt-6-sol"}
	if len(cfg) > 0 {
		engineConfig = cfg[0]
	}
	if engineConfig.ProjectWorkspaceContextReader == nil {
		engineConfig.ProjectWorkspaceContextReader = testsetup.OpenSessionProjectWorkspaceContextReader(t, store)
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	engine, err := runtime.New(store, eventLog, client, tools.NewRegistry(), engineConfig)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	return engine
}

func TestStatusFromRuntimeShowsStoppedGoalAsActive(t *testing.T) {
	client := newProjectionBlockingClient()
	engine := newRuntimeViewEngine(t, newRuntimeViewStore(t), client, runtime.Config{Model: "gpt-6-sol", EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion}})
	if _, err := engine.ApplyGoal(t.Context(), runtime.CurrentGoalSet{Objective: "ship feature", Actor: session.GoalActorUser}, runtime.GoalPreserveRuntime); err != nil {
		t.Fatalf("set goal: %v", err)
	}
	if err := engine.StartGoalLoop(); err != nil {
		t.Fatalf("start goal loop: %v", err)
	}
	<-client.started
	if err := engine.Interrupt(); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	close(client.release)

	status, err := StatusFromRuntime(engine)
	if err != nil {
		t.Fatalf("project runtime status: %v", err)
	}
	if status.GetGoal().GetGoal().GetStatus() != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE {
		t.Fatalf("goal status = %+v, want Active", status.Goal)
	}
}

func TestTranscriptSessionStatusDoesNotAdvertiseUnavailableFastMode(t *testing.T) {
	eng := newRuntimeViewEngine(
		t,
		newRuntimeViewStore(t),
		projectionUnavailableFastClient{},
		runtime.Config{
			Model:           "gpt-6-sol",
			FastModeEnabled: true,
			ThinkingLevel:   "medium",
			CompactionMode:  "auto",
		},
	)

	status, err := TranscriptSessionStatusFromRuntime(eng)
	if err != nil {
		t.Fatalf("TranscriptSessionStatusFromRuntime: %v", err)
	}
	if status.FastModeAvailable {
		t.Fatal("expected transcript status to report fast mode unavailable")
	}
	if status.FastModeEnabled {
		t.Fatal("expected transcript status to disable unavailable fast mode")
	}
	if err := protoapi.Validate(status); err != nil {
		t.Fatalf("transcript session status: %v", err)
	}
}

func TestMainViewFromRuntimeBundlesStatusAndSession(t *testing.T) {
	dir := t.TempDir()
	store, parentSessionID := newRuntimeViewParentAgentChild(t, dir, projectionWorkspaceID, dir)
	if err := store.SetName(textutil.Value("Session Name")); err != nil {
		t.Fatalf("set name: %v", err)
	}
	role := "worker"
	if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: &role}); err != nil {
		t.Fatalf("set continuation context: %v", err)
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	finalAnswer := "final answer"
	finalPhase := session.MessagePhaseFinal
	stepID := projectionStepID
	if _, _, err := eventLog.BorrowTranscriptWriter().AppendRecord(
		&stepID,
		session.MessageRecord{
			Role:    session.MessageRoleAssistant,
			Content: &finalAnswer,
			Phase:   &finalPhase,
		},
	); err != nil {
		t.Fatalf("append assistant message: %v", err)
	}
	eng := newRuntimeViewEngine(t, store, projectionFastClient{}, runtime.Config{
		Model:                   "gpt-6-sol",
		ContextWindowTokens:     400_000,
		SupportedThinkingValues: []string{"high"},
		ProviderCapabilitiesOverride: &llm.ProviderCapabilities{
			ProviderID: "openai", SupportsResponsesAPI: true, SupportsFastMode: true, IsOpenAIFirstParty: true,
		},
	})
	if err := eng.SetThinkingLevel(t.Context(), "high"); err != nil {
		t.Fatalf("set thinking level: %v", err)
	}
	if changed, err := eng.SetFastModeEnabled(true); err != nil {
		t.Fatalf("enable fast mode: %v", err)
	} else if !changed {
		t.Fatal("expected fast mode enable to report changed=true")
	}
	if changed, enabled, err := eng.SetAutoCompactionEnabled(t.Context(), false); err != nil {
		t.Fatalf("disable auto-compaction: %v", err)
	} else if !changed || enabled {
		t.Fatalf("expected auto-compaction disabled, changed=%v enabled=%v", changed, enabled)
	}

	view := mainViewFromRuntimeForTest(t, eng)
	if view.Session.SessionId != store.Meta().SessionID || view.Session.GetSessionName() != "Session Name" {
		t.Fatalf("unexpected session hydration: %+v", view.Session)
	}
	if view.Session.AgentRole == nil || *view.Session.AgentRole != role {
		t.Fatalf("session agent role = %v, want %q", view.Session.AgentRole, role)
	}
	if view.Status.ParentAgentSessionId == nil || *view.Status.ParentAgentSessionId != parentSessionID ||
		view.Status.NavigationTargetSessionId == nil || *view.Status.NavigationTargetSessionId != parentSessionID {
		t.Fatalf("unexpected status hydration: %+v", view.Status)
	}
	if view.Status.ThinkingLevel != "high" || !view.Status.FastModeEnabled || view.Status.AutoCompactionEnabled {
		t.Fatalf("unexpected runtime flags: %+v", view.Status)
	}
	if view.Status.ContextUsage.WindowTokens != 400_000 {
		t.Fatalf("context window tokens = %d, want 400000", view.Status.ContextUsage.WindowTokens)
	}
	if protoapi.RuntimeActivityActiveForControl(view.Activity) {
		t.Fatalf("expected idle activity in idle main view, got %+v", view.Activity)
	}
}

func TestSessionViewFromRuntimeOmitsDefaultAgentRole(t *testing.T) {
	eng := newRuntimeViewEngine(t, newRuntimeViewStore(t), projectionFastClient{})

	view, err := SessionViewFromRuntime(eng)
	if err != nil {
		t.Fatalf("project runtime session: %v", err)
	}
	if view.AgentRole != nil {
		t.Fatalf("session agent role = %v, want nil for default agent", view.AgentRole)
	}
}

func mainViewFromRuntimeForTest(t *testing.T, eng *runtime.Engine) *runtimepb.MainView {
	t.Helper()
	version := &runtimepb.ReadModelVersion{Epoch: "runtimeview-test", Generation: 1, Sequence: 1}
	activity := &runtimepb.Activity{
		State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
		Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		QueueAccepting: true,
	}
	view, err := MainViewFromRuntimeActivity(eng, version, activity)
	if err != nil {
		t.Fatalf("project runtime main view: %v", err)
	}
	return view
}

func TestMainViewFromWorkflowRuntimeIncludesWorkflowStatus(t *testing.T) {
	store := newRuntimeViewStore(t)
	eng := newRuntimeViewEngine(t, store, projectionFastClient{}, runtime.Config{
		Model: "gpt-6-sol",
	})
	binding, err := eng.BindCurrentNodeExecution(
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				Instructions: workflowruntime.TaskInstructions{
					CurrentNode: workflow.CurrentNodeReference{
						TaskID: idfixture.ParseTaskID(projectionWorkflowTask),
						NodeID: workflow.NodeID("10000000-0000-4000-8000-000000000007"),
					},
					WorkflowID: testsetup.WorkflowID(t, "runtimeview-projection"),
				},
			},
			ScopeID: runtimeids.NewExecutionScopeID(),
		},
	)
	if err != nil {
		t.Fatalf("BindCurrentNodeExecution: %v", err)
	}
	t.Cleanup(func() { _ = binding.Close() })
	view := mainViewFromRuntimeForTest(t, eng)
	if view.Status.WorkflowSession == nil {
		t.Fatalf("workflow status = %+v, want active workflow session", view.Status)
	}
	if view.Status.WorkflowSession.TaskId != projectionWorkflowTask || view.Status.WorkflowSession.WorkflowId != testsetup.WorkflowID(t, "runtimeview-projection").String() {
		t.Fatalf("workflow session = %+v, want task/workflow ids", view.Status.WorkflowSession)
	}
}

func TestStatusFromRuntimeUsesResponseUsage(t *testing.T) {
	eng := newRuntimeViewEngine(t, newRuntimeViewStore(t), projectionUsageClient{}, runtime.Config{
		Model:                         "gpt-6-sol",
		ContextWindowTokens:           400_000,
		AutoCompactTokenLimit:         10_000,
		PreSubmitCompactionLeadTokens: textutil.Value(100),
	})
	if _, err := eng.SubmitUserMessage(context.Background(), "prompt"); err != nil {
		t.Fatalf("submit user message: %v", err)
	}
	view, err := StatusFromRuntime(eng)
	if err != nil {
		t.Fatalf("project runtime status: %v", err)
	}
	if view.ContextUsage.UsedTokens != 901 {
		t.Fatalf("projected used tokens=%d, want response baseline plus appended estimate 901", view.ContextUsage.UsedTokens)
	}
}
