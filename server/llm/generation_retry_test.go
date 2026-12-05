package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"core/shared/config"

	"github.com/openai/openai-go/v3/packages/ssestream"
)

func TestGenerationRetryBudgets(t *testing.T) {
	incomplete := func(reason string) func() error {
		return func() error {
			return newResponsesRequestErrorMapper(string(config.ConnectionGrokCLIProxy)).Map(
				&ssestream.StreamError{Event: ssestream.Event{
					Type: "response.incomplete",
					Data: []byte(`{"type":"response.incomplete","response":{"error":null,"incomplete_details":{"reason":"` + reason + `"}}}`),
				}},
				nil,
				"generate",
			)
		}
	}
	for _, test := range []struct {
		name         string
		failure      func() error
		succeedAt    int
		wantAttempts int
		wantWait     time.Duration
	}{
		{"message limit exhausted", incomplete("max_messages"), 0, 4, 7 * time.Second},
		{"message limit recovers", incomplete("max_messages"), 3, 3, 3 * time.Second},
		{"other incomplete", incomplete("max_output_tokens"), 0, 1, 0},
		{"ordinary transient", func() error { return io.ErrUnexpectedEOF }, 0, 6, 31 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failure := test.failure()
				start := time.Now()
				attempts := 0
				_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
					attempts++
					if attempts == test.succeedAt {
						return Response{}, nil
					}
					return Response{}, failure
				}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule()})
				if attempts != test.wantAttempts || time.Since(start) != test.wantWait {
					t.Fatalf("attempts=%d elapsed=%s", attempts, time.Since(start))
				}
				if test.succeedAt > 0 {
					if err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, failure) {
					t.Fatalf("lost provider error: %v", err)
				}
			})
		})
	}
}

func TestGenerationOverloadPollingRecoversAfterFirstScheduledWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		attempts := 0
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			if attempts == 1 {
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
			}
			return Response{}, nil
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling})
		if err != nil {
			t.Fatalf("generation failed: %v", err)
		}
		if attempts != 2 || time.Since(start) != 20*time.Second {
			t.Fatalf("attempts=%d elapsed=%s, want two attempts after 20 seconds", attempts, time.Since(start))
		}
	})
}

func TestGenerationOverloadPollingDoublesAndCapsItsDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attemptTimes []time.Duration
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attemptTimes = append(attemptTimes, time.Since(start))
			if len(attemptTimes) < 7 {
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
			}
			return Response{}, nil
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling})
		if err != nil {
			t.Fatalf("generation failed: %v", err)
		}
		want := []time.Duration{
			0,
			20 * time.Second,
			60 * time.Second,
			140 * time.Second,
			5 * time.Minute,
			10 * time.Minute,
			15 * time.Minute,
		}
		if len(attemptTimes) != len(want) {
			t.Fatalf("attempt times = %v, want %v", attemptTimes, want)
		}
		for index := range want {
			if attemptTimes[index] != want[index] {
				t.Fatalf("attempt times = %v, want %v", attemptTimes, want)
			}
		}
	})
}

func TestGenerationOverloadPollingDoesNotStartAfterItsThirtyMinuteWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attemptTimes []time.Duration
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attemptTimes = append(attemptTimes, time.Since(start))
			return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling})
		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
			t.Fatalf("error = %v, want terminal provider overload", err)
		}
		if time.Since(start) != 25*time.Minute || len(attemptTimes) != 9 {
			t.Fatalf("attempts=%d elapsed=%s, want nine attempts ending before the 30-minute cutoff", len(attemptTimes), time.Since(start))
		}
		for _, attemptTime := range attemptTimes {
			if attemptTime >= 30*time.Minute {
				t.Fatalf("provider attempt started at %s, on or after cutoff", attemptTime)
			}
		}
	})
}

func TestGenerationOverloadPollingHonorsProviderMinimumWithinWindow(t *testing.T) {
	for _, test := range []struct {
		name         string
		providerWait time.Duration
		wantAttempts int
		wantElapsed  time.Duration
	}{
		{name: "longer minimum wait", providerWait: 2 * time.Minute, wantAttempts: 2, wantElapsed: 2 * time.Minute},
		{name: "minimum beyond cutoff", providerWait: 31 * time.Minute, wantAttempts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				attempts := 0
				_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
					attempts++
					if attempts > 1 {
						return Response{}, nil
					}
					notBefore := start.Add(test.providerWait)
					return Response{}, &ProviderAPIError{
						Code: UnifiedErrorCodeProviderOverload, RetryNotBefore: &notBefore,
					}
				}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling})
				if test.providerWait <= 30*time.Minute {
					if err != nil {
						t.Fatalf("generation failed: %v", err)
					}
				} else {
					var providerErr *ProviderAPIError
					if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
						t.Fatalf("error = %v, want terminal provider overload", err)
					}
				}
				if attempts != test.wantAttempts || time.Since(start) != test.wantElapsed {
					t.Fatalf("attempts=%d elapsed=%s, want %d attempts after %s", attempts, time.Since(start), test.wantAttempts, test.wantElapsed)
				}
			})
		})
	}
}

