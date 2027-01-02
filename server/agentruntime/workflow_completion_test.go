package runtime

import (
	"context"
	"core/internal/testharness/idfixture"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/leases"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
	"core/shared/toolspec"
)

type fakeWorkflowController struct {
	engine                 *Engine
	completed              atomic.Int64
	completeErr            error
	completionDiagnostic   error
	violations             atomic.Int64
	protocolBudgetResets   atomic.Int64
	protocolBudgetResetErr error
	maxHits                atomic.Int64
	mu                     sync.Mutex
	requests               []workflowruntime.AgentCompletionRequest
}

func (c *fakeWorkflowController) bindWorkflowCompletionEngine(engine *Engine) {
	c.engine = engine
}

func (c *fakeWorkflowController) CompleteAgentCurrentNode(_ context.Context, req workflowruntime.AgentCompletionRequest) (workflowruntime.CompletionResult, error) {
	return applyWorkflowCompletionForTest(c.engine, req, func() (workflowruntime.CompletionResult, error) {
		return c.acceptCompletionForTest(req)
	})
}

func (c *fakeWorkflowController) acceptCompletionForTest(
	req workflowruntime.AgentCompletionRequest,
) (workflowruntime.CompletionResult, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	c.mu.Unlock()
	if c.completeErr != nil {
		return workflowruntime.CompletionResult{}, c.completeErr
	}
	c.completed.Add(1)
	return workflowruntime.CompletionResult{
		TransitionID: "transition-applied",
		Diagnostic:   c.completionDiagnostic,
	}, nil
}

func applyWorkflowCompletionForTest(
	engine *Engine,
	req workflowruntime.AgentCompletionRequest,
	commit func() (workflowruntime.CompletionResult, error),
) (workflowruntime.CompletionResult, error) {
	if engine == nil {
		err := errors.New("test Workflow completion controller is not bound to an Engine")
		return workflowruntime.CompletionResult{}, err
	}
	return engine.ApplyWorkflowAgentCompletion(
		req.Provenance.ScopeID,
		req.Provenance.StepID,
		commit,
	)
}

func (c *fakeWorkflowController) RecordProtocolViolation(_ context.Context, req workflowruntime.ViolationRequest) (workflowruntime.ViolationResult, error) {
	count := c.violations.Add(1)
	interrupted := count >= int64(req.MaxCount)
	if interrupted {
		c.maxHits.Add(1)
	}
	return workflowruntime.ViolationResult{Count: count, Interrupted: interrupted}, nil
}

func (c *fakeWorkflowController) ResetProtocolViolationBudget(runtimeids.ExecutionScopeID) error {
	if c.protocolBudgetResetErr != nil {
		return c.protocolBudgetResetErr
	}
	c.violations.Store(0)
	c.protocolBudgetResets.Add(1)
	return nil
}

func (c *fakeWorkflowController) completionRequests() []workflowruntime.AgentCompletionRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]workflowruntime.AgentCompletionRequest(nil), c.requests...)
}

type fakeTaskAwarenessSource struct {
	awareness workflowruntime.TaskAwareness
	err       error
	calls     atomic.Int64
}

func (c *fakeTaskAwarenessSource) TaskAwareness(context.Context, runtimeids.TaskID) (workflowruntime.TaskAwareness, error) {
	c.calls.Add(1)
	if c.err != nil {
		return workflowruntime.TaskAwareness{}, c.err
	}
	return c.awareness, nil
}

func TestSubmitWorkflowTurnFlushesTerminalBackgroundNotice(t *testing.T) {
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	client := &hookClient{response: commentaryResponse(
		"complete",
		completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
	)}
	engine := mustNewWorkflowTestEngine(
		t,
		store,
		client,
		testWorkflowConfig(controller, config.WorkflowCompletionModeTool),
		Config{},
	)

	engine.HandleBackgroundShellUpdate(BackgroundShellEvent{
		Type:       BackgroundShellEventCompleted,
		ID:         "background-race",
		State:      "completed",
		NoticeText: "Background shell completed.",
	})

	if _, err := engine.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("workflow turn: %v", err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("model calls = %d, want one workflow turn", len(client.calls))
	}
	for _, message := range requestMessages(client.calls[0]) {
		if message.MessageType != nil && *message.MessageType == llm.MessageTypeBackgroundNotice {
			return
		}
	}
	t.Fatalf("workflow request omitted terminal background notice: %+v", client.calls[0])
}

func TestSubmitWorkflowTurnReturnsCompletionDiagnosticWithoutTurnFailure(t *testing.T) {
	diagnostic := errors.New("completion event publication failed")
	controller := &fakeWorkflowController{completionDiagnostic: diagnostic}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateTestSession(t),
		&fakeClient{responses: []llm.Response{commentaryResponse(
			"complete",
			completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
		)}},
		testWorkflowConfig(controller, config.WorkflowCompletionModeTool),
		Config{},
	)

	result, err := engine.SubmitWorkflowTurn(context.Background())
	if err != nil {
		t.Fatalf("SubmitWorkflowTurn: %v", err)
	}
	if result.Completion == nil || !errors.Is(result.Completion.Diagnostic, diagnostic) {
		t.Fatalf("turn completion = %+v, want accepted diagnostic %v", result.Completion, diagnostic)
	}
	if got := controller.violations.Load(); got != 0 {
		t.Fatalf("protocol violations = %d, want zero", got)
	}
	terminal := engine.workflowCompletion()
	if terminal == nil || !errors.Is(terminal.Diagnostic, diagnostic) {
		t.Fatalf("terminal state = %+v, want accepted diagnostic", terminal)
	}
}

func TestWorkflowCompletionSourcesReturnCanonicalExactTerminalSnapshot(t *testing.T) {
	diagnostic := errors.New("completion observer failed")
	for _, test := range []struct {
		name     string
		mode     config.WorkflowCompletionMode
		response llm.Response
	}{
		{
			name: "tool",
			mode: config.WorkflowCompletionModeTool,
			response: commentaryResponse(
				"complete",
				completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
			),
		},
		{
			name:     "structured",
			mode:     config.WorkflowCompletionModeStructuredOutput,
			response: structuredFinalResponse(`{"commentary":"complete","summary":"done"}`),
		},
		{
			name:     "unstructured",
			mode:     config.WorkflowCompletionModeUnstructured,
			response: structuredFinalResponse(`{"commentary":"complete","summary":"done"}`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := testWorkflowConfig(nil, test.mode)
			controller := &fakeWorkflowController{
				completionDiagnostic: diagnostic,
			}
			cfg.Controller = controller
			engine := mustNewWorkflowTestEngine(
				t,
				mustCreateTestSession(t),
				&fakeClient{responses: []llm.Response{test.response}},
				cfg,
				Config{},
			)

			result, err := engine.SubmitWorkflowTurn(context.Background())
			if err != nil {
				t.Fatalf("SubmitWorkflowTurn: %v", err)
			}
			terminal := engine.workflowCompletion()
			if terminal == nil ||
				terminal.TransitionID != "transition-applied" ||
				!errors.Is(terminal.Diagnostic, diagnostic) {
				t.Fatalf("terminal snapshot = %+v, want one exact %s completion", terminal, test.mode)
			}
			if result.Completion == nil ||
				result.Completion.TransitionID != terminal.TransitionID ||
				!errors.Is(result.Completion.Diagnostic, terminal.Diagnostic) {
				t.Fatalf("turn result = %+v, want canonical terminal snapshot %+v", result, terminal)
			}
		})
	}
}

type workflowSteeringClient struct {
	started  chan struct{}
	release  chan struct{}
	mu       sync.Mutex
	requests []llm.Request
}

func newWorkflowSteeringClient() *workflowSteeringClient {
	return &workflowSteeringClient{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *workflowSteeringClient) Generate(_ context.Context, request llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	c.requests = append(c.requests, request)
	call := len(c.requests)
	c.mu.Unlock()
	if call == 1 {
		close(c.started)
		<-c.release
		return encryptedReasoningOnlyResponse("rs_workflow"), nil
	}
	return commentaryResponse("complete", completeNodeCall("call-complete", json.RawMessage(`{"commentary":"done","summary":"done"}`))), nil
}

func (c *workflowSteeringClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true}, nil
}

func (c *workflowSteeringClient) Requests() []llm.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]llm.Request(nil), c.requests...)
}

type countingTool struct {
	name  toolspec.ID
	count atomic.Int64
}

