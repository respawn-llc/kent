package llm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"core/shared/llmerrors"
	"core/shared/rpcwire"
)

type GenerationRetrySchedule struct {
	Failures     []time.Duration
	StreamStalls []time.Duration
}

func DefaultGenerationRetrySchedule() GenerationRetrySchedule {
	return GenerationRetrySchedule{
		Failures:     []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second},
		StreamStalls: []time.Duration{time.Second},
	}
}

type GenerationAttempt func(context.Context, StreamCallbacks, func()) (Response, error)

type GenerationRetryOptions struct {
	Schedule          GenerationRetrySchedule
	SingleAttempt     bool
	NonRetryable      func(error) bool
	Callbacks         StreamCallbacks
	OnAttemptReset    func()
	OnAttemptFinished func()
}

// GenerateWithRetry owns generation-attempt policy; callers retain observation
// and streaming presentation around each provider attempt.
func GenerateWithRetry(ctx context.Context, attempt GenerationAttempt, options GenerationRetryOptions) (Response, error) {
	var emitted, reasoningEmitted bool
	reset := func() {
		if (emitted || reasoningEmitted) && options.OnAttemptReset != nil {
			options.OnAttemptReset()
		}
	}
	return retryProvider(ctx, options.Schedule, options.SingleAttempt, options.NonRetryable, reset, func() (Response, error) {
		emitted, reasoningEmitted = false, false
		var done atomic.Bool
		callbacks := options.Callbacks
		if options.Callbacks.OnAssistantSourceComplete != nil {
			callbacks.OnAssistantSourceComplete = func(source AssistantSource) {
				if done.Load() {
					return
				}
				emitted = true
				options.Callbacks.OnAssistantSourceComplete(source)
			}
		}
		if options.Callbacks.OnAssistantDelta != nil {
			callbacks.OnAssistantDelta = func(delta AssistantDelta) {
				if done.Load() || delta.Text == "" {
					return
				}
				emitted = true
				options.Callbacks.OnAssistantDelta(delta)
			}
		}
		if options.Callbacks.OnReasoningSummaryDelta != nil {
			callbacks.OnReasoningSummaryDelta = func(delta ReasoningSummaryDelta) {
				if done.Load() {
					return
				}
				reasoningEmitted = true
				options.Callbacks.OnReasoningSummaryDelta(delta)
			}
		}
		if options.Callbacks.OnOutputItem != nil {
			callbacks.OnOutputItem = func(item ResponseItem) {
				if done.Load() {
					return
				}
				emitted = true
				options.Callbacks.OnOutputItem(item)
			}
		}
		return attempt(ctx, callbacks, func() {
			done.Store(true)
			if options.OnAttemptFinished != nil {
				options.OnAttemptFinished()
			}
		})
	})
}

var ErrProviderObservation = errors.New("provider observation failed")

func RetryDecision(ctx context.Context, delays []time.Duration, attempt func() (DecisionResult, error)) (DecisionResult, error) {
	return retryProvider(ctx, GenerationRetrySchedule{Failures: delays}, false, nil, func() {}, attempt)
}

func retryProvider[T any](ctx context.Context, schedule GenerationRetrySchedule, single bool, terminal func(error) bool, reset func(), attempt func() (T, error)) (T, error) {
	var zero T
	var lastErr error
	for i := 0; ; i++ {
		resp, err := attempt()
		if err != nil && ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if err == nil {
			return resp, nil
		}
		if errors.Is(err, ErrProviderObservation) || terminal != nil && terminal(err) {
			return zero, err
		}
		var socketReadTimeout *responsesSocketReadTimeout
		if errors.Is(err, context.Canceled) ||
			(errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &socketReadTimeout)) {
			reset()
			return zero, err
		}
		if IsNonRetriableModelError(err) || IsContextLengthOverflowError(err) {
			if !HasHTTPStatus(err, 400) {
				reset()
			}
			return zero, err
		}
		reset()
		lastErr = err
		if single {
			return zero, err
		}
		delays := schedule.Failures
		if errors.Is(err, ErrModelStreamStalled) {
			delays = schedule.StreamStalls
		}
		if llmerrors.IsMessageLimitError(err) {
			delays = delays[:min(len(delays), 3)]
		}
		if i >= len(delays) {
			break
		}
		if err := rpcwire.WaitForRetry(ctx, delays[i]); err != nil {
			return zero, err
		}
	}
	return zero, fmt.Errorf("model request failed after retries: %w", lastErr)
}
