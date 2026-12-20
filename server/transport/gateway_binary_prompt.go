package transport

import (
	"context"
	"errors"

	"core/shared/apicontract"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerPromptGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	services := promptpb.File_kent_api_prompt_prompt_proto.Services()
	return errors.Join(
		registerPromptUnary(bindings, services.ByName("QuestionService"), "ListPending", GatewayDependencies.AskViewClient,
			apicontract.AskViewService.ListPendingAsksBySession, promptAnswerBatchFailure),
		registerPromptUnary(bindings, services.ByName("ApprovalService"), "ListPending", GatewayDependencies.ApprovalViewClient,
			apicontract.ApprovalViewService.ListPendingApprovalsBySession, promptAnswerBatchFailure),
		registerPromptUnary(bindings, services.ByName("AnswerService"), "AnswerBatch", GatewayDependencies.PromptControlClient,
			apicontract.PromptControlService.AnswerPromptBatch, promptAnswerBatchFailure),
	)
}

func registerPromptUnary[Client any, Request sessionRequest[*sharedpb.SessionSelector, Payload], Success proto.Message, Payload any](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	client func(GatewayDependencies) Client,
	invoke func(Client, context.Context, Request) (Success, error),
	failure func(error) proto.Message,
) error {
	return registerGatewayBinaryUnary(bindings, service, method, gatewayBinaryCoreActiveOrdinary,
		sessionRequestScope[Request, *sharedpb.SessionSelector, Payload],
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			return invoke(client(g.deps), ctx, request)
		},
		func(_ *Gateway, _ *connectionState, _ Request, err error) proto.Message {
			return failure(err)
		})
}

func promptAnswerBatchFailure(err error) proto.Message {
	var self *serverapi.SessionSelfTargetError
	if errors.As(err, &self) {
		return protoapi.SessionSelfTargetToProto(err, self)
	}
	var rejected *serverapi.ParentQuestionAnswerRejectedError
	if errors.As(err, &rejected) {
		return protoapi.ParentQuestionAnswerRejectedToProto(rejected)
	}
	return binaryAuthReadinessFailure(err)
}
