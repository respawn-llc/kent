package workflow

import (
	"fmt"
	"slices"
	"strings"
)

type DerivedWiring struct {
	Diagnostics []ValidationError

	inputBindingsByEdge              map[EdgeID][]InputBinding
	requiredProvisionFieldsByEdge    map[EdgeID][]OutputField
	requiredProvisionFieldsByGroup   map[TransitionGroupID][]OutputField
	possibleProvisionFieldsByNode    map[NodeID][]OutputField
	requiredProviderFieldsByJoinEdge map[EdgeID][]OutputField
	joinOutputFieldsByNode           map[NodeID][]OutputField
	parameterDependencyEdgesByEdge   map[EdgeID][]EdgeID
	currentNodeInputBindingsByEdge   map[EdgeID][]InputBinding
	currentNodeOutputFieldsByGroup   map[TransitionGroupID][]OutputField
	priorParameterRequirementsByNode map[NodeID][]PriorTransitionParameterRequirement
	selectorApplicabilityByEdge      map[EdgeID]EdgeSelectorApplicability
}

type PriorTransitionParameterRequirement struct {
	ProviderNode  ModelKey
	TransitionKey ModelKey
	ParameterName string
}

type PriorTransitionReferenceResolution struct {
	Matched    int
	Guaranteed []TransitionGroup
}

type derivedPriorParameterRequirement struct {
	value                     PriorTransitionParameterRequirement
	providerTransitionGroupID TransitionGroupID
}

func DeriveWiring(def Definition) DerivedWiring {
	return DeriveWiringWithCatalog(def, nil)
}

// DeriveWiringWithPriorParameterReferences derives the canonical wiring graph
// from prompt-owned prior-Parameter references supplied by the caller. The
// metadata migration boundary uses this entry point with its frozen historical
// parser; runtime callers use DeriveWiring, which owns live prompt parsing.
func DeriveWiringWithPriorParameterReferences(
	def Definition,
	priorReferencesByEdge map[EdgeID][]PromptPriorParameterReference,
) DerivedWiring {
	return deriveWiring(def, nil, priorReferencesByEdge)
}

func DeriveWiringWithCatalog(def Definition, catalog TargetAgentCatalog) DerivedWiring {
	priorReferencesByEdge := make(map[EdgeID][]PromptPriorParameterReference, len(def.Edges))
	for _, edge := range def.Edges {
		refs, err := ExtractPromptTemplateReferences(edge.PromptTemplate)
		if err != nil {
			continue
		}
		priorReferencesByEdge[edge.ID] = refs.PriorParams
	}
	return deriveWiring(def, catalog, priorReferencesByEdge)
}