func (t *countingTool) Call(_ context.Context, c tools.Call) (tools.Result, error) {
	t.count.Add(1)
	return tools.Result{CallID: c.ID, Name: c.Name, Output: json.RawMessage(`{"ok":true}`)}, nil
}

type externalCompletionTool struct {
	complete func() error
	count    atomic.Int64
}

func (t *externalCompletionTool) Call(_ context.Context, c tools.Call) (tools.Result, error) {
	t.count.Add(1)
	if t.complete != nil {
		if err := t.complete(); err != nil {
			return tools.ErrorResult(c, err.Error()), nil
		}
	}
	return tools.Result{CallID: c.ID, Name: c.Name, Output: json.RawMessage(`{"completed":true}`)}, nil
}

func bindExternalAgentCompletion(
	t *testing.T,
	engine *Engine,
	controller *fakeWorkflowController,
	scopeID runtimeids.ExecutionScopeID,
) func() error {
	t.Helper()
	return func() error {
		run := engine.ActiveRun()
		if run == nil {
			return errors.New("test Agent completion has no active Run")
		}
		stepID, err := runtimeids.ParseStepID(run.StepID)
		if err != nil {
			return err
		}
		_, completionErr := engine.ApplyWorkflowAgentCompletion(scopeID, stepID, func() (workflowruntime.CompletionResult, error) {
			return controller.acceptCompletionForTest(workflowruntime.AgentCompletionRequest{
				Provenance: workflowruntime.AgentCompletionProvenance{
					ScopeID: scopeID,
					StepID:  stepID,
				},
				SessionID: runtimeids.NewSessionID(),
			})
		})
		return completionErr
	}
}

func testWorkflowConfig(controller workflowruntime.Controller, mode config.WorkflowCompletionMode) *workflowruntime.CurrentNodeExecutionConfig {
	return &workflowruntime.CurrentNodeExecutionConfig{
		PromptContract: workflowruntime.PromptContract{
			Contract: workflowruntime.CompletionContract{
				Transitions: []workflow.CompletionTransition{{
					ID:          "done",
					DisplayName: "Done",
					Parameters:  []workflow.Parameter{{Key: "summary", Description: "Summary of work."}},
				}},
			},
			CompletionMode: workflowruntime.CompletionMode(mode),
			Instructions: workflowruntime.TaskInstructions{
				CurrentNode: workflow.CurrentNodeReference{
					TaskID: idfixture.TaskID("task-1"),
					NodeID: "node-1",
				},
				TaskShortID:      "BUI-1",
				TaskTitle:        "Workflow task",
				TaskBody:         "Task body.",
				WorkflowID:       testsetup.WorkflowIDValue("runtime-workflow"),
				WorkflowName:     "Release preparation",
				NodeKey:          "agent",
				NodeDisplayName:  "Agent",
				ContextMode:      "new_session",
				TransitionPrompt: "Do node work.",
			},
		},
		ScopeID:                      runtimeids.NewExecutionScopeID(),
		MaxInvalidCompletionAttempts: 2,
		Controller:                   controller,
	}
}

func completeNodeCall(id string, input json.RawMessage) llm.ToolCall {
	return llm.ToolCall{ID: runtimeids.ToolCallID(id), Name: string(toolspec.ToolCompleteNode), Input: input}
}

func structuredFinalResponse(content string) llm.Response {
	return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(content), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}}
}

func compatibleResponsesCapabilities() llm.ProviderCapabilities {
	return llm.ProviderCapabilities{
		ProviderID:           "openai-compatible",
		SupportsResponsesAPI: true,
		IsOpenAIFirstParty:   false,
	}
}

func compatiblePhaseAbsentResponse(content string) llm.Response {
	return llm.Response{
		Assistant:     llm.Message{Role: llm.RoleAssistant, Content: textutil.OptionalTrimmedString(content)},
		ProviderPhase: llm.AbsentProviderPhase(),
		Usage:         llm.Usage{WindowTokens: 200000},
	}
}

func compatibleFinalResponse(content string) llm.Response {
	return llm.Response{
		Assistant:     llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(content), Phase: textutil.Value(llm.MessagePhaseFinal)},
		ProviderPhase: llm.FinalProviderPhase(),
		Usage:         llm.Usage{WindowTokens: 200000},
	}
}

func compatibleCommentaryResponse(content string, toolCalls ...llm.ToolCall) llm.Response {
	return llm.Response{
		Assistant:     llm.Message{Role: llm.RoleAssistant, Content: textutil.OptionalTrimmedString(content), Phase: textutil.Value(llm.MessagePhaseCommentary), ToolCalls: toolCalls},
		ProviderPhase: llm.CommentaryProviderPhase(),
		ToolCalls:     toolCalls,
		Usage:         llm.Usage{WindowTokens: 200000},
	}
}

func TestPhaseProtocolRejectsInconsistentProviderAndLegacyPhaseFacts(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	client := &fakeClient{
		caps: compatibleResponsesCapabilities(),
		responses: []llm.Response{{
			Assistant:     llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseCommentary)},
			ProviderPhase: llm.FinalProviderPhase(),
			Usage:         llm.Usage{WindowTokens: 200000},
		}},
	}
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{})

	_, err := eng.SubmitUserMessage(context.Background(), "run")
	if err == nil {
		t.Fatal("expected inconsistent provider and legacy phase facts to fail")
	}
}

func TestWorkflowToolModeExposesCompleteNodeDespiteEnabledTools(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
	eng := mustNewWorkflowTestEngine(t, store, &fakeClient{}, workflowCfg, Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	req, err := eng.buildRequest(context.Background(), nil, true)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	toolsByName := map[string]llm.Tool{}
	for _, tool := range req.Tools {
		toolsByName[tool.Name] = tool
	}
	if _, ok := toolsByName[string(toolspec.ToolCompleteNode)]; !ok {
		t.Fatalf("complete_node not advertised, tools=%+v", req.Tools)
	}
	if _, ok := toolsByName[string(toolspec.ToolExecCommand)]; ok {
		t.Fatalf("exec_command should not be re-added from role tools, tools=%+v", req.Tools)
	}
	if req.ToolChoiceMode != llm.ToolChoiceModeRequired {
		t.Fatalf("tool choice mode = %q, want required", req.ToolChoiceMode)
	}
}

func TestCompleteNodeNotAdvertisedOutsideWorkflow(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolCompleteNode},
	})
	req, err := eng.buildRequest(context.Background(), nil, true)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	for _, tool := range req.Tools {
		if tool.Name == string(toolspec.ToolCompleteNode) {
			t.Fatalf("complete_node advertised outside workflow: %+v", req.Tools)
		}
	}
	if req.ToolChoiceMode != llm.ToolChoiceModeAutomatic {
		t.Fatalf("tool choice mode = %q, want automatic", req.ToolChoiceMode)
	}
}

func TestWorkflowGenerationToolChoiceMatchesEffectiveCompletionMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode config.WorkflowCompletionMode
		want llm.ToolChoiceMode
	}{
		{name: "structured output", mode: config.WorkflowCompletionModeStructuredOutput, want: llm.ToolChoiceModeAutomatic},
		{name: "tool", mode: config.WorkflowCompletionModeTool, want: llm.ToolChoiceModeRequired},
		{name: "shell command", mode: config.WorkflowCompletionModeShellCommand, want: llm.ToolChoiceModeRequired},
		{name: "unstructured output", mode: config.WorkflowCompletionModeUnstructured, want: llm.ToolChoiceModeAutomatic},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateTestSession(t)
			eng := mustNewWorkflowTestEngine(t, store, &fakeClient{}, testWorkflowConfig(&fakeWorkflowController{}, tt.mode), Config{
				EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
			})
			req, err := eng.buildRequest(context.Background(), nil, true)
			if err != nil {
				t.Fatalf("buildRequest: %v", err)
			}
			if req.ToolChoiceMode != tt.want {
				t.Fatalf("tool choice mode = %q, want %q", req.ToolChoiceMode, tt.want)
			}
		})
	}
}

func TestWorkflowRequiredToolChoiceIncludesLocalAndHostedTools(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	client := &fakeClient{}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t,
		tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}},
		tools.HandlerRegistration{ID: toolspec.ToolWebSearch, Handler: fakeTool{name: toolspec.ToolWebSearch}},
	), Config{
		Model:         "gpt-6-sol",
		EnabledTools:  []toolspec.ID{toolspec.ToolExecCommand, toolspec.ToolWebSearch},
		WebSearchMode: "native",
	})
	publishTestWorkflowExecution(t, eng, testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeShellCommand))
	req, err := eng.buildRequest(context.Background(), nil, true)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	if req.ToolChoiceMode != llm.ToolChoiceModeRequired || !req.EnableNativeWebSearch {
		t.Fatalf("tool controls = mode:%q web_search:%t", req.ToolChoiceMode, req.EnableNativeWebSearch)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != string(toolspec.ToolExecCommand) {
		t.Fatalf("local tools = %+v, want exec_command", req.Tools)
	}
}

