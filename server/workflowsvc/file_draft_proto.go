package workflowsvc

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"

	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

func fileMap[K, L comparable, V, W any](in map[K]V, key func(K) L, value func(V) W) map[L]W {
	out := make(map[L]W, len(in))
	for k, v := range in {
		out[key(k)] = value(v)
	}
	return out
}

func fileList[V, W any](in []V, convert func(V) W) []W {
	out := make([]W, len(in))
	for i, v := range in {
		out[i] = convert(v)
	}
	return out
}

func fileKey(value string) workflowfile.Key { return workflowfile.Key(value) }

func fileBranchKey(transition, branch string) *pb.FileBranchKey {
	return &pb.FileBranchKey{Transition: transition, Branch: branch}
}

func fileBranchRef(key *pb.FileBranchKey) workflowfile.BranchRef {
	return workflowfile.BranchRef{Transition: workflowfile.Key(key.GetTransition()), Branch: workflowfile.Key(key.GetBranch())}
}

func fileBase(data []byte) *pb.FileDraftBase {
	hash := sha256.Sum256(data)
	return &pb.FileDraftBase{AuthoredBytes: data, Fingerprint: hash[:]}
}

func fileDraft(def workflowfile.Definition) *pb.FileDraft {
	out := &pb.FileDraft{WorkflowId: def.ID.String(), Name: def.Name, Description: def.Description}
	if p := def.ExecutionTargetPolicy; p != nil {
		out.ExecutionTarget = &pb.FileDraft_ExecutionTarget{Mode: string(p.Mode), CustomRef: p.CustomRef}
	}
	out.Groups = make(map[string]*pb.FileDraft_Group, len(def.Groups))
	for key, group := range def.Groups {
		out.Groups[string(key)] = &pb.FileDraft_Group{Name: group.Name, OriginalKey: new(string(key))}
	}
	out.Nodes = make(map[string]*pb.FileDraft_Node, len(def.Nodes))
	for key, v := range def.Nodes {
		out.Nodes[string(key)] = &pb.FileDraft_Node{Kind: string(v.Kind), Name: v.Name, Group: (*string)(v.Group), OriginalKey: new(string(key)),
			SubagentRole: v.Assignee, CompletionMode: v.CompletionMode, ScriptPath: v.ScriptPath,
			JoinInputs: fileList(v.JoinInputProviders, func(p workflowfile.JoinProvider) *pb.FileDraft_JoinInput {
				return &pb.FileDraft_JoinInput{InputName: p.InputName, Provider: fileBranchKey(string(p.Provider.Transition), string(p.Provider.Branch))}
			})}
	}
	out.Transitions = make(map[string]*pb.FileDraft_Transition, len(def.Transitions))
	for key, transition := range def.Transitions {
		t := &pb.FileDraft_Transition{Source: string(transition.Source), Name: transition.Name, Description: transition.Description, OriginalKey: new(string(key)), Branches: make(map[string]*pb.FileDraft_Branch, len(transition.Branches))}
		for branch, v := range transition.Branches {
			b := &pb.FileDraft_Branch{Target: string(v.Target), AssigneeSelection: string(v.AssigneeSelection), ThinkingSelection: string(v.ThinkingSelection), OriginalKey: fileBranchKey(string(key), string(branch)),
				ContextMode: string(v.ContextMode), RequiresApproval: v.RequiresApproval,
				Parameters: fileList(v.Parameters, func(p workflowfile.Parameter) *pb.FileDraft_Parameter {
					return &pb.FileDraft_Parameter{Key: p.Key, Description: p.Description, Purpose: string(p.Purpose)}
				})}
			if v.ContextSource != nil {
				b.ContextSource = &pb.FileDraft_Context{Kind: string(v.ContextSource.Kind), NodeKey: (*string)(v.ContextSource.NodeKey)}
			}
			if v.Prompt != nil {
				b.PromptText = new(v.Prompt.Text)
			}
			t.Branches[string(branch)] = b
		}
		out.Transitions[string(key)] = t
	}
	return out
}

