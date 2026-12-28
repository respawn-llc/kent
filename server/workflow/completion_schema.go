package workflow

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"

	"core/shared/runtimeids"
)

type CompletionSession struct {
	SessionReuseAssociation
	Selection *AgentExecutionSelection
}

// CompletionSchemaMayChange follows Session ownership across plain continuations.
// A selected source can pass its Session to a later Node after intervening work.
func CompletionSchemaMayChange(def Definition, current CurrentNode, options []CompletionTransition, catalog TargetAgentCatalog, retained []CompletionSession) (bool, error) {
	topology := newDefinitionTopology(def)
	start := current.Reference.NodeID
	if node := topology.nodesByID[start]; node == nil || node.Kind() != NodeKindAgent {
		return false, nil
	}
	initial := reuseReference{start, reuseBranchForReference(current.Reference)}
	bindings := schemaBindings{}
	origins := map[runtimeids.SessionID]*schemaOrigin{}
	fresh := map[reuseReference]*schemaOrigin{}
	for _, association := range retained {
		ref := association.CurrentNode
		key := reuseReference{ref.NodeID, reuseBranchForReference(ref)}
		if current.SessionID != nil && *current.SessionID == association.SessionID {
			bindings[key] = schemaBinding{same: true}
		} else if association.Selection != nil {
			if origins[association.SessionID] == nil {
				origins[association.SessionID] = &schemaOrigin{}
			}
			bindings[key] = schemaBinding{roles: []schemaRole{{origins[association.SessionID], association.Selection.Assignee}}}
		}
	}
	bindings[initial] = schemaBinding{same: true}
	schema, err := CompletionJSONSchema(options)
	if err != nil {
		return false, err
	}
	// Keep the initial assignment separate so a return to it gets compared
	// even when the Session associations happen to be identical.
	seen := map[reuseReference]schemaBindings{}
	queue := []reuseReference{initial}
	for len(queue) != 0 {
		source := queue[0]
		queue = queue[1:]
		if state := seen[source]; state != nil {
			bindings = state
		}
		for _, edge := range topology.outgoingByNode[source.nodeID] {
			target := topology.nodesByID[edge.TargetNodeID]
			next := reuseReference{edge.TargetNodeID, nextReuseBranch(source.branch, edge, target, len(topology.edgesByGroup[edge.TransitionGroupID]))}
			updated := maps.Clone(bindings)
			if target.Kind() == NodeKindAgent {
				owner := topology.schemaSource(source, next, edge, bindings)
				compact := edge.ContextMode == ContextModeCompactAndContinueSession
				if compact && owner.same && !owner.missing && len(owner.roles) == 0 {
					continue
				}
				if owner.missing || compact {
					request := NewTransitionParameterContractRequest(edge, topology.nodesByID[source.nodeID], target, len(topology.edgesByGroup[edge.TransitionGroupID]) > 1, catalog)
					policy := resolveTransitionSelectionPolicy(request)
					roles := []TargetAgentRole{{Identity: request.TargetRole}}
					if policy.assigneeOverride {
						roles = policy.assignee.roles
					}
					if compact {
						old := owner
						owner = schemaBinding{missing: old.missing}
						for _, previous := range old.roles {
							owner.assign(previous.origin, roles)
							for ref, binding := range updated {
								if slices.Contains(binding.roles, previous) {
									if !previous.origin.repeatable && !old.missing && len(old.roles) == 1 && len(binding.roles) == 1 {
										binding.roles = nil
									}
									binding.assign(previous.origin, roles)
									updated[ref] = binding
								}
							}
						}
					}
					if owner.missing {
						if fresh[next] == nil {
							reachable := reachableNodeIDs(next.nodeID, topology.outgoingByNode)
							fresh[next] = &schemaOrigin{repeatable: slices.ContainsFunc(topology.incomingByNode[next.nodeID], func(edge Edge) bool {
								return reachable[topology.groupsByID[edge.TransitionGroupID].SourceNodeID]
							})}
						}
						owner.assign(fresh[next], roles)
						owner.missing = false
					}
				}
				updated[next] = owner
				if owner.same {
					updated[next] = schemaBinding{same: true}
					candidate, stable, err := topology.continuationSchema(next, updated, current.AgentExecutionSelection, catalog)
					updated[next] = owner
					if err != nil {
						return false, err
					}
					if !stable || !bytes.Equal(schema, candidate) {
						return true, nil
					}
				}
			}
			if previous := seen[next]; previous != nil {
				if !previous.merge(updated) {
					continue
				}
			} else {
				seen[next] = updated
			}
			queue = append(queue, next)
		}
	}
	return false, nil
}