func TestWorkflowRequiredToolChoiceAcceptsHostedWebSearchOnly(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t,
		tools.HandlerRegistration{ID: toolspec.ToolWebSearch, Handler: fakeTool{name: toolspec.ToolWebSearch}},
	), Config{
		Model:         "gpt-6-sol",
		EnabledTools:  []toolspec.ID{toolspec.ToolWebSearch},
		WebSearchMode: "native",
	})
	publishTestWorkflowExecution(t, eng, testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeShellCommand))
	req, err := eng.buildRequest(context.Background(), nil, true)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	if len(req.Tools) != 0 || !req.EnableNativeWebSearch || req.ToolChoiceMode != llm.ToolChoiceModeRequired {
		t.Fatalf("request = %+v, want hosted-only required tools", req)
	}
}

func TestWorkflowRequiredToolChoiceRejectsEmptyEffectiveToolSet(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
	})
	publishTestWorkflowExecution(t, eng, testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeShellCommand))
	_, err := eng.buildRequest(context.Background(), nil, true)
	if !errors.Is(err, llm.ErrInvalidRequest) {
		t.Fatalf("buildRequest() error = %v, want ErrInvalidRequest", err)
	}
}

func TestWorkflowRequiredToolChoiceRejectsNonResponsesAdapter(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	client := &fakeClient{caps: llm.ProviderCapabilities{
		ProviderID:           "anthropic",
		SupportsResponsesAPI: false,
	}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeShellCommand), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
	})
	_, err := eng.buildRequest(context.Background(), nil, true)
	if !errors.Is(err, llm.ErrUnsupportedToolChoicePolicy) {
		t.Fatalf("buildRequest() error = %v, want ErrUnsupportedToolChoicePolicy", err)
	}
}

func TestAcceptedLiveWorkflowSteeringKeepsConfiguredToolChoice(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                   string
		useAutomaticToolChoice bool
		want                   llm.ToolChoiceMode
	}{
		{name: "required", want: llm.ToolChoiceModeRequired},
		{name: "automatic", useAutomaticToolChoice: true, want: llm.ToolChoiceModeAutomatic},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testAcceptedLiveWorkflowSteeringToolChoice(t, test.useAutomaticToolChoice, test.want)
			})
		})
	}
}

func testAcceptedLiveWorkflowSteeringToolChoice(t *testing.T, useAutomaticToolChoice bool, want llm.ToolChoiceMode) {
	t.Helper()
	store := mustCreateTestSession(t)
	client := newWorkflowSteeringClient()
	releaseClient := sync.OnceFunc(func() { close(client.release) })
	defer releaseClient()
	workflowConfig := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
	workflowConfig.UseAutomaticToolChoice = useAutomaticToolChoice
	eng := mustNewWorkflowTestEngine(t, store, client, workflowConfig, Config{
		EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
	})
	submitDone := make(chan error, 1)
	go func() {
		_, err := eng.SubmitWorkflowTurn(context.Background())
		submitDone <- err
	}()
	select {
	case <-client.started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for active workflow request")
	}
	queued, err := eng.Steer(context.Background(), "steer active workflow", nil)
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	releaseClient()
	if queued.ID == "" {
		t.Fatal("expected accepted live steering to queue on active workflow")
	}
	if err := <-submitDone; err != nil {
		t.Fatalf("SubmitWorkflowTurn: %v", err)
	}
	requests := client.Requests()
	if len(requests) != 2 {
		t.Fatalf("requests = %+v, want initial and steered turns", requests)
	}
	for i, request := range requests {
		if request.ToolChoiceMode != want {
			t.Fatalf("request %d tool choice mode = %q, want %q", i, request.ToolChoiceMode, want)
		}
	}
	foundSteer := false
	for _, message := range requestMessages(requests[1]) {
		if message.Role == llm.RoleUser && messageContent(message) == "steer active workflow" {
			foundSteer = true
		}
	}
	if !foundSteer {
		t.Fatalf("steered user message missing from second request: %+v", requestMessages(requests[1]))
	}
}

func TestWorkflowModePromptInjectedWithoutHeadlessOrUserPrompt(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{commentaryResponse("complete",
		llm.ToolCall{
			ID:    "call_complete",
			Name:  string(toolspec.ToolCompleteNode),
			Input: json.RawMessage(`{"commentary":"complete","summary":"done"}`),
		},
	)}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeTool), Config{
		HeadlessMode: true,
	})
	if _, err := eng.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("submit: %v", err)
	}
	assertModelCallCount(t, client, 1)
	messages := requestMessages(client.calls[0])
	workflowIdx := -1
	for idx, msg := range messages {
		if msg.Role == llm.RoleDeveloper && msg.MessageType != nil && *msg.MessageType == llm.MessageTypeWorkflowMode {
			workflowIdx = idx
		}
	}
	if workflowIdx < 0 {
		t.Fatalf("workflow prompt missing: messages=%+v", messages)
	}
	for _, msg := range messages {
		if msg.Role == llm.RoleDeveloper && msg.MessageType != nil && *msg.MessageType == llm.MessageTypeHeadlessMode {
			t.Fatalf("headless prompt should not be injected during workflow runs: %+v", messages)
		}
		if msg.Role == llm.RoleUser {
			t.Fatalf("workflow run should not inject user prompt: %+v", messages)
		}
	}
}

func TestWorkflowModePromptResumedCurrentNodeMessageSkipsTaskAwarenessQueryAndRewrite(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	counter := &fakeTaskAwarenessSource{awareness: workflowruntime.TaskAwareness{CommentCount: 2, UnsatisfiedDependencyCount: 1}}
	workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
	workflowCfg.TaskAwarenessSource = counter
	workflowCfg.TaskPromptDelivery = workflowruntime.TaskPromptDeliveryResume
	promptIdentity := workflowruntime.CurrentNodePromptIdentity(workflowCfg.Instructions.CurrentNode)
	if _, _, err := appendTestEvent(t, store, "seed", llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeWorkflowMode), SourcePath: textutil.Value(promptIdentity), Content: textutil.Value("existing workflow instructions")}); err != nil {
		t.Fatalf("seed workflow message: %v", err)
	}
	client := &fakeClient{responses: []llm.Response{commentaryResponse("complete",
		completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
	)}}
	eng := mustNewWorkflowTestEngine(t, store, client, workflowCfg, Config{})
	if _, err := eng.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := counter.calls.Load(); got != 0 {
		t.Fatalf("TaskAwareness calls = %d, want 0", got)
	}
	workflowMessages := workflowPromptMessages(requestMessages(client.calls[0]))
	if len(workflowMessages) != 1 || messageContent(workflowMessages[0]) != "existing workflow instructions" {
		t.Fatalf("workflow messages = %+v, want only the existing current-node prompt", workflowMessages)
	}
	before := eng.transcriptState.SnapshotItems()
	counter.awareness.UnsatisfiedDependencyCount = 7
	if err := eng.steerWorkflowModeIfNeeded(context.Background(), "dependency-change"); err != nil {
		t.Fatalf("prepare same-assignment follow-up: %v", err)
	}
	if got := counter.calls.Load(); got != 0 {
		t.Fatalf("TaskAwareness calls after dependency change = %d, want 0", got)
	}
	if after := eng.transcriptState.SnapshotItems(); !reflect.DeepEqual(after, before) {
		t.Fatalf("dependency change rewrote model-visible history: before=%+v after=%+v", before, after)
	}
}

