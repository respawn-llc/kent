package transport

import (
	"context"
	"errors"

	"core/shared/apicontract"
	processpb "core/shared/protoapi/gen/kent/api/process"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerProcessGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	view := processpb.File_kent_api_process_process_proto.Services().ByName("ViewService")
	control := processpb.File_kent_api_process_process_proto.Services().ByName("ControlService")
	return errors.Join(
		registerGatewayBinarySubscription(bindings, view, "Observe", binaryStreamCompletion,
			func(request *processpb.ObserveRequest) (routeScopeParams, error) {
				return routeScopeParams{processObservation: request}, nil
			},
			func(g *Gateway, ctx context.Context, request *processpb.ObserveRequest) (serverapi.ProcessObservationSubscription, error) {
				return g.deps.ProcessObservationClient().ObserveProcesses(ctx, request)
			},
			func(_ *processpb.ObserveRequest, err error) proto.Message { return binaryAuthReadinessFailure(err) }),
		registerProcessUnary(bindings, view, "List", GatewayDependencies.ProcessViewClient,
			func(request *processpb.ListRequest) (routeScopeParams, error) {
				return routeScopeParams{projectID: request.ProjectId}, nil
			}, apicontract.ProcessViewService.ListProcesses),
		registerProcessUnary(bindings, view, "Get", GatewayDependencies.ProcessViewClient,
			nil, apicontract.ProcessViewService.GetProcess),
		registerProcessUnary(bindings, control, "Kill", GatewayDependencies.ProcessControlClient,
			nil, apicontract.ProcessControlService.KillProcess),
		registerProcessUnary(bindings, control, "InlineOutput", GatewayDependencies.ProcessControlClient,
			nil, apicontract.ProcessControlService.GetInlineOutput),
	)
}

func registerProcessUnary[Client any, Request gatewayRequest[Payload], Success proto.Message, Payload any](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	client func(GatewayDependencies) Client,
	scope func(Request) (routeScopeParams, error),
	invoke func(Client, context.Context, Request) (Success, error),
) error {
	return registerGatewayBinaryUnary(bindings, service, method, gatewayBinaryCoreActiveOrdinary,
		scope,
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			return invoke(client(g.deps), ctx, request)
		},
		func(_ *Gateway, _ *connectionState, _ Request, err error) proto.Message {
			return binaryAuthReadinessFailure(err)
		})
}
