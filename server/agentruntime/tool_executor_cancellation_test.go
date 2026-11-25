package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestExecuteToolCallsPropagatesContextCancellation(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	started := make(chan struct{})
	engine := mustNewTestEngine(
		t,
		store,
		&fakeClient{},
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID: toolspec.ToolExecCommand,
			Handler: cancellationAwareTool{
				started: started,
			},
		}),
		Config{Model: "gpt-6-sol"},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stepID := runtimeTestStepID("step")
	restoreStep := setTestActiveStep(engine, stepID)
	defer restoreStep()
	done := make(chan error, 1)
	go func() {
		_, err := engine.executeToolCalls(ctx, stepID, []llm.ToolCall{{
			ID:    "canceled-call",
			Name:  string(toolspec.ToolExecCommand),
			Input: json.RawMessage(`{"cmd":"true"}`),
		}})
		done <- err
	}()

	<-started
	canceledAt := time.Now()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("execute tool calls error = %v, want context cancellation", err)
	}
	completion, ok := engine.transcriptRuntimeState().ToolCompletionSnapshot("canceled-call")
	if !ok {
		t.Fatal("canceled tool completion was not persisted before returning")
	}
	if !bytes.Equal(completion.Output, json.RawMessage(`{"error":"canceled"}`)) {
		t.Fatalf("completed cancellation output = %s, want handler's honest result", completion.Output)
	}
	if activity := store.ContextFacts().LastAgentActivityAt; activity == nil || activity.Before(canceledAt) {
		t.Fatalf("completed cancellation outcome activity = %v, want completion time", activity)
	}
}

func TestExecuteToolCallsClosesCompletedAndInterruptedResultsInRosterOrder(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	started := make(chan struct{}, 3)
	handler := &orderedCancellationTool{started: started}
	engine := mustNewTestEngine(
		t,
		store,
		&fakeClient{},
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID:      toolspec.ToolPatch,
			Handler: handler,
		}),
		Config{
			Model: "gpt-6-sol",
		},
	)
	publishTestWorkflowExecution(t, engine, testWorkflowConfig(
		&fakeWorkflowController{},
		config.WorkflowCompletionModeTool,
	))
	stepID := runtimeTestStepID("step")
	restoreStep := setTestActiveStep(engine, stepID)
	defer restoreStep()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct {
		results []tools.Result
		err     error
	}, 1)
	go func() {
		results, err := engine.executeToolCalls(ctx, stepID, []llm.ToolCall{
			{
				ID:          "completed",
				Name:        string(toolspec.ToolPatch),
				Custom:      true,
				CustomInput: textutil.Value("first"),
			},
			{
				ID:          "honest-error",
				Name:        string(toolspec.ToolPatch),
				Custom:      true,
				CustomInput: textutil.Value("second"),
			},
			{
				ID:          "interrupted",
				Name:        string(toolspec.ToolPatch),
				Custom:      true,
				CustomInput: textutil.Value("third"),
			},
		})
		done <- struct {
			results []tools.Result
			err     error
		}{results: results, err: err}
	}()

	for range 3 {
		<-started
	}
	cancel()
	outcome := <-done
	if !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("execute error = %v, want cancellation after semantic close", outcome.err)
	}
	if len(outcome.results) != 3 ||
		outcome.results[0].CallID != "completed" ||
		outcome.results[1].CallID != "honest-error" ||
		!outcome.results[1].IsError ||
		!bytes.Equal(outcome.results[1].Output, json.RawMessage(`{"error":"honest"}`)) ||
		outcome.results[2].CallID != "interrupted" ||
		!outcome.results[2].IsError {
		t.Fatalf("semantic close results = %+v", outcome.results)
	}
	assertSyntheticFailureOutput(t, outcome.results[2].Output, string(outcome.results[2].Name), missingToolOutputInterruptedMessage)

	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read semantic close records: %v", err)
	}
	var completionIDs []string
	for _, record := range window.Records {
		completion, ok := mustSessionEventPayload(record).(session.ToolCompletionRecord)
		if ok &&
			(completion.CallID == "completed" ||
				completion.CallID == "honest-error" ||
				completion.CallID == "interrupted") {
			completionIDs = append(completionIDs, completion.CallID)
		}
	}
	if len(completionIDs) != 3 ||
		completionIDs[0] != "completed" ||
		completionIDs[1] != "honest-error" ||
		completionIDs[2] != "interrupted" {
		t.Fatalf("semantic close completion order = %v", completionIDs)
	}
	foundCustomOutput := false
	for _, item := range engine.transcriptRuntimeState().SnapshotItems() {
		if item.CallID != nil &&
			*item.CallID == "interrupted" &&
			item.Type == llm.ResponseItemTypeCustomToolOutput {
			assertSyntheticFailureOutput(t, item.Output, string(toolspec.ToolPatch), missingToolOutputInterruptedMessage)
			foundCustomOutput = true
		}
	}
	if !foundCustomOutput {
		t.Fatal("interrupted patch did not retain its custom output kind and typed interruption output")
	}
}

type cancellationAwareTool struct {
	started chan struct{}
}

func (t cancellationAwareTool) Call(ctx context.Context, call tools.Call) (tools.Result, error) {
	select {
	case <-t.started:
	default:
		close(t.started)
	}
	<-ctx.Done()
	return tools.Result{
		CallID:  call.ID,
		Name:    call.Name,
		IsError: true,
		Output:  json.RawMessage(`{"error":"canceled"}`),
	}, ctx.Err()
}

type orderedCancellationTool struct {
	started chan<- struct{}
}

func (t *orderedCancellationTool) Call(ctx context.Context, call tools.Call) (tools.Result, error) {
	t.started <- struct{}{}
	if call.ID == "completed" {
		return tools.Result{
			CallID:  call.ID,
			Name:    call.Name,
			Output:  json.RawMessage(`{"ok":true}`),
			Summary: textutil.Value("complete"),
		}, nil
	}
	if call.ID == "honest-error" {
		<-ctx.Done()
		return tools.Result{
			CallID:  call.ID,
			Name:    call.Name,
			IsError: true,
			Output:  json.RawMessage(`{"error":"honest"}`),
		}, ctx.Err()
	}
	<-ctx.Done()
	return tools.Result{}, ctx.Err()
}