func TestHistoricalWorkflowAssignmentResume(t *testing.T) {
	for _, tc := range []struct {
		node, branch string
		same         bool
	}{
		{"node", "review", true},
		{"other", "review", false},
		{"node", "build", false},
	} {
		t.Run(tc.node+"/"+tc.branch, func(t *testing.T) {
			store := mustCreateFileTestSession(t)
			cfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
			cfg.TaskPromptDelivery = workflowruntime.TaskPromptDeliveryResume
			ref := mustTestCurrentNodeReference(t, "task", "node", new(workflow.TransitionBranchKey("review")))
			cfg.Instructions.CurrentNode = ref
			key := "workflow-current-node/task-" + ref.TaskID.String() + "/" + tc.node + "/branch/" + tc.branch
			if _, _, err := appendTestEvent(t, store, "seed", llm.Message{
				Role: llm.RoleDeveloper, MessageType: new(llm.MessageTypeWorkflowMode),
				SourcePath: &key, Content: &key,
			}); err != nil {
				t.Fatal(err)
			}
			client := &fakeClient{responses: []llm.Response{commentaryResponse("complete",
				completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
			)}}
			engine := mustNewWorkflowTestEngine(t, store, client, cfg, Config{})
			if _, err := engine.SubmitWorkflowTurn(t.Context()); err != nil {
				t.Fatal(err)
			}
			messages := workflowPromptMessages(requestMessages(client.calls[0]))
			want := 2
			if tc.same {
				want = 1
			}
			if len(messages) != want || messageContent(messages[0]) != key {
				t.Fatalf("got %d assignment messages, want %d with original history", len(messages), want)
			}
		})
	}
}

func TestWorkflowModePromptResumeRestoresMissingCurrentNodeAssignmentBeforeModelRequest(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	if _, _, err := appendTestEvent(t, store, "seed", llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeAgentsMD),
		Content:     textutil.Value("existing base context"),
	}); err != nil {
		t.Fatalf("seed base context: %v", err)
	}
	counter := &fakeTaskAwarenessSource{
		awareness: workflowruntime.TaskAwareness{CommentCount: 2},
	}
	workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
	workflowCfg.TaskAwarenessSource = counter
	workflowCfg.TaskPromptDelivery = workflowruntime.TaskPromptDeliveryResume
	providerSawAssignment := false
	client := &hookClient{
		response: commentaryResponse(
			"complete",
			completeNodeCall(
				"call_complete",
				json.RawMessage(`{"commentary":"complete","summary":"done"}`),
			),
		),
		beforeReturn: func() error {
			assignment, err := store.ActiveWorkflowAssignmentIdentity()
			if err != nil {
				return err
			}
			if assignment == nil || *assignment != workflowruntime.CurrentNodePromptIdentity(workflowCfg.Instructions.CurrentNode) {
				return errors.New("provider request observed before Workflow assignment commit")
			}
			providerSawAssignment = true
			return nil
		},
	}
	eng := mustNewWorkflowTestEngine(t, store, client, workflowCfg, Config{})
	before := eng.transcriptState.SnapshotItems()

	if _, err := eng.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("submit resumed workflow turn: %v", err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("model calls = %d, want 1", len(client.calls))
	}
	if !providerSawAssignment {
		t.Fatal("provider request did not observe the committed Workflow assignment")
	}
	if after := eng.transcriptState.SnapshotItems(); reflect.DeepEqual(after, before) {
		t.Fatal("Resume did not restore the missing assignment before model work")
	}
	assignments := workflowPromptMessages(requestMessages(client.calls[0]))
	if len(assignments) != 1 ||
		assignments[0].SourcePath == nil ||
		*assignments[0].SourcePath != workflowruntime.CurrentNodePromptIdentity(workflowCfg.Instructions.CurrentNode) {
		t.Fatalf("resumed workflow assignments = %+v, want one exact Current Node assignment", assignments)
	}
	if got := counter.calls.Load(); got != 1 {
		t.Fatalf("TaskAwareness calls = %d, want one restored assignment", got)
	}
	assignment, err := store.ActiveWorkflowAssignmentIdentity()
	if err != nil {
		t.Fatalf("load restored assignment projection: %v", err)
	}
	if assignment == nil || *assignment != *assignments[0].SourcePath {
		t.Fatalf("restored assignment projection = %+v, want request assignment", assignment)
	}
}

func TestWorkflowModePromptResumeRetriesAssignmentPersistenceBeforeProvider(t *testing.T) {
	t.Parallel()
	cause := errors.New("workflow assignment persistence failed")
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	if _, _, err := appendTestEvent(t, store, "seed", llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeAgentsMD),
		Content:     textutil.Value("existing base context"),
	}); err != nil {
		t.Fatalf("seed base context: %v", err)
	}
	workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
	workflowCfg.TaskPromptDelivery = workflowruntime.TaskPromptDeliveryResume
	client := &fakeClient{responses: []llm.Response{commentaryResponse(
		"complete",
		completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
	)}}
	eng := mustNewWorkflowTestEngine(t, store, client, workflowCfg, Config{})
	beforeAssignments := workflowModeRecordCount(t, store)
	gate.FailNext(cause)

	if _, err := eng.SubmitWorkflowTurn(context.Background()); !errors.Is(err, cause) {
		t.Fatalf("first resumed workflow turn error = %v, want %v", err, cause)
	}
	assertModelCallCount(t, client, 0)
	afterFailureAssignments := workflowModeRecordCount(t, store)
	if afterFailureAssignments < beforeAssignments || afterFailureAssignments > beforeAssignments+1 {
		t.Fatalf("Workflow assignment records after failed Resume = %d, want %d or %d", afterFailureAssignments, beforeAssignments, beforeAssignments+1)
	}
	assignmentAfterFailure, err := store.ActiveWorkflowAssignmentIdentity()
	if err != nil {
		t.Fatalf("load failed assignment projection: %v", err)
	}
	if assignmentAfterFailure != nil &&
		*assignmentAfterFailure != workflowruntime.CurrentNodePromptIdentity(workflowCfg.Instructions.CurrentNode) {
		t.Fatalf("failed assignment projection = %+v, want absent or exact Current Node assignment", assignmentAfterFailure)
	}

	if _, err := eng.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("retry resumed workflow turn: %v", err)
	}
	assertModelCallCount(t, client, 1)
	wantAfterRetry := afterFailureAssignments
	if assignmentAfterFailure == nil {
		wantAfterRetry++
	}
	if got := workflowModeRecordCount(t, store); got != wantAfterRetry {
		t.Fatalf("Workflow assignment records after retry = %d, want %d", got, wantAfterRetry)
	}
	assignment, err := store.ActiveWorkflowAssignmentIdentity()
	if err != nil {
		t.Fatalf("load retried assignment projection: %v", err)
	}
	if assignment == nil || *assignment != workflowruntime.CurrentNodePromptIdentity(workflowCfg.Instructions.CurrentNode) {
		t.Fatalf("retried assignment projection = %+v, want exact Current Node assignment", assignment)
	}
}

func TestWorkflowModePromptSameNodeReentryRefreshesAssignment(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	counter := &fakeTaskAwarenessSource{awareness: workflowruntime.TaskAwareness{CommentCount: 2, UnsatisfiedDependencyCount: 1}}
	workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
	workflowCfg.TaskAwarenessSource = counter
	promptIdentity := workflowruntime.CurrentNodePromptIdentity(workflowCfg.Instructions.CurrentNode)
	if _, _, err := appendTestEvent(t, store, "seed", llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeWorkflowMode), SourcePath: textutil.Value(promptIdentity), Content: textutil.Value("previous assignment instructions")}); err != nil {
		t.Fatalf("seed workflow message: %v", err)
	}
	client := &fakeClient{responses: []llm.Response{commentaryResponse("complete",
		completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
	)}}
	eng := mustNewWorkflowTestEngine(t, store, client, workflowCfg, Config{})
	if _, err := eng.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := counter.calls.Load(); got != 1 {
		t.Fatalf("TaskAwareness calls = %d, want one refreshed assignment prompt", got)
	}
	if err := eng.steerWorkflowModeIfNeeded(context.Background(), "same-assignment-follow-up"); err != nil {
		t.Fatalf("prepare same-assignment follow-up: %v", err)
	}
	if got := counter.calls.Load(); got != 1 {
		t.Fatalf("TaskAwareness calls after same-assignment follow-up = %d, want one", got)
	}
}

func TestWorkflowModeInitialAssignmentQueriesTaskAwarenessOnlyForNewInstructions(t *testing.T) {
	t.Parallel()
	source := &fakeTaskAwarenessSource{awareness: workflowruntime.TaskAwareness{
		UnsatisfiedDependencyCount: 2,
	}}
	workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeTool)
	workflowCfg.TaskAwarenessSource = source
	eng := mustNewWorkflowTestEngine(t, mustCreateTestSession(t), &fakeClient{}, workflowCfg, Config{})

	if err := withActiveTestRun(t, eng, ActiveKindUserTurn, func(_ context.Context, initialStepID string) error {
		return eng.steerWorkflowModeIfNeeded(context.Background(), initialStepID)
	}); err != nil {
		t.Fatalf("prepare initial assignment: %v", err)
	}
	if err := withActiveTestRun(t, eng, ActiveKindUserTurn, func(_ context.Context, followUpStepID string) error {
		return eng.steerWorkflowModeIfNeeded(context.Background(), followUpStepID)
	}); err != nil {
		t.Fatalf("prepare same-assignment follow-up: %v", err)
	}
	if got := source.calls.Load(); got != 1 {
		t.Fatalf("TaskAwareness calls = %d, want one for the selected initial instruction", got)
	}
}