func deriveWiring(
	def Definition,
	catalog TargetAgentCatalog,
	priorReferencesByEdge map[EdgeID][]PromptPriorParameterReference,
) DerivedWiring {
	derived := DerivedWiring{
		inputBindingsByEdge:              map[EdgeID][]InputBinding{},
		requiredProvisionFieldsByEdge:    map[EdgeID][]OutputField{},
		requiredProvisionFieldsByGroup:   map[TransitionGroupID][]OutputField{},
		possibleProvisionFieldsByNode:    map[NodeID][]OutputField{},
		requiredProviderFieldsByJoinEdge: map[EdgeID][]OutputField{},
		joinOutputFieldsByNode:           map[NodeID][]OutputField{},
		parameterDependencyEdgesByEdge:   map[EdgeID][]EdgeID{},
		currentNodeInputBindingsByEdge:   map[EdgeID][]InputBinding{},
		currentNodeOutputFieldsByGroup:   map[TransitionGroupID][]OutputField{},
		priorParameterRequirementsByNode: map[NodeID][]PriorTransitionParameterRequirement{},
		selectorApplicabilityByEdge:      map[EdgeID]EdgeSelectorApplicability{},
	}
	topology := newWiringTopology(def)
	for _, edge := range def.Edges {
		derived.parameterDependencyEdgesByEdge[edge.ID] = []EdgeID{edge.ID}
		group, groupExists := topology.groupsByID[edge.TransitionGroupID]
		if !groupExists {
			continue
		}
		source, sourceExists := topology.nodesByID[group.SourceNodeID]
		target, targetExists := topology.nodesByID[edge.TargetNodeID]
		fanOut := len(topology.edgesByGroup[edge.TransitionGroupID]) > 1
		var targetKind NodeKind
		var targetRole string
		if targetExists {
			targetKind = target.Kind()
			targetRole = NodeSubagentRole(target)
		}
		selector := EdgeSelectorApplicability{
			Assignee: SelectorApplicability{Reason: SelectorApplicabilityTopology},
			Thinking: SelectorApplicability{Reason: SelectorApplicabilityTopology},
		}
		if sourceExists && targetExists {
			selector = ResolveEdgeSelectorApplicability(
				edge,
				source.Kind(),
				targetKind,
				fanOut,
				catalog,
				targetRole,
			)
		}
		derived.selectorApplicabilityByEdge[edge.ID] = selector
		if !sourceExists || source.Kind() == NodeKindStart || source.Kind() == NodeKindJoin {
			continue
		}
		requiredFields := edgeParameterFields(edge)
		requiredFields = filterProtectedParameterFields(edge, requiredFields, protectedParameterConsumptionForEdge(
			edge,
			source.Kind(),
			targetKind,
			targetRole,
			fanOut,
			catalog,
		))
		if len(requiredFields) == 0 {
			continue
		}
		derived.inputBindingsByEdge[edge.ID] = inputBindingsForFields(requiredFields)
		derived.addRequiredProvisionFields(edge.ID, edge.TransitionGroupID, requiredFields)
		ref := ValidationError{}
		if strings.TrimSpace(string(group.SourceNodeID)) != "" {
			ref.NodeID = &group.SourceNodeID
		}
		if strings.TrimSpace(string(edge.ID)) != "" {
			ref.EdgeID = &edge.ID
		}
		if strings.TrimSpace(string(edge.TransitionGroupID)) != "" {
			ref.TransitionGroupID = &edge.TransitionGroupID
		}
		derived.addPossibleProvisionFields(group.SourceNodeID, requiredFields, ref)
	}
	for _, node := range def.Nodes {
		if node.Kind() == NodeKindJoin {
			derived.deriveJoinAggregateParameters(node, topology.incomingByNode, topology.nodesByID, topology.groupsByID, catalog)
		}
	}
	derived.deriveParameterDependencies(topology.incomingByNode, topology.outgoingByNode)
	derived.deriveCurrentNodeValueEnvironment(def, topology, priorReferencesByEdge)
	return derived
}

func (w DerivedWiring) InputBindingsForEdge(edgeID EdgeID) []InputBinding {
	return append([]InputBinding(nil), w.inputBindingsByEdge[edgeID]...)
}

func (w DerivedWiring) RequiredProvisionFieldsForTransitionGroup(groupID TransitionGroupID) []OutputField {
	return append([]OutputField(nil), w.requiredProvisionFieldsByGroup[groupID]...)
}

func (w DerivedWiring) RequiredProvisionFieldsForEdge(edgeID EdgeID) []OutputField {
	return append([]OutputField(nil), w.requiredProvisionFieldsByEdge[edgeID]...)
}

func (w DerivedWiring) PossibleProvisionFieldsForNode(nodeID NodeID) []OutputField {
	return append([]OutputField(nil), w.possibleProvisionFieldsByNode[nodeID]...)
}

func (w DerivedWiring) RequiredProviderFieldsForJoinEdge(edgeID EdgeID) []OutputField {
	return append([]OutputField(nil), w.requiredProviderFieldsByJoinEdge[edgeID]...)
}

func (w DerivedWiring) JoinOutputFieldsForNode(nodeID NodeID) []OutputField {
	return append([]OutputField(nil), w.joinOutputFieldsByNode[nodeID]...)
}

func (w DerivedWiring) SelectorApplicabilityForEdge(edgeID EdgeID) EdgeSelectorApplicability {
	return w.selectorApplicabilityByEdge[edgeID]
}

func (w DerivedWiring) CurrentNodeInputBindingsForEdge(edgeID EdgeID) []InputBinding {
	return append([]InputBinding(nil), w.currentNodeInputBindingsByEdge[edgeID]...)
}

