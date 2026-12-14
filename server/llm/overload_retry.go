package llm

import (
	"context"
	"errors"
	"time"

	"core/shared/rpcwire"
)

const (
	overloadRetryWindow  = 30 * time.Minute
	overloadRetryInitial = 20 * time.Second
	overloadRetryMaximum = 5 * time.Minute
)

type OverloadRetryDecision uint8

const (
	OverloadRetryNotApplicable OverloadRetryDecision = iota
	OverloadRetryStop
	OverloadRetryWait
)

// OverloadRetryPolicy tracks the polling window for one prepared request.
type OverloadRetryPolicy struct {
	windowStartedAt time.Time
	started         bool
	retries         uint
}

// Wait applies the overload schedule and waits before an eligible retry.
func (p *OverloadRetryPolicy) Wait(ctx context.Context, err error) (OverloadRetryDecision, error) {
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
		return OverloadRetryNotApplicable, nil
	}
	if providerErr.RetryVeto {
		return OverloadRetryStop, err
	}
	now := time.Now()
	if !p.started {
		p.windowStartedAt = now
		p.started = true
	}

	delay := overloadRetryInitial
	for retry := uint(0); retry < p.retries && delay < overloadRetryMaximum; retry++ {
		delay = min(delay*2, overloadRetryMaximum)
	}
	if providerErr.RetryNotBefore != nil {
		delay = max(delay, providerErr.RetryNotBefore.Sub(now))
	}
	if !p.canWait(delay, now) {
		return OverloadRetryStop, nil
	}
	p.retries++
	if err := rpcwire.WaitForRetry(ctx, delay); err != nil {
		return OverloadRetryStop, err
	}
	if !p.canDispatch(time.Now()) {
		return OverloadRetryStop, nil
	}
	return OverloadRetryWait, nil
}

func (p *OverloadRetryPolicy) canDispatch(now time.Time) bool {
	return !p.started || now.Before(p.windowStartedAt.Add(overloadRetryWindow))
}

func (p *OverloadRetryPolicy) canWait(delay time.Duration, now time.Time) bool {
	remaining := p.windowStartedAt.Add(overloadRetryWindow).Sub(now)
	return p.started && delay > 0 && delay < remaining
}