func workflowPromptMessages(messages []llm.Message) []llm.Message {
	out := []llm.Message{}
	for _, msg := range messages {
		if msg.Role == llm.RoleDeveloper && msg.MessageType != nil && *msg.MessageType == llm.MessageTypeWorkflowMode {
			out = append(out, msg)
		}
	}
	return out
}

func TestWorkflowStructuredModeUsesStructuredOutput(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeStructuredOutput)
	client := &fakeClient{responses: []llm.Response{structuredFinalResponse(`{"commentary":"complete","summary":"done"}`)}}
	eng := mustNewWorkflowTestEngine(t, store, client, workflowCfg, Config{})
	if _, err := eng.SubmitUserMessage(context.Background(), "node prompt"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	assertModelCallCount(t, client, 1)
	req := client.calls[0]
	if req.StructuredOutput == nil {
		t.Fatal("expected structured output")
	}
	messages := requestMessages(req)
	workflowIdx := -1
	for idx, msg := range messages {
		if msg.Role == llm.RoleDeveloper && msg.MessageType != nil && *msg.MessageType == llm.MessageTypeWorkflowMode {
			workflowIdx = idx
		}
	}
	if workflowIdx < 0 {
		t.Fatalf("workflow prompt missing from structured-output request: %+v", messages)
	}
	for _, tool := range req.Tools {
		if tool.Name == string(toolspec.ToolCompleteNode) {
			t.Fatalf("complete_node advertised in structured mode: %+v", req.Tools)
		}
	}
}

func TestWorkflowRuntimeRejectsUnresolvedCompletionMode(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	client := &fakeClient{caps: llm.ProviderCapabilities{ProviderID: "legacy"}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(&fakeWorkflowController{}, config.WorkflowCompletionModeAuto), Config{
		Model: "legacy",
	})
	_, err := eng.buildRequest(context.Background(), nil, true)
	if err == nil {
		t.Fatal("expected unresolved completion mode error")
	}
}

func TestWorkflowShellAndUnstructuredModesOmitDynamicCompletionMetadata(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode config.WorkflowCompletionMode
	}{
		{name: "shell command", mode: config.WorkflowCompletionModeShellCommand},
		{name: "unstructured output", mode: config.WorkflowCompletionModeUnstructured},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateTestSession(t)
			workflowCfg := testWorkflowConfig(&fakeWorkflowController{}, tt.mode)
			workflowCfg.Contract.Transitions[0].Parameters = append(workflowCfg.Contract.Transitions[0].Parameters, workflow.Parameter{Key: "details", Description: "Detailed evidence."})
			eng := mustNewWorkflowTestEngine(t, store, &fakeClient{}, workflowCfg, Config{
				EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
			})
			var stepID string
			if err := withActiveTestRun(t, eng, ActiveKindUserTurn, func(_ context.Context, activeStepID string) error {
				stepID = activeStepID

				return eng.ensureMetaContextForRequest(context.Background(), stepID)
			}); err != nil {
				t.Fatalf("ensure meta context: %v", err)
			}
			req, err := eng.buildRequest(context.Background(), nil, true)
			if err != nil {
				t.Fatalf("buildRequest: %v", err)
			}
			if req.StructuredOutput != nil {
				t.Fatalf("%s request has structured output: %+v", tt.name, req.StructuredOutput)
			}
			for _, tool := range req.Tools {
				if tool.Name == string(toolspec.ToolCompleteNode) {
					t.Fatalf("%s request advertised complete_node: %+v", tt.name, req.Tools)
				}
			}
		})
	}
}

