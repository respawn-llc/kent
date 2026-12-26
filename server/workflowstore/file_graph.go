package workflowstore

import (
	"cmp"
	"slices"

	"core/server/workflow"
	f "core/server/workflowfile"
	"core/shared/runtimeids"
)

type fileIdentity[K comparable] struct {
	key K
	id  string
}

type FileGraphReason string

const (
	FileUnknownGroup        FileGraphReason = "unknown_group"
	FileUnknownJoinProvider FileGraphReason = "unknown_join_provider"
	FileUnknownSource       FileGraphReason = "unknown_source"
	FileUnknownTarget       FileGraphReason = "unknown_target"
	FileInvalidNodeKind     FileGraphReason = "invalid_node_kind"
)

type FileGraphIssue struct {
	Reason                          FileGraphReason
	Node, Transition, ReferencedKey *workflow.ModelKey
	Branch, Provider                *workflow.BranchKey
	Input                           *string
	Kind                            *workflow.NodeKind
}

func (e FileGraphIssue) Error() string { return string(e.Reason) }

func fileOrder[K comparable](old []fileIdentity[K], retained map[K]K, added []K, compare func(K, K) int) ([]fileIdentity[K], map[K]string) {
	ids := map[K]string{}
	var order []fileIdentity[K]
	for _, item := range old {
		if key, keep := retained[item.key]; keep {
			ids[key] = item.id
			order = append(order, fileIdentity[K]{key, item.id})
		}
	}
	slices.SortFunc(added, compare)
	for _, key := range added {
		ids[key] = runtimeids.NewGraphEntityID()
		order = append(order, fileIdentity[K]{key, ids[key]})
	}
	return order, ids
}

func fileText[T ~string](p *T) string {
	if p == nil {
		return ""
	}
	return string(*p)
}

func EvaluateWorkflowFileDraft(doc f.Definition, opts workflow.ValidationOptions, root *string) (map[workflow.ValidationContext]workflow.ValidationResult, error) {
	_, result, err := evaluateWorkflowFileDraft(doc, opts, root)
	return result, err
}

func ValidateWorkflowFileDraftForWrite(doc f.Definition, opts workflow.ValidationOptions, root *string, edit *f.SavedEdit) (map[workflow.ValidationContext]workflow.ValidationResult, bool, error) {
	def, results, err := evaluateWorkflowFileDraft(doc, opts, root)
	if err != nil {
		return nil, false, err
	}
	parents := make(map[workflow.TransitionGroupID]workflow.ModelKey, len(def.TransitionGroups))
	for _, g := range def.TransitionGroups {
		parents[g.ID] = workflow.ModelKey(g.TransitionID)
	}
	branches := make(map[workflow.EdgeID]workflow.BranchKey, len(def.Edges))
	for _, e := range def.Edges {
		branches[e.ID] = workflow.BranchKey{Transition: parents[e.TransitionGroupID], Branch: e.Key}
	}
	for _, issue := range results[workflow.ValidationContextDraft].BlockingErrors() {
		if issue.Code != workflow.CodeInvalidParameter || issue.EdgeID == nil || issue.ParameterIndex == nil ||
			!edit.PreservedInvalidKey(branches[*issue.EdgeID], *issue.ParameterIndex) {
			return results, false, nil
		}
	}
	return results, true, nil
}

func evaluateWorkflowFileDraft(doc f.Definition, opts workflow.ValidationOptions, root *string) (workflow.Definition, map[workflow.ValidationContext]workflow.ValidationResult, error) {
	def, _, err := resolveFileGraph(doc, workflow.Definition{}, workflow.KeyPairs{})
	if err != nil {
		return def, nil, err
	}
	return def, evaluateWorkflowGraph(def, opts, root), nil
}

