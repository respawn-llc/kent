package llm

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestCompactWithRetryUsesOrdinaryScheduleWithoutOverloadOptIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attemptTimes []time.Duration
		_, err := CompactWithRetry(t.Context(), func(context.Context) (CompactionResponse, error) {
			attemptTimes = append(attemptTimes, time.Since(start))
			if len(attemptTimes) == 1 {
				return CompactionResponse{}, &ProviderAPIError{Code: UnifiedErrorCodeProviderOverload}
			}
			return CompactionResponse{}, nil
		}, CompactionRetryOptions{FailureDelays: []time.Duration{time.Second}})
		if err != nil {
			t.Fatalf("compaction failed: %v", err)
		}
		if len(attemptTimes) != 2 || attemptTimes[0] != 0 || attemptTimes[1] != time.Second {
			t.Fatalf("compaction attempts = %v, want ordinary one-second retry", attemptTimes)
		}
	})
}