// Paths merge by scoped Node. Only other Sessions' roles influence selectors.
type schemaBinding struct {
	missing, same bool
	roles         []schemaRole
}

// Intern retained identities and fresh allocation sites separately so cycles
// reach a fixed point and independent Sessions can use the same role.
type schemaOrigin struct{ repeatable bool }

type schemaRole struct {
	origin   *schemaOrigin
	assignee string
}

func (b *schemaBinding) assign(origin *schemaOrigin, roles []TargetAgentRole) {
	for _, role := range roles {
		b.addRole(schemaRole{origin, role.Identity})
	}
}

func (b *schemaBinding) addRole(role schemaRole) {
	if !slices.Contains(b.roles, role) {
		b.roles = append(slices.Clip(b.roles), role)
	}
}

type schemaBindings map[reuseReference]schemaBinding

func (b schemaBindings) get(key reuseReference) schemaBinding {
	if value, ok := b[key]; ok {
		return value
	}
	return schemaBinding{missing: true}
}

func (b schemaBindings) merge(incoming schemaBindings) bool {
	changed := false
	for key, value := range b {
		next := incoming.get(key)
		merged := value
		merged.same = merged.same || next.same
		merged.missing = merged.missing || next.missing
		for _, role := range next.roles {
			merged.addRole(role)
		}
		if merged.same != value.same || merged.missing != value.missing || len(merged.roles) != len(value.roles) {
			b[key] = merged
			changed = true
		}
	}
	for key, value := range incoming {
		if _, ok := b[key]; !ok {
			value.missing = true
			b[key] = value
			changed = true
		}
	}
	return changed
}

func (t definitionTopology) schemaSource(source, target reuseReference, edge Edge, bindings schemaBindings) schemaBinding {
	policy := AssigneeSessionPolicyRequest{ContextMode: edge.ContextMode, ContextSource: edge.ContextSource, TargetSessionResolved: true, FanoutBranch: target.branch.scoped || len(t.edgesByGroup[edge.TransitionGroupID]) > 1}
	if edge.ContextMode == ContextModeNewSession || policy.CopiesSourceSession() {
		return schemaBinding{missing: true}
	}
	context := CanonicalContextSource(edge.ContextSource)
	switch context.Kind {
	case ContextSourceSelectedNode:
		return bindings.get(reuseReference{t.nodeIDsByKey[context.NodeKey], source.branch})
	case ContextSourcePreviousTarget, ContextSourcePreviousTargetOrNew:
		return bindings.get(target)
	default:
		return bindings.get(source)
	}
}

func (t definitionTopology) continuationSchema(source reuseReference, bindings schemaBindings, selection *AgentExecutionSelection, catalog TargetAgentCatalog) (json.RawMessage, bool, error) {
	var transitions []CompletionTransition
	for _, group := range t.groupsBySource[source.nodeID] {
		option := CompletionTransition{ID: string(group.TransitionID)}
		edges := t.edgesByGroup[group.ID]
		for _, edge := range edges {
			target := t.nodesByID[edge.TargetNodeID]
			request := NewTransitionParameterContractRequest(edge, t.nodesByID[source.nodeID], target, len(edges) > 1, catalog)
			selections := []*AgentExecutionSelection{nil}
			if request.NeedsSessionSelection() {
				owner := t.schemaSource(source, reuseReference{edge.TargetNodeID, source.branch}, edge, bindings)
				if !owner.missing {
					selections = nil
				}
				if owner.same {
					selections = append(selections, selection)
				}
				for _, role := range owner.roles {
					selections = append(selections, &AgentExecutionSelection{Assignee: role.assignee})
				}
			}
			var parameters []Parameter
			for i, retained := range selections {
				request.RetainedSession = retained
				plan, err := PlanTransitionParameterContract(request)
				if err != nil {
					return nil, false, err
				}
				if i > 0 && !slices.Equal(parameters, plan.Parameters) {
					return nil, false, nil
				}
				parameters = plan.Parameters
			}
			option.Parameters = append(option.Parameters, parameters...)
		}
		transitions = append(transitions, option)
	}
	schema, err := CompletionJSONSchema(transitions)
	return schema, true, err
}

