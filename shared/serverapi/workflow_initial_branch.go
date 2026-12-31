package serverapi

import (
	"fmt"
)

// WorkflowTaskInitialBranchDiagnosticMaxRunes bounds diagnostics projected for Task Start failures.
const WorkflowTaskInitialBranchDiagnosticMaxRunes = 4_096

type WorkflowTaskInitialBranchErrorReason string

const (
	WorkflowTaskInitialBranchErrorReasonInvalidName                   WorkflowTaskInitialBranchErrorReason = "invalid_name"
	WorkflowTaskInitialBranchErrorReasonLocalCollision                WorkflowTaskInitialBranchErrorReason = "local_collision"
	WorkflowTaskInitialBranchErrorReasonRemoteTrackingCollision       WorkflowTaskInitialBranchErrorReason = "remote_tracking_collision"
	WorkflowTaskInitialBranchErrorReasonNoManagedTarget               WorkflowTaskInitialBranchErrorReason = "no_managed_target"
	WorkflowTaskInitialBranchErrorReasonOperationCannotCreateWorktree WorkflowTaskInitialBranchErrorReason = "operation_cannot_create_worktree"
	WorkflowTaskInitialBranchErrorReasonPostCreationMismatch          WorkflowTaskInitialBranchErrorReason = "post_creation_mismatch"
)

type WorkflowTaskInitialBranchError struct {
	Reason             WorkflowTaskInitialBranchErrorReason
	BranchName         string
	Ref                *string
	Remote             *string
	ExistingBranchName *string
	Cause              error
}

func (e *WorkflowTaskInitialBranchError) Error() string {
	if e == nil {
		return "workflow task initial branch failed"
	}
	message := fmt.Sprintf("workflow task initial branch %q failed: %s", e.BranchName, e.Reason)
	if e.Cause != nil {
		return message + ": " + e.Cause.Error()
	}
	return message
}

func (e *WorkflowTaskInitialBranchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}