func TestGenerationOverloadPollingHonorsNumericCodexEventWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reducer, err := providerErrorReducerForID("chatgpt-codex")
		if err != nil {
			t.Fatalf("get provider error reducer: %v", err)
		}
		mappedErr, ok := reducer.Reduce(
			&ssestream.StreamError{Event: ssestream.Event{Type: "error", Data: []byte(`{"type":"error","headers":{"Retry-After":120},"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)}},
			nil,
		)
		if !ok {
			t.Fatal("expected Codex event to map to provider error")
		}

		start := time.Now()
		attempts := 0
		_, err = GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			if attempts == 1 {
				return Response{}, mappedErr
			}
			return Response{}, nil
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling})
		if err != nil {
			t.Fatalf("generation failed: %v", err)
		}
		if attempts != 2 || time.Since(start) < 120*time.Second {
			t.Fatalf("attempts=%d elapsed=%s, want retry no earlier than 120 seconds", attempts, time.Since(start))
		}
	})
}

func TestGenerationOverloadPollingEndsWithoutAttemptForExcessiveRetryAfter(t *testing.T) {
	for _, test := range []struct {
		name                 string
		providerID           string
		headers              http.Header
		httpDateBeyondCutoff bool
	}{
		{name: "excessive seconds", providerID: "openai", headers: http.Header{"Retry-After": []string{"1e100"}}},
		{name: "positive parse overflow", providerID: "openai", headers: http.Header{"Retry-After": []string{"1e400"}}},
		{
			name:       "excessive milliseconds outrank shorter seconds",
			providerID: "openai",
			headers: http.Header{
				"Retry-After-Ms": []string{"1e100"},
				"Retry-After":    []string{"120"},
			},
		},
		{
			name:       "compatible standard seconds exceed polling window",
			providerID: "openai-compatible",
			headers:    http.Header{"Retry-After": []string{"9999999999"}},
		},
		{
			name:                 "HTTP date exceeds polling window",
			providerID:           "openai",
			httpDateBeyondCutoff: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				headers := test.headers
				if test.httpDateBeyondCutoff {
					headers = http.Header{
						"Retry-After": []string{
							time.Now().Add(providerOverloadRetryWindow + 2*time.Second).UTC().Format(http.TimeFormat),
						},
					}
				}
				response := &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     headers,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_is_overloaded","message":"capacity unavailable"}}`)),
				}
				mappedErr := newResponsesRequestErrorMapper(test.providerID).Map(nil, response, "OpenAI request failed")
				var mappedProviderErr *ProviderAPIError
				if !errors.As(mappedErr, &mappedProviderErr) {
					t.Fatalf("mapped error = %T, want ProviderAPIError", mappedErr)
				}

				start := time.Now()
				attempts := 0
				_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
					attempts++
					return Response{}, mappedErr
				}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling})
				var terminalProviderErr *ProviderAPIError
				if !errors.As(err, &terminalProviderErr) ||
					terminalProviderErr != mappedProviderErr ||
					attempts != 1 ||
					time.Since(start) != 0 {
					t.Fatalf("attempts=%d elapsed=%s error=%v, want original overload with no scheduled retry", attempts, time.Since(start), err)
				}
				if mappedProviderErr.RetryNotBefore == nil ||
					!mappedProviderErr.RetryNotBefore.After(start.Add(providerOverloadRetryWindow)) {
					t.Fatalf("retry-not-before = %v, want beyond polling window", mappedProviderErr.RetryNotBefore)
				}
			})
		})
	}
}

func TestGenerationOverloadPollingStopsOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		go func() {
			time.Sleep(5 * time.Second)
			cancel()
		}()

		attempts := 0
		var pollingChanges []bool
		_, err := GenerateWithRetry(ctx, func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling, OnOverloadPolling: func(active bool) {
			pollingChanges = append(pollingChanges, active)
		}})
		if !errors.Is(err, context.Canceled) || attempts != 1 || time.Since(start) != 5*time.Second {
			t.Fatalf("attempts=%d elapsed=%s err=%v, want cancellation during first wait", attempts, time.Since(start), err)
		}
		if len(pollingChanges) != 2 || !pollingChanges[0] || pollingChanges[1] {
			t.Fatalf("polling changes = %v, want entry then exit", pollingChanges)
		}
	})
}

