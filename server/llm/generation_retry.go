package llm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"core/shared/llmerrors"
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
	Mode              RetryMode
	Schedule          GenerationRetrySchedule
	NonRetryable      func(error) bool
	Callbacks         StreamCallbacks
	OnAttemptReset    func()
	OnAttemptFinished func()
	OnOverloadPolling func(bool)
}

// GenerateWithRetry owns generation-attempt policy; callers retain observation
// and streaming presentation around each provider attempt.
func GenerateWithRetry(ctx context.Context, attempt GenerationAttempt, options GenerationRetryOptions) (Response, error) {
	wrapExhausted := func(err error) error {
		return fmt.Errorf("model generation failed after retries: %w", err)
	}
	operation := retryOperation[Response]{
		attempt: func(ctx context.Context) retryAttemptResult[Response] {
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
			resetAttempt := func() {
				if (emitted || reasoningEmitted) && options.OnAttemptReset != nil {
					options.OnAttemptReset()
				}
			}
			response, err := attempt(ctx, callbacks, func() {
				done.Store(true)
				if options.OnAttemptFinished != nil {
					options.OnAttemptFinished()
				}
			})
			if err == nil {
				return retryAttemptResult[Response]{value: response}
			}
			callerDeclaredTerminalFailure := false
			if ctx.Err() == nil && options.NonRetryable != nil {
				callerDeclaredTerminalFailure = options.NonRetryable(err)
			}
			terminalModelFailure := IsNonRetriableModelError(err) || IsContextLengthOverflowError(err)
			terminalProvider400 := HasHTTPStatus(err, 400) && terminalModelFailure
			if ctx.Err() == nil && !callerDeclaredTerminalFailure && !terminalProvider400 {
				resetAttempt()
			}
			var socketReadTimeout *responsesSocketReadTimeout
			disposition := retryDispositionRetryable
			if ctx.Err() != nil ||
				callerDeclaredTerminalFailure ||
				errors.Is(err, context.Canceled) ||
				(errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &socketReadTimeout)) ||
				terminalModelFailure {
				disposition = retryDispositionTerminal
			}
			return retryAttemptResult[Response]{
				value: response, err: err, disposition: disposition,
			}
		},
		ordinaryRetry: func(err error, failures int) retryDecision {
			delays := options.Schedule.Failures
			if errors.Is(err, ErrModelStreamStalled) {
				delays = options.Schedule.StreamStalls
			}
			if llmerrors.IsMessageLimitError(err) {
				delays = delays[:min(len(delays), 3)]
			}
			if failures >= len(delays) {
				return stopRetrying(wrapExhausted(err))
			}
			return retryAfter(delays[failures])
		},
		wrapExhausted: wrapExhausted,
	}
	return runWithRetry(ctx, operation, retryRunnerOptions{
		mode:              options.Mode,
		onOverloadPolling: options.OnOverloadPolling,
	})
}
