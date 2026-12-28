package workflow

import (
	"strings"

	"core/shared/runtimeids"
)

// SessionReuseClassification is the ephemeral decision used by Workflow
// Execution at a completed Agent boundary.
type SessionReuseClassification string

const (
	SessionReuseNone                   SessionReuseClassification = "none"
	SessionReuseThresholdPossibleReuse SessionReuseClassification = "threshold_possible_reuse"
	SessionReuseGuaranteedCACReuse     SessionReuseClassification = "guaranteed_cac_reuse"
)

// SessionReuseAssociation is bounded retained provenance supplied by the
// Workflow store. Associations are ordered from oldest to newest.
type SessionReuseAssociation struct {
	SessionID   runtimeids.SessionID
	CurrentNode CurrentNodeReference
}

// SessionReuseAnalysisInput contains the execution-valid graph slice needed
// to classify reuse without consulting persistence or runtime state.
type SessionReuseAnalysisInput struct {
	Workflow             Definition
	AcceptedBranches     []Edge
	CompletedCurrentNode CurrentNode
	RetainedAssociations []SessionReuseAssociation
}

// SessionReuseAssociationReferences returns the bounded Current Node
// references whose retained associations can affect the analysis. It follows
// only Context Source forms that consult retained provenance.
func SessionReuseAssociationReferences(input SessionReuseAnalysisInput) []CurrentNodeReference {
	return sessionAssociationReferences(input, newDefinitionTopology(input.Workflow))
}

func CompletionSessionReferences(def Definition, current CurrentNode) []CurrentNodeReference {
	topology := newDefinitionTopology(def)
	return sessionAssociationReferences(SessionReuseAnalysisInput{CompletedCurrentNode: current, AcceptedBranches: topology.outgoingByNode[current.Reference.NodeID], Workflow: def}, topology)
}

func sessionAssociationReferences(input SessionReuseAnalysisInput, topology definitionTopology) []CurrentNodeReference {
	taskID := input.CompletedCurrentNode.Reference.TaskID

	references := make([]CurrentNodeReference, 0, len(input.Workflow.Edges)+1)
	seen := make(map[CurrentNodeReferenceKey]struct{}, cap(references))
	appendReference := func(nodeID NodeID, branch *TransitionBranchKey) {
		reference, err := NewCurrentNodeReference(taskID, nodeID, branch)
		if err != nil {
			return
		}
		key, err := reference.Key()
		if err != nil {
			return
		}
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		references = append(references, reference)
	}

	if input.CompletedCurrentNode.SessionID != nil {
		appendReference(
			input.CompletedCurrentNode.Reference.NodeID,
			transitionBranchPointer(input.CompletedCurrentNode.Reference),
		)
	}

	initial := reuseReference{
		nodeID: input.CompletedCurrentNode.Reference.NodeID,
		branch: reuseBranchForReference(input.CompletedCurrentNode.Reference),
	}
	visited := make(map[reuseReference]struct{})
	queue := make([]reuseReference, 0, len(input.AcceptedBranches))

	appendContextReference := func(sourceState reuseReference, targetBranch reuseBranch, edge Edge, target Node) {
		if target == nil {
			return
		}
		switch edge.ContextMode {
		case ContextModeContinueSession, ContextModeCompactAndContinueSession:
		default:
			return
		}
		source := CanonicalContextSource(edge.ContextSource)
		lookupBranch, usesAssociation := reuseContextLookupBranch(sourceState.branch, targetBranch, source)
		if !usesAssociation {
			return
		}
		var branch *TransitionBranchKey
		if lookupBranch.scoped {
			value := lookupBranch.key
			branch = &value
		}
		switch source.Kind {
		case ContextSourceSelectedNode:
			if nodeID, ok := topology.nodeIDsByKey[source.NodeKey]; ok {
				appendReference(nodeID, branch)
			}
		case ContextSourcePreviousTarget, ContextSourcePreviousTargetOrNew:
			appendReference(NodeIDOf(target), branch)
		}
	}

	enqueue := func(state reuseReference, edge Edge) {
		target, exists := topology.nodesByID[edge.TargetNodeID]
		if !exists {
			return
		}
		targetBranch := nextReuseBranch(
			state.branch,
			edge,
			target,
			len(topology.edgesByGroup[edge.TransitionGroupID]),
		)
		appendContextReference(state, targetBranch, edge, target)
		next := reuseReference{nodeID: edge.TargetNodeID, branch: targetBranch}
		if _, exists := visited[next]; exists {
			return
		}
		visited[next] = struct{}{}
		queue = append(queue, next)
	}

	for _, edge := range input.AcceptedBranches {
		enqueue(initial, edge)
	}
	for len(queue) > 0 {
		state := queue[0]
		queue = queue[1:]
		for _, group := range topology.groupsBySource[state.nodeID] {
			for _, edge := range topology.edgesByGroup[group.ID] {
				enqueue(state, edge)
			}
		}
	}
	return references
}

