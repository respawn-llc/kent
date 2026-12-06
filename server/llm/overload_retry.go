package llm

import (
	"errors"
	"time"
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

type OverloadRetryPolicy struct {
	windowStartedAt time.Time
	started         bool
	retries         uint
}

func (p *OverloadRetryPolicy) Next(err error, now time.Time) (time.Duration, OverloadRetryDecision) {
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
		return 0, OverloadRetryNotApplicable
	}
	if providerErr.RetryVeto {
		return 0, OverloadRetryStop
	}
	if !p.started {
		p.windowStartedAt = now
		p.started = true
	}

	cutoff := p.windowStartedAt.Add(overloadRetryWindow)
	remaining := cutoff.Sub(now)
	if remaining <= 0 {
		return 0, OverloadRetryStop
	}

	delay := overloadRetryInitial
	for retry := uint(0); retry < p.retries && delay < overloadRetryMaximum; retry++ {
		delay = min(delay*2, overloadRetryMaximum)
	}
	if providerErr.RetryNotBefore != nil {
		delay = max(delay, providerErr.RetryNotBefore.Sub(now))
	}
	if delay <= 0 || delay >= remaining {
		return 0, OverloadRetryStop
	}
	p.retries++
	return delay, OverloadRetryWait
}

func (p *OverloadRetryPolicy) CanDispatch(now time.Time) bool {
	return !p.started || now.Before(p.windowStartedAt.Add(overloadRetryWindow))
}
