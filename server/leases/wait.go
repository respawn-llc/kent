package leases

import (
	"context"
	"iter"
	"slices"
	"time"

	"core/shared/runtimeids"
)

func (r Result) Await(ctx context.Context) (Result, error) {
	if r.Pending == nil {
		return r, nil
	}
	select {
	case out := <-r.Pending:
		out.IgnoredMax = r.IgnoredMax
		out.Capacity = r.Capacity
		return out, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

type Waiter struct {
	Session  runtimeids.SessionIdentity
	Deadline time.Time
}
type request struct {
	Waiter
	timer *time.Timer
	done  chan Result
}

func (p *pool) waiters() iter.Seq[Waiter] {
	return func(yield func(Waiter) bool) {
		for _, q := range p.queue {
			if !yield(q.Waiter) {
				return
			}
		}
	}
}

func (p *pool) waiting(s runtimeids.SessionID) *request {
	for _, q := range p.queue {
		if q.Session.ID == s {
			return q
		}
	}
	return nil
}
func (o *Owner) enqueue(p *pool, s runtimeids.SessionIdentity, d time.Duration) <-chan Result {
	q := &request{Waiter: Waiter{s, time.Now().Add(d)}, done: make(chan Result, 1)}
	p.queue = append(p.queue, q)
	q.timer = time.AfterFunc(time.Until(q.Deadline), func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if p.waiting(s.ID) == q {
			p.finish(q, Result{Expired: true})
			o.advance(p)
		}
	})
	return q.done
}
func (p *pool) finish(q *request, r Result) {
	q.timer.Stop()
	i := slices.Index(p.queue, q)
	p.queue = slices.Delete(p.queue, i, i+1)
	q.done <- r
}
func (o *Owner) advance(p *pool) {
	for len(p.queue) > 0 && uint64(len(p.holders)) < p.capacity {
		q := p.queue[0]
		if !time.Now().Before(q.Deadline) {
			p.finish(q, Result{Expired: true})
			continue
		}
		g := o.grant(p, q.Session, false)
		p.finish(q, Result{Grant: g, Acquired: true})
	}
	o.publish(p)
}
func (o *Owner) Cancel(s runtimeids.SessionID, name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if p := o.pools[name]; p != nil {
		if q := p.waiting(s); q != nil {
			p.finish(q, Result{Canceled: true})
			o.advance(p)
			return true
		}
	}
	return false
}

type ClearedClaims struct {
	Released []string
	Canceled []string
}

func (o *Owner) Clear(s runtimeids.SessionID) *ClearedClaims {
	o.mu.Lock()
	defer o.mu.Unlock()
	cleared := o.clearClaims([]runtimeids.SessionID{s})
	if len(cleared.Released)+len(cleared.Canceled) == 0 {
		return nil
	}
	return &cleared
}

func (o *Owner) Interrupt(s runtimeids.SessionID) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	lost := o.clearClaims([]runtimeids.SessionID{s})
	if len(lost.Released)+len(lost.Canceled) == 0 {
		return
	}
	for _, name := range lost.Released {
		delete(o.announced[s], name)
	}
	for _, name := range lost.Canceled {
		delete(o.announced[s], name)
	}
	if previous := o.lost[s]; previous != nil {
		lost.Released = append(lost.Released, previous.Released...)
		lost.Canceled = append(lost.Canceled, previous.Canceled...)
	}
	slices.Sort(lost.Released)
	slices.Sort(lost.Canceled)
	lost.Released = slices.Compact(lost.Released)
	lost.Canceled = slices.Compact(lost.Canceled)
	o.lost[s] = &lost
}

// RemoveSessions clears claims and delivery cursors after committed removal.
func (o *Owner) RemoveSessions(sessions ...runtimeids.SessionID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.clearClaims(sessions)
	for _, s := range sessions {
		delete(o.announced, s)
		delete(o.lost, s)
	}
}

func (o *Owner) clearClaims(sessions []runtimeids.SessionID) ClearedClaims {
	var cleared ClearedClaims
	var changedPools []*pool
	for _, p := range o.pools {
		changed := false
		for _, s := range sessions {
			if q := p.waiting(s); q != nil {
				p.finish(q, Result{Canceled: true})
				cleared.Canceled = append(cleared.Canceled, p.name)
				changed = true
			}
			if g := p.held(s); g != nil {
				delete(p.holders, g.Slot)
				cleared.Released = append(cleared.Released, p.name)
				changed = true
			}
		}
		if changed {
			changedPools = append(changedPools, p)
		}
	}
	for _, p := range changedPools {
		o.advance(p)
	}
	return cleared
}
func (o *Owner) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	clear(o.announced)
	clear(o.lost)
	for _, p := range o.pools {
		for len(p.queue) > 0 {
			p.finish(p.queue[0], Result{Canceled: true})
		}
		clear(p.holders)
		o.publish(p)
	}
}
