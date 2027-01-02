package workflowsvc

import (
	"context"
	"core/internal/testharness/idfixture"

	"core/server/worktreeservice"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"core/internal/testharness/workflowfixture"
	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
)

func TestServiceManualMoveNoOpRejectsExplicitBranchWithoutPendingMutation(t *testing.T) {
	ctx, service, binding := newWorkflowServiceTestContext(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	taskID := idfixture.ParseTaskID(task.Summary.Id)
	service.currentNodeExecution = newRealManualMoveController(t, service, nil)
	currentNodes, err := service.store.ListCurrentNodes(ctx, taskID)
	if err != nil {
		t.Fatalf("ListCurrentNodes: %v", err)
	}
	branchName := "feature/no-op-move"

	_, err = service.MoveWorkflowTask(ctx, &taskpb.MoveRequest{
		TaskId:       task.Summary.Id,
		TargetNodeId: string(currentNodes[0].Reference.NodeID),
		BranchName:   &branchName,
	})

	var branchErr *serverapi.WorkflowTaskInitialBranchError
	if !errors.As(err, &branchErr) ||
		branchErr.Reason != serverapi.WorkflowTaskInitialBranchErrorReasonOperationCannotCreateWorktree {
		t.Fatalf("MoveWorkflowTask error = %T %v, want operation-cannot-create-Worktree", err, err)
	}
	targetContext, err := service.store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskExecutionTargetContext: %v", err)
	}
	if targetContext.Task.PendingInitialManagedBranchName == nil ||
		*targetContext.Task.PendingInitialManagedBranchName != task.Summary.ShortId {
		t.Fatalf("pending branch = %v, want unchanged %q", targetContext.Task.PendingInitialManagedBranchName, task.Summary.ShortId)
	}
	after, err := service.store.ListCurrentNodes(ctx, taskID)
	if err != nil {
		t.Fatalf("ListCurrentNodes after rejected move: %v", err)
	}
	if len(after) != 1 || after[0].Reference != currentNodes[0].Reference {
		t.Fatalf("Current Nodes after rejected move = %+v, want unchanged %+v", after, currentNodes)
	}
}

func TestServiceManualMoveNonExecutableRejectsExplicitBranchWithoutPendingMutation(t *testing.T) {
	ctx, service, binding := newWorkflowServiceTestContext(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	taskID := idfixture.ParseTaskID(task.Summary.Id)
	service.currentNodeExecution = newRealManualMoveController(t, service, nil)
	definition, err := service.GetWorkflow(ctx, &pb.GetRequest{WorkflowId: workflowID.String()})
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	targetNodeID := workflowServiceNodeIDByKind(t, definition.Definition, "terminal")
	before, err := service.store.ListCurrentNodes(ctx, taskID)
	if err != nil {
		t.Fatalf("ListCurrentNodes: %v", err)
	}
	branchName := "feature/non-executable-move"

	_, err = service.MoveWorkflowTask(ctx, &taskpb.MoveRequest{
		TaskId:       task.Summary.Id,
		TargetNodeId: targetNodeID,
		BranchName:   &branchName,
	})

	var branchErr *serverapi.WorkflowTaskInitialBranchError
	if !errors.As(err, &branchErr) ||
		branchErr.Reason != serverapi.WorkflowTaskInitialBranchErrorReasonOperationCannotCreateWorktree ||
		branchErr.BranchName != branchName {
		t.Fatalf("MoveWorkflowTask error = %T %v, want operation-cannot-create-Worktree for %q", err, err, branchName)
	}
	targetContext, err := service.store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskExecutionTargetContext: %v", err)
	}
	if targetContext.Task.PendingInitialManagedBranchName == nil ||
		*targetContext.Task.PendingInitialManagedBranchName != task.Summary.ShortId {
		t.Fatalf("pending branch = %v, want unchanged %q", targetContext.Task.PendingInitialManagedBranchName, task.Summary.ShortId)
	}
	after, err := service.store.ListCurrentNodes(ctx, taskID)
	if err != nil {
		t.Fatalf("ListCurrentNodes after rejected move: %v", err)
	}
	if len(after) != len(before) || len(after) != 1 || after[0].Reference != before[0].Reference {
		t.Fatalf("Current Nodes after rejected move = %+v, want unchanged %+v", after, before)
	}
}

