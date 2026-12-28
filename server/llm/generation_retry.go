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

const (
	providerOverloadRetryInitialDelay = 20 * time.Second
	providerOverloadRetryMaximumDelay = 5 * time.Minute
	overloadRetryWindow               = 20 * time.Minute
)

// GenerationRetryPolicy selects one mutually exclusive generation retry mode.
type GenerationRetryPolicy struct {
	kind generationRetryPolicyKind
}

type generationRetryPolicyKind uint8

const (
	generationRetryOrdinary generationRetryPolicyKind = iota
	generationRetrySingleAttempt
	generationRetryAgentStep
)

// OrdinaryGenerationRetryPolicy selects the standard retry schedule.
func OrdinaryGenerationRetryPolicy() GenerationRetryPolicy {
	return GenerationRetryPolicy{kind: generationRetryOrdinary}
}

// SingleAttemptGenerationRetryPolicy selects one provider dispatch.
func SingleAttemptGenerationRetryPolicy() GenerationRetryPolicy {
	return GenerationRetryPolicy{kind: generationRetrySingleAttempt}
}

// AgentStepGenerationRetryPolicy selects ordinary retries and bounded provider-overload retries.
func AgentStepGenerationRetryPolicy() GenerationRetryPolicy {
	return GenerationRetryPolicy{kind: generationRetryAgentStep}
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
	Policy            GenerationRetryPolicy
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
	return retryProvider(ctx, options.Schedule, options.Policy, reset, func() (Response, error) {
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

func RetryDecision(ctx context.Context, schedule GenerationRetrySchedule, attempt func() (DecisionResult, error)) (DecisionResult, error) {
	return retryProvider(ctx, schedule, OrdinaryGenerationRetryPolicy(), func() {}, attempt)
}

func retryProvider[T any](ctx context.Context, schedule GenerationRetrySchedule, policy GenerationRetryPolicy, reset func(), attempt func() (T, error)) (T, error) {
	var zero T
	var lastErr error
	ordinaryRetries := 0
	var overloadWindowDeadline *time.Time
	nextOverloadRetryDelay := providerOverloadRetryInitialDelay
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		resp, err := attempt()
		if err != nil && ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if err == nil {
			return resp, nil
		}
		if errors.Is(err, ErrProviderObservation) {
			return zero, err
		}
		var socketReadTimeout *responsesSocketReadTimeout
		if errors.Is(err, context.Canceled) ||
			(errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &socketReadTimeout)) {
			reset()
			return zero, err
		}
		providerOverloadRetry := policy.kind == generationRetryAgentStep && IsLongRetryError(err)
		if providerOverloadRetry && overloadWindowDeadline == nil {
			deadline := time.Now().Add(overloadRetryWindow)
			overloadWindowDeadline = &deadline
		}
		if !providerOverloadRetry && (IsNonRetriableModelError(err) || IsContextLengthOverflowError(err)) {
			if !HasHTTPStatus(err, 400) {
				reset()
			}
			return zero, err
		}
		reset()
		lastErr = err
		if policy.kind == generationRetrySingleAttempt {
			return zero, err
		}
		var delay time.Duration
		if providerOverloadRetry {
			delay = nextOverloadRetryDelay
			if delay >= time.Until(*overloadWindowDeadline) {
				break
			}
		} else {
			delays := schedule.Failures
			if errors.Is(err, ErrModelStreamStalled) {
				delays = schedule.StreamStalls
			}
			if llmerrors.IsMessageLimitError(err) {
				delays = delays[:min(len(delays), 3)]
			}
			index := ordinaryRetries
			ordinaryRetries++
			if index >= len(delays) {
				break
			}
			delay = delays[index]
		}
		if err := rpcwire.WaitForRetry(ctx, delay); err != nil {
			return zero, err
		}
		if providerOverloadRetry {
			if !time.Now().Before(*overloadWindowDeadline) {
				break
			}
			nextOverloadRetryDelay = min(nextOverloadRetryDelay*2, providerOverloadRetryMaximumDelay)
		}
	}
	return zero, fmt.Errorf("model request failed after retries: %w", lastErr)
}