func resolveFileGraph(doc f.Definition, applied workflow.Definition, r workflow.KeyPairs) (workflow.Definition, workflow.KeyPairs, error) {
	d := workflow.Definition{ID: doc.ID, DisplayName: doc.Name, ExecutionTargetPolicy: doc.ExecutionTargetPolicy.Effective()}
	var old workflow.GraphKeys
	var oldGroups, oldNodes, oldTransitions []fileIdentity[workflow.ModelKey]
	var oldBranches []fileIdentity[workflow.BranchKey]
	parents := map[workflow.TransitionGroupID]workflow.ModelKey{}
	for _, v := range applied.NodeGroups {
		old.Groups = append(old.Groups, v.Key)
		oldGroups = append(oldGroups, fileIdentity[workflow.ModelKey]{v.Key, v.ID})
	}
	for _, v := range applied.Nodes {
		k := workflow.NodeKey(v)
		old.Nodes = append(old.Nodes, k)
		oldNodes = append(oldNodes, fileIdentity[workflow.ModelKey]{k, string(workflow.NodeIDOf(v))})
	}
	for _, v := range applied.TransitionGroups {
		k := workflow.ModelKey(v.TransitionID)
		parents[v.ID] = k
		old.Transitions = append(old.Transitions, k)
		oldTransitions = append(oldTransitions, fileIdentity[workflow.ModelKey]{k, string(v.ID)})
	}
	for _, v := range applied.Edges {
		k := workflow.BranchKey{Transition: parents[v.TransitionGroupID], Branch: v.Key}
		old.Branches = append(old.Branches, k)
		oldBranches = append(oldBranches, fileIdentity[workflow.BranchKey]{k, string(v.ID)})
	}
	match, err := workflow.BindGraphKeys(old, doc.GraphKeys(), r, true)
	if err != nil {
		return d, workflow.KeyPairs{}, err
	}
	pairs := match.Retained
	groups, gids := fileOrder(oldGroups, pairs.Groups, match.Added.Groups, cmp.Compare[workflow.ModelKey])
	nodes, nids := fileOrder(oldNodes, pairs.Nodes, match.Added.Nodes, cmp.Compare[workflow.ModelKey])
	transitions, tids := fileOrder(oldTransitions, pairs.Transitions, match.Added.Transitions, cmp.Compare[workflow.ModelKey])
	edges, eids := fileOrder(oldBranches, pairs.Branches, match.Added.Branches, func(a, b workflow.BranchKey) int {
		return cmp.Or(cmp.Compare(a.Transition, b.Transition), cmp.Compare(a.Branch, b.Branch))
	})
	for _, item := range groups {
		d.NodeGroups = append(d.NodeGroups, workflow.NodeGroup{WorkflowID: d.ID, ID: item.id, Key: item.key, DisplayName: doc.Groups[f.Key(item.key)].Name})
	}
	for _, item := range nodes {
		n := doc.Nodes[f.Key(item.key)]
		identity := workflow.NodeIdentity{WorkflowID: d.ID, ID: workflow.NodeID(item.id), Key: workflow.ModelKey(item.key), DisplayName: fileText(n.Name)}
		settings := workflow.AuthoredNodeSettings{Assignee: n.Assignee, CompletionMode: n.CompletionMode, ScriptPath: n.ScriptPath, HasJoinInputs: len(n.JoinInputProviders) > 0}
		if issues := settings.Validate(identity, n.Kind); len(issues) > 0 {
			return d, pairs, WorkflowValidationError{Diagnostics: issues}
		}
		if n.Group != nil {
			id, ok := gids[workflow.ModelKey(*n.Group)]
			if !ok {
				return d, pairs, FileGraphIssue{Reason: FileUnknownGroup, Node: &item.key, ReferencedKey: new(workflow.ModelKey(*n.Group))}
			}
			identity.GroupID = &id
		}
		fields := workflow.NodeFields{SubagentRole: fileText(n.Assignee), CompletionMode: fileText(n.CompletionMode)}
		if n.ScriptPath != nil {
			fields.ScriptPath, _ = workflow.PresentScriptPath(*n.ScriptPath)
		}
		for _, p := range n.JoinInputProviders {
			id, ok := eids[workflow.BranchKey{Transition: workflow.ModelKey(p.Provider.Transition), Branch: workflow.ModelKey(p.Provider.Branch)}]
			if !ok {
				return d, pairs, FileGraphIssue{Reason: FileUnknownJoinProvider, Node: &item.key, Input: &p.InputName, Provider: &workflow.BranchKey{Transition: workflow.ModelKey(p.Provider.Transition), Branch: workflow.ModelKey(p.Provider.Branch)}}
			}
			fields.JoinInputProviders = append(fields.JoinInputProviders, workflow.JoinInputProvider{InputName: p.InputName, ProviderEdgeID: workflow.EdgeID(id)})
		}
		node, err := workflow.NewNode(identity, n.Kind, fields)
		if err != nil {
			return d, pairs, FileGraphIssue{Reason: FileInvalidNodeKind, Node: &item.key, Kind: &n.Kind}
		}
		d.Nodes = append(d.Nodes, node)
	}
	for _, item := range transitions {
		t := doc.Transitions[f.Key(item.key)]
		src, ok := nids[workflow.ModelKey(t.Source)]
		if !ok {
			return d, pairs, FileGraphIssue{Reason: FileUnknownSource, Transition: &item.key, ReferencedKey: new(workflow.ModelKey(t.Source))}
		}
		d.TransitionGroups = append(d.TransitionGroups, workflow.TransitionGroup{WorkflowID: d.ID, ID: workflow.TransitionGroupID(item.id), TransitionID: workflow.TransitionID(item.key), SourceNodeID: workflow.NodeID(src), DisplayName: fileText(t.Name), Description: fileText(t.Description)})
	}
	for _, item := range edges {
		b := doc.Transitions[f.Key(item.key.Transition)].Branches[f.Key(item.key.Branch)].Effective()
		target, ok := nids[workflow.ModelKey(b.Target)]
		if !ok {
			return d, pairs, FileGraphIssue{Reason: FileUnknownTarget, Branch: &item.key, ReferencedKey: new(workflow.ModelKey(b.Target))}
		}
		e := workflow.Edge{WorkflowID: d.ID, ID: workflow.EdgeID(item.id), Key: workflow.ModelKey(item.key.Branch), TransitionGroupID: workflow.TransitionGroupID(tids[item.key.Transition]), TargetNodeID: workflow.NodeID(target), RequiresApproval: b.RequiresApproval, AssigneeSelection: b.AssigneeSelection.Assignee(), ThinkingSelection: b.ThinkingSelection.Thinking(), ContextMode: b.ContextMode}
		for _, p := range b.Parameters {
			e.Parameters = append(e.Parameters, workflow.Parameter{Key: fileText(p.Key), Description: p.Description, Purpose: p.Purpose})
		}
		if b.ContextSource != nil {
			e.ContextSource = workflow.ContextSource{Kind: b.ContextSource.Kind, NodeKey: workflow.ModelKey(fileText(b.ContextSource.NodeKey))}
		}
		e.PromptTemplate, err = b.PromptText()
		if err != nil {
			return d, pairs, err
		}
		d.Edges = append(d.Edges, e)
	}
	for a, b := range pairs.Transitions {
		if a == b {
			delete(pairs.Transitions, a)
		}
	}
	for a, b := range pairs.Branches {
		if a.Branch == b.Branch {
			delete(pairs.Branches, a)
		}
	}
	return d, pairs, nil
}
