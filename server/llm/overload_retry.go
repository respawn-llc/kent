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

	delay := overloadRetryInitial
	for retry := uint(0); retry < p.retries && delay < overloadRetryMaximum; retry++ {
		delay = min(delay*2, overloadRetryMaximum)
	}
	if providerErr.RetryNotBefore != nil {
		delay = max(delay, providerErr.RetryNotBefore.Sub(now))
	}
	if !p.CanWaitOverloadRetry(delay, now) {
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

func (p *OverloadRetryPolicy) CanWaitOverloadRetry(delay time.Duration, now time.Time) bool {
	remaining := p.windowStartedAt.Add(overloadRetryWindow).Sub(now)
	return p.started && delay > 0 && delay < remaining
}

func (p *OverloadRetryPolicy) Wait(
	ctx context.Context,
	schedule OverloadRetrySchedule,
	commitNotice func() error,
) (bool, error) {
	if !p.CanWaitOverloadRetry(schedule.Delay, time.Now()) {
		return false, nil
	}
	if schedule.Notice && commitNotice != nil {
		if err := commitNotice(); err != nil {
			return false, err
		}
	}
	if !p.CanWaitOverloadRetry(schedule.Delay, time.Now()) {
		return false, nil
	}
	if err := rpcwire.WaitForRetry(ctx, schedule.Delay); err != nil {
		return false, err
	}
	return p.CanDispatchOverloadRetry(time.Now()), nil
}
