package leases

import (
	"cmp"
	"slices"
	"time"

	"core/shared/runtimeids"
)

type announcement struct {
	grant      *Grant
	wait       *PendingClaim
	followedUp bool
}

type Holding struct {
	Name  string
	Grant Grant
}

type PendingClaim struct {
	Name     string
	Deadline time.Time
	Holders  []Grant
}

// Holdings carries the claims used to prepare one Developer notice.
type Holdings struct {
	Lost          *ClearedClaims
	Current       []Holding
	Pending       []PendingClaim
	Removed       []string
	Changed       bool
	NeedsFollowUp bool
}

func (o *Owner) Holdings(id runtimeids.SessionID) Holdings {
	if o == nil {
		return Holdings{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	previous := o.announced[id]
	snapshot := Holdings{Lost: o.lost[id], Changed: o.lost[id] != nil}
	for name, p := range o.pools {
		g := p.held(id)
		if g == nil {
			if q := p.waiting(id); q != nil {
				wait := PendingClaim{name, q.Deadline, o.Inspect(name).Holders}
				snapshot.Pending = append(snapshot.Pending, wait)
				last := previous[name].wait
				if last == nil || last.Deadline != wait.Deadline || !slices.Equal(last.Holders, wait.Holders) {
					snapshot.Changed = true
				}
			}
			continue
		}
		snapshot.Current = append(snapshot.Current, Holding{name, *g})
		last := previous[name]
		sameGrant := last.grant != nil && last.grant.ID == g.ID
		if !sameGrant {
			snapshot.Changed = true
		}
		if !sameGrant || !last.followedUp {
			snapshot.NeedsFollowUp = true
		}
	}
	for name := range previous {
		if p := o.pools[name]; p == nil || p.held(id) == nil && p.waiting(id) == nil {
			snapshot.Removed = append(snapshot.Removed, name)
			snapshot.Changed = true
		}
	}
	slices.Sort(snapshot.Removed)
	slices.SortFunc(snapshot.Pending, func(a, b PendingClaim) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(snapshot.Current, func(a, b Holding) int { return cmp.Compare(a.Name, b.Name) })
	return snapshot
}

func (o *Owner) Announced(id runtimeids.SessionID, snapshot Holdings, followUp bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if snapshot.Lost != nil && o.lost[id] == snapshot.Lost {
		delete(o.lost, id)
	}
	if len(snapshot.Current)+len(snapshot.Pending) == 0 {
		delete(o.announced, id)
		return
	}
	next := make(map[string]announcement, len(snapshot.Current)+len(snapshot.Pending))
	for _, h := range snapshot.Current {
		last := o.announced[id][h.Name]
		next[h.Name] = announcement{grant: &h.Grant, followedUp: followUp || last.grant != nil && last.grant.ID == h.Grant.ID && last.followedUp}
	}
	for _, wait := range snapshot.Pending {
		next[wait.Name] = announcement{wait: &wait}
	}
	o.announced[id] = next
}