func (w DerivedWiring) CurrentNodeOutputFieldsForTransitionGroup(groupID TransitionGroupID) []OutputField {
	return append([]OutputField(nil), w.currentNodeOutputFieldsByGroup[groupID]...)
}

func (w DerivedWiring) PriorParameterRequirementsForNode(nodeID NodeID) []PriorTransitionParameterRequirement {
	return append([]PriorTransitionParameterRequirement(nil), w.priorParameterRequirementsByNode[nodeID]...)
}

// ParameterDependencyEdgesForEdge returns entering Edges whose materialized
// values depend on an Edge's Parameters. The dependency map is derived from
// the same Join aggregate fields used by CurrentNodeInputBindingsForEdge.
func (w DerivedWiring) ParameterDependencyEdgesForEdge(edgeID EdgeID) []EdgeID {
	return append([]EdgeID(nil), w.parameterDependencyEdgesByEdge[edgeID]...)
}

func (w DerivedWiring) TransitionOutputFieldsForEdge(edge Edge, source Node) []OutputField {
	if source.Kind() == NodeKindJoin {
		return w.JoinOutputFieldsForNode(NodeIDOf(source))
	}
	return w.RequiredProvisionFieldsForEdge(edge.ID)
}

func TransitionOutputFieldsForTargetNode(def Definition, derived DerivedWiring, targetNodeID NodeID) []OutputField {
	topology := newDefinitionTopology(def)
	fields := []OutputField{}
	for _, edge := range topology.incomingByNode[targetNodeID] {
		group, groupExists := topology.groupsByID[edge.TransitionGroupID]
		if !groupExists {
			continue
		}
		source, sourceExists := topology.nodesByID[group.SourceNodeID]
		if !sourceExists {
			continue
		}
		fields = appendUniqueOutputFields(fields, derived.TransitionOutputFieldsForEdge(edge, source))
	}
	return fields
}

func (w *DerivedWiring) addRequiredProvisionFields(edgeID EdgeID, groupID TransitionGroupID, fields []OutputField) {
	edgeRef := ValidationError{}
	if strings.TrimSpace(string(edgeID)) != "" {
		edgeRef.EdgeID = &edgeID
	}
	if strings.TrimSpace(string(groupID)) != "" {
		edgeRef.TransitionGroupID = &groupID
	}
	edgeMerged, edgeDiagnostics := appendCompatibleOutputFields(w.requiredProvisionFieldsByEdge[edgeID], fields, edgeRef)
	w.requiredProvisionFieldsByEdge[edgeID] = edgeMerged
	groupRef := ValidationError{}
	if strings.TrimSpace(string(groupID)) != "" {
		groupRef.TransitionGroupID = &groupID
	}
	merged, diagnostics := appendCompatibleOutputFields(w.requiredProvisionFieldsByGroup[groupID], fields, groupRef)
	w.requiredProvisionFieldsByGroup[groupID] = merged
	w.Diagnostics = append(w.Diagnostics, edgeDiagnostics...)
	w.Diagnostics = append(w.Diagnostics, diagnostics...)
}

func (w *DerivedWiring) addPossibleProvisionFields(nodeID NodeID, fields []OutputField, ref ValidationError) {
	merged, diagnostics := appendCompatibleOutputFields(w.possibleProvisionFieldsByNode[nodeID], fields, ref)
	w.possibleProvisionFieldsByNode[nodeID] = merged
	w.Diagnostics = append(w.Diagnostics, diagnostics...)
}

func (w *DerivedWiring) addRequiredProviderFields(edgeID EdgeID, fields []OutputField, ref ValidationError) {
	merged, diagnostics := appendCompatibleOutputFields(w.requiredProviderFieldsByJoinEdge[edgeID], fields, ref)
	w.requiredProviderFieldsByJoinEdge[edgeID] = merged
	w.Diagnostics = append(w.Diagnostics, diagnostics...)
}

