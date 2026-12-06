package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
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

type timedOverloadRecoveryClient struct {
	fakeClient
	startedAt           time.Time
	requests            []time.Duration
	overloadFailures    int
	retryNotBeforeDelay time.Duration
	retryVeto           bool
	responseContent     string
	preparedRequests    []llm.Request
}

func (c *timedOverloadRecoveryClient) Generate(ctx context.Context, request llm.Request, callbacks llm.StreamCallbacks) (llm.Response, error) {
	c.requests = append(c.requests, time.Since(c.startedAt))
	c.preparedRequests = append(c.preparedRequests, request)
	if len(c.requests) <= c.overloadFailures {
		providerErr := &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload, RetryVeto: c.retryVeto}
		if len(c.requests) == 1 && c.retryNotBeforeDelay > 0 {
			retryNotBefore := time.Now().Add(c.retryNotBeforeDelay)
			providerErr.RetryNotBefore = &retryNotBefore
		}
		return llm.Response{}, providerErr
	}
	responseContent := c.responseContent
	if responseContent == "" {
		responseContent = "recovered"
	}
	return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value(responseContent)}}, nil
}

func TestGenerateWithRetryPollsOverloadAfterInitialDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mustCreateFileTestSession(t)
		client := &timedOverloadRecoveryClient{startedAt: time.Now(), overloadFailures: 2}
		engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})

		response, err := engine.SubmitUserMessage(context.Background(), "poll overload")
		if err != nil || response.Content == nil || *response.Content != "recovered" {
			t.Fatalf("Agent Step: %v", err)
		}
		want := []time.Duration{0, 20 * time.Second, 60 * time.Second}
		if len(client.requests) != len(want) {
			t.Fatalf("provider request offsets = %v, want %v", client.requests, want)
		}
		for index := range want {
			if client.requests[index] != want[index] {
				t.Fatalf("provider request offsets = %v, want %v", client.requests, want)
			}
		}
		if !reflect.DeepEqual(client.preparedRequests[0], client.preparedRequests[1]) {
			t.Fatal("overload poll changed the prepared request")
		}
		if !reflect.DeepEqual(client.preparedRequests[0], client.preparedRequests[2]) {
			t.Fatal("second overload poll changed the prepared request")
		}
		notices := 0
		for _, entry := range engine.ChatSnapshot().Entries {
			if entry.ProviderOverload != nil {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("persisted overload notices = %d, want one for the polling episode", notices)
		}
	})
}

func TestGenerateWithRetryDoublesOverloadDelayUpToMaximum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mustCreateFileTestSession(t)
		engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		client := &timedOverloadRecoveryClient{startedAt: time.Now(), overloadFailures: 5}

		_, err := engine.generateWithRetryClient(
			context.Background(),
			runtimeTestStepID("step"),
			newObservedModelClient(client),
			llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"},
			llm.StreamCallbacks{},
			nil,
		)
		want := []time.Duration{0, 20 * time.Second, 60 * time.Second, 140 * time.Second, 300 * time.Second, 600 * time.Second}
		if err != nil || len(client.requests) != len(want) {
			t.Fatalf("requests=%v err=%v, want recovery after %d overload rejections", client.requests, err, len(want)-1)
		}
		for index := range want {
			if client.requests[index] != want[index] {
				t.Fatalf("request offsets = %v, want %v", client.requests, want)
			}
		}
	})
}

func TestGenerateWithRetryHonorsLongerProviderRetryMinimum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mustCreateFileTestSession(t)
		engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		client := &timedOverloadRecoveryClient{
			startedAt:           time.Now(),
			overloadFailures:    1,
			retryNotBeforeDelay: 45 * time.Second,
		}

		_, err := engine.generateWithRetryClient(
			context.Background(),
			runtimeTestStepID("step"),
			newObservedModelClient(client),
			llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"},
			llm.StreamCallbacks{},
			nil,
		)
		if err != nil || len(client.requests) != 2 || client.requests[1] != 45*time.Second {
			t.Fatalf("request offsets=%v err=%v, want provider minimum at 45s", client.requests, err)
		}
	})
}

func TestGenerateWithRetryStopsOnProviderRetryVeto(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mustCreateFileTestSession(t)
		engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		client := &timedOverloadRecoveryClient{startedAt: time.Now(), overloadFailures: 1, retryVeto: true}

		_, err := engine.generateWithRetryClient(
			context.Background(),
			runtimeTestStepID("step"),
			newObservedModelClient(client),
			llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"},
			llm.StreamCallbacks{},
			nil,
		)
		var providerErr *llm.ProviderAPIError
		if !errors.As(err, &providerErr) || !providerErr.RetryVeto || len(client.requests) != 1 {
			t.Fatalf("requests=%v err=%v, want the vetoed provider error after one dispatch", client.requests, err)
		}
	})
}

type overloadThenOrdinarySuccessClient struct {
	fakeClient
	startedAt time.Time
	requests  []time.Duration
}

