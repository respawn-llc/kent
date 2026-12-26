package workflowsvc

import (
	"crypto/sha256"
	"errors"

	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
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

func fileString[T ~string](value T) string  { return string(value) }
func fileKey(value string) workflowfile.Key { return workflowfile.Key(value) }

func fileBranchKey(transition, branch string) *pb.FileBranchKey {
	return &pb.FileBranchKey{Transition: transition, Branch: branch}
}

func fileBranchRef(key *pb.FileBranchKey) workflowfile.BranchRef {
	return workflowfile.BranchRef{Transition: workflowfile.Key(key.GetTransition()), Branch: workflowfile.Key(key.GetBranch())}
}

func fileBase(base WorkflowFileBase) *pb.FileDraftBase {
	return &pb.FileDraftBase{AuthoredBytes: base.Bytes, Fingerprint: base.Fingerprint[:]}
}

func fileDraft(def workflowfile.Definition) (*pb.FileDraft, error) {
	out := &pb.FileDraft{WorkflowId: def.ID.String(), Name: def.Name, Description: def.Description}
	if p := def.ExecutionTargetPolicy; p != nil {
		out.ExecutionTarget = &pb.FileDraft_ExecutionTarget{Mode: string(p.Mode), CustomRef: p.CustomRef}
	}
	out.Groups = fileMap(def.Groups, fileString, func(v workflowfile.Group) *pb.FileDraft_Group { return &pb.FileDraft_Group{Name: v.Name} })
	out.Nodes = fileMap(def.Nodes, fileString, func(v workflowfile.Node) *pb.FileDraft_Node {
		return &pb.FileDraft_Node{Kind: string(v.Kind), Name: v.Name, Group: (*string)(v.Group),
			SubagentRole: v.Assignee, CompletionMode: v.CompletionMode, ScriptPath: v.ScriptPath,
			JoinInputs: fileList(v.JoinInputProviders, func(p workflowfile.JoinProvider) *pb.FileDraft_JoinInput {
				return &pb.FileDraft_JoinInput{InputName: p.InputName, Provider: fileBranchKey(string(p.Provider.Transition), string(p.Provider.Branch))}
			})}
	})
	out.Transitions = make(map[string]*pb.FileDraft_Transition, len(def.Transitions))
	for key, transition := range def.Transitions {
		t := &pb.FileDraft_Transition{Source: string(transition.Source), Name: transition.Name, Description: transition.Description, Branches: make(map[string]*pb.FileDraft_Branch, len(transition.Branches))}
		for key, v := range transition.Branches {
			b := &pb.FileDraft_Branch{Target: string(v.Target), AssigneeSelection: string(v.AssigneeSelection), ThinkingSelection: string(v.ThinkingSelection),
				ContextMode: string(v.ContextMode), RequiresApproval: v.RequiresApproval,
				Parameters: fileList(v.Parameters, func(p workflowfile.Parameter) *pb.FileDraft_Parameter {
					return &pb.FileDraft_Parameter{Key: p.Key, Description: p.Description, Purpose: string(p.Purpose)}
				})}
			if v.ContextSource != nil {
				b.ContextSource = &pb.FileDraft_Context{Kind: string(v.ContextSource.Kind), NodeKey: (*string)(v.ContextSource.NodeKey)}
			}
			if !v.Prompt.IsZero() {
				text, err := v.PromptText()
				if err != nil {
					return nil, err
				}
				b.PromptText = &text
			}
			t.Branches[string(key)] = b
		}
		out.Transitions[string(key)] = t
	}
	return out, nil
}

func fileDefinition(in *pb.FileDraft) (workflowfile.Definition, error) {
	id, err := runtimeids.WorkflowIDFromProto(in.GetWorkflowId())
	if err != nil {
		return workflowfile.Definition{}, err
	}
	out := workflowfile.Definition{ID: id, SchemaVersion: workflowfile.SchemaVersion, Name: in.Name, Description: in.Description}
	if p := in.ExecutionTarget; p != nil {
		out.ExecutionTargetPolicy = &workflowfile.ExecutionTarget{Mode: workflow.ExecutionTargetMode(p.Mode), CustomRef: p.CustomRef}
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
				if err := b.Prompt.Encode(map[string]string{"text": *v.PromptText}); err != nil {
					return workflowfile.Definition{}, err
				}
			}
			t.Branches[workflowfile.Key(key)] = b
		}
		out.Transitions[workflowfile.Key(key)] = t
	}
	return out, nil
}

