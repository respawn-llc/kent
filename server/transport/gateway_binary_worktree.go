package transport

import (
	"context"
	"errors"
	"io"

	"core/shared/apicontract"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/serverapi"
	"core/shared/worktreecontract"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerWorktreeGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	status := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("StatusService")
	list := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("ListService")
	selector := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("SelectorService")
	deletePreview := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("DeletePreviewService")
	createTarget := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("CreateTargetService")
	create := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("CreateService")
	transition := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("TransitionService")
	return errors.Join(
		registerWorktreeUnary(bindings, status, "Get",
			sessionRequestScope[*worktreepb.StatusRequest], apicontract.WorktreeService.GetWorktreeStatus, worktreePlatformFailure[*worktreepb.StatusRequest]),
		registerWorktreeUnary(bindings, list, "List",
			sessionRequestScope[*worktreepb.ListRequest], apicontract.WorktreeService.ListWorktrees, worktreePlatformFailure[*worktreepb.ListRequest]),
		registerWorktreeUnary(bindings, list, "ListWorkspace",
			worktreeWorkspaceScope, apicontract.WorktreeService.ListWorkspaceWorktrees, worktreePlatformFailure[*worktreepb.WorkspaceListRequest]),
		registerWorktreeUnary(bindings, selector, "Resolve",
			sessionRequestScope[*worktreepb.SelectorResolveRequest], apicontract.WorktreeService.ResolveWorktreeSelector, worktreeSelectorFailure[*worktreepb.SelectorResolveRequest]),
		registerWorktreeUnary(bindings, deletePreview, "Get",
			worktreeManagementScope[*worktreepb.DeletePreviewRequest], apicontract.WorktreeService.PreviewWorktreeDelete, worktreeDeletionFailure),
		registerWorktreeUnary(bindings, createTarget, "Resolve",
			worktreeManagementScope[*worktreepb.CreateTargetResolveRequest], apicontract.WorktreeService.ResolveWorktreeCreateTarget, worktreePlatformFailure[*worktreepb.CreateTargetResolveRequest]),
		registerWorktreeUnary(bindings, create, "Create",
			worktreeManagementScope[*worktreepb.CreateRequest],
			apicontract.WorktreeService.CreateWorktree,
			worktreeCreateFailure,
			func(_ *worktreepb.CreateRequest, err error) proto.Message {
				return worktreeCreateFailure(nil, protoapi.ClassifyWorktreeCreateValidation(err))
			}),
		registerWorktreeUnary(bindings, transition, "Enter",
			sessionRequestScope[*worktreepb.EnterRequest], apicontract.WorktreeService.EnterWorktree, worktreeEnterFailure),
		registerWorktreeUnary(bindings, transition, "Leave",
			sessionRequestScope[*worktreepb.LeaveRequest], apicontract.WorktreeService.LeaveWorktree, worktreeTransitionFailure[*worktreepb.LeaveRequest]),
		registerWorktreeUnary(bindings, transition, "Delete",
			worktreeManagementScope[*worktreepb.DeleteRequest], apicontract.WorktreeService.DeleteWorktree, worktreeDeleteFailure),
	)
}

func registerWorktreeSetupGatewayBinaryBinding(bindings map[string]gatewayBinaryBinding) error {
	service := worktreepb.File_kent_api_worktree_worktree_proto.Services().ByName("SetupService")
	return registerGatewayBinarySubscription(bindings, service, "Subscribe", worktreeSetupCompletion, nil,
		func(g *Gateway, ctx context.Context, request *worktreepb.SetupSubscribeRequest) (apicontract.WorktreeSetupSubscription, error) {
			client := g.deps.WorktreeClient()
			if client == nil {
				return nil, errors.New("worktree client is required")
			}
			return client.SubscribeWorktreeSetup(ctx, request)
		}, worktreePlatformFailure[*worktreepb.SetupSubscribeRequest])
}

func registerWorktreeUnary[
	Request gatewayRequest[Payload],
	Success proto.Message, Payload any,
](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	scope func(Request) (routeScopeParams, error),
	invoke func(apicontract.WorktreeService, context.Context, Request) (Success, error),
	failure func(Request, error) proto.Message,
	validationFailure ...func(Request, error) proto.Message,
) error {
	return registerGatewayBinaryUnary(
		bindings,
		service,
		method,
		gatewayBinaryCoreActiveOrdinary,
		scope,
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			client := g.deps.WorktreeClient()
			if client == nil {
				var zero Success
				return zero, errors.New("worktree client is required")
			}
			return invoke(client, ctx, request)
		},
		func(g *Gateway, state *connectionState, request Request, err error) proto.Message {
			if errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
				if details := worktreeManagementSelectionFailure(request, err); details != nil {
					return details
				}
				details := binaryWorkspaceNotRegisteredDetails(g, state, err)
				if workspaceRequest, ok := proto.Message(request).(*worktreepb.WorkspaceListRequest); ok {
					details.ProjectId = proto.String(workspaceRequest.ProjectId)
					details.WorkspaceId = proto.String(workspaceRequest.WorkspaceId)
				}
				return details
			}
			return failure(request, err)
		},
		validationFailure...,
	)
}

