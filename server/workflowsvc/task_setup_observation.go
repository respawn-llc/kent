package workflowsvc

import (
	"errors"
	"strings"

	"core/server/workflow"
	"core/server/worktreeservice"
	"core/shared/protoapi"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/worktreecontract"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type taskSetupObservation struct {
	setupOperationID worktreecontract.SetupOperationID
	executionTarget  *worktreepb.SetupExecutionTargetSelection
	publisher        workflowTaskSetupEventPublisher
}

func newTaskSetupObservation(setupOperationID worktreecontract.SetupOperationID, executionTarget workflow.ExecutionTargetSelection, publisher workflowTaskSetupEventPublisher) (*taskSetupObservation, error) {
	if publisher == nil {
		return nil, errors.New("Workflow Task setup event publisher is required")
	}
	mode, err := protoapi.WorkflowExecutionTargetMode.Encode(string(executionTarget.Mode))
	if err != nil {
		return nil, err
	}
	return &taskSetupObservation{
		setupOperationID: setupOperationID,
		executionTarget:  &worktreepb.SetupExecutionTargetSelection{Mode: mode, CustomRef: executionTarget.CustomRef},
		publisher:        publisher,
	}, nil
}

func (o *taskSetupObservation) finish(prepared preparedInitiatingActionTarget, preparationErr error) {
	var unavailable *serverapi.WorkflowLockedExecutionTargetError
	if errors.As(preparationErr, &unavailable) {
		return
	}
	event := &worktreepb.SetupEvent{SetupOperationId: o.setupOperationID.String()}
	if preparationErr == nil {
		switch prepared.setupResult {
		case worktree.SetupNoTargetPreparation, worktree.SetupNoConfiguredScript:
			reason := worktreepb.SetupNotRequiredReason_WORKTREE_SETUP_NOT_REQUIRED_REASON_NO_TARGET_PREPARATION
			if prepared.setupResult == worktree.SetupNoConfiguredScript {
				reason = worktreepb.SetupNotRequiredReason_WORKTREE_SETUP_NOT_REQUIRED_REASON_NO_CONFIGURED_SCRIPT
			}
			event.Phase = &worktreepb.SetupEvent_NotRequired{NotRequired: &worktreepb.SetupNotRequired{
				Reason:                   reason,
				RetainedPreviousWorktree: prepared.retainedPreviousWorktree,
			}}
		case worktree.SetupCompleted:
			event.Phase = &worktreepb.SetupEvent_Completed{Completed: &worktreepb.SetupCompleted{
				RetainedPreviousWorktree: prepared.retainedPreviousWorktree,
			}}
		default:
			panic("successful Task preparation has a failed or invalid setup result")
		}
	} else {
		failed := preparationFailurePayload(prepared.retainedWorktree, prepared.retainedPreviousWorktree, preparationErr)
		failed.ExecutionTarget = proto.Clone(o.executionTarget).(*worktreepb.SetupExecutionTargetSelection)
		event.Phase = &worktreepb.SetupEvent_Failed{Failed: failed}
	}
	o.publisher.PublishWorkflowTaskSetupEvent(event)
}

func preparationFailurePayload(retainedWorktree *worktreepb.RegisteredFacts, retainedPreviousWorktree *worktreepb.RetainedPreviousWorktree, cause error) *worktreepb.SetupFailed {
	if failed := worktree.TaskSetupFailure(cause); failed != nil {
		return failed
	}
	return &worktreepb.SetupFailed{
		RecoveryDisposition: worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_RETRY_EXISTING,
		RetryReadiness:      worktreepb.SetupRetryReadiness_WORKTREE_SETUP_RETRY_READY,
		Cause: &worktreepb.SetupFailureCause{
			Cause: &worktreepb.SetupFailureCause_TargetPreparation{TargetPreparation: &emptypb.Empty{}},
		},
		Diagnostic:               preparationDiagnostic(cause),
		RetainedWorktree:         retainedWorktree,
		RetainedPreviousWorktree: retainedPreviousWorktree,
	}
}

func preparationDiagnostic(err error) string {
	if err == nil || strings.TrimSpace(err.Error()) == "" {
		return "Workflow Task preparation failed"
	}
	var branchFailure *serverapi.WorkflowTaskInitialBranchError
	if errors.As(err, &branchFailure) && branchFailure.Cause != nil {
		return textutil.BoundedValidUTF8(err.Error(), serverapi.WorkflowTaskInitialBranchDiagnosticMaxRunes)
	}
	return err.Error()
}
