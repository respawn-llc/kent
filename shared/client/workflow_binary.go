package client

import (
	"fmt"

	projectpb "core/shared/protoapi/gen/kent/api/project"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func workflowMethod(service, method protoreflect.Name) protoreflect.MethodDescriptor {
	return bootstrapMethod(pb.File_kent_api_workflow_definition_workflow_definition_proto, service, method)
}

type workflowEntityFailure interface {
	GetCode() string
	GetWorkflowNotFound() *pb.WorkflowNotFoundDetails
}

func workflowEntityGeneratedError[Failure workflowEntityFailure](failure Failure) error {
	if missing := failure.GetWorkflowNotFound(); missing != nil {
		return fmt.Errorf("%w: %q", serverapi.ErrWorkflowNotFound, missing.WorkflowId)
	}
	return operationCodeError(failure)
}

func workflowProjectLinkGeneratedError[Failure interface {
	workflowEntityFailure
	GetProjectNotFound() *projectpb.ProjectNotFoundDetails
}](failure Failure) error {
	if missing := failure.GetProjectNotFound(); missing != nil {
		return projectNotFoundError(missing)
	}
	return workflowEntityGeneratedError(failure)
}