func worktreeWorkspaceScope(request *worktreepb.WorkspaceListRequest) (routeScopeParams, error) {
	return routeScopeParams{projectID: request.ProjectId, workspaceID: request.WorkspaceId}, nil
}

func worktreeManagementScope[Request interface {
	proto.Message
	GetScope() *worktreepb.ManagementScope
}](request Request) (routeScopeParams, error) {
	return routeScopeParams{worktreeManagement: request.GetScope()}, nil
}

func worktreePlatformFailure[Request proto.Message](request Request, err error) proto.Message {
	if details := worktreeManagementSelectionFailure(request, err); details != nil {
		return details
	}
	if errors.Is(err, serverapi.ErrServerAuthRequired) {
		return &authpb.AuthRequiredDetails{}
	}
	return binaryInternalFailure(err)
}

func worktreeManagementSelectionFailure(request proto.Message, err error) proto.Message {
	scoped, ok := request.(interface {
		GetScope() *worktreepb.ManagementScope
	})
	if !ok {
		return nil
	}
	target := scoped.GetScope().GetWorkspace().GetTarget()
	if target == nil {
		return nil
	}
	if errors.Is(err, serverapi.ErrProjectNotFound) {
		return &projectpb.ProjectNotFoundDetails{ProjectId: target.ProjectId}
	}
	if errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		return &projectpb.WorkspaceNotRegisteredDetails{ProjectId: proto.String(target.ProjectId), WorkspaceId: proto.String(target.WorkspaceId)}
	}
	return nil
}

func worktreeSelectorFailure[Request proto.Message](request Request, err error) proto.Message {
	var selector *worktreecontract.SelectorError
	if errors.As(err, &selector) && selector != nil && selector.Details != nil {
		return selector.Details
	}
	return worktreePlatformFailure(request, err)
}

func worktreeTransitionFailure[Request proto.Message](request Request, err error) proto.Message {
	if errors.Is(err, serverapi.ErrPendingWorkCapacity) {
		return &worktreepb.PendingWorkCapacityDetails{}
	}
	return worktreeSelectorFailure(request, err)
}

func worktreeEnterFailure(request *worktreepb.EnterRequest, err error) proto.Message {
	if details := binarySessionRetargetFailure(err); details != nil {
		return details
	}
	return worktreeTransitionFailure(request, err)
}

func worktreeDeletionFailure[Request proto.Message](request Request, err error) proto.Message {
	var blocked *worktreecontract.BlockedError
	if errors.As(err, &blocked) {
		return blocked.Details
	}
	if errors.Is(err, worktreecontract.ErrWorktreeBlocked) {
		return &worktreepb.BlockedDetails{}
	}
	return worktreeSelectorFailure(request, err)
}

func worktreeCreateFailure(request *worktreepb.CreateRequest, err error) proto.Message {
	if details := worktreeManagementSelectionFailure(request, err); details != nil {
		return details
	}
	var retained *worktreecontract.SetupRetainedError
	if errors.As(err, &retained) && retained != nil && retained.Details != nil {
		return retained.Details
	}
	var create *worktreecontract.CreateError
	if errors.As(err, &create) && create != nil {
		owner := worktreepb.CreateErrorOwner_WORKTREE_CREATE_ERROR_OWNER_FORM
		if create.Owner == worktreecontract.CreateErrorOwnerBaseRef {
			owner = worktreepb.CreateErrorOwner_WORKTREE_CREATE_ERROR_OWNER_BASE_REF
		}
		return &worktreepb.CreateFailureDetails{Owner: owner, Diagnostic: create.Diagnostic}
	}
	return worktreePlatformFailure(request, err)
}

func worktreeDeleteFailure(request *worktreepb.DeleteRequest, err error) proto.Message {
	var partial *worktreecontract.DeletePartialError
	if errors.As(err, &partial) {
		details := &worktreepb.DeletePartialDetails{
			RetargetedSessions: partial.RetargetedSessions,
			Diagnostic:         partial.Cause.Error(),
		}
		var blocked *worktreecontract.BlockedError
		if errors.As(partial.Cause, &blocked) {
			details.Blocked = blocked.Details
		} else if errors.Is(partial.Cause, worktreecontract.ErrWorktreeBlocked) {
			details.Blocked = &worktreepb.BlockedDetails{}
		}
		return details
	}
	var precondition *worktreecontract.DeletePreconditionError
	if errors.As(err, &precondition) && precondition != nil && precondition.Details != nil {
		return precondition.Details
	}
	return worktreeDeletionFailure(request, err)
}

func worktreeSetupCompletion(err error) proto.Message {
	if err == nil || errors.Is(err, io.EOF) {
		return &worktreepb.SetupCompletion{}
	}
	code, diagnostic := streamFailure(err)
	return &worktreepb.SetupCompletion{Code: code.Enum(), Diagnostic: &diagnostic}
}