func (w *DerivedWiring) deriveJoinAggregateParameters(
	join Node,
	incomingByNode map[NodeID][]Edge,
	nodesByID map[NodeID]Node,
	groupsByID map[TransitionGroupID]TransitionGroup,
	catalog TargetAgentCatalog,
) {
	incomingEdges := incomingByNode[NodeIDOf(join)]
	groupFields := map[TransitionGroupID][]OutputField{}
	groupOrder := []TransitionGroupID{}
	seenGroup := map[TransitionGroupID]bool{}
	for _, edge := range incomingEdges {
		fields := edgeParameterFields(edge)
		if group, exists := groupsByID[edge.TransitionGroupID]; exists {
			if source, exists := nodesByID[group.SourceNodeID]; exists {
				fields = filterProtectedParameterFields(edge, fields, protectedParameterConsumptionForEdge(
					edge,
					source.Kind(),
					join.Kind(),
					NodeSubagentRole(join),
					false,
					catalog,
				))
			}
		}
		if len(fields) == 0 {
			continue
		}
		joinID := NodeIDOf(join)
		ref := ValidationError{
			NodeID:            &joinID,
			EdgeID:            &edge.ID,
			TransitionGroupID: &edge.TransitionGroupID,
		}
		w.addRequiredProviderFields(edge.ID, fields, ref)
		if !seenGroup[edge.TransitionGroupID] {
			groupOrder = append(groupOrder, edge.TransitionGroupID)
			seenGroup[edge.TransitionGroupID] = true
		}
		merged, diagnostics := appendCompatibleOutputFields(groupFields[edge.TransitionGroupID], fields, ref)
		groupFields[edge.TransitionGroupID] = merged
		w.Diagnostics = append(w.Diagnostics, diagnostics...)
	}

	ownerByField := map[string]TransitionGroupID{}
	aggregate := []OutputField{}
	for _, groupID := range groupOrder {
		for _, field := range groupFields[groupID] {
			name := strings.TrimSpace(field.Name)
			if name == "" {
				continue
			}
			if owner, exists := ownerByField[name]; exists && owner != groupID {
				joinID := NodeIDOf(join)
				w.addDiagnostic(CodeProvisionFieldOverlap, fmt.Sprintf("%s: join aggregate parameter %s is produced by multiple transitions", fmt.Sprintf("Node %s", nodeDisplayName(join)), name), ValidationError{
					NodeID:            &joinID,
					FieldName:         name,
					TransitionGroupID: &groupID,
				})
				continue
			}
			ownerByField[name] = groupID
			aggregate = appendUniqueOutputFields(aggregate, []OutputField{field})
		}
	}
	w.joinOutputFieldsByNode[NodeIDOf(join)] = aggregate
}

func protectedParameterConsumptionForEdge(
	edge Edge,
	sourceKind NodeKind,
	targetKind NodeKind,
	targetRole string,
	fanOut bool,
	catalog TargetAgentCatalog,
) ProtectedParameterConsumption {
	return PlanTransitionProtectedParameterConsumption(TransitionParameterContractRequest{
		Edge:       edge,
		SourceKind: sourceKind,
		TargetKind: targetKind,
		TargetRole: targetRole,
		FanOut:     fanOut,
		Catalog:    catalog,
	})
}

func filterProtectedParameterFields(
	edge Edge,
	fields []OutputField,
	consumption ProtectedParameterConsumption,
) []OutputField {
	filtered := make([]OutputField, 0, len(fields))
	for _, field := range fields {
		parameter, protected := edgeParameterByKey(edge, field.Name)
		if protected && consumption.ForParameter(parameter) != ProtectedParameterConsumptionRequiredValidate {
			continue
		}
		filtered = append(filtered, field)
	}
	return filtered
}

func edgeParameterByKey(edge Edge, key string) (Parameter, bool) {
	for _, parameter := range edge.Parameters {
		if strings.TrimSpace(parameter.Key) == strings.TrimSpace(key) {
			return parameter, true
		}
	}
	return Parameter{}, false
}

func (w *DerivedWiring) deriveParameterDependencies(
	incomingByNode map[NodeID][]Edge,
	outgoingByNode map[NodeID][]Edge,
) {
	for joinID := range w.joinOutputFieldsByNode {
		for _, provider := range incomingByNode[joinID] {
			if len(w.requiredProviderFieldsByJoinEdge[provider.ID]) == 0 {
				continue
			}
			for _, outgoing := range outgoingByNode[joinID] {
				w.parameterDependencyEdgesByEdge[provider.ID] = AppendUniqueEdgeIDs(
					w.parameterDependencyEdgesByEdge[provider.ID],
					[]EdgeID{outgoing.ID},
				)
			}
		}
	}
}

