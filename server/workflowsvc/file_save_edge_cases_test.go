package workflowsvc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"google.golang.org/protobuf/proto"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestSaveWorkflowFileRejectsChangesDuringValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix named pipe")
	}
	for _, overwrite := range []bool{false, true} {
		t.Run(fmt.Sprint(overwrite), func(t *testing.T) {
			ctx, s, ws, store := newWorkflowServiceTestContextWithMetadata(t)
			ownServiceTaskOperations(t, s)
			path := filepath.Join(ws.CanonicalRoot, "external.kwf")
			selection := &pb.FileSelection{Path: path, WorkspaceId: &ws.WorkspaceID}
			id := runtimeids.NewWorkflowID()
			document := func(rev int, name string) []byte {
				return fmt.Appendf(nil, "schema_version: 1\nrevision: %d\nid: %s\nname: %s\nnodes: {start: {kind: start}}\n", rev, id, name)
			}
			if err := os.WriteFile(path, document(1, "Initial"), 0600); err != nil {
				t.Fatal(err)
			}
			settings := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, config.Load)
			opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
			if err != nil || opened.GetEdit() == nil {
				t.Fatal(opened, err)
			}
			if overwrite {
				if err := os.WriteFile(path, document(2, "Prior external edit"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Opening the pipe for writing confirms Save has reached settings
			// resolution and is waiting to read from it.
			fifo := filepath.Join(ws.CanonicalRoot, config.ConfigDirName, "config.toml")
			if err := os.MkdirAll(filepath.Dir(fifo), 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
				t.Fatalf("mkfifo: %s %v", out, err)
			}
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			writer := exec.CommandContext(ctx, "sh", "-c", `exec 3>"$1"; echo; read -r release`, "sh", fifo)
			release, err := writer.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			ready, err := writer.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); _ = writer.Wait() }()
			type outcome struct {
				result *pb.FileSaveResponse
				err    error
			}
			done := make(chan outcome, 1)
			opened.Edit.Draft.Name = "Local edit"
			req := &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit, Overwrite: overwrite}
			go func() {
				got, err := s.SaveWorkflowFile(ctx, req, settings)
				done <- outcome{got, err}
			}()
			if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
				t.Fatalf("Save did not reach settings: %v", err)
			}
			newer := document(5, "Latest external edit")
			if err := os.WriteFile(path, newer, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(fifo); err != nil {
				t.Fatal(err)
			}
			if err := release.Close(); err != nil {
				t.Fatal(err)
			}
			out := <-done
			got, err := out.result, out.err
			if err != nil || got.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_CONFLICT || got.GetSaved() != nil || got.GetApply() != nil || got.GetSource().GetRevision() != 5 {
				t.Fatalf("Save conflict: %v, %v", got, err)
			}
			if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, newer) {
				t.Fatalf("latest external bytes: %q, %v", data, err)
			}
		})
	}
}

