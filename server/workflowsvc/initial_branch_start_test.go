package workflowsvc

import (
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

	"core/server/metadata"
	"core/server/metadata/sqlitegen"

	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"

	"core/shared/worktreecontract"
)

func TestServiceTaskStartMaterializesLatestTaskScopedPendingBranch(t *testing.T) {
	ctx, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	workflowID := createWorkflowServiceValidWorkflow(t, ctx, service)
	setWorkflowServiceExecutionTargetPolicy(t, ctx, service, workflowID, &pb.ExecutionTargetConfiguration{
		Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD,
	})
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	requestedRef := "HEAD"
	commitOID := strings.Repeat("c", 40)
	branchA := "feature/request-a"
	branchB := "feature/request-b"
	materializedBranch := ""
	worktreeID := "worktree-" + task.Task.Id
	worktreeRoot := filepath.Join(t.TempDir(), "task-worktree")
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
		materializedBranch = *targetContext.Task.PendingInitialManagedBranchName
		if err := metadataStore.UpsertWorktreeRecord(ctx, metadata.WorktreeRecord{
			ID: worktreeID, WorkspaceID: binding.WorkspaceID,
			CanonicalRoot: worktreeRoot, Managed: true, CreatedBranch: true,
		}); err != nil {
			return worktree.TaskWorktreeMaterialization{}, err
		}
		updated, err := metadataStore.Queries().BindInitialTaskManagedWorktree(ctx, sqlitegen.BindInitialTaskManagedWorktreeParams{
			ManagedWorktreeID: sql.NullString{String: worktreeID, Valid: true},
			UpdatedAtUnixMs:   time.Now().UTC().UnixMilli(), TaskID: taskID,
		})
		if err != nil || updated != 1 {
			return worktree.TaskWorktreeMaterialization{}, errors.Join(err, errors.New("initial Worktree bind failed"))
		}
		root := workflowstore.ManagedExecutionRoot{WorktreeID: worktreeID, Root: worktreeRoot}
		return testMaterialization(root.WorktreeID, root.Root), nil
	}
	service.executionTargets = targets

	if _, err := service.preflightInitiatingActionTarget(ctx, idfixture.ParseTaskID(task.Task.Id), nil, &branchA); err != nil {
		t.Fatalf("initial branch preflight: %v", err)
	}
	response, err := service.StartWorkflowTask(ctx, &taskpb.StartRequest{
		SetupOperationId: worktreecontract.NewSetupOperationID().String(), TaskId: task.Task.Id, BranchName: &branchB,
	})
	if err != nil || response.GetApplied() == nil {
		t.Fatalf("StartWorkflowTask = %+v, %v; want placed task", response, err)
	}
	if materializedBranch != branchB {
		t.Fatalf("materialized branch = %q, want latest task-scoped branch %q", materializedBranch, branchB)
	}
	if targets.materializeRequest.BranchName == nil ||
		*targets.materializeRequest.BranchName != branchB {
		t.Fatalf("materialization assertion = %v, want originating request %q", targets.materializeRequest.BranchName, branchB)
	}
	targetContext, err := service.store.GetTaskExecutionTargetContext(ctx, idfixture.ParseTaskID(task.Task.Id))
	if err != nil {
		t.Fatalf("GetTaskExecutionTargetContext: %v", err)
	}
	if targetContext.Task.PendingInitialManagedBranchName != nil {
		t.Fatalf("pending branch after bind = %v, want consumed", targetContext.Task.PendingInitialManagedBranchName)
	}
}
