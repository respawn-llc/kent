package client

import (
	"fmt"

	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func workflowMethod(service, method protoreflect.Name) protoreflect.MethodDescriptor {
	return bootstrapMethod(pb.File_kent_api_workflow_definition_workflow_definition_proto, service, method)
}

func workflowGeneratedError(code string, detail proto.Message) error {
	switch typed := detail.(type) {
	case *pb.WorkflowNotFoundDetails:
		return fmt.Errorf("%w: %q", serverapi.ErrWorkflowNotFound, typed.WorkflowId)
	case *pb.ReplacementDefaultInvalidDetails:
		return fmt.Errorf("replacement default workflow link is invalid for link %q", typed.LinkId)
	default:
		return projectGeneratedError(code, detail)
	}
}