func TestSaveWorkflowFileKeepsExactNoOpRenameEvidence(t *testing.T) {
	ctx, s, ws, metadata := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(metadata, "", config.LoadOptions{}, config.Load)
	id := runtimeids.NewWorkflowID()
	path := filepath.Join(ws.CanonicalRoot, "rename.kwf")
	selection := &pb.FileSelection{Path: path, WorkspaceId: &ws.WorkspaceID}
	authored := func(revision int, target, transition, branch string) []byte {
		return fmt.Appendf(nil, `schema_version: 1
revision: %d
id: %s
name: Exact rename
nodes:
  start: {kind: start}
  work: {kind: agent, subagent_role: coder}
  %s: {kind: terminal, x-note: old end}
  spare: {kind: terminal, x-note: spare}
transitions:
  begin: {from: start, name: Begin, branches: {next: {to: work, prompt: {text: Work}}}}
  %s: {from: work, name: Finish, branches: {%s: {to: %s, x-note: keep}}}
`, revision, id, target, transition, branch, target)
	}
	if err := os.WriteFile(path, authored(1, "end", "finish", "next"), 0600); err != nil {
		t.Fatal(err)
	}
	applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: isolatedTarget(selection)}, settings)
	if err != nil || applied.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatal(applied, err)
	}
	before, _, err := s.store.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{"", "spare"} {
		name := "replace"
		if from != "" {
			name = "rename onto deleted key"
		}
		t.Run(name, func(t *testing.T) {
			edit := proto.CloneOf(opened.Edit)
			delete(edit.Draft.Nodes, "end")
			if from == "" {
				edit.Draft.Nodes["end"] = &pb.FileDraft_Node{Kind: "terminal"}
			} else {
				edit.Draft.Nodes["end"] = edit.Draft.Nodes[from]
				delete(edit.Draft.Nodes, from)
			}
			dst := filepath.Join(ws.CanonicalRoot, fmt.Sprintf("copy-%s.kwf", name))
			copy, err := s.SaveWorkflowFileCopy(ctx, &pb.FileCopyRequest{Destination: &pb.FileSelection{Path: dst}, Edit: edit}, settings)
			if err != nil || copy.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED {
				t.Fatalf("Save copy: %v, %v", copy, err)
			}
			root, err := yaml.Parse(string(copy.GetSaved().GetBase().GetAuthoredBytes()))
			if err != nil {
				t.Fatal(err)
			}
			node, err := root.Pipe(yaml.Lookup("nodes", "end"))
			if err != nil || node.IsNil() {
				t.Fatal(node, err)
			}
			note := node.Field("x-note")
			if from == "" && note != nil || from != "" && (note == nil || yaml.GetValue(note.Value) != from) {
				t.Fatalf("unexpected YAML on replacement: %s", copy.GetSaved().GetBase().GetAuthoredBytes())
			}
		})
	}
	edit := opened.Edit
	edit.Draft.Nodes["intermediate"] = edit.Draft.Nodes["end"]
	delete(edit.Draft.Nodes, "end")
	edit.Draft.Nodes["renamed"] = edit.Draft.Nodes["intermediate"]
	delete(edit.Draft.Nodes, "intermediate")
	edit.Draft.Transitions["complete"] = edit.Draft.Transitions["finish"]
	delete(edit.Draft.Transitions, "finish")
	branches := edit.Draft.Transitions["complete"].Branches
	branches["approved"] = branches["next"]
	delete(branches, "next")
	branches["approved"].Target = "renamed"
	exact := append(authored(2, "renamed", "complete", "approved"), '\n')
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
	edgeID := func(def workflow.Definition, transition workflow.TransitionID, branch workflow.ModelKey) workflow.EdgeID {
		t.Helper()
		for _, tr := range def.TransitionGroups {
			if tr.TransitionID == transition {
				for _, e := range def.Edges {
					if e.TransitionGroupID == tr.ID && e.Key == branch {
						return e.ID
					}
				}
			}
		}
		t.Fatalf("missing Branch %s/%s", transition, branch)
		return ""
	}
	if edgeID(before, "finish", "next") != edgeID(after, "complete", "approved") ||
		edgeID(before, "begin", "next") != edgeID(after, "begin", "next") {
		t.Fatal("rename changed the applied identities of scoped Branches")
	}
	saved := result.GetSaved().GetDraft()
	if saved.Nodes["renamed"].GetOriginalKey() != "renamed" || saved.Transitions["complete"].GetOriginalKey() != "complete" ||
		!proto.Equal(saved.Transitions["complete"].Branches["approved"].GetOriginalKey(), &pb.FileBranchKey{Transition: "complete", Branch: "approved"}) {
		t.Fatalf("saved Draft has origins from a different base: %v", saved)
	}
	t.Run("apply rename onto deleted key", func(t *testing.T) {
		saved.Nodes["renamed"] = saved.Nodes["spare"]
		delete(saved.Nodes, "spare")
		got, err := s.SaveWorkflowFile(ctx, &pb.FileSaveRequest{
			Selection: selection,
			Edit:      &pb.FileDraftEdit{Draft: saved, Base: result.GetSaved().GetBase()},
			Confirmation: &pb.GraphSaveConfirmation{
				ExpectedRemovedNodeCount: 1,
			},
		}, settings)
		if err != nil || got.GetOutcome() != pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SAVED ||
			got.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
			t.Fatalf("Save and Apply: %v, %v", got, err)
		}
		applied, _, err := s.store.GetDefinition(ctx, id)
		if err != nil || taskNodeID(t, applied, "renamed") != taskNodeID(t, after, "spare") {
			t.Fatalf("Apply lost the moved Node's identity: %v", err)
		}
	})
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
	opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
	if err != nil || opened.GetEdit() == nil {
		t.Fatal(opened, err)
	}
	opened.Edit.Draft.Transitions["begin"].Branches["next"].Parameters[0].Key = new("beta")
	got, err := s.SaveWorkflowFile(ctx, &pb.FileSaveRequest{Selection: selection, Edit: opened.Edit}, settings)
	duplicate := slices.ContainsFunc(got.GetValidationResults(), func(result *pb.FileValidationResult) bool {
		return result.Mode == pb.ValidationMode_WORKFLOW_VALIDATION_MODE_DRAFT && slices.ContainsFunc(result.Errors, func(issue *pb.FileValidationResult_Issue) bool {
			location := issue.GetLocation()
			return issue.Diagnostic.Code == pb.ValidationErrorCode_VALIDATION_ERROR_CODE_DUPLICATE_PARAMETER && issue.Diagnostic.BlocksContext && issue.Diagnostic.EdgeId == nil &&
				location.GetTransition() == "finish" && location.GetBranch() == "next" &&
				issue.ParameterIndex != nil && issue.GetParameterIndex() == 1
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
	applied, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: isolatedTarget(selection)}, settings)
	if err != nil || applied.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatal(applied, err)
	}
	opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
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
