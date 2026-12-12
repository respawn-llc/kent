package client

import (
	"context"
	"errors"
	"fmt"

	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func projectCatalogMethod(name string) protoreflect.MethodDescriptor {
	return bootstrapMethod(
		projectpb.File_kent_api_project_project_proto,
		"ProjectCatalogService",
		protoreflect.Name(name),
	)
}

func (c *Remote) ListProjects(ctx context.Context, request *projectpb.ProjectListRequest) (*projectpb.ProjectListSuccess, error) {
	return callGeneratedBinary(c, ctx, projectCatalogMethod("List"), request,
		&projectpb.ProjectListResult{},
		operationCodeError)
}

func (c *Remote) ListProjectHome(ctx context.Context, request *projectpb.ProjectHomeListRequest) (*projectpb.ProjectHomeListSuccess, error) {
	return callGeneratedBinary(c, ctx, projectCatalogMethod("ListHome"), request,
		&projectpb.ProjectHomeListResult{},
		operationCodeError)
}

func (c *Remote) ResolveProjectKey(ctx context.Context, request *projectpb.ResolveKeyRequest) (*projectpb.ResolveKeySuccess, error) {
	return callGeneratedBinary(c, ctx, projectCatalogMethod("ResolveKey"), request,
		&projectpb.ResolveKeyResult{},
		func(failure *projectpb.ResolveKeyError) error {
			if failure.GetInvalidProjectKey() != nil {
				return serverapi.ErrInvalidProjectKey
			}
			if missing := failure.GetProjectKeyNotFound(); missing != nil {
				return serverapi.ProjectKeyNotFoundError{ProjectKey: missing.ProjectKey}
			}
			return operationCodeError(failure)
		},
		func(err error) error {
			return errors.Join(serverapi.ErrInvalidProjectKey, err)
		})
}

func (c *Remote) ResolveProjectPath(ctx context.Context, request *projectpb.ResolvePathRequest) (*projectpb.ResolvePathSuccess, error) {
	return callGeneratedBinary(c, ctx, projectCatalogMethod("ResolvePath"), request,
		&projectpb.ResolvePathResult{},
		func(failure *projectpb.ResolvePathError) error {
			switch failure.Code {
			case "workspace_binding_ambiguous":
				return protoapi.WorkspaceBindingAmbiguousFromProto(failure.GetWorkspaceBindingAmbiguous())
			default:
				return projectNotFoundGeneratedError(failure)
			}
		})
}

func (c *Remote) PlanWorkspaceBinding(ctx context.Context, request *projectpb.PlanWorkspaceBindingRequest) (*projectpb.PlanWorkspaceBindingSuccess, error) {
	return callGeneratedBinary(c, ctx, projectCatalogMethod("PlanWorkspaceBinding"), request,
		&projectpb.PlanWorkspaceBindingResult{},
		operationCodeError)
}

func (c *Remote) GetProjectEdit(ctx context.Context, request *projectpb.ProjectEditGetRequest) (*projectpb.GetProjectEditSuccess, error) {
	response, err := callGeneratedBinary(c, ctx, projectCatalogMethod("GetEdit"), request,
		&projectpb.GetProjectEditResult{},
		projectNotFoundGeneratedError)
	if err != nil {
		return nil, err
	}
	if response.ProjectId != request.ProjectId {
		return nil, fmt.Errorf(
			"Project Settings response project %q does not match request project %q",
			response.ProjectId,
			request.ProjectId,
		)
	}
	return response, nil
}

func (c *Remote) ListProjectWorkspaces(ctx context.Context, request *projectpb.ProjectWorkspaceListRequest) (*projectpb.ListProjectWorkspacesSuccess, error) {
	response, err := callGeneratedBinary(c, ctx, projectCatalogMethod("ListWorkspaces"), request,
		&projectpb.ListProjectWorkspacesResult{},
		projectNotFoundGeneratedError)
	if err != nil {
		return nil, err
	}
	if err := ValidateProjectWorkspacePage(response, request); err != nil {
		return nil, err
	}
	return response, nil
}

// ValidateProjectWorkspacePage validates a catalog response against the request
// that produced it.
func ValidateProjectWorkspacePage(response *projectpb.ListProjectWorkspacesSuccess, request *projectpb.ProjectWorkspaceListRequest) error {
	if response == nil {
		return errors.New("project workspace catalog response is empty")
	}
	if request == nil {
		return errors.New("project workspace catalog request is empty")
	}
	if response.ProjectId != request.ProjectId {
		return fmt.Errorf(
			"project workspace catalog response project %q does not match request project %q",
			response.ProjectId,
			request.ProjectId,
		)
	}
	if response.Offset != request.Offset {
		return fmt.Errorf(
			"project workspace catalog response offset %d does not match request offset %d",
			response.Offset,
			request.Offset,
		)
	}
	if len(response.Workspaces) > int(request.Limit) {
		return fmt.Errorf(
			"project workspace catalog response returned %d rows for limit %d",
			len(response.Workspaces),
			request.Limit,
		)
	}
	if response.NextOffset != nil {
		expected := request.Offset + request.Limit
		if len(response.Workspaces) != int(request.Limit) || *response.NextOffset != expected {
			return fmt.Errorf(
				"project workspace catalog response next_offset %d does not continue request offset %d with limit %d",
				*response.NextOffset,
				request.Offset,
				request.Limit,
			)
		}
	}
	return nil
}

func (c *Remote) GetProjectWorkspace(ctx context.Context, request *projectpb.GetProjectWorkspaceRequest) (*projectpb.GetProjectWorkspaceSuccess, error) {
	response, err := callGeneratedBinary(c, ctx, projectCatalogMethod("GetWorkspace"), request,
		&projectpb.GetProjectWorkspaceResult{},
		projectNotFoundGeneratedError)
	if err != nil {
		return nil, err
	}
	if response.ProjectId != request.ProjectId {
		return nil, fmt.Errorf(
			"exact Project Workspace response project %q does not match request project %q",
			response.ProjectId,
			request.ProjectId,
		)
	}
	return response, nil
}

func projectNotFoundGeneratedError[Failure interface {
	GetCode() string
	GetProjectNotFound() *projectpb.ProjectNotFoundDetails
}](failure Failure) error {
	if missing := failure.GetProjectNotFound(); missing != nil {
		return projectNotFoundError(missing)
	}
	return operationCodeError(failure)
}

func projectNotFoundError(details *projectpb.ProjectNotFoundDetails) error {
	return fmt.Errorf("%w: %q", serverapi.ErrProjectNotFound, details.ProjectId)
}
