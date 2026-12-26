package workflowsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

type pausedFileApplyOperation struct {
	taskExecution
	entered chan<- struct{}
	release <-chan struct{}
}

func (p pausedFileApplyOperation) StartTaskOperation(ctx context.Context, operation func(context.Context) error) (<-chan error, error) {
	return p.taskExecution.StartTaskOperation(ctx, func(owned context.Context) error {
		close(p.entered)
		<-p.release
		return operation(owned)
	})
}

func TestApplyFileFinishesAfterCallerCancelsObservation(t *testing.T) {
	ctx, s, b, store := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	id := runtimeids.NewWorkflowID()
	path := filepath.Join(b.CanonicalRoot, "owned.kwf")
	if err := os.WriteFile(path, fmt.Appendf(nil, `schema_version: 1
revision: 1
id: %s
name: Owned
nodes:
  start: {kind: start}
  done: {kind: terminal}
transitions:
  finish:
    from: start
    name: Finish
    branches:
      next: {to: done}
`, id), 0600); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	s.currentNodeExecution = pausedFileApplyOperation{s.currentNodeExecution, entered, release}
	settings := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, config.Load)
	sub, err := s.SubscribeWorkflowProject(ctx, &pb.ProjectSubscribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	caller, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := s.ApplyWorkflowFile(caller, path, &b.WorkspaceID, settings, nil, nil)
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("Apply returned before admission: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("Apply did not reach settings")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Apply observer: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("observer did not detach")
	}
	unblock()
	event := nextWorkflowProjectEvent(t, sub)
	_, record, err := s.store.GetDefinition(ctx, id)
	if err != nil || record.Version != 1 || event.Action != pb.ProjectEventAction_WORKFLOW_PROJECT_EVENT_ACTION_GRAPH_SAVED {
		t.Fatalf("accepted Apply: record=%+v event=%v err=%v", record, event, err)
	}
}

func TestWorkflowFileSourceFailuresPreserveAppliedDefinition(t *testing.T) {
	ctx, s, b, store := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	settings := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, config.Load)
	id := runtimeids.NewWorkflowID()
	path := filepath.Join(b.CanonicalRoot, "source.kwf")
	write := func(contents []byte) {
		t.Helper()
		if err := os.WriteFile(path, contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	authored := func(schema, revision int, id runtimeids.WorkflowID) []byte {
		return fmt.Appendf(nil, `schema_version: %d
revision: %d
id: %s
name: Source
nodes:
  start: {kind: start}
`, schema, revision, id)
	}
	write(authored(1, 1, id))
	apply := func() (workflowstore.FileApplyResult, error) {
		return s.ApplyWorkflowFile(ctx, "source.kwf", &b.WorkspaceID, settings, nil, nil)
	}
	if r, err := apply(); err != nil || r.Outcome != workflowstore.FileApplied {
		t.Fatalf("initial Apply: %+v %v", r, err)
	}
	check := func(want workflowstore.FileSourceOutcome) {
		t.Helper()
		status, err := s.WorkflowFileSourceStatus(ctx, "source.kwf", &b.WorkspaceID)
		if err != nil || status.Path != path || status.Outcome != want || status.Diagnostic == nil {
			t.Fatalf("source status: %+v, err=%v, want=%s", status, err, want)
		}
		r, err := apply()
		if err != nil || r.Outcome != workflowstore.FileSourceError || r.Source == nil || r.Source.Outcome != want ||
			r.Source.Path != status.Path || r.Source.Diagnostic == nil {
			t.Fatalf("Apply: %+v, err=%v, want=%s", r, err, want)
		}
	}
	write([]byte("schema_version: ["))
	check(workflowstore.FileSourceMalformed)
	write(authored(999, 1, id))
	check(workflowstore.FileSourceUnsupported)
	replacement := runtimeids.NewWorkflowID()
	replacementBytes := authored(1, 1, replacement)
	write(replacementBytes)
	check(workflowstore.FileSourceIdentityConflict)
	opened, err := s.OpenWorkflowFile(ctx, "source.kwf", &b.WorkspaceID, settings)
	if err != nil || opened.Document == nil || opened.Document.ID != replacement || opened.Base == nil ||
		!bytes.Equal(opened.Base.Bytes, replacementBytes) || opened.Base.Fingerprint != sha256.Sum256(replacementBytes) ||
		opened.Source.Outcome != workflowstore.FileSourceIdentityConflict || opened.ValidationRoot == nil || *opened.ValidationRoot != b.CanonicalRoot {
		t.Fatalf("open conflicting file for repair: %+v, %v", opened, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check(workflowstore.FileSourceMissing)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	check(workflowstore.FileSourceUnreadable)
	_, record, err := s.store.GetDefinition(ctx, id)
	if err != nil || record.Version != 1 {
		t.Fatalf("applied definition: %+v %v", record, err)
	}
}

func TestApplyFileRevalidatesUnchangedGraphInSelectedWorkspace(t *testing.T) {
	ctx, s, b, store := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	id := runtimeids.NewWorkflowID()
	resolver := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, config.Load)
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
		selected, workspace, confirmation := WorkflowFileApplyInput(&pb.FileApplyRequest{
			Selection: &pb.FileSelection{Path: "source.kwf", WorkspaceId: &b.WorkspaceID},
		})
		r, err := s.ApplyWorkflowFile(ctx, selected, workspace, resolver, nil, confirmation)
		if err != nil || r.Outcome != want {
			t.Fatalf("%s: err=%v source=%v blockers=%v", r.Outcome, err, r.Source, r.Graph.Blockers)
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
	if r := apply(workflowstore.FileSourceError); !errors.As(r.Source.Diagnostic, &malformed) || malformed.Path != path || malformed.Cause == nil {
		t.Fatal(r.Source.Diagnostic)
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
	open := func(workspaceID *string) bool {
		t.Helper()
		opened, err := s.OpenWorkflowFile(ctx, path, workspaceID, resolver)
		if err != nil || opened.CandidateError != nil || opened.ValidationRoot == nil || *opened.ValidationRoot != b.CanonicalRoot {
			t.Fatalf("Open: %+v, %v", opened, err)
		}
		return slices.ContainsFunc(opened.ValidationResults[workflow.ValidationContextExecution].Errors, func(e workflow.ValidationError) bool {
			return e.Code == workflow.CodeAgentRoleMissing
		})
	}
	if open(&b.WorkspaceID) || open(nil) {
		t.Fatal("Open did not use the configured role")
	}
	first, _, err := s.store.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	writeSettings("[broken")
	apply(workflowstore.FileAlreadyApplied)
	write(5)
	r, err := s.ApplyWorkflowFile(ctx, "source.kwf", &b.WorkspaceID, resolver, nil, nil)
	if err == nil || r.Source == nil || r.Source.Outcome != workflowstore.FileSourceAvailable ||
		r.Source.Revision == nil || *r.Source.Revision != 5 || r.Source.AppliedRevision == nil || *r.Source.AppliedRevision != 1 {
		t.Fatalf("eligible file when settings fail: %+v %v", r, err)
	}
	writeSettings("")
	if !open(nil) {
		t.Fatal("Open did not diagnose the missing role")
	}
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