// ClassifyWorkflowSessionReuse classifies whether a completed Session can be
// selected again on a reachable future Workflow path.
func ClassifyWorkflowSessionReuse(input SessionReuseAnalysisInput) SessionReuseClassification {
	if input.CompletedCurrentNode.SessionID == nil {
		return SessionReuseNone
	}
	completedSessionID := *input.CompletedCurrentNode.SessionID
	if completedSessionID.IsZero() || len(input.AcceptedBranches) == 0 {
		return SessionReuseNone
	}

	analyzer := newSessionReuseAnalyzer(input.Workflow)
	analyzer.completedSessionID = completedSessionID
	analyzer.retained = make(map[reuseReference]SessionReuseAssociation, len(input.RetainedAssociations))
	for _, association := range input.RetainedAssociations {
		ref := association.CurrentNode
		if ref.TaskID == input.CompletedCurrentNode.Reference.TaskID {
			analyzer.retained[reuseReference{nodeID: ref.NodeID, branch: reuseBranchForReference(ref)}] = association
		}
	}

	initial := reusePathState{reusePathKey: reusePathKey{
		nodeID:           input.CompletedCurrentNode.Reference.NodeID,
		branch:           reuseBranchForReference(input.CompletedCurrentNode.Reference),
		currentLineage:   reuseLineageCompleted,
		completedDormant: acceptedBranchesFanout(input.AcceptedBranches),
		joinMode:         reuseJoinPartial,
	}}
	if sourceSessionID, exact := input.CompletedCurrentNode.ContinuationSource.ExactSessionID(); exact {
		initial.activeSourceSessionID = sourceSessionID
		initial.activeSourceKnown = true
	} else {
		initial.activeSourceSessionID = completedSessionID
		initial.activeSourceKnown = true
	}
	initialTransitions := analyzer.transitions(initial, input.AcceptedBranches)
	if len(initialTransitions) == 0 {
		return SessionReuseNone
	}

	graph := analyzer.buildGraph(initialTransitions)
	if graph.guaranteedAccepted(initialTransitions) {
		return SessionReuseGuaranteedCACReuse
	}
	if graph.possibleReuse {
		return SessionReuseThresholdPossibleReuse
	}
	return SessionReuseNone
}

type reuseLineage uint8

const (
	reuseLineageAbsent reuseLineage = iota
	reuseLineageCompleted
	reuseLineageOther
	reuseLineageUnknown
)

type reuseBranch struct {
	key    TransitionBranchKey
	scoped bool
}

type reusePathState struct {
	reusePathKey
	overwritten map[reuseReference]reuseOverwriteStatus
}

type reusePathKey struct {
	nodeID                NodeID
	branch                reuseBranch
	currentLineage        reuseLineage
	activeSourceSessionID runtimeids.SessionID
	activeSourceKnown     bool
	completedDormant      bool
	dormancyBlocked       bool
	staticSource          staticContinuationSource
	staticInvocation      staticFanoutInvocation
	joinMode              reuseJoinMode
}

type reuseJoinMode uint8

const (
	reuseJoinPartial reuseJoinMode = iota
	reuseJoinComplete
)

type reuseReference struct {
	nodeID NodeID
	branch reuseBranch
}

type reuseOverwriteStatus uint8

