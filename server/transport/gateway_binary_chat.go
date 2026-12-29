package transport

import (
	"context"
	"errors"

	"core/server/sessionstore"
	"core/shared/apicontract"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerChatGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	service := chatpb.File_kent_api_chat_chat_proto.Services().ByName("ChatService")
	return errors.Join(
		registerChatUnary(bindings, service, "Steer", apicontract.ChatMutationService.Steer),
		registerChatUnary(bindings, service, "Queue", apicontract.ChatMutationService.Queue),
		registerChatUnary(bindings, service, "Compact", apicontract.ChatMutationService.Compact),
	)
}

func registerChatUnary[
	Request interface {
		protoapi.ChatTargetRequest
		*Payload
	},
	Success proto.Message, Payload any,
](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	invoke func(apicontract.ChatMutationService, context.Context, Request) (Success, error),
) error {
	return registerGatewayBinaryUnary(
		bindings,
		service,
		method,
		gatewayBinaryCoreActiveOrdinary,
		chatTargetScope[Request],
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			client := g.deps.ChatMutationClient()
			if client == nil {
				var zero Success
				return zero, errors.New("Chat mutation service is required")
			}
			return invoke(client, ctx, request)
		},
		binaryChatFailure[Request],
	)
}

func chatTargetScope[Request protoapi.ChatTargetRequest](request Request) (routeScopeParams, error) {
	return routeScopeParams{chatTarget: request.GetTarget()}, nil
}

func binaryChatFailure[Request protoapi.ChatTargetRequest](
	_ *Gateway,
	_ *connectionState,
	_ Request,
	err error,
) proto.Message {
	return binaryChatDomainFailure(err)
}

func binaryChatDomainFailure(err error) proto.Message {
	var agentPreparationErr *serverapi.ChatSettingsAgentPreparationError
	switch {
	case errors.Is(err, serverapi.ErrServerAuthRequired):
		return &authpb.AuthRequiredDetails{}
	case errors.Is(err, serverapi.ErrWorkspaceNotRegistered),
		errors.Is(err, errActiveProjectRequired):
		return &chatsettingspb.WorkspaceNotRegisteredDetails{}
	case errors.As(err, &agentPreparationErr):
		category, conversionErr := binaryChatAgentPreparationCategory(agentPreparationErr.Category)
		if conversionErr != nil {
			return binaryInternalFailure(errors.Join(err, conversionErr))
		}
		return &chatsettingspb.AgentPreparationDetails{
			Agent:    agentPreparationErr.Agent,
			Category: category,
		}
	case errors.Is(err, session.ErrSessionNotFound),
		errors.Is(err, errSessionOutsideActiveProject):
		return &chatsettingspb.SessionNotFoundDetails{SessionTarget: protoapi.SessionTargetErrorContext(err)}
	}
	return binaryInternalFailure(err)
}

func binaryChatAgentPreparationCategory(
	category serverapi.ChatSettingsAgentPreparationCategory,
) (chatsettingspb.AgentPreparationCategory, error) {
	switch category {
	case serverapi.ChatSettingsAgentInvalidConfiguration:
		return chatsettingspb.AgentPreparationCategory_AGENT_PREPARATION_CATEGORY_INVALID_CONFIGURATION, nil
	case serverapi.ChatSettingsAgentProviderUnavailable:
		return chatsettingspb.AgentPreparationCategory_AGENT_PREPARATION_CATEGORY_PROVIDER_UNAVAILABLE, nil
	case serverapi.ChatSettingsAgentInternalPreparation:
		return chatsettingspb.AgentPreparationCategory_AGENT_PREPARATION_CATEGORY_INTERNAL_PREPARATION, nil
	default:
		return chatsettingspb.AgentPreparationCategory_AGENT_PREPARATION_CATEGORY_UNSPECIFIED,
			errors.New("Chat settings Agent preparation category is invalid")
	}
}
