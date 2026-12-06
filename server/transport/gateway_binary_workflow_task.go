package transport

import (
	"database/sql"
	"errors"

	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/apicontract"
	"core/shared/protoapi"
	definitionpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
	"core/shared/worktreecontract"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func registerWorkflowTaskGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	read := taskpb.File_kent_api_workflow_task_read_proto.Services().ByName("TaskReadService")
	board := taskpb.File_kent_api_workflow_task_read_proto.Services().ByName("BoardReadService")
	lifecycle := taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskLifecycleService")
	dependencies := taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskDependencyService")
	comments := taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskCommentService")
	attention := taskpb.File_kent_api_workflow_task_attention_proto.Services().ByName("AttentionReadService")
	observation := taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskObservationService")
	return errors.Join(
		registerWorkflowUnary(bindings, observation, "Observe",
			func() *taskpb.ObserveRequest { return &taskpb.ObserveRequest{} },
			apicontract.WorkflowService.ObserveWorkflowTask, binaryTaskEntityFailure[*taskpb.ObserveRequest]),
		registerWorkflowUnary(bindings, attention, "List",
			func() *taskpb.AttentionListRequest { return &taskpb.AttentionListRequest{} },
			apicontract.WorkflowService.ListWorkflowAttention, binaryTaskAttentionFailure[*taskpb.AttentionListRequest]),
		registerWorkflowUnary(bindings, attention, "CountTasks",
			func() *emptypb.Empty { return &emptypb.Empty{} },
			apicontract.WorkflowService.CountWorkflowAttentionTasks, binaryTaskAttentionFailure[*emptypb.Empty]),
		registerWorkflowUnary(bindings, attention, "ListTask",
			func() *taskpb.TaskAttentionListRequest { return &taskpb.TaskAttentionListRequest{} },
			apicontract.WorkflowService.ListWorkflowTaskAttention, binaryTaskAttentionFailure[*taskpb.TaskAttentionListRequest]),
		registerWorkflowUnary(bindings, read, "List",
			func() *taskpb.ListRequest { return &taskpb.ListRequest{} },
			apicontract.WorkflowService.ListWorkflowTasks, binaryTaskListFailure),
		registerWorkflowUnary(bindings, read, "GetProjectGroupCounts",
			func() *taskpb.ProjectTaskGroupCountsRequest { return &taskpb.ProjectTaskGroupCountsRequest{} },
			apicontract.WorkflowService.GetWorkflowProjectTaskGroupCounts, binaryWorkflowProjectFailure[*taskpb.ProjectTaskGroupCountsRequest]),
		registerWorkflowUnary(bindings, read, "Get",
			func() *taskpb.GetRequest { return &taskpb.GetRequest{} },
			apicontract.WorkflowService.GetWorkflowTask, binaryTaskGetFailure),
		registerWorkflowUnary(bindings, read, "Search",
			func() *taskpb.SearchRequest { return &taskpb.SearchRequest{} },
			apicontract.WorkflowService.SearchWorkflowTasks, binaryTaskSearchFailure),
		registerWorkflowUnary(bindings, board, "Get",
			func() *taskpb.BoardGetRequest { return &taskpb.BoardGetRequest{} },
			apicontract.WorkflowService.GetWorkflowBoard, binaryTaskReadFailure[*taskpb.BoardGetRequest]),
		registerWorkflowUnary(bindings, board, "ListNodeCards",
			func() *taskpb.BoardNodeCardsListRequest { return &taskpb.BoardNodeCardsListRequest{} },
			apicontract.WorkflowService.ListWorkflowBoardNodeCards, binaryTaskReadFailure[*taskpb.BoardNodeCardsListRequest]),
		registerWorkflowUnary(bindings, lifecycle, "Create",
			func() *taskpb.CreateRequest { return &taskpb.CreateRequest{} },
			apicontract.WorkflowService.CreateWorkflowTask, binaryTaskCreateFailure),
		registerWorkflowUnary(bindings, lifecycle, "Update",
			func() *taskpb.UpdateRequest { return &taskpb.UpdateRequest{} },
			apicontract.WorkflowService.UpdateWorkflowTask, binaryTaskEntityFailure[*taskpb.UpdateRequest]),
		registerWorkflowUnary(bindings, lifecycle, "Delete",
			func() *taskpb.DeleteRequest { return &taskpb.DeleteRequest{} },
			apicontract.WorkflowService.DeleteWorkflowTask, binaryTaskDeleteFailure),
		registerWorkflowUnary(bindings, lifecycle, "Start",
			func() *taskpb.StartRequest { return &taskpb.StartRequest{} },
			apicontract.WorkflowService.StartWorkflowTask, binaryTaskExecutionFailure[*taskpb.StartRequest]),
		registerWorkflowUnary(bindings, lifecycle, "Resume",
			func() *taskpb.ResumeRequest { return &taskpb.ResumeRequest{} },
			apicontract.WorkflowService.ResumeWorkflowTask, binaryTaskExecutionFailure[*taskpb.ResumeRequest]),
		registerWorkflowUnary(bindings, lifecycle, "Interrupt",
			func() *taskpb.InterruptRequest { return &taskpb.InterruptRequest{} },
			apicontract.WorkflowService.InterruptWorkflowTask, binaryTaskExecutionFailure[*taskpb.InterruptRequest]),
		registerWorkflowUnary(bindings, lifecycle, "Approve",
			func() *taskpb.ApproveRequest { return &taskpb.ApproveRequest{} },
			apicontract.WorkflowService.ApproveWorkflowTask, binaryTaskApproveFailure),
		registerWorkflowUnary(bindings, lifecycle, "PreviewMove",
			func() *taskpb.MovePreviewRequest { return &taskpb.MovePreviewRequest{} },
			apicontract.WorkflowService.PreviewWorkflowTaskMove, binaryTaskEntityFailure[*taskpb.MovePreviewRequest]),
		registerWorkflowUnary(bindings, lifecycle, "Move",
			func() *taskpb.MoveRequest { return &taskpb.MoveRequest{} },
			apicontract.WorkflowService.MoveWorkflowTask, binaryTaskExecutionFailure[*taskpb.MoveRequest]),
		registerWorkflowUnary(bindings, lifecycle, "Complete",
			func() *taskpb.CompleteRequest { return &taskpb.CompleteRequest{} },
			apicontract.WorkflowService.CompleteWorkflowTask, binaryTaskCompleteFailure),
		registerWorkflowUnary(bindings, dependencies, "Add",
			func() *taskpb.DependencyAddRequest { return &taskpb.DependencyAddRequest{} },
			apicontract.WorkflowService.AddWorkflowTaskDependency, binaryTaskDependencyMutationFailure[*taskpb.DependencyAddRequest]),
		registerWorkflowUnary(bindings, dependencies, "Remove",
			func() *taskpb.DependencyRemoveRequest { return &taskpb.DependencyRemoveRequest{} },
			apicontract.WorkflowService.RemoveWorkflowTaskDependency, binaryTaskDependencyMutationFailure[*taskpb.DependencyRemoveRequest]),
		registerWorkflowUnary(bindings, dependencies, "List",
			func() *taskpb.DependencyListRequest { return &taskpb.DependencyListRequest{} },
			apicontract.WorkflowService.ListWorkflowTaskDependencies, binaryTaskEntityFailure[*taskpb.DependencyListRequest]),
		registerWorkflowUnary(bindings, comments, "Add",
			func() *taskpb.CommentAddRequest { return &taskpb.CommentAddRequest{} },
			apicontract.WorkflowService.AddWorkflowTaskComment, binaryTaskEntityFailure[*taskpb.CommentAddRequest]),
		registerWorkflowUnary(bindings, comments, "List",
			func() *taskpb.TaskOffsetPageRequest { return &taskpb.TaskOffsetPageRequest{} },
			apicontract.WorkflowService.ListWorkflowTaskComments, binaryTaskEntityFailure[*taskpb.TaskOffsetPageRequest]),
		registerWorkflowUnary(bindings, comments, "Replace",
			func() *taskpb.CommentReplaceRequest { return &taskpb.CommentReplaceRequest{} },
			apicontract.WorkflowService.ReplaceWorkflowTaskComment, binaryWorkflowCreateFailure[*taskpb.CommentReplaceRequest]),
		registerWorkflowUnary(bindings, comments, "Delete",
			func() *taskpb.CommentDeleteRequest { return &taskpb.CommentDeleteRequest{} },
			apicontract.WorkflowService.DeleteWorkflowTaskComment, binaryWorkflowCreateFailure[*taskpb.CommentDeleteRequest]),
		registerWorkflowUnary(bindings, taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskActivityService"), "List",
			func() *taskpb.TaskOffsetPageRequest { return &taskpb.TaskOffsetPageRequest{} },
			apicontract.WorkflowService.ListWorkflowTaskActivity, binaryTaskEntityFailure[*taskpb.TaskOffsetPageRequest]),
		registerWorkflowUnary(bindings, taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskSessionService"), "List",
			func() *taskpb.TaskOffsetPageRequest { return &taskpb.TaskOffsetPageRequest{} },
			apicontract.WorkflowService.ListWorkflowTaskSessions, binaryTaskEntityFailure[*taskpb.TaskOffsetPageRequest]),
	)
}

