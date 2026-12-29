package transport

import (
	"context"
	"errors"

	"core/shared/apicontract"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerProjectReadGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	service := projectpb.File_kent_api_project_project_proto.Services().ByName("ProjectCatalogService")
	return errors.Join(
		registerProjectViewUnary(bindings, service, "List",
			apicontract.ProjectViewService.ListProjects, internalProjectFailure[*projectpb.ProjectListRequest]),
		registerProjectViewUnary(bindings, service, "ListHome",
			apicontract.ProjectViewService.ListProjectHome, internalProjectFailure[*projectpb.ProjectHomeListRequest]),
		registerProjectViewUnary(bindings, service, "ResolveKey",
			apicontract.ProjectViewService.ResolveProjectKey, binaryProjectResolveKeyFailure,
			func(_ *projectpb.ResolveKeyRequest, _ error) proto.Message {
				return &projectpb.InvalidProjectKeyDetails{}
			}),
		registerProjectViewUnary(bindings, service, "ResolvePath",
			apicontract.ProjectViewService.ResolveProjectPath, binaryProjectResolvePathFailure),
		registerProjectViewUnary(bindings, service, "PlanWorkspaceBinding",
			apicontract.ProjectViewService.PlanWorkspaceBinding, internalProjectFailure[*projectpb.PlanWorkspaceBindingRequest]),
		registerProjectViewUnary(bindings, service, "GetEdit",
			apicontract.ProjectViewService.GetProjectEdit, projectRequestNotFoundFailure[*projectpb.ProjectEditGetRequest]),
		registerProjectViewUnary(bindings, service, "ListWorkspaces",
			apicontract.ProjectViewService.ListProjectWorkspaces, projectRequestNotFoundFailure[*projectpb.ProjectWorkspaceListRequest]),
		registerProjectViewUnary(bindings, service, "GetWorkspace",
			apicontract.ProjectViewService.GetProjectWorkspace, projectRequestNotFoundFailure[*projectpb.GetProjectWorkspaceRequest]),
	)
}

func internalProjectFailure[Request proto.Message](_ Request, err error) proto.Message {
	return binaryInternalFailure(err)
}

func binaryProjectResolveKeyFailure(_ *projectpb.ResolveKeyRequest, err error) proto.Message {
	var missing serverapi.ProjectKeyNotFoundError
	if errors.As(err, &missing) {
		return &projectpb.ProjectKeyNotFoundDetails{ProjectKey: missing.ProjectKey}
	}
	return binaryInternalFailure(err)
}

func binaryProjectResolvePathFailure(request *projectpb.ResolvePathRequest, err error) proto.Message {
	if ambiguous, ok := serverapi.AsWorkspaceBindingAmbiguous(err); ok {
		return protoapi.WorkspaceBindingAmbiguousToProto(ambiguous)
	}
	if preferred, ok := request.ProjectSelection.(*projectpb.ResolvePathRequest_PreferredProjectId); ok {
		return projectNotFoundFailure(preferred.PreferredProjectId, err)
	}
	return projectRequestNotFoundFailure(request, err)
}

type projectIDRequest interface {
	proto.Message
	GetProjectId() string
}

func projectRequestNotFoundFailure[Request projectIDRequest](request Request, err error) proto.Message {
	return projectNotFoundFailure(request.GetProjectId(), err)
}

func registerProjectViewUnary[
	Request gatewayRequest[Payload],
	Success proto.Message, Payload any,
](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	invoke func(apicontract.ProjectViewService, context.Context, Request) (Success, error),
	failureDetail func(Request, error) proto.Message,
	validationFailure ...func(Request, error) proto.Message,
) error {
	return registerGatewayBinaryUnary(
		bindings,
		service,
		method,
		gatewayBinaryCoreActiveOrdinary,
		nil,
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			client := g.deps.ProjectViewClient()
			if client == nil {
				var zero Success
				return zero, errors.New("project view client is required")
			}
			return invoke(client, ctx, request)
		},
		func(_ *Gateway, _ *connectionState, request Request, err error) proto.Message {
			return failureDetail(request, err)
		},
		validationFailure...,
	)
}

func projectNotFoundFailure(projectID string, err error) proto.Message {
	if errors.Is(err, serverapi.ErrProjectNotFound) {
		return &projectpb.ProjectNotFoundDetails{ProjectId: projectID}
	}
	return binaryInternalFailure(err)
}
