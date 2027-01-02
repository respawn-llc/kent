package main

import (
	"bytes"
	"testing"

	"core/shared/apicontract"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"google.golang.org/protobuf/proto"
)

func TestTaskMoveResolvesDestinationKeyInTaskWorkflow(t *testing.T) {
	fixture := newTaskMoveCommandFixture(t)

	var stdout, stderr bytes.Buffer
	if code := taskMoveSubcommand([]string{fixture.taskID, "done"}, &stdout, &stderr); code != 0 {
		t.Fatalf("task move by key exited %d: stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	detail, err := fixture.service.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: &fixture.taskID})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Task.Summary.WorkflowId != fixture.workflowID {
		t.Fatalf("moved Task Workflow = %q, want %q", detail.Task.Summary.WorkflowId, fixture.workflowID)
	}
	if len(detail.Task.CurrentNodes) != 1 || detail.Task.CurrentNodes[0].NodeId != fixture.terminalID {
		t.Fatalf("moved Task Current Nodes = %+v, want Terminal %q", detail.Task.CurrentNodes, fixture.terminalID)
	}
}

func TestTaskMoveRejectsDestinationWithoutExactKey(t *testing.T) {
	fixture := newTaskMoveCommandFixture(t)
	before, err := fixture.service.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: &fixture.taskID})
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Task.CurrentNodes) != 1 {
		t.Fatalf("starting Task Current Nodes = %+v, want one Backlog node", before.Task.CurrentNodes)
	}
	startNodeID := before.Task.CurrentNodes[0].NodeId
	for _, destination := range []string{"unknown-key", "Done", "review"} {
		t.Run(destination, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := taskMoveSubcommand([]string{fixture.taskID, destination}, &stdout, &stderr); code != 1 {
				t.Fatalf("task move to %q exited %d: stdout=%q stderr=%q", destination, code, stdout.String(), stderr.String())
			}
			after, err := fixture.service.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: &fixture.taskID})
			if err != nil {
				t.Fatal(err)
			}
			if after.Task.Summary.WorkflowId != fixture.workflowID ||
				len(after.Task.CurrentNodes) != 1 ||
				after.Task.CurrentNodes[0].NodeId != startNodeID {
				t.Fatalf("failed move to %q changed Task position: %+v", destination, after.Task)
			}
		})
	}
}

type taskMoveCommandFixture struct {
	service    apicontract.WorkflowService
	taskID     string
	workflowID string
	terminalID string
}

func newTaskMoveCommandFixture(t *testing.T) taskMoveCommandFixture {
	t.Helper()
	fixture := newWorktreeCommandFixture(t)
	service := fixture.core.WorkflowClient()
	defaultWorkflow, err := service.CreateAndLinkWorkflowToProject(t.Context(), &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: fixture.a.ProjectID, Name: "Default move workflow",
		DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	taskWorkflow, err := service.CreateAndLinkWorkflowToProject(t.Context(), &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: fixture.a.ProjectID, Name: "Task move workflow",
		DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_NEVER.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetDefaultProjectWorkflowLink(t.Context(), &workflowpb.SetDefaultProjectLinkRequest{
		ProjectId: fixture.a.ProjectID, WorkflowId: defaultWorkflow.Workflow.Id,
	}); err != nil {
		t.Fatal(err)
	}
	_, defaultTerminalID := saveTaskMoveTestGraph(t, service, defaultWorkflow.Workflow.Id, "review")
	_, taskTerminalID := saveTaskMoveTestGraph(t, service, taskWorkflow.Workflow.Id, "check")
	if defaultTerminalID == taskTerminalID {
		t.Fatal("linked Workflows share a Terminal Node identity")
	}
	task, err := service.CreateWorkflowTask(t.Context(), &taskpb.CreateRequest{
		ProjectId: fixture.a.ProjectID, WorkflowId: proto.String(taskWorkflow.Workflow.Id), Title: "Move by visible key",
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.Summary.WorkflowId != taskWorkflow.Workflow.Id {
		t.Fatalf("created Task Workflow = %q, want %q", task.Summary.WorkflowId, taskWorkflow.Workflow.Id)
	}
	return taskMoveCommandFixture{
		service: service, taskID: task.Summary.Id, workflowID: taskWorkflow.Workflow.Id, terminalID: taskTerminalID,
	}
}
