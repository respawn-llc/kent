package workflowstore

import (
	"testing"

	"core/server/workflow"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
)

func TestLinkedWorkflowDeletePreservesOtherProjectPendingApproval(t *testing.T) {
	ctx, store, selected := newTestStoreContext(t)
	other, err := store.metadata.CreateProjectForWorkspaceWithKey(ctx, t.TempDir(), "Other", "")
	if err != nil {
		t.Fatal(err)
	}
	workflowID := createMaterializedCurrentNodeWorkflow(t, ctx, store)
	def, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatal(err)
	}
	edgeID := edgeByKey(t, def, "review").ID
	saveWorkflowGraphFixture(t, ctx, store, workflowID, func(_ workflow.Definition, req *WorkflowGraphSaveRequest) {
		workflowGraphSaveEdgeRecord(t, req.Edges, edgeID).RequiresApproval = true
	})
	selectedLink := linkWorkflow(t, ctx, store, selected.ProjectID, workflowID, true)
	linkWorkflow(t, ctx, store, other.ProjectID, workflowID, true)
	deleted := createDefaultTask(t, ctx, store, selected.ProjectID)
	survivor := createDefaultTask(t, ctx, store, other.ProjectID)
	source := startTask(t, ctx, store, survivor.ID).Mutation.Created[0]
	completed, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source: source.Reference, TransitionID: "review", OutputValues: map[string]string{"summary": "Review"},
	})
	if err != nil || completed.PendingApproval == nil {
		t.Fatalf("create survivor approval: %+v, %v", completed, err)
	}
	impact, err := store.PreviewLinkedWorkflowDelete(ctx, selectedLink.ID, pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY)
	if err != nil || impact.TaskCount != 1 || impact.PendingApprovalCount != 0 {
		t.Fatalf("selected link impact: %+v, %v", impact, err)
	}
	result, err := store.DeleteLinkedWorkflowTasks(ctx, impact, []string{string(deleted.ID)}, nil)
	if err != nil || !result.Deleted {
		t.Fatalf("selected link deletion: %+v, %v", result, err)
	}
	if approvals, err := store.ListPendingApprovals(ctx, deleted.ID); err != nil || len(approvals) != 0 {
		t.Fatalf("deleted Task approvals: %+v, %v", approvals, err)
	}
	if approvals, err := store.ListPendingApprovals(ctx, survivor.ID); err != nil || len(approvals) != 1 || approvals[0].ID != completed.PendingApproval.ID {
		t.Fatalf("surviving Task approval: %+v, %v", approvals, err)
	}
}
