package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"core/shared/apicontract"
	"core/shared/config"
	"core/shared/protoapi"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type taskSelectorCapture struct {
	apicontract.WorkflowService
	target *sharedpb.SessionSelector
}

type taskApprovalSelectorCapture struct {
	apicontract.WorkflowService
	request *taskpb.ApproveRequest
}

type ambiguousTaskApprovalCapture struct {
	apicontract.WorkflowService
	getRequests  []*taskpb.GetRequest
	approveCalls int
}

func (s *ambiguousTaskApprovalCapture) GetWorkflowTask(
	_ context.Context,
	req *taskpb.GetRequest,
) (*taskpb.GetSuccess, error) {
	s.getRequests = append(s.getRequests, proto.Clone(req).(*taskpb.GetRequest))
	if req.ProjectId == nil {
		return nil, serverapi.ErrWorkflowTaskShortIDAmbiguous
	}
	return &taskpb.GetSuccess{Task: &taskpb.TaskDetail{
		Summary: &taskpb.TaskSummary{Id: uuid.NewString(), ShortId: req.GetShortId()},
	}}, nil
}

func (s *ambiguousTaskApprovalCapture) ApproveWorkflowTask(
	context.Context,
	*taskpb.ApproveRequest,
) (*taskpb.ApproveSuccess, error) {
	s.approveCalls++
	return nil, errors.New("unexpected approval request")
}

func (s *taskApprovalSelectorCapture) ApproveWorkflowTask(
	ctx context.Context,
	req *taskpb.ApproveRequest,
) (*taskpb.ApproveSuccess, error) {
	s.request = proto.Clone(req).(*taskpb.ApproveRequest)
	return s.WorkflowService.ApproveWorkflowTask(ctx, req)
}

func (s *taskSelectorCapture) InterruptWorkflowTask(ctx context.Context, req *taskpb.InterruptRequest) (*emptypb.Empty, error) {
	s.target = req.SessionId
	return s.WorkflowService.InterruptWorkflowTask(ctx, req)
}

func (s *taskSelectorCapture) CompleteWorkflowTask(ctx context.Context, req *taskpb.CompleteRequest) (*taskpb.CompleteSuccess, error) {
	s.target = req.SessionId
	return s.WorkflowService.CompleteWorkflowTask(ctx, req)
}