// AppendUniqueEdgeIDs returns existing Edge IDs followed by additions that are
// not already present, preserving first-seen order.
func AppendUniqueEdgeIDs(existing []EdgeID, additions ...[]EdgeID) []EdgeID {
	for _, group := range additions {
		for _, addition := range group {
			if slices.Contains(existing, addition) {
				continue
			}
			existing = append(existing, addition)
		}
	}
	return existing
}

func (w *DerivedWiring) deriveCurrentNodeValueEnvironment(
	def Definition,
	topology definitionTopology,
	priorReferencesByEdge map[EdgeID][]PromptPriorParameterReference,
) {
	startNodeID, hasSingleStart := singleStartNodeID(def.Nodes)
	dominance := transitionGroupDominance{start: startNodeID, outgoingByNode: topology.outgoingByNode}
	var groupsByKey map[ModelKey][]TransitionGroup
	priorRequirementsByPromptNode := map[NodeID][]derivedPriorParameterRequirement{}
	for _, edge := range def.Edges {
		_, targetExists := topology.nodesByID[edge.TargetNodeID]
		if !targetExists {
			continue
		}
		consumerGroup, consumerGroupExists := topology.groupsByID[edge.TransitionGroupID]
		if !consumerGroupExists {
			continue
		}
		if source, sourceExists := topology.nodesByID[consumerGroup.SourceNodeID]; sourceExists {
			currentFields := w.TransitionOutputFieldsForEdge(edge, source)
			w.currentNodeInputBindingsByEdge[edge.ID] = appendUniqueInputBindings(
				w.currentNodeInputBindingsByEdge[edge.ID],
				inputBindingsForFields(currentFields),
			)
			for _, field := range currentFields {
				w.addCurrentNodeOutputField(consumerGroup.ID, field)
			}
		}
		if !hasSingleStart {
			continue
		}
		for _, priorParam := range priorReferencesByEdge[edge.ID] {
			transitionKey := normalizedTransitionKey(priorParam.TransitionKey)
			outputName := strings.TrimSpace(priorParam.ParameterKey)
			if transitionKey == "" || outputName == "" || outputName == RuntimePromptParameterSessionID {
				continue
			}
			if groupsByKey == nil {
				groupsByKey = make(map[ModelKey][]TransitionGroup, len(def.TransitionGroups))
				for _, group := range def.TransitionGroups {
					key := normalizedTransitionKey(ModelKey(group.TransitionID))
					groupsByKey[key] = append(groupsByKey[key], group)
				}
			}
			resolution := dominance.resolve(groupsByKey[transitionKey], consumerGroup.SourceNodeID)
			if len(resolution.Guaranteed) != 1 {
				continue
			}
			providerGroup := resolution.Guaranteed[0]
			provider, providerExists := topology.nodesByID[providerGroup.SourceNodeID]
			if !providerExists {
				continue
			}
			providerNodeKey := NodeKey(provider)
			if providerNodeKey == "" {
				continue
			}
			requirement := derivedPriorParameterRequirement{
				value: PriorTransitionParameterRequirement{
					ProviderNode:  providerNodeKey,
					TransitionKey: transitionKey,
					ParameterName: outputName,
				},
				providerTransitionGroupID: providerGroup.ID,
			}
			if existing := priorRequirementsByPromptNode[edge.TargetNodeID]; !slices.Contains(existing, requirement) {
				priorRequirementsByPromptNode[edge.TargetNodeID] = append(existing, requirement)
			}
		}
	}
	// A requirement applies to ancestors of the prompt whose paths from Start
	// all pass through the providing group.
	for promptNodeID, requirements := range priorRequirementsByPromptNode {
		ancestors := walkReachableNodeIDs(promptNodeID, topology.incomingByNode, func(edge Edge) (NodeID, bool) {
			group, exists := topology.groupsByID[edge.TransitionGroupID]
			return group.SourceNodeID, exists
		})
		for _, requirement := range requirements {
			for nodeID := range ancestors {
				if _, exists := topology.nodesByID[nodeID]; !exists || !dominance.dominates(requirement.providerTransitionGroupID, nodeID) {
					continue
				}
				existing := w.priorParameterRequirementsByNode[nodeID]
				if !slices.Contains(existing, requirement.value) {
					w.priorParameterRequirementsByNode[nodeID] = append(existing, requirement.value)
				}
			}
		}
	}
}