func binaryTaskAttentionFailure[Request proto.Message](_ Request, err error) proto.Message {
	var validation serverapi.WorkflowRequestValidationError
	if errors.As(err, &validation) {
		var code taskpb.AttentionRequestValidationCode
		switch validation.Code {
		case serverapi.WorkflowRequestErrorRequired:
			code = taskpb.AttentionRequestValidationCode_ATTENTION_REQUEST_VALIDATION_CODE_REQUIRED
		case serverapi.WorkflowRequestErrorInvalidValue:
			code = taskpb.AttentionRequestValidationCode_ATTENTION_REQUEST_VALIDATION_CODE_INVALID_VALUE
		case serverapi.WorkflowRequestErrorInvalidMode:
			code = taskpb.AttentionRequestValidationCode_ATTENTION_REQUEST_VALIDATION_CODE_INVALID_MODE
		default:
			return binaryInternalFailure(err)
		}
		return &taskpb.AttentionRequestValidationDetails{Code: code, Field: validation.Field}
	}
	return binaryAuthReadinessFailure(err)
}

func binaryTaskDependencyMutationFailure[Request proto.Message](request Request, err error) proto.Message {
	var failure workflow.TaskDependencyPolicyError
	if errors.As(err, &failure) {
		return binaryTaskDependencyFailure(failure)
	}
	return binaryWorkflowCreateFailure(request, err)
}

