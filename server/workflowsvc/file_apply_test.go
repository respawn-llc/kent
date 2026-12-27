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
		_, err := s.ApplyWorkflowFile(caller, &pb.FileApplyRequest{Selection: isolatedTarget(&pb.FileSelection{Path: path, WorkspaceId: &b.WorkspaceID})}, settings)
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
	selection := &pb.FileSelection{Path: "source.kwf", WorkspaceId: &b.WorkspaceID}
	apply := func() (*pb.FileApplyResponse, error) {
		return s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: isolatedTarget(selection)}, settings)
	}
	if r, err := apply(); err != nil || r.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED {
		t.Fatalf("initial Apply: %+v %v", r, err)
	}
	check := func(want pb.FileSourceOutcome) {
		t.Helper()
		status, err := s.WorkflowFileSourceStatus(ctx, isolatedTarget(selection))
		if err != nil || status.Path != path || status.Outcome != want || status.Diagnostic == nil {
			t.Fatalf("source status: %+v, err=%v, want=%s", status, err, want)
		}
		r, err := apply()
		if err != nil || r.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_SOURCE_ERROR || r.Source == nil || r.Source.Outcome != want ||
			r.Source.Path != status.Path || r.Source.Diagnostic == nil {
			t.Fatalf("Apply: %+v, err=%v, want=%s", r, err, want)
		}
	}
	write([]byte("schema_version: ["))
	check(pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MALFORMED)
	write(authored(999, 1, id))
	check(pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNSUPPORTED)
	replacement := runtimeids.NewWorkflowID()
	replacementBytes := authored(1, 1, replacement)
	write(replacementBytes)
	check(pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT)
	if r, err := apply(); err != nil || r.GetSource().GetConflict() != pb.FileSourceStatus_CONFLICT_CHANGED_UUID {
		t.Fatalf("Apply changed identity: %v, %v", r, err)
	}
	copyPath := filepath.Join(b.CanonicalRoot, "duplicate.kwf")
	if err := os.WriteFile(copyPath, authored(1, 1, id), 0o600); err != nil {
		t.Fatal(err)
	}
	attached, err := s.AttachWorkflowFile(ctx, &pb.FileAttachRequest{
		ProjectId: b.ProjectID, Selection: &pb.FileSelection{Path: copyPath, WorkspaceId: &b.WorkspaceID},
	}, settings)
	if err != nil || attached.GetSource().GetConflict() != pb.FileSourceStatus_CONFLICT_UUID_AT_OTHER_PATH {
		t.Fatalf("Attach duplicate identity: %v, %v", attached, err)
	}
	opened, err := s.OpenWorkflowFile(ctx, isolatedTarget(selection), settings)
	hash := sha256.Sum256(replacementBytes)
	if err != nil || opened.GetEdit().GetDraft().GetWorkflowId() != replacement.String() ||
		!bytes.Equal(opened.Edit.Base.AuthoredBytes, replacementBytes) || !bytes.Equal(opened.Edit.Base.Fingerprint, hash[:]) ||
		opened.Source.Outcome != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT || opened.GetValidationRoot() != b.CanonicalRoot {
		t.Fatalf("open conflicting file for repair: %+v, %v", opened, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check(pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MISSING)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	check(pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNREADABLE)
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
	req := &pb.FileApplyRequest{Selection: isolatedTarget(&pb.FileSelection{Path: "source.kwf", WorkspaceId: &b.WorkspaceID})}
	apply := func(want pb.FileApplyOutcome) *pb.FileApplyResponse {
		t.Helper()
		r, err := s.ApplyWorkflowFile(ctx, req, resolver)
		if err != nil || r.GetApply().GetOutcome() != want {
			t.Fatalf("Apply: %v, %v; want %v", r, err, want)
		}
		return r
	}
	missing := func(results []*pb.FileValidationResult) bool {
		for _, v := range results {
			if v.Mode == pb.ValidationMode_WORKFLOW_VALIDATION_MODE_EXECUTION {
				return slices.ContainsFunc(v.Errors, func(e *pb.FileValidationResult_Issue) bool {
					return e.Diagnostic.Code == pb.ValidationErrorCode_VALIDATION_ERROR_CODE_AGENT_ROLE_MISSING
				})
			}
		}
		return false
	}
	apply(pb.FileApplyOutcome_FILE_APPLY_OUTCOME_SOURCE_ERROR)
	if err := os.WriteFile(path, []byte("schema_version: 1\nrevision: ["), 0600); err != nil {
		t.Fatal(err)
	}
	if r := apply(pb.FileApplyOutcome_FILE_APPLY_OUTCOME_SOURCE_ERROR); r.GetSource().GetOutcome() != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MALFORMED || r.Source.Path != path || r.Source.Diagnostic == nil {
		t.Fatal(r.Source.Diagnostic)
	}
	write(1)
	if runtime.GOOS == "linux" {
		invalid := filepath.Join(b.CanonicalRoot, "flow\xff.kwf")
		if err := os.Link(path, invalid); err != nil {
			t.Fatal(err)
		}
		if r, err := s.ApplyWorkflowFile(ctx, &pb.FileApplyRequest{Selection: isolatedTarget(&pb.FileSelection{Path: invalid})}, resolver); err != nil || r.GetApply().GetOutcome() != pb.FileApplyOutcome_FILE_APPLY_OUTCOME_SOURCE_ERROR {
			t.Fatal(r, err)
		}
	}
	b.WorkspaceID = " " + b.WorkspaceID + " "
	initial := apply(pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED)
	if missing(initial.Apply.ValidationResults) {
		t.Fatal(initial.Apply.ValidationResults)
	}
	open := func(workspaceID *string) bool {
		t.Helper()
		opened, err := s.OpenWorkflowFile(ctx, &pb.FileTarget{Target: &pb.FileTarget_Isolated{Isolated: &pb.FileSelection{Path: path, WorkspaceId: workspaceID}}}, resolver)
		if err != nil || opened.CandidateDiagnostic != nil || opened.GetValidationRoot() != b.CanonicalRoot {
			t.Fatalf("Open: %+v, %v", opened, err)
		}
		return missing(opened.ValidationResults)
	}
	if open(&b.WorkspaceID) || open(nil) {
		t.Fatal("Open did not use the configured role")
	}
	first, _, err := s.store.GetDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	writeSettings("[broken")
	apply(pb.FileApplyOutcome_FILE_APPLY_OUTCOME_ALREADY_APPLIED)
	write(5)
	r, err := s.ApplyWorkflowFile(ctx, req, resolver)
	if err == nil || r.Source == nil || r.Source.Outcome != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_AVAILABLE ||
		r.Source.Revision == nil || *r.Source.Revision != 5 || r.Source.AppliedRevision == nil || *r.Source.AppliedRevision != 1 {
		t.Fatalf("eligible file when settings fail: %+v %v", r, err)
	}
	writeSettings("")
	if !open(nil) {
		t.Fatal("Open did not diagnose the missing role")
	}
	slices.Reverse(nodes)
	write(5)
	result := apply(pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED)
	after, record, err := s.store.GetDefinition(ctx, id)
	if err != nil || record.Version != 5 || !reflect.DeepEqual(first, after) || !missing(result.Apply.ValidationResults) {
		t.Fatal(after, record, result.Apply.ValidationResults, err)
	}
	if !slices.ContainsFunc(after.Edges, func(e workflow.Edge) bool { return e.PromptTemplate == "  hello\n " }) {
		t.Fatal(after.Edges)
	}
}
