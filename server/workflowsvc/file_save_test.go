package workflowsvc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"core/server/chatcontext"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/runtimeids"
)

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
      next: {to: work}
  finish:
    from: work
    name: Finish
    branches:
      next:
        to: end
        parameters: [{key: null, description: existing}, {description: removed}]
`, runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	opened, err := s.OpenWorkflowFile(ctx, path, &binding.WorkspaceID, settings)
	if err != nil || opened.Document == nil {
		t.Fatalf("Open: %+v %v", opened, err)
	}
	draft := opened.Document.Definition
	transition := draft.Transitions["finish"]
	branch := transition.Branches["next"]
	branch.Parameters = []workflowfile.Parameter{{Description: "new invalid row"}}
	transition.Branches["next"] = branch
	ref := workflowfile.BranchRef{Transition: "finish", Branch: "next"}
	req := WorkflowFileSaveRequest{Path: path, WorkspaceID: &binding.WorkspaceID, Base: *opened.Base, Definition: draft,
		Edits: workflowfile.Renames{ParameterLists: []workflowfile.ParameterListEdit{{Original: ref, Edited: ref}}}}
	got, err := s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || got.Outcome != FileSaveInvalidDraft {
		t.Fatalf("new invalid key: %+v %v", got, err)
	}
	unchanged, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(unchanged, raw) {
		t.Fatalf("new invalid key rewrote the file: %v", err)
	}
	branch.Parameters[0].Description = ""
	transition.Branches["next"] = branch
	req.Edits.ParameterLists[0].Positions = map[int]int{0: 0}
	got, err = s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || got.Outcome != FileSaveInvalidDraft {
		t.Fatalf("retained invalid key with a new description error: %+v %v", got, err)
	}
	branch.Parameters[0].Description = "edited existing row"
	transition.Branches["next"] = branch
	got, err = s.SaveWorkflowFile(ctx, req, settings)
	if err != nil || got.Outcome != FileSavedNotApplied || got.Apply == nil || got.Apply.Outcome != workflowstore.FileBlocked {
		t.Fatalf("existing invalid key: %+v %v", got, err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := workflowfile.Decode(saved)
	if err != nil || doc.Revision != 2 || doc.Transitions["finish"].Branches["next"].Parameters[0].Description != "edited existing row" {
		t.Fatalf("saved file: %+v %v", doc, err)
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
	if r, err := s.ApplyWorkflowFile(ctx, path, &binding.WorkspaceID, settings, nil, nil); err != nil || r.Outcome != workflowstore.FileApplied {
		t.Fatalf("initial Apply: %+v %v", r, err)
	}
	opened, err := s.OpenWorkflowFile(ctx, path, &binding.WorkspaceID, settings)
	if err != nil || opened.Document == nil {
		t.Fatalf("Open: %+v %v", opened, err)
	}
	noop, err := s.SaveWorkflowFile(ctx, WorkflowFileSaveRequest{
		Path: path, WorkspaceID: &binding.WorkspaceID, Base: *opened.Base, Definition: opened.Document.Definition,
	}, settings)
	if err != nil || noop.Outcome != FileSaved || noop.Saved == nil || noop.Saved.Changed ||
		noop.Saved.Revision != 3 || !bytes.Equal(noop.Saved.Base.Bytes, raw) ||
		noop.Apply == nil || noop.Apply.Outcome != workflowstore.FileAlreadyApplied {
		t.Fatalf("no-op Save and Apply: %+v %v", noop, err)
	}
	draft := opened.Document.Definition
	draft.Name = "Changed"
	result, err := s.SaveWorkflowFile(ctx, WorkflowFileSaveRequest{
		Path: path, WorkspaceID: &binding.WorkspaceID, Base: *opened.Base, Definition: draft,
		Edits: workflowfile.Renames{Fields: []workflowfile.FieldEdit{{Field: "name", Value: draft.Name}}},
	}, settings)
	if err != nil || result.Outcome != FileSaved || result.Saved == nil || result.Saved.Revision != 4 ||
		result.Apply == nil || result.Apply.Outcome != workflowstore.FileApplied {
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