func binaryTaskCompleteFailure(request *taskpb.CompleteRequest, err error) proto.Message {
	if errors.Is(err, serverapi.ErrWorkflowTaskCompleteTargetNotFound) {
		return &taskpb.CompletionTargetNotFoundDetails{}
	}
	if errors.Is(err, serverapi.ErrWorkflowTaskCompleteSelectorAmbiguous) {
		return &taskpb.CompletionSelectorAmbiguousDetails{}
	}
	if detail := binaryTaskExecutionDetail(err); detail != nil {
		return detail
	}
	return binaryWorkflowCreateFailure(request, err)
}

func binaryTaskExecutionFailure[Request interface{ GetTaskId() string }](request Request, err error) proto.Message {
	if detail := binaryTaskExecutionDetail(err); detail != nil {
		return detail
	}
	return binaryTaskEntityFailure(request, err)
}

func binaryTaskApproveFailure(request *taskpb.ApproveRequest, err error) proto.Message {
	if detail := binaryTaskExecutionDetail(err); detail != nil {
		return detail
	}
	return binaryWorkflowCreateFailure(request, err)
}

func binaryTaskExecutionDetail(err error) proto.Message {
	var self *serverapi.WorkflowTaskMutationSelfTargetError
	var conflict *serverapi.WorkflowTaskStartConflictError
	var resolution *serverapi.WorkflowExecutionTargetResolutionError
	var locked *serverapi.WorkflowLockedExecutionTargetError
	var branch *serverapi.WorkflowTaskInitialBranchError
	var contextSelection *serverapi.WorkflowTaskContextSelectionRequiredError
	var retained *worktreecontract.SetupRetainedError
	switch {
	case errors.As(err, &self):
		return &taskpb.SelfTargetDetails{TaskId: self.TaskID}
	case errors.As(err, &conflict) && conflict.Reason == serverapi.WorkflowTaskStartConflictAlreadyStarted:
		return &taskpb.StartConflictDetails{TaskId: conflict.TaskID, Reason: taskpb.StartConflictReason_START_CONFLICT_REASON_ALREADY_STARTED}
	case errors.As(err, &resolution):
		code, conversionErr := protoapi.TaskExecutionResolutionCode.Encode(string(resolution.Code))
		if conversionErr != nil {
			return binaryInternalFailure(conversionErr)
		}
		detail := &taskpb.ExecutionTargetResolutionDetails{Code: code, Diagnostic: resolution.Diagnostic}
		switch target := resolution.Target.(type) {
		case serverapi.WorkflowExecutionTargetResolutionCustomRef:
			detail.Target = &taskpb.ExecutionTargetResolutionDetails_RequestedRef{RequestedRef: target.RequestedRef}
		case serverapi.WorkflowExecutionTargetResolutionDefaultBranch:
			detail.Target = &taskpb.ExecutionTargetResolutionDetails_DefaultBranch{DefaultBranch: &emptypb.Empty{}}
		default:
			return binaryInternalFailure(errors.New("execution target resolution error has no supported target"))
		}
		return detail
	case errors.As(err, &locked):
		return serverapi.WorkflowLockedTargetDetails(locked.Cause)
	case errors.As(err, &branch):
		reason, conversionErr := protoapi.TaskInitialBranchReason.Encode(string(branch.Reason))
		if conversionErr != nil {
			return binaryInternalFailure(conversionErr)
		}
		return &taskpb.InitialBranchDetails{
			Reason: reason, BranchName: branch.BranchName, Ref: branch.Ref, Remote: branch.Remote,
			ExistingBranchName: branch.ExistingBranchName,
		}
	case errors.As(err, &contextSelection):
		return &taskpb.ContextSelectionRequiredDetails{TaskId: contextSelection.TaskID}
	case errors.As(err, &retained):
		return retained.Details
	default:
		return nil
	}
}