const (
	reuseOverwriteMaybe reuseOverwriteStatus = iota
	reuseOverwriteDefinite
)

type reuseTransition struct {
	target        reusePathState
	possibleReuse bool
	guaranteedCAC bool
}

type reuseGroup struct {
	transitions []reuseTransition
}

type sessionReuseAnalyzer struct {
	retained           map[reuseReference]SessionReuseAssociation
	completedSessionID runtimeids.SessionID
	definitionTopology
	staticValidation   bool
	staticInvalidEdges map[EdgeID]struct{}
	staticFanouts      map[TransitionGroupID]staticFanout
}

func (a sessionReuseAnalyzer) applyEdge(state reusePathState, edge Edge) (reuseTransition, bool) {
	target, exists := a.nodesByID[edge.TargetNodeID]
	if !exists {
		return reuseTransition{}, false
	}
	groupEdges := a.edgesByGroup[edge.TransitionGroupID]
	targetBranch := nextReuseBranch(state.branch, edge, target, len(groupEdges))
	if a.staticValidation {
		if target.Kind() == NodeKindAgent {
			requiresMergedSource := CanonicalContextSource(edge.ContextSource).Kind != ContextSourceSelectedNode &&
				edge.ContextMode != ContextModeNewSession
			if (isRetainedTargetContextSource(edge.ContextSource) &&
				state.staticSource.kind != staticContinuationSourceExact) ||
				(requiresMergedSource && state.staticSource.kind == staticContinuationSourceDivergent) {
				a.staticInvalidEdges[edge.ID] = struct{}{}
			}
		}
		return reuseTransition{target: reusePathState{reusePathKey: reusePathKey{
			nodeID: edge.TargetNodeID,
			branch: targetBranch,
			staticSource: a.transferStaticContinuationSource(
				state.staticSource,
				state.nodeID,
				state.branch,
				targetBranch,
				edge,
				target,
			),
		}}}, true
	}
	targetLineage, activeSourceSessionID, activeSourceKnown, selected := a.targetContext(state, edge, target, targetBranch)
	if !selected {
		return reuseTransition{}, false
	}

	completedDormant := state.completedDormant
	dormancyBlocked := state.dormancyBlocked
	if !state.completedDormant &&
		state.currentLineage == reuseLineageCompleted &&
		targetLineage == reuseLineageCompleted &&
		!edge.RequiresApproval {
		dormancyBlocked = true
	}
	if !dormancyBlocked && (edge.RequiresApproval || targetLineage != reuseLineageCompleted) {
		completedDormant = true
	}
	targetState := reusePathState{
		reusePathKey: reusePathKey{
			nodeID:                edge.TargetNodeID,
			branch:                targetBranch,
			currentLineage:        targetLineage,
			activeSourceSessionID: activeSourceSessionID,
			activeSourceKnown:     activeSourceKnown,
			completedDormant:      completedDormant,
			dormancyBlocked:       dormancyBlocked,
		},
		overwritten: cloneOverwritten(state.overwritten),
	}
	if target.Kind() == NodeKindAgent &&
		targetLineage != reuseLineageAbsent &&
		targetLineage != reuseLineageCompleted {
		if targetState.overwritten == nil {
			targetState.overwritten = make(map[reuseReference]reuseOverwriteStatus)
		}
		targetState.overwritten[reuseReference{
			nodeID: edge.TargetNodeID,
			branch: targetBranch,
		}] = reuseOverwriteDefinite
	}
	selectedCompleted := targetLineage == reuseLineageCompleted || targetLineage == reuseLineageUnknown
	possibleReuse := selectedCompleted && completedDormant && !dormancyBlocked
	guaranteedCAC := edge.ContextMode == ContextModeCompactAndContinueSession &&
		targetLineage == reuseLineageCompleted &&
		completedDormant &&
		!dormancyBlocked
	return reuseTransition{
		target:        targetState,
		possibleReuse: possibleReuse,
		guaranteedCAC: guaranteedCAC,
	}, true
}