func TestWorkflowCommandsSubmitNormalizedSessionSelectors(t *testing.T) {
	fixture := newWorktreeCommandFixture(t)
	service := fixture.core.WorkflowClient()
	created, err := service.CreateAndLinkWorkflowToProject(t.Context(), &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: fixture.a.ProjectID, Name: "Selectors", DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := service.CreateWorkflowTask(t.Context(), &taskpb.CreateRequest{
		ProjectId: fixture.a.ProjectID, WorkflowId: proto.String(created.Workflow.Id), Title: "Selector target",
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := fixture.core.MetadataStore().ResolvePersistedSession(t.Context(), fixture.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	capture := &taskSelectorCapture{WorkflowService: service}
	useTaskLifecycleCommandGateway(t, fixture, capture, nil)
	for _, input := range []string{fixture.sessionID, record.ShortID.String(), "000" + record.ShortID.String(), "9007199254740991"} {
		for _, command := range []string{"interrupt", "complete"} {
			t.Run(command+"/"+input, func(t *testing.T) {
				capture.target = nil
				var stdout, stderr bytes.Buffer
				var code int
				if command == "interrupt" {
					code = taskInterruptSubcommand([]string{task.Summary.Id, "--session", input}, &stdout, &stderr)
				} else {
					code = taskCompleteSubcommand([]string{"--force", "--session", input}, &stdout, &stderr)
				}
				// This Session has no Workflow execution or Task association.
				if code != 1 || capture.target == nil {
					t.Fatalf("exit %d, target %+v, stderr %s", code, capture.target, stderr.String())
				}
				target := protoapi.SessionSelectorFromProto(capture.target)
				expected, err := runtimeids.ParseSessionSelector(input)
				if err != nil {
					t.Fatal(err)
				}
				if target != expected {
					t.Fatalf("target %s, expected %s", target, expected)
				}
			})
		}
	}
	for _, args := range [][]string{
		{"--force"},
		{"--force", "--session", record.ShortID.String(), "--task", task.Summary.Id},
	} {
		capture.target = nil
		var stdout, stderr bytes.Buffer
		if code := taskCompleteSubcommand(args, &stdout, &stderr); code != 2 || capture.target != nil {
			t.Fatalf("invalid completion selectors: exit %d, target %+v, stderr %s", code, capture.target, stderr.String())
		}
	}
	agentID, _ := saveTaskMoveTestGraph(t, service, created.Workflow.Id, "agent")
	taskID, err := runtimeids.ParseTaskID(task.Summary.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.core.MetadataStore().DB().ExecContext(t.Context(), "UPDATE sessions SET task_id = ? WHERE id = ?", taskID, fixture.sessionID); err != nil {
		t.Fatal(err)
	}
	agentBlob, err := runtimeids.GraphEntityIDBlob(agentID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.core.MetadataStore().DB().ExecContext(t.Context(), "UPDATE task_current_nodes SET node_id = ?, effective_assignee = ?, assignee_origin = 'configured_fallback' WHERE task_id = ?", agentBlob, config.DefaultSubagentRole, taskID); err != nil {
		t.Fatal(err)
	}
	for _, selectorArgs := range [][]string{
		{"--session", " " + record.ShortID.String() + " "},
		{"--session= " + record.ShortID.String() + " "},
	} {
		capture.target = nil
		var stdout, stderr bytes.Buffer
		args := append([]string{"--force", "--transition", "done"}, selectorArgs...)
		if code := taskCompleteSubcommand(args, &stdout, &stderr); code == 0 || capture.target != nil {
			t.Fatalf("padded completion selector reached eligible Task: exit %d, target %v, stderr %s", code, capture.target, stderr.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if code := taskCompleteSubcommand([]string{"--force", "--transition", "done", "--session", "000" + record.ShortID.String()}, &stdout, &stderr); code != 0 {
		t.Fatalf("valid completion after rejected whitespace: exit %d, stderr %s", code, stderr.String())
	}
}

func TestTaskApproveTrimsWorkflowKeySelectorsBeforeSending(t *testing.T) {
	fixture := newWorktreeCommandFixture(t)
	service := fixture.core.WorkflowClient()
	created, err := service.CreateAndLinkWorkflowToProject(t.Context(), &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: fixture.a.ProjectID, Name: "Approval selectors",
		DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := service.CreateWorkflowTask(t.Context(), &taskpb.CreateRequest{
		ProjectId: fixture.a.ProjectID, WorkflowId: proto.String(created.Workflow.Id), Title: "Selector target",
	})
	if err != nil {
		t.Fatal(err)
	}
	capture := &taskApprovalSelectorCapture{WorkflowService: service}
	useTaskLifecycleCommandGateway(t, fixture, capture, nil)

	var stdout, stderr bytes.Buffer
	code := taskApproveSubcommand(
		[]string{task.Summary.Id, "--transition", " review_ready ", "--from", " review "},
		&stdout,
		&stderr,
	)
	if code != 1 || capture.request == nil {
		t.Fatalf("approve exit=%d request=%+v stdout=%q stderr=%q", code, capture.request, stdout.String(), stderr.String())
	}
	target := capture.request.GetTask()
	if target == nil || target.TransitionKey == nil || *target.TransitionKey != "review_ready" ||
		target.SourceNodeKey == nil || *target.SourceNodeKey != "review" {
		t.Fatalf("approval selectors = %+v, want trimmed Transition and source Node keys", target)
	}
}

func TestTaskApproveRequiresProjectForAmbiguousShortID(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	fixture := newWorktreeCommandFixture(t)
	capture := &ambiguousTaskApprovalCapture{WorkflowService: fixture.core.WorkflowClient()}
	useTaskLifecycleCommandGateway(t, fixture, capture, nil)

	var stdout, stderr bytes.Buffer
	code := taskApproveSubcommand([]string{"KNT-1"}, &stdout, &stderr)
	if code != 1 || capture.approveCalls != 0 {
		t.Fatalf("approve exit=%d calls=%d stdout=%q stderr=%q", code, capture.approveCalls, stdout.String(), stderr.String())
	}
	if len(capture.getRequests) != 1 || capture.getRequests[0].ProjectId != nil ||
		capture.getRequests[0].GetShortId() != "KNT-1" {
		t.Fatalf("ambiguous Task lookup requests = %+v", capture.getRequests)
	}
}

func saveTaskMoveTestGraph(
	t *testing.T,
	service apicontract.WorkflowService,
	workflowID string,
	agentKey string,
) (agentID string, terminalID string) {
	t.Helper()
	definition, err := service.GetWorkflow(t.Context(), &workflowpb.GetRequest{WorkflowId: workflowID})
	if err != nil {
		t.Fatal(err)
	}
	graph := protoapi.WorkflowGraphDraftFromDefinition(definition.Definition)
	var startID string
	for _, node := range graph.Nodes {
		switch node.Kind {
		case workflowpb.NodeKind_WORKFLOW_NODE_KIND_START:
			startID = node.Id
		case workflowpb.NodeKind_WORKFLOW_NODE_KIND_TERMINAL:
			terminalID = node.Id
			node.Key = "done"
			node.DisplayName = "Done"
		}
	}
	agentID, groupID, startGroupID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	graph.Nodes = append(graph.Nodes, &workflowpb.GraphDraftNode{
		Id: agentID, Key: agentKey, Kind: workflowpb.NodeKind_WORKFLOW_NODE_KIND_AGENT,
		DisplayName: "Agent", SubagentRole: proto.String(config.DefaultSubagentRole),
	})
	graph.TransitionGroups = append(graph.TransitionGroups,
		&workflowpb.GraphDraftTransitionGroup{Id: startGroupID, SourceNodeId: startID, TransitionId: "start", DisplayName: "Start"},
		&workflowpb.GraphDraftTransitionGroup{Id: groupID, SourceNodeId: agentID, TransitionId: "done", DisplayName: "Done"},
	)
	graph.Edges = append(graph.Edges,
		&workflowpb.GraphDraftEdge{
			Id: uuid.NewString(), TransitionGroupId: startGroupID, Key: "start", TargetNodeId: agentID,
			AssigneeSelection: workflowpb.AssigneeSelection_WORKFLOW_ASSIGNEE_SELECTION_CONFIGURED,
			ThinkingSelection: workflowpb.ThinkingSelection_WORKFLOW_THINKING_SELECTION_CONFIGURED,
			ContextMode:       workflowpb.ContextMode_WORKFLOW_CONTEXT_MODE_NEW_SESSION, PromptTemplate: "Work",
			ContextSource: &workflowpb.GraphDraftContextSource{Kind: workflowpb.ContextSourceKind_WORKFLOW_CONTEXT_SOURCE_KIND_IMMEDIATE_SOURCE},
		},
		&workflowpb.GraphDraftEdge{
			Id: uuid.NewString(), TransitionGroupId: groupID, Key: "done", TargetNodeId: terminalID,
			AssigneeSelection: workflowpb.AssigneeSelection_WORKFLOW_ASSIGNEE_SELECTION_CONFIGURED,
			ThinkingSelection: workflowpb.ThinkingSelection_WORKFLOW_THINKING_SELECTION_CONFIGURED,
			ContextMode:       workflowpb.ContextMode_WORKFLOW_CONTEXT_MODE_NEW_SESSION,
			ContextSource:     &workflowpb.GraphDraftContextSource{Kind: workflowpb.ContextSourceKind_WORKFLOW_CONTEXT_SOURCE_KIND_IMMEDIATE_SOURCE},
		},
	)
	saved, err := service.SaveWorkflowGraph(t.Context(), &workflowpb.GraphSaveRequest{
		WorkflowId: workflowID, ExpectedVersion: definition.Definition.Workflow.Version, Graph: graph,
	})
	if err != nil || !saved.Saved {
		t.Fatalf("Task move fixture graph: %v, %v", saved, err)
	}
	for _, result := range saved.ValidationResults {
		if !result.Result.Valid {
			t.Fatalf("Task move fixture validation: %v", result)
		}
	}
	validated, err := service.ValidateWorkflow(t.Context(), &workflowpb.ValidateRequest{
		WorkflowId: workflowID, Mode: workflowpb.ValidationMode_WORKFLOW_VALIDATION_MODE_EXECUTION.Enum(),
	})
	if err != nil || !validated.Valid {
		t.Fatalf("Task move fixture execution validation: %v, %v", validated, err)
	}
	return agentID, terminalID
}
