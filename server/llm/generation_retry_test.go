package llm

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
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

func TestOverloadRetryPolicyReturnsVetoedProviderError(t *testing.T) {
	veto := &ProviderAPIError{
		Code:      UnifiedErrorCodeProviderOverload,
		RetryVeto: true,
	}
	decision, err := (&OverloadRetryPolicy{}).Wait(t.Context(), veto)
	if decision != OverloadRetryStop || err != veto {
		t.Fatalf("veto policy result = (%v, %v), want stop with original provider error", decision, err)
	}
}

func TestGenerationOverloadRetryScheduleGrowsAndCapsBeyondOrdinaryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		attempts := 0
		attemptTimes := make([]time.Duration, 0, 7)
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			attemptTimes = append(attemptTimes, time.Since(startedAt))
			if attempts == 7 {
				return Response{}, nil
			}
			return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
		}, GenerationRetryOptions{
			Schedule:            GenerationRetrySchedule{Failures: []time.Duration{time.Second}},
			OverloadRetryPolicy: &OverloadRetryPolicy{},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []time.Duration{0, 20 * time.Second, 60 * time.Second, 140 * time.Second, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute}
		if attempts != len(want) {
			t.Fatalf("attempts=%d, want %d", attempts, len(want))
		}
		for index, wantTime := range want {
			if attemptTimes[index] != wantTime {
				t.Fatalf("attempt %d started at %s, want %s", index+1, attemptTimes[index], wantTime)
			}
		}
	})
}

func TestGenerationOverloadRetryHonorsProviderMinimum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		attempts := 0
		attemptTimes := make([]time.Duration, 0, 2)
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			attemptTimes = append(attemptTimes, time.Since(startedAt))
			if attempts == 1 {
				retryAt := time.Now().Add(45 * time.Second)
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload, RetryNotBefore: &retryAt}
			}
			return Response{}, nil
		}, GenerationRetryOptions{
			Schedule:            GenerationRetrySchedule{Failures: []time.Duration{time.Second}},
			OverloadRetryPolicy: &OverloadRetryPolicy{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if attempts != 2 || len(attemptTimes) != 2 || attemptTimes[1] != 45*time.Second {
			t.Fatalf("attempts=%d attempt times=%v, want a 45s provider minimum", attempts, attemptTimes)
		}
	})
}

func TestGenerationOrdinaryFailureKeepsTheOverloadWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		attempts := 0
		attemptTimes := make([]time.Duration, 0, 4)
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			attemptTimes = append(attemptTimes, time.Since(startedAt))
			switch attempts {
			case 1, 3:
				return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
			case 2:
				return Response{}, io.ErrUnexpectedEOF
			default:
				return Response{}, nil
			}
		}, GenerationRetryOptions{
			Schedule:            GenerationRetrySchedule{Failures: []time.Duration{3 * time.Second}},
			OverloadRetryPolicy: &OverloadRetryPolicy{},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []time.Duration{0, 20 * time.Second, 23 * time.Second, 63 * time.Second}
		if attempts != len(want) {
			t.Fatalf("attempts=%d, want %d", attempts, len(want))
		}
		for index, wantTime := range want {
			if attemptTimes[index] != wantTime {
				t.Fatalf("attempt %d started at %s, want %s", index+1, attemptTimes[index], wantTime)
			}
		}
	})
}

func TestGenerationOverloadRetryDoesNotStartAnAttemptPastTheWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		attempts := 0
		_, err := GenerateWithRetry(t.Context(), func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
		}, GenerationRetryOptions{
			Schedule:            GenerationRetrySchedule{Failures: []time.Duration{time.Second}},
			OverloadRetryPolicy: &OverloadRetryPolicy{},
		})
		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
			t.Fatalf("expected terminal provider overload, got %v", err)
		}
		if attempts != 9 || time.Since(startedAt) != 25*time.Minute {
			t.Fatalf("attempts=%d elapsed=%s, want no dispatch at the 30-minute boundary", attempts, time.Since(startedAt))
		}
	})
}

func TestGenerationStopCancelsAnActiveOverloadWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		startedAt := time.Now()
		failureReturned := make(chan struct{})
		go func() {
			<-failureReturned
			time.Sleep(5 * time.Second)
			cancel()
		}()

		attempts := 0
		_, err := GenerateWithRetry(ctx, func(context.Context, StreamCallbacks, func()) (Response, error) {
			attempts++
			close(failureReturned)
			return Response{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
		}, GenerationRetryOptions{
			Schedule:            GenerationRetrySchedule{Failures: []time.Duration{time.Second}},
			OverloadRetryPolicy: &OverloadRetryPolicy{},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("retry wait error = %v, want Stop cancellation", err)
		}
		if attempts != 1 || time.Since(startedAt) != 5*time.Second {
			t.Fatalf("attempts=%d elapsed=%s, want cancellation during the active wait", attempts, time.Since(startedAt))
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