func (a sessionReuseAnalyzer) targetContext(
	state reusePathState,
	edge Edge,
	target Node,
	targetBranch reuseBranch,
) (reuseLineage, runtimeids.SessionID, bool, bool) {
	if target.Kind() != NodeKindAgent {
		if edge.ContextMode == ContextModeContinueSession ||
			edge.ContextMode == ContextModeCompactAndContinueSession {
			_, sourceSessionID, sourceKnown, selected := a.resolveContextSource(state, edge.ContextSource, target, targetBranch)
			return reuseLineageAbsent, sourceSessionID, sourceKnown, selected
		}
		return reuseLineageAbsent, state.activeSourceSessionID, state.activeSourceKnown, true
	}
	switch edge.ContextMode {
	case ContextModeNewSession:
		return reuseLineageOther, runtimeids.SessionID{}, false, true
	case ContextModeContinueSession, ContextModeCompactAndContinueSession:
		return a.resolveContextSource(state, edge.ContextSource, target, targetBranch)
	default:
		return reuseLineageUnknown, runtimeids.SessionID{}, false, true
	}
}

func (a sessionReuseAnalyzer) resolveContextSource(
	state reusePathState,
	source ContextSource,
	target Node,
	targetBranch reuseBranch,
) (reuseLineage, runtimeids.SessionID, bool, bool) {
	canonical := CanonicalContextSource(source)
	switch canonical.Kind {
	case ContextSourceImmediateSource:
		switch state.currentLineage {
		case reuseLineageCompleted:
			return state.currentLineage, a.completedSessionID, true, true
		case reuseLineageAbsent:
			return state.currentLineage, state.activeSourceSessionID, state.activeSourceKnown, true
		default:
			return state.currentLineage, runtimeids.SessionID{}, false, true
		}
	case ContextSourceSelectedNode:
		nodeID, exists := a.nodeIDsByKey[canonical.NodeKey]
		if !exists {
			return reuseLineageUnknown, runtimeids.SessionID{}, false, true
		}
		lookupBranch, _ := reuseContextLookupBranch(state.branch, targetBranch, canonical)
		lineage, association, found := a.associatedLineage(state, lookupBranch, nodeID, true)
		if !found {
			return lineage, runtimeids.SessionID{}, false, true
		}
		return lineage, association.SessionID, true, true
	case ContextSourcePreviousTarget:
		lookupBranch, _ := reuseContextLookupBranch(state.branch, targetBranch, canonical)
		lineage, _, found := a.associatedLineage(state, lookupBranch, NodeIDOf(target), false)
		return lineage, state.activeSourceSessionID, state.activeSourceKnown, found
	case ContextSourcePreviousTargetOrNew:
		lookupBranch, _ := reuseContextLookupBranch(state.branch, targetBranch, canonical)
		lineage, _, found := a.associatedLineage(state, lookupBranch, NodeIDOf(target), true)
		if !found {
			return reuseLineageOther, runtimeids.SessionID{}, false, true
		}
		return lineage, state.activeSourceSessionID, state.activeSourceKnown, true
	default:
		return reuseLineageUnknown, runtimeids.SessionID{}, false, true
	}
}

func reuseContextLookupBranch(sourceBranch, targetBranch reuseBranch, source ContextSource) (reuseBranch, bool) {
	switch CanonicalContextSource(source).Kind {
	case ContextSourceSelectedNode:
		return sourceBranch, true
	case ContextSourcePreviousTarget, ContextSourcePreviousTargetOrNew:
		return targetBranch, true
	default:
		return reuseBranch{}, false
	}
}

func (a sessionReuseAnalyzer) associatedLineage(
	state reusePathState,
	branch reuseBranch,
	nodeID NodeID,
	optional bool,
) (reuseLineage, SessionReuseAssociation, bool) {
	key := reuseReference{nodeID: nodeID, branch: branch}
	status, overwrittenPath := state.overwritten[key]
	if overwrittenPath && status == reuseOverwriteDefinite {
		return reuseLineageOther, SessionReuseAssociation{}, true
	}
	if association, found := a.retained[key]; found {
		if association.SessionID == a.completedSessionID {
			if overwrittenPath && status == reuseOverwriteMaybe {
				return reuseLineageUnknown, association, true
			}
			return reuseLineageCompleted, association, true
		}
		return reuseLineageOther, association, true
	}
	if overwrittenPath {
		return reuseLineageOther, SessionReuseAssociation{}, true
	}
	if optional {
		return reuseLineageOther, SessionReuseAssociation{}, false
	}
	return reuseLineageAbsent, SessionReuseAssociation{}, false
}

