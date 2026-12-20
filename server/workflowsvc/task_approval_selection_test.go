package workflowsvc

import (
	"context"
	"errors"
	"testing"

	"core/internal/testharness/workflowfixture"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/protoapi"
	definitionpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
)

type pendingApprovalErrorExecution struct {
	taskExecution
	err error
}

func (e pendingApprovalErrorExecution) ApplyPendingApproval(
	context.Context,
	workflow.ApprovalID,
) (workflowstore.PendingApprovalApplyResult, error) {
	return workflowstore.PendingApprovalApplyResult{}, e.err
}

func TestApproveWorkflowTaskWithoutPendingApprovalFailsWithoutMutation(t *testing.T) {
	ctx, service, binding := newWorkflowServiceTestContext(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)

	before, err := service.readModels.TaskDetail.GetTask(ctx, task.Task.Id)
	if err != nil {
		t.Fatalf("GetTask before approval: %v", err)
	}
	beforeNodes, err := service.store.ListCurrentNodes(ctx, workflow.TaskID(task.Task.Id))
	if err != nil {
		t.Fatalf("ListCurrentNodes before approval: %v", err)
	}

	_, err = service.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{
			TaskId: task.Task.Id,
		}},
	})
	var selection *serverapi.WorkflowTaskApprovalSelectionError
	if !errors.As(err, &selection) ||
		selection.Details.GetReason() != taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_PENDING {
		t.Fatalf("ApproveWorkflowTask error = %v, want no-pending selection error", err)
	}

	after, err := service.readModels.TaskDetail.GetTask(ctx, task.Task.Id)
	if err != nil {
		t.Fatalf("GetTask after approval: %v", err)
	}
	afterNodes, err := service.store.ListCurrentNodes(ctx, workflow.TaskID(task.Task.Id))
	if err != nil {
		t.Fatalf("ListCurrentNodes after approval: %v", err)
	}
	if before.Status.GetKind() != after.Status.GetKind() || len(beforeNodes) != len(afterNodes) {
		t.Fatalf("Task changed after rejected approval: before=%+v nodes=%+v; after=%+v nodes=%+v",
			before.Status, beforeNodes, after.Status, afterNodes)
	}
	for index, node := range beforeNodes {
		if !node.Reference.Equal(afterNodes[index].Reference) {
			t.Fatalf("Current Node %d changed after rejected approval: %v -> %v",
				index, node.Reference, afterNodes[index].Reference)
		}
	}
}

func TestApproveWorkflowTaskReportsMissingTaskSeparatelyFromNoPendingApproval(t *testing.T) {
	ctx, service, _ := newWorkflowServiceTestContext(t)
	_, err := service.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{TaskId: "missing-task"}},
	})
	var selection *serverapi.WorkflowTaskApprovalSelectionError
	if !errors.Is(err, serverapi.ErrWorkflowTaskNotFound) || errors.As(err, &selection) {
		t.Fatalf("ApproveWorkflowTask error = %v, want Task-not-found lookup error", err)
	}
}

func TestApproveWorkflowTaskSelectsSolePendingApproval(t *testing.T) {
	ctx, service, taskID, workflowID, _ := createSinglePendingApprovalTask(t)
	response, err := service.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{TaskId: taskID}},
	})
	if err != nil {
		t.Fatalf("ApproveWorkflowTask: %v", err)
	}
	if response.GetApplied() == nil || response.GetApplied().TaskId != taskID {
		t.Fatalf("ApproveWorkflowTask response = %+v", response)
	}
	pending, err := service.store.ListPendingApprovals(ctx, workflow.TaskID(taskID))
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending Approvals after approval = %+v, err = %v", pending, err)
	}
	currentNodes, err := service.store.ListCurrentNodes(ctx, workflow.TaskID(taskID))
	definition := getWorkflowGraphAtomicDefinition(t, ctx, service, workflowID)
	if err != nil || len(currentNodes) != 1 ||
		string(currentNodes[0].Reference.NodeID) != workflowServiceNodeIDByKey(t, definition, "implement") {
		t.Fatalf("Current Nodes after approval = %+v, err = %v", currentNodes, err)
	}
}

