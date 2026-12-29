package workflowsvc

import (
	"bytes"
	"errors"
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
	"sigs.k8s.io/kustomize/kyaml/yaml"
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

func TestSaveWorkflowFileRequiresValidParameterKeys(t *testing.T) {
	for _, tc := range []struct {
		name, authoredKey string
		want              *string
	}{
		{name: "omitted"},
		{name: "null", authoredKey: "key: null, "},
		{name: "empty", authoredKey: `key: "", `, want: new("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, s, binding, metadata := newWorkflowServiceTestContextWithMetadata(t)
			ownServiceTaskOperations(t, s)
			settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
			path := filepath.Join(binding.CanonicalRoot, "repair.kwf")
			destination := filepath.Join(binding.CanonicalRoot, "copy.kwf")
			id := runtimeids.NewWorkflowID()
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
        parameters: [null, {%sdescription: existing, x-note: keep}, {key: later, description: later}]
`, id, tc.authoredKey)
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			assertBytes := func(path string, want []byte) {
				t.Helper()
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("unexpected contents of %s: %q, %v", path, got, err)
				}
			}
			assertInvalidKey := func(results []*pb.FileValidationResult, index uint32) {
				t.Helper()
				for _, result := range results {
					for _, issue := range result.GetErrors() {
						if issue.GetDiagnostic().GetCode() == pb.ValidationErrorCode_VALIDATION_ERROR_CODE_INVALID_PARAMETER &&
							issue.GetLocation().GetTransition() == "finish" && issue.GetLocation().GetBranch() == "next" &&
							issue.ParameterIndex != nil && *issue.ParameterIndex == index {
							return
						}
					}
				}
				t.Errorf("missing invalid Parameter key diagnostic at row %d: %v", index, results)
			}
			selection := &pb.FileSelection{Path: path, WorkspaceId: &binding.WorkspaceID}
			target := isolatedTarget(selection)
			opened, err := s.OpenWorkflowFile(ctx, target, settings)
			if err != nil || opened.GetEdit() == nil || !bytes.Equal(opened.GetEdit().GetBase().GetAuthoredBytes(), raw) {
				t.Fatalf("Open: %v, %v", opened, err)
			}
			assertBytes(path, raw)
			assertInvalidKey(opened.GetValidationResults(), 0)
			draft := opened.Edit.Draft
			branch := draft.Transitions["finish"].Branches["next"]
			key := branch.Parameters[0].Key
			if (key == nil) != (tc.want == nil) || key != nil && *key != *tc.want {
				t.Fatalf("unexpected authored Parameter: %v", branch.Parameters[0])
			}
			draft.Transitions["begin"].Branches["next"].PromptText = new("edited shared prompt")
			req := &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}
			copyReq := &pb.FileCopyRequest{Destination: &pb.FileSelection{Path: destination}, Edit: opened.Edit}
			if err := protoapi.Validate(req); err != nil {
				t.Fatalf("wire contract rejected an editable Draft: %v", err)
			}
			copy, err := s.SaveWorkflowFileCopy(ctx, copyReq, settings)
			if err != nil || copy.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT || copy.GetSaved() != nil {
				t.Errorf("Save copy: %v, %v", copy, err)
			}
			assertInvalidKey(copy.GetValidationResults(), 0)
			if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("rejected copy created a file: %v", err)
			}
			saved, err := s.SaveWorkflowFile(ctx, req, settings)
			if err != nil || saved.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT || saved.GetSaved() != nil {
				t.Errorf("Save: %v, %v", saved, err)
			}
			assertInvalidKey(saved.GetValidationResults(), 0)
			assertBytes(path, raw)
			applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: target}, settings)
			if err != nil || applied.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_BLOCKED {
				t.Errorf("Apply: %v, %v", applied, err)
			}
			assertInvalidKey(applied.GetApply().GetValidationResults(), 0)
			if t.Failed() {
				return
			}
			branch.Parameters[0].Key = new("repaired")
			for _, operation := range []struct {
				path     string
				revision int64
				save     func() (*pb.FileSaveResponse, error)
			}{
				{destination, 1, func() (*pb.FileSaveResponse, error) { return s.SaveWorkflowFileCopy(ctx, copyReq, settings) }},
				{path, 2, func() (*pb.FileSaveResponse, error) { return s.SaveWorkflowFile(ctx, req, settings) }},
			} {
				got, err := operation.save()
				if err != nil || got.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED || got.GetSaved().GetRevision() != operation.revision {
					t.Fatalf("save repaired %s: %v, %v", operation.path, got, err)
				}
				data, err := os.ReadFile(operation.path)
				if err != nil {
					t.Fatal(err)
				}
				doc, err := workflowfile.Decode(data)
				if err != nil {
					t.Fatal(err)
				}
				finish := doc.Transitions["finish"]
				rows := finish.Branches["next"].Parameters
				if finish.Name == nil || *finish.Name != "edited shared prompt" || len(rows) != 2 ||
					rows[0].Key == nil || *rows[0].Key != "repaired" || rows[0].Description != "existing" ||
					rows[1].Key == nil || *rows[1].Key != "later" || rows[1].Description != "later" {
					t.Fatalf("repaired file: %s", data)
				}
				tree, err := yaml.Parse(string(data))
				if err != nil {
					t.Fatal(err)
				}
				note, err := tree.Pipe(yaml.Lookup("transitions", "finish", "branches", "next", "parameters", "1", "x-note"))
				if err != nil || yaml.GetValue(note) != "keep" {
					t.Fatalf("repaired file lost authored row content: %s, %v", data, err)
				}
			}
			if tc.name == "omitted" {
				reopened, err := s.OpenWorkflowFile(ctx, target, settings)
				if err != nil || reopened.GetEdit() == nil {
					t.Fatal(reopened, err)
				}
				req.Edit = reopened.Edit
				branch := req.Edit.Draft.Transitions["finish"].Branches["next"]
				branch.Parameters = append(branch.Parameters, &pb.FileDraft_Parameter{Description: "new invalid row", Purpose: "ordinary"})
				req.Edit.Edits = &pb.FileDraftEdits{ParameterLists: []*pb.FileDraftEdits_ParameterList{{
					Original:  &pb.FileBranchKey{Transition: "finish", Branch: "next"},
					Positions: map[uint32]uint32{0: 0, 1: 1},
				}}}
				got, err := s.SaveWorkflowFile(ctx, req, settings)
				if err != nil || got.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT {
					t.Fatalf("new invalid key: %v, %v", got, err)
				}
				assertInvalidKey(got.GetValidationResults(), 2)
				assertBytes(path, reopened.Edit.Base.AuthoredBytes)
			}
		})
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
