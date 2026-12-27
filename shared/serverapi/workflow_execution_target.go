package serverapi

import (
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"

	"google.golang.org/protobuf/types/known/emptypb"
)

type WorkflowExecutionTargetResolutionErrorCode string

const (
	WorkflowExecutionTargetResolutionErrorInvalidRevision        WorkflowExecutionTargetResolutionErrorCode = "invalid_revision"
	WorkflowExecutionTargetResolutionErrorNonCommit              WorkflowExecutionTargetResolutionErrorCode = "non_commit"
	WorkflowExecutionTargetResolutionErrorGitFailure             WorkflowExecutionTargetResolutionErrorCode = "git_failure"
	WorkflowExecutionTargetResolutionErrorDefaultBranchMissing   WorkflowExecutionTargetResolutionErrorCode = "default_branch_missing"
	WorkflowExecutionTargetResolutionErrorDefaultBranchAmbiguous WorkflowExecutionTargetResolutionErrorCode = "default_branch_ambiguous"
)

type WorkflowExecutionTargetResolutionTarget interface {
	isWorkflowExecutionTargetResolutionTarget()
}

type WorkflowExecutionTargetResolutionCustomRef struct {
	RequestedRef string
}

func (WorkflowExecutionTargetResolutionCustomRef) isWorkflowExecutionTargetResolutionTarget() {}

type WorkflowExecutionTargetResolutionDefaultBranch struct{}

func (WorkflowExecutionTargetResolutionDefaultBranch) isWorkflowExecutionTargetResolutionTarget() {}

type WorkflowExecutionTargetResolutionError struct {
	Target     WorkflowExecutionTargetResolutionTarget
	Code       WorkflowExecutionTargetResolutionErrorCode
	Diagnostic *string
}

type WorkflowLockedExecutionTargetCause string

const (
	WorkflowLockedExecutionTargetCauseDetachedHead     WorkflowLockedExecutionTargetCause = "detached_head"
	WorkflowLockedExecutionTargetCauseMissingBranch    WorkflowLockedExecutionTargetCause = "missing_branch"
	WorkflowLockedExecutionTargetCauseInvalidRoot      WorkflowLockedExecutionTargetCause = "invalid_root"
	WorkflowLockedExecutionTargetCauseRootInaccessible WorkflowLockedExecutionTargetCause = "root_inaccessible"
	WorkflowLockedExecutionTargetCauseConflict         WorkflowLockedExecutionTargetCause = "conflict"
	WorkflowLockedExecutionTargetCauseGitFailure       WorkflowLockedExecutionTargetCause = "git_failure"
)

type WorkflowLockedExecutionTargetError struct {
	Cause WorkflowLockedExecutionTargetCause
}

func (e *WorkflowLockedExecutionTargetError) Error() string {
	if e == nil {
		return "locked workflow execution target is unavailable"
	}
	return "locked workflow execution target is unavailable: " + string(e.Cause)
}

func (e *WorkflowExecutionTargetResolutionError) Error() string {
	if e == nil {
		return "workflow execution target resolution failed"
	}
	return "workflow execution target resolution failed: " + string(e.Code)
}

func NewWorkflowPolicyTargetSelectionRequirement() *taskpb.SelectionRequired {
	return &taskpb.SelectionRequired{
		Reason: &taskpb.SelectionRequired_PolicyRequiresSelection{PolicyRequiresSelection: &emptypb.Empty{}},
	}
}

func NewWorkflowOriginalTargetSelectionRequirement(cause WorkflowLockedExecutionTargetCause) *taskpb.SelectionRequired {
	return &taskpb.SelectionRequired{
		Reason: &taskpb.SelectionRequired_OriginalTargetUnavailable{
			OriginalTargetUnavailable: WorkflowLockedTargetDetails(cause),
		},
	}
}

func WorkflowLockedTargetDetails(cause WorkflowLockedExecutionTargetCause) *taskpb.LockedExecutionTargetDetails {
	return &taskpb.LockedExecutionTargetDetails{Cause: originalTargetCauses[cause]}
}

func WorkflowLockedTargetCause(value taskpb.LockedExecutionTargetCause) WorkflowLockedExecutionTargetCause {
	return originalTargetCauseNames[value]
}

var originalTargetCauses = map[WorkflowLockedExecutionTargetCause]taskpb.LockedExecutionTargetCause{
	WorkflowLockedExecutionTargetCauseDetachedHead:     taskpb.LockedExecutionTargetCause_LOCKED_EXECUTION_TARGET_CAUSE_DETACHED_HEAD,
	WorkflowLockedExecutionTargetCauseInvalidRoot:      taskpb.LockedExecutionTargetCause_LOCKED_EXECUTION_TARGET_CAUSE_INVALID_ROOT,
	WorkflowLockedExecutionTargetCauseRootInaccessible: taskpb.LockedExecutionTargetCause_LOCKED_EXECUTION_TARGET_CAUSE_ROOT_INACCESSIBLE,
	WorkflowLockedExecutionTargetCauseMissingBranch:    taskpb.LockedExecutionTargetCause_LOCKED_EXECUTION_TARGET_CAUSE_MISSING_BRANCH,
	WorkflowLockedExecutionTargetCauseConflict:         taskpb.LockedExecutionTargetCause_LOCKED_EXECUTION_TARGET_CAUSE_CONFLICT,
	WorkflowLockedExecutionTargetCauseGitFailure:       taskpb.LockedExecutionTargetCause_LOCKED_EXECUTION_TARGET_CAUSE_GIT_FAILURE,
}

var originalTargetCauseNames = targetCauseNames(originalTargetCauses)

func targetCauseNames[Cause ~string, Code ~int32](codes map[Cause]Code) map[Code]Cause {
	names := make(map[Code]Cause, len(codes))
	for cause, code := range codes {
		names[code] = cause
	}
	return names
}