func fileEdit(in *pb.FileDraftEdit) (WorkflowFileBase, workflowfile.Definition, workflowfile.Renames, error) {
	var base WorkflowFileBase
	var edits workflowfile.Renames
	if in == nil || len(in.GetBase().GetFingerprint()) != sha256.Size {
		return base, workflowfile.Definition{}, edits, errors.New("expected Workflow Draft base and fingerprint")
	}
	base = WorkflowFileBase{Bytes: in.Base.AuthoredBytes, Fingerprint: [sha256.Size]byte(in.Base.Fingerprint)}
	def, err := fileDefinition(in.Draft)
	if err != nil || in.Edits == nil {
		return base, def, edits, err
	}
	e := in.Edits
	edits = workflowfile.Renames{Nodes: fileMap(e.Nodes, fileKey, fileKey),
		Groups: fileMap(e.Groups, fileKey, fileKey), Transitions: fileMap(e.Transitions, fileKey, fileKey),
		Branches: make(map[workflowfile.BranchRef]workflowfile.BranchRef, len(e.Branches)),
		ParameterLists: fileList(e.ParameterLists, func(v *pb.FileDraftEdits_ParameterList) workflowfile.ParameterListEdit {
			asInt := func(n uint32) int { return int(n) }
			return workflowfile.ParameterListEdit{Original: fileBranchRef(v.Original), Edited: fileBranchRef(v.Edited), Positions: fileMap(v.Positions, asInt, asInt)}
		}),
		JoinInputs: fileList(e.JoinInputs, func(v *pb.FileDraftEdits_JoinInputs) workflowfile.JoinInputEdits {
			return workflowfile.JoinInputEdits{Original: workflowfile.Key(v.Original), Changes: fileList(v.Changes, func(c *pb.FileDraftEdits_JoinInputChange) workflowfile.JoinInputEdit {
				return workflowfile.JoinInputEdit{Position: int(c.Position), FieldEdit: fileFieldEdit(c.Field)}
			})}
		}), Fields: fileList(e.Fields, fileFieldEdit)}
	for _, rename := range e.Branches {
		from := fileBranchRef(rename.Original)
		if _, exists := edits.Branches[from]; exists {
			return base, def, edits, errors.New("duplicate Workflow Branch rename")
		}
		edits.Branches[from] = fileBranchRef(rename.Edited)
	}
	for _, edit := range edits.Fields {
		if len(edit.Parent) == 0 && (edit.Field == "id" || edit.Field == "revision" || edit.Field == "schema_version") {
			return base, def, edits, errors.New("Workflow Draft cannot edit its header")
		}
	}
	return base, def, edits, nil
}

func fileFieldEdit(v *pb.FileDraftEdits_Field) workflowfile.FieldEdit {
	return workflowfile.FieldEdit{Parent: v.GetParent(), Field: v.GetField(), Value: v.GetValue().AsInterface()}
}

func WorkflowFileSaveInput(v *pb.FileSaveRequest) (WorkflowFileSaveRequest, error) {
	base, draft, edits, err := fileEdit(v.GetEdit())
	path, workspace := WorkflowFileSelectionInput(v.GetSelection())
	return WorkflowFileSaveRequest{Path: path, WorkspaceID: workspace,
		Base: base, Definition: draft, Edits: edits, Overwrite: v.GetOverwrite(), Confirmation: workflowFileConfirmation(v.GetConfirmation())}, err
}

func WorkflowFileCopyInput(v *pb.FileCopyRequest) (WorkflowFileCopyRequest, error) {
	base, draft, edits, err := fileEdit(v.GetEdit())
	path, workspace := WorkflowFileSelectionInput(v.GetDestination())
	return WorkflowFileCopyRequest{Path: path, WorkspaceID: workspace, Base: base, Definition: draft, Edits: edits}, err
}

func WorkflowFileCreateInput(v *pb.FileCreateRequest) WorkflowFileCreateRequest {
	path, workspace := WorkflowFileSelectionInput(v.GetDestination())
	return WorkflowFileCreateRequest{Path: path, WorkspaceID: workspace, Name: v.GetName(), ProjectID: v.ProjectId}
}

// WorkflowFileSelectionInput supplies Open and source-status inputs.
func WorkflowFileSelectionInput(v *pb.FileSelection) (path string, workspaceID *string) {
	return v.Path, v.WorkspaceId
}

func WorkflowFileApplyInput(v *pb.FileApplyRequest) (path string, workspaceID *string, confirmation *workflowstore.WorkflowGraphSaveImpact) {
	path, workspaceID = WorkflowFileSelectionInput(v.GetSelection())
	return path, workspaceID, workflowFileConfirmation(v.GetConfirmation())
}

func WorkflowFileAttachInput(v *pb.FileAttachRequest) (projectID, path string, workspaceID *string) {
	path, workspaceID = WorkflowFileSelectionInput(v.GetSelection())
	return v.GetProjectId(), path, workspaceID
}

func WorkflowFileLocateInput(v *pb.FileLocateRequest) (runtimeids.WorkflowID, string, *string, error) {
	id, err := runtimeids.WorkflowIDFromProto(v.GetWorkflowId())
	path, workspaceID := WorkflowFileSelectionInput(v.GetSelection())
	return id, path, workspaceID, err
}

func workflowFileConfirmation(v *pb.GraphSaveConfirmation) *workflowstore.WorkflowGraphSaveImpact {
	if v == nil {
		return nil
	}
	return &workflowstore.WorkflowGraphSaveImpact{RemovedNodeGroupCount: v.ExpectedRemovedNodeGroupCount, RemovedNodeCount: v.ExpectedRemovedNodeCount,
		RemovedTransitionGroupCount: v.ExpectedRemovedTransitionGroupCount, RemovedEdgeCount: v.ExpectedRemovedEdgeCount,
		NodeTaskReferenceCount: v.ExpectedNodeTaskReferenceCount, EdgeTaskReferenceCount: v.ExpectedEdgeTaskReferenceCount}
}
