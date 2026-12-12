package transport

import (
	"context"
	"errors"
	"fmt"
	"io"

	"core/shared/apicontract"
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

func registerSessionStreamsGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	return errors.Join(
		registerSessionBinarySubscription(bindings,
			chatsettingspb.File_kent_api_chat_settings_chat_settings_proto.Services().ByName("ChatSettingsService"), "Subscribe",
			func(g *Gateway, ctx context.Context, request *chatsettingspb.SubscribeRequest) (apicontract.ChatSettingsSubscription, error) {
				return g.deps.ChatSettingsClient().SubscribeChatSettings(ctx, request)
			}),
		registerSessionBinarySubscription(bindings,
			transcriptpb.File_kent_api_transcript_transcript_proto.Services().ByName("StreamService"), "Subscribe",
			func(g *Gateway, ctx context.Context, request *transcriptpb.SubscribeRequest) (serverapi.TranscriptSubscription, error) {
				return g.deps.SessionTranscriptClient().SubscribeSessionTranscript(ctx, request)
			}),
		registerSessionBinarySubscription(bindings,
			sessionpb.File_kent_api_session_session_proto.Services().ByName("QuestionHistoryService"), "Subscribe",
			func(g *Gateway, ctx context.Context, request *sessionpb.QuestionHistorySubscribeRequest) (serverapi.QuestionHistorySubscription, error) {
				return g.deps.SessionViewClient().SubscribeQuestionHistory(ctx, request)
			}),
		registerSessionBinarySubscription(bindings,
			promptpb.File_kent_api_prompt_prompt_proto.Services().ByName("FollowUpService"), "Watch",
			func(g *Gateway, ctx context.Context, request *promptpb.FollowUpWatchRequest) (serverapi.PromptFollowUpSubscription, error) {
				return g.deps.PromptControlClient().SubscribeFollowUp(ctx, request)
			}),
		registerSessionBinarySubscription(bindings,
			attentionpb.File_kent_api_attention_attention_proto.Services().ByName("SessionService"), "Subscribe",
			func(g *Gateway, ctx context.Context, request *attentionpb.SubscribeRequest) (serverapi.SessionAttentionNotificationSubscription, error) {
				return g.deps.AttentionNotificationClient().SubscribeSessionAttentionNotifications(ctx, request)
			}),
		registerSessionBinarySubscription(bindings,
			runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("GoalService"), "Observe",
			func(g *Gateway, ctx context.Context, request *runtimepb.GoalObserveRequest) (serverapi.GoalObservationSubscription, error) {
				return g.deps.GoalObservationClient().SubscribeGoalObservation(ctx, request)
			}),
	)
}

func registerSessionBinarySubscription[
	Target runtimeControlTarget,
	Request sessionRequest[Target, Payload],
	Event proto.Message, Sub gatewaySubscription[Event], Payload any,
](
	bindings map[string]gatewayBinaryBinding, service protoreflect.ServiceDescriptor, methodName protoreflect.Name,
	subscribe func(*Gateway, context.Context, Request) (Sub, error),
) error {
	return registerGatewayBinarySubscription(bindings, service, methodName, binaryStreamCompletion,
		sessionRequestScope[Request, Target, Payload],
		subscribe,
		func(_ Request, err error) proto.Message { return binaryAuthReadinessFailure(err) })
}

func registerGatewayBinarySubscription[
	Request gatewayRequest[Payload],
	Event proto.Message, Sub gatewaySubscription[Event], Payload any,
](
	bindings map[string]gatewayBinaryBinding, service protoreflect.ServiceDescriptor, methodName protoreflect.Name,
	complete func(error) proto.Message,
	scope func(Request) (routeScopeParams, error),
	subscribe func(*Gateway, context.Context, Request) (Sub, error),
	failure func(Request, error) proto.Message,
) error {
	if service == nil {
		return errors.New("generated subscription service is required")
	}
	method := service.Methods().ByName(methodName)
	associated, err := protoapi.ResolveSubscriptionOperations(method)
	if err != nil {
		return err
	}
	start, err := protoapi.SuccessResult(method, &emptypb.Empty{})
	if err != nil {
		return err
	}
	binding := newGatewayBinding(associated.Subscribe, gatewayBinaryCoreActiveOrdinary, scope,
		func(_ *Gateway, _ *connectionState, request Request, err error) proto.Message {
			return failure(request, err)
		})
	binding.associated = &associated
	binding.start = start
	binding.complete = complete
	binding.subscribe = func(g *Gateway, ctx context.Context, _ *connectionState, message proto.Message) (gatewayBinarySubscriber, error) {
		request, ok := message.(Request)
		if !ok {
			return nil, fmt.Errorf("%s request type is invalid", associated.Subscribe.Name)
		}
		sub, err := subscribe(g, ctx, request)
		if err != nil {
			return nil, err
		}
		return gatewayBinaryStreamSubscriber[Event]{sub}, nil
	}
	bindings[associated.Subscribe.Name] = binding
	return nil
}

type gatewayBinaryStreamSubscriber[Event proto.Message] struct {
	gatewaySubscription[Event]
}

type gatewaySubscription[Event any] interface {
	Next(context.Context) (Event, error)
	Close() error
}

func (s gatewayBinaryStreamSubscriber[Event]) Next(ctx context.Context) (proto.Message, error) {
	return s.gatewaySubscription.Next(ctx)
}

func binaryStreamCompletion(err error) proto.Message {
	completion := &sharedpb.StreamCompletion{}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return completion
	}
	code, message := streamFailure(err)
	completion.Code = code.Enum()
	completion.Message = proto.String(message)
	if reason, ok := serverapi.TranscriptCloseReasonOf(err); ok {
		switch reason {
		case serverapi.TranscriptCloseReasonSubscriberOverflow:
			completion.TranscriptCloseReason = sharedpb.TranscriptCloseReason_TRANSCRIPT_CLOSE_REASON_SUBSCRIBER_OVERFLOW.Enum()
		case serverapi.TranscriptCloseReasonContractViolation:
			completion.TranscriptCloseReason = sharedpb.TranscriptCloseReason_TRANSCRIPT_CLOSE_REASON_CONTRACT_VIOLATION.Enum()
		}
	}
	return completion
}