func TestWorkflowMixedCompleteNodeRunsSideEffects(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	sideEffect := &countingTool{name: toolspec.ToolExecCommand}
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("mixed",
			completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
			llm.ToolCall{ID: "call_shell", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"echo side-effect"}`)},
		),
		commentaryResponse("complete", completeNodeCall("call_complete_2", json.RawMessage(`{"commentary":"complete","summary":"done"}`))),
	}}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: sideEffect}), Config{})
	publishTestWorkflowExecution(t, eng, testWorkflowConfig(controller, config.WorkflowCompletionModeTool))
	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := sideEffect.count.Load(); got != 1 {
		t.Fatalf("side-effect tool executions = %d, want 1", got)
	}
	if got := controller.completed.Load(); got != 1 {
		t.Fatalf("completions = %d, want 1", got)
	}
	if got := controller.violations.Load(); got != 0 {
		t.Fatalf("violations = %d, want 0", got)
	}
}

func TestWorkflowTerminalCompleteNodePersistsHostedToolResults(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("complete"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		ToolCalls: []llm.ToolCall{
			completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
		},
		OutputItems: []llm.ResponseItem{
			{
				Type:   llm.ResponseItemTypeFunctionCall,
				ID:     textutil.Value("call_complete"),
				CallID: textutil.Value("call_complete"),
			},
			{
				Type: llm.ResponseItemTypeOther,
				Raw:  json.RawMessage(`{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"kent cli"}}`),
			},
		},
		Usage: llm.Usage{WindowTokens: 200000},
	}}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeTool), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolExecCommand, toolspec.ToolWebSearch},
	})

	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := controller.completed.Load(); got != 1 {
		t.Fatalf("completions = %d, want 1", got)
	}
	events, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	hostedCallPersisted := false
	hostedResultPersisted := false
	for _, evt := range events {
		if evt.Kind != "message" {
			continue
		}
		persisted := persistedMessageForTest(t, evt)
		if persisted.Role == llm.RoleAssistant {
			for _, call := range persisted.ToolCalls {
				if call.ID == "ws_1" {
					hostedCallPersisted = true
				}
			}
		}
		if persisted.Role == llm.RoleTool && persisted.ToolCallID != nil && *persisted.ToolCallID == "ws_1" {
			hostedResultPersisted = true
		}
	}
	if !hostedCallPersisted || !hostedResultPersisted {
		t.Fatalf("hosted call/result persisted = %v/%v, want both", hostedCallPersisted, hostedResultPersisted)
	}
}

func TestWorkflowDuplicateCompleteNodePreflightSkipsSideEffects(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("duplicated",
			completeNodeCall("call_complete_1", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
			completeNodeCall("call_complete_2", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
		),
		commentaryResponse("complete", completeNodeCall("call_complete_3", json.RawMessage(`{"commentary":"complete","summary":"done"}`))),
	}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeTool), Config{})
	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := controller.completed.Load(); got != 1 {
		t.Fatalf("completions = %d, want 1", got)
	}
	if got := controller.violations.Load(); got != 1 {
		t.Fatalf("violations = %d, want 1", got)
	}
	records, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("read workflow records: %v", err)
	}
	persistedCalls := make(map[string]bool)
	persistedResults := make(map[string]bool)
	for _, record := range records {
		if record.Kind != "message" {
			continue
		}
		message := persistedMessageForTest(t, record)
		for _, call := range message.ToolCalls {
			persistedCalls[string(call.ID)] = true
		}
		if message.Role == llm.RoleTool && message.ToolCallID != nil {
			persistedResults[string(*message.ToolCallID)] = true
		}
	}
	for _, rejectedID := range []string{"call_complete_1", "call_complete_2"} {
		if persistedCalls[rejectedID] || persistedResults[rejectedID] {
			t.Fatalf(
				"preflight-rejected call %q persisted intent/result: calls=%v results=%v",
				rejectedID,
				persistedCalls,
				persistedResults,
			)
		}
	}
	if !persistedCalls["call_complete_3"] || !persistedResults["call_complete_3"] {
		t.Fatalf(
			"accepted call intent/result missing: calls=%v results=%v",
			persistedCalls,
			persistedResults,
		)
	}
}

func TestWorkflowStructuredCompletionStopsWithoutAnotherTurn(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{
		structuredFinalResponse(`{"commentary":"complete","summary":"done"}`),
		structuredFinalResponse("unexpected"),
	}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeStructuredOutput), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "complete structured workflow", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	assertModelCallCount(t, client, 1)
	if got := controller.completed.Load(); got != 1 {
		t.Fatalf("completions = %d, want 1", got)
	}
	terminal := eng.workflowCompletion()
	if terminal == nil {
		t.Fatalf("terminal state = %+v, want structured completion", terminal)
	}
	if goal := eng.Goal(); goal == nil || goal.Status != session.GoalStatusComplete {
		t.Fatalf("goal after structured workflow completion = %+v, want complete", goal)
	}
}

func TestWorkflowFinalWithResourceClaimsCanRetry(t *testing.T) {
	submission := structuredFinalResponse(`{"commentary":"complete","summary":"done"}`)
	for _, mode := range []config.WorkflowCompletionMode{config.WorkflowCompletionModeStructuredOutput, config.WorkflowCompletionModeUnstructured} {
		t.Run(string(mode), func(t *testing.T) {
			testWorkflowCompletionResourceRetry(t, mode, submission, submission, func(request llm.Request) string {
				for _, message := range requestMessages(request) {
					if message.Role == llm.RoleDeveloper && message.MessageType != nil && *message.MessageType == llm.MessageTypeErrorFeedback {
						return messageContent(message)
					}
				}
				return ""
			})
		})
	}
}

func TestWorkflowCompleteNodeToolWithResourceClaimsCanRetry(t *testing.T) {
	const blockedCallID = "call_blocked"
	payload := json.RawMessage(`{"commentary":"complete","summary":"done"}`)
	first := commentaryResponse("complete", completeNodeCall(blockedCallID, payload))
	retry := commentaryResponse("complete", completeNodeCall("call_retry", payload))
	testWorkflowCompletionResourceRetry(t, config.WorkflowCompletionModeTool, first, retry, func(request llm.Request) string {
		for _, item := range request.Items {
			if item.Type != llm.ResponseItemTypeFunctionCallOutput || item.CallID == nil || *item.CallID != blockedCallID {
				continue
			}
			var result struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(item.Output, &result); err != nil {
				return ""
			}
			return result.Error
		}
		return ""
	})
}

type workflowCompletionRetryClient struct {
	*fakeClient
	beforeGenerate func(llm.Request, int) error
}

func (c workflowCompletionRetryClient) Generate(ctx context.Context, request llm.Request, callbacks llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	callIndex := len(c.calls)
	c.mu.Unlock()
	if err := c.beforeGenerate(request, callIndex); err != nil {
		return llm.Response{}, err
	}
	return c.fakeClient.Generate(ctx, request, callbacks)
}

func testWorkflowCompletionResourceRetry(
	t *testing.T,
	mode config.WorkflowCompletionMode,
	first, retry llm.Response,
	refusal func(llm.Request) string,
) {
	t.Helper()
	const held, pending = "held-workflow-resource", "queued-workflow-resource"
	owner := leases.New()
	t.Cleanup(owner.Close)
	controller := &fakeWorkflowController{}
	workflowCfg := testWorkflowConfig(controller, mode)
	workflowCfg.MaxInvalidCompletionAttempts = 1

	var eng *Engine
	var sessionID runtimeids.SessionID
	var firstStepID string
	client := workflowCompletionRetryClient{
		fakeClient: &fakeClient{responses: []llm.Response{first, retry}},
		beforeGenerate: func(request llm.Request, callIndex int) error {
			active := eng.ActiveRun()
			if active == nil {
				return errors.New("workflow model generation has no active step")
			}
			if callIndex == 0 {
				firstStepID = active.StepID
				return nil
			}
			if callIndex != 1 || active.StepID != firstStepID {
				return errors.New("expected one retry in the original workflow step")
			}
			if got := controller.completed.Load(); got != 0 {
				return fmt.Errorf("workflow committed %d completions before retry, want zero", got)
			}
			if eng.WorkflowCompleted() {
				return errors.New("workflow became terminal before blocked completion was retried")
			}
			if refusal(request) == "" {
				return errors.New("retry did not receive the completion refusal")
			}
			if !owner.Release(sessionID, held, nil) || !owner.Cancel(sessionID, pending) {
				return errors.New("model could not release its grant and cancel its pending claim")
			}
			return nil
		},
	}
	eng = mustNewWorkflowTestEngine(t, mustCreateTestSession(t), client, workflowCfg, Config{Leases: owner})
	var err error
	sessionID, err = runtimeids.ParseSessionID(eng.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	other := runtimeids.NewSessionID()
	wait := time.Minute
	if !owner.Claim(runtimeids.SessionIdentity{ID: sessionID}, held, leases.Options{}).Acquired ||
		!owner.Claim(runtimeids.SessionIdentity{ID: other}, pending, leases.Options{}).Acquired ||
		owner.Claim(runtimeids.SessionIdentity{ID: sessionID}, pending, leases.Options{Wait: &wait}).Pending == nil {
		t.Fatal("could not seed a held resource and pending claim")
	}
	result, err := eng.SubmitWorkflowTurn(t.Context())
	if err != nil {
		t.Fatalf("workflow retry: %v", err)
	}
	assertModelCallCount(t, client.fakeClient, 2)
	if result.Completion == nil || result.Completion.TransitionID != "transition-applied" {
		t.Fatalf("workflow completion after retry = %+v", result.Completion)
	}
	requests := controller.completionRequests()
	if len(requests) != 1 || requests[0].Provenance.ScopeID != workflowCfg.ScopeID ||
		requests[0].Provenance.StepID.String() != firstStepID {
		t.Fatalf("expected one commit from the original execution and step: %+v", requests)
	}
	if got := controller.violations.Load(); got != 0 {
		t.Fatalf("protocol violations = %d, want zero", got)
	}
}

func TestWorkflowUnstructuredFinalAnswerCompletesRun(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{
		structuredFinalResponse(`{"commentary":"complete","summary":"done"}`),
		structuredFinalResponse("unexpected"),
	}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeUnstructured), Config{
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
	})
	if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "complete unstructured workflow", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	assertModelCallCount(t, client, 1)
	requests := controller.completionRequests()
	if len(requests) != 1 {
		t.Fatalf("completion request count = %d, want 1: %+v", len(requests), requests)
	}
	if got := requests[0].TransitionID; got != "done" {
		t.Fatalf("completion transition = %q, want done", got)
	}
	if got := requests[0].OutputValues["summary"]; got != "done" {
		t.Fatalf("completion summary = %q, want done", got)
	}
	if got := requests[0].Commentary; got != "complete" {
		t.Fatalf("completion commentary = %q, want complete", got)
	}
	terminal := eng.workflowCompletion()
	if terminal == nil {
		t.Fatalf("terminal state = %+v, want unstructured completion", terminal)
	}
	if goal := eng.Goal(); goal == nil || goal.Status != session.GoalStatusComplete {
		t.Fatalf("goal after unstructured workflow completion = %+v, want complete", goal)
	}
}

func TestCompatibleProviderPhaseAbsentWorkflowOutputCompletes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode config.WorkflowCompletionMode
	}{
		{name: "structured", mode: config.WorkflowCompletionModeStructuredOutput},
		{name: "unstructured", mode: config.WorkflowCompletionModeUnstructured},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateTestSession(t)
			controller := &fakeWorkflowController{}
			client := &fakeClient{
				caps: compatibleResponsesCapabilities(),
				responses: []llm.Response{
					compatiblePhaseAbsentResponse(`{"commentary":"complete","summary":"done"}`),
					compatiblePhaseAbsentResponse("must not be requested"),
				},
			}
			eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, tt.mode), Config{})

			if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
				t.Fatalf("submit: %v", err)
			}

			assertModelCallCount(t, client, 1)
			if got := controller.completed.Load(); got != 1 {
				t.Fatalf("completions = %d, want 1", got)
			}
			if got := controller.violations.Load(); got != 0 {
				t.Fatalf("violations = %d, want 0", got)
			}
			requests := controller.completionRequests()
			if len(requests) != 1 {
				t.Fatalf("completion requests = %+v, want exactly one", requests)
			}
			if requests[0].TransitionID != "done" || requests[0].OutputValues["summary"] != "done" || requests[0].Commentary != "complete" {
				t.Fatalf("completion request = %+v, want decoded workflow submission", requests[0])
			}
			terminal := eng.workflowCompletion()
			if terminal == nil {
				t.Fatalf("terminal state = %+v, want %s completion", terminal, tt.mode)
			}
		})
	}
}

func TestCompatibleProviderInvalidPhaseAbsentWorkflowOutputCanRetry(t *testing.T) {
	t.Parallel()
	for _, mode := range []config.WorkflowCompletionMode{
		config.WorkflowCompletionModeStructuredOutput,
		config.WorkflowCompletionModeUnstructured,
	} {
		t.Run(string(mode), func(t *testing.T) {
			store := mustCreateTestSession(t)
			controller := &fakeWorkflowController{}
			client := &fakeClient{
				caps: compatibleResponsesCapabilities(),
				responses: []llm.Response{
					compatiblePhaseAbsentResponse(`{"summary":""}`),
					compatiblePhaseAbsentResponse(`{"commentary":"complete","summary":"done"}`),
				},
			}
			eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, mode), Config{})

			if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
				t.Fatalf("submit: %v", err)
			}

			assertModelCallCount(t, client, 2)
			if got := controller.violations.Load(); got != 1 {
				t.Fatalf("violations = %d, want 1", got)
			}
			if got := controller.completed.Load(); got != 1 {
				t.Fatalf("completions = %d, want 1", got)
			}
			if !requestHasDeveloperErrorFeedback(client.calls[1]) {
				t.Fatal("invalid phase-absent submission did not append workflow continuation feedback")
			}
			if !eng.WorkflowCompleted() {
				t.Fatalf("terminal state = %+v, want completion after retry", eng.workflowCompletion())
			}
		})
	}
}

func TestCompatibleProviderCommentaryContinuesWithoutCompletionSideEffects(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{
		caps: compatibleResponsesCapabilities(),
		responses: []llm.Response{
			compatibleCommentaryResponse("continuing"),
			compatiblePhaseAbsentResponse(`{"commentary":"complete","summary":"done"}`),
		},
	}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeUnstructured), Config{})

	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}

	assertModelCallCount(t, client, 2)
	if got := controller.completed.Load(); got != 1 {
		t.Fatalf("completions = %d, want only the later valid completion", got)
	}
	if got := controller.violations.Load(); got != 0 {
		t.Fatalf("violations = %d, want 0", got)
	}
	assertPersistedAssistantContentCount(t, eng, "continuing", 1)
}

func TestCompatibleProviderCommentaryFlushesAcceptedSteeringBeforeContinuing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := mustCreateTestSession(t)
		controller := &fakeWorkflowController{}
		started := make(chan struct{})
		release := make(chan struct{})
		releaseRun := sync.OnceFunc(func() { close(release) })
		defer releaseRun()
		var once sync.Once
		var client *hookClient
		client = &hookClient{
			response: compatibleCommentaryResponse("continuing"),
			caps:     compatibleResponsesCapabilities(),
			beforeReturn: func() error {
				once.Do(func() {
					close(started)
					<-release
					client.mu.Lock()
					client.response = compatiblePhaseAbsentResponse(`{"commentary":"complete","summary":"done"}`)
					client.beforeReturn = nil
					client.mu.Unlock()
				})
				return nil
			},
		}
		eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeUnstructured), Config{})

		submitDone := make(chan error, 1)
		go func() {
			_, err := eng.SubmitWorkflowTurn(context.Background())
			submitDone <- err
		}()
		<-started
		steeringDone := make(chan error, 1)
		go func() {
			_, err := eng.Steer(context.Background(), "accepted steering", nil)
			steeringDone <- err
		}()
		synctest.Wait()
		releaseRun()
		if err := <-steeringDone; err != nil {
			t.Fatalf("Steer: %v", err)
		}
		if err := <-submitDone; err != nil {
			t.Fatalf("submit: %v", err)
		}

		if got := hookClientCallCount(client); got != 2 {
			t.Fatalf("model calls = %d, want 2", got)
		}
		client.mu.Lock()
		second := client.calls[1]
		client.mu.Unlock()
		hasAcceptedSteering := false
		for _, message := range requestMessages(second) {
			if message.Role == llm.RoleUser && messageContent(message) == "accepted steering" {
				hasAcceptedSteering = true
				break
			}
		}
		if !hasAcceptedSteering {
			t.Fatalf("second request omitted accepted steering: %+v", requestMessages(second))
		}
		if got := controller.violations.Load(); got != 0 {
			t.Fatalf("violations = %d, want 0", got)
		}
		if got := controller.completed.Load(); got != 1 {
			t.Fatalf("completions = %d, want 1", got)
		}
	})
}

func TestWorkflowTerminalCompletionFailsQueuedSteeringAtRunRelease(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	started := make(chan struct{})
	release := make(chan struct{})
	releaseRun := sync.OnceFunc(func() { close(release) })
	defer releaseRun()
	client := &hookClient{
		response: structuredFinalResponse(`{"commentary":"complete","summary":"done"}`),
		beforeReturn: func() error {
			close(started)
			<-release
			return nil
		},
	}
	var statuses []QueuedUserMessageStatusEvent
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeUnstructured), Config{
		OnEvent: func(evt Event) {
			if evt.QueuedUserMessageStatus != nil {
				statuses = append(statuses, *evt.QueuedUserMessageStatus)
			}
		},
	})
	submitDone := make(chan error, 1)
	go func() {
		_, err := eng.SubmitUserMessage(context.Background(), "run")
		submitDone <- err
	}()
	select {
	case <-started:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for workflow turn")
	}
	type queuedResult struct {
		item QueuedUserMessage
		err  error
	}
	queueDone := make(chan queuedResult, 1)
	go func() {
		item, err := eng.AdmitUserInput(t.Context(), runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput("do not submit after run release"), nil)
		queueDone <- queuedResult{item: item, err: err}
	}()
	queuedSubmission := <-queueDone
	if queuedSubmission.err != nil {
		t.Fatalf("queue pending message: %v", queuedSubmission.err)
	}
	queued := queuedSubmission.item
	if _, err := eng.Steer(t.Context(), "also reject pending steer", nil); err != nil {
		t.Fatalf("accept pending Steer: %v", err)
	}
	releaseRun()
	if err := <-submitDone; err != nil {
		t.Fatalf("submit: %v", err)
	}
	waitEngineLifecycleTasks(t, eng)
	if eng.HasActiveLiveRunGroup() {
		t.Fatal("terminal Queue and Steer rejection retained the completed execution")
	}
	if got := hookClientCallCount(client); got != 1 {
		t.Fatalf("model calls = %d, want terminal completion to avoid queued turn", got)
	}
	var queuedStatuses []QueuedUserMessageStatusEvent
	for _, status := range statuses {
		if status.QueueItemID == queued.ID {
			queuedStatuses = append(queuedStatuses, status)
		}
	}
	if len(queuedStatuses) != 2 ||
		queuedStatuses[0].Status != QueuedUserMessageAccepted ||
		queuedStatuses[1].Status != QueuedUserMessageFailed {
		t.Fatalf("queued statuses = %+v, want accepted then failed", queuedStatuses)
	}
	if queuedStatuses[1].Text != "do not submit after run release" ||
		queuedStatuses[1].FailureReason != QueuedUserMessageFailureTerminalWorkflowCompletion {
		t.Fatalf("failed queue status = %+v, want terminal completion failure for %q", queuedStatuses[1], queued.ID)
	}
	if pending := eng.messageFlow.PendingUserMessages(); len(pending) != 0 {
		t.Fatalf("pending queue = %+v, want terminal steering removed", pending)
	}
}

func hookClientCallCount(client *hookClient) int {
	client.mu.Lock()
	defer client.mu.Unlock()
	return len(client.calls)
}

func TestWorkflowShellToolDurableCompletionStopsAfterToolResult(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	diagnostic := errors.New("completion observer failed")
	controller := &fakeWorkflowController{completionDiagnostic: diagnostic}
	shellTool := &externalCompletionTool{}
	events := &liveRunEventCollector{}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("run completion command",
			llm.ToolCall{ID: "call_shell", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"kent task complete"}`)},
		),
		structuredFinalResponse("unexpected"),
	}}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: shellTool}), Config{
		OnEvent: events.accept,
	})
	workflowConfig := testWorkflowConfig(controller, config.WorkflowCompletionModeShellCommand)
	publishTestWorkflowExecution(t, eng, workflowConfig)
	shellTool.complete = bindExternalAgentCompletion(t, eng, controller, workflowConfig.ScopeID)

	turn, err := eng.SubmitWorkflowTurn(context.Background())
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	assertModelCallCount(t, client, 1)
	if got := shellTool.count.Load(); got != 1 {
		t.Fatalf("shell tool calls = %d, want 1", got)
	}
	if got := controller.completed.Load(); got != 1 {
		t.Fatalf("runtime completions = %d, want one exact external completion", got)
	}
	terminal := eng.workflowCompletion()
	if terminal == nil ||
		terminal.TransitionID != "transition-applied" ||
		!errors.Is(terminal.Diagnostic, diagnostic) ||
		turn.Completion == nil ||
		turn.Completion.TransitionID != terminal.TransitionID ||
		!errors.Is(turn.Completion.Diagnostic, diagnostic) {
		t.Fatalf("shell completion turn/terminal = %+v / %+v, want one canonical exact snapshot", turn, terminal)
	}
	assertToolMessageWithCallID(t, eng, "call_shell")
	result := events.single(t)
	if result.Status != RunStatusCompleted ||
		result.ResultKind != LiveRunResultNoFinalAnswer ||
		result.NoFinalReason != LiveRunNoFinalAnswerReasonWorkflow ||
		result.AssistantMessage.Content != nil {
		t.Fatalf("shell-command workflow completion result = %+v, want workflow no-final terminal fact", result)
	}
}