func TestGenerationLeavesOverloadPollingForTheFirstDifferentError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attemptTimes []time.Duration
		var pollingChanges []bool
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attemptTimes = append(attemptTimes, time.Since(start))
			switch len(attemptTimes) {
			case 1:
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
			case 2:
				return Response{}, io.ErrUnexpectedEOF
			default:
				return Response{}, nil
			}
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling, OnOverloadPolling: func(active bool) {
			pollingChanges = append(pollingChanges, active)
		}})
		if err != nil {
			t.Fatalf("generation failed: %v", err)
		}
		want := []time.Duration{0, 20 * time.Second, 21 * time.Second}
		if len(attemptTimes) != len(want) {
			t.Fatalf("attempt times = %v, want %v", attemptTimes, want)
		}
		for index := range want {
			if attemptTimes[index] != want[index] {
				t.Fatalf("attempt times = %v, want %v", attemptTimes, want)
			}
		}
		if len(pollingChanges) != 2 || !pollingChanges[0] || pollingChanges[1] {
			t.Fatalf("polling changes = %v, want entry then exit", pollingChanges)
		}
	})
}

func TestOrdinaryRetryReturningToOverloadSharesOriginalCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		attempts := 0
		var pollingChanges []bool
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			switch attempts {
			case 1:
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
			case 2:
				return Response{}, io.ErrUnexpectedEOF
			case 3:
				notBefore := start.Add(30 * time.Minute)
				return Response{}, &ProviderAPIError{
					Code: UnifiedErrorCodeProviderOverload, RetryNotBefore: &notBefore,
				}
			default:
				return Response{}, nil
			}
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling, OnOverloadPolling: func(active bool) {
			pollingChanges = append(pollingChanges, active)
		}})
		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
			t.Fatalf("error = %v, want terminal provider overload", err)
		}
		if attempts != 3 || time.Since(start) != 21*time.Second {
			t.Fatalf("attempts=%d elapsed=%s, want no retry beyond the original cutoff", attempts, time.Since(start))
		}
		wantPollingChanges := []bool{true, false}
		if len(pollingChanges) != len(wantPollingChanges) {
			t.Fatalf("polling changes = %v, want %v", pollingChanges, wantPollingChanges)
		}
		for index := range wantPollingChanges {
			if pollingChanges[index] != wantPollingChanges[index] {
				t.Fatalf("polling changes = %v, want %v", pollingChanges, wantPollingChanges)
			}
		}
	})
}

func TestInFlightOverloadRetryMayFinishAfterCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attemptTimes []time.Duration
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attemptTimes = append(attemptTimes, time.Since(start))
			if len(attemptTimes) == 1 {
				notBefore := start.Add(29 * time.Minute)
				return Response{}, &ProviderAPIError{
					Code: UnifiedErrorCodeProviderOverload, RetryNotBefore: &notBefore,
				}
			}
			time.Sleep(2 * time.Minute)
			return Response{}, nil
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling})
		if err != nil {
			t.Fatalf("in-flight retry failed: %v", err)
		}
		if len(attemptTimes) != 2 ||
			attemptTimes[0] != 0 ||
			attemptTimes[1] != 29*time.Minute ||
			time.Since(start) != 31*time.Minute {
			t.Fatalf("attempt times=%v elapsed=%s, want retry at 29 minutes to finish at 31 minutes", attemptTimes, time.Since(start))
		}
	})
}

func TestGenerationOverloadRetryVetoReturnsProviderErrorWithoutRetrying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		response := &http.Response{
			StatusCode: grokOverloadedStatus,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_overloaded","message":"capacity unavailable"}}`)),
		}
		response.Header.Set("x-should-retry", "false")
		mappedErr := newResponsesRequestErrorMapper(string(config.ConnectionGrokCLIProxy)).Map(
			nil,
			response,
			"Grok request failed",
		)
		var providerErr *ProviderAPIError
		if !errors.As(mappedErr, &providerErr) ||
			providerErr.Code != UnifiedErrorCodeProviderOverload ||
			!providerErr.RetryVeto {
			t.Fatalf("normalized provider error = %+v, want vetoed HTTP 529 overload", providerErr)
		}
		attempts := 0
		var pollingChanges []bool
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			return Response{}, mappedErr
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule(), Mode: RetryModeOverloadPolling, OnOverloadPolling: func(active bool) {
			pollingChanges = append(pollingChanges, active)
		}})
		if err != mappedErr || attempts != 1 || time.Since(start) != 0 {
			t.Fatalf("attempts=%d err=%v, want original vetoed provider error with no retry", attempts, err)
		}
		if len(pollingChanges) != 0 {
			t.Fatalf("polling changes = %v, want no polling for vetoed overload", pollingChanges)
		}
	})
}