func (c *overloadThenOrdinarySuccessClient) Generate(_ context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.requests = append(c.requests, time.Since(c.startedAt))
	switch len(c.requests) {
	case 1:
		retryNotBefore := time.Now().Add(30*time.Minute - time.Second)
		return llm.Response{}, &llm.ProviderAPIError{
			Code: llm.UnifiedErrorCodeProviderOverload, RetryNotBefore: &retryNotBefore,
		}
	case 2:
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeUnknown}
	default:
		return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("recovered")}}, nil
	}
}

func TestOrdinaryRetryDispatchesAfterOverloadWindowExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &overloadThenOrdinarySuccessClient{startedAt: time.Now()}
		engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})

		response, err := engine.SubmitUserMessage(context.Background(), "retry ordinary failure")
		want := []time.Duration{0, 30*time.Minute - time.Second, 30 * time.Minute}
		if err != nil || response.Content == nil || *response.Content != "recovered" {
			t.Fatalf("response=%+v error=%v, want success after ordinary retry", response, err)
		}
		if len(client.requests) != len(want) {
			t.Fatalf("provider request offsets=%v, want %v", client.requests, want)
		}
		for index := range want {
			if client.requests[index] != want[index] {
				t.Fatalf("provider request offsets=%v, want %v", client.requests, want)
			}
		}
	})
}

type mixedOverloadRetryClient struct {
	fakeClient
	startedAt time.Time
	requests  []time.Duration
}

func (c *mixedOverloadRetryClient) Generate(_ context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.requests = append(c.requests, time.Since(c.startedAt))
	switch len(c.requests) {
	case 1:
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
	case 2:
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeUnknown}
	case 3:
		time.Sleep(30 * time.Minute)
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
	default:
		return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant}}, nil
	}
}

func TestGenerateWithRetryUsesOrdinaryRetryWithoutRenewingOverloadWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := mustCreateFileTestSession(t)
		engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		client := &mixedOverloadRetryClient{startedAt: time.Now()}

		_, err := engine.generateWithRetryClient(
			context.Background(),
			runtimeTestStepID("step"),
			newObservedModelClient(client),
			llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"},
			llm.StreamCallbacks{},
			nil,
		)
		want := []time.Duration{0, 20 * time.Second, 21 * time.Second}
		var providerErr *llm.ProviderAPIError
		if !errors.As(err, &providerErr) || providerErr.Code != llm.UnifiedErrorCodeProviderOverload {
			t.Fatalf("error = %v, want the last provider overload error", err)
		}
		if len(client.requests) != len(want) || time.Since(client.startedAt) != 30*time.Minute+21*time.Second {
			t.Fatalf("requests=%v elapsed=%s err=%v, want no retry after the original 30-minute window", client.requests, time.Since(client.startedAt), err)
		}
		for index := range want {
			if client.requests[index] != want[index] {
				t.Fatalf("request offsets = %v, want %v", client.requests, want)
			}
		}
	})
}

type separatedOverloadEpisodesClient struct {
	fakeClient
	requests []time.Duration
	started  time.Time
}

func (c *separatedOverloadEpisodesClient) Generate(_ context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.requests = append(c.requests, time.Since(c.started))
	switch len(c.requests) {
	case 1, 3:
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
	case 2:
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeUnknown}
	default:
		return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("recovered")}}, nil
	}
}

func TestNewOverloadEpisodeGetsOneNoticeWithoutRenewingTheWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &separatedOverloadEpisodesClient{started: time.Now()}
		store := mustCreateFileTestSession(t)
		engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})

		response, err := engine.SubmitUserMessage(context.Background(), "poll separate overload episodes")
		want := []time.Duration{0, 20 * time.Second, 21 * time.Second, 41 * time.Second}
		if err != nil || response.Content == nil || *response.Content != "recovered" {
			t.Fatalf("response=%+v error=%v, want recovery", response, err)
		}
		if len(client.requests) != len(want) {
			t.Fatalf("provider request offsets=%v, want %v", client.requests, want)
		}
		for index := range want {
			if client.requests[index] != want[index] {
				t.Fatalf("provider request offsets=%v, want %v", client.requests, want)
			}
		}
		notices := 0
		for _, entry := range engine.ChatSnapshot().Entries {
			if entry.ProviderOverload != nil {
				notices++
			}
		}
		if notices != 2 {
			t.Fatalf("persisted overload notices=%d, want one for each polling episode", notices)
		}
	})
}

type stopDuringOverloadWaitClient struct {
	fakeClient
	attempts     atomic.Int32
	firstAttempt chan struct{}
}

func (c *stopDuringOverloadWaitClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	if c.attempts.Add(1) == 1 {
		close(c.firstAttempt)
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
	}
	return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("recovered")}}, nil
}

func TestStopInterruptsAcceptedOverloadRetryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &stopDuringOverloadWaitClient{firstAttempt: make(chan struct{})}
		store := mustCreateFileTestSession(t)
		engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		result := make(chan error, 1)
		go func() {
			_, err := engine.SubmitUserMessage(t.Context(), "poll overload")
			result <- err
		}()
		<-client.firstAttempt
		synctest.Wait()
		records, err := collectTestEventRecords(store)
		if err != nil {
			t.Fatalf("read committed notice event: %v", err)
		}
		notices := 0
		for _, event := range records {
			entry, ok := mustSessionEventPayload(event.Record).(session.LocalEntryRecord)
			if ok && entry.ProviderOverload != nil {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("committed overload notices before Stop = %d, want one", notices)
		}

		interrupted, err := engine.TryInterruptActiveRun()
		if err != nil || !interrupted {
			t.Fatalf("Stop interrupted=%t error=%v, want active Step interruption", interrupted, err)
		}
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("stopped Step error = %v, want cancellation", err)
		}
		synctest.Sleep(20 * time.Second)
		if attempts := client.attempts.Load(); attempts != 1 {
			t.Fatalf("provider attempts after Stop = %d, want one", attempts)
		}
	})
}

type retryingEventsClient struct {
	fakeClient
	attempts int
	failure  error
}

func (c *retryingEventsClient) Generate(_ context.Context, _ llm.Request, callbacks llm.StreamCallbacks) (llm.Response, error) {
	c.attempts++
	callbacks.OnAssistantDelta(llm.AssistantDelta{Text: "x"})
	callbacks.OnReasoningSummaryDelta(llm.ReasoningSummaryDelta{Text: "x"})
	if c.attempts == 1 {
		failure := c.failure
		if failure == nil {
			failure = &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeUnknown}
		}
		return llm.Response{ToolCalls: []llm.ToolCall{{ID: "incomplete", Name: "exec_command"}}}, failure
	}
	return llm.Response{}, nil
}
func TestRequiredRetryClearsIncompleteAssistantReasoningAndTools(t *testing.T) {
	testRequiredRetryClearsIncompleteAssistantReasoningAndTools(t, nil)
}

func TestRequiredOverloadRetryClearsIncompleteAssistantReasoningAndTools(t *testing.T) {
	testRequiredRetryClearsIncompleteAssistantReasoningAndTools(t, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload})
}

func testRequiredRetryClearsIncompleteAssistantReasoningAndTools(t *testing.T, failure error) {
	synctest.Test(t, func(t *testing.T) {
		testRequiredRetryClearsIncompleteAssistantReasoningAndToolsInStep(t, failure)
	})
}

func testRequiredRetryClearsIncompleteAssistantReasoningAndToolsInStep(t *testing.T, failure error) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	var sequence []EventKind
	resp, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("step"), newObservedModelClient(&retryingEventsClient{failure: failure}), llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeRequired, ReasoningEffort: "high"}, llm.StreamCallbacks{
		OnAssistantDelta:        func(_ llm.AssistantDelta) { sequence = append(sequence, EventAssistantDelta) },
		OnReasoningSummaryDelta: func(_ llm.ReasoningSummaryDelta) { sequence = append(sequence, EventReasoningDelta) },
	}, func() { sequence = append(sequence, EventAssistantDeltaReset, EventReasoningDeltaReset) })
	if err != nil || len(resp.response.ToolCalls) != 0 || len(sequence) != 6 || sequence[0] != EventAssistantDelta || sequence[1] != EventReasoningDelta || sequence[2] != EventAssistantDeltaReset || sequence[3] != EventReasoningDeltaReset || sequence[4] != EventAssistantDelta || sequence[5] != EventReasoningDelta {
		t.Fatalf("required retry = response:%+v error:%v sequence:%v", resp, err, sequence)
	}
}

func TestRetryBudgetResetsAfterSuccessAndRetainsOverloadCause(t *testing.T) {
	synctest.Test(t, testRetryBudgetResetsAfterSuccessAndRetainsOverloadCause)
}

func testRetryBudgetResetsAfterSuccessAndRetainsOverloadCause(t *testing.T) {
	cause := &llm.ProviderAPIError{StatusCode: textutil.Value(200), Code: llm.UnifiedErrorCodeProviderOverload}
	client := &fakeClient{errors: []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(503), Code: llm.UnifiedErrorCodeUnknown}, nil, cause, cause, cause, cause, cause, cause, cause, cause, cause}}
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	if _, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("first"), newObservedModelClient(client), llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"}, llm.StreamCallbacks{}, nil); err != nil {
		t.Fatalf("first generation: %v", err)
	}
	overloadStartedAt := time.Now()
	_, err := engine.generateWithRetryClient(context.Background(), runtimeTestStepID("second"), newObservedModelClient(client), llm.Request{Model: "gpt-6-sol", ToolChoiceMode: llm.ToolChoiceModeAutomatic, ReasoningEffort: "high"}, llm.StreamCallbacks{}, nil)
	if !errors.Is(err, cause) || fakeClientCallCount(client) != 2+9 || time.Since(overloadStartedAt) != 25*time.Minute {
		t.Fatalf("exhausted overload = %v, calls = %d, elapsed = %s", err, fakeClientCallCount(client), time.Since(overloadStartedAt))
	}
}
func TestStatusFromRunErrorClassifiesStallAsFailed(t *testing.T) {
	t.Parallel()
	stall := fmt.Errorf("model generation failed after retries: %w", llm.ErrModelStreamStalled)
	if status := statusFromRunError(stall); status != RunStatusFailed {
		t.Fatalf("statusFromRunError(stall) = %v, want RunStatusFailed", status)
	}
}