func TestWorkflowInvalidCompletionAttemptsInterruptAtCap(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("bad", completeNodeCall("call_bad_1", json.RawMessage(`{"summary":""}`))),
		commentaryResponse("bad", completeNodeCall("call_bad_2", json.RawMessage(`{"summary":""}`))),
		structuredFinalResponse("unexpected"),
	}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeTool), Config{})
	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	assertModelCallCount(t, client, 2)
	if got := controller.maxHits.Load(); got != 1 {
		t.Fatalf("max hits = %d, want 1", got)
	}
}

func TestWorkflowFinalAnswersUseInvalidCompletionCap(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	controller := &fakeWorkflowController{}
	client := &fakeClient{responses: []llm.Response{
		structuredFinalResponse("done 1"),
		structuredFinalResponse("done 2"),
		structuredFinalResponse("done 3"),
		structuredFinalResponse("unexpected"),
	}}
	eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeTool), Config{})
	if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	assertModelCallCount(t, client, 2)
	if got := controller.maxHits.Load(); got != 1 {
		t.Fatalf("max hits = %d, want 1", got)
	}
}

func TestCompatibleProviderPhaseAbsentProseConsumesWorkflowViolationAndCanRecover(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		mode      config.WorkflowCompletionMode
		newEngine func(*testing.T, *session.Store, *fakeClient, *fakeWorkflowController) *Engine
	}{
		{
			name: "tool",
			mode: config.WorkflowCompletionModeTool,
			newEngine: func(t *testing.T, store *session.Store, client *fakeClient, controller *fakeWorkflowController) *Engine {
				return mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeTool), Config{})
			},
		},
		{
			name: "shell command",
			mode: config.WorkflowCompletionModeShellCommand,
			newEngine: func(t *testing.T, store *session.Store, client *fakeClient, controller *fakeWorkflowController) *Engine {
				shellTool := &externalCompletionTool{}
				engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: shellTool}), Config{})
				workflowConfig := testWorkflowConfig(controller, config.WorkflowCompletionModeShellCommand)
				publishTestWorkflowExecution(t, engine, workflowConfig)
				shellTool.complete = bindExternalAgentCompletion(t, engine, controller, workflowConfig.ScopeID)
				return engine
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateTestSession(t)
			controller := &fakeWorkflowController{}
			valid := compatibleCommentaryResponse("complete",
				completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
			)
			if tt.mode == config.WorkflowCompletionModeShellCommand {
				valid = compatibleCommentaryResponse("complete",
					llm.ToolCall{ID: "call_shell", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"kent task complete"}`)},
				)
			}
			client := &fakeClient{
				caps: compatibleResponsesCapabilities(),
				responses: []llm.Response{
					compatiblePhaseAbsentResponse("ordinary prose"),
					valid,
				},
			}
			eng := tt.newEngine(t, store, client, controller)

			if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
				t.Fatalf("submit: %v", err)
			}

			assertModelCallCount(t, client, 2)
			if got := controller.violations.Load(); got != 1 {
				t.Fatalf("violations = %d, want 1", got)
			}
			if got := controller.maxHits.Load(); got != 0 {
				t.Fatalf("max hits = %d, want 0", got)
			}
			if !requestHasDeveloperErrorFeedback(client.calls[1]) {
				t.Fatal("phase-absent prose did not append workflow continuation feedback")
			}
			assertPersistedAssistantContentCount(t, eng, "ordinary prose", 1)
			terminal := eng.workflowCompletion()
			if terminal == nil {
				t.Fatalf("terminal state = %+v, want later valid completion", terminal)
			}
		})
	}
}

func TestWorkflowBlankFinalUsesNormalIncompleteOutputHandling(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response func(string) llm.Response
		content  string
	}{
		{name: "final empty", response: compatibleFinalResponse, content: ""},
		{name: "final whitespace", response: compatibleFinalResponse, content: " \n\t "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mustCreateTestSession(t)
			controller := &fakeWorkflowController{}
			client := &fakeClient{
				caps: compatibleResponsesCapabilities(),
				responses: []llm.Response{
					tt.response(tt.content),
					compatibleCommentaryResponse("complete",
						completeNodeCall("call_complete", json.RawMessage(`{"commentary":"complete","summary":"done"}`)),
					),
				},
			}
			eng := mustNewWorkflowTestEngine(t, store, client, testWorkflowConfig(controller, config.WorkflowCompletionModeTool), Config{})

			if _, err := eng.SubmitUserMessage(context.Background(), "run"); err != nil {
				t.Fatalf("submit: %v", err)
			}

			assertModelCallCount(t, client, 2)
			if got := controller.violations.Load(); got != 0 {
				t.Fatalf("violations = %d, want 0", got)
			}
			if !requestHasDeveloperErrorFeedback(client.calls[1]) {
				t.Fatal("empty response did not append generic developer feedback")
			}
			terminal := eng.workflowCompletion()
			if terminal == nil {
				t.Fatalf("terminal state = %+v, want later tool completion", terminal)
			}
		})
	}
}

func requestHasDeveloperErrorFeedback(request llm.Request) bool {
	for _, message := range requestMessages(request) {
		if message.Role == llm.RoleDeveloper && message.MessageType != nil && *message.MessageType == llm.MessageTypeErrorFeedback {
			return true
		}
	}
	return false
}

func assertPersistedAssistantContentCount(t *testing.T, eng *Engine, content string, want int) {
	t.Helper()
	got := 0
	for _, message := range eng.transcriptState.SnapshotMessages() {
		if message.Role == llm.RoleAssistant && messageContent(message) == content {
			got++
		}
	}
	if got != want {
		t.Fatalf("persisted assistant content %q count = %d, want %d", content, got, want)
	}
}

func assertDeveloperErrorFeedbackAfterAssistantFinalContains(t *testing.T, eng *Engine, assistantContent string, required []string, forbidden []string) {
	t.Helper()
	messages := eng.transcriptState.SnapshotMessages()
	for index, message := range messages {
		if message.Role != llm.RoleAssistant || message.Phase == nil || *message.Phase != llm.MessagePhaseFinal || messageContent(message) != assistantContent {
			continue
		}
		nextIndex := index + 1
		if nextIndex >= len(messages) {
			t.Fatalf("assistant final %q had no following message: %+v", assistantContent, messages)
		}
		next := messages[nextIndex]
		if next.Role != llm.RoleDeveloper || next.MessageType == nil || *next.MessageType != llm.MessageTypeErrorFeedback {
			t.Fatalf("message after assistant final %q = %+v, want developer error feedback; messages=%+v", assistantContent, next, messages)
		}
		for _, want := range required {
			if !strings.Contains(messageContent(next), want) {
				t.Fatalf("developer error feedback after %q missing %q:\n%s", assistantContent, want, messageContent(next))
			}
		}
		for _, blocked := range forbidden {
			if strings.Contains(messageContent(next), blocked) {
				t.Fatalf("developer error feedback after %q contained forbidden %q:\n%s", assistantContent, blocked, messageContent(next))
			}
		}
		return
	}
	t.Fatalf("assistant final %q not found in messages: %+v", assistantContent, messages)
}

func assertToolMessageWithCallID(t *testing.T, eng *Engine, callID string) {
	t.Helper()
	for _, msg := range eng.transcriptState.SnapshotMessages() {
		if msg.Role == llm.RoleTool && msg.ToolCallID != nil && *msg.ToolCallID == runtimeids.ToolCallID(callID) {
			return
		}
	}
	t.Fatalf("tool message for call %s not found: %+v", callID, eng.transcriptState.SnapshotMessages())
}