func fileDefinition(in *pb.FileDraft, id runtimeids.WorkflowID) workflowfile.Definition {
	out := workflowfile.Definition{ID: id, SchemaVersion: workflowfile.SchemaVersion, Name: in.Name, Description: in.Description}
	if p := in.ExecutionTarget; p != nil {
		out.ExecutionTargetPolicy = &workflowfile.ExecutionTarget{Mode: workflowcontract.ExecutionTargetMode(p.Mode), CustomRef: p.CustomRef}
	}
	out.Groups = fileMap(in.Groups, fileKey, func(v *pb.FileDraft_Group) workflowfile.Group { return workflowfile.Group{Name: v.Name} })
	out.Nodes = fileMap(in.Nodes, fileKey, func(v *pb.FileDraft_Node) workflowfile.Node {
		return workflowfile.Node{Kind: workflow.NodeKind(v.Kind), Name: v.Name, Group: (*workflowfile.Key)(v.Group),
			Assignee: v.SubagentRole, CompletionMode: v.CompletionMode, ScriptPath: v.ScriptPath,
			JoinInputProviders: fileList(v.JoinInputs, func(p *pb.FileDraft_JoinInput) workflowfile.JoinProvider {
				return workflowfile.JoinProvider{InputName: p.GetInputName(), Provider: fileBranchRef(p.GetProvider())}
			})}
	})
	out.Transitions = make(workflowfile.Keyed[workflowfile.Transition], len(in.Transitions))
	for key, transition := range in.Transitions {
		t := workflowfile.Transition{Source: workflowfile.Key(transition.Source), Name: transition.Name, Description: transition.Description, Branches: make(workflowfile.Keyed[workflowfile.Branch], len(transition.Branches))}
		for key, v := range transition.Branches {
			b := workflowfile.Branch{Target: workflowfile.Key(v.Target), AssigneeSelection: workflowfile.Selection(v.AssigneeSelection),
				ThinkingSelection: workflowfile.Selection(v.ThinkingSelection), ContextMode: workflow.ContextMode(v.ContextMode), RequiresApproval: v.RequiresApproval,
				Parameters: fileList(v.Parameters, func(p *pb.FileDraft_Parameter) workflowfile.Parameter {
					return workflowfile.Parameter{Key: p.Key, Description: p.Description, Purpose: workflow.ParameterPurpose(p.Purpose)}
				})}
			if c := v.ContextSource; c != nil {
				b.ContextSource = &workflowfile.ContextSource{Kind: workflow.ContextSourceKind(c.Kind), NodeKey: (*workflowfile.Key)(c.NodeKey)}
			}
			if v.PromptText != nil {
				b.Prompt = &workflowfile.InlinePrompt{Text: *v.PromptText}
			}
			t.Branches[workflowfile.Key(key)] = b
		}
		out.Transitions[workflowfile.Key(key)] = t
	}
	return out
}

type fileEdit struct {
	base  *workflowfile.Document
	next  workflowfile.Definition
	edits workflowfile.Renames
}

func prepareFileEdit(in *pb.FileDraftEdit) (draft fileEdit, err error) {
	base := in.GetBase()
	if !bytes.Equal(fileBase(base.GetAuthoredBytes()).Fingerprint, base.GetFingerprint()) {
		return draft, errors.New("Workflow Draft base fingerprint does not match its bytes")
	}
	draft.base, err = workflowfile.Decode(base.AuthoredBytes)
	if err != nil {
		return draft, err
	}
	if draft.base.ID.String() != in.GetDraft().GetWorkflowId() {
		return draft, errors.New("Workflow Draft UUID does not match its base")
	}
	draft.edits, err = fileDraftRenames(draft.base.Definition, in.Draft)
	if err != nil {
		return draft, err
	}
	draft.next = fileDefinition(in.Draft, draft.base.ID)
	e := in.GetEdits()
	asInt := func(n uint32) int { return int(n) }
	draft.edits.ParameterLists = fileList(e.GetParameterLists(), func(v *pb.FileDraftEdits_ParameterList) workflowfile.ParameterListEdit {
		return workflowfile.ParameterListEdit{Original: workflow.BranchKey{Transition: workflow.ModelKey(v.Original.GetTransition()), Branch: workflow.ModelKey(v.Original.GetBranch())}, Positions: fileMap(v.Positions, asInt, asInt)}
	})
	draft.edits.JoinLists = fileList(e.GetJoinLists(), func(v *pb.FileDraftEdits_JoinList) workflowfile.JoinListEdit {
		return workflowfile.JoinListEdit{Original: workflow.ModelKey(v.Original), Positions: fileMap(v.Positions, asInt, asInt)}
	})
	return draft, nil
}

