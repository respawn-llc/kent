package workflowstore

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"core/server/workflow"
	f "core/server/workflowfile"
	"core/shared/runtimeids"
)

type fileIdentity[K comparable] struct {
	key K
	id  string
}

func fileOrder[K comparable, V any](old []fileIdentity[K], next map[K]V, renames map[K]K, compare func(K, K) int) ([]fileIdentity[K], map[K]string, error) {
	dest := map[K]K{}
	seen := map[K]bool{}
	ids := map[K]string{}
	for a, b := range renames {
		if _, ok := next[b]; !ok {
			return nil, nil, fmt.Errorf("missing rename target %v", b)
		}
		if _, dup := dest[b]; dup {
			return nil, nil, fmt.Errorf("overlapping rename target %v", b)
		}
		dest[b] = a
	}
	var order []fileIdentity[K]
	for _, item := range old {
		key := item.key
		if b, ok := renames[key]; ok {
			seen[key] = true
			key = b
		} else if _, overlap := dest[key]; overlap {
			return nil, nil, fmt.Errorf("rename replaces existing %v", key)
		}
		if _, keep := next[key]; keep {
			ids[key] = item.id
			order = append(order, fileIdentity[K]{key, item.id})
		}
	}
	if len(seen) != len(renames) {
		return nil, nil, fmt.Errorf("missing original rename address")
	}
	for _, key := range slices.SortedFunc(maps.Keys(next), compare) {
		if _, found := ids[key]; !found {
			ids[key] = runtimeids.NewGraphEntityID()
			order = append(order, fileIdentity[K]{key, ids[key]})
		}
	}
	return order, ids, nil
}

func fileText[T ~string](p *T) string {
	if p == nil {
		return ""
	}
	return string(*p)
}

