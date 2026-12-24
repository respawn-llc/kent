package transport

import (
	"context"
	"errors"
	"strings"

	"core/shared/apicontract"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/protocol"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func registerSessionViewGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	sessionService := sessionpb.File_kent_api_session_session_proto.Services().ByName("ReadService")
	transcriptService := transcriptpb.File_kent_api_transcript_transcript_proto.Services().ByName("ReadService")
	return errors.Join(
		registerViewedImageOriginalSource(bindings, sessionService),
		registerSessionViewUnary(bindings, sessionService, "GetIdentityLocation",
			apicontract.SessionViewService.GetSessionIdentityLocation),
		registerSessionViewUnary(bindings, sessionService, "GetPromptHistory",
			apicontract.SessionViewService.GetPromptHistory),
		registerSessionViewUnary(bindings, sessionService, "GetMainView",
			apicontract.SessionViewService.GetSessionMainView),
		registerSessionViewUnary(bindings, transcriptService, "GetPage",
			apicontract.SessionViewService.GetSessionTranscriptPage),
		registerSessionViewUnary(bindings, transcriptService, "GetLatestFinalAnswer",
			apicontract.SessionViewService.GetLatestCommittedAssistantFinalAnswer),
	)
}

func registerViewedImageOriginalSource(
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
) error {
	return registerGatewayBinaryUnary(
		bindings,
		service,
		"ResolveViewedImageOriginalSource",
		gatewayBinaryCoreActiveOrdinary,
		sessionRequestScope[*sessionpb.ViewedImageOriginalSourceRequest],
		func(
			g *Gateway,
			ctx context.Context,
			state *connectionState,
			request *sessionpb.ViewedImageOriginalSourceRequest,
		) (*sessionpb.ViewedImageOriginalSourceSuccess, error) {
			projectID, err := g.activeProjectID(ctx, state)
			if err != nil {
				return nil, err
			}
			authority, err := g.sessionReattachAuthority()
			if err != nil {
				return nil, err
			}
			sourceURL, err := authority.issueViewedImageSourceURL(viewedImageSourceDescriptor{
				ProjectID:       projectID,
				SessionID:       strings.TrimSpace(request.SessionId),
				Path:            request.Path,
				ProtocolVersion: protocol.Version,
			})
			if err != nil {
				return nil, err
			}
			return &sessionpb.ViewedImageOriginalSourceSuccess{Url: sourceURL}, nil
		},
		func(_ *Gateway, _ *connectionState, _ *sessionpb.ViewedImageOriginalSourceRequest, err error) proto.Message {
			return binaryInternalFailure(err)
		},
	)
}

func registerSessionViewUnary[
	Target runtimeControlTarget,
	Request sessionRequest[Target, Payload],
	Success proto.Message, Payload any,
](
	bindings map[string]gatewayBinaryBinding,
	service protoreflect.ServiceDescriptor,
	method protoreflect.Name,
	invoke func(apicontract.SessionViewService, context.Context, Request) (Success, error),
) error {
	return registerGatewayBinaryUnary(
		bindings, service, method, gatewayBinaryCoreActiveOrdinary,
		sessionRequestScope[Request, Target, Payload],
		func(g *Gateway, ctx context.Context, _ *connectionState, request Request) (Success, error) {
			client := g.deps.SessionViewClient()
			if client == nil {
				var zero Success
				return zero, errors.New("session view client is required")
			}
			return invoke(client, ctx, request)
		},
		func(_ *Gateway, _ *connectionState, _ Request, err error) proto.Message {
			return binaryInternalFailure(err)
		},
	)
}
