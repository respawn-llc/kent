package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"core/shared/clientui"
	"core/shared/config"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestAttachUnavailableProjectDiagnosticUsesKey(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	ctx := t.Context()
	_, remote, err := openBindingCommandRemote(ctx, f.a.CanonicalRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	for _, availability := range []clientui.ProjectAvailability{
		clientui.ProjectAvailabilityMissing,
		clientui.ProjectAvailabilityInaccessible,
	} {
		t.Run(string(availability), func(t *testing.T) {
			cause := serverapi.ProjectUnavailableError{
				ProjectID: f.a.ProjectID, RootPath: f.a.CanonicalRoot, Availability: availability,
			}
			presented := formatAttachWorkspaceCommandError(ctx, remote, cause)
			message := presented.Error()
			fields := strings.Fields(message)
			if !slices.Contains(fields, `"`+f.a.ProjectKey+`"`) || slices.Contains(fields, `"`+f.a.ProjectID+`"`) {
				t.Fatalf("attach diagnostic = %q, want Project key %q without UUID", message, f.a.ProjectKey)
			}
			var original serverapi.ProjectUnavailableError
			if !errors.Is(presented, serverapi.ErrProjectUnavailable) || !errors.As(presented, &original) || original != cause {
				t.Fatalf("attach diagnostic did not preserve the original cause: %v", presented)
			}
		})
	}
}

func TestBindingCommandRemoteIgnoresOperationalConfigWithoutClientSetup(t *testing.T) {
	fixture := newWorktreeCommandFixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.PersistenceRootEnvName, "")
	workspace := t.TempDir()
	directory := filepath.Join(workspace, config.ConfigDirName)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config.toml"), []byte(`
model = false
tools = 42
[worktrees]
base_dir = false
`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, remote, err := openBindingCommandRemote(context.Background(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	response, err := remote.ResolveProjectPath(context.Background(), &projectpb.ResolvePathRequest{Path: fixture.a.CanonicalRoot})
	if err != nil || response.GetBinding().GetProjectId() != fixture.a.ProjectID {
		t.Fatalf("RPC did not reach the selected server: %v, %v", response, err)
	}
	if _, err := os.Stat(filepath.Join(home, config.ConfigDirName)); !os.IsNotExist(err) {
		t.Fatalf("client prepared server persistence: %v", err)
	}
}

func TestBindingConnectionDiscoveryUsesSharedAndEnvironmentWithoutMetadata(t *testing.T) {
	root, workspace := t.TempDir(), t.TempDir()
	t.Setenv(config.PersistenceRootEnvName, root)
	if err := os.MkdirAll(filepath.Join(workspace, config.ConfigDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(root, "config.toml"):                                  "server_host = \"server.example\"\nserver_port = 53000\n",
		filepath.Join(root, "db"):                                           "metadata access must not be needed",
		filepath.Join(workspace, config.ConfigDirName, "config.toml"):       "server_port = 53001\n",
		filepath.Join(workspace, config.ConfigDirName, "config.local.toml"): "malformed = [",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	app, err := loadBindingCommandConfig(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if app.ServerHost != "server.example" || app.ServerPort != 53001 {
		t.Fatalf("connection settings = %s:%d", app.ServerHost, app.ServerPort)
	}
	t.Setenv("KENT_SERVER_PORT", "53002")
	app, err = loadBindingCommandConfig(workspace)
	if err != nil || app.ServerPort != 53002 {
		t.Fatalf("environment endpoint = %d, error=%v", app.ServerPort, err)
	}
}

func TestBindingMutationArgumentsAndSelector(t *testing.T) {
	var stderr bytes.Buffer
	args, ok, code := parseBindingMutationArguments(
		"detach",
		detachUsage,
		[]string{"--project", " project-1 ", "--workspace", " workspace-1 ", "--json"},
		&stderr,
	)
	if !ok || code != 0 || stderr.Len() != 0 {
		t.Fatalf("parse=(%+v,%t,%d), stderr=%q", args, ok, code, stderr.String())
	}
	if args.ProjectID != "project-1" || args.WorkspaceID == nil || *args.WorkspaceID != "workspace-1" || !args.JSON {
		t.Fatalf("arguments=%+v", args)
	}
	selector, err := bindingMutationSelector(config.Connection{}, args)
	if err != nil || selector.WorkspaceIDValue() == nil || *selector.WorkspaceIDValue() != "workspace-1" {
		t.Fatalf("selector=%+v err=%v", selector, err)
	}

	root := filepath.Join(t.TempDir(), "workspace")
	pathSelector, err := bindingMutationSelector(config.Connection{WorkspaceRoot: root}, bindingMutationArguments{
		ProjectID: "project-1",
		Workspace: ".",
	})
	if err != nil || pathSelector.WorkspaceRootValue() == nil || *pathSelector.WorkspaceRootValue() != root {
		t.Fatalf("path selector=%+v err=%v", pathSelector, err)
	}

	for _, invalid := range [][]string{
		{"."},
		{"--project", " "},
		{"--project", "project-1", "--workspace", " "},
		{"--project", "project-1", "--workspace", "workspace-1", "."},
		{"--project", "project-1", "one", "two"},
	} {
		stderr.Reset()
		if _, ok, code := parseBindingMutationArguments("detach", detachUsage, invalid, &stderr); ok || code != 2 || stderr.Len() == 0 {
			t.Fatalf("args=%q parse=(%t,%d), stderr=%q", invalid, ok, code, stderr.String())
		}
	}
}

func TestBindingMutationsAcceptProjectKey(t *testing.T) {
	t.Run("detach", func(t *testing.T) {
		f := newWorktreeCommandFixture(t)
		var out, stderr bytes.Buffer
		args := []string{"--project", f.other.ProjectKey, "--workspace", f.other.WorkspaceID}
		if code := detachSubcommand(args, &out, &stderr); code != 0 || out.String() != f.other.WorkspaceID+"\n" {
			t.Fatalf("detach exited %d: stdout=%q stderr=%s", code, &out, &stderr)
		}
	})
	t.Run("project default", func(t *testing.T) {
		f := newWorktreeCommandFixture(t)
		var out, stderr bytes.Buffer
		args := []string{"--project", f.other.ProjectKey, "--workspace", f.other.WorkspaceID, "--json"}
		if code := projectDefaultSubcommand(args, &out, &stderr); code != 0 {
			t.Fatalf("project default exited %d: stdout=%s stderr=%s", code, &out, &stderr)
		}
		var result bindingMutationEnvelope
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Result == nil ||
			result.Result.Project.GetProjectId() != f.other.ProjectID ||
			result.Result.Project.GetPrimaryWorkspace().GetWorkspaceId() != f.other.WorkspaceID {
			t.Fatalf("project default did not select the requested Workspace: %s", &out)
		}
	})
}

func TestBindingMutationResultValidation(t *testing.T) {
	projectID, workspaceID := "project-1", "workspace-1"
	project := validBindingMutationProject()
	valid := []bindingMutationResult{
		{ProjectID: &projectID, WorkspaceID: &workspaceID},
		{Project: project},
	}
	for _, result := range valid {
		if err := result.validate(); err != nil {
			t.Fatalf("valid result %+v rejected: %v", result, err)
		}
	}
	invalid := []bindingMutationResult{
		{},
		{ProjectID: &projectID},
		{ProjectID: &projectID, WorkspaceID: &workspaceID, Project: project},
	}
	for _, result := range invalid {
		if err := result.validate(); err == nil {
			t.Fatalf("invalid result %+v accepted", result)
		}
	}
}

func TestBindingMutationTypedErrorProjection(t *testing.T) {
	count := int32(1)
	blocked := newBindingMutationBlockedError(" project-1 ", " workspace-1 ", []*projectpb.WorkspaceUnlinkBlocker{
		{Code: "future_blocker", Count: &count},
		{Code: "default_workspace"},
	})
	projection, err := projectWorkspaceMutationErrorProjection(blocked, "ignored", false)
	if err != nil {
		t.Fatal(err)
	}
	if projection.Code != "workspace_detach_blocked" ||
		projection.ProjectID == nil || *projection.ProjectID != "project-1" ||
		projection.WorkspaceID == nil || *projection.WorkspaceID != "workspace-1" ||
		len(projection.Blockers) != 2 ||
		projection.Blockers[0].Count == nil || *projection.Blockers[0].Count != 1 ||
		projection.Blockers[1].Count != nil {
		t.Fatalf("projection=%+v", projection)
	}
	if projection.Blockers[0].Code != "future_blocker" ||
		strings.TrimSpace(projection.Blockers[0].Message) == "" ||
		strings.TrimSpace(projection.Blockers[0].Guidance) == "" ||
		strings.TrimSpace(projection.Blockers[1].Guidance) == "" {
		t.Fatalf("guidance=%+v", projection.Blockers)
	}
	if message, err := projectWorkspaceMutationErrorMessage(blocked, "ignored", false); err != nil || strings.TrimSpace(message) == "" {
		t.Fatalf("plain unknown blocker message=%q err=%v", message, err)
	}
	guidance, err := blockerGuidanceFor("default_workspace", "project-1")
	if err != nil ||
		guidance.Kind != blockerGuidanceDefaultWorkspace ||
		guidance.PathCommand == nil ||
		guidance.WorkspaceIDCommand == nil ||
		!slices.Equal(*guidance.PathCommand, []string{
			config.Command, "project", "default", "--project", "project-1", "<replacement-path>",
		}) ||
		!slices.Equal(*guidance.WorkspaceIDCommand, []string{
			config.Command, "project", "default", "--project", "project-1",
			"--workspace", "<replacement-workspace-id>",
		}) {
		t.Fatalf("typed guidance=%+v err=%v", guidance, err)
	}

	retryable, err := projectWorkspaceMutationErrorProjection(&serverapi.WorkspaceDetachConflictError{
		ProjectID: "project-1", WorkspaceID: "workspace-1",
	}, "ignored", false)
	if err != nil || retryable.Code != "workspace_detach_conflict" || retryable.Retryable == nil || !*retryable.Retryable {
		t.Fatalf("retryable=%+v err=%v", retryable, err)
	}

	for input, code := range map[error]string{
		serverapi.ErrProjectNotFound:            "project_not_found",
		serverapi.ErrWorkspaceNotRegistered:     "workspace_not_attached",
		errors.New("unclassified remote error"): "request_failed",
	} {
		got, err := projectWorkspaceMutationErrorProjection(input, "requested-project", false)
		if err != nil || got.Code != code {
			t.Fatalf("input=%v projection=%+v err=%v", input, got, err)
		}
		if code != "request_failed" && (got.ProjectID != nil || got.WorkspaceID != nil) {
			t.Fatalf("unresolved lookup leaked requested identity: %+v", got)
		}
	}
}

func TestBindingMutationJSONShapesAndOutputFailure(t *testing.T) {
	projectID, workspaceID := "project-1", "workspace-1"
	var stdout, stderr bytes.Buffer
	if code := writeBindingMutationEnvelope(&stdout, &stderr, bindingMutationEnvelope{
		Status: "ok",
		Result: &bindingMutationResult{ProjectID: &projectID, WorkspaceID: &workspaceID},
	}); code != 0 {
		t.Fatalf("write exit=%d stderr=%q", code, stderr.String())
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope) != 2 || envelope["status"] == nil || envelope["result"] == nil || envelope["error"] != nil {
		t.Fatalf("envelope=%s", stdout.String())
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(envelope["result"], &result); err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 || result["project_id"] == nil || result["workspace_id"] == nil || result["project"] != nil {
		t.Fatalf("result=%s", envelope["result"])
	}

	stdout.Reset()
	project := validBindingMutationProject()
	if code := writeBindingMutationEnvelope(&stdout, &stderr, bindingMutationEnvelope{
		Status: "ok",
		Result: &bindingMutationResult{Project: project},
	}); code != 0 {
		t.Fatalf("write project exit=%d stderr=%q", code, stderr.String())
	}
	var decoded struct {
		Result struct {
			Project map[string]json.RawMessage `json:"project"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if _, present := decoded.Result.Project["default_workflow_id"]; present {
		t.Fatal("absent default_workflow_id was encoded")
	}
	if _, present := decoded.Result.Project["default_workflow_name"]; present {
		t.Fatal("absent default_workflow_name was encoded")
	}

	stderr.Reset()
	if code := writeBindingMutationPlainResult(failingCLIWriter{}, &stderr, bindingMutationResult{
		ProjectID: &projectID, WorkspaceID: &workspaceID,
	}, false); code != 1 || stderr.Len() == 0 {
		t.Fatalf("write failure exit=%d stderr=%q", code, stderr.String())
	}
}

type failingCLIWriter struct{}

func (failingCLIWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func validBindingMutationProject() *projectpb.ProjectHomeSummary {
	updatedAt := timestamppb.New(time.UnixMilli(1))
	return &projectpb.ProjectHomeSummary{
		ProjectId: "project-1", ProjectKey: "PROJECT", DisplayName: "Project",
		PrimaryWorkspace: &projectpb.ProjectHomeWorkspaceSummary{
			WorkspaceId:  "workspace-1",
			DisplayName:  "Workspace",
			RootPath:     "/workspace",
			Availability: projectpb.ProjectAvailability_PROJECT_AVAILABILITY_AVAILABLE,
			UpdatedAt:    updatedAt,
		},
		UpdatedAt: updatedAt,
	}
}
