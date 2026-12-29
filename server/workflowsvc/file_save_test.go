package workflowsvc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"core/server/chatcontext"
	"core/server/workflowfile"
	"core/shared/config"
	"core/shared/protoapi"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func TestWorkflowFileRepairReportsAuthoredNodeFields(t *testing.T) {
	ctx, s, binding, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(binding.CanonicalRoot, "node-fields.kwf")
	raw := fmt.Appendf(nil, `schema_version: 1
revision: 1
id: %s
name: Repair
nodes:
  work: {kind: agent, script_path: run.sh, completion_mode: invalid}
`, runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	selection := &pb.FileSelection{Path: path}
	target := isolatedTarget(selection)
	check := func(candidate *pb.FileCandidateDiagnostic, err error) {
		t.Helper()
		type diagnostic struct {
			node, field string
			code        pb.FileAuthoredNodeIssueCode
		}
		inapplicable := pb.FileAuthoredNodeIssueCode_FILE_AUTHORED_NODE_ISSUE_CODE_INAPPLICABLE_FIELD
		missing := map[diagnostic]struct{}{
			{"work", "script_path", inapplicable}: {},
			{"work", "completion_mode", pb.FileAuthoredNodeIssueCode_FILE_AUTHORED_NODE_ISSUE_CODE_UNSUPPORTED_COMPLETION_MODE}: {},
		}
		if err != nil || candidate.GetAuthoredNodes() == nil {
			t.Fatalf("expected authored-node diagnostics: %+v, %v", candidate, err)
		}
		if err := protoapi.Validate(candidate); err != nil {
			t.Fatal(err)
		}
		for _, issue := range candidate.GetAuthoredNodes().Issues {
			key := diagnostic{issue.Node, issue.FieldName, issue.Code}
			if _, present := missing[key]; !present {
				t.Fatalf("unexpected validation issue: %+v", issue)
			}
			if issue.GetNodeKind() != "agent" || (issue.FieldName == "completion_mode" && issue.GetCompletionMode() != "invalid") {
				t.Fatalf("missing authored kind or completion mode: %+v", issue)
			}
			delete(missing, key)
		}
		if len(missing) != 0 {
			t.Fatalf("missing authored-node diagnostics: %+v", missing)
		}
	}
	opened, err := s.OpenWorkflowFile(ctx, target, settings)
	check(opened.GetCandidateDiagnostic(), err)
	saved, err := s.SaveWorkflowFile(ctx, &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}, settings)
	check(saved.GetCandidateDiagnostic(), err)
	if saved.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT {
		t.Fatal(saved)
	}
	applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: target}, settings)
	if err != nil || applied.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_BLOCKED ||
		len(applied.GetApply().GetCandidateDiagnostics()) != 1 {
		t.Fatal(applied, err)
	}
	check(applied.Apply.CandidateDiagnostics[0], err)
}

func TestWorkflowFileRepairReportsUnknownSource(t *testing.T) {
	ctx, s, binding, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(binding.CanonicalRoot, "unknown.kwf")
	raw := fmt.Appendf(nil, "schema_version: 1\nrevision: 1\nid: %s\nname: Repair\nnodes: {start: {kind: start}}\ntransitions: {begin: {from: missing}}\n", runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	selection := &pb.FileSelection{Path: path}
	target := isolatedTarget(selection)
	check := func(issue *pb.FileCandidateDiagnostic, err error) {
		t.Helper()
		graph := issue.GetGraph()
		if err != nil || graph.GetReason() != pb.FileGraphIssueReason_FILE_GRAPH_ISSUE_REASON_UNKNOWN_SOURCE ||
			graph.GetTransition() != "begin" || graph.GetReferencedKey() != "missing" {
			t.Fatal(issue, err)
		}
		if err := protoapi.Validate(issue); err != nil {
			t.Fatal(err)
		}
	}
	opened, err := s.OpenWorkflowFile(ctx, target, settings)
	check(opened.GetCandidateDiagnostic(), err)
	saved, err := s.SaveWorkflowFile(ctx, &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}, settings)
	check(saved.GetCandidateDiagnostic(), err)
	applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: target}, settings)
	if err != nil || len(applied.GetApply().GetCandidateDiagnostics()) != 1 {
		t.Fatal(applied, err)
	}
	check(applied.Apply.CandidateDiagnostics[0], err)
}

