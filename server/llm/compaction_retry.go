package llm

import (
	"context"
	"fmt"
	"time"
)

type CompactionAttempt func(context.Context) (CompactionResponse, error)

type CompactionRetryOptions struct {
	Mode              RetryMode
	FailureDelays     []time.Duration
	NonRetryable      func(error) bool
	OnOverloadPolling func(bool)
}

func CompactWithRetry(ctx context.Context, attempt CompactionAttempt, options CompactionRetryOptions) (CompactionResponse, error) {
	wrapExhausted := func(err error) error {
		return fmt.Errorf("compaction request failed after retries: %w", err)
	}
	return runWithRetry(ctx, retryOperation[CompactionResponse]{
		attempt: attempt,
		isTerminalFailure: func(err error) bool {
			return (options.NonRetryable != nil && options.NonRetryable(err)) ||
				IsNonRetriableModelError(err) ||
				IsContextLengthOverflowError(err)
		},
		ordinaryRetry: func(err error, failures int) retryDecision {
			if failures >= len(options.FailureDelays) {
				return stopRetrying(wrapExhausted(err))
			}
			return retryAfter(options.FailureDelays[failures])
		},
		wrapExhausted: wrapExhausted,
	}, retryRunnerOptions{mode: options.Mode, onOverloadPolling: options.OnOverloadPolling})
}
