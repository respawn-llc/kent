package transport

import (
	"context"
	"database/sql"
	"errors"

	"core/server/workflowstore"
	"core/shared/apicontract"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerWorkflowGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	definitions := pb.File_kent_api_workflow_definition_workflow_definition_proto.Services().ByName("WorkflowDefinitionService")
	links := pb.File_kent_api_workflow_definition_workflow_definition_proto.Services().ByName("ProjectLinkService")
	graph := pb.File_kent_api_workflow_definition_workflow_definition_proto.Services().ByName("WorkflowGraphService")
	return errors.Join(
		registerWorkflowUnary(bindings, definitions, "Create",
			apicontract.WorkflowService.CreateWorkflow, binaryWorkflowCreateFailure),
		registerWorkflowUnary(bindings, definitions, "CreateAndLinkProject",
			apicontract.WorkflowService.CreateAndLinkWorkflowToProject, binaryWorkflowProjectFailure[*pb.CreateAndLinkProjectRequest]),
		registerWorkflowUnary(bindings, definitions, "Update",
			apicontract.WorkflowService.UpdateWorkflow, binaryWorkflowEntityFailure[*pb.UpdateRequest]),
		registerWorkflowUnary(bindings, definitions, "List",
			apicontract.WorkflowService.ListWorkflows, binaryWorkflowCreateFailure[*pb.ListRequest]),
		registerWorkflowUnary(bindings, definitions, "Get",
			apicontract.WorkflowService.GetWorkflow, binaryWorkflowEntityFailure[*pb.GetRequest]),
		registerWorkflowUnary(bindings, definitions, "DeletePreview",
			apicontract.WorkflowService.PreviewWorkflowDelete, binaryWorkflowEntityFailure[*pb.DeletePreviewRequest]),
		registerWorkflowUnary(bindings, definitions, "Delete",
			apicontract.WorkflowService.DeleteWorkflow, binaryWorkflowEntityFailure[*pb.DeleteRequest]),
		registerWorkflowUnary(bindings, links, "Link",
			apicontract.WorkflowService.LinkWorkflowToProject, binaryWorkflowLinkFailure[*pb.LinkProjectRequest]),
		registerWorkflowUnary(bindings, links, "List",
			apicontract.WorkflowService.ListProjectWorkflowLinks, binaryWorkflowProjectFailure[*pb.ListProjectLinksRequest]),
		registerWorkflowUnary(bindings, links, "SetDefault",
			apicontract.WorkflowService.SetDefaultProjectWorkflowLink, binaryWorkflowLinkFailure[*pb.SetDefaultProjectLinkRequest]),
		registerWorkflowUnary(bindings, links, "Unlink",
			apicontract.WorkflowService.UnlinkWorkflowFromProject, binaryWorkflowUnlinkFailure),
		registerWorkflowUnary(bindings, definitions, "Validate",
			apicontract.WorkflowService.ValidateWorkflow, binaryWorkflowEntityFailure[*pb.ValidateRequest]),
		registerWorkflowUnary(bindings, definitions, "ValidateScriptPath",
			apicontract.WorkflowService.ValidateWorkflowScriptPath, binaryWorkflowEntityFailure[*pb.ScriptPathValidateRequest]),
		registerWorkflowUnary(bindings, graph, "ValidateDraft",
			apicontract.WorkflowService.ValidateWorkflowGraphDraft, binaryWorkflowEntityFailure[*pb.GraphValidateDraftRequest]),
		registerWorkflowUnary(bindings, graph, "DeriveWiring",
			apicontract.WorkflowService.DeriveWorkflowGraphWiring, binaryWorkflowEntityFailure[*pb.GraphDeriveWiringRequest]),
		registerWorkflowUnary(bindings, graph, "SavePreview",
			apicontract.WorkflowService.PreviewWorkflowGraphSave, binaryWorkflowEntityFailure[*pb.GraphSavePreviewRequest]),
		registerWorkflowUnary(bindings, graph, "Save",
			apicontract.WorkflowService.SaveWorkflowGraph, binaryWorkflowEntityFailure[*pb.GraphSaveRequest]),
	)
}

func registerWorkflowUnary[Request gatewayRequest[Payload], Success proto.Message, Payload any](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	invoke func(apicontract.WorkflowService, context.Context, Request) (Success, error),
	failureDetail func(Request, error) proto.Message,
	validationFailure ...func(Request, error) proto.Message,
) error {
	return registerGatewayBinaryUnary(bindings, service, method, gatewayBinaryCoreActiveOrdinary,
		nil,
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			service := g.deps.WorkflowClient()
			if service == nil {
				var zero Success
				return zero, errors.New("workflow client is required")
			}
			return invoke(service, ctx, request)
		},
		func(_ *Gateway, _ *connectionState, request Request, err error) proto.Message {
			return failureDetail(request, err)
		}, validationFailure...)
}

func binaryWorkflowCreateFailure[Request proto.Message](_ Request, err error) proto.Message {
	if errors.Is(err, serverapi.ErrServerAuthRequired) {
		return &authpb.AuthRequiredDetails{}
	}
	return binaryInternalFailure(err)
}

func binaryWorkflowEntityFailure[Request interface{ GetWorkflowId() string }](request Request, err error) proto.Message {
	if errors.Is(err, serverapi.ErrServerAuthRequired) {
		return &authpb.AuthRequiredDetails{}
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, serverapi.ErrWorkflowNotFound) {
		return &pb.WorkflowNotFoundDetails{WorkflowId: request.GetWorkflowId()}
	}
	return binaryInternalFailure(err)
}

func binaryWorkflowProjectFailure[Request interface{ GetProjectId() string }](request Request, err error) proto.Message {
	if errors.Is(err, serverapi.ErrServerAuthRequired) {
		return &authpb.AuthRequiredDetails{}
	}
	if errors.Is(err, serverapi.ErrProjectNotFound) {
		return &projectpb.ProjectNotFoundDetails{ProjectId: request.GetProjectId()}
	}
	return binaryInternalFailure(err)
}

func binaryWorkflowLinkFailure[Request interface {
	GetWorkflowId() string
	GetProjectId() string
}](request Request, err error) proto.Message {
	if errors.Is(err, serverapi.ErrServerAuthRequired) {
		return &authpb.AuthRequiredDetails{}
	}
	if errors.Is(err, serverapi.ErrWorkflowNotFound) {
		return &pb.WorkflowNotFoundDetails{WorkflowId: request.GetWorkflowId()}
	}
	return binaryWorkflowProjectFailure(request, err)
}

func binaryWorkflowUnlinkFailure(request *pb.UnlinkProjectRequest, err error) proto.Message {
	if errors.Is(err, serverapi.ErrServerAuthRequired) {
		return &authpb.AuthRequiredDetails{}
	}
	if errors.Is(err, workflowstore.ErrReplacementDefaultInvalid) {
		return &pb.ReplacementDefaultInvalidDetails{LinkId: request.LinkId, ReplacementDefaultLinkId: request.ReplacementDefaultLinkId}
	}
	return binaryInternalFailure(err)
}