func CompletionJSONSchema(options []CompletionTransition) (json.RawMessage, error) {
	transitions := NormalizeCompletionTransitions(options)
	transitionIDs := sortedTransitionIDs(transitions)
	properties := map[string]any{
		"commentary": commentaryProperty(),
	}
	required := []string{}
	if len(transitions) > 1 {
		properties["transition"] = transitionProperty(transitionIDs)
		required = append(required, "transition")
	}
	required = append(required, "commentary")
	for _, parameter := range CompletionSchemaParameters(transitions) {
		name := strings.TrimSpace(parameter.Key)
		if len(transitions) == 1 {
			properties[name] = parameterProperty(parameter)
			required = append(required, name)
			continue
		}
		properties[name] = nullableParameterProperty(parameter)
		required = append(required, name)
	}
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"required":             required,
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func transitionProperty(transitionIDs []string) map[string]any {
	property := map[string]any{
		"type":        "string",
		"description": "Transition to take. Required when multiple outgoing transitions are available.",
	}
	if len(transitionIDs) > 0 {
		property["enum"] = transitionIDs
	}
	return property
}

func commentaryProperty() map[string]any {
	return map[string]any{
		"anyOf": []map[string]any{
			{"type": "string"},
			{"type": "null"},
		},
		"description": "Brief explanation of what was completed and why this transition was selected.",
	}
}

func parameterProperty(parameter Parameter) map[string]any {
	return map[string]any{
		"type":        "string",
		"description": strings.TrimSpace(parameter.Description),
	}
}

func nullableParameterProperty(parameter Parameter) map[string]any {
	description := strings.TrimSpace(parameter.Description)
	if description == "" {
		description = "Set to a string only when this parameter belongs to the selected transition; otherwise set null."
	} else {
		description += " Set to null when this parameter does not belong to the selected transition."
	}
	return map[string]any{
		"anyOf": []map[string]any{
			{"type": "string"},
			{"type": "null"},
		},
		"description": description,
	}
}
func NormalizeCompletionTransitions(transitions []CompletionTransition) []CompletionTransition {
	out := []CompletionTransition{}
	seen := map[string]bool{}
	for _, transition := range transitions {
		id := strings.TrimSpace(transition.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, CompletionTransition{
			ID:          id,
			DisplayName: strings.TrimSpace(transition.DisplayName),
			Description: strings.TrimSpace(transition.Description),
			Parameters:  normalizedParameters(transition.Parameters),
		})
	}
	return out
}

func normalizedParameters(parameters []Parameter) []Parameter {
	out := []Parameter{}
	seen := map[string]bool{}
	for _, parameter := range parameters {
		key := strings.TrimSpace(parameter.Key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, Parameter{
			Key:         key,
			Description: strings.TrimSpace(parameter.Description),
			Purpose:     CanonicalParameterPurpose(parameter.Purpose),
		})
	}
	return out
}

func CompletionSchemaParameters(transitions []CompletionTransition) []Parameter {
	out := []Parameter{}
	seen := map[string]bool{}
	for _, transition := range transitions {
		for _, parameter := range normalizedParameters(transition.Parameters) {
			key := strings.TrimSpace(parameter.Key)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Parameter{
				Key:         key,
				Description: strings.TrimSpace(parameter.Description),
				Purpose:     CanonicalParameterPurpose(parameter.Purpose),
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.TrimSpace(out[i].Key) < strings.TrimSpace(out[j].Key)
	})
	return out
}

func sortedTransitionIDs(transitions []CompletionTransition) []string {
	out := make([]string, 0, len(transitions))
	for _, transition := range transitions {
		id := strings.TrimSpace(transition.ID)
		if id != "" {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
