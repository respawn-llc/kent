package projectview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/authservice"
	"core/server/leases"
	"core/server/llm"
	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/operation"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	"core/shared/config"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

func TestServiceUpdateProjectPersistsMetadataForSubsequentReads(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	svc := newProjectViewMetadataService(t, store)
	ctx := t.Context()
	for _, update := range []struct {
		name string
		key  *string
	}{
		{name: "Renamed project", key: new("RENAMED")},
		{name: "Name-only edit"},
	} {
		if _, err := svc.UpdateProject(ctx, &projectpb.UpdateProjectRequest{
			ProjectId:   binding.ProjectID,
			DisplayName: update.name,
			ProjectKey:  update.key,
		}); err != nil {
			t.Fatalf("UpdateProject: %v", err)
		}
		edit, err := svc.GetProjectEdit(ctx, &projectpb.ProjectEditGetRequest{ProjectId: binding.ProjectID})
		if err != nil {
			t.Fatalf("GetProjectEdit after update: %v", err)
		}
		if edit.DisplayName != update.name || edit.ProjectKey != "RENAMED" {
			t.Fatalf("persisted metadata = %v, want name %q and key RENAMED", edit, update.name)
		}
	}
}

func TestServiceDeletesProjectMetadataAndSessionArtifacts(t *testing.T) {
	for _, layout := range []struct {
		name       string
		pathPrefix string
	}{
		{name: "current"},
		{name: "migrated", pathPrefix: "project-"},
	} {
		t.Run(layout.name, func(t *testing.T) {
			store, cfg, binding := openProjectViewMetadataFixture(t, t.TempDir(), testsetup.OpenStore)
			sessionDir := filepath.Join(cfg.PersistenceRoot, "projects", layout.pathPrefix+binding.ProjectID, "sessions")
			created, err := session.Create(sessionDir, filepath.Base(sessionDir), cfg.WorkspaceRoot, sessioncontract.SessionCategoryMain, store.AuthoritativeSessionStoreOptions()...)
			if err != nil {
				t.Fatalf("create session: %v", err)
			}
			if err := created.SetName(new("delete-me")); err != nil {
				t.Fatalf("persist session: %v", err)
			}
			if err := os.WriteFile(filepath.Join(created.Dir(), "events.jsonl"), []byte("{}\n"), 0o644); err != nil {
				t.Fatalf("write session event: %v", err)
			}
			svc := newProjectViewMetadataService(t, store)

			deleted, err := svc.DeleteProject(context.Background(), &projectpb.DeleteProjectRequest{ProjectId: binding.ProjectID})
			if err != nil {
				t.Fatalf("DeleteProject: %v", err)
			}
			if !deleted.Deleted || len(deleted.Blockers) != 0 {
				t.Fatalf("delete response = %+v, want deleted", deleted)
			}
			if _, err := os.Stat(created.Dir()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("session dir stat = %v, want not exists", err)
			}
			if _, err := svc.GetProjectEdit(context.Background(), &projectpb.ProjectEditGetRequest{ProjectId: binding.ProjectID}); err == nil {
				t.Fatal("expected deleted project lookup to fail")
			}
			if _, err := os.Stat(binding.CanonicalRoot); err != nil {
				t.Fatalf("workspace root should remain: %v", err)
			}
		})
	}
}

