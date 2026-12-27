package leases

import (
	"cmp"
	"slices"

	"core/shared/runtimeids"
)

type announcement struct {
	id         uint64
	followedUp bool
}

type Holding struct {
	Name  string
	Grant Grant
}

// Holdings carries the exact grants used to prepare one Developer notice.
type Holdings struct {
	Current       []Holding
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
	var snapshot Holdings
	for name, p := range o.pools {
		g := p.held(id)
		if g == nil {
			continue
		}
		snapshot.Current = append(snapshot.Current, Holding{name, *g})
		last := previous[name]
		if last.id != g.ID {
			snapshot.Changed = true
		}
		if last.id != g.ID || !last.followedUp {
			snapshot.NeedsFollowUp = true
		}
	}
	for name := range previous {
		if p := o.pools[name]; p == nil || p.held(id) == nil {
			snapshot.Removed = append(snapshot.Removed, name)
			snapshot.Changed = true
		}
	}
	slices.Sort(snapshot.Removed)
	slices.SortFunc(snapshot.Current, func(a, b Holding) int { return cmp.Compare(a.Name, b.Name) })
	return snapshot
}

func (o *Owner) Announced(id runtimeids.SessionID, snapshot Holdings, followUp bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(snapshot.Current) == 0 {
		delete(o.announced, id)
		return
	}
	next := make(map[string]announcement, len(snapshot.Current))
	for _, h := range snapshot.Current {
		last := o.announced[id][h.Name]
		next[h.Name] = announcement{h.Grant.ID, followUp || last.id == h.Grant.ID && last.followedUp}
	}
	o.announced[id] = next
}
