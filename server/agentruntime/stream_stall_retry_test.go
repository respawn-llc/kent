package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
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
			wantAttempts: int32(len(idleStallRetryDelays) + 1),
		},
		{
			name:         "automatic retriable uses full budget",
			request:      llm.Request{ToolChoiceMode: llm.ToolChoiceModeAutomatic, Model: "gpt-6-sol", ReasoningEffort: "high"},
			err:          &llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeUnknown, Message: "overloaded"},
			wantAttempts: int32(len(generateRetryDelays) + 1),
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
			wantAttempts: int32(len(generateRetryDelays) + 1),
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
			wantAttempts: int32(len(idleStallRetryDelays) + 1),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := mustCreateFileTestSession(t)
				eng := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
				retriable := &countingFailingStreamClient{err: tt.err}

				if _, err := eng.generateWithRetryClient(context.Background(), "step-1", newObservedModelClient(retriable), tt.request, llm.StreamCallbacks{}, nil); err == nil {
					t.Fatal("expected retry-policy failure to surface")
				}
				if got := retriable.calls.Load(); got != tt.wantAttempts {
					t.Fatalf("retry-policy attempts = %d, want %d", got, tt.wantAttempts)
				}
			})
		})
	}
}

func TestMainAgentStepRetriesOverloadOnThePreparedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		overload := &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
		client := &fakeClient{
			errors: []error{overload, nil},
			responses: []llm.Response{{
				Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("recovered")},
			}},
		}
		engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		startedAt := time.Now()

		if _, err := engine.SubmitUserMessage(t.Context(), "recover from provider overload"); err != nil {
			t.Fatal(err)
		}
		client.mu.Lock()
		defer client.mu.Unlock()
		if got := len(client.calls); got != 2 {
			t.Fatalf("provider calls = %d, want one retry after overload", got)
		}
		if time.Since(startedAt) != 20*time.Second {
			t.Fatalf("recovery elapsed = %s, want the initial overload wait", time.Since(startedAt))
		}
		if !reflect.DeepEqual(client.calls[0], client.calls[1]) {
			t.Fatal("retry did not reuse the prepared request")
		}
	})
}

func TestStopInterruptsMainAgentStepDuringOverloadWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waitStarted := make(chan struct{})
		var once sync.Once
		client := &hookClient{
			errors: []error{&llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}},
			beforeReturn: func() error {
				once.Do(func() { close(waitStarted) })
				return nil
			},
		}
		engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		result := make(chan error, 1)
		go func() {
			_, err := engine.SubmitUserMessage(t.Context(), "stop during provider overload wait")
			result <- err
		}()
		<-waitStarted
		synctest.Wait()

		if interrupted, err := engine.TryInterruptActiveRun(); err != nil || !interrupted {
			t.Fatalf("ordinary Stop interrupted=%t err=%v", interrupted, err)
		}
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("stopped Agent Step error = %v, want context canceled", err)
		}
		if got := hookClientCallCount(client); got != 1 {
			t.Fatalf("provider calls after Stop = %d, want no retry", got)
		}
	})
}

func TestMainAgentStepVetoReturnsOriginalProviderError(t *testing.T) {
	veto := &llm.ProviderAPIError{
		ProviderID: "grok-cli-proxy", Code: llm.UnifiedErrorCodeProviderOverload,
		RetryVeto: true, Message: "proxy declined retry",
	}
	client := &fakeClient{errors: []error{veto}}
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})

	_, err := engine.SubmitUserMessage(t.Context(), "do not retry this provider error")
	var providerErr *llm.ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.ProviderID != veto.ProviderID ||
		providerErr.Code != veto.Code || providerErr.Message != veto.Message || providerErr.RetryVeto != veto.RetryVeto ||
		strings.Contains(err.Error(), "failed after retries") {
		t.Fatalf("vetoed Agent Step error = %v, want original provider failure without retry exhaustion", err)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.calls) != 1 {
		t.Fatalf("provider calls = %d, want one vetoed attempt", len(client.calls))
	}
}

func TestReviewerOverloadUsesTheExistingRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		overload := &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
		client := &fakeClient{
			errors:    []error{overload, overload, overload, overload, overload, nil},
			responses: []llm.Response{{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(`{"suggestions":[]}`)}}},
		}
		engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
			Model: "gpt-6-sol",
			Reviewer: ReviewerConfig{
				Model: "gpt-6-sol",
			},
		})
		startedAt := time.Now()
		if _, err := runReviewerSuggestionsTestActiveStep(t.Context(), engine, "reviewer-overload", client); err != nil {
			t.Fatal(err)
		}
		if len(client.calls) != 6 || time.Since(startedAt) != 31*time.Second {
			t.Fatalf("Reviewer calls=%d elapsed=%s, want the existing ordinary retry schedule", len(client.calls), time.Since(startedAt))
		}
	})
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
		return llm.Response{ToolCalls: []llm.ToolCall{{ID: "incomplete", Name: "exec_command"}}}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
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
func TestRetryBudgetResetsAfterSuccessAndRetainsOrdinaryFailureCause(t *testing.T) {
	synctest.Test(t, testRetryBudgetResetsAfterSuccessAndRetainsOrdinaryFailureCause)
}

func testRetryBudgetResetsAfterSuccessAndRetainsOrdinaryFailureCause(t *testing.T) {
	cause := &llm.ProviderAPIError{StatusCode: textutil.Value(200), Code: llm.UnifiedErrorCodeUnknown}
	client := &fakeClient{errors: []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeUnknown}, nil, cause, cause, cause, cause, cause, cause}}
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	if _, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("first"), newObservedModelClient(client), llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"}, llm.StreamCallbacks{}, nil); err != nil {
		t.Fatalf("first generation: %v", err)
	}
	_, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("second"), newObservedModelClient(client), llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"}, llm.StreamCallbacks{}, nil)
	if !errors.Is(err, cause) || fakeClientCallCount(client) != 2+len(generateRetryDelays)+1 {
		t.Fatalf("exhausted overload = %v, calls = %d", err, fakeClientCallCount(client))
	}
}
func TestStatusFromRunErrorClassifiesStallAsFailed(t *testing.T) {
	t.Parallel()
	stall := fmt.Errorf("model generation failed after retries: %w", llm.ErrModelStreamStalled)
	if status := statusFromRunError(stall); status != RunStatusFailed {
		t.Fatalf("statusFromRunError(stall) = %v, want RunStatusFailed", status)
	}
}
