package workflowsvc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"core/server/chatcontext"
	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	sessionstore "core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"google.golang.org/protobuf/proto"
)

func TestProjectWorkflowFileDeleteTasksOnly(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	preview, err := f.service.PreviewProjectWorkflowFileDelete(t.Context(), &pb.FileDeletePreviewRequest{LinkId: f.link.ID, Mode: pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY})
	if err != nil || preview.Impact.TaskCount != 1 || !proto.Equal(preview.Blockers, &pb.FileDeletePreviewResponse_Blockers{}) {
		t.Fatalf("delete preview: %+v, %v", preview, err)
	}
	result, err := f.service.DeleteProjectWorkflowFile(t.Context(), &pb.FileDeleteRequest{ConfirmedImpact: preview.Impact})
	if err != nil || !result.Deleted || result.File != nil {
		t.Fatalf("delete tasks only: %+v, %v", result, err)
	}
	f.checkPreserved(t)
	if _, err := f.service.store.GetTaskExecutionTargetContext(t.Context(), f.task); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted task: %v", err)
	}
	if _, err := f.service.store.GetProjectWorkflowLink(t.Context(), f.link.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path); err != nil {
		t.Fatal(err)
	}
}

func TestProjectWorkflowFileDeleteUnlinksAndRemovesFile(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	ctx := t.Context()
	checkArtifacts := f.attachArtifacts(t)
	otherID := createWorkflowServiceValidWorkflow(t, ctx, f.service)
	replacement, err := f.service.store.LinkWorkflowWithDefaultPolicy(ctx, f.link.ProjectID, otherID, workflowstore.WorkflowLinkDefaultIfProjectHasNone)
	if err != nil {
		t.Fatal(err)
	}
	preview := f.previewFileDeletion(t)
	if preview.Impact.OtherProjectCount != 1 || preview.Impact.DefaultReplacementCount != 1 {
		t.Fatalf("delete preview: %+v", preview)
	}
	result, err := f.service.DeleteProjectWorkflowFile(ctx, &pb.FileDeleteRequest{ConfirmedImpact: preview.Impact, ConfirmedSource: preview.Source, ReplacementDefault: &replacement.ID})
	if err != nil || !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_DELETED {
		t.Fatalf("delete tasks and file: %+v, %v", result, err)
	}
	f.checkDeleted(t)
	checkArtifacts()
	if _, err := os.Stat(f.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted file: %v", err)
	}
	if link, err := f.service.store.GetProjectWorkflowLink(ctx, replacement.ID); err != nil || !link.IsDefault {
		t.Fatalf("replacement default: %+v, %v", link, err)
	}
}

func TestProjectWorkflowFileDeleteKeepsReplacementWithReadableIdentity(t *testing.T) {
	for name, tail := range map[string]string{
		"invalid graph":     "nodes: invalid\n",
		"invalid revision":  "revision: invalid\n",
		"appended document": "nodes: {start: {kind: start}}\n---\nid: other\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkflowFileDeleteFixture(t)
			revision := "revision: 1\n"
			if name == "invalid revision" {
				revision = ""
			}
			replacement := fmt.Appendf(nil, "schema_version: 1\nid: %s\n%s%s", runtimeids.NewWorkflowID(), revision, tail)
			if err := os.WriteFile(f.path, replacement, 0600); err != nil {
				t.Fatal(err)
			}
			preview := f.previewFileDeletion(t)
			if preview.Source == nil || preview.Source.Kind != pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_REPLACEMENT {
				t.Fatalf("replacement preview: %+v", preview.Source)
			}
			result := f.confirmFileDeletion(t, preview)
			if !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REPLACEMENT_KEPT {
				t.Fatalf("replacement completion: %+v", result)
			}
			f.checkDeleted(t)
			if bytes, err := os.ReadFile(f.path); err != nil || string(bytes) != string(replacement) {
				t.Fatalf("replacement contents: %q, %v", bytes, err)
			}
		})
	}
}

