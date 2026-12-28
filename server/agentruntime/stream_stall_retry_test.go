package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"core/server/llm"
	"core/shared/textutil"
)

type countingFailingStreamClient struct {
	calls atomic.Int32
	err   error
}

func (*countingFailingStreamClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return defaultTestProviderCapabilities(), nil
}

func (c *countingFailingStreamClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	c.calls.Add(1)
	return llm.Response{}, c.err
}

func TestGenerateWithRetryRetryPolicyByToolChoice(t *testing.T) {
	tests := []struct {
		name         string
		request      llm.Request
		err          error
		wantAttempts int32
	}{
		{
			name:         "automatic stall uses reduced budget",
			request:      llm.Request{ToolChoiceMode: llm.ToolChoiceModeAutomatic, Model: "gpt-6-sol", ReasoningEffort: "high"},
			err:          fmt.Errorf("model stream stalled: %w", llm.ErrModelStreamStalled),
			wantAttempts: int32(len(generationRetrySchedule.StreamStalls) + 1),
		},
		{
			name:         "automatic retriable uses full budget",
			request:      llm.Request{ToolChoiceMode: llm.ToolChoiceModeAutomatic, Model: "gpt-6-sol", ReasoningEffort: "high"},
			err:          &llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeUnknown, Message: "overloaded"},
			wantAttempts: int32(len(generationRetrySchedule.Failures) + 1),
		},
		{
			name: "required provider uses full budget",
			request: llm.Request{
				Model:          "gpt-6-sol",
				ToolChoiceMode: llm.ToolChoiceModeRequired,
				Tools: []llm.Tool{{
					Name:   "complete_node",
					Schema: mustTestFunctionSchema(t),
				}}, ReasoningEffort: "high",
			},
			err:          &llm.ProviderAPIError{StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeUnknown},
			wantAttempts: int32(len(generationRetrySchedule.Failures) + 1),
		},
		{
			name: "required stall uses reduced budget",
			request: llm.Request{
				Model:          "gpt-6-sol",
				ToolChoiceMode: llm.ToolChoiceModeRequired,
				Tools: []llm.Tool{{
					Name:   "complete_node",
					Schema: mustTestFunctionSchema(t),
				}}, ReasoningEffort: "high",
			},
			err:          fmt.Errorf("model stream stalled: %w", llm.ErrModelStreamStalled),
			wantAttempts: int32(len(generationRetrySchedule.StreamStalls) + 1),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := mustCreateFileTestSession(t)
				eng := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
				retriable := &countingFailingStreamClient{err: tt.err}

				if _, err := eng.generateWithRetryClient(context.Background(), runtimeTestStepID("step-1"), newObservedModelClient(retriable), tt.request, llm.StreamCallbacks{}, nil); err == nil {
					t.Fatal("expected retry-policy failure to surface")
				}
				if got := retriable.calls.Load(); got != tt.wantAttempts {
					t.Fatalf("retry-policy attempts = %d, want %d", got, tt.wantAttempts)
				}
			})
		})
	}
}

type retryingEventsClient struct {
	fakeClient
	attempts int
}

func (c *retryingEventsClient) Generate(_ context.Context, _ llm.Request, callbacks llm.StreamCallbacks) (llm.Response, error) {
	c.attempts++
	callbacks.OnAssistantDelta(llm.AssistantDelta{Text: "x"})
	callbacks.OnReasoningSummaryDelta(llm.ReasoningSummaryDelta{Text: "x"})
	if c.attempts == 1 {
		return llm.Response{ToolCalls: []llm.ToolCall{{ID: "incomplete", Name: "exec_command"}}}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeUnknown}
	}
	return llm.Response{}, nil
}
func TestRequiredRetryClearsIncompleteAssistantReasoningAndTools(t *testing.T) {
	synctest.Test(t, testRequiredRetryClearsIncompleteAssistantReasoningAndTools)
}

func testRequiredRetryClearsIncompleteAssistantReasoningAndTools(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	var sequence []EventKind
	resp, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("step"), newObservedModelClient(&retryingEventsClient{}),
		llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeRequired, ReasoningEffort: "high"},
		llm.StreamCallbacks{
			OnAssistantDelta:        func(_ llm.AssistantDelta) { sequence = append(sequence, EventAssistantDelta) },
			OnReasoningSummaryDelta: func(_ llm.ReasoningSummaryDelta) { sequence = append(sequence, EventReasoningDelta) },
		},
		func() { sequence = append(sequence, EventAssistantDeltaReset, EventReasoningDeltaReset) },
	)
	if err != nil || len(resp.response.ToolCalls) != 0 || len(sequence) != 6 || sequence[0] != EventAssistantDelta || sequence[1] != EventReasoningDelta || sequence[2] != EventAssistantDeltaReset || sequence[3] != EventReasoningDeltaReset || sequence[4] != EventAssistantDelta || sequence[5] != EventReasoningDelta {
		t.Fatalf("required retry = response:%+v error:%v sequence:%v", resp, err, sequence)
	}
}
func TestRetryBudgetResetsAfterSuccessAndRetainsOverloadCause(t *testing.T) {
	synctest.Test(t, testRetryBudgetResetsAfterSuccessAndRetainsOverloadCause)
}

func testRetryBudgetResetsAfterSuccessAndRetainsOverloadCause(t *testing.T) {
	cause := &llm.ProviderAPIError{StatusCode: textutil.Value(200), Code: llm.UnifiedErrorCodeProviderOverload}
	client := &fakeClient{errors: []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeUnknown}, nil, fmt.Errorf("stream: %w", cause), cause}}
	for range 5 {
		client.errors = append(client.errors, cause)
	}
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	if _, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("first"), newObservedModelClient(client), llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"}, llm.StreamCallbacks{}, nil); err != nil {
		t.Fatalf("first generation: %v", err)
	}
	start := time.Now()
	_, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("second"), newObservedModelClient(client), llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"}, llm.StreamCallbacks{}, nil)
	if !errors.Is(err, cause) || fakeClientCallCount(client) != 9 || time.Since(start) != 15*time.Minute {
		t.Fatalf("exhausted overload = %v, calls = %d, elapsed = %s", err, fakeClientCallCount(client), time.Since(start))
	}
}
func TestStatusFromRunErrorClassifiesStallAsFailed(t *testing.T) {
	t.Parallel()
	stall := fmt.Errorf("model generation failed after retries: %w", llm.ErrModelStreamStalled)
	if status := statusFromRunError(stall); status != RunStatusFailed {
		t.Fatalf("statusFromRunError(stall) = %v, want RunStatusFailed", status)
	}
}
