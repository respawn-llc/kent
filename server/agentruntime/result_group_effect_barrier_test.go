package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"core/server/llm"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func questionBarrierAcceptedCalls(t *testing.T, engine *Engine) acceptedResponseCalls {
	return barrierAcceptedCalls(t, engine, llm.ToolCall{
		ID:    "question",
		Name:  string(toolspec.ToolAskQuestion),
		Input: json.RawMessage(`{"question":"Continue?"}`),
	})
}

func barrierAcceptedCalls(t *testing.T, engine *Engine, local llm.ToolCall) acceptedResponseCalls {
	t.Helper()
	prepared, err := prepareExecutorToolCalls(engine, []llm.ToolCall{local}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hosted := []hostedToolExecution{{
		Call: llm.ToolCall{
			ID:    "hosted",
			Name:  string(toolspec.ToolWebSearch),
			Input: json.RawMessage(`{"query":"kent"}`),
		},
		Result: tools.Result{
			CallID: "hosted",
			Name:   toolspec.ToolWebSearch,
			Output: json.RawMessage(`{"ok":true}`),
		},
	}}
	calls, err := orderAcceptedCalls(prepared, hosted, []llm.ResponseItem{
		{Type: llm.ResponseItemTypeOther},
		{Type: llm.ResponseItemTypeFunctionCall, CallID: textutil.Value(string(local.ID))},
	})
	if err != nil {
		t.Fatal(err)
	}
	return calls
}

func persistAcceptedToolCallIntents(
	t *testing.T,
	engine *Engine,
	stepID string,
	calls acceptedResponseCalls,
) {
	t.Helper()
	ordered := calls.ordered
	if err := seedMessages(engine, textutil.Value(runtimeTestStepID(stepID)), steeringMessageEventDefault, llm.Message{Role: llm.RoleAssistant, ToolCalls: ordered}); err != nil {
		t.Fatalf("persist accepted tool-call intents: %v", err)
	}
}

func TestQuestionBarrierCommitsReadyHostedSiblingBeforeInteraction(t *testing.T) {
	store := mustCreateFileTestSession(t)
	broker := tools.NewAskQuestionBroker()
	var engine *Engine
	var interactionErr error
	broker.SetLifecycleAskHandler(func(_ context.Context, _ tools.AskQuestionRequest) (tools.AskQuestionResolution, error) {
		if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot("hosted"); !found {
			interactionErr = errors.New("Question became visible before the ready hosted sibling committed")
			return nil, interactionErr
		}
		return tools.AskQuestionAnswer{Freeform: textutil.Value("continue")}, nil
	})
	engine = mustNewTestEngine(
		t,
		store,
		&fakeClient{},
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID:      toolspec.ToolAskQuestion,
			Handler: tools.NewAskQuestionTool(broker, func() bool { return true }),
		}),
		Config{Model: "gpt-6-sol"},
	)
	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	results, err := engine.executeAcceptedToolCalls(
		context.Background(),
		stepID,
		questionBarrierAcceptedCalls(t, engine),
	)
	if err != nil {
		t.Fatalf("execute accepted calls: %v", err)
	}
	if interactionErr != nil {
		t.Fatal(interactionErr)
	}
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("Question results = %+v, want one successful result", results)
	}
	if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot("question"); !found {
		t.Fatal("Question result did not commit at Step Boundary")
	}
}

type approvalBarrierProbe struct {
	broker *tools.AskQuestionBroker
}

func (p approvalBarrierProbe) Call(
	ctx context.Context,
	call tools.Call,
) (tools.Result, error) {
	_, err := p.broker.Ask(ctx, tools.AskQuestionRequest{
		ToolCallID: call.ID,
		Question:   "Approve?",
		Approval:   true,
		ApprovalOptions: []tools.AskQuestionApprovalOption{{
			Decision: tools.AskQuestionApprovalDecisionAllowOnce,
		}},
	})
	if err != nil {
		return tools.ErrorResult(call, err.Error()), nil
	}
	return tools.Result{
		CallID: call.ID,
		Name:   call.Name,
		Output: json.RawMessage(`{"ok":true}`),
	}, nil
}

func TestApprovalBarrierUsesRuntimeFlushBeforeNestedApprovalVisibility(t *testing.T) {
	store := mustCreateFileTestSession(t)
	broker := tools.NewAskQuestionBroker()
	var engine *Engine
	var interactionErr error
	broker.SetLifecycleAskHandler(func(_ context.Context, _ tools.AskQuestionRequest) (tools.AskQuestionResolution, error) {
		if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot("hosted"); !found {
			interactionErr = errors.New("Approval became visible before the ready hosted sibling committed")
			return nil, interactionErr
		}
		return tools.AskQuestionApproval{
			Decision: tools.AskQuestionApprovalDecisionAllowOnce,
		}, nil
	})
	engine = mustNewTestEngine(
		t,
		store,
		&fakeClient{},
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID:      toolspec.ToolPatch,
			Handler: approvalBarrierProbe{broker: broker},
		}),
		Config{Model: "gpt-6-sol"},
	)
	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	calls := barrierAcceptedCalls(t, engine, llm.ToolCall{
		ID:    "patch",
		Name:  string(toolspec.ToolPatch),
		Input: json.RawMessage(`{"patch":"*** Begin Patch\n*** Add File: approval-barrier.txt\n+approved\n*** End Patch\n"}`),
	})

	results, err := engine.executeAcceptedToolCalls(context.Background(), stepID, calls)
	if err != nil {
		t.Fatalf("execute accepted calls: %v", err)
	}
	if interactionErr != nil {
		t.Fatal(interactionErr)
	}
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("Approval results = %+v, want one successful result", results)
	}
	if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot("patch"); !found {
		t.Fatal("Approval result did not commit at Step Boundary")
	}
}
