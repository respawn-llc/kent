package client

import (
	"context"
	"errors"
	"fmt"

	"core/shared/apicontract"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	sessionretargetpb "core/shared/protoapi/gen/kent/api/session_retarget"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/serverapi"
	"core/shared/worktreecontract"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func worktreeMethod(service, method protoreflect.Name) protoreflect.MethodDescriptor {
	return bootstrapMethod(worktreepb.File_kent_api_worktree_worktree_proto, service, method)
}

func (c *Remote) GetWorktreeStatus(ctx context.Context, request *worktreepb.StatusRequest) (*worktreepb.StatusSuccess, error) {
	return callDetailedBinary(c, ctx, worktreeMethod("StatusService", "Get"), request, &worktreepb.StatusResult{}, worktreeError)
}

func (c *Remote) ListWorktrees(ctx context.Context, request *worktreepb.ListRequest) (*worktreepb.ListSuccess, error) {
	return callDetailedBinary(c, ctx, worktreeMethod("ListService", "List"), request, &worktreepb.ListResult{}, worktreeError)
}

func (c *Remote) ListWorkspaceWorktrees(ctx context.Context, request *worktreepb.WorkspaceListRequest) (*worktreepb.WorkspaceListSuccess, error) {
	success, err := callDetailedBinary(c, ctx, worktreeMethod("ListService", "ListWorkspace"), request, &worktreepb.WorkspaceListResult{},
		worktreeError)
	if err != nil {
		return nil, err
	}
	if success.WorkspaceId != request.WorkspaceId {
		return nil, invalidResponseError("workspace worktree list", fmt.Errorf(
			"response workspace %q does not match requested workspace %q",
			success.WorkspaceId,
			request.WorkspaceId,
		))
	}
	return success, nil
}

func (c *Remote) ResolveWorktreeSelector(ctx context.Context, request *worktreepb.SelectorResolveRequest) (*worktreepb.SelectorResolveSuccess, error) {
	return callDetailedBinary(c, ctx, worktreeMethod("SelectorService", "Resolve"), request, &worktreepb.SelectorResolveResult{},
		worktreeError)
}

func (c *Remote) PreviewWorktreeDelete(ctx context.Context, request *worktreepb.DeletePreviewRequest) (*worktreepb.DeletePreviewSuccess, error) {
	return callDetailedBinary(c, ctx, worktreeMethod("DeletePreviewService", "Get"), request, &worktreepb.DeletePreviewResult{},
		worktreeError)
}

func (c *Remote) ResolveWorktreeCreateTarget(ctx context.Context, request *worktreepb.CreateTargetResolveRequest) (*worktreepb.CreateTargetResolveSuccess, error) {
	return callDetailedBinary(c, ctx, worktreeMethod("CreateTargetService", "Resolve"), request, &worktreepb.CreateTargetResolveResult{}, worktreeError)
}

func (c *Remote) CreateWorktree(ctx context.Context, request *worktreepb.CreateRequest) (*worktreepb.CreateSuccess, error) {
	success, err := callDetailedBinary(c, ctx, worktreeMethod("CreateService", "Create"), request, &worktreepb.CreateResult{},
		worktreeError,
		protoapi.ClassifyWorktreeCreateValidation)
	if err != nil {
		return nil, err
	}
	workspace := request.Scope.GetWorkspace()
	hasSessionContext := workspace == nil || workspace.SessionContext != nil
	if (success.Target != nil) != hasSessionContext {
		return nil, invalidResponseError("worktree create", errors.New("Session location presence does not match management scope"))
	}
	return success, nil
}

func (c *Remote) EnterWorktree(ctx context.Context, request *worktreepb.EnterRequest) (*worktreepb.ScheduledAcknowledgement, error) {
	success, err := callDetailedBinary(c, ctx, worktreeMethod("TransitionService", "Enter"), request, &worktreepb.EnterResult{}, worktreeError)
	if err != nil {
		return nil, err
	}
	return validateWorktreeAcknowledgement("enter", request.OperationId, success)
}

func (c *Remote) LeaveWorktree(ctx context.Context, request *worktreepb.LeaveRequest) (*worktreepb.ScheduledAcknowledgement, error) {
	success, err := callDetailedBinary(c, ctx, worktreeMethod("TransitionService", "Leave"), request, &worktreepb.LeaveResult{}, worktreeError)
	if err != nil {
		return nil, err
	}
	return validateWorktreeAcknowledgement("leave", request.OperationId, success)
}

func (c *Remote) DeleteWorktree(ctx context.Context, request *worktreepb.DeleteRequest) (*worktreepb.DeleteSuccess, error) {
	return callDetailedBinary(c, ctx, worktreeMethod("TransitionService", "Delete"), request, &worktreepb.DeleteResult{},
		worktreeError)
}

func (c *Remote) SubscribeWorktreeSetup(
	ctx context.Context,
	request *worktreepb.SetupSubscribeRequest,
) (apicontract.WorktreeSetupSubscription, error) {
	method := worktreeMethod("SetupService", "Subscribe")
	return subscribeWorktreeSetupBinary(c, ctx, method, request)
}

func validateWorktreeAcknowledgement(
	operation string,
	requestedID string,
	success *worktreepb.ScheduledAcknowledgement,
) (*worktreepb.ScheduledAcknowledgement, error) {
	if success.OperationId != requestedID {
		return nil, invalidResponseError("worktree "+operation, fmt.Errorf(
			"acknowledgement operation %q does not match requested operation %q",
			success.OperationId,
			requestedID,
		))
	}
	return success, nil
}

func worktreeError(code string, detail proto.Message) error {
	switch details := detail.(type) {
	case *sessionretargetpb.SessionRetargetWorkspaceError:
		return protoapi.SessionRetargetErrorFromProto(details)
	case *worktreepb.DeletePartialDetails:
		cause := errors.New(details.Diagnostic)
		if details.Blocked != nil {
			cause = errors.Join(cause, &worktreecontract.BlockedError{Details: details.Blocked})
		}
		return &worktreecontract.DeletePartialError{
			RetargetedSessions: details.RetargetedSessions, Cause: cause,
		}
	case *projectpb.ProjectNotFoundDetails:
		return serverapi.ErrProjectNotFound
	case *projectpb.WorkspaceNotRegisteredDetails:
		return serverapi.ErrWorkspaceNotRegistered
	case *worktreepb.SelectorErrorDetails:
		return &worktreecontract.SelectorError{Details: details}
	case *worktreepb.BlockedDetails:
		return &worktreecontract.BlockedError{Details: details}
	case *worktreepb.PendingWorkCapacityDetails:
		return &serverapi.PendingWorkCapacityError{}
	case *worktreepb.DeletePreconditionDetails:
		return &worktreecontract.DeletePreconditionError{Details: details}
	case *worktreepb.CreateFailureDetails:
		owner := map[worktreepb.CreateErrorOwner]worktreecontract.CreateErrorOwner{
			worktreepb.CreateErrorOwner_WORKTREE_CREATE_ERROR_OWNER_BASE_REF: worktreecontract.CreateErrorOwnerBaseRef,
			worktreepb.CreateErrorOwner_WORKTREE_CREATE_ERROR_OWNER_FORM:     worktreecontract.CreateErrorOwnerForm,
		}[details.Owner]
		return &worktreecontract.CreateError{Owner: owner, Diagnostic: details.Diagnostic}
	case *worktreepb.SetupRetainedDetails:
		return &worktreecontract.SetupRetainedError{Details: details}
	default:
		return generatedOperationFailure(code)
	}
}
