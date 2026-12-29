package llm

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"core/shared/textutil"
)

func TestGenerationRetryBudgets(t *testing.T) {
	for _, test := range []struct {
		name         string
		err          error
		succeedAt    int
		wantAttempts int
		wantWait     time.Duration
	}{
		{"message limit exhausted", &ProviderAPIError{ProviderType: "response.incomplete", ProviderCode: "max_messages"}, 0, 4, 7 * time.Second},
		{"message limit recovers", &ProviderAPIError{ProviderType: "response.incomplete", ProviderCode: "max_messages"}, 3, 3, 3 * time.Second},
		{"other incomplete", &ProviderAPIError{ProviderType: "response.incomplete", ProviderCode: "max_output_tokens"}, 0, 1, 0},
		{"422 invalid parameters", &ProviderAPIError{StatusCode: textutil.Value(422)}, 0, 1, 0},
		{"ordinary transient", io.ErrUnexpectedEOF, 0, 6, 31 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				attempts := 0
				_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
					attempts++
					if attempts == test.succeedAt {
						return Response{}, nil
					}
					return Response{}, test.err
				}, GenerationRetryOptions{Schedule: DefaultGenerationRetrySchedule()})
				if attempts != test.wantAttempts || time.Since(start) != test.wantWait {
					t.Fatalf("attempts=%d elapsed=%s", attempts, time.Since(start))
				}
				if test.succeedAt > 0 {
					if err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, test.err) {
					t.Fatalf("lost provider error: %v", err)
				}
			})
		})
	}
}

func TestOverloadRetryRecoveryAndCancellation(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if interrupt {
				time.AfterFunc(time.Second, cancel)
			}
			calls := 0
			var attemptStarts []time.Duration
			start := time.Now()
			_, err := GenerateWithRetry(ctx, func(context.Context, StreamCallbacks, func()) (Response, error) {
				calls++
				attemptStarts = append(attemptStarts, time.Since(start))
				if calls < 7 {
					return Response{}, &ProviderAPIError{StatusCode: textutil.Value(400), Code: UnifiedErrorCodeProviderOverload}
				}
				return Response{}, nil
			}, GenerationRetryOptions{Policy: RetryAgentStep})
			if interrupt {
				if !errors.Is(err, context.Canceled) || len(attemptStarts) != 1 || time.Since(start) != time.Second {
					t.Fatalf("interrupted after %s, attempt starts=%v err=%v", time.Since(start), attemptStarts, err)
				}
			} else if err != nil || len(attemptStarts) != 7 || time.Since(start) != 15*time.Minute {
				t.Fatalf("recovery after %s, attempt starts=%v err=%v", time.Since(start), attemptStarts, err)
			} else {
				wantStarts := []time.Duration{0, 20 * time.Second, time.Minute, 140 * time.Second, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute}
				for index, want := range wantStarts {
					if attemptStarts[index] != want {
						t.Fatalf("attempt start %d = %s, want %s", index+1, attemptStarts[index], want)
					}
				}
			}
		})
	}
}

func TestOverloadRetryWindowIncludesAttemptReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		overload := &ProviderAPIError{StatusCode: textutil.Value(400), Code: UnifiedErrorCodeProviderOverload}
		attempts, resets := 0, 0
		_, err := GenerateWithRetry(t.Context(), func(_ context.Context, callbacks StreamCallbacks, _ func()) (Response, error) {
			attempts++
			callbacks.OnAssistantDelta(AssistantDelta{Text: "partial"})
			return Response{}, overload
		}, GenerationRetryOptions{
			Policy:    RetryAgentStep,
			Callbacks: StreamCallbacks{OnAssistantDelta: func(AssistantDelta) {}},
			OnAttemptReset: func() {
				resets++
				if resets == 1 {
					time.Sleep(overloadRetryWindow + time.Second)
				}
			},
		})
		if attempts != 1 || resets != 1 || !errors.Is(err, overload) || errors.Unwrap(err) == nil {
			t.Fatalf("attempts=%d resets=%d error=%v, want cutoff after reset finishes", attempts, resets, err)
		}
	})
}

