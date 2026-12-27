package workflowsvc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"google.golang.org/protobuf/proto"
)

func TestSaveWorkflowFileKeepsExactNoOpRenameEvidence(t *testing.T) {
	ctx, s, ws, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	id := runtimeids.NewWorkflowID()
	path := filepath.Join(ws.CanonicalRoot, "rename.kwf")
	selection := &pb.FileSelection{Path: path, WorkspaceId: &ws.WorkspaceID}
	authored := func(revision int, target string) []byte {
		return fmt.Appendf(nil, `schema_version: 1
revision: %d
id: %s
name: Exact rename
nodes:
  start: {kind: start}
  %s: {kind: terminal}
transitions:
  begin: {from: start, name: Begin, branches: {next: {to: %s}}}
`, revision, id, target, target)
	}
	if err := os.WriteFile(path, authored(1, "end"), 0600); err != nil {
		t.Fatal(err)
	}
	applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: selection}, settings)
	if err != nil || applied.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatal(applied, err)
	}
	before, _, err := s.store.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := s.OpenWorkflowFile(ctx, &pb.FileOpenRequest{Target: &pb.FileOpenRequest_Isolated{Isolated: selection}}, settings)
	if err != nil {
		t.Fatal(err)
	}
	edit := opened.Edit
	edit.Draft.Nodes["renamed"] = edit.Draft.Nodes["end"]
	delete(edit.Draft.Nodes, "end")
	edit.Draft.Transitions["begin"].Branches["next"].Target = "renamed"
	edit.Edits = &pb.FileDraftEdits{Nodes: map[string]string{"end": "renamed"}}
	exact := append(authored(2, "renamed"), '\n')
	if err := os.WriteFile(path, exact, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := s.SaveWorkflowFile(ctx, &pb.FileSaveRequest{Selection: selection, Edit: edit, Overwrite: true}, settings)
	if err != nil || result.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED || result.GetSaved().GetChanged() || result.GetSaved().GetRevision() != 2 ||
		!bytes.Equal(result.GetSaved().GetBase().GetAuthoredBytes(), exact) {
		t.Fatalf("no-op rename: %v, %v", result, err)
	}
	after, _, err := s.store.GetDefinition(ctx, id)
	if err != nil || taskNodeID(t, before, "end") != taskNodeID(t, after, "renamed") {
		t.Fatalf("rename lost the applied Node identity: %v", err)
	}
}

func taskNodeID(t *testing.T, d workflow.Definition, key string) workflow.NodeID {
	t.Helper()
	for _, node := range d.Nodes {
		if string(workflow.NodeKey(node)) == key {
			return workflow.NodeIDOf(node)
		}
	}
	t.Fatalf("missing Node %q", key)
	return ""
}

func TestSaveWorkflowFileValidatesSharedValuesBeforeInstalling(t *testing.T) {
	ctx, s, ws, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(ws.CanonicalRoot, "shared.kwf")
	selection := &pb.FileSelection{Path: path, WorkspaceId: &ws.WorkspaceID}
	raw := fmt.Appendf(nil, `schema_version: 1
revision: 1
id: %s
name: Shared
nodes: {start: {kind: start}, work: {kind: agent, subagent_role: coder}, done: {kind: terminal}}
transitions:
  begin:
    from: start
    name: Begin
    branches: {next: {to: work, parameters: [{key: &shared alpha, description: First}]}}
  finish:
    from: work
    name: Finish
    branches: {next: {to: done, parameters: [{key: *shared, description: Alias}, {key: beta, description: Second}]}}
`, runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	opened, err := s.OpenWorkflowFile(ctx, &pb.FileOpenRequest{Target: &pb.FileOpenRequest_Isolated{Isolated: selection}}, settings)
	if err != nil || opened.GetEdit() == nil {
		t.Fatal(opened, err)
	}
	opened.Edit.Draft.Transitions["begin"].Branches["next"].Parameters[0].Key = new("beta")
	got, err := s.SaveWorkflowFile(ctx, &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}, settings)
	duplicate := slices.ContainsFunc(got.GetValidationResults(), func(result *pb.ModeValidationResult) bool {
		return result.Mode == pb.ValidationMode_WORKFLOW_VALIDATION_MODE_DRAFT && slices.ContainsFunc(result.Result.Errors, func(issue *pb.WorkflowValidationError) bool {
			location := issue.GetFileLocation()
			return issue.Code == pb.ValidationErrorCode_VALIDATION_ERROR_CODE_DUPLICATE_PARAMETER && issue.BlocksContext && issue.EdgeId == nil &&
				location.GetTransition() == "finish" && location.GetBranch() == "next" &&
				location.ParameterIndex != nil && location.GetParameterIndex() == 1
		})
	})
	if err != nil || got.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_INVALID_DRAFT || !duplicate {
		t.Fatalf("a shared edit must validate every occurrence: %v, %v", got, err)
	}
	if onDisk, err := os.ReadFile(path); err != nil || !bytes.Equal(onDisk, raw) {
		t.Fatalf("invalid draft changed the file: %v", err)
	}
}

func TestSaveWorkflowFileCompetingSaves(t *testing.T) {
	ctx, s, ws, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	id := runtimeids.NewWorkflowID()
	path := filepath.Join(ws.CanonicalRoot, "competing.kwf")
	selection := &pb.FileSelection{Path: path, WorkspaceId: &ws.WorkspaceID}
	raw := fmt.Appendf(nil, "schema_version: 1\nrevision: &rev 1\nid: %s\nname: Initial\ndescription: *rev\nnodes: {start: {kind: start}}\n", id)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: selection}, settings)
	if err != nil || applied.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatal(applied, err)
	}
	opened, err := s.OpenWorkflowFile(ctx, &pb.FileOpenRequest{Target: &pb.FileOpenRequest_Isolated{Isolated: selection}}, settings)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result *pb.FileSaveResponse
		err    error
	}
	results, start := make(chan outcome, 2), make(chan struct{})
	for _, name := range []string{"First", "Second"} {
		edit := proto.CloneOf(opened.Edit)
		edit.Draft.Name = name
		go func() {
			<-start
			result, err := s.SaveWorkflowFile(ctx, &pb.FileSaveRequest{Selection: selection, Edit: edit}, settings)
			results <- outcome{result, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.result.GetOutcome() == pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT {
		first, second = second, first
	}
	saved := first.result
	if first.err != nil || second.err != nil || second.result.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT ||
		saved.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED || saved.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED ||
		saved.GetSource().GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MATCHING ||
		saved.Source.GetRevision() != 2 || saved.Source.GetAppliedRevision() != 2 || saved.GetSaved().GetRevision() != 2 {
		t.Fatalf("competing Saves: %v (%v), %v (%v)", first.result, first.err, second.result, second.err)
	}
	bytesOnDisk, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(bytesOnDisk, saved.GetSaved().GetBase().GetAuthoredBytes()) {
		t.Fatalf("saved file differs from response: %v", err)
	}
	doc, err := workflowfile.Decode(bytesOnDisk)
	if err != nil || doc.Description != "2" || doc.Revision != 2 {
		t.Fatalf("final revision and its aliased value: %v, %v", doc, err)
	}
	_, record, err := s.store.GetDefinition(ctx, id)
	if err != nil || record.Version != 2 || record.Name != doc.Name {
		t.Fatalf("applied definition: %v, %v", record, err)
	}
}