func reuseBranchForReference(reference CurrentNodeReference) reuseBranch {
	key, scoped := reference.TransitionBranchKey()
	return reuseBranch{key: key, scoped: scoped}
}

func acceptedBranchesFanout(edges []Edge) bool {
	if len(edges) < 2 {
		return false
	}
	groupID := edges[0].TransitionGroupID
	for _, edge := range edges[1:] {
		if edge.TransitionGroupID != groupID {
			return false
		}
	}
	return true
}

func nextReuseBranch(current reuseBranch, edge Edge, target Node, groupEdgeCount int) reuseBranch {
	if target.Kind() == NodeKindJoin {
		return reuseBranch{}
	}
	if groupEdgeCount > 1 {
		key := TransitionBranchKey(strings.TrimSpace(string(edge.Key)))
		if key != "" {
			return reuseBranch{key: key, scoped: true}
		}
	}
	return current
}

func transitionBranchPointer(reference CurrentNodeReference) *TransitionBranchKey {
	branch, scoped := reference.TransitionBranchKey()
	if !scoped {
		return nil
	}
	return &branch
}

type reuseGraph struct {
	ids           map[reusePathKey]int
	groups        [][]reuseGroup
	possibleReuse bool
}

func (a sessionReuseAnalyzer) buildGraph(initial []reuseTransition) reuseGraph {
	graph := reuseGraph{ids: make(map[reusePathKey]int)}
	var states []reusePathState
	var queue []int
	var queued []bool
	joinArrivals := make(map[staticFanoutInvocationKey]map[TransitionBranchKey]reusePathState)
	// Overwritten provenance is merged by union when structural path states
	// converge. This deliberately trades some possible-reuse precision for a
	// bounded worklist instead of enumerating every overwrite subset.
	enqueue := func(state reusePathState) {
		id, exists := graph.ids[state.reusePathKey]
		if exists {
			merged, changed := mergeOverwritten(states[id].overwritten, state.overwritten)
			if !changed {
				return
			}
			states[id].overwritten = merged
			if queued[id] {
				return
			}
		} else {
			id = len(states)
			graph.ids[state.reusePathKey] = id
			states = append(states, state)
			graph.groups = append(graph.groups, nil)
			queued = append(queued, false)
		}
		queued[id] = true
		queue = append(queue, id)
	}
	for _, transition := range initial {
		if transition.possibleReuse {
			graph.possibleReuse = true
		}
		enqueue(transition.target)
	}
	for len(queue) > 0 {
		stateID := queue[0]
		queue = queue[1:]
		queued[stateID] = false
		groups := a.stateGroups(states[stateID])
		graph.groups[stateID] = groups
		for _, group := range groups {
			for _, transition := range group.transitions {
				if transition.possibleReuse {
					graph.possibleReuse = true
				}
				if transition.target.staticInvocation.joinID == transition.target.nodeID {
					invocation := transition.target.staticInvocation
					key := invocation.aggregationKey()
					arrivals := joinArrivals[key]
					if arrivals == nil {
						arrivals = make(map[TransitionBranchKey]reusePathState, len(a.staticFanouts[invocation.groupID].siblings))
						joinArrivals[key] = arrivals
					}
					if previous, exists := arrivals[invocation.sibling]; exists {
						merged := reduceJoinState(previous, transition.target)
						if previous.staticSource != transition.target.staticSource {
							merged.staticSource = staticContinuationSource{kind: staticContinuationSourceDivergent}
						}
						arrivals[invocation.sibling] = merged
					} else {
						arrivals[invocation.sibling] = transition.target
					}
					fanout := a.staticFanouts[invocation.groupID]
					if len(arrivals) != len(fanout.siblings) {
						continue
					}
					source := staticContinuationSource{}
					var reduced reusePathState
					for index, sibling := range fanout.siblings {
						state := arrivals[sibling]
						arrival := state.staticSource
						if index == 0 {
							source = arrival
							reduced = state
						} else if source != arrival {
							source = staticContinuationSource{kind: staticContinuationSourceDivergent}
						}
						reduced = reduceJoinState(reduced, state)
					}
					transition.target = reduced
					transition.target.nodeID = invocation.joinID
					transition.target.branch = reuseBranch{}
					transition.target.staticSource = source
					transition.target.staticInvocation = staticFanoutInvocation{}
					transition.target.joinMode = reuseJoinPartial
				}
				enqueue(transition.target)
			}
		}
	}
	return graph
}