func TestOrdinaryHTTP400KeepsImmediateFailureWithOverloadRetryEnabled(t *testing.T) {
	calls := 0
	_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
		calls++
		return Response{}, &ProviderAPIError{
			StatusCode: textutil.Value(400),
			Code:       UnifiedErrorCodeUnknown,
		}
	}, GenerationRetryOptions{Schedule: GenerationRetrySchedule{
		Failures: []time.Duration{time.Nanosecond},
	}, Policy: RetryAgentStep})
	if calls != 1 || !HasHTTPStatus(err, 400) {
		t.Fatalf("calls=%d error=%v, want one immediate HTTP 400 failure", calls, err)
	}
}

func TestGenerationRetryHonorsProviderRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retryAfter := 5 * time.Second
		start := time.Now()
		attempts := 0
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			if attempts == 2 {
				return Response{}, nil
			}
			return Response{}, &ProviderAPIError{StatusCode: textutil.Value(429), RetryAfter: &retryAfter}
		}, GenerationRetryOptions{Schedule: GenerationRetrySchedule{Failures: []time.Duration{time.Second}}})
		if err != nil {
			t.Fatal(err)
		}
		if attempts != 2 || time.Since(start) != retryAfter {
			t.Fatalf("attempts=%d elapsed=%s, want 2 attempts delayed by %s", attempts, time.Since(start), retryAfter)
		}
	})
}

func TestOverloadRetryWindowBoundsEffectiveRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retryAfter := 15 * time.Minute
		start := time.Now()
		attempts := 0
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			return Response{}, &ProviderAPIError{
				StatusCode: textutil.Value(400),
				Code:       UnifiedErrorCodeProviderOverload,
				RetryAfter: &retryAfter,
			}
		}, GenerationRetryOptions{Policy: RetryAgentStep})
		if attempts != 2 || time.Since(start) != retryAfter || err == nil {
			t.Fatalf("attempts=%d elapsed=%s err=%v, want two attempts bounded by %s", attempts, time.Since(start), err, retryAfter)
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

func TestRejectedAgentAttemptResetsProvisionalOutputBeforeRepair(t *testing.T) {
	rejected := &ProviderAPIError{StatusCode: textutil.Value(400), Code: UnifiedErrorCodeUnknown}
	var trace string
	_, err := GenerateWithRetry(t.Context(), func(_ context.Context, callbacks StreamCallbacks, finished func()) (Response, error) {
		callbacks.OnReasoningSummaryDelta(ReasoningSummaryDelta{Text: "partial"})
		finished()
		return Response{}, rejected
	}, GenerationRetryOptions{
		Policy: RetryAgentStep,
		Callbacks: StreamCallbacks{OnReasoningSummaryDelta: func(delta ReasoningSummaryDelta) {
			trace += delta.Text
		}},
		OnAttemptReset: func() { trace = "" },
	})
	if !errors.Is(err, rejected) || trace != "" {
		t.Fatalf("rejected attempt: trace=%q error=%v", trace, err)
	}
}

func TestGenerationRetryAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		timer := time.AfterFunc(2*time.Second, cancel)
		defer timer.Stop()
		start := time.Now()
		attempts := 0
		delay := maxProviderRetryAfter
		_, err := GenerateWithRetry(ctx, func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			return Response{}, &ProviderAPIError{StatusCode: textutil.Value(429), RetryAfter: &delay}
		}, GenerationRetryOptions{Schedule: GenerationRetrySchedule{Failures: []time.Duration{time.Second}}})
		if !errors.Is(err, context.Canceled) || attempts != 1 || time.Since(start) != 2*time.Second {
			t.Fatalf("attempts=%d elapsed=%s err=%v", attempts, time.Since(start), err)
		}
	})
}
