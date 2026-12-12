package transport

import (
	"context"
	"errors"

	"core/server/authmanager"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	capabilitypb "core/shared/protoapi/gen/kent/api/capability"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

func registerBootstrapGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	serverService := serverpb.File_kent_api_server_server_proto.Services().ByName("ServerService")
	authService := authpb.File_kent_api_auth_auth_proto.Services().ByName("AuthService")
	onboardingService := onboardingpb.File_kent_api_onboarding_onboarding_proto.Services().ByName("OnboardingService")
	capabilityService := capabilitypb.File_kent_api_capability_capability_proto.Services().ByName("CapabilityService")
	return errors.Join(
		registerBootstrapUnary(bindings, serverService, "GetReadiness", gatewayBinaryPreCoreOrdinary,
			invokeBinaryServerReadiness, binaryServerReadinessFailure),
		registerBootstrapUnary(bindings, serverService, "GetUpdateStatus", gatewayBinaryPreCoreOrdinary,
			invokeBinaryUpdateStatus, binaryUpdateStatusFailure),
		registerBootstrapUnary(bindings, authService, "GetConnections", gatewayBinaryPreCoreOrdinary,
			invokeBinaryGetConnections, binaryAuthFailure),
		registerBootstrapUnary(bindings, authService, "ConfigureConnection", gatewayBinaryPreCoreOrdinary,
			invokeBinaryConfigureConnection, binaryAuthFailure),
		registerBootstrapUnary(bindings, authService, "GetBootstrapStatus", gatewayBinaryPreCoreOrdinary,
			invokeBinaryAuthBootstrapStatus, binaryAuthFailure),
		registerBootstrapUnary(bindings, authService, "StartBootstrap", gatewayBinaryPreCoreOrdinary,
			invokeBinaryAuthStartBootstrap, binaryAuthFailure),
		registerBootstrapUnary(bindings, authService, "CompleteBootstrap", gatewayBinaryPreCoreOrdinary,
			invokeBinaryAuthCompleteBootstrap, binaryAuthFailure),
		registerBootstrapUnary(bindings, authService, "GetStatus", gatewayBinaryPreCoreOrdinary,
			invokeBinaryAuthStatus, binaryAuthReadinessFailure),
		registerBootstrapUnary(bindings, onboardingService, "Finalize", gatewayBinaryPreCoreOrdinary,
			invokeBinaryOnboardingFinalize, binaryOnboardingFinalizeFailure),
		registerBootstrapUnary(bindings, capabilityService, "GetFacts", gatewayBinaryPreCoreOrdinary,
			invokeBinaryCapabilityFacts, binaryCapabilityFactsFailure),
	)
}

func invokeBinaryGetConnections(g *Gateway, ctx context.Context, _ *connectionState, req *authpb.GetConnectionsRequest) (*authpb.ConnectionCatalog, error) {
	return g.bootstrap.ConnectionManagementClient().GetConnections(ctx, req)
}

func invokeBinaryConfigureConnection(g *Gateway, ctx context.Context, _ *connectionState, req *authpb.ConfigureConnectionRequest) (*emptypb.Empty, error) {
	return g.bootstrap.ConnectionManagementClient().ConfigureConnection(ctx, req)
}

func registerBootstrapUnary[
	Request gatewayRequest[Payload],
	Success proto.Message, Payload any,
](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	policy gatewayBinaryExecutionPolicy,
	invoke func(*Gateway, context.Context, *connectionState, Request) (Success, error),
	failure func(error) proto.Message,
) error {
	return registerGatewayBinaryUnary(
		bindings, service, method, policy, nil, invoke,
		func(_ *Gateway, _ *connectionState, _ Request, err error) proto.Message {
			return failure(err)
		},
	)
}

func invokeBinaryServerReadiness(
	g *Gateway,
	ctx context.Context,
	_ *connectionState,
	message *emptypb.Empty,
) (*serverpb.GetReadinessSuccess, error) {
	statusClient := g.bootstrap.ServerStatusClient()
	if statusClient == nil {
		return nil, errors.New("server status client is required")
	}
	success, err := statusClient.GetReadiness(ctx, message)
	if err != nil {
		return nil, err
	}
	if success.GetReadiness() == nil {
		return nil, errors.New("server readiness is required")
	}
	success.Readiness.ProtocolVersion = g.identity.ProtocolVersion
	return success, nil
}

func invokeBinaryUpdateStatus(
	g *Gateway,
	ctx context.Context,
	_ *connectionState,
	message *emptypb.Empty,
) (*serverpb.GetUpdateStatusSuccess, error) {
	statusClient := g.bootstrap.ServerStatusClient()
	if statusClient == nil {
		return nil, errors.New("server status client is required")
	}
	success, err := statusClient.GetUpdateStatus(ctx, message)
	if err != nil {
		return nil, err
	}
	return success, nil
}

