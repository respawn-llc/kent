package runtime

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"core/server/llm"
	"core/shared/textutil"
)

type timedCompactionRetryClient struct {
	fakeCompactionClient
	startedAt          time.Time
	generationRequests []time.Duration
	generationInputs   []llm.Request
	compactionRequests []time.Duration
	compactionInputs   []llm.CompactionRequest
}

func (c *timedCompactionRetryClient) Generate(_ context.Context, request llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.generationRequests = append(c.generationRequests, time.Since(c.startedAt))
	c.generationInputs = append(c.generationInputs, request)
	if len(c.generationRequests) == 1 {
		return llm.Response{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
	}
	return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("summary")}}, nil
}

func (c *timedCompactionRetryClient) Compact(_ context.Context, request llm.CompactionRequest) (llm.CompactionResponse, error) {
	c.compactionRequests = append(c.compactionRequests, time.Since(c.startedAt))
	c.compactionInputs = append(c.compactionInputs, request)
	if len(c.compactionRequests) == 1 {
		return llm.CompactionResponse{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}
	}
	return remoteCompactionReplacement(1_000, 100, 200_000), nil
}

func TestCompactionRetryPollingSelection(t *testing.T) {
	for _, test := range []struct {
		name       string
		local      bool
		retry      modelRequestRetryPolicy
		wantCalls  int
		wantOffset time.Duration
	}{
		{name: "regular native", retry: modelRequestRetriesAllowed, wantCalls: 2, wantOffset: 20 * time.Second},
		{name: "regular local", local: true, retry: modelRequestRetriesAllowed, wantCalls: 2, wantOffset: 20 * time.Second},
		{name: "speculative native", retry: modelRequestSingleAttempt, wantCalls: 1},
		{name: "speculative local", local: true, retry: modelRequestSingleAttempt, wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stepID := runtimeTestStepID("compaction-retry")
				client := &timedCompactionRetryClient{startedAt: time.Now()}
				engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
				input := llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleAssistant, Content: textutil.Value("history")}})

				err := runTestActiveStep(engine, stepID, func() error {
					if test.local {
						factory, err := engine.localCompactionDispatchRequestFactory(stepID)
						if err != nil {
							return err
						}
						_, _, _, err = engine.localCompactionSummaryWithRepair(
							context.Background(),
							stepID,
							input,
							"summarize",
							factory,
							test.retry,
						)
						return err
					}
					request, err := engine.compactionRequest(context.Background(), input, "summarize")
					if err != nil {
						return err
					}
					_, err = engine.compactWithRetry(context.Background(), stepID, newObservedModelClient(client), request, test.retry)
					return err
				})

				requests := client.compactionRequests
				if test.local {
					requests = client.generationRequests
				}
				if len(requests) != test.wantCalls {
					t.Fatalf("provider request offsets=%v error=%v, want %d requests", requests, err, test.wantCalls)
				}
				if test.wantCalls == 2 {
					if err != nil || requests[1] != test.wantOffset {
						t.Fatalf("provider request offsets=%v error=%v, want recovery at %s", requests, err, test.wantOffset)
					}
					inputs := client.compactionInputs
					if test.local {
						inputs = client.generationInputs
					}
					if !reflect.DeepEqual(inputs[0], inputs[1]) {
						t.Fatal("compaction poll changed the prepared request")
					}
				} else {
					var providerErr *llm.ProviderAPIError
					if !errors.As(err, &providerErr) || providerErr.Code != llm.UnifiedErrorCodeProviderOverload || time.Since(client.startedAt) != 0 {
						t.Fatalf("provider request offsets=%v elapsed=%s error=%v, want immediate single-attempt overload", requests, time.Since(client.startedAt), err)
					}
				}
			})
		})
	}
}

func TestRegularCompactionPathsSelectOverloadPolling(t *testing.T) {
	for _, mode := range []string{"native", "local"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &timedCompactionRetryClient{startedAt: time.Now()}
				engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{
					Model: "gpt-6-sol", CompactionMode: mode,
				})
				if err := engine.steerRuntime(steerMessagesWithPersistenceIntent(
					steeringPriorityNormal,
					steeringMessageEventDefault,
					true,
					[]llm.Message{{Role: llm.RoleUser, Content: textutil.Value("history")}},
				)); err != nil {
					t.Fatalf("persist compaction input: %v", err)
				}
				stepID := runtimeTestStepID("selected-compaction")

				err := runTestActiveStep(engine, stepID, func() error {
					_, _, err := engine.compactNow(
						context.Background(),
						stepID,
						compactionModeManual,
						compactionInstructionsInput{},
						true,
					)
					return err
				})
				requests := client.compactionRequests
				inputs := client.compactionInputs
				if mode == "local" {
					requests = client.generationRequests
					inputs = nil
				}
				if err != nil || len(requests) != 2 || requests[1] != 20*time.Second {
					t.Fatalf("compaction request offsets=%v error=%v, want overload retry at 20s", requests, err)
				}
				if mode == "native" && !reflect.DeepEqual(inputs[0], inputs[1]) {
					t.Fatal("native compaction poll changed the prepared request")
				}
			})
		})
	}
}

type overloadThenOrdinaryCompactionClient struct {
	fakeCompactionClient
	startedAt time.Time
	requests  []time.Duration
}

func (c *overloadThenOrdinaryCompactionClient) Compact(_ context.Context, _ llm.CompactionRequest) (llm.CompactionResponse, error) {
	c.requests = append(c.requests, time.Since(c.startedAt))
	switch len(c.requests) {
	case 1:
		retryNotBefore := time.Now().Add(30*time.Minute - time.Second)
		return llm.CompactionResponse{}, &llm.ProviderAPIError{
			Code: llm.UnifiedErrorCodeProviderOverload, RetryNotBefore: &retryNotBefore,
		}
	case 2:
		return llm.CompactionResponse{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeUnknown}
	default:
		return llm.CompactionResponse{}, nil
	}
}

func TestCompactionOrdinaryRetryDispatchesAfterOverloadWindowExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stepID := runtimeTestStepID("compaction-retry-cutoff")
		client := &overloadThenOrdinaryCompactionClient{startedAt: time.Now()}
		engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
		input := llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleAssistant, Content: textutil.Value("history")}})

		err := runTestActiveStep(engine, stepID, func() error {
			request, err := engine.compactionRequest(context.Background(), input, "summarize")
			if err != nil {
				return err
			}
			_, err = engine.compactWithRetry(
				context.Background(),
				stepID,
				newObservedModelClient(client),
				request,
				modelRequestRetriesAllowed,
			)
			return err
		})
		want := []time.Duration{0, 30*time.Minute - time.Second, 30 * time.Minute}
		if err != nil || len(client.requests) != len(want) {
			t.Fatalf("compaction requests=%v error=%v, want recovery after ordinary retry", client.requests, err)
		}
		for index := range want {
			if client.requests[index] != want[index] {
				t.Fatalf("compaction request offsets=%v, want %v", client.requests, want)
			}
		}
	})
}