func binaryTaskDeleteFailure(request *taskpb.DeleteRequest, err error) proto.Message {
	if errors.Is(err, worktreecontract.ErrWorktreeBlocked) {
		return worktreeDeletionFailure(request, err)
	}
	return binaryTaskEntityFailure(request, err)
}

func binaryTaskEntityFailure[Request interface{ GetTaskId() string }](request Request, err error) proto.Message {
	switch {
	case errors.Is(err, workflowstore.ErrManualMoveDestinationUnlinked), errors.Is(err, workflowstore.ErrManualMoveDestinationExecutable):
		return &definitionpb.RequestValidationDetails{Code: definitionpb.RequestValidationCode_REQUEST_VALIDATION_CODE_INVALID_VALUE, Field: "target_node_id"}
	case errors.Is(err, workflowstore.ErrManualMoveSourceInProgress):
		return &definitionpb.RequestValidationDetails{Code: definitionpb.RequestValidationCode_REQUEST_VALIDATION_CODE_INVALID_VALUE, Field: "task_id"}
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, serverapi.ErrWorkflowTaskNotFound) {
		id := request.GetTaskId()
		return &taskpb.TaskNotFoundDetails{TaskId: &id}
	}
	return binaryWorkflowTaskLabelFailureDetail(nil, err)
}

func binaryTaskCreateFailure(request *taskpb.CreateRequest, err error) proto.Message {
	var selection workflowstore.TaskWorkflowSelectionError
	var conflict workflowstore.TaskCreateConflictError
	var dependency workflow.TaskDependencyPolicyError
	switch {
	case errors.As(err, &selection):
		var reason taskpb.CreateSelectionReason
		switch selection.Reason {
		case workflowstore.TaskWorkflowSelectionNoLinkedWorkflows:
			reason = taskpb.CreateSelectionReason_CREATE_SELECTION_REASON_NO_LINKED_WORKFLOWS
		case workflowstore.TaskWorkflowSelectionWorkflowNotLinked:
			reason = taskpb.CreateSelectionReason_CREATE_SELECTION_REASON_WORKFLOW_NOT_LINKED
		case workflowstore.TaskWorkflowSelectionAmbiguousWithoutDefault:
			reason = taskpb.CreateSelectionReason_CREATE_SELECTION_REASON_AMBIGUOUS_WITHOUT_DEFAULT
		default:
			return binaryInternalFailure(err)
		}
		detail := &taskpb.CreateSelectionDetails{Reason: reason, ProjectId: selection.ProjectID}
		if selection.WorkflowID != nil {
			value := selection.WorkflowID.String()
			detail.WorkflowId = &value
		}
		return detail
	case errors.As(err, &conflict) && conflict.Reason == workflowstore.TaskCreateConflictSerialization:
		return &taskpb.CreateConflictDetails{Reason: taskpb.CreateConflictReason_CREATE_CONFLICT_REASON_SERIALIZATION}
	case errors.As(err, &dependency):
		return binaryTaskDependencyFailure(dependency)
	case errors.Is(err, serverapi.ErrProjectNotFound):
		return &taskpb.LabelErrorDetails{
			Reason: taskpb.LabelErrorReason_LABEL_ERROR_REASON_PROJECT_NOT_FOUND, ProjectId: &request.ProjectId,
		}
	default:
		return binaryWorkflowTaskLabelFailureDetail(nil, err)
	}
}

