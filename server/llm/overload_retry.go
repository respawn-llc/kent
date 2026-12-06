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

type OverloadRetrySchedule struct {
	Delay  time.Duration
	Notice bool
}

type OverloadRetryPolicy struct {
	windowStartedAt time.Time
	started         bool
	retries         uint
	inEpisode       bool
}

func (p *OverloadRetryPolicy) Next(err error, now time.Time) (OverloadRetrySchedule, OverloadRetryDecision) {
	var providerErr *ProviderAPIError
	if !errors.As(err, &providerErr) || providerErr.Code != UnifiedErrorCodeProviderOverload {
		if p.inEpisode {
			p.inEpisode = false
			p.retries = 0
		}
		return OverloadRetrySchedule{}, OverloadRetryNotApplicable
	}
	if providerErr.RetryVeto {
		return OverloadRetrySchedule{}, OverloadRetryStop
	}
	if !p.started {
		p.windowStartedAt = now
		p.started = true
	}

	cutoff := p.windowStartedAt.Add(overloadRetryWindow)
	remaining := cutoff.Sub(now)
	if remaining <= 0 {
		return OverloadRetrySchedule{}, OverloadRetryStop
	}

	delay := overloadRetryInitial
	for retry := uint(0); retry < p.retries && delay < overloadRetryMaximum; retry++ {
		delay = min(delay*2, overloadRetryMaximum)
	}
	if providerErr.RetryNotBefore != nil {
		delay = max(delay, providerErr.RetryNotBefore.Sub(now))
	}
	if delay <= 0 || delay >= remaining {
		return OverloadRetrySchedule{}, OverloadRetryStop
	}
	p.retries++
	notice := !p.inEpisode
	p.inEpisode = true
	return OverloadRetrySchedule{Delay: delay, Notice: notice}, OverloadRetryWait
}

func (p *OverloadRetryPolicy) CanDispatchOverloadRetry(now time.Time) bool {
	return !p.started || now.Before(p.windowStartedAt.Add(overloadRetryWindow))
}