func TestServiceDeletesProjectWithoutDecodingSessionMetadata(t *testing.T) {
	store, cfg, binding := openProjectViewMetadataFixture(t, t.TempDir(), testsetup.OpenStore)
	sessionDir := filepath.Join(cfg.PersistenceRoot, "projects", "project-"+binding.ProjectID, "sessions")
	created, err := session.Create(sessionDir, filepath.Base(sessionDir), cfg.WorkspaceRoot, sessioncontract.SessionCategoryMain, store.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := store.DB().ExecContext(t.Context(),
		"UPDATE sessions SET continuation_json = ? WHERE id = ?",
		`{"agent_role":""}`,
		created.Meta().SessionID,
	); err != nil {
		t.Fatalf("persist malformed continuation metadata: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)

	deleted, err := svc.DeleteProject(t.Context(), &projectpb.DeleteProjectRequest{ProjectId: binding.ProjectID})
	if err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if !deleted.Deleted {
		t.Fatalf("delete response = %+v, want deleted", deleted)
	}
	if _, err := os.Stat(created.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session dir stat = %v, want not exists", err)
	}
}

func TestServiceDeleteProjectRejectsEscapingSessionArtifactPath(t *testing.T) {
	store, cfg, binding := openProjectViewMetadataFixture(t, t.TempDir(), testsetup.OpenStore)
	sessionDir := filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID, "sessions")
	created, err := session.Create(sessionDir, filepath.Base(sessionDir), cfg.WorkspaceRoot, sessioncontract.SessionCategoryMain, store.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := store.DB().ExecContext(t.Context(),
		"UPDATE sessions SET artifact_relpath = ? WHERE id = ?",
		filepath.ToSlash(filepath.Join("..", "outside", created.Meta().SessionID)),
		created.Meta().SessionID,
	); err != nil {
		t.Fatalf("persist escaping artifact path: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)

	if _, err := svc.DeleteProject(t.Context(), &projectpb.DeleteProjectRequest{ProjectId: binding.ProjectID}); !errors.Is(err, metadata.ErrPathEscapesPersistenceRoot) {
		t.Fatalf("DeleteProject error = %v, want persistence-root path rejection", err)
	}
	if _, err := svc.GetProjectEdit(t.Context(), &projectpb.ProjectEditGetRequest{ProjectId: binding.ProjectID}); err != nil {
		t.Fatalf("project metadata after rejected delete: %v", err)
	}
}

func TestServiceDeletesProjectWithBacklogTasks(t *testing.T) {
	ctx := context.Background()
	store, _, binding := newProjectViewMetadataStore(t)
	workflowStore, err := workflowstore.New(store)
	if err != nil {
		t.Fatalf("workflowstore.New: %v", err)
	}
	workflow, err := workflowStore.CreateWorkflow(ctx, workflowstore.CreateWorkflowRequest{Name: "Backlog Board"})
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if _, err := workflowStore.LinkWorkflowWithDefaultPolicy(ctx, binding.ProjectID, workflow.ID, workflowstore.WorkflowLinkDefaultAlways); err != nil {
		t.Fatalf("LinkWorkflow: %v", err)
	}
	if _, err := workflowStore.CreateTask(ctx, workflowstore.CreateTaskRequest{ProjectID: binding.ProjectID, Title: "Backlog", Body: "Body"}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)

	deleted, err := svc.DeleteProject(ctx, &projectpb.DeleteProjectRequest{ProjectId: binding.ProjectID})
	if err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if !deleted.Deleted || len(deleted.Blockers) != 0 {
		t.Fatalf("delete response = %+v, want deleted without backlog blockers", deleted)
	}
	if _, err := svc.GetProjectEdit(ctx, &projectpb.ProjectEditGetRequest{ProjectId: binding.ProjectID}); err == nil {
		t.Fatal("expected deleted backlog-only project lookup to fail")
	}
}

func TestServiceProjectDeleteRevalidatesWorkflowTasksAtCommit(t *testing.T) {
	ctx := context.Background()
	store, _, binding := newProjectViewMetadataStore(t)
	workflowStore, err := workflowstore.New(store)
	if err != nil {
		t.Fatalf("workflowstore.New: %v", err)
	}
	workflowRecord, err := workflowStore.CreateWorkflow(ctx, workflowstore.CreateWorkflowRequest{Name: "Quiescence Board"})
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if _, err := workflowStore.LinkWorkflowWithDefaultPolicy(ctx, binding.ProjectID, workflowRecord.ID, workflowstore.WorkflowLinkDefaultAlways); err != nil {
		t.Fatalf("LinkWorkflow: %v", err)
	}
	if _, err := workflowStore.CreateTask(ctx, workflowstore.CreateTaskRequest{ProjectID: binding.ProjectID, Title: "Blocked", Body: "Body"}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)
	svc.workflowExecution = projectViewQuiescentExecution{err: workflowexecution.ErrTaskExecutionNotQuiescent}

	if _, err := svc.DeleteProject(ctx, &projectpb.DeleteProjectRequest{ProjectId: binding.ProjectID}); !errors.Is(err, workflowexecution.ErrTaskExecutionNotQuiescent) {
		t.Fatalf("DeleteProject error = %v, want %v", err, workflowexecution.ErrTaskExecutionNotQuiescent)
	}
	if _, err := svc.GetProjectEdit(ctx, &projectpb.ProjectEditGetRequest{ProjectId: binding.ProjectID}); err != nil {
		t.Fatalf("GetProjectEdit after rejected delete: %v", err)
	}
}

func TestServiceDeleteProjectClearsSessionLeasesOnlyAfterCommit(t *testing.T) {
	store, cfg, binding := openProjectViewMetadataFixture(t, t.TempDir(), testsetup.OpenStore)
	ctx := t.Context()
	blocking := createProjectViewSession(t, store, cfg, binding.ProjectID, cfg.WorkspaceRoot, "Active")
	svc := newProjectViewMetadataService(t, store)
	authority := newProjectViewActiveRuntimeAuthority(t, store, cfg, blocking)
	svc.WithRuntimeAuthority(authority)
	otherRoot := t.TempDir()
	other, err := svc.CreateProject(ctx, &projectpb.CreateProjectRequest{
		WorkspaceRoot: otherRoot, DisplayName: "Survivor", ProjectKey: new("SURV"),
	})
	if err != nil {
		t.Fatal(err)
	}
	holder := projectViewSessionID(t, createProjectViewSession(t, store, cfg, binding.ProjectID, cfg.WorkspaceRoot, "Holder"))
	waiter := projectViewSessionID(t, createProjectViewSession(t, store, cfg, binding.ProjectID, cfg.WorkspaceRoot, "Waiter"))
	survivor := projectViewSessionID(t, createProjectViewSession(t, store, cfg, other.Binding.ProjectId, otherRoot, "Survivor"))
	owner := authority.Leases()
	const resource = "project-device"
	opts := leases.Options{Wait: new(time.Hour)}
	held := owner.Claim(holder, resource, opts)
	waiting := owner.Claim(waiter, resource, opts)
	surviving := owner.Claim(survivor, resource, opts)
	if !held.Acquired || waiting.Pending == nil || surviving.Pending == nil {
		t.Fatalf("initial claims: holder=%+v waiter=%+v survivor=%+v", held, waiting, surviving)
	}
	disconnected, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := waiting.Await(disconnected); !errors.Is(err, context.Canceled) {
		t.Fatalf("disconnected waiter: %v", err)
	}
	request := &projectpb.DeleteProjectRequest{ProjectId: binding.ProjectID}

	deleted, err := svc.DeleteProject(ctx, request)
	if err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	if deleted.Deleted || len(deleted.Blockers) != 1 || deleted.Blockers[0].Code != "active_sessions" {
		t.Fatalf("delete response = %+v, want active_sessions blocker", deleted)
	}
	if _, err := os.Stat(blocking.Dir()); err != nil {
		t.Fatalf("session dir should remain: %v", err)
	}
	if view := owner.Inspect(resource); view == nil || len(view.Holders) != 1 || view.Holders[0].Session != holder ||
		len(view.Queue) != 2 || view.Queue[0].Session != waiter || view.Queue[1].Session != survivor {
		t.Fatalf("resource after blocked deletion: %+v", view)
	}

	execution, active := authority.SessionExecution(projectViewSessionID(t, blocking))
	if !active {
		t.Fatal("blocking session lost its execution")
	}
	if err := execution.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	deleted, err = svc.DeleteProject(ctx, request)
	if err != nil || !deleted.Deleted {
		t.Fatalf("retry deletion: result=%+v err=%v", deleted, err)
	}
	if view := owner.Inspect(resource); view == nil || len(view.Holders) != 1 || view.Holders[0].Session != survivor || len(view.Queue) != 0 {
		t.Fatalf("resource after committed deletion: %+v", view)
	}
	select {
	case result := <-waiting.Pending:
		if !result.Canceled {
			t.Fatalf("deleted waiter result: %+v", result)
		}
	default:
		t.Fatal("deleted waiter did not receive cancellation")
	}
}

func TestServiceProjectDeleteSurfacesArtifactCleanupFailureAfterCommit(t *testing.T) {
	store, cfg, binding := newProjectViewMetadataStore(t)
	created := createProjectViewSession(t, store, cfg, binding.ProjectID, cfg.WorkspaceRoot, "Cleanup failure")
	authority, sessionID, _ := newProjectViewRuntimeAuthority(t, store, cfg, created)
	owner := authority.Leases()
	const resource = "project-device"
	if claim := owner.Claim(sessionID, resource, leases.Options{}); !claim.Acquired {
		t.Fatalf("claim resource: %+v", claim)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	sessionsRoot := filepath.Dir(created.Dir())
	if err := os.Rename(sessionsRoot, filepath.Join(outside, "sessions")); err != nil {
		t.Fatalf("move session directory: %v", err)
	}
	if err := os.Symlink(outside, sessionsRoot); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	svc := newProjectViewMetadataService(t, store).WithRuntimeAuthority(authority)

	_, err := svc.DeleteProject(context.Background(), &projectpb.DeleteProjectRequest{ProjectId: binding.ProjectID})

	if err == nil || !errors.Is(err, ErrSessionArtifactEscapesRoot) {
		t.Fatalf("DeleteProject error = %v, want cleanup escape rejection", err)
	}
	if _, err := svc.GetProjectEdit(context.Background(), &projectpb.ProjectEditGetRequest{ProjectId: binding.ProjectID}); err == nil {
		t.Fatal("project metadata remained after post-commit cleanup failure")
	}
	if view := owner.Inspect(resource); view != nil {
		t.Fatalf("resource after post-commit cleanup failure: %+v", view)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("outside file should remain: %v", err)
	}
}

func TestDeleteProjectSessionArtifactsRejectsRelativeProjectIDs(t *testing.T) {
	persistenceRoot := t.TempDir()
	sharedSessionsRoot := filepath.Join(persistenceRoot, "sessions")
	if err := os.MkdirAll(sharedSessionsRoot, 0o755); err != nil {
		t.Fatalf("create shared sessions root: %v", err)
	}
	marker := filepath.Join(sharedSessionsRoot, "keep")
	if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write shared sessions marker: %v", err)
	}

	for _, projectID := range []string{".", ".."} {
		t.Run(projectID, func(t *testing.T) {
			if err := deleteProjectSessionArtifacts(persistenceRoot, projectID); err == nil {
				t.Fatalf("deleteProjectSessionArtifacts(%q) succeeded", projectID)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("shared sessions marker changed: %v", err)
			}
		})
	}
}

func TestMetadataServicePaginatesProjectWorkspaceCatalog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, _, binding := newProjectViewMetadataStore(t)
		first := attachProjectViewWorkspace(t, store, binding.ProjectID)
		time.Sleep(2 * time.Millisecond)
		second := attachProjectViewWorkspace(t, store, binding.ProjectID)
		svc := newProjectViewMetadataService(t, store)

		page1, err := svc.ListProjectWorkspaces(context.Background(), &projectpb.ProjectWorkspaceListRequest{
			ProjectId: binding.ProjectID,
			Offset:    0,
			Limit:     2,
		})
		if err != nil {
			t.Fatalf("ListProjectWorkspaces page1: %v", err)
		}
		if got := catalogWorkspaceIDs(page1.Workspaces); len(got) != 2 || got[0] != binding.WorkspaceID || got[1] != second.WorkspaceID {
			t.Fatalf("page1 workspace ids = %+v, want [%s %s]", got, binding.WorkspaceID, second.WorkspaceID)
		}
		if !page1.Workspaces[0].IsDefault || page1.Workspaces[1].IsDefault {
			t.Fatalf("page1 default markers = %+v, want only first row default", page1.Workspaces)
		}
		if page1.NextOffset == nil || *page1.NextOffset != 2 {
			t.Fatalf("page1 next offset = %v, want 2", page1.NextOffset)
		}

		page2, err := svc.ListProjectWorkspaces(context.Background(), &projectpb.ProjectWorkspaceListRequest{
			ProjectId: binding.ProjectID,
			Offset:    *page1.NextOffset,
			Limit:     2,
		})
		if err != nil {
			t.Fatalf("ListProjectWorkspaces page2: %v", err)
		}
		if got := catalogWorkspaceIDs(page2.Workspaces); len(got) != 1 || got[0] != first.WorkspaceID {
			t.Fatalf("page2 workspace ids = %+v, want [%s]", got, first.WorkspaceID)
		}
		if page2.NextOffset != nil {
			t.Fatalf("page2 next offset = %v, want nil", page2.NextOffset)
		}
	})
}

func TestMetadataServiceSetsDefaultWorkspaceByProjectScopedPath(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	second, err := store.CreateProjectForWorkspaceWithKey(context.Background(), t.TempDir(), "Second project", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace: %v", err)
	}
	shared, err := store.AttachWorkspaceToProject(context.Background(), second.ProjectID, binding.CanonicalRoot)
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject shared path: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(binding.CanonicalRoot)

	svc := newProjectViewMetadataService(t, store)
	updated, err := svc.SetDefaultWorkspace(context.Background(), &projectpb.SetDefaultWorkspaceRequest{
		ProjectId: second.ProjectID,
		Workspace: generatedProjectWorkspaceSelector(selector),
	})
	if err != nil {
		t.Fatalf("SetDefaultWorkspace: %v", err)
	}
	if updated.Project.PrimaryWorkspace.WorkspaceId != shared.WorkspaceID {
		t.Fatalf("updated primary workspace = %+v, want %q", updated.Project.PrimaryWorkspace, shared.WorkspaceID)
	}
}

func TestMetadataServiceDefaultWorkspaceSelectorPreservesTrueNoOp(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	svc := newProjectViewMetadataService(t, store)
	before, err := store.GetProjectHomeSummary(context.Background(), binding.ProjectID)
	if err != nil {
		t.Fatalf("GetProjectHomeSummary before: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForID(binding.WorkspaceID)

	if _, err := svc.SetDefaultWorkspace(context.Background(), &projectpb.SetDefaultWorkspaceRequest{
		ProjectId: binding.ProjectID,
		Workspace: generatedProjectWorkspaceSelector(selector),
	}); err != nil {
		t.Fatalf("SetDefaultWorkspace no-op: %v", err)
	}
	after, err := store.GetProjectHomeSummary(context.Background(), binding.ProjectID)
	if err != nil {
		t.Fatalf("GetProjectHomeSummary after: %v", err)
	}
	if after.UpdatedAtUnixMs != before.UpdatedAtUnixMs {
		t.Fatalf("no-op changed updated_at from %d to %d", before.UpdatedAtUnixMs, after.UpdatedAtUnixMs)
	}
}

func TestMetadataServiceWorkspaceSelectorDistinguishesProjectAndBindingFailures(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	svc := newProjectViewMetadataService(t, store)

	unknownProjectSelector := serverapi.NewProjectWorkspaceSelectorForID(binding.WorkspaceID)

	if _, err := svc.SetDefaultWorkspace(context.Background(), &projectpb.SetDefaultWorkspaceRequest{
		ProjectId: "project-missing",
		Workspace: generatedProjectWorkspaceSelector(unknownProjectSelector),
	}); !errors.Is(err, serverapi.ErrProjectNotFound) {
		t.Fatalf("unknown project error = %v, want ErrProjectNotFound", err)
	}

	unattachedSelector := serverapi.NewProjectWorkspaceSelectorForRoot(filepath.Join(t.TempDir(), "unattached"))

	if _, err := svc.SetDefaultWorkspace(context.Background(), &projectpb.SetDefaultWorkspaceRequest{
		ProjectId: binding.ProjectID,
		Workspace: generatedProjectWorkspaceSelector(unattachedSelector),
	}); !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		t.Fatalf("unattached workspace error = %v, want ErrWorkspaceNotRegistered", err)
	}
}

func TestMetadataServiceRepeatedAttachReturnsTypedAlreadyAttachedOutcome(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	svc := newProjectViewMetadataService(t, store)
	selector := serverapi.NewProjectWorkspaceSelectorForID(binding.WorkspaceID)

	exact, err := svc.GetProjectWorkspace(
		context.Background(),
		generatedGetProjectWorkspaceRequest(binding.ProjectID, selector),
	)
	if err != nil || exact.Result != projectpb.ProjectWorkspaceGetResult_PROJECT_WORKSPACE_GET_RESULT_ATTACHED ||
		exact.Workspace == nil || exact.Workspace.WorkspaceId != binding.WorkspaceID {
		t.Fatalf("exact Workspace response = %+v, error = %v", exact, err)
	}
	root := t.TempDir()

	firstAttach, err := svc.AttachWorkspaceToProject(context.Background(), &projectpb.AttachWorkspaceRequest{
		ProjectId:     binding.ProjectID,
		WorkspaceRoot: root,
	})
	if err != nil {
		t.Fatalf("first AttachWorkspaceToProject: %v", err)
	}
	if firstAttach.Outcome != projectpb.ProjectWorkspaceAttachOutcome_PROJECT_WORKSPACE_ATTACH_OUTCOME_ATTACHED {
		t.Fatalf("first attach outcome = %q, want attached", firstAttach.Outcome)
	}
	repeated, err := svc.AttachWorkspaceToProject(context.Background(), &projectpb.AttachWorkspaceRequest{
		ProjectId:     binding.ProjectID,
		WorkspaceRoot: root,
	})
	if err != nil {
		t.Fatalf("repeated AttachWorkspaceToProject: %v", err)
	}
	if repeated.Outcome != projectpb.ProjectWorkspaceAttachOutcome_PROJECT_WORKSPACE_ATTACH_OUTCOME_ALREADY_ATTACHED {
		t.Fatalf("repeated attach outcome = %q, want already_attached", repeated.Outcome)
	}
}

func TestMetadataServiceWorkspaceSelectorCanonicalizesMissingPath(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "missing", "nested")
	store, _, binding := newProjectViewMetadataStoreForWorkspace(t, missingRoot)
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(missingRoot)

	resolved, err := store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, selector)
	if err != nil {
		t.Fatalf("ResolveProjectWorkspaceSelector: %v", err)
	}
	if resolved.WorkspaceID != binding.WorkspaceID {
		t.Fatalf("resolved workspace id = %q, want %q", resolved.WorkspaceID, binding.WorkspaceID)
	}
}

func TestMetadataServiceWorkspaceSelectorCanonicalizesMissingPathThroughSymlinkedAncestor(t *testing.T) {
	realParent := t.TempDir()
	symlinkParent := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(realParent, symlinkParent); err != nil {
		t.Fatalf("create symlinked workspace parent: %v", err)
	}
	workspaceRoot := filepath.Join(symlinkParent, "repo")
	if err := os.Mkdir(workspaceRoot, 0o755); err != nil {
		t.Fatalf("create workspace root: %v", err)
	}

	store, _, binding := newProjectViewMetadataStoreForWorkspace(t, workspaceRoot)
	if err := os.Remove(workspaceRoot); err != nil {
		t.Fatalf("remove workspace root: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(workspaceRoot)

	resolved, err := store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, selector)
	if err != nil {
		t.Fatalf("ResolveProjectWorkspaceSelector: %v", err)
	}
	if resolved.WorkspaceID != binding.WorkspaceID {
		t.Fatalf("resolved workspace id = %q, want %q", resolved.WorkspaceID, binding.WorkspaceID)
	}
}

func TestMetadataServiceWorkspaceSelectorRejectsDanglingSymlinkAncestor(t *testing.T) {
	realParent := t.TempDir()
	symlinkParent := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(realParent, symlinkParent); err != nil {
		t.Fatalf("create symlinked workspace parent: %v", err)
	}
	workspaceRoot := filepath.Join(symlinkParent, "repo")
	if err := os.Mkdir(workspaceRoot, 0o755); err != nil {
		t.Fatalf("create workspace root: %v", err)
	}

	store, _, binding := newProjectViewMetadataStoreForWorkspace(t, workspaceRoot)
	if err := os.Remove(workspaceRoot); err != nil {
		t.Fatalf("remove workspace root: %v", err)
	}
	if err := os.Remove(realParent); err != nil {
		t.Fatalf("remove symlink target: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(workspaceRoot)

	_, err := store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, selector)
	if !errors.Is(err, serverapi.ErrWorkspacePathIdentity) {
		t.Fatalf("dangling symlink selector error = %v, want ErrWorkspacePathIdentity", err)
	}
}

func TestMetadataServiceWorkspaceSelectorRejectsDanglingSelectedSymlink(t *testing.T) {
	targetRoot := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(targetRoot, 0o755); err != nil {
		t.Fatalf("create workspace root: %v", err)
	}
	selectedRoot := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(targetRoot, selectedRoot); err != nil {
		t.Fatalf("create selected workspace symlink: %v", err)
	}

	store, _, binding := newProjectViewMetadataStoreForWorkspace(t, selectedRoot)
	if err := os.Remove(targetRoot); err != nil {
		t.Fatalf("remove symlink target: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(selectedRoot)

	_, err := store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, selector)
	if !errors.Is(err, serverapi.ErrWorkspacePathIdentity) {
		t.Fatalf("dangling selected symlink error = %v, want ErrWorkspacePathIdentity", err)
	}
}

func TestMetadataServiceWorkspaceSelectorRejectsStaleLexicalBindingAfterSymlinkReplacement(t *testing.T) {
	originalRoot := t.TempDir()
	store, _, binding := newProjectViewMetadataStoreForWorkspace(t, originalRoot)
	replacementRoot := t.TempDir()
	if err := os.Remove(originalRoot); err != nil {
		t.Fatalf("remove original workspace root: %v", err)
	}
	if err := os.Symlink(replacementRoot, originalRoot); err != nil {
		t.Fatalf("replace workspace root with symlink: %v", err)
	}

	selector := serverapi.NewProjectWorkspaceSelectorForRoot(originalRoot)

	_, err := store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, selector)
	if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		t.Fatalf("stale lexical selector error = %v, want ErrWorkspaceNotRegistered", err)
	}
	if _, err := store.LookupWorkspaceBindingByID(context.Background(), binding.WorkspaceID); err != nil {
		t.Fatalf("original binding was removed or became unreadable: %v", err)
	}
}

func TestMetadataServiceWorkspaceSelectorRejectsStaleLexicalBindingAfterDanglingSymlinkReplacement(t *testing.T) {
	originalRoot := t.TempDir()
	store, _, binding := newProjectViewMetadataStoreForWorkspace(t, originalRoot)
	if err := os.Remove(originalRoot); err != nil {
		t.Fatalf("remove original workspace root: %v", err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), originalRoot); err != nil {
		t.Fatalf("replace workspace root with dangling symlink: %v", err)
	}

	selector := serverapi.NewProjectWorkspaceSelectorForRoot(originalRoot)

	_, err := store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, selector)
	if !errors.Is(err, serverapi.ErrWorkspacePathIdentity) {
		t.Fatalf("stale lexical dangling symlink error = %v, want ErrWorkspacePathIdentity", err)
	}
}

func TestMetadataServiceWorkspaceSelectorUsesExactRootFallbackWhenCanonicalizationIsInaccessible(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	loopRoot := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink("loop", loopRoot); err != nil {
		t.Fatalf("create symlink loop: %v", err)
	}
	if _, err := store.Queries().UpdateWorkspaceBindingCanonicalRoot(context.Background(), sqlitegen.UpdateWorkspaceBindingCanonicalRootParams{
		CanonicalRootPath: loopRoot,
		UpdatedAtUnixMs:   time.Now().UTC().UnixMilli(),
		ID:                binding.WorkspaceID,
	}); err != nil {
		t.Fatalf("update workspace root fixture: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(loopRoot)

	resolved, err := store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, selector)
	if err != nil {
		t.Fatalf("ResolveProjectWorkspaceSelector: %v", err)
	}
	if resolved.WorkspaceID != binding.WorkspaceID {
		t.Fatalf("resolved workspace id = %q, want %q", resolved.WorkspaceID, binding.WorkspaceID)
	}

	unknownLoopRoot := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink("loop", unknownLoopRoot); err != nil {
		t.Fatalf("create unknown symlink loop: %v", err)
	}
	unknownSelector := serverapi.NewProjectWorkspaceSelectorForRoot(unknownLoopRoot)

	_, err = store.ResolveProjectWorkspaceSelector(context.Background(), binding.ProjectID, unknownSelector)
	if !errors.Is(err, serverapi.ErrWorkspacePathIdentity) {
		t.Fatalf("unknown inaccessible path error = %v, want ErrWorkspacePathIdentity", err)
	}
}

func TestServiceListsSessionPageWithOffsetWindow(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	svc := newProjectViewMetadataService(t, store)
	offset := 0
	limit := 50

	response, err := svc.ListSessionPage(context.Background(), &projectpb.SessionPageRequest{
		ProjectId: binding.ProjectID,
		Category:  projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
		Offset:    int32Pointer(offset),
		Limit:     int32Pointer(limit),
	})
	if err != nil {
		t.Fatalf("ListSessionPage: %v", err)
	}
	if response.ProjectId != binding.ProjectID ||
		response.Category != projectpb.SessionCategory_SESSION_CATEGORY_MAIN ||
		len(response.Sessions) != 0 ||
		response.NextOffset != nil {
		t.Fatalf("response = %+v", response)
	}
}

func TestMetadataServiceUnlinksOnlySelectedProjectBindingByPath(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	second, err := store.CreateProjectForWorkspaceWithKey(context.Background(), t.TempDir(), "Second project", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace: %v", err)
	}
	shared, err := store.AttachWorkspaceToProject(context.Background(), second.ProjectID, binding.CanonicalRoot)
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject shared path: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForRoot(binding.CanonicalRoot)

	svc := newProjectViewMetadataService(t, store)
	unlinked, err := svc.UnlinkWorkspaceFromProject(context.Background(), &projectpb.UnlinkWorkspaceRequest{
		ProjectId: second.ProjectID,
		Workspace: generatedProjectWorkspaceSelector(selector),
	})
	if err != nil {
		t.Fatalf("UnlinkWorkspaceFromProject: %v", err)
	}
	if len(unlinked.Blockers) != 0 || unlinked.WorkspaceId != shared.WorkspaceID {
		t.Fatalf("unlink result = %+v, want selected workspace %q unlinked", unlinked, shared.WorkspaceID)
	}
	remainingRoot, remainingBinding, err := store.ResolveWorkspacePath(context.Background(), binding.CanonicalRoot)
	if err != nil {
		t.Fatalf("ResolveWorkspacePath after unlink: %v", err)
	}
	if remainingRoot != binding.CanonicalRoot || remainingBinding == nil || remainingBinding.WorkspaceID != binding.WorkspaceID {
		t.Fatalf("remaining binding = root %q, binding %+v; want project A workspace %q", remainingRoot, remainingBinding, binding.WorkspaceID)
	}
}

func TestMetadataServiceRepeatedWorkspaceDetachSucceeds(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	attached := attachProjectViewWorkspace(t, store, binding.ProjectID)
	selector := serverapi.NewProjectWorkspaceSelectorForID(attached.WorkspaceID)

	svc := newProjectViewMetadataService(t, store)
	for range 2 {
		response, err := svc.UnlinkWorkspaceFromProject(t.Context(), &projectpb.UnlinkWorkspaceRequest{
			ProjectId: binding.ProjectID, Workspace: generatedProjectWorkspaceSelector(selector),
		})
		if err != nil {
			t.Fatal(err)
		}
		if response.WorkspaceId != attached.WorkspaceID || len(response.Blockers) != 0 {
			t.Fatalf("detach result = %+v", response)
		}
	}
	if _, err := store.LookupWorkspaceBindingByID(t.Context(), binding.WorkspaceID); err != nil {
		t.Fatalf("repeat detach damaged remaining workspace: %v", err)
	}
}

func TestMetadataServiceConcurrentWorkspaceDetachSucceeds(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	attached := attachProjectViewWorkspace(t, store, binding.ProjectID)
	selector := serverapi.NewProjectWorkspaceSelectorForID(attached.WorkspaceID)

	svc := newProjectViewMetadataService(t, store)
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			response, err := svc.UnlinkWorkspaceFromProject(t.Context(), &projectpb.UnlinkWorkspaceRequest{
				ProjectId: binding.ProjectID, Workspace: generatedProjectWorkspaceSelector(selector),
			})
			if err == nil && len(response.Blockers) != 0 {
				err = errors.New("concurrent detach was blocked")
			}
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func TestMetadataServiceUnlinkWrongProjectIDSelectorDoesNotMutate(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	other, err := store.CreateProjectForWorkspaceWithKey(context.Background(), t.TempDir(), "Other project", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace: %v", err)
	}
	selector := serverapi.NewProjectWorkspaceSelectorForID(binding.WorkspaceID)

	svc := newProjectViewMetadataService(t, store)
	_, err = svc.UnlinkWorkspaceFromProject(context.Background(), &projectpb.UnlinkWorkspaceRequest{
		ProjectId: other.ProjectID,
		Workspace: generatedProjectWorkspaceSelector(selector),
	})
	if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		t.Fatalf("wrong-project error = %v, want ErrWorkspaceNotRegistered", err)
	}
	if _, err := store.LookupWorkspaceBindingByID(t.Context(), binding.WorkspaceID); err != nil {
		t.Fatalf("wrong-project detach changed workspace: %v", err)
	}
}

func TestMetadataServiceUnlinkWorkspaceBlocksActiveRuntimeSession(t *testing.T) {
	store, cfg, binding := newProjectViewMetadataStore(t)
	attached := attachProjectViewWorkspace(t, store, binding.ProjectID)
	created := createProjectViewSession(t, store, cfg, binding.ProjectID, attached.CanonicalRoot, "active-workspace")
	svc := newProjectViewMetadataService(t, store)
	svc.WithRuntimeAuthority(newProjectViewActiveRuntimeAuthority(t, store, cfg, created))

	selector := serverapi.NewProjectWorkspaceSelectorForID(attached.WorkspaceID)

	unlinked, err := svc.UnlinkWorkspaceFromProject(context.Background(), &projectpb.UnlinkWorkspaceRequest{
		ProjectId: binding.ProjectID,
		Workspace: generatedProjectWorkspaceSelector(selector),
	})
	if err != nil {
		t.Fatalf("UnlinkWorkspaceFromProject: %v", err)
	}
	if len(unlinked.Blockers) != 1 || unlinked.Blockers[0].Code != "active_sessions" {
		t.Fatalf("unlink response = %+v, want active_sessions blocker", unlinked)
	}
}

func TestMetadataServiceGetsProjectEditForGUI(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	attachProjectViewWorkspace(t, store, binding.ProjectID)
	svc := newProjectViewMetadataService(t, store)

	edit, err := svc.GetProjectEdit(context.Background(), &projectpb.ProjectEditGetRequest{ProjectId: binding.ProjectID})
	if err != nil {
		t.Fatalf("GetProjectEdit: %v", err)
	}
	if edit.ProjectId != binding.ProjectID || edit.ProjectKey != binding.ProjectKey || edit.DisplayName != binding.ProjectName {
		t.Fatalf("edit identity = %+v, want %s/%s/%s", edit, binding.ProjectID, binding.ProjectKey, binding.ProjectName)
	}
}

func TestMetadataServiceListsProjectHomeForGUI(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	svc := newProjectViewMetadataService(t, store)
	created, err := svc.CreateProject(context.Background(), &projectpb.CreateProjectRequest{
		DisplayName:   "GUI Home",
		ProjectKey:    stringPointer("HOME"),
		WorkspaceRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	workflowStore, err := workflowstore.New(store)
	if err != nil {
		t.Fatalf("workflowstore.New: %v", err)
	}
	workflow, err := workflowStore.CreateWorkflow(context.Background(), workflowstore.CreateWorkflowRequest{Name: "Default Board"})
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if _, err := workflowStore.LinkWorkflowWithDefaultPolicy(context.Background(), created.Binding.ProjectId, workflow.ID, workflowstore.WorkflowLinkDefaultAlways); err != nil {
		t.Fatalf("LinkWorkflow: %v", err)
	}

	firstPage, err := svc.ListProjectHome(context.Background(), projectHomeListRequest(1))
	if err != nil {
		t.Fatalf("ListProjectHome first page: %v", err)
	}
	if len(firstPage.Projects) != 1 {
		t.Fatalf("first page count = %d, want 1: %+v", len(firstPage.Projects), firstPage.Projects)
	}
	if firstPage.NextPageToken == nil {
		t.Fatalf("expected next page token: %+v", firstPage)
	}
	first := firstPage.Projects[0]
	if first.ProjectId != created.Binding.ProjectId || first.ProjectKey != "HOME" {
		t.Fatalf("first project = %+v, want created HOME project", first)
	}
	if first.PrimaryWorkspace.WorkspaceId != created.Binding.WorkspaceId || !first.PrimaryWorkspace.IsPrimary {
		t.Fatalf("primary workspace = %+v, want %q", first.PrimaryWorkspace, created.Binding.WorkspaceId)
	}
	if first.DefaultWorkflowId == nil || *first.DefaultWorkflowId != workflow.ID.String() ||
		first.DefaultWorkflowName == nil || *first.DefaultWorkflowName != "Default Board" || !first.DefaultWorkflowValid {
		t.Fatalf("default workflow = %+v, want linked workflow %s", first, workflow.ID)
	}
	if first.WorkflowCount != 1 {
		t.Fatalf("workflow count = %d, want 1", first.WorkflowCount)
	}
	if first.AttentionCount != 0 {
		t.Fatalf("attention count = %d, want 0", first.AttentionCount)
	}
	secondPage, err := svc.ListProjectHome(context.Background(), &projectpb.ProjectHomeListRequest{
		PageSize:  int32Pointer(1),
		PageToken: firstPage.NextPageToken,
	})
	if err != nil {
		t.Fatalf("ListProjectHome second page: %v", err)
	}
	if len(secondPage.Projects) != 1 {
		t.Fatalf("second page count = %d, want 1: %+v", len(secondPage.Projects), secondPage.Projects)
	}
	second := secondPage.Projects[0]
	if second.ProjectId != binding.ProjectID {
		t.Fatalf("second project = %+v, want initial project %s", second, binding.ProjectID)
	}
	if second.DefaultWorkflowValid || second.DefaultWorkflowId != nil || second.DefaultWorkflowName != nil {
		t.Fatalf("empty default workflow = %+v, want invalid empty default workflow", second)
	}
	if _, err := svc.ListProjectHome(context.Background(), &projectpb.ProjectHomeListRequest{PageToken: stringPointer("bad")}); err == nil {
		t.Fatal("expected invalid page token error")
	}
}

func TestMetadataServiceResolveProjectPathMapsRegisteredWorktreeRootToProject(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	worktreeRoot := filepath.Join(t.TempDir(), "task-worktree")
	if err := os.MkdirAll(worktreeRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll worktree root: %v", err)
	}
	canonicalWorktreeRoot, err := config.CanonicalWorkspaceRoot(worktreeRoot)
	if err != nil {
		t.Fatalf("CanonicalWorkspaceRoot worktree: %v", err)
	}
	if err := store.UpsertWorktreeRecord(context.Background(), metadata.WorktreeRecord{
		ID:            "worktree-task",
		WorkspaceID:   binding.WorkspaceID,
		CanonicalRoot: canonicalWorktreeRoot,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)

	resolved, err := svc.ResolveProjectPath(context.Background(), &projectpb.ResolvePathRequest{Path: worktreeRoot})
	if err != nil {
		t.Fatalf("ResolveProjectPath worktree root: %v", err)
	}
	if resolved.CanonicalRoot != canonicalWorktreeRoot {
		t.Fatalf("canonical root = %q, want worktree root %q", resolved.CanonicalRoot, canonicalWorktreeRoot)
	}
	if resolved.Binding == nil || resolved.Binding.ProjectId != binding.ProjectID || resolved.Binding.WorkspaceId != binding.WorkspaceID {
		t.Fatalf("resolved binding = %+v, want owning project/workspace %+v", resolved.Binding, binding)
	}
	exact, err := svc.GetProjectWorkspace(t.Context(), &projectpb.GetProjectWorkspaceRequest{
		ProjectId: binding.ProjectID,
		Selector:  &projectpb.GetProjectWorkspaceRequest_WorkspaceRoot{WorkspaceRoot: canonicalWorktreeRoot},
	})
	if err != nil || exact.Result != projectpb.ProjectWorkspaceGetResult_PROJECT_WORKSPACE_GET_RESULT_NOT_ATTACHED || exact.Workspace != nil {
		t.Fatalf("exact lookup of Worktree = %+v, error = %v", exact, err)
	}
	alias := filepath.Join(t.TempDir(), "workspace-alias")
	if err := os.Symlink(binding.CanonicalRoot, alias); err != nil {
		t.Fatal(err)
	}
	exact, err = svc.GetProjectWorkspace(t.Context(), &projectpb.GetProjectWorkspaceRequest{
		ProjectId: binding.ProjectID,
		Selector:  &projectpb.GetProjectWorkspaceRequest_WorkspaceRoot{WorkspaceRoot: alias},
	})
	if err != nil || exact.Result != projectpb.ProjectWorkspaceGetResult_PROJECT_WORKSPACE_GET_RESULT_NOT_ATTACHED || exact.Workspace != nil {
		t.Fatalf("exact lookup of unrecorded Workspace alias = %+v, error = %v", exact, err)
	}
	other := testsetup.ProjectForWorkspace(t, store, t.TempDir())

	attached, err := store.AttachWorkspaceToProject(t.Context(), other.ProjectID, worktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err = svc.ResolveProjectPath(t.Context(), &projectpb.ResolvePathRequest{
		Path: worktreeRoot,
		ProjectSelection: &projectpb.ResolvePathRequest_ProjectId{
			ProjectId: binding.ProjectID,
		},
	})
	if err != nil || resolved.GetBinding().GetWorkspaceId() != binding.WorkspaceID {
		t.Fatalf("exact path lookup of an owned Worktree = %+v, error = %v", resolved, err)
	}
	resolved, err = svc.ResolveProjectPath(t.Context(), &projectpb.ResolvePathRequest{
		Path: worktreeRoot,
		ProjectSelection: &projectpb.ResolvePathRequest_PreferredProjectId{
			PreferredProjectId: binding.ProjectID,
		},
	})
	if err != nil || resolved.GetBinding().GetWorkspaceId() != attached.WorkspaceID {
		t.Fatalf("preferred lookup with a unique attached Workspace = %+v, error = %v", resolved, err)
	}
}

func TestMetadataServicePlansInteractiveLocalUnboundWorkspace(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	workspace := t.TempDir()
	svc := newProjectViewMetadataService(t, store)

	plan, err := svc.PlanWorkspaceBinding(context.Background(), &projectpb.PlanWorkspaceBindingRequest{
		Path: workspace,
		Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE,
	})
	if err != nil {
		t.Fatalf("PlanWorkspaceBinding: %v", err)
	}
	if plan.Kind != projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_LOCAL_UNBOUND {
		t.Fatalf("plan kind = %v, want local unbound", plan.Kind)
	}
	if len(plan.Projects) != 1 || plan.Projects[0].ProjectId != binding.ProjectID {
		t.Fatalf("plan projects = %+v, want registered project %q", plan.Projects, binding.ProjectID)
	}
}

func TestMetadataServicePlansSharedWorkspaceForUniqueDefaultProject(t *testing.T) {
	store, cfg, first := newProjectViewMetadataStore(t)
	second, err := store.CreateProjectForWorkspaceWithKey(context.Background(), cfg.WorkspaceRoot, "second", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace second: %v", err)
	}
	secondWorkspace, err := store.AttachWorkspaceToProject(context.Background(), second.ProjectID, t.TempDir())
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject second: %v", err)
	}
	if _, err := store.SetProjectDefaultWorkspaceAndGetSummary(context.Background(), second.ProjectID, secondWorkspace.WorkspaceID); err != nil {
		t.Fatalf("SetProjectDefaultWorkspace second: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)

	plan, err := svc.PlanWorkspaceBinding(context.Background(), &projectpb.PlanWorkspaceBindingRequest{
		Path: cfg.WorkspaceRoot,
		Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE,
	})
	if err != nil {
		t.Fatalf("PlanWorkspaceBinding: %v", err)
	}
	if plan.Kind != projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_BOUND ||
		plan.Binding == nil || plan.Binding.ProjectId != first.ProjectID ||
		plan.Binding.WorkspaceId != first.WorkspaceID {
		t.Fatalf("shared Workspace plan = %+v, want the unique default Project %s/%s", plan, first.ProjectID, first.WorkspaceID)
	}
}

func TestMetadataServicePlansAttachedWorkspaceSelectionWithoutDefaultProject(t *testing.T) {
	store, cfg, first := newProjectViewMetadataStore(t)
	firstOther, err := store.AttachWorkspaceToProject(context.Background(), first.ProjectID, t.TempDir())
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject first: %v", err)
	}
	if _, err := store.SetProjectDefaultWorkspaceAndGetSummary(context.Background(), first.ProjectID, firstOther.WorkspaceID); err != nil {
		t.Fatalf("SetProjectDefaultWorkspace first: %v", err)
	}
	second, err := store.CreateProjectForWorkspaceWithKey(context.Background(), cfg.WorkspaceRoot, "second", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace second: %v", err)
	}
	secondOther, err := store.AttachWorkspaceToProject(context.Background(), second.ProjectID, t.TempDir())
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject second: %v", err)
	}
	if _, err := store.SetProjectDefaultWorkspaceAndGetSummary(context.Background(), second.ProjectID, secondOther.WorkspaceID); err != nil {
		t.Fatalf("SetProjectDefaultWorkspace second: %v", err)
	}
	unrelated, err := store.CreateProjectForWorkspaceWithKey(context.Background(), t.TempDir(), "unrelated", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace unrelated: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)

	plan, err := svc.PlanWorkspaceBinding(context.Background(), &projectpb.PlanWorkspaceBindingRequest{
		Path: cfg.WorkspaceRoot,
		Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE,
	})
	if err != nil {
		t.Fatalf("PlanWorkspaceBinding: %v", err)
	}
	if plan.Kind != projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_ATTACHED_WORKSPACE_PROJECT_SELECTION ||
		plan.Binding != nil || plan.Workspace != nil || plan.CanonicalRoot != first.CanonicalRoot {
		t.Fatalf("attached Workspace plan = %+v, want unresolved attached-Workspace Project selection", plan)
	}
	projectIDs := make(map[string]struct{}, len(plan.Projects))
	for _, project := range plan.Projects {
		projectIDs[project.ProjectId] = struct{}{}
	}
	if len(projectIDs) != 2 {
		t.Fatalf("selection Project IDs = %v, want only shared-Workspace Projects %s and %s", projectIDs, first.ProjectID, second.ProjectID)
	}
	for _, projectID := range []string{first.ProjectID, second.ProjectID} {
		if _, ok := projectIDs[projectID]; !ok {
			t.Fatalf("selection omitted attached Project %s: %v", projectID, projectIDs)
		}
	}
	if _, ok := projectIDs[unrelated.ProjectID]; ok {
		t.Fatalf("selection included unrelated Project %s", unrelated.ProjectID)
	}
}

func TestMetadataServicePlansAmbiguousDuplicateWorkspaceBinding(t *testing.T) {
	store, cfg, first := newProjectViewMetadataStore(t)
	second, err := store.CreateProjectForWorkspaceWithKey(context.Background(), cfg.WorkspaceRoot, "second", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace second: %v", err)
	}
	unrelated, err := store.CreateProjectForWorkspaceWithKey(context.Background(), t.TempDir(), "unrelated", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace unrelated: %v", err)
	}
	svc := newProjectViewMetadataService(t, store)

	if _, err := svc.ResolveProjectPath(context.Background(), &projectpb.ResolvePathRequest{Path: cfg.WorkspaceRoot}); !errors.Is(err, serverapi.ErrWorkspaceBindingAmbiguous) {
		t.Fatalf("ResolveProjectPath duplicate binding error = %v, want ErrWorkspaceBindingAmbiguous", err)
	}
	plan, err := svc.PlanWorkspaceBinding(context.Background(), &projectpb.PlanWorkspaceBindingRequest{
		Path: cfg.WorkspaceRoot,
		Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE,
	})
	if err != nil {
		t.Fatalf("PlanWorkspaceBinding interactive duplicate: %v", err)
	}
	if plan.Kind != projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_ATTACHED_WORKSPACE_PROJECT_SELECTION {
		t.Fatalf("interactive plan kind = %v, want attached Workspace Project selection", plan.Kind)
	}
	if len(plan.Projects) != 2 {
		t.Fatalf("interactive plan projects = %+v, want two projects", plan.Projects)
	}
	for _, project := range plan.Projects {
		if project.ProjectId == unrelated.ProjectID {
			t.Fatalf("interactive plan included unrelated Project %s", unrelated.ProjectID)
		}
	}
	if plan.CanonicalRoot != first.CanonicalRoot || second.CanonicalRoot != first.CanonicalRoot {
		t.Fatalf("duplicate canonical roots = %q/%q, want %q", first.CanonicalRoot, second.CanonicalRoot, cfg.WorkspaceRoot)
	}

	plan, err = svc.PlanWorkspaceBinding(context.Background(), &projectpb.PlanWorkspaceBindingRequest{
		Path: cfg.WorkspaceRoot,
		Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_HEADLESS,
	})
	if err != nil {
		t.Fatalf("PlanWorkspaceBinding headless duplicate: %v", err)
	}
	if plan.Kind != projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_HEADLESS_REMOTE_AMBIGUOUS {
		t.Fatalf("headless plan kind = %v, want headless remote ambiguous", plan.Kind)
	}
}

func TestMetadataServicePlansHeadlessSingleRemoteWorkspace(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	svc := newProjectViewMetadataService(t, store)

	plan, err := svc.PlanWorkspaceBinding(context.Background(), &projectpb.PlanWorkspaceBindingRequest{
		Path: filepath.Join(t.TempDir(), "missing"),
		Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_HEADLESS,
	})
	if err != nil {
		t.Fatalf("PlanWorkspaceBinding: %v", err)
	}
	if plan.Kind != projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_HEADLESS_REMOTE_SELECTED || plan.Workspace == nil {
		t.Fatalf("plan = %+v, want selected remote workspace", plan)
	}
	if plan.Workspace.ProjectId != binding.ProjectID || plan.Workspace.WorkspaceId != binding.WorkspaceID {
		t.Fatalf("selected workspace = %+v, want %s/%s", plan.Workspace, binding.ProjectID, binding.WorkspaceID)
	}
}

func TestMetadataServicePlansHeadlessAmbiguousRemoteWorkspaces(t *testing.T) {
	store, _, binding := newProjectViewMetadataStore(t)
	attachProjectViewWorkspace(t, store, binding.ProjectID)
	svc := newProjectViewMetadataService(t, store)

	plan, err := svc.PlanWorkspaceBinding(context.Background(), &projectpb.PlanWorkspaceBindingRequest{
		Path: filepath.Join(t.TempDir(), "missing"),
		Mode: projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_HEADLESS,
	})
	if err != nil {
		t.Fatalf("PlanWorkspaceBinding: %v", err)
	}
	if plan.Kind != projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_HEADLESS_REMOTE_AMBIGUOUS {
		t.Fatalf("plan kind = %v, want headless remote ambiguous", plan.Kind)
	}
}

func newProjectViewMetadataService(t testing.TB, store *metadata.Store) *Service {
	t.Helper()
	owner := operation.NewOperationOwner()
	t.Cleanup(func() { _ = owner.Close() })
	svc, err := NewMetadataService(store, owner)
	if err != nil {
		t.Fatalf("NewMetadataService: %v", err)
	}
	workflowStore, err := workflowstore.New(store)
	if err != nil {
		t.Fatalf("workflowstore.New: %v", err)
	}
	return svc.WithWorkflowExecution(workflowexecution.NewTaskMutationCoordinator(), projectViewQuiescentExecution{}, workflowStore)
}

type projectViewQuiescentExecution struct {
	err error
}

func (e projectViewQuiescentExecution) EnsureTaskQuiescent(workflow.TaskID) error {
	return e.err
}

func createProjectViewSession(t testing.TB, store *metadata.Store, cfg config.App, projectID string, workspaceRoot string, name string) *session.Store {
	t.Helper()
	sessionDir := filepath.Join(filepath.Join(cfg.PersistenceRoot, "projects"), projectID, "sessions")
	created, err := session.Create(sessionDir, filepath.Base(sessionDir), workspaceRoot, sessioncontract.SessionCategoryMain, store.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := created.SetName(new(name)); err != nil {
		t.Fatalf("persist session: %v", err)
	}
	return created
}

type projectViewTestLLMClient struct{}

func (projectViewTestLLMClient) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	return llm.Response{}, nil
}

func (projectViewTestLLMClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.InferProviderCapabilities("openai")
}

func newProjectViewActiveRuntimeAuthority(t testing.TB, store *metadata.Store, cfg config.App, sessionStore *session.Store) *sessionruntime.Authority {
	t.Helper()
	authority, sessionID, plan := newProjectViewRuntimeAuthority(t, store, cfg, sessionStore)
	if _, err := authority.StartAgentExecution(context.Background(), sessionruntime.AgentExecutionRequest{
		Descriptor: mustOpenProjectViewSessionDescriptor(t, sessionID),
		Runtime:    &plan,
		Resource:   sessionruntime.OpenAgentResource{},
		Runner: func(ctx context.Context, _ sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
			<-ctx.Done()
			return context.Cause(ctx)
		},
	}); err != nil {
		t.Fatalf("start active session execution: %v", err)
	}
	if _, active := authority.SessionExecution(sessionID); !active {
		t.Fatal("session execution was not registered as active")
	}
	return authority
}

func projectViewSessionID(t testing.TB, sessionStore *session.Store) runtimeids.SessionID {
	t.Helper()
	sessionID, err := runtimeids.ParseSessionID(sessionStore.Meta().SessionID)
	if err != nil {
		t.Fatalf("parse session ID: %v", err)
	}
	return sessionID
}

func newProjectViewRuntimeAuthority(
	t testing.TB,
	store *metadata.Store,
	cfg config.App,
	sessionStore *session.Store,
) (*sessionruntime.Authority, runtimeids.SessionID, sessionruntime.AgentRuntimePlan) {
	t.Helper()
	sessionID := projectViewSessionID(t, sessionStore)
	loaders := testsetup.StaticConfigLoaders(cfg)
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		Leases:                        leases.New(),
		ConnectionResolver:            authservice.NewConnectionResolver(cfg.PersistenceRoot, nil, nil, loaders),
		ProjectWorkspaceContextReader: store,
		StoreOptions:                  store.AuthoritativeSessionStoreOptions(),
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close runtime authority: %v", err)
		}
	})

	settings := cfg.Settings
	settings.Model = "gpt-6-sol"
	settings.ModelContextWindow = 200000
	settings.Reviewer.Frequency = "off"
	plan, err := sessionruntime.NewAgentRuntimePlan(sessionruntime.AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			MainWorkspaceRoot:     sessionStore.Meta().WorkspaceRoot,
			Settings:              settings,
			QuestionsEnabled:      textutil.Value(true),
			AutoCompactionEnabled: textutil.Value(true),
			FilesystemContext: func() tools.FilesystemContext {
				context, contextErr := runtimewire.NewFilesystemContext(sessionStore.Meta().WorkspaceRoot, sessionStore.Meta().WorkspaceRoot, "test")
				if contextErr != nil {
					t.Fatalf("NewFilesystemContext: %v", contextErr)
				}
				return context
			}(),
			Client: projectViewTestLLMClient{},
		},
	})
	if err != nil {
		t.Fatalf("new runtime plan: %v", err)
	}
	return authority, sessionID, plan
}