func TestProjectWorkflowFileDeleteKeepsNonNativeFile(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	ctx := t.Context()
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(f.path), "workflow.txt")
	if err := os.Rename(f.path, path); err != nil {
		t.Fatal(err)
	}
	q := f.service.metadata.Queries()
	source, err := q.GetWorkflowSource(ctx, f.link.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.PutWorkflowSource(ctx, sqlitegen.PutWorkflowSourceParams{
		WorkflowID: f.link.WorkflowID, Path: path, AppliedHash: source.AppliedHash,
	}); err != nil {
		t.Fatal(err)
	}
	status, err := f.service.WorkflowFileSourceStatus(ctx, isolatedTarget(&pb.FileSelection{Path: path}))
	if err != nil || status.Outcome != pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNREADABLE {
		t.Fatalf("non-native selection: %+v %v", status, err)
	}
	result := f.confirmFileDeletion(t, f.previewFileDeletion(t))
	if !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED || result.File.Diagnostic == nil {
		t.Fatalf("non-native deletion completion: %+v", result)
	}
	f.checkDeleted(t)
	if contents, err := os.ReadFile(path); err != nil || string(contents) != string(raw) {
		t.Fatalf("non-native file contents: %q, %v", contents, err)
	}
}

func TestConfirmedDeletionOfUnreadableWorkflowFile(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	if err := os.Chmod(f.path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(f.path); !errors.Is(err, os.ErrPermission) {
		t.Skip("requires a filesystem and user enforcing read permissions")
	}
	preview := f.previewFileDeletion(t)
	if preview.Source.Kind != pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED {
		t.Fatal(preview)
	}
	result := f.confirmFileDeletion(t, preview)
	if !result.Deleted || result.File.GetOutcome() != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_DELETED {
		t.Fatal(result)
	}
	if _, err := os.Stat(f.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestProjectWorkflowFileDeleteRequiresUnverifiedSourceConfirmation(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	preview := f.previewFileDeletion(t)
	if err := os.WriteFile(f.path, []byte("id: ["), 0600); err != nil {
		t.Fatal(err)
	}
	declined := f.confirmFileDeletion(t, preview)
	if declined.Deleted || declined.File != nil || declined.GetPreview().GetSource().GetKind() != pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED ||
		!proto.Equal(declined.GetPreview().GetBlockers(), &pb.FileDeletePreviewResponse_Blockers{SourceChanged: true}) {
		t.Fatalf("unconfirmed source change: %+v", declined)
	}
	result := f.confirmFileDeletion(t, f.previewFileDeletion(t))
	if !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_DELETED {
		t.Fatalf("confirmed unverifiable deletion: %+v", result)
	}
	f.checkDeleted(t)
}

func TestProjectWorkflowFileDeleteRejectsStaleUnverifiedSource(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	if err := os.WriteFile(f.path, []byte("id: ["), 0600); err != nil {
		t.Fatal(err)
	}
	preview := f.previewFileDeletion(t)
	replacement := []byte("id: {")
	if err := os.WriteFile(f.path, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := f.service.DeleteProjectWorkflowFile(t.Context(), &pb.FileDeleteRequest{ConfirmedImpact: preview.Impact, ConfirmedSource: preview.Source})
	if err != nil || result.Deleted || result.File != nil ||
		!proto.Equal(result.GetPreview().GetBlockers(), &pb.FileDeletePreviewResponse_Blockers{SourceChanged: true}) {
		t.Fatalf("stale unverified source: %+v, %v", result, err)
	}
	if _, err := f.service.store.GetProjectWorkflowLink(t.Context(), f.link.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.GetTaskExecutionTargetContext(t.Context(), f.task); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(f.path); err != nil || string(contents) != string(replacement) {
		t.Fatalf("replacement contents: %q, %v", contents, err)
	}
}

func TestProjectWorkflowFileDeletePreservesLateUnverifiedReplacement(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	if err := os.WriteFile(f.path, []byte("id: ["), 0600); err != nil {
		t.Fatal(err)
	}
	preview := f.previewFileDeletion(t)
	replacement := []byte("id: {")
	var writeErr error
	f.service.attentionFinalizer = deleteAttentionFinalizer(func() { writeErr = os.WriteFile(f.path, replacement, 0600) })
	result := f.confirmFileDeletion(t, preview)
	if writeErr != nil || !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED {
		t.Fatalf("late unverified replacement: %+v, write error %v", result, writeErr)
	}
	f.checkDeleted(t)
	if contents, err := os.ReadFile(f.path); err != nil || string(contents) != string(replacement) {
		t.Fatalf("late replacement contents: %q, %v", contents, err)
	}
}

func TestProjectWorkflowFileDeleteAcceptsMissingFile(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	preview := f.previewFileDeletion(t)
	if preview.Source == nil || preview.Source.Kind != pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING {
		t.Fatalf("missing preview: %+v", preview.Source)
	}
	result := f.confirmFileDeletion(t, preview)
	if !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_ALREADY_GONE || result.File.Diagnostic != nil {
		t.Fatalf("missing completion: %+v", result)
	}
	f.checkDeleted(t)
}

func TestProjectWorkflowFileDeleteReportsPhysicalFailureAfterDatabaseCommit(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires POSIX directory permissions and an unprivileged user")
	}
	f := newWorkflowFileDeleteFixture(t)
	directory := filepath.Dir(f.path)
	if err := os.Chmod(directory, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(directory, 0700); err != nil {
			t.Error(err)
		}
	})
	result := f.confirmFileDeletion(t, f.previewFileDeletion(t))
	if !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED || result.File.GetDiagnostic() == "" {
		t.Fatalf("physical deletion failure: %+v, file %+v", result, result.File)
	}
	f.checkDeleted(t)
	if _, err := os.Stat(f.path); err != nil {
		t.Fatal(err)
	}
}

func TestProjectWorkflowFileDeleteRechecksIdentityAfterDatabaseCommit(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	preview := f.previewFileDeletion(t)
	replacement := []byte(fmt.Sprintf("schema_version: 1\nid: %s\nrevision: 1\nname: Replacement\n", runtimeids.NewWorkflowID()))
	var writeErr error
	f.service.attentionFinalizer = deleteAttentionFinalizer(func() { writeErr = os.WriteFile(f.path, replacement, 0600) })
	result := f.confirmFileDeletion(t, preview)
	if writeErr != nil || !result.Deleted || result.File == nil || result.File.Outcome != pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REPLACEMENT_KEPT {
		t.Fatalf("late replacement: %+v, write error %v", result, writeErr)
	}
	f.checkDeleted(t)
	if bytes, err := os.ReadFile(f.path); err != nil || string(bytes) != string(replacement) {
		t.Fatalf("late replacement contents: %q, %v", bytes, err)
	}
}

type deleteAttentionFinalizer func()

func (f deleteAttentionFinalizer) FinalizeTaskResolution(workflowstore.TaskAttentionResolution) { f() }
func (deleteAttentionFinalizer) PublishPendingApproval(context.Context, workflow.ApprovalID)    {}

type workflowFileDeleteFixture struct {
	service   *Service
	link      workflowstore.ProjectWorkflowLinkRecord
	other     workflowstore.ProjectWorkflowLinkRecord
	task      workflow.TaskID
	otherTask workflow.TaskID
	path      string
	workspace metadata.Binding
}

func newWorkflowFileDeleteFixture(t *testing.T) workflowFileDeleteFixture {
	t.Helper()
	ctx, s, first, m := newWorkflowServiceTestContextWithMetadata(t)
	ownServiceTaskOperations(t, s)
	second, err := m.CreateProjectForWorkspaceWithKey(ctx, t.TempDir(), "Other", "")
	if err != nil {
		t.Fatal(err)
	}
	settings := chatcontext.NewFixedRootWorkspaceResolver(m, "", config.LoadOptions{}, config.Load)
	path := filepath.Join(first.CanonicalRoot, "shared.kwf")
	raw := fmt.Appendf(nil, `schema_version: 1
revision: 1
id: %s
name: Shared
nodes:
  start: {kind: start}
  work: {kind: agent, subagent_role: coder}
  done: {kind: terminal}
transitions:
  begin:
    from: start
    name: Begin
    branches:
      next: {to: work, prompt: {text: Work}}
  finish:
    from: work
    name: Finish
    branches:
      next: {to: done}
`, runtimeids.NewWorkflowID())
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	attach := func(project string) workflowstore.ProjectWorkflowLinkRecord {
		t.Helper()
		result, err := s.AttachWorkflowFile(ctx, &pb.FileAttachRequest{ProjectId: project, Selection: &pb.FileSelection{Path: path}}, settings)
		if err != nil || result.GetApply().GetLink() == nil {
			t.Fatalf("attach: %+v, %v", result, err)
		}
		link, err := s.store.GetProjectWorkflowLink(ctx, result.Apply.Link.Id)
		if err != nil {
			t.Fatal(err)
		}
		return link
	}
	link, other := attach(first.ProjectID), attach(second.ProjectID)
	task := createDefaultWorkflowServiceTask(t, ctx, s, first.ProjectID)
	otherTask := createDefaultWorkflowServiceTask(t, ctx, s, second.ProjectID)
	return workflowFileDeleteFixture{s, link, other, workflow.TaskID(task.GetTask().GetId()), workflow.TaskID(otherTask.GetTask().GetId()), path, first}
}

func (f workflowFileDeleteFixture) previewFileDeletion(t *testing.T) *pb.FileDeletePreviewResponse {
	t.Helper()
	preview, err := f.service.PreviewProjectWorkflowFileDelete(t.Context(), &pb.FileDeletePreviewRequest{LinkId: f.link.ID, Mode: pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_AND_FILE})
	if err != nil {
		t.Fatal(err)
	}
	return preview
}

func (f workflowFileDeleteFixture) confirmFileDeletion(t *testing.T, preview *pb.FileDeletePreviewResponse) *pb.FileDeleteResponse {
	t.Helper()
	result, err := f.service.DeleteProjectWorkflowFile(t.Context(), &pb.FileDeleteRequest{ConfirmedImpact: preview.Impact, ConfirmedSource: preview.Source})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (f workflowFileDeleteFixture) attachArtifacts(t *testing.T) func() {
	t.Helper()
	ctx, m := t.Context(), f.service.metadata
	root := f.workspace.CanonicalRoot
	sessionRoot := filepath.Join(m.PersistenceRoot(), "projects", f.link.ProjectID, "sessions")
	session, err := sessionstore.Create(sessionRoot, filepath.Base(root), root, sessioncontract.SessionCategoryMain, m.ProjectSessionStoreOptions(f.link.ProjectID)...)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.EnsureDurable(); err != nil {
		t.Fatal(err)
	}
	id, err := runtimeids.ParseSessionID(session.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := f.service.store.ListCurrentNodes(ctx, f.task)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("Task start node: %+v, %v", nodes, err)
	}
	if _, err := f.service.store.AssociateTaskSession(ctx, workflowstore.TaskSessionAssociationRequest{SessionID: id, CurrentNode: nodes[0].Reference, AssociatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	worktree := metadata.WorktreeRecord{ID: "fixture-worktree", WorkspaceID: f.workspace.WorkspaceID, CanonicalRoot: t.TempDir(), Managed: true, OriginSessionID: id.String()}
	if err := m.UpsertWorktreeRecord(ctx, worktree); err != nil {
		t.Fatal(err)
	}
	externalFile := filepath.Join(worktree.CanonicalRoot, "artifact")
	if err := os.WriteFile(externalFile, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if owner, err := m.WorkflowTaskIDForSession(ctx, id.String()); err != nil || owner != nil {
			t.Fatalf("retained Session Task ownership: %v, %v", owner, err)
		}
		if _, err := m.ResolvePersistedSession(ctx, id.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(session.Dir()); err != nil {
			t.Fatal(err)
		}
		if _, err := m.GetWorktreeRecordByID(ctx, worktree.ID); err != nil {
			t.Fatal(err)
		}
		if bytes, err := os.ReadFile(externalFile); err != nil || string(bytes) != "content" {
			t.Fatalf("external artifact: %q, %v", bytes, err)
		}
	}
}

func (f workflowFileDeleteFixture) checkDeleted(t *testing.T) {
	t.Helper()
	f.checkPreserved(t)
	if _, err := f.service.store.GetTaskExecutionTargetContext(t.Context(), f.task); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted task: %v", err)
	}
	if _, err := f.service.store.GetProjectWorkflowLink(t.Context(), f.link.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted link: %v", err)
	}
}

func (f workflowFileDeleteFixture) checkPreserved(t *testing.T) {
	t.Helper()
	if _, err := f.service.store.GetTaskExecutionTargetContext(t.Context(), f.otherTask); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.GetProjectWorkflowLink(t.Context(), f.other.ID); err != nil {
		t.Fatal(err)
	}
	if _, applied, err := f.service.store.GetDefinition(t.Context(), f.link.WorkflowID); err != nil || applied.Version != 1 {
		t.Fatalf("applied graph: %+v, %v", applied, err)
	}
}
