package transport

import (
	"context"
	"errors"

	"core/shared/apicontract"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerResourceGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	service := resourcepb.File_kent_api_resource_resource_proto.Services().ByName("ResourceService")
	return errors.Join(
		registerResourceUnary(bindings, service, "ClaimResource", apicontract.ResourceService.ClaimResource),
		registerResourceUnary(bindings, service, "ReleaseResource", apicontract.ResourceService.ReleaseResource),
		registerResourceUnary(bindings, service, "CancelResourceClaim", apicontract.ResourceService.CancelResourceClaim),
		registerResourceUnary(bindings, service, "ListResources", apicontract.ResourceService.ListResources),
		registerResourceUnary(bindings, service, "InspectResource", apicontract.ResourceService.InspectResource),
	)
}

func registerResourceUnary[Request gatewayRequest[Payload], Success proto.Message, Payload any](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	invoke func(apicontract.ResourceService, context.Context, Request) (Success, error),
) error {
	return registerGatewayBinaryUnary(bindings, service, method, gatewayBinaryCoreActiveOrdinary, nil,
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			return invoke(g.deps.ResourceClient(), ctx, request)
		},
		func(_ *Gateway, _ *connectionState, _ Request, err error) proto.Message {
			var resourceErr *serverapi.ResourceError
			if errors.As(err, &resourceErr) {
				return resourceErr.Details
			}
			return binaryAuthReadinessFailure(err)
		})
}
