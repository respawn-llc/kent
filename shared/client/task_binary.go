package client

import (
	"fmt"

	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
)

type TaskListError struct {
	Failure *taskpb.ListError
}

func taskEntityGeneratedError(code string, detail proto.Message) error {
	switch typed := detail.(type) {
	case *taskpb.TaskNotFoundDetails:
		return serverapi.ErrWorkflowTaskNotFound
	case *taskpb.SelfTargetDetails:
		return &serverapi.WorkflowTaskMutationSelfTargetError{TaskID: typed.TaskId}
	case *taskpb.StartConflictDetails:
		return &serverapi.WorkflowTaskStartConflictError{TaskID: typed.TaskId, Reason: serverapi.WorkflowTaskStartConflictAlreadyStarted}
	case *taskpb.CompletionTargetNotFoundDetails:
		return serverapi.ErrWorkflowTaskCompleteTargetNotFound
	case *taskpb.CompletionSelectorAmbiguousDetails:
		return serverapi.ErrWorkflowTaskCompleteSelectorAmbiguous
	case *taskpb.ContextSelectionRequiredDetails:
		return &serverapi.WorkflowTaskContextSelectionRequiredError{TaskID: typed.TaskId}
	case *taskpb.InitialBranchDetails:
		return taskInitialBranchGeneratedError(typed)
	case *taskpb.ExecutionTargetResolutionDetails:
		return taskExecutionResolutionGeneratedError(typed)
	case *taskpb.LockedExecutionTargetDetails:
		return &serverapi.WorkflowLockedExecutionTargetError{Cause: serverapi.WorkflowLockedTargetCause(typed.Cause)}
	default:
		return worktreeError(code, detail)
	}
}

func taskApproveGeneratedError(code string, detail proto.Message) error {
	if selection, ok := detail.(*taskpb.ApprovalSelectionDetails); ok {
		return &serverapi.WorkflowTaskApprovalSelectionError{Details: selection}
	}
	return taskEntityGeneratedError(code, detail)
}

func taskExecutionResolutionGeneratedError(detail *taskpb.ExecutionTargetResolutionDetails) error {
	code := protoapi.TaskExecutionResolutionCode.FromProto(detail.Code)
	var target serverapi.WorkflowExecutionTargetResolutionTarget
	switch selectedTarget := detail.Target.(type) {
	case *taskpb.ExecutionTargetResolutionDetails_RequestedRef:
		target = serverapi.WorkflowExecutionTargetResolutionCustomRef{RequestedRef: selectedTarget.RequestedRef}
	case *taskpb.ExecutionTargetResolutionDetails_DefaultBranch:
		target = serverapi.WorkflowExecutionTargetResolutionDefaultBranch{}
	default:
		return fmt.Errorf("execution target resolution details omitted a supported target")
	}
	return &serverapi.WorkflowExecutionTargetResolutionError{
		Target: target, Code: serverapi.WorkflowExecutionTargetResolutionErrorCode(code), Diagnostic: detail.Diagnostic,
	}
}

func taskInitialBranchGeneratedError(detail *taskpb.InitialBranchDetails) error {
	reason := protoapi.TaskInitialBranchReason.FromProto(detail.Reason)
	return &serverapi.WorkflowTaskInitialBranchError{
		Reason: serverapi.WorkflowTaskInitialBranchErrorReason(reason), BranchName: detail.BranchName,
		Ref: detail.Ref, Remote: detail.Remote, ExistingBranchName: detail.ExistingBranchName,
	}
}

type TaskCreateError struct {
	Failure *taskpb.CreateError
}

type TaskDependencyError struct {
	Detail *taskpb.DependencyErrorDetails
}

func (e *TaskDependencyError) Error() string {
	reason := protoapi.TaskDependencyErrorReason.FromProto(e.Detail.Reason)
	if e.Detail.MissingTaskId != nil {
		return fmt.Sprintf("workflow task dependency error: %s (%s)", reason, *e.Detail.MissingTaskId)
	}
	return "workflow task dependency error: " + reason
}

func taskDependencyGeneratedError[Failure interface {
	GetCode() string
	GetDependency() *taskpb.DependencyErrorDetails
}](failure Failure) error {
	if failure.GetDependency() != nil {
		return &TaskDependencyError{Detail: failure.GetDependency()}
	}
	return operationCodeError(failure)
}

func (e *TaskCreateError) Error() string {
	return fmt.Sprintf("task creation failed with code %q", e.Failure.Code)
}

func (e *TaskListError) Error() string {
	return fmt.Sprintf("task list failed with code %q", e.Failure.Code)
}

func taskReadGeneratedError[Failure interface {
	GetCode() string
	GetLabelNotFound() *taskpb.LabelNotFoundDetails
	GetWrongProject() *taskpb.WrongProjectDetails
	GetInvalidFilter() *taskpb.InvalidFilterDetails
	GetProjectNotFound() *projectpb.ProjectNotFoundDetails
}](failure Failure) error {
	switch failure.GetCode() {
	case "label_not_found":
		return &WorkflowLabelError{Detail: failure.GetLabelNotFound()}
	case "wrong_project":
		return &WorkflowLabelError{Detail: failure.GetWrongProject()}
	case "invalid_filter":
		return &WorkflowLabelError{Detail: failure.GetInvalidFilter()}
	default:
		return projectNotFoundGeneratedError(failure)
	}
}
