package workflow

import "strings"

// FanoutJoinResolution maps each frozen branch to its arrival at the current Join.
type FanoutJoinResolution struct {
	Fanout          TransitionGroup
	InitialEdges    map[TransitionBranchKey]Edge
	Join            Node
	BranchJoinEdges map[TransitionBranchKey]Edge
}

type definitionTopology struct {
	nodesByID      map[NodeID]Node
	nodeIDsByKey   map[ModelKey]NodeID
	groupsByID     map[TransitionGroupID]TransitionGroup
	groupsBySource map[NodeID][]TransitionGroup
	edgesByGroup   map[TransitionGroupID][]Edge
	outgoingByNode map[NodeID][]Edge
	incomingByNode map[NodeID][]Edge
}

func emptyTopology() definitionTopology {
	return definitionTopology{
		nodesByID:      map[NodeID]Node{},
		nodeIDsByKey:   map[ModelKey]NodeID{},
		groupsByID:     map[TransitionGroupID]TransitionGroup{},
		groupsBySource: map[NodeID][]TransitionGroup{},
		edgesByGroup:   map[TransitionGroupID][]Edge{},
		outgoingByNode: map[NodeID][]Edge{},
		incomingByNode: map[NodeID][]Edge{},
	}
}

func newDefinitionTopology(def Definition) definitionTopology {
	t := emptyTopology()
	for _, node := range def.Nodes {
		t.addNode(node)
	}
	for _, group := range def.TransitionGroups {
		t.addGroup(group)
	}
	return t.withEdges(def.Edges)
}

func newWiringTopology(def Definition) definitionTopology {
	t := emptyTopology()
	for _, node := range def.Nodes {
		if strings.TrimSpace(string(NodeIDOf(node))) != "" {
			t.addNode(node)
		}
	}
	for _, group := range def.TransitionGroups {
		if strings.TrimSpace(string(group.ID)) != "" {
			t.addGroup(group)
		}
	}
	return t.withEdges(def.Edges)
}

func (t definitionTopology) withEdges(edges []Edge) definitionTopology {
	for _, edge := range edges {
		t.indexEdge(edge)
		t.incomingByNode[edge.TargetNodeID] = append(t.incomingByNode[edge.TargetNodeID], edge)
	}
	return t
}

func (t definitionTopology) addNode(node Node) {
	t.nodesByID[NodeIDOf(node)] = node
	t.nodeIDsByKey[NodeKey(node)] = NodeIDOf(node)
}

func (t definitionTopology) addGroup(group TransitionGroup) {
	t.groupsByID[group.ID] = group
	t.groupsBySource[group.SourceNodeID] = append(t.groupsBySource[group.SourceNodeID], group)
}

func (t definitionTopology) indexEdge(edge Edge) bool {
	t.edgesByGroup[edge.TransitionGroupID] = append(t.edgesByGroup[edge.TransitionGroupID], edge)
	group, exists := t.groupsByID[edge.TransitionGroupID]
	if exists {
		t.outgoingByNode[group.SourceNodeID] = append(t.outgoingByNode[group.SourceNodeID], edge)
	}
	return exists
}

// SerialTransitionRequiresFanoutSiblings reports whether a serial Transition
// enters a branch whose siblings are required to reach its Join.
func SerialTransitionRequiresFanoutSiblings(def Definition, id TransitionGroupID) bool {
	t := newDefinitionTopology(def)
	serial := t.edgesByGroup[id]
	if _, exists := t.groupsByID[id]; !exists || len(serial) != 1 {
		return false
	}
	for _, group := range def.TransitionGroups {
		edges := t.edgesByGroup[group.ID]
		branches, ok := t.arrivals(edges)
		if !ok {
			continue
		}
		for _, branch := range branches {
			if branch.pathNodes[serial[0].TargetNodeID] {
				return true
			}
		}
	}
	return false
}

// ResolveFanoutJoin requires one current fan-out with exactly the frozen keys.
func ResolveFanoutJoin(def Definition, branchKeys []TransitionBranchKey) (FanoutJoinResolution, bool) {
	t := newDefinitionTopology(def)
	branches, ok := t.resolveFanoutJoin(def, branchKeys)
	if !ok {
		return FanoutJoinResolution{}, false
	}
	initial := make(map[TransitionBranchKey]Edge, len(branches))
	arrivals := make(map[TransitionBranchKey]Edge, len(branches))
	for _, branch := range branches {
		key := branchKeyForEdge(branch.initial)
		initial[key] = branch.initial
		arrivals[key] = *branch.arrival
	}
	return FanoutJoinResolution{
		Fanout: t.groupsByID[branches[0].initial.TransitionGroupID], InitialEdges: initial,
		Join: t.nodesByID[branches[0].arrival.TargetNodeID], BranchJoinEdges: arrivals,
	}, true
}