func binaryTaskDependencyFailure(failure workflow.TaskDependencyPolicyError) proto.Message {
	var reason taskpb.DependencyErrorReason
	switch failure.Reason {
	case workflow.TaskDependencyMissingTask:
		reason = taskpb.DependencyErrorReason_DEPENDENCY_ERROR_REASON_MISSING_TASK
	case workflow.TaskDependencySelf:
		reason = taskpb.DependencyErrorReason_DEPENDENCY_ERROR_REASON_SELF
	case workflow.TaskDependencyProjectMismatch:
		reason = taskpb.DependencyErrorReason_DEPENDENCY_ERROR_REASON_PROJECT_MISMATCH
	case workflow.TaskDependencyReciprocal:
		reason = taskpb.DependencyErrorReason_DEPENDENCY_ERROR_REASON_RECIPROCAL
	case workflow.TaskDependencyBlockerLimit:
		reason = taskpb.DependencyErrorReason_DEPENDENCY_ERROR_REASON_BLOCKER_LIMIT
	case workflow.TaskDependencyBlockedLimit:
		reason = taskpb.DependencyErrorReason_DEPENDENCY_ERROR_REASON_BLOCKED_LIMIT
	default:
		return binaryInternalFailure(failure)
	}
	detail := &taskpb.DependencyErrorDetails{
		Reason: reason, BlockerTaskId: string(failure.BlockerTaskID), BlockedTaskId: string(failure.BlockedTaskID),
	}
	if failure.MissingTaskID != nil {
		value := string(*failure.MissingTaskID)
		detail.MissingTaskId = &value
	}
	if failure.CurrentCount != nil {
		value, err := protoapi.Int32(int(*failure.CurrentCount), "current_count")
		if err != nil {
			return binaryInternalFailure(err)
		}
		detail.CurrentCount = &value
	}
	if failure.Limit != nil {
		value, err := protoapi.Int32(int(*failure.Limit), "limit")
		if err != nil {
			return binaryInternalFailure(err)
		}
		detail.Limit = &value
	}
	return detail
}

func binaryTaskSearchFailure(request *taskpb.SearchRequest, err error) proto.Message {
	var search *serverapi.TaskSearchError
	if errors.As(err, &search) && search.Reason == serverapi.TaskSearchErrorReasonNormalizedTooShort {
		return &taskpb.NormalizedTooShortDetails{}
	}
	return binaryWorkflowCreateFailure(request, err)
}

func binaryTaskGetFailure(request *taskpb.GetRequest, err error) proto.Message {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, serverapi.ErrWorkflowTaskNotFound) {
		return &taskpb.TaskNotFoundDetails{TaskId: request.TaskId, ProjectId: request.ProjectId, ShortId: request.ShortId}
	}
	return binaryWorkflowCreateFailure(request, err)
}

func binaryTaskListFailure(request *taskpb.ListRequest, err error) proto.Message {
	var scope *serverapi.WorkflowTaskListScopeError
	if errors.As(err, &scope) {
		var reason taskpb.ListScopeErrorReason
		switch scope.Reason {
		case serverapi.WorkflowTaskListScopeReasonNoLinkedWorkflows:
			reason = taskpb.ListScopeErrorReason_LIST_SCOPE_ERROR_REASON_NO_LINKED_WORKFLOWS
		case serverapi.WorkflowTaskListScopeReasonWorkflowNotLinked:
			reason = taskpb.ListScopeErrorReason_LIST_SCOPE_ERROR_REASON_WORKFLOW_NOT_LINKED
		case serverapi.WorkflowTaskListScopeReasonWorkflowRequiredColumns:
			reason = taskpb.ListScopeErrorReason_LIST_SCOPE_ERROR_REASON_WORKFLOW_REQUIRED_FOR_COLUMNS
		default:
			return binaryInternalFailure(err)
		}
		detail := &taskpb.ListScopeErrorDetails{Reason: reason, ProjectId: request.GetProjectId()}
		if scope.WorkflowID != nil {
			value := scope.WorkflowID.String()
			detail.WorkflowId = &value
		}
		return detail
	}
	return binaryTaskReadFailure(request, err)
}

func binaryTaskReadFailure[Request interface{ GetProjectId() string }](request Request, err error) proto.Message {
	var label *serverapi.WorkflowLabelError
	var validation serverapi.WorkflowRequestValidationError
	switch {
	case errors.As(err, &label):
		switch label.Reason {
		case serverapi.WorkflowLabelErrorReasonLabelNotFound:
			return &taskpb.LabelNotFoundDetails{ProjectId: *label.ProjectID, LabelId: *label.LabelID}
		case serverapi.WorkflowLabelErrorReasonWrongProject:
			return &taskpb.WrongProjectDetails{ProjectId: *label.ProjectID, LabelId: *label.LabelID}
		case serverapi.WorkflowLabelErrorReasonInvalidFilter:
			return &taskpb.InvalidFilterDetails{Field: *label.Field}
		default:
			return binaryInternalFailure(err)
		}
	case errors.As(err, &validation):
		return &taskpb.InvalidFilterDetails{Field: validation.Field}
	default:
		return binaryWorkflowProjectFailure(request, err)
	}
}
