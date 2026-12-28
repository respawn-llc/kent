package client

import (
	"context"
	"fmt"

	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
)

func (c *Remote) CreateProject(ctx context.Context, request *projectpb.CreateProjectRequest) (*projectpb.CreateProjectSuccess, error) {
	return callDetailedBinary(c, ctx, projectCatalogMethod("Create"), request,
		&projectpb.CreateProjectResult{},
		projectGeneratedError)
}

func (c *Remote) UpdateProject(ctx context.Context, request *projectpb.UpdateProjectRequest) (*projectpb.UpdateProjectSuccess, error) {
	return callDetailedBinary(c, ctx, projectCatalogMethod("Update"), request,
		&projectpb.UpdateProjectResult{},
		projectGeneratedError)
}

func (c *Remote) SetDefaultWorkspace(ctx context.Context, request *projectpb.SetDefaultWorkspaceRequest) (*projectpb.SetDefaultWorkspaceSuccess, error) {
	return callDetailedBinary(c, ctx, projectCatalogMethod("SetDefaultWorkspace"), request,
		&projectpb.SetDefaultWorkspaceResult{},
		projectGeneratedError)
}

func (c *Remote) UnlinkWorkspaceFromProject(ctx context.Context, request *projectpb.UnlinkWorkspaceRequest) (*projectpb.UnlinkWorkspaceSuccess, error) {
	response, err := callDetailedBinary(c, ctx, projectCatalogMethod("UnlinkWorkspace"), request,
		&projectpb.UnlinkWorkspaceResult{},
		projectGeneratedError)
	if err != nil {
		return nil, err
	}
	if response.ProjectId != request.ProjectId {
		return nil, fmt.Errorf(
			"Project Workspace unlink response project %q does not match request project %q",
			response.ProjectId,
			request.ProjectId,
		)
	}
	return response, nil
}

func (c *Remote) DeleteProject(ctx context.Context, request *projectpb.DeleteProjectRequest) (*projectpb.DeleteProjectSuccess, error) {
	response, err := callDetailedBinary(c, ctx, projectCatalogMethod("Delete"), request,
		&projectpb.DeleteProjectResult{},
		projectGeneratedError)
	if err != nil {
		return nil, err
	}
	if response.ProjectId != request.ProjectId {
		return nil, fmt.Errorf(
			"Project delete response project %q does not match request project %q",
			response.ProjectId,
			request.ProjectId,
		)
	}
	return response, nil
}

func (c *Remote) AttachWorkspaceToProject(ctx context.Context, request *projectpb.AttachWorkspaceRequest) (*projectpb.AttachWorkspaceSuccess, error) {
	response, err := callDetailedBinary(c, ctx, projectCatalogMethod("AttachWorkspace"), request,
		&projectpb.AttachWorkspaceResult{},
		projectGeneratedError)
	if err != nil {
		return nil, err
	}
	if response.Binding.ProjectId != request.ProjectId {
		return nil, fmt.Errorf(
			"Project Workspace attach response project %q does not match request project %q",
			response.Binding.ProjectId,
			request.ProjectId,
		)
	}
	return response, nil
}

func (c *Remote) RebindWorkspace(ctx context.Context, request *projectpb.RebindWorkspaceRequest) (*projectpb.RebindWorkspaceSuccess, error) {
	return callDetailedBinary(c, ctx, projectCatalogMethod("RebindWorkspace"), request,
		&projectpb.RebindWorkspaceResult{},
		projectGeneratedError)
}

func projectGeneratedError(code string, detail proto.Message) error {
	switch typed := detail.(type) {
	case *projectpb.InvalidProjectKeyDetails:
		return serverapi.ErrInvalidProjectKey
	case *projectpb.ProjectKeyNotFoundDetails:
		return serverapi.ProjectKeyNotFoundError{ProjectKey: typed.ProjectKey}
	case *projectpb.WorkspaceBindingAmbiguousDetails:
		return protoapi.WorkspaceBindingAmbiguousFromProto(typed)
	case *projectpb.ProjectKeyConflictDetails:
		return serverapi.ProjectKeyConflictError{ProjectKey: typed.ProjectKey}
	case *projectpb.ProjectNotFoundDetails:
		return projectNotFoundError(typed)
	case *projectpb.WorkspaceAlreadyBoundDetails:
		return serverapi.ErrWorkspaceAlreadyBound
	case *projectpb.WorkspacePathMissingDetails:
		return serverapi.ErrWorkspacePathMissing
	case *projectpb.WorkspaceNotRegisteredDetails:
		return protoapi.WorkspaceNotRegisteredFromProto(typed)
	case *projectpb.WorkspaceBindingAmbiguousMutationDetails:
		return protoapi.WorkspaceBindingAmbiguousMutationFromProto(typed)
	case *projectpb.WorkspacePathIdentityDetails:
		return protoapi.WorkspacePathIdentityFromProto(typed)
	case *projectpb.WorkspaceDetachConflictDetails:
		return protoapi.WorkspaceDetachConflictFromProto(typed)
	case *projectpb.WorkspaceMutationDetails:
		return protoapi.WorkspaceMutationFromProto(typed)
	default:
		return generatedOperationFailure(code)
	}
}
