package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"core/server/metadata"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	taskimportpb "core/shared/protoapi/gen/kent/api/task_import"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestProjectSelectorsPreferIDsAndAcceptExplicitWorkspacePaths(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	store := f.core.MetadataStore()
	ctx := t.Context()
	prefix := f.a.ProjectID[:8]
	collision := prefix + "-ccbb-4bba-8aaa-aaaaaaaaaaaa"
	if strings.HasPrefix(collision, f.a.ProjectID[:12]) {
		collision = prefix + "-ddbb-4bba-8aaa-aaaaaaaaaaaa"
	}
	if _, err := store.DB().ExecContext(ctx, `
		INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms)
		VALUES (?, 'Collision', 1000, 1000)`, collision); err != nil {
		t.Fatal(err)
	}
	// The colliding Project has no primary Workspace, so its catalog row
	// cannot be used to resolve a Project ID.
	var out, stderr bytes.Buffer
	if code := worktreeSubcommand([]string{"list", "--project", f.a.ProjectID[:12], "--json"}, &out, &stderr); code != 0 {
		t.Fatalf("worktree list with unique prefix exited %d: %s %s", code, &out, &stderr)
	}
	var worktrees struct {
		WorkspaceID string `json:"workspace_id"`
	}
	if err := json.Unmarshal(out.Bytes(), &worktrees); err != nil {
		t.Fatal(err)
	}
	if worktrees.WorkspaceID != f.a.WorkspaceID {
		t.Fatalf("worktree list selected Workspace %q, want %q", worktrees.WorkspaceID, f.a.WorkspaceID)
	}
	_, remote, err := openBindingCommandRemote(ctx, f.a.CanonicalRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	for _, malformed := range []string{"", "gggggggg", "1234567*"} {
		if _, err := remote.ResolveProjectIDPrefix(ctx, &projectpb.ResolveIDPrefixRequest{Prefix: malformed}); !errors.Is(err, serverapi.ErrInvalidProjectIDPrefix) {
			t.Errorf("malformed prefix %q returned %v, want typed invalid input", malformed, err)
		}
	}
	if _, err := remote.ResolveProjectIDPrefix(ctx, &projectpb.ResolveIDPrefixRequest{Prefix: prefix}); !errors.Is(err, serverapi.ErrProjectIDPrefixAmbiguous) {
		t.Fatalf("colliding prefix returned %v, want typed ambiguity", err)
	}
	missing := prefix + "-eeee-4"
	for _, alternative := range []string{prefix + "-ffff-4", prefix + "-0000-4"} {
		if strings.HasPrefix(f.a.ProjectID, missing) || strings.HasPrefix(f.other.ProjectID, missing) {
			missing = alternative
		}
	}
	if _, err := resolveProjectID(ctx, remote, missing); !errors.Is(err, serverapi.ErrProjectNotFound) {
		t.Fatalf("missing prefix returned %v, want typed Project not found", err)
	}
	for _, test := range []struct {
		selector string
		code     string
		id       string
	}{
		{selector: prefix, code: "request_failed", id: "null"},
		{selector: missing, code: "project_not_found", id: "null"},
		{selector: f.a.ProjectID[:12], code: "confirmation_required", id: `"` + f.a.ProjectID + `"`},
	} {
		var out, stderr bytes.Buffer
		if code := projectDeleteSubcommand([]string{test.selector, "--json"}, &out, &stderr); code != 1 {
			t.Fatalf("project delete %q exited %d: %s %s", test.selector, code, &out, &stderr)
		}
		var envelope struct {
			Status string `json:"status"`
			Error  struct {
				Code      string          `json:"code"`
				ProjectID json.RawMessage `json:"project_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		if envelope.Status != "error" || envelope.Error.Code != test.code || string(envelope.Error.ProjectID) != test.id {
			t.Fatalf("project delete %q returned %s", test.selector, &out)
		}
	}
	t.Setenv("GH_TOKEN", "unused-before-project-resolution")
	run := func(selector string) *taskimportpb.Failure {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := taskImportSubcommand([]string{"https://github.com/example/repo/issues/1", "--project", selector, "--repo", "invalid", "--json"}, &out, &stderr); code != 1 {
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
			t.Fatalf("decode typed import failure: %v: %s", err, out.String())
		}
		return &failure
	}
	if failure := run(prefix); failure.Code != taskimportpb.FailureCode_FAILURE_CODE_AMBIGUOUS ||
		failure.Phase != taskimportpb.FailurePhase_FAILURE_PHASE_RESOLUTION ||
		failure.GetProjectIdPrefixAmbiguous().GetPrefix() != prefix ||
		failure.WorkspaceBindingAmbiguous != nil {
		t.Fatalf("prefix collision returned %v", failure)
	}
	for _, selector := range []string{f.a.ProjectID[:12], f.a.ProjectID} {
		if failure := run(selector); failure.Code != taskimportpb.FailureCode_FAILURE_CODE_INVALID_INPUT {
			t.Fatalf("selector %q failed before repository validation: %v", selector, failure)
		}
	}
	for _, selector := range []string{prefix, f.a.ProjectID[:12], f.a.ProjectID} {
		root := filepath.Join(f.a.CanonicalRoot, selector)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, projectID := range []string{f.a.ProjectID, f.other.ProjectID} {
			if _, err := store.AttachWorkspaceToProject(ctx, projectID, root); err != nil {
				t.Fatal(err)
			}
		}
		if failure := run("." + string(filepath.Separator) + selector); failure.Code != taskimportpb.FailureCode_FAILURE_CODE_AMBIGUOUS ||
			failure.GetWorkspaceBindingAmbiguous().GetCanonicalRoot() != root {
			t.Fatalf("explicit relative project path %q returned %v", selector, failure)
		}
		want := taskimportpb.FailureCode_FAILURE_CODE_INVALID_INPUT
		if selector == prefix {
			want = taskimportpb.FailureCode_FAILURE_CODE_AMBIGUOUS
		}
		if failure := run(selector); failure.Code != want || failure.WorkspaceBindingAmbiguous != nil ||
			(selector == prefix && failure.GetProjectIdPrefixAmbiguous().GetPrefix() != prefix) {
			t.Fatalf("project ID selector %q returned %v, want %v", selector, failure, want)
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