func (a sessionReuseAnalyzer) stateGroups(state reusePathState) []reuseGroup {
	groups := a.groupsBySource[state.nodeID]
	if len(groups) == 0 {
		return nil
	}
	result := make([]reuseGroup, 0, len(groups))
	for _, group := range groups {
		result = append(result, reuseGroup{transitions: a.transitions(state, a.edgesByGroup[group.ID])})
	}
	return result
}

func (a sessionReuseAnalyzer) transitions(state reusePathState, edges []Edge) []reuseTransition {
	result := make([]reuseTransition, 0, len(edges))
	for _, edge := range edges {
		transition, ok := a.applyEdge(state, edge)
		if !ok {
			continue
		}
		if fanout, exists := a.staticFanouts[edge.TransitionGroupID]; exists {
			transition.target.staticInvocation = staticFanoutInvocation{
				groupID: edge.TransitionGroupID, incomingBranch: state.branch,
				entry: fanoutEntryState(state), sibling: TransitionBranchKey(edge.Key), joinID: fanout.joinID,
			}
			transition.target.joinMode = reuseJoinComplete
		} else {
			transition.target.staticInvocation = state.staticInvocation
			transition.target.joinMode = state.joinMode
		}
		result = append(result, transition)
	}
	return result
}

func reduceJoinState(left, right reusePathState) reusePathState {
	if left.currentLineage != right.currentLineage {
		left.currentLineage = reuseLineageUnknown
	}
	if !left.activeSourceKnown || !right.activeSourceKnown ||
		left.activeSourceSessionID != right.activeSourceSessionID {
		left.activeSourceSessionID = runtimeids.SessionID{}
		left.activeSourceKnown = false
	}
	left.completedDormant = left.completedDormant || right.completedDormant
	left.dormancyBlocked = left.dormancyBlocked || right.dormancyBlocked
	left.overwritten = mergeCompleteJoinOverwritten(left.overwritten, right.overwritten)
	return left
}

func mergeCompleteJoinOverwritten(left, right map[reuseReference]reuseOverwriteStatus) map[reuseReference]reuseOverwriteStatus {
	merged := cloneOverwritten(left)
	if merged == nil && len(right) > 0 {
		merged = make(map[reuseReference]reuseOverwriteStatus, len(right))
	}
	for key, status := range right {
		if existing, found := merged[key]; !found || status == reuseOverwriteDefinite || existing == reuseOverwriteMaybe {
			merged[key] = status
		}
	}
	return merged
}

