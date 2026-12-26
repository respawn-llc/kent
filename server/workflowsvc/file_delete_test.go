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
	sessionstore "core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
)

func TestProjectWorkflowFileDeleteTasksOnly(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	preview, err := f.service.PreviewProjectWorkflowFileDelete(t.Context(), f.link.ID, workflowstore.DeleteWorkflowTasksOnly)
	if err != nil || preview.Impact.TaskCount != 1 || len(preview.Blockers) != 0 {
		t.Fatalf("delete preview: %+v, %v", preview, err)
	}
	result, err := f.service.DeleteProjectWorkflowFile(t.Context(), ProjectWorkflowFileDeleteRequest{Confirmed: preview})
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
	preview, err := f.service.PreviewProjectWorkflowFileDelete(ctx, f.link.ID, workflowstore.DeleteWorkflowTasksAndFile)
	if err != nil || preview.Impact.OtherProjectCount != 1 || preview.Impact.DefaultReplacementCount != 1 {
		t.Fatalf("delete preview: %+v, %v", preview, err)
	}
	result, err := f.service.DeleteProjectWorkflowFile(ctx, ProjectWorkflowFileDeleteRequest{Confirmed: preview, ReplacementDefault: &replacement.ID})
	if err != nil || !result.Deleted || result.File == nil || result.File.Outcome != WorkflowFileDeleted {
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
	f := newWorkflowFileDeleteFixture(t)
	replacement := []byte(fmt.Sprintf("schema_version: 1\nid: %s\nrevision: 1\nnodes: invalid\n", runtimeids.NewWorkflowID()))
	if err := os.WriteFile(f.path, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	preview := f.previewFileDeletion(t)
	if preview.Source == nil || preview.Source.Kind != WorkflowFileDeleteReplacement {
		t.Fatalf("replacement preview: %+v", preview.Source)
	}
	result := f.confirmFileDeletion(t, preview)
	if !result.Deleted || result.File == nil || result.File.Outcome != WorkflowFileReplacementKept {
		t.Fatalf("replacement completion: %+v", result)
	}
	f.checkDeleted(t)
	if bytes, err := os.ReadFile(f.path); err != nil || string(bytes) != string(replacement) {
		t.Fatalf("replacement contents: %q, %v", bytes, err)
	}
}

func TestProjectWorkflowFileDeleteRequiresUnverifiedSourceConfirmation(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	preview := f.previewFileDeletion(t)
	if err := os.WriteFile(f.path, []byte("id: ["), 0600); err != nil {
		t.Fatal(err)
	}
	declined := f.confirmFileDeletion(t, preview)
	if declined.Deleted || declined.File != nil || declined.Source == nil || declined.Source.Kind != WorkflowFileDeleteUnverified || len(declined.Blockers) != 1 ||
		declined.Blockers[0].Kind != workflowstore.LinkedWorkflowDeleteSourceChanged {
		t.Fatalf("unconfirmed source change: %+v", declined)
	}
	result := f.confirmFileDeletion(t, f.previewFileDeletion(t))
	if !result.Deleted || result.File == nil || result.File.Outcome != WorkflowFileDeleted {
		t.Fatalf("confirmed unverifiable deletion: %+v", result)
	}
	f.checkDeleted(t)
}

func TestProjectWorkflowFileDeleteAcceptsMissingFile(t *testing.T) {
	f := newWorkflowFileDeleteFixture(t)
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	preview := f.previewFileDeletion(t)
	if preview.Source == nil || preview.Source.Kind != WorkflowFileDeleteMissing {
		t.Fatalf("missing preview: %+v", preview.Source)
	}
	result := f.confirmFileDeletion(t, preview)
	if !result.Deleted || result.File == nil || result.File.Outcome != WorkflowFileAlreadyGone || result.File.Diagnostic != nil {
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
	if !result.Deleted || result.File == nil || result.File.Outcome != WorkflowFileRemovalFailed || !errors.Is(result.File.Diagnostic, os.ErrPermission) {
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
	if writeErr != nil || !result.Deleted || result.File == nil || result.File.Outcome != WorkflowFileReplacementKept {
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
		result, err := s.AttachWorkflowFile(ctx, project, path, nil, settings)
		if err != nil || result.Link == nil {
			t.Fatalf("attach: %+v, %v", result, err)
		}
		return *result.Link
	}
	link, other := attach(first.ProjectID), attach(second.ProjectID)
	task := createDefaultWorkflowServiceTask(t, ctx, s, first.ProjectID)
	otherTask := createDefaultWorkflowServiceTask(t, ctx, s, second.ProjectID)
	return workflowFileDeleteFixture{s, link, other, workflow.TaskID(task.GetTask().GetId()), workflow.TaskID(otherTask.GetTask().GetId()), path, first}
}

func (f workflowFileDeleteFixture) previewFileDeletion(t *testing.T) ProjectWorkflowFileDeletePreview {
	t.Helper()
	preview, err := f.service.PreviewProjectWorkflowFileDelete(t.Context(), f.link.ID, workflowstore.DeleteWorkflowTasksAndFile)
	if err != nil {
		t.Fatal(err)
	}
	return preview
}

func (f workflowFileDeleteFixture) confirmFileDeletion(t *testing.T, preview ProjectWorkflowFileDeletePreview) ProjectWorkflowFileDeleteResult {
	t.Helper()
	result, err := f.service.DeleteProjectWorkflowFile(t.Context(), ProjectWorkflowFileDeleteRequest{Confirmed: preview})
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
