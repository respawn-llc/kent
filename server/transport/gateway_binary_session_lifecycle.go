package transport

import (
	"context"
	"errors"

	"core/shared/apicontract"
	"core/shared/protoapi"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerSessionLifecycleGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	return errors.Join(
		registerSessionLifecycleUnary(bindings, "Promote",
			apicontract.SessionLifecycleService.Promote),
		registerSessionLifecycleUnary(bindings, "GetInitialInput",
			apicontract.SessionLifecycleService.GetInitialInput),
		registerSessionLifecycleUnary(bindings, "PersistInputDraft",
			apicontract.SessionLifecycleService.PersistInputDraft),
		registerSessionLifecycleUnary(bindings, "RetargetWorkspace",
			apicontract.SessionLifecycleService.RetargetSessionWorkspace),
		registerSessionLifecycleUnary(bindings, "ResolveTransition",
			apicontract.SessionLifecycleService.ResolveTransition),
	)
}

func registerSessionLifecycleUnary[Target runtimeControlTarget, Request sessionRequest[Target, Payload], Success proto.Message, Payload any](
	bindings map[string]gatewayBinaryBinding,
	name protoreflect.Name,
	invoke func(apicontract.SessionLifecycleService, context.Context, Request) (Success, error),
) error {
	return registerGatewayBinaryUnary(bindings,
		sessionlaunchpb.File_kent_api_session_launch_session_lifecycle_proto.Services().ByName("SessionLifecycleService"),
		name, gatewayBinaryCoreActiveOrdinary,
		sessionRequestScope[Request, Target, Payload],
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			return invoke(g.deps.SessionLifecycleClient(), ctx, request)
		},
		func(_ *Gateway, _ *connectionState, _ Request, err error) proto.Message {
			if details := binarySessionRetargetFailure(err); details != nil {
				return details
			}
			return binaryAuthReadinessFailure(err)
		})
}

func binarySessionRetargetFailure(err error) proto.Message {
	var retarget *serverapi.SessionRetargetError
	if !errors.As(err, &retarget) {
		return nil
	}
	details, conversionErr := protoapi.SessionRetargetErrorToProto(retarget)
	if conversionErr != nil {
		return binaryInternalFailure(conversionErr)
	}
	return details
}
