package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"core/server/metadata"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	taskimportpb "core/shared/protoapi/gen/kent/api/task_import"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestProjectSelectorsAcceptKeyAndUUIDWithExplicitWorkspacePaths(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	ctx := t.Context()
	workflow, err := f.core.WorkflowClient().CreateAndLinkWorkflowToProject(ctx, &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: f.a.ProjectID, Name: "Review", DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_TOKEN", "unused-before-project-resolution")
	for _, selector := range []string{f.a.ProjectKey, f.a.ProjectID} {
		t.Run(selector, func(t *testing.T) {
			var out, stderr bytes.Buffer
			if code := worktreeSubcommand([]string{"list", "--project", selector, "--json"}, &out, &stderr); code != 0 {
				t.Fatalf("worktree list exited %d: %s", code, &stderr)
			}
			var worktrees struct {
				WorkspaceID string `json:"workspace_id"`
			}
			if err := json.Unmarshal(out.Bytes(), &worktrees); err != nil || worktrees.WorkspaceID != f.a.WorkspaceID {
				t.Fatalf("worktree list selected a different Workspace: %s (%v)", &out, err)
			}
			out.Reset()
			if code := workflowDefaultSubcommand([]string{selector, workflow.Workflow.Id, "--json"}, &out, &stderr); code != 0 {
				t.Fatalf("workflow default exited %d: %s", code, &stderr)
			}
			var link struct {
				ProjectID string `json:"project_id"`
			}
			if err := json.Unmarshal(out.Bytes(), &link); err != nil || link.ProjectID != f.a.ProjectID {
				t.Fatalf("workflow default selected a different Project: %s (%v)", &out, err)
			}

			root := filepath.Join(f.a.CanonicalRoot, selector)
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, projectID := range []string{f.a.ProjectID, f.other.ProjectID} {
				if _, err := f.core.MetadataStore().AttachWorkspaceToProject(ctx, projectID, root); err != nil {
					t.Fatal(err)
				}
			}
			if failure := runProjectSelectorImport(t, selector); failure.Code != taskimportpb.FailureCode_FAILURE_CODE_INVALID_INPUT ||
				failure.WorkspaceBindingAmbiguous != nil {
				t.Fatalf("Project selector did not reach repository validation: %v", failure)
			}
			if failure := runProjectSelectorImport(t, "."+string(filepath.Separator)+selector); failure.Code != taskimportpb.FailureCode_FAILURE_CODE_AMBIGUOUS ||
				failure.GetWorkspaceBindingAmbiguous().GetCanonicalRoot() != root {
				t.Fatalf("explicit Workspace path did not report ambiguous attachments: %v", failure)
			}
		})
	}
}

func runProjectSelectorImport(t *testing.T, selector string) *taskimportpb.Failure {
	t.Helper()
	var out, stderr bytes.Buffer
	args := []string{"https://github.com/example/repo/issues/1", "--project", selector, "--repo", "invalid", "--json"}
	if code := taskImportSubcommand(args, &out, &stderr); code != 1 {
		t.Fatalf("task import exited %d: %s %s", code, &out, &stderr)
	}
	var result struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var failure taskimportpb.Failure
	if err := protojson.Unmarshal(result.Error, &failure); err != nil {
		t.Fatalf("decode import failure: %v: %s", err, &out)
	}
	return &failure
}

func TestProjectDeleteResolvesKeyAndUUIDAndRejectsPartialUUID(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	for _, tc := range []struct {
		selector string
		code     string
		id       *string
	}{
		{f.a.ProjectKey, "confirmation_required", &f.a.ProjectID},
		{f.a.ProjectID, "confirmation_required", &f.a.ProjectID},
		{f.a.ProjectID[:12], "request_failed", nil},
		{"NOPE", "project_not_found", nil},
	} {
		var out, stderr bytes.Buffer
		if code := projectDeleteSubcommand([]string{tc.selector, "--json"}, &out, &stderr); code != 1 {
			t.Fatalf("project delete %q exited %d: %s %s", tc.selector, code, &out, &stderr)
		}
		var envelope projectDeleteJSONEnvelope
		if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		failure := envelope.Error
		if failure == nil || failure.Code != tc.code || (failure.ProjectID == nil) != (tc.id == nil) ||
			tc.id != nil && *failure.ProjectID != *tc.id {
			t.Fatalf("project delete %q returned %s", tc.selector, &out)
		}
	}
}

func TestProjectLookupAndAttachPrintKeyAndExposeUUIDInJSON(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	for _, selector := range []string{f.a.ProjectKey, f.a.ProjectID} {
		root := t.TempDir()
		var out, stderr bytes.Buffer
		if code := attachSubcommand([]string{"--project", selector, root}, &out, &stderr); code != 0 || out.String() != f.a.ProjectKey+"\n" {
			t.Fatalf("attach %q exited %d: stdout=%q stderr=%s", selector, code, &out, &stderr)
		}
		out.Reset()
		if code := projectSubcommand([]string{"--project", selector, "--json", root}, &out, &stderr); code != 0 {
			t.Fatalf("project %q exited %d: %s", selector, code, &stderr)
		}
		var identity projectIdentityOutput
		if err := json.Unmarshal(out.Bytes(), &identity); err != nil || identity.ID != f.a.ProjectID || identity.Key != f.a.ProjectKey {
			t.Fatalf("project %q returned wrong identity: %s (%v)", selector, &out, err)
		}
	}
}

func TestTaskCreateEditResolveManagedWorktreeAndSharedWorkspaceSources(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	ctx := t.Context()
	store := f.core.MetadataStore()
	shared, err := store.AttachWorkspaceToProject(ctx, f.other.ProjectID, f.a.CanonicalRoot)
	if err != nil {
		t.Fatal(err)
	}
	managedRoot := t.TempDir()
	if err := store.UpsertWorktreeRecord(ctx, metadata.WorktreeRecord{
		ID: "managed-source-worktree", WorkspaceID: f.other.WorkspaceID, CanonicalRoot: managedRoot,
		GitMetadataJSON: "{}", Managed: true,
	}); err != nil {
		t.Fatal(err)
	}
	exact, err := f.core.ProjectViewClient().GetProjectWorkspace(ctx, &projectpb.GetProjectWorkspaceRequest{
		ProjectId: f.other.ProjectID,
		Selector:  &projectpb.GetProjectWorkspaceRequest_WorkspaceRoot{WorkspaceRoot: managedRoot},
	})
	if err != nil || exact.GetResult() != projectpb.ProjectWorkspaceGetResult_PROJECT_WORKSPACE_GET_RESULT_NOT_ATTACHED {
		t.Fatalf("exact workspace root lookup = %v, %v", exact, err)
	}
	if _, err := f.core.WorkflowClient().CreateAndLinkWorkflowToProject(ctx, &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: f.other.ProjectID, Name: "Review", DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	}); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := taskCreateSubcommand([]string{"--project", f.other.ProjectID, "--title", "Review", "--body", "Review the changes.", "--source-workspace", managedRoot, "--json"}, &out, &stderr); code != 0 {
		t.Fatalf("task create exited %d: %s", code, &stderr)
	}
	var detail taskShowOutput
	checkSource := func(workspaceID string) {
		t.Helper()
		if err := json.Unmarshal(out.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.SourceWorkspace.WorkspaceID != workspaceID {
			t.Fatalf("source workspace = %+v, want %q", detail.SourceWorkspace, workspaceID)
		}
	}
	checkSource(f.other.WorkspaceID)
	taskID := detail.Summary.ID
	for _, source := range []struct{ root, workspaceID string }{
		{f.a.CanonicalRoot, shared.WorkspaceID},
		{managedRoot, f.other.WorkspaceID},
	} {
		out.Reset()
		stderr.Reset()
		if code := taskEditSubcommand([]string{taskID, "--source-workspace", source.root, "--json"}, &out, &stderr); code != 0 {
			t.Fatalf("task edit exited %d: %s", code, &stderr)
		}
		out.Reset()
		if code := taskShowSubcommand([]string{taskID, "--json"}, &out, &stderr); code != 0 {
			t.Fatalf("task show exited %d: %s", code, &stderr)
		}
		checkSource(source.workspaceID)
	}
}
