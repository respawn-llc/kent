package transport

import (
	"context"

	"core/shared/apicontract"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

func registerWorkflowStreamsGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	service := pb.File_kent_api_workflow_definition_workflow_definition_proto.Services().ByName("ProjectSubscriptionService")
	return registerGlobalBinarySubscription(bindings, service,
		func(g *Gateway, ctx context.Context, request *emptypb.Empty) (apicontract.WorkflowEventSubscription, error) {
			return g.deps.WorkflowClient().SubscribeWorkflowProject(ctx, request)
		})
}

func registerAttentionNotificationGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	service := taskpb.File_kent_api_workflow_task_attention_proto.Services().ByName("AttentionNotificationService")
	return registerGlobalBinarySubscription(bindings, service,
		func(g *Gateway, ctx context.Context, request *taskpb.AttentionNotificationSubscribeRequest) (apicontract.AttentionNotificationSubscription, error) {
			return g.deps.AttentionNotificationClient().SubscribeAttentionNotifications(ctx, request)
		})
}

func registerGlobalBinarySubscription[Request gatewayRequest[Payload], Payload any, Event proto.Message, Sub gatewaySubscription[Event]](
	bindings map[string]gatewayBinaryBinding, service protoreflect.ServiceDescriptor,
	subscribe func(*Gateway, context.Context, Request) (Sub, error),
) error {
	return registerGatewayBinarySubscription(bindings, service, "Subscribe", binaryStreamCompletion, nil, subscribe,
		func(_ Request, err error) proto.Message { return binaryAuthReadinessFailure(err) })
}