func TestApproveWorkflowTaskReportsPinnedApprovalAsNoLongerPending(t *testing.T) {
	ctx, service, taskID, _, approval := createSinglePendingApprovalTask(t)
	service.currentNodeExecution = pendingApprovalErrorExecution{
		taskExecution: service.currentNodeExecution,
		err:           workflowstore.ErrPendingApprovalNotFound,
	}

	response, err := service.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{TaskId: taskID}},
	})
	var selection *serverapi.WorkflowTaskApprovalSelectionError
	if response != nil || !errors.As(err, &selection) ||
		selection.Details.GetReason() != taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_LONGER_PENDING {
		t.Fatalf("ApproveWorkflowTask = %+v, err = %v; want no-longer-pending selection error", response, err)
	}
	pending, err := service.store.ListPendingApprovals(ctx, workflow.TaskID(taskID))
	if err != nil || len(pending) != 1 || pending[0].ID != approval.ID {
		t.Fatalf("pending Approval after stale application = %+v, err = %v; want unchanged pinned gate", pending, err)
	}
}

func TestApproveWorkflowTaskCanSelectApprovalWhenTaskPresentationIsUnavailable(t *testing.T) {
	ctx, service, taskID, _, _ := createSinglePendingApprovalTask(t)
	service.readModels.TaskDetail = currentNodeCompletionUnavailableTaskDetail{}

	response, err := service.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{TaskId: taskID}},
	})
	if err != nil {
		t.Fatalf("ApproveWorkflowTask: %v", err)
	}
	if response.GetApplied() == nil || response.GetApplied().TaskId != taskID {
		t.Fatalf("ApproveWorkflowTask response = %+v; want applied Approval", response)
	}
}

func TestApproveWorkflowTaskRejectsAmbiguousParallelApprovals(t *testing.T) {
	ctx, service, taskID, _, beforePending := createParallelPendingApprovalTask(t)
	beforeNodes, err := service.store.ListCurrentNodes(ctx, workflow.TaskID(taskID))
	if err != nil {
		t.Fatalf("ListCurrentNodes before approval: %v", err)
	}
	_, err = service.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{TaskId: taskID}},
	})
	var selection *serverapi.WorkflowTaskApprovalSelectionError
	if !errors.As(err, &selection) ||
		selection.Details.GetReason() != taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_AMBIGUOUS {
		t.Fatalf("ApproveWorkflowTask error = %v, want ambiguous selection error", err)
	}
	if len(selection.Details.Candidates) != 2 {
		t.Fatalf("ambiguous candidate keys = %+v, want both pending gates", selection.Details.Candidates)
	}
	candidateSources := map[string]bool{}
	for _, candidate := range selection.Details.Candidates {
		if candidate.SourceNodeKey != nil {
			candidateSources[*candidate.SourceNodeKey] = true
		}
	}
	if !candidateSources["a"] || !candidateSources["b"] {
		t.Fatalf("ambiguous source Node keys = %v, want canonical a and b", candidateSources)
	}

	afterPending, err := service.store.ListPendingApprovals(ctx, workflow.TaskID(taskID))
	if err != nil || len(afterPending) != len(beforePending) {
		t.Fatalf("pending Approvals after rejected selection = %+v, err = %v", afterPending, err)
	}
	for index, approval := range beforePending {
		if approval.ID != afterPending[index].ID {
			t.Fatalf("pending Approval %d changed after rejected selection: %s -> %s",
				index, approval.ID, afterPending[index].ID)
		}
	}
	afterNodes, err := service.store.ListCurrentNodes(ctx, workflow.TaskID(taskID))
	if err != nil || len(afterNodes) != len(beforeNodes) {
		t.Fatalf("Current Nodes after rejected selection = %+v, err = %v", afterNodes, err)
	}
	for index, node := range beforeNodes {
		if !node.Reference.Equal(afterNodes[index].Reference) {
			t.Fatalf("Current Node %d changed after rejected selection: %v -> %v",
				index, node.Reference, afterNodes[index].Reference)
		}
	}
}

