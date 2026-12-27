package leases

import "core/shared/runtimeids"

type Dependency struct {
	From, To runtimeids.SessionID
	Resource *string
}

func (o *Owner) Observe(from, to runtimeids.SessionID, force bool) (func(), []Dependency) {
	o.mu.Lock()
	defer o.mu.Unlock()
	edge := &Dependency{From: from, To: to}
	if !force {
		if cycle := o.cycle(from, []Dependency{*edge}); cycle != nil {
			return nil, cycle
		}
	}
	if o.observations == nil {
		o.observations = make(map[*Dependency]struct{})
	}
	o.observations[edge] = struct{}{}
	return func() { o.mu.Lock(); defer o.mu.Unlock(); delete(o.observations, edge) }, nil
}

func (p *pool) dependencies(s runtimeids.SessionID) []Dependency {
	var edges []Dependency
	for _, g := range p.holders {
		edges = append(edges, Dependency{s, g.Session, &p.name})
	}
	for _, q := range p.queue {
		if q.Session == s {
			break
		}
		edges = append(edges, Dependency{s, q.Session, &p.name})
	}
	return edges
}

func (o *Owner) cycle(caller runtimeids.SessionID, proposed []Dependency) []Dependency {
	seen := make(map[runtimeids.SessionID]bool)
	var path []Dependency
	var visit func(Dependency) bool
	visit = func(edge Dependency) bool {
		id := edge.To
		if seen[id] {
			return false
		}
		seen[id] = true
		path = append(path, edge)
		if id == caller {
			return true
		}
		for observed := range o.observations {
			if observed.From == id && visit(*observed) {
				return true
			}
		}
		for _, p := range o.pools {
			if p.waiting(id) == nil {
				continue
			}
			for _, next := range p.dependencies(id) {
				if visit(next) {
					return true
				}
			}
		}
		path = path[:len(path)-1]
		return false
	}
	for _, edge := range proposed {
		if visit(edge) {
			return path
		}
	}
	return nil
}
