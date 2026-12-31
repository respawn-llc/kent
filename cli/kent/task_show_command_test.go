package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestTaskShowFromWorkspaceSharedByProjects(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	ctx := t.Context()
	store := f.core.MetadataStore()
	f.a.ProjectKey = "REVIEW"
	if err := store.SetProjectKey(ctx, f.a.ProjectID, f.a.ProjectKey); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachWorkspaceToProject(ctx, f.other.ProjectID, f.a.CanonicalRoot); err != nil {
		t.Fatal(err)
	}
	workflow, err := f.core.WorkflowClient().CreateAndLinkWorkflowToProject(ctx, &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: f.a.ProjectID, Name: "Review", DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := f.core.WorkflowClient().CreateWorkflowTask(ctx, &taskpb.CreateRequest{
		ProjectId: f.a.ProjectID, WorkflowId: &workflow.Workflow.Id, Title: "Review",
	})
	if err != nil {
		t.Fatal(err)
	}
	var edited, editErr bytes.Buffer
	if code := taskEditSubcommand([]string{created.Summary.Id, "--source-workspace", f.a.CanonicalRoot}, &edited, &editErr); code != 0 {
		t.Fatalf("task edit with shared source workspace exited %d: %s", code, &editErr)
	}
	mixedCaseShortID := "ReView" + strings.TrimPrefix(created.Summary.ShortId, f.a.ProjectKey)
	if code := taskEditSubcommand([]string{mixedCaseShortID, "--title", "Edited by Short ID"}, &edited, &editErr); code != 0 {
		t.Fatalf("task edit by mixed-case Short ID exited %d: %s", code, &editErr)
	}
	detail, err := f.core.WorkflowClient().GetWorkflowTask(ctx, &taskpb.GetRequest{TaskId: &created.Summary.Id})
	if err != nil || detail.GetTask().GetSummary().GetTitle() != "Edited by Short ID" {
		t.Fatalf("Task after mixed-case edit = %v, %v", detail, err)
	}
	for _, project := range []string{f.other.ProjectKey, "ZZ", "."} {
		if code := taskEditSubcommand([]string{created.Summary.ShortId, "--project", project, "--title", "Edited by Short ID"}, &edited, &editErr); code != 0 {
			t.Fatalf("unique Task edit with --project %s exited %d: %s", project, code, &editErr)
		}
	}
	for _, ref := range []string{created.Summary.Id, created.Summary.ShortId} {
		var out, stderr bytes.Buffer
		if code := taskShowSubcommand([]string{ref, "--json"}, &out, &stderr); code != 0 {
			t.Fatalf("task show %s exited %d: %s", ref, code, &stderr)
		}
		var detail taskShowOutput
		if err := json.Unmarshal(out.Bytes(), &detail); err != nil || detail.Summary.ID != created.Summary.Id {
			t.Fatalf("task show %s returned %s (%v)", ref, &out, err)
		}
	}
	var out, stderr bytes.Buffer
	if code := taskListSubcommand(nil, &out, &stderr); code != 1 {
		t.Fatalf("task list exited %d: %s", code, &stderr)
	}
	projectKey := discoverSharedProject(t, f)
	stderr.Reset()
	if code := taskListSubcommand([]string{"--project", projectKey}, &out, &stderr); code != 0 {
		t.Fatalf("task list --project %s exited %d: %s", projectKey, code, &stderr)
	}
	out.Reset()
	stderr.Reset()
	if code := projectSubcommand([]string{f.a.CanonicalRoot, "--project", projectKey}, &out, &stderr); code != 0 || out.String() != f.a.ProjectKey+"\n" {
		t.Fatalf("project --project %s exited %d: output %q, diagnostics %s", projectKey, code, &out, &stderr)
	}
	out.Reset()
	stderr.Reset()
	if code := projectSubcommand([]string{t.TempDir(), "--project", projectKey}, &out, &stderr); code != 1 || out.Len() != 0 {
		t.Fatalf("project with unattached path exited %d: output %q, diagnostics %s", code, &out, &stderr)
	}
}

func TestTaskEditDisambiguatesCollidingShortIDs(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	ctx := t.Context()
	remote := f.core.WorkflowClient()
	create := func(projectID, title string) *taskpb.TaskSummary {
		t.Helper()
		linked, err := remote.CreateAndLinkWorkflowToProject(ctx, &workflowpb.CreateAndLinkProjectRequest{
			ProjectId: projectID, Name: title, DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
		})
		if err != nil {
			t.Fatal(err)
		}
		created, err := remote.CreateWorkflowTask(ctx, &taskpb.CreateRequest{
			ProjectId: projectID, WorkflowId: &linked.Workflow.Id, Title: title,
		})
		if err != nil {
			t.Fatal(err)
		}
		return created.Summary
	}
	first := create(f.a.ProjectID, "First")
	store := f.core.MetadataStore()
	if err := store.SetProjectKey(ctx, f.a.ProjectID, "RENAMED"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProjectKey(ctx, f.other.ProjectID, f.a.ProjectKey); err != nil {
		t.Fatal(err)
	}
	second := create(f.other.ProjectID, "Second")
	if first.ShortId != second.ShortId {
		t.Fatalf("Short IDs = %q and %q, want a collision", first.ShortId, second.ShortId)
	}
	checkTitle := func(id, want string) {
		t.Helper()
		result, err := remote.GetWorkflowTask(ctx, &taskpb.GetRequest{TaskId: &id})
		if err != nil || result.GetTask().GetSummary().GetTitle() != want {
			t.Fatalf("Task %s = %v, %v; want title %q", id, result, err, want)
		}
	}
	var out, stderr bytes.Buffer
	if code := taskEditSubcommand([]string{first.ShortId, "--title", "Edited"}, &out, &stderr); code != 1 {
		t.Fatalf("ambiguous edit exited %d: %s", code, &stderr)
	}
	checkTitle(first.Id, "First")
	checkTitle(second.Id, "Second")
	stderr.Reset()
	if code := taskEditSubcommand([]string{second.ShortId, "--project", f.a.ProjectKey, "--title", "Edited"}, &out, &stderr); code != 0 {
		t.Fatalf("disambiguated edit exited %d: %s", code, &stderr)
	}
	checkTitle(first.Id, "First")
	checkTitle(second.Id, "Edited")
}

func TestTaskShowReportsActualProjectFromAnyDirectory(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	ctx := t.Context()
	workflow, err := f.core.WorkflowClient().CreateAndLinkWorkflowToProject(ctx, &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: f.other.ProjectID, Name: "Review", DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := f.core.WorkflowClient().CreateWorkflowTask(ctx, &taskpb.CreateRequest{
		ProjectId: f.other.ProjectID, WorkflowId: &workflow.Workflow.Id, Title: "Review",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		root string
	}{
		{name: "different Project", root: f.a.CanonicalRoot},
		{name: "same Project", root: f.b.CanonicalRoot},
		{name: "unregistered Workspace", root: t.TempDir()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(tc.root)
			var out, stderr bytes.Buffer
			if code := taskShowSubcommand([]string{created.Summary.ShortId, "--json"}, &out, &stderr); code != 0 {
				t.Fatalf("task show exited %d: %s", code, &stderr)
			}
			var detail taskShowOutput
			if err := json.Unmarshal(out.Bytes(), &detail); err != nil || detail.Summary.ID != created.Summary.Id || detail.Project.GetProjectKey() != f.other.ProjectKey {
				t.Fatalf("task show returned %s (%v)", &out, err)
			}
			if stderr.Len() != 0 {
				t.Fatalf("unexpected task show notice: %s", &stderr)
			}
		})
	}
}

func TestTaskImportDirectsToProjectDiscoveryForSharedWorkspace(t *testing.T) {
	f := newWorktreeCommandFixture(t)
	if _, err := f.core.MetadataStore().AttachWorkspaceToProject(t.Context(), f.other.ProjectID, f.a.CanonicalRoot); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_TOKEN", "unused-before-project-resolution")
	var out, stderr bytes.Buffer
	if code := taskImportSubcommand([]string{"https://github.com/example/repo/issues/1"}, &out, &stderr); code != 1 {
		t.Fatalf("task import exited %d: %s", code, &stderr)
	}
	discoverSharedProject(t, f)
}

func discoverSharedProject(t *testing.T, f worktreeCommandFixture) string {
	t.Helper()
	var out, stderr bytes.Buffer
	if code := projectListSubcommand([]string{"--json"}, &out, &stderr); code != 0 {
		t.Fatalf("project list exited %d: %s", code, &stderr)
	}
	var projects []projectIdentityOutput
	if err := json.Unmarshal(out.Bytes(), &projects); err != nil {
		t.Fatal(err)
	}
	keys := make(map[string]string)
	for _, project := range projects {
		keys[project.ID] = project.Key
	}
	if keys[f.a.ProjectID] != f.a.ProjectKey || keys[f.other.ProjectID] != f.other.ProjectKey {
		t.Fatalf("project list omitted shared workspace projects: %v", keys)
	}
	return keys[f.a.ProjectID]
}

func taskShowFixture(t *testing.T) *taskpb.TaskDetail {
	t.Helper()
	workflowID := testsetup.WorkflowID(t, "task-show").String()
	return &taskpb.TaskDetail{
		Summary: &taskpb.TaskSummary{
			Id: "task-1", ShortId: "KNT-1", Title: "Task", ProjectId: "project-1", WorkflowId: workflowID,
			CreatedAt: timestamppb.New(time.UnixMilli(1)), UpdatedAt: timestamppb.New(time.UnixMilli(1)),
		},
		Project:  &taskpb.BoardProject{ProjectKey: "KNT", DisplayName: "Project", DefaultWorkspaceId: "workspace-1", AttachedWorkspaceCount: 1},
		Workflow: &taskpb.TaskWorkflowSummary{WorkflowId: workflowID, DisplayName: "Workflow", Version: 1},
		SourceWorkspace: &taskpb.TaskSourceWorkspace{
			WorkspaceId: "workspace-1", DisplayName: "Main", RootPath: "/workspace",
			Availability: projectpb.ProjectAvailability_PROJECT_AVAILABILITY_AVAILABLE,
		},
		Status:  taskContractStatus(taskpb.TaskStatusKind_TASK_STATUS_KIND_ACTIVE),
		Actions: &taskpb.TaskActions{}, Dependencies: &taskpb.TaskDependencies{},
	}
}

func taskShowJSONForTest(t *testing.T, task *taskpb.TaskDetail) []byte {
	t.Helper()
	output := taskShowOutputFromDetail(task)
	data, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestTaskShowJSONPRURL(t *testing.T) {
	for _, value := range []*string{proto.String("https://git.example/pull/1"), nil} {
		task := taskShowFixture(t)
		task.PrUrl = value
		var output map[string]json.RawMessage
		if err := json.Unmarshal(taskShowJSONForTest(t, task), &output); err != nil {
			t.Fatal(err)
		}
		raw, exists := output["pr_url"]
		if exists != (value != nil) {
			t.Fatalf("PR URL presence = %v", exists)
		}
		if value != nil {
			var url string
			if err := json.Unmarshal(raw, &url); err != nil || url != *value {
				t.Fatalf("PR URL = %q, %v", url, err)
			}
		}
	}
}

func TestTaskShowJSONIncludesCurrentNodesAndRetainedSessionCount(t *testing.T) {
	task := taskShowFixture(t)
	task.CurrentNodes = []*taskpb.AttentionCurrentNode{{NodeId: "node-1", SessionId: proto.String("session-1")}}
	task.RetainedSessionCount = 3
	var output struct {
		CurrentNodes []struct {
			NodeID string `json:"node_id"`
		} `json:"current_nodes"`
		RetainedSessionCount int `json:"retained_session_count"`
	}
	if err := json.Unmarshal(taskShowJSONForTest(t, task), &output); err != nil {
		t.Fatal(err)
	}
	if len(output.CurrentNodes) != 1 || output.CurrentNodes[0].NodeID != "node-1" || output.RetainedSessionCount != 3 {
		t.Fatalf("Task detail facts lost: %+v", output)
	}
}

func TestTaskShowJSONIncludesEffectiveCurrentNodeSelection(t *testing.T) {
	task := taskShowFixture(t)
	task.CurrentNodes = []*taskpb.AttentionCurrentNode{{
		NodeId: "node-1", EffectiveAssignee: proto.String("reviewer"), EffectiveThinking: proto.String("high"),
	}}
	var output struct {
		CurrentNodes []struct {
			Assignee *string `json:"effective_assignee"`
			Thinking *string `json:"effective_thinking"`
		} `json:"current_nodes"`
	}
	if err := json.Unmarshal(taskShowJSONForTest(t, task), &output); err != nil {
		t.Fatal(err)
	}
	if len(output.CurrentNodes) != 1 || output.CurrentNodes[0].Assignee == nil || *output.CurrentNodes[0].Assignee != "reviewer" ||
		output.CurrentNodes[0].Thinking == nil || *output.CurrentNodes[0].Thinking != "high" {
		t.Fatalf("effective selections lost: %+v", output)
	}
}

func TestTaskShowHumanOutputReportsEffectiveCurrentNodeSelection(t *testing.T) {
	task := taskShowFixture(t)
	task.CurrentNodes = []*taskpb.AttentionCurrentNode{{
		NodeId: "node-1", EffectiveAssignee: proto.String("reviewer"), EffectiveThinking: proto.String("high"),
	}}
	var output bytes.Buffer
	if err := writeTaskDetail(&output, task); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output.Bytes(), []byte("reviewer")) || !bytes.Contains(output.Bytes(), []byte("high")) {
		t.Fatalf("effective selections missing: %q", output.String())
	}
}

func TestTaskShowHumanOutputReportsRetainedSessionsWithoutDuplicatingCurrentNodeIdentity(t *testing.T) {
	task := taskShowFixture(t)
	task.CurrentNodes = []*taskpb.AttentionCurrentNode{{NodeId: "node-1", SessionId: proto.String("session-1")}}
	task.LiveSessions = []*taskpb.LiveSession{{SessionId: "session-1", NodeDisplayName: "Agent"}}
	task.RetainedSessionCount = 3
	var output bytes.Buffer
	if err := writeTaskDetail(&output, task); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output.Bytes(), []byte("Current session: session-1\n")) ||
		!bytes.Contains(output.Bytes(), []byte("Retained sessions: 3\n")) || bytes.Contains(output.Bytes(), []byte("node-1")) {
		t.Fatalf("Session presentation = %q", output.String())
	}
}

func TestTaskShowHumanOutputUsesSharedDependencySections(t *testing.T) {
	task := taskShowFixture(t)
	task.Dependencies = &taskpb.TaskDependencies{
		BlockerCount: 1, UnsatisfiedBlockerCount: 1,
		Directions: []*taskpb.DependencyDirectionProjection{{
			Direction: taskpb.DependencyDirection_DEPENDENCY_DIRECTION_BLOCKED_BY, TotalCount: 1, UnsatisfiedCount: proto.Int32(1),
			Items: []*taskpb.DependencyItem{{
				TaskId: "task-2", ShortId: "KNT-2", Title: "Foundation", WorkflowId: task.Summary.WorkflowId,
				Status:       taskContractStatus(taskpb.TaskStatusKind_TASK_STATUS_KIND_ACTIVE),
				Satisfaction: taskpb.DependencySatisfaction_DEPENDENCY_SATISFACTION_UNSATISFIED.Enum(),
			}},
		}},
	}
	var output bytes.Buffer
	if err := writeTaskDetail(&output, task); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(output.Bytes(), []byte("Blocked by:\nKNT-2: Foundation (active)\n")) {
		t.Fatalf("dependency sections = %q", output.String())
	}
}

func TestTaskShowJSONIncludesAggregateDependenciesOnlyWhenNonzero(t *testing.T) {
	task := taskShowFixture(t)
	task.Dependencies = &taskpb.TaskDependencies{
		BlockerCount: 2, UnsatisfiedBlockerCount: 1, DirectlyBlockedTaskCount: 3,
		Directions: []*taskpb.DependencyDirectionProjection{{
			Direction: taskpb.DependencyDirection_DEPENDENCY_DIRECTION_BLOCKS,
			Items:     []*taskpb.DependencyItem{{TaskId: "must-not-leak"}},
		}},
	}
	data := taskShowJSONForTest(t, task)
	var output struct {
		Dependencies map[string]int `json:"dependencies"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Dependencies) != 3 || output.Dependencies["blocker_count"] != 2 ||
		output.Dependencies["unsatisfied_blocker_count"] != 1 || output.Dependencies["blocked_task_count"] != 3 {
		t.Fatalf("dependency counts = %s", data)
	}
	if bytes.Contains(data, []byte("directions")) || bytes.Contains(data, []byte("must-not-leak")) {
		t.Fatalf("Task Show leaked dependency entries: %s", data)
	}
	if bytes.Contains(taskShowJSONForTest(t, taskShowFixture(t)), []byte(`"dependencies"`)) {
		t.Fatal("empty dependency counts were emitted")
	}
}