func TestSaveWorkflowFilePreservesExistingInvalidKeysAndRejectsNewOnes(t *testing.T) {
	ctx, s, binding, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(binding.CanonicalRoot, "repair.kwf")
	raw := fmt.Appendf(nil, `schema_version: 1
revision: 1
id: %s
name: Original
nodes:
  start: {kind: start}
  work: {kind: agent, subagent_role: coder}
  end: {kind: terminal}
transitions:
  begin:
    from: start
    name: Begin
    branches:
      next: {to: work, prompt: {text: &shared original}}
  finish:
    from: work
    name: *shared
    branches:
      next:
        to: end
        parameters: [null, {description: existing}, {description: removed}]
`, runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	selection := &pb.FileSelection{Path: path, WorkspaceId: &binding.WorkspaceID}
	opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
	if err != nil || opened.GetEdit() == nil {
		t.Fatalf("Open: %+v %v", opened, err)
	}
	draft := opened.Edit.Draft
	transition := draft.Transitions["finish"]
	branch := transition.Branches["next"]
	branch.Parameters = []*pb.FileDraft_Parameter{{Description: "new invalid row", Purpose: "ordinary"}}
	ref := &pb.FileBranchKey{Transition: "finish", Branch: "next"}
	req := &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}
	req.Edit.Edits = &pb.FileDraftEdits{ParameterLists: []*pb.FileDraftEdits_ParameterList{{Original: ref}}}
	got, err := s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || got.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT {
		t.Fatalf("new invalid key: %+v %v", got, err)
	}
	unchanged, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(unchanged, raw) {
		t.Fatalf("new invalid key rewrote the file: %v", err)
	}
	branch.Parameters[0].Description = ""
	req.Edit.Edits.ParameterLists[0].Positions = map[uint32]uint32{0: 0}
	got, err = s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || got.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT {
		t.Fatalf("retained invalid key with a new description error: %+v %v", got, err)
	}
	branch.Parameters[0].Description = "edited existing row"
	draft.Transitions["begin"].Branches["next"].PromptText = new("edited shared prompt")
	if err := protoapi.Validate(req); err != nil {
		t.Fatalf("wire contract rejected an editable missing Parameter key: %v", err)
	}
	got, err = s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || got.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED_NOT_APPLIED || got.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_BLOCKED {
		t.Fatalf("existing invalid key: %+v %v", got, err)
	}
	saved, err := os.ReadFile(path)
	if got.Saved.Draft.Transitions["finish"].GetName() != "edited shared prompt" {
		t.Fatal(got.Saved.Draft)
	}
	if err != nil {
		t.Fatal(err)
	}
	doc, err := workflowfile.Decode(saved)
	if err != nil || doc.Revision != 2 {
		t.Fatalf("saved file: %+v %v", doc, err)
	}
	parameter := doc.Transitions["finish"].Branches["next"].Parameters[0]
	if parameter.Key != nil || parameter.Description != "edited existing row" {
		t.Fatalf("saved Parameter: %+v", parameter)
	}
}

