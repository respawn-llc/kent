package leases

import (
	"context"
	"core/shared/runtimeids"
	"slices"
	"time"
)

func (r Result) Await(ctx context.Context) (Result, error) {
	if r.Pending == nil {
		return r, nil
	}
	select {
	case out := <-r.Pending:
		out.IgnoredMax = r.IgnoredMax
		out.Pool = r.Pool
		return out, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

type Waiter struct {
	Session  runtimeids.SessionID
	Deadline time.Time
}
type request struct {
	Waiter
	timer *time.Timer
	done  chan Result
}

func (p *pool) waiting(s runtimeids.SessionID) *request {
	for _, q := range p.queue {
		if q.Session == s {
			return q
		}
	}
	return nil
}
func (o *Owner) enqueue(p *pool, s runtimeids.SessionID, d time.Duration) <-chan Result {
	q := &request{Waiter: Waiter{s, time.Now().Add(d)}, done: make(chan Result, 1)}
	p.queue = append(p.queue, q)
	q.timer = time.AfterFunc(time.Until(q.Deadline), func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if p.waiting(s) == q {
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
func (o *Owner) Clear(sessions ...runtimeids.SessionID) []*View {
	o.mu.Lock()
	defer o.mu.Unlock()
	var lost []*View
	for _, p := range o.pools {
		changed := false
		for _, s := range sessions {
			if q := p.waiting(s); q != nil {
				p.finish(q, Result{Canceled: true})
				changed = true
			}
			if g := p.held(s); g != nil {
				delete(p.holders, g.Slot)
				changed = true
			}
		}
		if changed {
			lost = append(lost, o.Inspect(p.name))
			o.advance(p)
		}
	}
	return lost
}
func (o *Owner) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, p := range o.pools {
		for len(p.queue) > 0 {
			p.finish(p.queue[0], Result{Canceled: true})
		}
		clear(p.holders)
		o.publish(p)
	}
}