func (graph reuseGraph) guaranteedAccepted(initial []reuseTransition) bool {
	// Start with all paths that have an exit. A cycle can keep its guarantee
	// when every decision still has a branch that guarantees reuse.
	guaranteed := graph.canReachTerminalOrCAC()
	anyGuaranteed := func(transitions []reuseTransition) bool {
		for _, transition := range transitions {
			id, found := graph.ids[transition.target.reusePathKey]
			if transition.guaranteedCAC || (found && guaranteed[id]) {
				return true
			}
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for id, groups := range graph.groups {
			if !guaranteed[id] {
				continue
			}
			if len(groups) == 0 {
				guaranteed[id] = false
				changed = true
				continue
			}
			for _, group := range groups {
				if !anyGuaranteed(group.transitions) {
					guaranteed[id] = false
					changed = true
					break
				}
			}
		}
	}
	return anyGuaranteed(initial)
}

func (graph reuseGraph) canReachTerminalOrCAC() []bool {
	parents := make([][]int, len(graph.groups))
	reachable := make([]bool, len(graph.groups))
	var queue []int
	mark := func(id int) {
		if !reachable[id] {
			reachable[id] = true
			queue = append(queue, id)
		}
	}
	for id, groups := range graph.groups {
		if len(groups) == 0 {
			mark(id)
		}
		for _, group := range groups {
			for _, transition := range group.transitions {
				if transition.guaranteedCAC {
					mark(id)
				} else if target, found := graph.ids[transition.target.reusePathKey]; found {
					parents[target] = append(parents[target], id)
				}
			}
		}
	}
	for len(queue) > 0 {
		for _, parent := range parents[queue[0]] {
			mark(parent)
		}
		queue = queue[1:]
	}
	return reachable
}

func cloneOverwritten(value map[reuseReference]reuseOverwriteStatus) map[reuseReference]reuseOverwriteStatus {
	if len(value) == 0 {
		return nil
	}
	cloned := make(map[reuseReference]reuseOverwriteStatus, len(value))
	for key, status := range value {
		cloned[key] = status
	}
	return cloned
}

func mergeOverwritten(left, right map[reuseReference]reuseOverwriteStatus) (map[reuseReference]reuseOverwriteStatus, bool) {
	if len(right) == 0 {
		return left, false
	}
	changed := false
	for key, leftStatus := range left {
		rightStatus, exists := right[key]
		mergedStatus := reuseOverwriteMaybe
		if exists && leftStatus == reuseOverwriteDefinite && rightStatus == reuseOverwriteDefinite {
			mergedStatus = reuseOverwriteDefinite
		}
		if leftStatus != mergedStatus {
			changed = true
			break
		}
	}
	if !changed {
		for key := range right {
			if _, exists := left[key]; !exists {
				changed = true
				break
			}
		}
	}
	if !changed {
		return left, false
	}
	merged := cloneOverwritten(left)
	if merged == nil {
		merged = make(map[reuseReference]reuseOverwriteStatus, len(right))
	}
	for key, leftStatus := range left {
		rightStatus, exists := right[key]
		if exists && leftStatus == reuseOverwriteDefinite && rightStatus == reuseOverwriteDefinite {
			merged[key] = reuseOverwriteDefinite
			continue
		}
		merged[key] = reuseOverwriteMaybe
	}
	for key := range right {
		if _, exists := left[key]; !exists {
			merged[key] = reuseOverwriteMaybe
		}
	}
	return merged, true
}

type staticContinuationSourceKind uint8

const (
	staticContinuationSourceAbsent staticContinuationSourceKind = iota
	staticContinuationSourceExact
	staticContinuationSourceDivergent
)

type staticContinuationSource struct {
	kind   staticContinuationSourceKind
	nodeID NodeID
	branch reuseBranch
}

type staticFanout struct {
	joinID   NodeID
	siblings []TransitionBranchKey
}

type staticFanoutInvocation struct {
	groupID        TransitionGroupID
	incomingBranch reuseBranch
	entry          reuseFanoutEntryState
	sibling        TransitionBranchKey
	joinID         NodeID
}

type staticFanoutInvocationKey struct {
	groupID        TransitionGroupID
	incomingBranch reuseBranch
	entry          reuseFanoutEntryState
	joinID         NodeID
}

type reuseFanoutEntryState struct {
	currentLineage        reuseLineage
	activeSourceSessionID runtimeids.SessionID
	activeSourceKnown     bool
	completedDormant      bool
	staticSource          staticContinuationSource
}

func fanoutEntryState(state reusePathState) reuseFanoutEntryState {
	return reuseFanoutEntryState{
		currentLineage: state.currentLineage, activeSourceSessionID: state.activeSourceSessionID, activeSourceKnown: state.activeSourceKnown,
		completedDormant: state.completedDormant, staticSource: state.staticSource,
	}
}

func (i staticFanoutInvocation) aggregationKey() staticFanoutInvocationKey {
	return staticFanoutInvocationKey{
		groupID:        i.groupID,
		incomingBranch: i.incomingBranch,
		entry:          i.entry,
		joinID:         i.joinID,
	}
}

func validateStaticContinuationSources(def Definition, start NodeID) []EdgeID {
	analyzer := newSessionReuseAnalyzer(def)
	analyzer.staticValidation = true
	analyzer.staticInvalidEdges = make(map[EdgeID]struct{})
	initial := reusePathState{reusePathKey: reusePathKey{
		nodeID:       start,
		staticSource: staticContinuationSource{kind: staticContinuationSourceAbsent},
	}}
	transitions := make([]reuseTransition, 0, len(analyzer.groupsBySource[start]))
	for _, group := range analyzer.stateGroups(initial) {
		transitions = append(transitions, group.transitions...)
	}
	analyzer.buildGraph(transitions)
	result := make([]EdgeID, 0, len(analyzer.staticInvalidEdges))
	for _, edge := range def.Edges {
		if _, invalid := analyzer.staticInvalidEdges[edge.ID]; invalid {
			result = append(result, edge.ID)
		}
	}
	return result
}

// RequiresExactActiveContinuationSource reports whether execution beginning at
// start can reach a transition that needs the incoming active Session before
// another Agent establishes or selects one.
func RequiresExactActiveContinuationSource(def Definition, start NodeID) bool {
	return len(validateStaticContinuationSources(def, start)) > 0
}

func newSessionReuseAnalyzer(def Definition) sessionReuseAnalyzer {
	topology := newDefinitionTopology(def)
	fanouts := make(map[TransitionGroupID]staticFanout)
	for _, group := range def.TransitionGroups {
		edges := topology.edgesByGroup[group.ID]
		if len(edges) < 2 {
			continue
		}
		siblings := make([]TransitionBranchKey, 0, len(edges))
		for _, edge := range edges {
			siblings = append(siblings, TransitionBranchKey(edge.Key))
		}
		if joinID, ok := topology.nearestJoin(edges); ok {
			fanouts[group.ID] = staticFanout{joinID: joinID, siblings: siblings}
		}
	}
	return sessionReuseAnalyzer{definitionTopology: topology, staticFanouts: fanouts}
}

func (a sessionReuseAnalyzer) transferStaticContinuationSource(
	source staticContinuationSource,
	sourceNodeID NodeID,
	sourceBranch reuseBranch,
	targetBranch reuseBranch,
	edge Edge,
	target Node,
) staticContinuationSource {
	if target.Kind() == NodeKindTerminal {
		return staticContinuationSource{kind: staticContinuationSourceAbsent}
	}
	if edge.ContextMode == ContextModeNewSession {
		if target.Kind() != NodeKindAgent {
			return source
		}
		return staticContinuationSource{
			kind:   staticContinuationSourceExact,
			nodeID: edge.TargetNodeID,
			branch: targetBranch,
		}
	}
	if edge.ContextMode != ContextModeContinueSession &&
		edge.ContextMode != ContextModeCompactAndContinueSession {
		return staticContinuationSource{kind: staticContinuationSourceAbsent}
	}
	switch contextSource := CanonicalContextSource(edge.ContextSource); contextSource.Kind {
	case ContextSourceImmediateSource:
		if sourceNode, exists := a.nodesByID[sourceNodeID]; exists && sourceNode.Kind() == NodeKindAgent {
			return staticContinuationSource{
				kind:   staticContinuationSourceExact,
				nodeID: sourceNodeID,
				branch: sourceBranch,
			}
		}
		return source
	case ContextSourcePreviousTarget, ContextSourcePreviousTargetOrNew:
		return source
	case ContextSourceSelectedNode:
		if nodeID, exists := a.nodeIDsByKey[contextSource.NodeKey]; exists {
			return staticContinuationSource{
				kind:   staticContinuationSourceExact,
				nodeID: nodeID,
				branch: sourceBranch,
			}
		}
	}
	return staticContinuationSource{kind: staticContinuationSourceAbsent}
}

func isRetainedTargetContextSource(source ContextSource) bool {
	switch CanonicalContextSource(source).Kind {
	case ContextSourcePreviousTarget, ContextSourcePreviousTargetOrNew:
		return true
	default:
		return false
	}
}