func singleStartNodeID(nodes []Node) (NodeID, bool) {
	var start NodeID
	for _, node := range nodes {
		if node.Kind() != NodeKindStart {
			continue
		}
		if start != "" {
			return "", false
		}
		start = NodeIDOf(node)
	}
	return start, start != ""
}

func resolvePriorParameterTransitionGroups(
	groups []TransitionGroup,
	transitionKey ModelKey,
	consumerSourceNodeID NodeID,
	startNodeID NodeID,
	outgoingByNode map[NodeID][]Edge,
) PriorTransitionReferenceResolution {
	var matching []TransitionGroup
	transitionKey = normalizedTransitionKey(transitionKey)
	for _, group := range groups {
		if normalizedTransitionKey(ModelKey(group.TransitionID)) == transitionKey {
			matching = append(matching, group)
		}
	}
	dominance := transitionGroupDominance{start: startNodeID, outgoingByNode: outgoingByNode}
	return dominance.resolve(matching, consumerSourceNodeID)
}

func normalizedTransitionKey(key ModelKey) ModelKey {
	return ModelKey(strings.TrimSpace(string(key)))
}

type transitionGroupDominance struct {
	start          NodeID
	outgoingByNode map[NodeID][]Edge
	reachable      map[NodeID]bool
	excludedGroup  TransitionGroupID
	withoutGroup   map[NodeID]bool
}

func (d *transitionGroupDominance) resolve(groups []TransitionGroup, consumerSourceNodeID NodeID) PriorTransitionReferenceResolution {
	resolution := PriorTransitionReferenceResolution{Matched: len(groups)}
	for _, group := range groups {
		if d.dominates(group.ID, consumerSourceNodeID) {
			resolution.Guaranteed = append(resolution.Guaranteed, group)
		}
	}
	return resolution
}

func (d *transitionGroupDominance) dominates(groupID TransitionGroupID, target NodeID) bool {
	if d.start == "" {
		return false
	}
	if d.reachable == nil {
		d.reachable = reachableNodeIDs(d.start, d.outgoingByNode)
	}
	if !d.reachable[target] {
		return false
	}
	if d.withoutGroup == nil || d.excludedGroup != groupID {
		if d.withoutGroup == nil {
			d.withoutGroup = make(map[NodeID]bool, len(d.reachable))
		}
		clear(d.withoutGroup)
		collectReachableNodeIDs(d.start, d.outgoingByNode, func(edge Edge) (NodeID, bool) {
			return edge.TargetNodeID, edge.TransitionGroupID != groupID
		}, d.withoutGroup)
		d.excludedGroup = groupID
	}
	return !d.withoutGroup[target]
}

func nodeDominatesFromStart(
	startNodeID NodeID,
	candidateNodeID NodeID,
	targetNodeID NodeID,
	outgoingByNode map[NodeID][]Edge,
) bool {
	if candidateNodeID == targetNodeID {
		return true
	}
	if startNodeID == "" || !reachableNodeIDs(startNodeID, outgoingByNode)[targetNodeID] {
		return false
	}
	if startNodeID == candidateNodeID {
		return true
	}
	without := walkReachableNodeIDs(startNodeID, outgoingByNode, func(edge Edge) (NodeID, bool) {
		return edge.TargetNodeID, edge.TargetNodeID != candidateNodeID
	})
	return !without[targetNodeID]
}

func (w *DerivedWiring) addCurrentNodeOutputField(groupID TransitionGroupID, field OutputField) {
	w.currentNodeOutputFieldsByGroup[groupID] = appendUniqueOutputFields(
		w.currentNodeOutputFieldsByGroup[groupID],
		[]OutputField{field},
	)
}

func outputFieldByName(fields []OutputField, name string) (OutputField, bool) {
	for _, field := range fields {
		if strings.TrimSpace(field.Name) == name {
			return OutputField{Name: name, Description: strings.TrimSpace(field.Description)}, true
		}
	}
	return OutputField{}, false
}

