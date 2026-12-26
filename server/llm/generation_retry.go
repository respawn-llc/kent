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
	NonRetryable      func(error) bool
	Callbacks         StreamCallbacks
	OnAttemptReset    func()
	OnAttemptFinished func()
}

// GenerateWithRetry owns generation-attempt policy; callers retain observation
// and streaming presentation around each provider attempt.
func GenerateWithRetry(ctx context.Context, attempt GenerationAttempt, options GenerationRetryOptions) (Response, error) {
	var lastErr error
	ordinaryRetries := 0
	overloadRetries := 0
	var overloadWindowDeadline *time.Time
	overloadRetryPending := false
	for {
		var emitted, reasoningEmitted bool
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
		if overloadRetryPending {
			overloadRetryPending = false
			if !time.Now().Before(*overloadWindowDeadline) {
				return Response{}, lastErr
			}
		}
		resp, err := attempt(ctx, callbacks, func() {
			done.Store(true)
			if options.OnAttemptFinished != nil {
				options.OnAttemptFinished()
			}
		})
		if err != nil && ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		if err == nil {
			return resp, nil
		}
		if options.NonRetryable != nil && options.NonRetryable(err) {
			return Response{}, err
		}
		reset := func() {
			if (emitted || reasoningEmitted) && options.OnAttemptReset != nil {
				options.OnAttemptReset()
			}
		}
		var socketReadTimeout *responsesSocketReadTimeout
		if errors.Is(err, context.Canceled) ||
			(errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &socketReadTimeout)) {
			reset()
			return Response{}, err
		}
		providerOverloadRetry := options.Policy.kind == generationRetryAgentStep && IsLongRetryError(err)
		if !providerOverloadRetry && (IsNonRetriableModelError(err) || IsContextLengthOverflowError(err)) {
			if !HasHTTPStatus(err, 400) {
				reset()
			}
			return Response{}, err
		}
		reset()
		lastErr = err
		if options.Policy.kind == generationRetrySingleAttempt {
			return Response{}, err
		}
		var delay time.Duration
		if providerOverloadRetry {
			if overloadWindowDeadline == nil {
				deadline := time.Now().Add(overloadRetryWindow)
				overloadWindowDeadline = &deadline
			}
			delay = providerOverloadRetryInitialDelay
			for retry := 0; retry < overloadRetries && delay < providerOverloadRetryMaximumDelay; retry++ {
				delay = min(delay*2, providerOverloadRetryMaximumDelay)
			}
			if delay >= time.Until(*overloadWindowDeadline) {
				return Response{}, err
			}
			overloadRetries++
			overloadRetryPending = true
		} else {
			delays := options.Schedule.Failures
			if errors.Is(err, ErrModelStreamStalled) {
				delays = options.Schedule.StreamStalls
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
			return Response{}, err
		}
	}
	return Response{}, fmt.Errorf("model generation failed after retries: %w", lastErr)
}
