package workflowsvc

import (
	"context"
	"core/internal/testharness/idfixture"

	"errors"
	"path/filepath"
	"strings"
	"testing"

	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
	"core/shared/workflowcontract"
	"core/shared/worktreecontract"
)

func TestServiceTaskResumeEligibilityRejectsExplicitBranchBeforePendingMutation(t *testing.T) {
	ctx, service, binding := newWorkflowServiceTestContext(t)
	workflowID := createWorkflowServiceValidWorkflow(t, ctx, service)
	setWorkflowServiceExecutionTargetPolicy(t, ctx, service, workflowID, &pb.ExecutionTargetConfiguration{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD})
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	taskID := idfixture.ParseTaskID(task.Task.Id)
	installInitialBranchResumeController(t, service)
	targets := &recordingExecutionTargetInfrastructure{}
	service.executionTargets = targets
	branchName := "feature/ineligible-resume"
	_, err := service.ResumeWorkflowTask(ctx, &taskpb.ResumeRequest{
		TaskId: task.Task.Id, SetupOperationId: worktreecontract.NewSetupOperationID().String(), BranchName: &branchName,
	})
	var conflict *workflowexecution.TaskResumeConflictError
	if !errors.As(err, &conflict) || conflict.TaskID != taskID {
		t.Fatalf("ResumeWorkflowTask error = %T %v, want typed conflict", err, err)
	}
	target, err := service.store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if target.Task.PendingInitialManagedBranchName == nil || *target.Task.PendingInitialManagedBranchName != task.Task.ShortId {
		t.Fatalf("ineligible Resume changed pending branch: %+v", target.Task)
	}
	if targets.initialBranchInspections != 0 || !targets.materializeRequest.TaskID.IsZero() {
		t.Fatalf("Resume reached target preparation before eligibility: %+v", targets)
	}
}

func TestServiceTaskResumeRequiresSelectionForMissingLockedWorktree(t *testing.T) {
	ctx, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	workflowID := createWorkflowServiceValidWorkflow(t, ctx, service)
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	taskID := idfixture.ParseTaskID(task.Task.Id)
	worktreeID := "worktree-" + task.Task.Id
	root := filepath.Join(t.TempDir(), "task-worktree")
	bindWorkflowServiceManagedWorktree(t, ctx, metadataStore, binding.WorkspaceID, taskID, worktreeID, root, false)
	target, err := service.store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	ref, oid := "HEAD", strings.Repeat("8", 40)
	started, err := service.currentNodeExecution.StartTask(ctx, taskID, &workflowstore.ExecutionTargetCandidate{
		Snapshot: workflowstore.ExecutionTargetSnapshot{Mode: workflowcontract.ExecutionTargetModeHead, RequestedRef: &ref, CommitOID: &oid, Provenance: workflowstore.ExecutionTargetProvenanceResolved},
		Root:     workflowstore.ExecutionRoot{SourceWorkspaceID: target.SourceWorkspaceID, SourceWorkspaceRoot: target.SourceWorkspaceRoot, Managed: &workflowstore.ManagedExecutionRoot{WorktreeID: worktreeID, Root: root}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.store.InterruptCurrentNode(ctx, started.Mutation.Created[0].Reference, workflow.CurrentNodeInterruptionReasonUserInterrupt, workflow.NewCurrentNodeInterruptionDetail(string(workflow.CurrentNodeInterruptionReasonUserInterrupt), nil)); err != nil {
		t.Fatal(err)
	}
	installInitialBranchResumeController(t, service)
	requestedBranch, existingBranch := "feature/attempted-rename", task.Task.ShortId
	expected := &serverapi.WorkflowTaskInitialBranchError{
		Reason:     serverapi.WorkflowTaskInitialBranchErrorReasonPostCreationMismatch,
		BranchName: requestedBranch, ExistingBranchName: &existingBranch,
	}
	targets := &recordingExecutionTargetInfrastructure{initialBranchAssertionErr: expected}
	service.executionTargets = targets
	response, err := service.ResumeWorkflowTask(ctx, &taskpb.ResumeRequest{
		TaskId: task.Task.Id, SetupOperationId: worktreecontract.NewSetupOperationID().String(), BranchName: &requestedBranch,
	})
	if !errors.Is(err, expected) || response.GetApplied() != nil {
		t.Fatalf("Resume branch mismatch = %+v, %v", response, err)
	}
	if !targets.restoreTaskID.IsZero() {
		t.Fatalf("Resume restored target before validating branch: %+v", targets)
	}
	targets.initialBranchAssertionErr = nil
	targets.restoreErr = &serverapi.WorkflowLockedExecutionTargetError{Cause: serverapi.WorkflowLockedExecutionTargetCauseMissingBranch}
	response, err = service.ResumeWorkflowTask(ctx, &taskpb.ResumeRequest{
		TaskId: task.Task.Id, SetupOperationId: worktreecontract.NewSetupOperationID().String(),
	})
	if err != nil || response.GetSelectionRequired() == nil || response.GetSelectionRequired().GetOriginalTargetUnavailable() == nil || response.GetApplied() != nil {
		t.Fatalf("Resume = %+v, %v; want original target selection", response, err)
	}
	nodes, err := service.store.ListCurrentNodes(ctx, taskID)
	if err != nil || len(nodes) != 1 || nodes[0].Scheduling == nil || nodes[0].Scheduling.State != workflow.CurrentNodeSchedulingInterrupted {
		t.Fatalf("failed Resume changed interrupted execution: %+v, %v", nodes, err)
	}
}

func installInitialBranchResumeController(t *testing.T, service *Service) {
	t.Helper()
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller, err := workflowexecution.NewCurrentNodeController(service.store, initialBranchControllerRunner{}, authority, service.taskMutations, workflowexecution.CurrentNodeControllerConfig{
		AgentConcurrency: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Error(err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	service.currentNodeExecution = controller
}
