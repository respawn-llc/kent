package leases

import (
	"maps"
	"slices"
	"sync"
	"time"

	"core/shared/runtimeids"
)

type Owner struct {
	mu           sync.Mutex
	pools        map[string]*pool
	sequence     uint64
	views        sync.Map
	observations map[*Dependency]struct{}
	announced    map[runtimeids.SessionID]map[string]announcement
	lost         map[runtimeids.SessionID]*ClearedClaims
}

func New() *Owner {
	return &Owner{
		pools:     make(map[string]*pool),
		announced: make(map[runtimeids.SessionID]map[string]announcement),
		lost:      make(map[runtimeids.SessionID]*ClearedClaims),
	}
}

type pool struct {
	name     string
	capacity uint64
	holders  map[uint64]Grant
	queue    []*request
}
type Grant struct {
	Session  runtimeids.SessionIdentity
	Slot, ID uint64
	Since    time.Time
}
type View struct {
	Name     string
	Capacity uint64
	Holders  []Grant
	Queue    []Waiter
}
type Options struct {
	Max   *uint64
	Force bool
	Wait  *time.Duration
}
type Result struct {
	Grant                             *Grant
	Acquired, IgnoredMax, Overflow    bool
	Capacity                          *uint64
	Pool                              *View
	Limited                           bool
	Pending                           <-chan Result
	AlreadyPending, Expired, Canceled bool
	Cycle                             []Dependency
}

func (p *pool) held(s runtimeids.SessionID) *Grant {
	for _, g := range p.holders {
		if g.Session.ID == s {
			return &g
		}
	}
	return nil
}
func (o *Owner) Claim(identity runtimeids.SessionIdentity, name string, opt Options) Result {
	s := identity.ID
	o.mu.Lock()
	defer o.mu.Unlock()
	p := o.pools[name]
	r := Result{IgnoredMax: p != nil && opt.Max != nil}
	if p == nil {
		if len(o.pools) >= 1000 {
			return Result{Limited: true}
		}
		p = &pool{name: name, capacity: 1, holders: make(map[uint64]Grant)}
		if opt.Max != nil {
			p.capacity = *opt.Max
		}
		o.pools[name] = p
	}
	r.Capacity = new(p.capacity)
	r.Grant = p.held(s)
	if p.waiting(s) != nil {
		r.AlreadyPending = true
		r.Pool = o.Inspect(name)
		return r
	}
	if r.Grant == nil {
		full := uint64(len(p.holders)) >= p.capacity
		if full && opt.Wait != nil {
			if !opt.Force {
				if cycle := o.cycle(s, p.dependencies(s)); cycle != nil {
					r.Cycle = cycle
					return r
				}
			}
			r.Pending = o.enqueue(p, identity, *opt.Wait)
			o.publish(p)
			return r
		} else if !full || opt.Force {
			r.Overflow = full
			r.Grant = o.grant(p, identity, full)
			r.Acquired = true
			o.publish(p)
		} else {
			r.Pool = o.Inspect(name)
		}
	}
	return r
}
func (o *Owner) grant(p *pool, s runtimeids.SessionIdentity, overflow bool) *Grant {
	slot := uint64(1)
	if overflow {
		slot = p.capacity + 1
	}
	for {
		if _, used := p.holders[slot]; !used {
			break
		}
		slot++
	}
	o.sequence++
	g := Grant{s, slot, o.sequence, time.Now()}
	p.holders[slot] = g
	return &g
}
func (o *Owner) publish(p *pool) {
	if len(p.holders) == 0 {
		delete(o.pools, p.name)
		o.views.Delete(p.name)
		return
	}
	holders := slices.Collect(maps.Values(p.holders))
	slices.SortFunc(holders, func(a, b Grant) int { return a.Since.Compare(b.Since) })
	v := &View{Name: p.name, Capacity: p.capacity, Holders: holders, Queue: slices.Collect(p.waiters())}
	o.views.Store(p.name, v)
}
func (o *Owner) Release(s runtimeids.SessionID, name string, id *uint64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	p := o.pools[name]
	if p == nil {
		return false
	}
	g := p.held(s)
	if g == nil || id != nil && g.ID != *id {
		return false
	}
	delete(p.holders, g.Slot)
	o.advance(p)
	return true
}
func (o *Owner) Inspect(name string) *View {
	v, _ := o.views.Load(name)
	view, _ := v.(*View)
	return view
}
func (o *Owner) List() []*View {
	var views []*View
	o.views.Range(func(_, v any) bool { views = append(views, v.(*View)); return true })
	return views
}