func fileDraftRenames(base workflowfile.Definition, draft *pb.FileDraft) (r workflowfile.Renames, err error) {
	r.Groups, err = draftKeyRenames("Group", base.Groups, draft.Groups, func(v *pb.FileDraft_Group) *string { return v.OriginalKey })
	if err != nil {
		return r, err
	}
	r.Nodes, err = draftKeyRenames("Node", base.Nodes, draft.Nodes, func(v *pb.FileDraft_Node) *string { return v.OriginalKey })
	if err != nil {
		return r, err
	}
	r.Transitions, err = draftKeyRenames("Transition", base.Transitions, draft.Transitions, func(v *pb.FileDraft_Transition) *string { return v.OriginalKey })
	if err != nil {
		return r, err
	}
	r.Branches = make(map[workflowfile.BranchRef]workflowfile.BranchRef)
	for key, transition := range draft.Transitions {
		for branch, value := range transition.Branches {
			if value.OriginalKey == nil {
				continue
			}
			from := fileBranchRef(value.OriginalKey)
			if _, ok := base.Transitions[from.Transition].Branches[from.Branch]; !ok {
				return r, fmt.Errorf("unknown original Workflow Branch key %q in Transition %q", from.Branch, from.Transition)
			}
			if transition.OriginalKey == nil || workflowfile.Key(*transition.OriginalKey) != from.Transition {
				return r, fmt.Errorf("original Workflow Branch %q from Transition %q cannot belong to Transition %q", from.Branch, from.Transition, key)
			}
			to := workflowfile.BranchRef{Transition: fileKey(key), Branch: fileKey(branch)}
			if err := claimDraftKey("Branch", r.Branches, from, to); err != nil {
				return r, err
			}
		}
	}
	// Key matching already follows retained Branches to the renamed Transition.
	maps.DeleteFunc(r.Branches, func(from, to workflowfile.BranchRef) bool { return from.Branch == to.Branch })
	return r, nil
}

func draftKeyRenames[B, V any](kind string, base workflowfile.Keyed[B], draft map[string]V, original func(V) *string) (map[workflowfile.Key]workflowfile.Key, error) {
	pairs := make(map[workflowfile.Key]workflowfile.Key)
	for key, value := range draft {
		origin := original(value)
		if origin == nil {
			continue
		}
		from := fileKey(*origin)
		if _, ok := base[from]; !ok {
			return nil, fmt.Errorf("unknown original Workflow %s key %q", kind, from)
		}
		if err := claimDraftKey(kind, pairs, from, fileKey(key)); err != nil {
			return nil, err
		}
	}
	maps.DeleteFunc(pairs, func(from, to workflowfile.Key) bool { return from == to })
	return pairs, nil
}

// Even an unchanged key claims its original until all claims are validated.
func claimDraftKey[K comparable](kind string, pairs map[K]K, from, to K) error {
	if _, exists := pairs[from]; exists {
		return fmt.Errorf("duplicate original Workflow %s key %v", kind, from)
	}
	pairs[from] = to
	return nil
}

func workflowFileConfirmation(v *pb.GraphSaveConfirmation) *workflowstore.GraphImpactCounts {
	if v == nil {
		return nil
	}
	return &workflowstore.GraphImpactCounts{RemovedNodeGroupCount: v.ExpectedRemovedNodeGroupCount, RemovedNodeCount: v.ExpectedRemovedNodeCount,
		RemovedTransitionGroupCount: v.ExpectedRemovedTransitionGroupCount, RemovedEdgeCount: v.ExpectedRemovedEdgeCount,
		NodeTaskReferenceCount: v.ExpectedNodeTaskReferenceCount, EdgeTaskReferenceCount: v.ExpectedEdgeTaskReferenceCount}
}