func resolveFileGraph(doc f.Definition, applied workflow.Definition, r f.Renames) (workflow.Definition, error) {
	d := workflow.Definition{ID: doc.ID, DisplayName: doc.Name, ExecutionTargetPolicy: workflow.DefaultExecutionTargetPolicy()}
	if p := doc.ExecutionTargetPolicy; p != nil {
		d.ExecutionTargetPolicy = workflow.ExecutionTargetPolicy{Mode: p.Mode, CustomRef: p.CustomRef}
	}
	var oldGroups, oldNodes, oldTransitions []fileIdentity[f.Key]
	var oldBranches []fileIdentity[f.BranchRef]
	parents := map[workflow.TransitionGroupID]f.Key{}
	for _, v := range applied.NodeGroups {
		oldGroups = append(oldGroups, fileIdentity[f.Key]{f.Key(v.Key), v.ID})
	}
	for _, v := range applied.Nodes {
		oldNodes = append(oldNodes, fileIdentity[f.Key]{f.Key(workflow.NodeKey(v)), string(workflow.NodeIDOf(v))})
	}
	for _, v := range applied.TransitionGroups {
		parents[v.ID] = f.Key(v.TransitionID)
		oldTransitions = append(oldTransitions, fileIdentity[f.Key]{f.Key(v.TransitionID), string(v.ID)})
	}
	for _, v := range applied.Edges {
		oldBranches = append(oldBranches, fileIdentity[f.BranchRef]{f.BranchRef{Transition: parents[v.TransitionGroupID], Branch: f.Key(v.Key)}, string(v.ID)})
	}
	groups, gids, err := fileOrder(oldGroups, doc.Groups, r.Groups, cmp.Compare[f.Key])
	if err != nil {
		return d, err
	}
	nodes, nids, err := fileOrder(oldNodes, doc.Nodes, r.Nodes, cmp.Compare[f.Key])
	if err != nil {
		return d, err
	}
	transitions, tids, err := fileOrder(oldTransitions, doc.Transitions, r.Transitions, cmp.Compare[f.Key])
	if err != nil {
		return d, err
	}
	branches := map[f.BranchRef]f.Branch{}
	for t, v := range doc.Transitions {
		for b, e := range v.Branches {
			branches[f.BranchRef{Transition: t, Branch: b}] = e
		}
	}
	moves := maps.Clone(r.Branches)
	if moves == nil {
		moves = map[f.BranchRef]f.BranchRef{}
	}
	for _, item := range oldBranches {
		a := item.key
		parent := a.Transition
		if t, ok := r.Transitions[parent]; ok {
			parent = t
		}
		if b, explicit := moves[a]; explicit {
			if b.Transition != parent {
				return d, fmt.Errorf("branch %v cannot move to %v", a, b)
			}
		} else if parent != a.Transition {
			b := f.BranchRef{Transition: parent, Branch: a.Branch}
			if _, exists := branches[b]; exists {
				moves[a] = b
			}
		}
	}
	edges, eids, err := fileOrder(oldBranches, branches, moves, func(a, b f.BranchRef) int {
		return cmp.Or(cmp.Compare(a.Transition, b.Transition), cmp.Compare(a.Branch, b.Branch))
	})
	if err != nil {
		return d, err
	}
	for _, item := range groups {
		d.NodeGroups = append(d.NodeGroups, workflow.NodeGroup{WorkflowID: d.ID, ID: item.id, Key: workflow.ModelKey(item.key), DisplayName: doc.Groups[item.key].Name})
	}
	for _, item := range nodes {
		n := doc.Nodes[item.key]
		identity := workflow.NodeIdentity{WorkflowID: d.ID, ID: workflow.NodeID(item.id), Key: workflow.ModelKey(item.key), DisplayName: fileText(n.Name)}
		if n.Group != nil {
			id, ok := gids[*n.Group]
			if !ok {
				return d, fmt.Errorf("unknown group %q", *n.Group)
			}
			identity.GroupID = &id
		}
		fields := workflow.NodeFields{SubagentRole: fileText(n.Assignee), CompletionMode: fileText(n.CompletionMode)}
		if n.ScriptPath != nil {
			fields.ScriptPath, _ = workflow.PresentScriptPath(*n.ScriptPath)
		}
		for _, p := range n.JoinInputProviders {
			id, ok := eids[p.Provider]
			if !ok {
				return d, fmt.Errorf("unknown Join provider %v", p.Provider)
			}
			fields.JoinInputProviders = append(fields.JoinInputProviders, workflow.JoinInputProvider{InputName: p.InputName, ProviderEdgeID: workflow.EdgeID(id)})
		}
		node, err := workflow.NewNode(identity, n.Kind, fields)
		if err != nil {
			return d, err
		}
		d.Nodes = append(d.Nodes, node)
	}
	for _, item := range transitions {
		t := doc.Transitions[item.key]
		src, ok := nids[t.Source]
		if !ok {
			return d, fmt.Errorf("unknown source %q", t.Source)
		}
		d.TransitionGroups = append(d.TransitionGroups, workflow.TransitionGroup{WorkflowID: d.ID, ID: workflow.TransitionGroupID(item.id), TransitionID: workflow.TransitionID(item.key), SourceNodeID: workflow.NodeID(src), DisplayName: fileText(t.Name), Description: fileText(t.Description)})
	}
	for _, item := range edges {
		b := branches[item.key]
		target, ok := nids[b.Target]
		if !ok {
			return d, fmt.Errorf("unknown target %q", b.Target)
		}
		e := workflow.Edge{WorkflowID: d.ID, ID: workflow.EdgeID(item.id), Key: workflow.ModelKey(item.key.Branch), TransitionGroupID: workflow.TransitionGroupID(tids[item.key.Transition]), TargetNodeID: workflow.NodeID(target), RequiresApproval: b.RequiresApproval, AssigneeSelection: b.AssigneeSelection.Assignee(), ThinkingSelection: b.ThinkingSelection.Thinking(), ContextMode: b.ContextMode, Parameters: slices.Clone(b.Parameters)}
		if e.ContextMode == "" {
			e.ContextMode = workflow.ContextModeNewSession
		}
		if b.ContextSource != nil {
			e.ContextSource = workflow.ContextSource{Kind: b.ContextSource.Kind, NodeKey: workflow.ModelKey(fileText(b.ContextSource.NodeKey))}
		}
		if b.Prompt != nil {
			e.PromptTemplate = b.Prompt.Text
		}
		for i, p := range e.Parameters {
			if p.Purpose == "" {
				e.Parameters[i].Purpose = workflow.ParameterPurposeOrdinary
			}
		}
		d.Edges = append(d.Edges, e)
	}
	return d, nil
}