func TestSaveWorkflowFileWritesChangedRevisionThenApplies(t *testing.T) {
	ctx, s, binding, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(binding.CanonicalRoot, "flow.kwf")
	id := runtimeids.NewWorkflowID()
	raw := fmt.Appendf(nil, "schema_version: 1\nrevision: 3\nid: %s\nname: Original\nnodes:\n  start: {kind: start}\n", id)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	selection := &pb.FileSelection{Path: path, WorkspaceId: &binding.WorkspaceID}
	if r, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: isolatedTarget(selection)}, settings); err != nil || r.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatalf("initial Apply: %+v %v", r, err)
	}
	opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
	if err != nil || opened.GetEdit() == nil {
		t.Fatalf("Open: %+v %v", opened, err)
	}
	req := &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}
	nodes := req.Edit.Draft.Nodes
	nodes["intermediate"] = nodes["start"]
	delete(nodes, "start")
	nodes["start"] = nodes["intermediate"]
	delete(nodes, "intermediate")
	noop, err := s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || noop.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED || noop.Saved == nil || noop.Saved.Changed ||
		noop.Saved.Revision != 3 || !bytes.Equal(noop.Saved.Base.AuthoredBytes, raw) ||
		noop.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_ALREADY_APPLIED {
		t.Fatalf("no-op Save and Apply: %+v %v", noop, err)
	}
	req.Edit.Draft.Name = "Changed"
	result, err := s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || result.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED || result.Saved == nil || result.Saved.Revision != 4 ||
		result.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatalf("Save and Apply: %+v %v", result, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := workflowfile.Decode(got)
	if err != nil || doc.Name != "Changed" || doc.Revision != 4 {
		t.Fatalf("saved document: %+v %v", doc, err)
	}
	def, record, err := s.store.GetDefinition(ctx, id)
	if err != nil || record.Version != 4 || def.DisplayName != "Changed" {
		t.Fatalf("applied graph: %+v %+v %v", def, record, err)
	}
}

func TestSaveWorkflowFileOverwritesBrokenBodyAtNextRevision(t *testing.T) {
	ctx, s, binding, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(binding.CanonicalRoot, "overwrite.kwf")
	id := runtimeids.NewWorkflowID()
	raw := fmt.Appendf(nil, "schema_version: 1\nrevision: 3\nid: %s\nname: Original\nnodes: {start: {kind: start}}\n", id)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	selection := &pb.FileSelection{Path: path, WorkspaceId: &binding.WorkspaceID}
	opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
	if err != nil || opened.GetEdit() == nil {
		t.Fatalf("Open: %+v, %v", opened, err)
	}
	broken := fmt.Appendf(nil, "schema_version: 1\nrevision: 8\nid: %s\ntransitions: {t: {branches: {b: {prompt: {path: invalid}}}}}\n", id)
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}
	req := &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}
	conflict, err := s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || conflict.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT || conflict.Saved != nil {
		t.Fatalf("Save conflict: %+v, %v", conflict, err)
	}
	unsupported := fmt.Appendf(nil, "schema_version: 2\nrevision: 8\nid: %s\nnodes: {start: {kind: start}}\n", id)
	if err := os.WriteFile(path, unsupported, 0600); err != nil {
		t.Fatal(err)
	}
	for _, overwrite := range []bool{false, true} {
		req.Overwrite = overwrite
		kept, err := s.SaveWorkflowFile(ctx, req, settings)
		if err != nil || kept.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR ||
			kept.GetSource().GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNSUPPORTED || kept.GetSaved() != nil {
			t.Fatalf("unsupported source, overwrite=%t: %v, %v", overwrite, kept, err)
		}
		if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, unsupported) {
			t.Fatalf("unsupported source bytes: %q, %v", data, err)
		}
	}
	req.Overwrite = true
	replacement := fmt.Appendf(nil, "schema_version: 1\nrevision: invalid\nid: %s\nnodes: []\n", runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	kept, err := s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || kept.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR || kept.GetSource().GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT {
		t.Fatalf("replacement Save: %+v, %v", kept, err)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, replacement) {
		t.Fatalf("replacement contents: %q, %v", data, err)
	}
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}
	saved, err := s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || saved.Outcome != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED || saved.Saved == nil || saved.Saved.Revision != 9 {
		t.Fatalf("Overwrite: %+v, %v", saved, err)
	}
	doc, err := workflowfile.Decode(saved.Saved.Base.AuthoredBytes)
	if err != nil || doc.ID != id || doc.Name != "Original" {
		t.Fatalf("saved document: %+v, %v", doc, err)
	}
}