func reachableNodeIDs(start NodeID, outgoingByNode map[NodeID][]Edge) map[NodeID]bool {
	return walkReachableNodeIDs(start, outgoingByNode, func(edge Edge) (NodeID, bool) {
		return edge.TargetNodeID, true
	})
}

func walkReachableNodeIDs(start NodeID, edgesByNode map[NodeID][]Edge, nextNode func(Edge) (NodeID, bool)) map[NodeID]bool {
	visited := map[NodeID]bool{}
	collectReachableNodeIDs(start, edgesByNode, nextNode, visited)
	return visited
}

func collectReachableNodeIDs(start NodeID, edgesByNode map[NodeID][]Edge, nextNode func(Edge) (NodeID, bool), visited map[NodeID]bool) {
	visited[start] = true
	stack := []NodeID{start}
	for len(stack) > 0 {
		nodeID := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, edge := range edgesByNode[nodeID] {
			if next, ok := nextNode(edge); ok && !visited[next] {
				visited[next] = true
				stack = append(stack, next)
			}
		}
	}
}

func appendUniqueInputBindings(existing []InputBinding, additions []InputBinding) []InputBinding {
	out := append([]InputBinding(nil), existing...)
	seen := make(map[string]struct{}, len(out))
	for _, binding := range out {
		seen[binding.Name] = struct{}{}
	}
	for _, binding := range additions {
		if _, exists := seen[binding.Name]; exists {
			continue
		}
		seen[binding.Name] = struct{}{}
		out = append(out, binding)
	}
	return out
}

func (w *DerivedWiring) addDiagnostic(code ValidationErrorCode, message string, ref ValidationError) {
	ref.Code = code
	ref.Message = message
	ref.BlocksContext = true
	w.Diagnostics = append(w.Diagnostics, ref)
}

func edgeParameterFields(edge Edge) []OutputField {
	fields := make([]OutputField, 0, len(edge.Parameters))
	for _, parameter := range edge.Parameters {
		key := strings.TrimSpace(parameter.Key)
		description := strings.TrimSpace(parameter.Description)
		if key == "" {
			continue
		}
		fields = append(fields, OutputField{Name: key, Description: description})
	}
	return fields
}

func inputBindingsForFields(fields []OutputField) []InputBinding {
	bindings := make([]InputBinding, 0, len(fields))
	for _, field := range fields {
		name := strings.TrimSpace(field.Name)
		if name == "" {
			continue
		}
		bindings = append(bindings, InputBinding{Name: name, Source: BindingSourceTransitionOutput, Field: name})
	}
	return bindings
}

func appendUniqueOutputFields(existing []OutputField, additions []OutputField) []OutputField {
	out := append([]OutputField(nil), existing...)
	seen := make(map[string]int, len(out))
	for index, field := range out {
		seen[strings.TrimSpace(field.Name)] = index
	}
	for _, field := range additions {
		name := strings.TrimSpace(field.Name)
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = len(out)
		out = append(out, OutputField{Name: name, Description: strings.TrimSpace(field.Description)})
	}
	return out
}

func appendCompatibleOutputFields(existing []OutputField, additions []OutputField, ref ValidationError) ([]OutputField, []ValidationError) {
	out := append([]OutputField(nil), existing...)
	seen := make(map[string]int, len(out))
	for index, field := range out {
		seen[strings.TrimSpace(field.Name)] = index
	}
	diagnostics := []ValidationError{}
	for _, field := range additions {
		name := strings.TrimSpace(field.Name)
		if name == "" {
			continue
		}
		description := strings.TrimSpace(field.Description)
		if previousIndex, exists := seen[name]; exists {
			if strings.TrimSpace(out[previousIndex].Description) != description {
				diagnostic := ref
				diagnostic.Code = CodeProvisionFieldOverlap
				diagnostic.Message = "derived provision field has incompatible input definitions"
				diagnostic.BlocksContext = true
				diagnostic.FieldName = name
				diagnostics = append(diagnostics, diagnostic)
			}
			continue
		}
		seen[name] = len(out)
		out = append(out, OutputField{Name: name, Description: description})
	}
	return out, diagnostics
}
