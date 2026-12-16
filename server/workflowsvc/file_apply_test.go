package workflowsvc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/runtimeids"
)

func TestApplyFileRevalidatesUnchangedGraphInSelectedWorkspace(t *testing.T) {
	ctx, s, b, store := newWorkflowServiceTestContextWithMetadata(t)
	id := runtimeids.NewWorkflowID()
	resolver := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, config.Loaders{})
	path := filepath.Join(b.CanonicalRoot, "source.kwf")
	nodes := []string{"  start: {kind: start}", "  agent: {kind: agent, subagent_role: coder}", "  done: {kind: terminal}"}
	settingsDir := filepath.Join(b.CanonicalRoot, ".kent")
	if err := os.MkdirAll(settingsDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeSettings := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(settingsDir, "config.toml"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeSettings("[subagents.coder]\nmodel = \"example\"\n")
	write := func(revision int) {
		t.Helper()
		data := fmt.Sprintf(`schema_version: 1
revision: %d
id: %s
name: File
nodes:
%s
%s
%s
transitions:
  begin:
    from: start
    name: Begin
    branches:
      next: {to: agent, prompt: {text: "  hello\n "}}
  finish:
    from: agent
    name: Finish
    branches:
      next: {to: done}
`, revision, id, nodes[0], nodes[1], nodes[2])
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(want workflowstore.ApplyOutcome) workflowstore.FileApplyResult {
		t.Helper()
		r, err := s.ApplyWorkflowFile(ctx, "source.kwf", &b.WorkspaceID, resolver, nil, nil)
		if err != nil || r.Outcome != want {
			t.Fatalf("%s: err=%v source=%v blockers=%v", r.Outcome, err, r.SourceError, r.Graph.Blockers)
		}
		return r
	}
	missing := func(r workflowstore.FileApplyResult) bool {
		return slices.ContainsFunc(r.Graph.ValidationResults[workflow.ValidationContextExecution].Errors, func(e workflow.ValidationError) bool { return e.Code == workflow.CodeAgentRoleMissing })
	}
	apply(workflowstore.FileSourceError)
	if err := os.WriteFile(path, []byte("schema_version: 1\nrevision: ["), 0600); err != nil {
		t.Fatal(err)
	}
	var malformed workflowfile.DecodeError
	if r := apply(workflowstore.FileSourceError); !errors.As(r.SourceError, &malformed) || malformed.Path != path || malformed.Cause == nil {
		t.Fatal(r.SourceError)
	}
	write(1)
	if runtime.GOOS == "linux" {
		invalid := filepath.Join(b.CanonicalRoot, "flow\xff.kwf")
		if err := os.Link(path, invalid); err != nil {
			t.Fatal(err)
		}
		if r, err := s.ApplyWorkflowFile(ctx, invalid, nil, resolver, nil, nil); err != nil || r.Outcome != workflowstore.FileSourceError {
			t.Fatal(r, err)
		}
	}
	b.WorkspaceID = " " + b.WorkspaceID + " "
	initial := apply(workflowstore.FileApplied)
	if missing(initial) {
		t.Fatal(initial.Graph.ValidationResults)
	}
	first, _, err := s.store.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	writeSettings("[broken")
	apply(workflowstore.FileAlreadyApplied)
	writeSettings("")
	slices.Reverse(nodes)
	write(5)
	result := apply(workflowstore.FileApplied)
	after, record, err := s.store.GetDefinition(ctx, id)
	if err != nil || record.Version != 5 || !reflect.DeepEqual(first, after) || !missing(result) {
		t.Fatal(after, record, result.Graph.ValidationResults, err)
	}
	if !slices.ContainsFunc(after.Edges, func(e workflow.Edge) bool { return e.PromptTemplate == "  hello\n " }) {
		t.Fatal(after.Edges)
	}
}