func TestApproveWorkflowTaskSelectsMatchingParallelApprovalBeforeJoin(t *testing.T) {
	ctx, service, taskID, workflowID, beforePending := createParallelPendingApprovalTask(t)
	var expectedPending workflow.ApprovalID
	var expectedSource workflow.CurrentNodeReference
	for _, approval := range beforePending {
		if approval.Transition.Group.TransitionID == "join_b" {
			expectedPending = approval.ID
			expectedSource = approval.Source
		}
	}
	if expectedPending == "" {
		t.Fatal("parallel Approval for join_b is missing")
	}

	response, err := service.ApproveWorkflowTask(ctx, &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{
			TaskId: taskID, TransitionKey: proto.String("join_a"), SourceNodeKey: proto.String("a"),
		}},
	})
	if err != nil {
		t.Fatalf("ApproveWorkflowTask: %v", err)
	}
	applied := response.GetApplied()
	definition := getWorkflowGraphAtomicDefinition(t, ctx, service, workflowID)
	advanceNodeID := workflowServiceNodeIDByKey(t, definition, "a_next")
	if applied == nil || applied.TaskId != taskID || len(applied.CurrentNodes) != 1 ||
		applied.CurrentNodes[0].NodeId != advanceNodeID {
		t.Fatalf("ApproveWorkflowTask outcome = %+v; want the selected branch's next Node", response)
	}

	pending, err := service.store.ListPendingApprovals(ctx, workflow.TaskID(taskID))
	if err != nil || len(pending) != 1 || pending[0].ID != expectedPending ||
		pending[0].Transition.Group == nil || pending[0].Transition.Group.TransitionID != "join_b" {
		t.Fatalf("pending Approval after selected Join arrival = %+v, err = %v", pending, err)
	}
	joinArrival, err := workflowfixture.CompleteCurrentNode(t, ctx, service.metadata, service.store, workflowstore.CurrentNodeCompletionRequest{
		Source:       workflowServiceCurrentNodeReference(t, workflow.TaskID(taskID), applied.CurrentNodes[0]),
		TransitionID: "arrive_join_a",
	})
	if err != nil || joinArrival.PendingApproval != nil {
		t.Fatalf("CompleteCurrentNode into Join = %+v, err = %v; want the existing automatic Join arrival", joinArrival, err)
	}
	currentNodes, err := service.store.ListCurrentNodes(ctx, workflow.TaskID(taskID))
	if err != nil || len(currentNodes) != 1 || !currentNodes[0].Reference.Equal(expectedSource) {
		t.Fatalf("Current Nodes after selected branch reaches Join = %+v, err = %v; want only the sibling branch", currentNodes, err)
	}
	pending, err = service.store.ListPendingApprovals(ctx, workflow.TaskID(taskID))
	if err != nil || len(pending) != 1 || pending[0].ID != expectedPending {
		t.Fatalf("pending Approval after selected branch reaches Join = %+v, err = %v", pending, err)
	}
}

func createSinglePendingApprovalTask(
	t *testing.T,
) (context.Context, *Service, string, runtimeids.WorkflowID, workflow.PendingApproval) {
	t.Helper()
	ctx, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	requireWorkflowServiceEdgeApproval(t, ctx, service, workflowID, "next")
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createWorkflowServiceTask(t, ctx, service, &taskpb.CreateRequest{
		ProjectId: binding.ProjectID, WorkflowId: proto.String(workflowID.String()), Title: "Approve selected transition", LabelIds: []string{},
	})
	started := startWorkflowServiceTask(t, ctx, service, task.Task.Id)
	source := workflowServiceCurrentNodeReference(t, workflow.TaskID(task.Task.Id), started.CurrentNodes[0])
	completed, err := workflowfixture.CompleteCurrentNode(t, ctx, metadataStore, service.store, workflowstore.CurrentNodeCompletionRequest{
		Source: source, TransitionID: "next", OutputValues: map[string]string{"prior_summary": "ready"},
	})
	if err != nil || completed.PendingApproval == nil {
		t.Fatalf("CompleteCurrentNode = %+v, err = %v; want pending Approval", completed, err)
	}
	return ctx, service, task.Task.Id, workflowID, *completed.PendingApproval
}