func branchKeyForEdge(edge Edge) TransitionBranchKey {
	return TransitionBranchKey(strings.TrimSpace(string(edge.Key)))
}

func (t definitionTopology) resolveFanoutJoin(def Definition, keys []TransitionBranchKey) ([]fanoutBranch, bool) {
	expected := make(map[TransitionBranchKey]bool, len(keys))
	for _, key := range keys {
		if key == "" || strings.TrimSpace(string(key)) != string(key) || expected[key] {
			return nil, false
		}
		expected[key] = true
	}
	if len(expected) < 2 {
		return nil, false
	}
	var matched []Edge
	for _, group := range def.TransitionGroups {
		edges := t.edgesByGroup[group.ID]
		if len(edges) != len(expected) {
			continue
		}
		seen := make(map[TransitionBranchKey]bool, len(edges))
		for _, edge := range edges {
			key := branchKeyForEdge(edge)
			if expected[key] {
				seen[key] = true
			}
		}
		if len(seen) != len(expected) {
			continue
		}
		if matched != nil {
			return nil, false
		}
		matched = edges
	}
	return t.arrivals(matched)
}

// Execution needs exactly one path per branch into the same Join. Static
// analysis also handles multiple candidate Joins by comparing distances.
func (t definitionTopology) arrivals(edges []Edge) ([]fanoutBranch, bool) {
	if len(edges) < 2 {
		return nil, false
	}
	branches := make([]fanoutBranch, 0, len(edges))
	for _, edge := range edges {
		branch, ok := t.branch(edge.TargetNodeID)
		if !ok || branch.arrival == nil {
			return nil, false
		}
		if len(branches) > 0 && branches[0].arrival.TargetNodeID != branch.arrival.TargetNodeID {
			return nil, false
		}
		branch.initial = edge
		branches = append(branches, branch)
	}
	return branches, true
}

type fanoutBranch struct {
	initial       Edge
	pathNodes     map[NodeID]bool
	joinDistances map[NodeID]int
	arrival       *Edge
}

func (t definitionTopology) branch(start NodeID) (fanoutBranch, bool) {
	// Discover shortest distances breadth-first, stopping at each first Join.
	result := fanoutBranch{pathNodes: map[NodeID]bool{}, joinDistances: map[NodeID]int{}}
	degree := map[NodeID]int{}
	distance := map[NodeID]int{start: 0}
	queue := []NodeID{start}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		node, exists := t.nodesByID[id]
		if !exists || node.Kind() == NodeKindTerminal {
			return fanoutBranch{}, false
		}
		if node.Kind() == NodeKindJoin {
			result.joinDistances[id] = distance[id]
			continue
		}
		result.pathNodes[id] = true
		for _, group := range t.groupsBySource[id] {
			if len(t.edgesByGroup[group.ID]) > 1 {
				return fanoutBranch{}, false
			}
		}
		for _, edge := range t.outgoingByNode[id] {
			target := edge.TargetNodeID
			degree[target]++
			if _, seen := distance[target]; !seen {
				distance[target] = distance[id] + 1
				queue = append(queue, target)
			}
		}
	}

	// Count paths in topological order, saturating at two. Reconverging
	// alternatives can reach the same arrival edge through multiple paths.
	paths := map[NodeID]int{start: 1}
	if degree[start] == 0 {
		queue = append(queue, start)
	}
	visited, arrivals := 0, 0
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		visited++
		if !result.pathNodes[id] {
			continue
		}
		for _, edge := range t.outgoingByNode[id] {
			target := edge.TargetNodeID
			paths[target] = min(2, paths[target]+paths[id])
			if !result.pathNodes[target] {
				arrivals += paths[id]
				result.arrival = &edge
			}
			degree[target]--
			if degree[target] == 0 {
				queue = append(queue, target)
			}
		}
	}
	if arrivals != 1 {
		result.arrival = nil
	}
	return result, visited == len(distance)
}

func (t definitionTopology) nearestJoin(edges []Edge) (NodeID, bool) {
	var common map[NodeID]int
	for i, edge := range edges {
		branch, ok := t.branch(edge.TargetNodeID)
		if !ok {
			return "", false
		}
		if i == 0 {
			common = branch.joinDistances
			continue
		}
		for id := range common {
			if distance, found := branch.joinDistances[id]; found {
				common[id] += distance
			} else {
				delete(common, id)
			}
		}
	}
	var nearest NodeID
	best, count := 0, 0
	for id, distance := range common {
		if count == 0 || distance < best {
			nearest, best, count = id, distance, 1
		} else if distance == best {
			count++
		}
	}
	return nearest, count == 1
}