func mustOpenProjectViewSessionDescriptor(t testing.TB, sessionID runtimeids.SessionID) session.SessionDescriptor {
	t.Helper()
	descriptor, err := session.NewOpenSessionDescriptor(sessionID)
	if err != nil {
		t.Fatalf("new open session descriptor: %v", err)
	}
	return descriptor
}

func newProjectViewMetadataStore(t testing.TB) (*metadata.Store, config.App, metadata.Binding) {
	t.Helper()
	return newProjectViewMetadataStoreForWorkspace(t, t.TempDir())
}

func newProjectViewMetadataStoreForWorkspace(t testing.TB, workspace string) (*metadata.Store, config.App, metadata.Binding) {
	t.Helper()
	return openProjectViewMetadataFixture(t, workspace, testsetup.OpenMemoryRecordStore)
}

func openProjectViewMetadataFixture(t testing.TB, workspace string, openStore func(testing.TB, string) *metadata.Store) (*metadata.Store, config.App, metadata.Binding) {
	t.Helper()
	cfg := testsetup.ProgrammaticConfigAt(t.TempDir(), workspace, config.DefaultOnboardingSettings(), testsetup.OmitReviewerContextWindow)
	store := openStore(t, cfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, store, cfg.WorkspaceRoot)

	return store, cfg, binding
}

