package runtime

import (
	"context"
	"core/shared/runtimeids"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/toolspec"
)

type completeNodeBarrierController struct {
	fakeWorkflowController
	beforeComplete func()
	completeError  error
	completeCalls  atomic.Int32
}

func (c *completeNodeBarrierController) CompleteAgentCurrentNode(
	_ context.Context,
	req workflowruntime.AgentCompletionRequest,
) (workflowruntime.CompletionResult, error) {
	c.completeCalls.Add(1)
	if c.beforeComplete != nil {
		c.beforeComplete()
	}
	if c.completeError != nil {
		return workflowruntime.CompletionResult{}, c.completeError
	}
	return applyWorkflowCompletionForTest(c.engine, req, func() (workflowruntime.CompletionResult, error) {
		return workflowruntime.CompletionResult{
			TransitionID: "done",
		}, nil
	})
}

func completeNodeBarrierAcceptedCalls(t *testing.T, engine *Engine, input json.RawMessage) acceptedResponseCalls {
	return barrierAcceptedCalls(t, engine, llm.ToolCall{
		ID:    "complete-node",
		Name:  string(toolspec.ToolCompleteNode),
		Input: input,
	})
}

func TestCompleteNodeBarrierCommitsReadySiblingBeforeWorkflowMutation(t *testing.T) {
	store := mustCreateFileTestSession(t)
	controller := &completeNodeBarrierController{}
	var (
		engine                  *Engine
		mutatedBeforeDurability atomic.Bool
	)
	controller.beforeComplete = func() {
		if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot("hosted"); !found {
			mutatedBeforeDurability.Store(true)
		}
	}
	engine = mustNewTestEngine(
		t,
		store,
		&fakeClient{},
		tools.NewRegistry(),
		Config{
			Model: "gpt-6-sol",
		},
	)
	workflowConfig := testWorkflowConfig(controller, config.WorkflowCompletionModeTool)
	publishTestWorkflowExecution(t, engine, workflowConfig)
	stepID, finish := holdActiveTestRun(t, engine, ActiveKindWorkflowTurn)
	defer finish()

	results, err := engine.executeAcceptedToolCalls(
		context.Background(),
		stepID,
		completeNodeBarrierAcceptedCalls(t, engine,
			json.RawMessage(`{"summary":"done"}`),
		),
	)
	if err != nil {
		t.Fatalf("execute complete_node result group: %v", err)
	}
	if mutatedBeforeDurability.Load() {
		t.Fatal("complete_node mutated Workflow before the ready sibling committed")
	}
	if controller.completeCalls.Load() != 1 {
		t.Fatalf("Workflow completion calls = %d, want one", controller.completeCalls.Load())
	}
	if len(results) != 1 ||
		results[0].CallID != "complete-node" ||
		results[0].IsError ||
		!results[0].Terminal {
		t.Fatalf("complete_node results = %+v, want one terminal success", results)
	}
	if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot("complete-node"); !found {
		t.Fatal("complete_node result did not commit at Step Boundary")
	}
}

func TestCompleteNodeValidatesBeforeEffectBarrier(t *testing.T) {
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	controller := &completeNodeBarrierController{}
	engine := mustNewTestEngine(
		t,
		store,
		&fakeClient{},
		tools.NewRegistry(),
		Config{
			Model: "gpt-6-sol",
		},
	)
	publishTestWorkflowExecution(t, engine, testWorkflowConfig(controller, config.WorkflowCompletionModeTool))
	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	sequenceBefore := store.Meta().LastSequence
	gate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		return snapshot.Meta.LastSequence != sequenceBefore+4
	}, errors.New("invalid complete_node must not flush its sibling before validation"))

	results, err := engine.executeAcceptedToolCalls(
		context.Background(),
		stepID,
		completeNodeBarrierAcceptedCalls(t, engine,
			json.RawMessage(`{"summary":""}`),
		),
	)
	if err != nil {
		t.Fatalf("execute invalid complete_node result group: %v", err)
	}
	if controller.completeCalls.Load() != 0 {
		t.Fatalf("invalid complete_node Workflow calls = %d, want zero", controller.completeCalls.Load())
	}
	if controller.violations.Load() != 1 {
		t.Fatalf("invalid complete_node violations = %d, want one", controller.violations.Load())
	}
	if len(results) != 1 ||
		results[0].CallID != "complete-node" ||
		!results[0].IsError {
		t.Fatalf("invalid complete_node results = %+v, want one semantic error", results)
	}
	for _, callID := range []string{"hosted", "complete-node"} {
		if _, found := engine.transcriptRuntimeState().ToolCompletionSnapshot(runtimeids.ToolCallID(callID)); !found {
			t.Fatalf("%s result did not commit at Step Boundary", callID)
		}
	}
}

func TestCompleteNodeOperationalFailureDoesNotConsumeProtocolBudget(t *testing.T) {
	failure := errors.New("workflow store unavailable")
	controller := &completeNodeBarrierController{completeError: failure}
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		tools.NewRegistry(),
		Config{Model: "gpt-6-sol"},
	)
	publishTestWorkflowExecution(t, engine, testWorkflowConfig(controller, config.WorkflowCompletionModeTool))
	stepID := "22222222-2222-4222-8222-222222222222"
	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()

	result, err := engine.executeCompleteNodeTool(
		context.Background(),
		stepID,
		llm.ToolCall{
			ID:    "complete-node",
			Name:  string(toolspec.ToolCompleteNode),
			Input: json.RawMessage(`{"summary":"done"}`),
		},
	)
	if !errors.Is(err, failure) {
		t.Fatalf("complete_node error = %v, want %v", err, failure)
	}
	if !result.IsError || !result.Terminal {
		t.Fatalf("complete_node operational result = %+v, want terminal error", result)
	}
	if controller.violations.Load() != 0 {
		t.Fatalf("operational complete_node failure consumed %d protocol violations", controller.violations.Load())
	}
}