func createParallelPendingApprovalTask(
	t *testing.T,
) (context.Context, *Service, string, runtimeids.WorkflowID, []workflow.PendingApproval) {
	t.Helper()
	ctx, service, workflowID, binding := newWorkflowGraphAtomicFanOutFixture(t)
	configureParallelApprovalTargetsBeforeJoin(t, ctx, service, workflowID)
	requireWorkflowServiceEdgeApproval(t, ctx, service, workflowID, "join_a")
	requireWorkflowServiceEdgeApproval(t, ctx, service, workflowID, "join_b")
	requireWorkflowServiceEdgeApproval(t, ctx, service, workflowID, "join_a_edge")
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createWorkflowServiceTask(t, ctx, service, &taskpb.CreateRequest{
		ProjectId: binding.ProjectID, WorkflowId: proto.String(workflowID.String()), Title: "Resolve parallel approvals", LabelIds: []string{},
	})
	started := startWorkflowServiceTask(t, ctx, service, task.Task.Id)
	taskID := workflow.TaskID(task.Task.Id)
	planSource := workflowServiceCurrentNodeReference(t, taskID, started.CurrentNodes[0])
	split, err := workflowfixture.CompleteCurrentNode(t, ctx, service.metadata, service.store, workflowstore.CurrentNodeCompletionRequest{
		Source: planSource, TransitionID: "split",
	})
	if err != nil {
		t.Fatalf("CompleteCurrentNode split = %+v, err = %v", split, err)
	}
	currentNodes, err := service.store.ListCurrentNodes(ctx, taskID)
	if err != nil || len(currentNodes) != 2 {
		t.Fatalf("Current Nodes after fan-out = %+v, err = %v", currentNodes, err)
	}
	definition := getWorkflowGraphAtomicDefinition(t, ctx, service, workflowID)
	for _, currentNode := range currentNodes {
		node := workflowServiceNodeByID(t, definition, string(currentNode.Reference.NodeID))
		completed, err := workflowfixture.CompleteCurrentNode(t, ctx, service.metadata, service.store, workflowstore.CurrentNodeCompletionRequest{
			Source: currentNode.Reference, TransitionID: "join_" + node.Key,
		})
		if err != nil || completed.PendingApproval == nil {
			t.Fatalf("CompleteCurrentNode %s = %+v, err = %v; want pending Approval", node.Key, completed, err)
		}
	}
	pending, err := service.store.ListPendingApprovals(ctx, taskID)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending parallel Approvals = %+v, err = %v", pending, err)
	}
	return ctx, service, task.Task.Id, workflowID, pending
}

func configureParallelApprovalTargetsBeforeJoin(
	t *testing.T,
	ctx context.Context,
	service *Service,
	workflowID runtimeids.WorkflowID,
) {
	t.Helper()
	before := getWorkflowGraphAtomicDefinition(t, ctx, service, workflowID)
	graph := protoapi.WorkflowGraphDraftFromDefinition(before)
	for _, node := range graph.Nodes {
		if node.Key == "a" {
			node.Key = " a "
			break
		}
	}
	nodeAID := workflowServiceGraphEntityID("node-a-next-" + workflowID.String())
	nodeBID := workflowServiceGraphEntityID("node-b-next-" + workflowID.String())
	graph.Nodes = append(graph.Nodes,
		&definitionpb.GraphDraftNode{
			Id: nodeAID, Key: "a_next", Kind: definitionpb.NodeKind_WORKFLOW_NODE_KIND_AGENT,
			DisplayName: "A next", SubagentRole: proto.String("coder"),
		},
		&definitionpb.GraphDraftNode{
			Id: nodeBID, Key: "b_next", Kind: definitionpb.NodeKind_WORKFLOW_NODE_KIND_AGENT,
			DisplayName: "B next", SubagentRole: proto.String("coder"),
		},
	)
	for _, edge := range graph.Edges {
		switch edge.Key {
		case "join_a":
			edge.TargetNodeId = nodeAID
			edge.PromptTemplate = "Continue branch A."
		case "join_b":
			edge.TargetNodeId = nodeBID
			edge.PromptTemplate = "Continue branch B."
		}
	}
	groupAJoinID := workflowServiceGraphEntityID("group-a-next-join-" + workflowID.String())
	groupBJoinID := workflowServiceGraphEntityID("group-b-next-join-" + workflowID.String())
	graph.TransitionGroups = append(graph.TransitionGroups,
		&definitionpb.GraphDraftTransitionGroup{
			Id: groupAJoinID, SourceNodeId: nodeAID, TransitionId: "arrive_join_a", DisplayName: "Arrive at Join A",
		},
		&definitionpb.GraphDraftTransitionGroup{
			Id: groupBJoinID, SourceNodeId: nodeBID, TransitionId: "arrive_join_b", DisplayName: "Arrive at Join B",
		},
	)
	joinID := workflowServiceNodeIDByKey(t, before, "join")
	graph.Edges = append(graph.Edges,
		workflowGraphAtomicEdge(
			workflowServiceGraphEntityID("edge-a-next-join-"+workflowID.String()),
			groupAJoinID, "join_a_edge", joinID, "",
		),
		workflowGraphAtomicEdge(
			workflowServiceGraphEntityID("edge-b-next-join-"+workflowID.String()),
			groupBJoinID, "join_b_edge", joinID, "",
		),
	)
	preview := previewWorkflowGraphAtomicDraft(t, ctx, service, before, graph)
	saved := saveWorkflowGraphAtomicPreview(t, ctx, service, before, graph, preview)
	if !saved.Saved {
		t.Fatalf("save parallel pre-Join approval graph: %+v", saved)
	}
}