func attachProjectViewWorkspace(t testing.TB, store *metadata.Store, projectID string) metadata.Binding {
	t.Helper()
	binding, err := store.AttachWorkspaceToProject(context.Background(), projectID, t.TempDir())
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject: %v", err)
	}
	return binding
}

func workspaceIDs(workspaces []serverapi.ProjectWorkspaceSummary) []string {
	out := make([]string, 0, len(workspaces))
	for _, workspace := range workspaces {
		out = append(out, workspace.WorkspaceID)
	}
	return out
}

func catalogWorkspaceIDs(workspaces []*projectpb.ProjectWorkspaceCatalogSummary) []string {
	ids := make([]string, 0, len(workspaces))
	for _, workspace := range workspaces {
		ids = append(ids, workspace.WorkspaceId)
	}
	return ids
}

func generatedProjectWorkspaceSelector(selector serverapi.ProjectWorkspaceSelector) *projectpb.ProjectWorkspaceSelector {
	if workspaceID := selector.WorkspaceIDValue(); workspaceID != nil {
		return &projectpb.ProjectWorkspaceSelector{
			Selector: &projectpb.ProjectWorkspaceSelector_WorkspaceId{WorkspaceId: *workspaceID},
		}
	}
	workspaceRoot := selector.WorkspaceRootValue()
	return &projectpb.ProjectWorkspaceSelector{
		Selector: &projectpb.ProjectWorkspaceSelector_WorkspaceRoot{WorkspaceRoot: *workspaceRoot},
	}
}

func generatedGetProjectWorkspaceRequest(projectID string, selector serverapi.ProjectWorkspaceSelector) *projectpb.GetProjectWorkspaceRequest {
	request := &projectpb.GetProjectWorkspaceRequest{ProjectId: projectID}
	if workspaceID := selector.WorkspaceIDValue(); workspaceID != nil {
		request.Selector = &projectpb.GetProjectWorkspaceRequest_WorkspaceId{WorkspaceId: *workspaceID}
		return request
	}
	workspaceRoot := selector.WorkspaceRootValue()
	request.Selector = &projectpb.GetProjectWorkspaceRequest_WorkspaceRoot{WorkspaceRoot: *workspaceRoot}
	return request
}

func int32Pointer(value int) *int32 {
	converted := int32(value)
	return &converted
}