func invokeBinaryAuthBootstrapStatus(
	g *Gateway,
	ctx context.Context,
	_ *connectionState,
	message *authpb.GetBootstrapStatusRequest,
) (*authpb.BootstrapStatus, error) {
	client := g.bootstrap.AuthBootstrapClient()
	if client == nil {
		return nil, serverapi.ErrServerAuthRequired
	}
	return client.GetBootstrapStatus(ctx, message)
}

func invokeBinaryAuthStartBootstrap(g *Gateway, ctx context.Context, _ *connectionState, message *authpb.StartBootstrapRequest) (*authpb.BootstrapStart, error) {
	client := g.bootstrap.AuthBootstrapClient()
	if client == nil {
		return nil, serverapi.ErrServerAuthRequired
	}
	return client.StartBootstrap(ctx, message)
}

func invokeBinaryAuthCompleteBootstrap(
	g *Gateway,
	ctx context.Context,
	_ *connectionState,
	message *authpb.CompleteBootstrapRequest,
) (*authpb.BootstrapCompletion, error) {
	client := g.bootstrap.AuthBootstrapClient()
	if client == nil {
		return nil, serverapi.ErrServerAuthRequired
	}
	success, err := client.CompleteBootstrap(ctx, message)
	if err != nil {
		return nil, err
	}
	return success, nil
}

func invokeBinaryAuthStatus(
	g *Gateway,
	ctx context.Context,
	_ *connectionState,
	message *authpb.GetStatusRequest,
) (*authpb.Status, error) {
	client := g.bootstrap.AuthStatusClient()
	if client == nil {
		return nil, serverapi.ErrServerAuthRequired
	}
	success, err := client.GetStatus(ctx, message)
	if err != nil {
		return nil, err
	}
	return success, nil
}

func invokeBinaryOnboardingFinalize(
	g *Gateway,
	ctx context.Context,
	_ *connectionState,
	message *onboardingpb.FinalizeRequest,
) (*onboardingpb.FinalizeSuccess, error) {
	client := g.bootstrap.OnboardingFinalizeClient()
	if client == nil {
		return nil, serverapi.NewServerNotReadyError(serverapi.ServerNotReadyOnboardingRequired, nil, nil)
	}
	success, err := client.Finalize(ctx, message)
	if err != nil {
		return nil, err
	}
	return success, nil
}

func invokeBinaryCapabilityFacts(
	g *Gateway,
	ctx context.Context,
	_ *connectionState,
	message *capabilitypb.GetFactsRequest,
) (*capabilitypb.Facts, error) {
	client := g.bootstrap.CapabilityFactsClient()
	if client == nil {
		return nil, errors.New("capability facts client is required")
	}
	success, err := client.GetFacts(ctx, message)
	if err != nil {
		return nil, err
	}
	return success, nil
}

func binaryServerReadinessFailure(err error) proto.Message {
	return binaryInternalFailure(err)
}

func binaryUpdateStatusFailure(err error) proto.Message {
	if errors.Is(err, serverapi.ErrServerAuthRequired) || errors.Is(err, auth.ErrAuthNotConfigured) {
		return &authpb.AuthRequiredDetails{}
	}
	var notReady *serverapi.ServerNotReadyError
	if errors.As(err, &notReady) {
		details, conversionErr := protoapi.ServerNotReadyToProto(notReady)
		if conversionErr == nil {
			return details
		}
	}
	return binaryInternalFailure(err)
}

func binaryAuthFailure(err error) proto.Message {
	if failure := protoapi.ConnectionFailureToProto(err); failure != nil {
		return failure
	}
	return binaryAuthReadinessFailure(err)
}

func binaryAuthReadinessFailure(err error) proto.Message {
	if errors.Is(err, serverapi.ErrServerAuthRequired) || errors.Is(err, auth.ErrAuthNotConfigured) {
		return &authpb.AuthRequiredDetails{}
	}
	return binaryInternalFailure(err)
}

func binaryOnboardingFinalizeFailure(err error) proto.Message {
	var finalizeErr *serverapi.OnboardingFinalizeError
	if errors.As(err, &finalizeErr) {
		converted, conversionErr := protoapi.OnboardingFinalizeErrorToProto(finalizeErr)
		if conversionErr == nil {
			return converted
		}
	}
	var notReady *serverapi.ServerNotReadyError
	if errors.As(err, &notReady) {
		details, conversionErr := protoapi.ServerNotReadyToProto(notReady)
		if conversionErr == nil {
			return details
		}
	}
	return binaryInternalFailure(err)
}

func binaryCapabilityFactsFailure(err error) proto.Message {
	var unsupported *serverapi.UnsupportedProviderError
	if errors.As(err, &unsupported) {
		return &capabilitypb.UnsupportedProviderDetails{ProviderId: unsupported.ProviderID}
	}
	return binaryInternalFailure(err)
}