func TestServiceManualMoveCarriesBranchAssertionAndDoesNotApplyOnMismatch(t *testing.T) {
	ctx, service, binding := newWorkflowServiceTestContext(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	setWorkflowServiceExecutionTargetPolicy(t, ctx, service, workflowID, &pb.ExecutionTargetConfiguration{
		Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD,
	})
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	definition, err := service.GetWorkflow(ctx, &pb.GetRequest{WorkflowId: workflowID.String()})
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	beforeNodes, err := service.store.ListCurrentNodes(ctx, idfixture.ParseTaskID(task.Summary.Id))
	if err != nil {
		t.Fatalf("ListCurrentNodes before move: %v", err)
	}
	service.currentNodeExecution = newRealManualMoveController(t, service, nil)
	requestedRef := "HEAD"
	commitOID := strings.Repeat("d", 40)
	branchName := "feature/assertion-b"
	existingBranch := "feature/assertion-a"
	ref := "refs/heads/" + existingBranch
	targets := &recordingExecutionTargetInfrastructure{
		resolution: workflowstore.ExecutionTargetSnapshot{
			Mode: workflowcontract.ExecutionTargetModeHead, RequestedRef: &requestedRef,
			CommitOID: &commitOID, Provenance: workflowstore.ExecutionTargetProvenanceResolved,
		},
		materializeErr: &serverapi.WorkflowTaskInitialBranchError{
			Reason:     serverapi.WorkflowTaskInitialBranchErrorReasonPostCreationMismatch,
			BranchName: branchName, Ref: &ref, ExistingBranchName: &existingBranch,
		},
	}
	service.executionTargets = targets

	_, err = service.MoveWorkflowTask(ctx, &taskpb.MoveRequest{
		TaskId: task.Summary.Id, TargetNodeId: workflowServiceNodeIDByKey(t, definition.Definition, "plan"),
		BranchName: &branchName,
	})
	var mismatch *serverapi.WorkflowTaskInitialBranchError
	if !errors.As(err, &mismatch) ||
		mismatch.Reason != serverapi.WorkflowTaskInitialBranchErrorReasonPostCreationMismatch {
		t.Fatalf("MoveWorkflowTask error = %T %v, want post-creation mismatch", err, err)
	}
	if targets.materializeRequest.BranchName == nil ||
		*targets.materializeRequest.BranchName != branchName {
		t.Fatalf("materialization assertion = %v, want %q", targets.materializeRequest.BranchName, branchName)
	}
	afterNodes, err := service.store.ListCurrentNodes(ctx, idfixture.ParseTaskID(task.Summary.Id))
	if err != nil || len(afterNodes) != len(beforeNodes) {
		t.Fatalf("Current Nodes after branch mismatch = %+v, want unchanged %+v: %v", afterNodes, beforeNodes, err)
	}
	for index := range beforeNodes {
		if !beforeNodes[index].Reference.Equal(afterNodes[index].Reference) {
			t.Fatalf("Current Nodes after branch mismatch = %+v, want unchanged %+v", afterNodes, beforeNodes)
		}
	}
}

func TestServiceManualMoveAcceptedBranchReturnsConflictWhenFinalRevalidationBecomesNoOp(t *testing.T) {
	ctx, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	setWorkflowServiceExecutionTargetPolicy(t, ctx, service, workflowID, &pb.ExecutionTargetConfiguration{
		Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD,
	})
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	taskID := idfixture.ParseTaskID(task.Summary.Id)
	definition, err := service.GetWorkflow(ctx, &pb.GetRequest{WorkflowId: workflowID.String()})
	if err != nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	targetNodeID := workflow.NodeID(workflowServiceNodeIDByKey(t, definition.Definition, "plan"))
	execution := newManualMoveExecutionStub(service)
	execution.manualMoveAssignments = workflowServiceTestManualMoveAssignments(t, metadataStore)
	service.currentNodeExecution = execution
	useRealManualMoveController(t, service, execution)
	requestedRef := "HEAD"
	commitOID := strings.Repeat("e", 40)
	branchName := "feature/stale-manual-move"
	worktreeID := "worktree-" + task.Summary.Id
	worktreeRoot := filepath.Join(t.TempDir(), "task-worktree")
	materializedBranch := ""
	targets := &recordingExecutionTargetInfrastructure{
		resolution: workflowstore.ExecutionTargetSnapshot{
			Mode: workflowcontract.ExecutionTargetModeHead, RequestedRef: &requestedRef,
			CommitOID: &commitOID, Provenance: workflowstore.ExecutionTargetProvenanceResolved,
		},
	}
	targets.materialize = func(taskID runtimeids.TaskID) (worktree.TaskWorktreeMaterialization, error) {
		targetContext, err := service.store.GetTaskExecutionTargetContext(ctx, taskID)
		if err != nil {
			return worktree.TaskWorktreeMaterialization{}, err
		}
		if targetContext.Task.PendingInitialManagedBranchName == nil {
			return worktree.TaskWorktreeMaterialization{}, errors.New("pending initial managed branch is absent")
		}
		materializedBranch = *targetContext.Task.PendingInitialManagedBranchName
		if err := metadataStore.UpsertWorktreeRecord(ctx, metadata.WorktreeRecord{
			ID: worktreeID, WorkspaceID: binding.WorkspaceID,
			CanonicalRoot: worktreeRoot, Managed: true, CreatedBranch: true,
		}); err != nil {
			return worktree.TaskWorktreeMaterialization{}, err
		}
		updated, err := metadataStore.Queries().BindInitialTaskManagedWorktree(ctx, sqlitegen.BindInitialTaskManagedWorktreeParams{
			ManagedWorktreeID: sql.NullString{String: worktreeID, Valid: true},
			UpdatedAtUnixMs:   time.Now().UTC().UnixMilli(),
			TaskID:            taskID,
		})
		if err != nil {
			return worktree.TaskWorktreeMaterialization{}, err
		}
		if updated != 1 {
			return worktree.TaskWorktreeMaterialization{}, errors.New("initial Worktree bind did not update the Task")
		}
		root := workflowstore.ManagedExecutionRoot{WorktreeID: worktreeID, Root: worktreeRoot}
		return testMaterialization(root.WorktreeID, root.Root), nil
	}
	service.executionTargets = targets
	execution.interruptHook = func() {
		if _, err := targets.materialize(taskID); err != nil {
			t.Errorf("materialize concurrent Manual Move: %v", err)
			return
		}
		prepared, err := service.store.PrepareManualMove(ctx, workflowstore.ManualMoveRequest{
			TaskID: taskID, TargetNodeID: targetNodeID,
		})
		if err != nil {
			t.Errorf("prepare concurrent Manual Move: %v", err)
			return
		}
		targetContext, err := service.store.GetTaskExecutionTargetContext(ctx, taskID)
		if err != nil {
			t.Errorf("GetTaskExecutionTargetContext for concurrent Manual Move: %v", err)
			return
		}
		candidate := &workflowstore.ExecutionTargetCandidate{
			Snapshot: targets.resolution,
			Root: workflowstore.ExecutionRoot{
				SourceWorkspaceID:   targetContext.SourceWorkspaceID,
				SourceWorkspaceRoot: targetContext.SourceWorkspaceRoot,
				Managed: &workflowstore.ManagedExecutionRoot{
					WorktreeID: worktreeID,
					Root:       worktreeRoot,
				},
			},
		}
		moved, err := execution.controller.ManualMove(ctx, prepared, func(context.Context) (*workflowstore.ExecutionTargetCandidate, error) {
			return candidate, nil
		})
		if err != nil {
			t.Errorf("apply concurrent Manual Move: %v", err)
			return
		}
		if moved.Outcome != workflowstore.ManualMoveResultOutcomeApplied {
			t.Errorf("concurrent Manual Move outcome = %q, want applied", moved.Outcome)
		}
	}

	response, err := service.MoveWorkflowTask(ctx, &taskpb.MoveRequest{
		TaskId: task.Summary.Id, TargetNodeId: string(targetNodeID),
		BranchName: &branchName,
	})

	if !errors.Is(err, workflowexecution.ErrManualMoveLifecycleConflict) {
		t.Fatalf("MoveWorkflowTask error = %T %v, want Manual Move lifecycle conflict", err, err)
	}
	if response != nil {
		t.Fatalf("MoveWorkflowTask response = %+v, want no successful outcome", response)
	}
	if materializedBranch != branchName {
		t.Fatalf("materialized branch = %q, want accepted branch %q", materializedBranch, branchName)
	}
	targetContext, err := service.store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskExecutionTargetContext: %v", err)
	}
	if targetContext.Task.PendingInitialManagedBranchName != nil ||
		targetContext.Task.ManagedWorktreeID == nil ||
		*targetContext.Task.ManagedWorktreeID != worktreeID ||
		targetContext.Task.ExecutionTarget == nil {
		t.Fatalf("target context after concurrent move = %+v, want accepted branch lifecycle consumed by applied move", targetContext.Task)
	}
}

func workflowServiceTestManualMoveAssignments(
	t *testing.T,
	metadataStore *metadata.Store,
) func(context.Context, []workflowstore.CurrentNodeStartContext) ([]workflowstore.PlannedCurrentNodeSession, error) {
	t.Helper()
	return func(
		ctx context.Context,
		inputs []workflowstore.CurrentNodeStartContext,
	) ([]workflowstore.PlannedCurrentNodeSession, error) {
		return workflowfixture.PrepareCurrentNodeSessions(t, ctx, metadataStore, inputs), nil
	}
}
