package transport

import (
	"context"
	"errors"

	"core/shared/apicontract"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

func runtimePendingWorkClient(deps GatewayDependencies) apicontract.RuntimePendingWorkService {
	client, ok := deps.RuntimeControlClient().(apicontract.RuntimePendingWorkService)
	if !ok {
		panic("Runtime Pending Work service is unavailable")
	}
	return client
}

func binaryRuntimeControlFailure(err error) proto.Message {
	var rejected *serverapi.RuntimeCommandNotAcceptedError
	var notPending *serverapi.PendingWorkNotPendingError
	var commandErr *serverapi.PromptCommandError
	var self *serverapi.SessionSelfTargetError
	switch {
	case errors.As(err, &self):
		return protoapi.SessionSelfTargetToProto(err, self)
	case errors.As(err, &rejected):
		return protoapi.RuntimeCommandNotAcceptedToProto(protoapi.SessionTargetErrorContext(err), rejected)
	case errors.As(err, &notPending):
		return &runtimepb.PendingWorkNotPendingDetails{ItemId: notPending.ItemID.String()}
	case errors.As(err, &commandErr):
		detail, conversionErr := protoapi.PromptCommandErrorToProto(commandErr)
		if conversionErr != nil {
			return binaryInternalFailure(errors.Join(err, conversionErr))
		}
		return detail
	case errors.Is(err, serverapi.ErrRuntimeUnavailable):
		return &runtimepb.RuntimeUnavailableDetails{SessionTarget: protoapi.SessionTargetErrorContext(err)}
	case errors.Is(err, serverapi.ErrManualCompactionTooSoon):
		return &chatpb.ManualCompactionTooSoonDetails{}
	case errors.Is(err, serverapi.ErrManualCompactionDisabled):
		return &chatpb.ManualCompactionDisabledDetails{}
	case errors.Is(err, serverapi.ErrManualCompactionActive):
		return &chatpb.ManualCompactionActiveDetails{}
	default:
		return binaryAuthReadinessFailure(err)
	}
}

func registerRuntimeControlGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	return errors.Join(
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("SettingsService"), "SetSessionName",
			func(client apicontract.RuntimeControlService, ctx context.Context, request *runtimepb.SetSessionNameRequest) (*emptypb.Empty, error) {
				if err := client.SetSessionName(ctx, request); err != nil {
					return nil, err
				}
				return &emptypb.Empty{}, nil
			}),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, transcriptpb.File_kent_api_transcript_transcript_proto.Services().ByName("FeedbackService"), "ReportOperatorFeedback",
			func(client apicontract.RuntimeControlService, ctx context.Context, request *transcriptpb.ReportOperatorFeedbackRequest) (*emptypb.Empty, error) {
				if err := client.ReportOperatorFeedback(ctx, request); err != nil {
					return nil, err
				}
				return &emptypb.Empty{}, nil
			}),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("TurnService"), "SubmitUserTurn",
			apicontract.RuntimeControlService.SubmitUserTurn),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("TurnService"), "CompactContext",
			func(client apicontract.RuntimeControlService, ctx context.Context, request *runtimepb.CompactContextRequest) (*emptypb.Empty, error) {
				if err := client.CompactContext(ctx, request); err != nil {
					return nil, err
				}
				return &emptypb.Empty{}, nil
			}),
		registerRuntimeControlUnary(bindings, runtimePendingWorkClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("TurnService"), "ListPendingWork",
			apicontract.RuntimePendingWorkService.ListPendingWork),
		registerRuntimeControlUnary(bindings, runtimePendingWorkClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("TurnService"), "RemovePendingWork",
			apicontract.RuntimePendingWorkService.RemovePendingWork),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, promptpb.File_kent_api_prompt_prompt_proto.Services().ByName("HistoryService"), "Record",
			func(client apicontract.RuntimeControlService, ctx context.Context, request *promptpb.RecordHistoryRequest) (*emptypb.Empty, error) {
				if err := client.RecordPromptHistory(ctx, request); err != nil {
					return nil, err
				}
				return &emptypb.Empty{}, nil
			}),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("GoalService"), "Show",
			apicontract.RuntimeControlService.ShowGoal),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("GoalService"), "Pause",
			apicontract.RuntimeControlService.PauseGoal),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("GoalService"), "Resume",
			apicontract.RuntimeControlService.ResumeGoal),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("GoalService"), "Complete",
			apicontract.RuntimeControlService.CompleteGoal,
			func(_ *runtimepb.GoalMutationRequest, err error) proto.Message {
				if blockers := protoapi.ResourceBlockersToProto(err); blockers != nil {
					return blockers
				}
				return nil
			}),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeControlClient, runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("GoalService"), "Clear",
			apicontract.RuntimeControlService.ClearGoal),
	)
}

type runtimeControlTarget interface {
	string | *sharedpb.SessionSelector
}

type sessionRequest[Target runtimeControlTarget, Payload any] interface {
	gatewayRequest[Payload]
	GetSessionId() Target
}

func sessionRequestScope[Request sessionRequest[Target, Payload], Target runtimeControlTarget, Payload any](request Request) (routeScopeParams, error) {
	switch value := any(request.GetSessionId()).(type) {
	case string:
		return routeScopeParams{sessionID: value}, nil
	case *sharedpb.SessionSelector:
		return routeScopeParams{sessionSelector: value}, nil
	default:
		panic("invalid Runtime control target")
	}
}

func registerRuntimeControlUnary[Service any, Target runtimeControlTarget, Request sessionRequest[Target, Payload], Success proto.Message, Payload any](
	bindings map[string]gatewayBinaryBinding, resolve func(GatewayDependencies) Service, service protoreflect.ServiceDescriptor, method protoreflect.Name,
	invoke func(Service, context.Context, Request) (Success, error),
	failure ...func(Request, error) proto.Message,
) error {
	if len(failure) > 1 {
		return errors.New("runtime unary binding accepts one failure classifier")
	}
	return registerGatewayBinaryUnary(bindings, service, method, gatewayBinaryCoreActiveOrdinary,
		sessionRequestScope[Request, Target, Payload],
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			client := resolve(g.deps)
			if any(client) == nil {
				var zero Success
				return zero, errors.New("runtime control client is required")
			}
			return invoke(client, ctx, request)
		},
		func(g *Gateway, _ *connectionState, request Request, err error) proto.Message {
			if errors.Is(err, serverapi.ErrServerAuthRequired) {
				return binaryAuthReadinessFailure(err)
			}
			var self *serverapi.SessionSelfTargetError
			if errors.As(err, &self) {
				return protoapi.SessionSelfTargetToProto(err, self)
			}
			if len(failure) == 1 && failure[0] != nil {
				if detail := failure[0](request, err); detail != nil {
					return detail
				}
			}
			return binaryRuntimeControlFailure(err)
		})
}