func TestGenerationOverloadPollingRetriesGrok529WithoutVeto(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		mappedErr := newResponsesRequestErrorMapper(string(config.ConnectionGrokCLIProxy)).Map(
			nil,
			&http.Response{
				StatusCode: grokOverloadedStatus,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_overloaded","message":"capacity unavailable"}}`)),
			},
			"Grok request failed",
		)
		attempts := 0
		var pollingChanges []bool
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			if attempts == 1 {
				return Response{}, mappedErr
			}
			return Response{}, nil
		}, GenerationRetryOptions{
			Schedule: DefaultGenerationRetrySchedule(),
			Mode:     RetryModeOverloadPolling,
			OnOverloadPolling: func(active bool) {
				pollingChanges = append(pollingChanges, active)
			},
		})
		if err != nil || attempts != 2 || time.Since(start) != firstProviderOverloadRetryDelay {
			t.Fatalf("attempts=%d elapsed=%s error=%v, want extended retry after the first overload delay", attempts, time.Since(start), err)
		}
		if len(pollingChanges) != 2 || !pollingChanges[0] || pollingChanges[1] {
			t.Fatalf("polling changes = %v, want entry then exit", pollingChanges)
		}
	})
}

func TestGenerationOutsideOverloadPolicyIgnoresProviderRetryVeto(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		attempts := 0
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			if attempts == 1 {
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload, RetryVeto: true}
			}
			return Response{}, nil
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule()})
		if err != nil {
			t.Fatalf("generation failed: %v", err)
		}
		if attempts != 2 || time.Since(start) != time.Second {
			t.Fatalf("attempts=%d elapsed=%s, want ordinary retry after one second", attempts, time.Since(start))
		}
	})
}

func TestGenerationOverloadPollingResetsPartialOutputBeforeRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts, deltas, resets := 0, 0, 0
		_, err := GenerateWithRetry(t.Context(), func(_ context.Context, callbacks StreamCallbacks, _ func()) (Response, error) {
			attempts++
			if callbacks.OnAssistantDelta != nil {
				callbacks.OnAssistantDelta(AssistantDelta{Text: "partial"})
			}
			if attempts == 1 {
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
			}
			return Response{}, nil
		}, GenerationRetryOptions{Schedule: GenerationRetrySchedule{Failures: []time.Duration{time.Nanosecond}}, Mode: RetryModeOverloadPolling, Callbacks: StreamCallbacks{OnAssistantDelta: func(AssistantDelta) {
			deltas++
		}},
			OnAttemptReset: func() { resets++ }})
		if err != nil {
			t.Fatalf("generation failed: %v", err)
		}
		if attempts != 2 || deltas != 2 || resets != 1 {
			t.Fatalf("attempts=%d deltas=%d resets=%d, want retry after resetting unfinished output", attempts, deltas, resets)
		}
	})
}

func TestGenerationMessageLimitRetryCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { time.Sleep(500 * time.Millisecond); cancel() }()
		attempts := 0
		_, err := GenerateWithRetry(ctx, func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			return Response{}, &ProviderAPIError{ProviderType: "response.incomplete", ProviderCode: "max_messages"}
		}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule()})
		if !errors.Is(err, context.Canceled) || attempts != 1 {
			t.Fatalf("attempts=%d err=%v", attempts, err)
		}
	})
}

func TestGenerationRetryResetsStatusOnlyAttempt(t *testing.T) {
	attempts, updates, resets := 0, 0, 0
	_, err := GenerateWithRetry(t.Context(), func(_ context.Context, callbacks StreamCallbacks, finished func()) (Response, error) {
		attempts++
		if attempts > 1 {
			return Response{}, nil
		}
		callbacks.OnReasoningSummaryDelta(ReasoningSummaryDelta{CurrentStatus: &ReasoningStatus{Text: "Transient status"}})
		finished()
		callbacks.OnReasoningSummaryDelta(ReasoningSummaryDelta{CurrentStatus: &ReasoningStatus{Text: "Late status"}})
		return Response{}, io.ErrUnexpectedEOF
	}, GenerationRetryOptions{
		Schedule: GenerationRetrySchedule{Failures: []time.Duration{time.Nanosecond}},
		Callbacks: StreamCallbacks{OnReasoningSummaryDelta: func(delta ReasoningSummaryDelta) {
			if delta.CurrentStatus == nil {
				t.Fatal("thinking status lost during retry delivery")
			}
			updates++
		}},
		OnAttemptReset: func() { resets++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || updates != 1 || resets != 1 {
		t.Fatalf("attempts=%d updates=%d resets=%d, want retry with one live status and reset", attempts, updates, resets)
	}
}
