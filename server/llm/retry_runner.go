package llm

import (
	"context"
	"errors"
	"time"

	"core/shared/rpcwire"
)

const (
	firstProviderOverloadRetryDelay = 20 * time.Second
	maxProviderOverloadRetryDelay   = 5 * time.Minute
	providerOverloadRetryWindow     = 30 * time.Minute
)

type RetryMode uint8

const (
	RetryModeOrdinary RetryMode = iota
	RetryModeSingleAttempt
	RetryModeOverloadPolling
)

type retryDecisionKind uint8

const (
	retryDecisionRetry retryDecisionKind = iota + 1
	retryDecisionStop
)

type retryDecision struct {
	kind  retryDecisionKind
	delay time.Duration
	err   error
}

type retryDisposition uint8

const (
	retryDispositionNone retryDisposition = iota
	retryDispositionRetryable
	retryDispositionTerminal
)

type retryAttemptResult[T any] struct {
	value       T
	err         error
	disposition retryDisposition
}

func retryAfter(delay time.Duration) retryDecision {
	return retryDecision{kind: retryDecisionRetry, delay: delay}
}

func stopRetrying(err error) retryDecision {
	return retryDecision{kind: retryDecisionStop, err: err}
}

type retryOperation[T any] struct {
	attempt       func(context.Context) retryAttemptResult[T]
	ordinaryRetry func(error, int) retryDecision
	wrapExhausted func(error) error
}

type retryRunnerOptions struct {
	mode              RetryMode
	onOverloadPolling func(bool)
}

func runWithRetry[T any](ctx context.Context, operation retryOperation[T], options retryRunnerOptions) (T, error) {
	var empty T
	if options.mode > RetryModeOverloadPolling {
		return empty, errors.New("invalid retry mode")
	}
	ordinaryFailures := 0
	overloadDelay := firstProviderOverloadRetryDelay
	var overloadDeadline *time.Time
	polling := false
	setPolling := func(active bool) {
		if polling == active {
			return
		}
		polling = active
		if options.onOverloadPolling != nil {
			options.onOverloadPolling(active)
		}
	}
	defer func() {
		setPolling(false)
	}()

	for {
		attempt := operation.attempt(ctx)
		failureAt := time.Now()
		if attempt.err != nil && ctx.Err() != nil {
			return empty, ctx.Err()
		}
		if attempt.err == nil {
			if attempt.disposition != retryDispositionNone {
				panic("successful retry attempt returned a failure disposition")
			}
			return attempt.value, nil
		}
		if attempt.disposition == retryDispositionTerminal {
			setPolling(false)
			return empty, attempt.err
		}
		if attempt.disposition != retryDispositionRetryable {
			panic("failed retry attempt returned no valid disposition")
		}
		if options.mode == RetryModeSingleAttempt {
			setPolling(false)
			return empty, attempt.err
		}

		var overloadErr *ProviderAPIError
		if options.mode == RetryModeOverloadPolling {
			overloadErr = pollableOverloadProviderError(attempt.err)
		}
		if overloadErr != nil {
			if overloadErr.RetryVeto {
				setPolling(false)
				return empty, attempt.err
			}
			if overloadDeadline == nil {
				deadline := failureAt.Add(providerOverloadRetryWindow)
				overloadDeadline = &deadline
			}
			nextAttempt := failureAt.Add(overloadDelay)
			if overloadErr.RetryNotBefore != nil && overloadErr.RetryNotBefore.After(nextAttempt) {
				nextAttempt = *overloadErr.RetryNotBefore
			}
			if !nextAttempt.Before(*overloadDeadline) {
				setPolling(false)
				return empty, operation.wrapExhausted(attempt.err)
			}
			setPolling(true)
			if err := rpcwire.WaitForRetry(ctx, time.Until(nextAttempt)); err != nil {
				return empty, err
			}
			if ctx.Err() != nil {
				return empty, ctx.Err()
			}
			if !time.Now().Before(*overloadDeadline) {
				setPolling(false)
				return empty, operation.wrapExhausted(attempt.err)
			}
			overloadDelay = min(overloadDelay*2, maxProviderOverloadRetryDelay)
			continue
		}

		setPolling(false)
		decision := operation.ordinaryRetry(attempt.err, ordinaryFailures)
		switch decision.kind {
		case retryDecisionStop:
			return empty, decision.err
		case retryDecisionRetry:
			ordinaryFailures++
		default:
			panic("retry operation returned an invalid retry decision")
		}
		if err := rpcwire.WaitForRetry(ctx, decision.delay); err != nil {
			return empty, err
		}
	}
}

func pollableOverloadProviderError(err error) *ProviderAPIError {
	var providerErr *ProviderAPIError
	if errors.As(err, &providerErr) && providerErr.Code == UnifiedErrorCodeProviderOverload {
		return providerErr
	}
	return nil
}
