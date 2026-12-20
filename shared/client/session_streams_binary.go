package client

import (
	"context"

	"core/shared/apicontract"
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func (c *Remote) SubscribeChatSettings(ctx context.Context, request *chatsettingspb.SubscribeRequest) (apicontract.ChatSettingsSubscription, error) {
	result := &chatsettingspb.SubscribeResult{}
	return subscribeGeneratedBinary[chatsettingspb.SettingsSnapshot](c, ctx,
		bootstrapMethod(chatsettingspb.File_kent_api_chat_settings_chat_settings_proto, "ChatSettingsService", "Subscribe"),
		request, result, sessionStream(c, ctx, request), typedFailure(protoapi.ChatSettingsErrorFromProto[*chatsettingspb.ReadError]),
		binaryStreamCompletionError)
}

// Session selectors can only be converted after request validation.
func sessionStream[T string | *sharedpb.SessionSelector](c *Remote, ctx context.Context, request interface{ GetSessionId() T }) func() (subscriptionTarget, error) {
	return func() (subscriptionTarget, error) {
		var target runtimeids.SessionSelector
		switch id := any(request.GetSessionId()).(type) {
		case string:
			target = runtimeids.SessionIDFromProto(id)
		case *sharedpb.SessionSelector:
			target = protoapi.SessionSelectorFromProto(id)
		}
		_, transcript := any(request).(*transcriptpb.SubscribeRequest)
		return c.sessionSubscriptionTarget(ctx, target, transcript)
	}
}

func (c *Remote) SubscribeSessionTranscript(ctx context.Context, request *transcriptpb.SubscribeRequest) (serverapi.TranscriptSubscription, error) {
	method := bootstrapMethod(transcriptpb.File_kent_api_transcript_transcript_proto, "StreamService", "Subscribe")
	return subscribeGeneratedBinary[transcriptpb.Message](c, ctx, method, request, &transcriptpb.SubscribeResult{}, sessionStream(c, ctx, request), streamStartError, binaryStreamCompletionError)
}

func (c *Remote) SubscribeQuestionHistory(ctx context.Context, request *sessionpb.QuestionHistorySubscribeRequest) (serverapi.QuestionHistorySubscription, error) {
	return subscribeGeneratedBinary[sessionpb.QuestionHistoryEvent](c, ctx,
		bootstrapMethod(sessionpb.File_kent_api_session_session_proto, "QuestionHistoryService", "Subscribe"),
		request, &sessionpb.QuestionHistorySubscribeResult{}, sessionStream(c, ctx, request),
		streamStartError, binaryStreamCompletionError)
}

func (c *Remote) SubscribeFollowUp(ctx context.Context, request *promptpb.FollowUpWatchRequest) (serverapi.PromptFollowUpSubscription, error) {
	return subscribeGeneratedBinary[promptpb.FollowUpEvent](c, ctx,
		bootstrapMethod(promptpb.File_kent_api_prompt_prompt_proto, "FollowUpService", "Watch"),
		request, &promptpb.FollowUpStartResult{}, sessionStream(c, ctx, request),
		streamStartError, binaryStreamCompletionError)
}

func (c *Remote) SubscribeSessionAttentionNotifications(ctx context.Context, request *attentionpb.SubscribeRequest) (serverapi.SessionAttentionNotificationSubscription, error) {
	return subscribeGeneratedBinary[attentionpb.NotificationEvent](c, ctx,
		bootstrapMethod(attentionpb.File_kent_api_attention_attention_proto, "SessionService", "Subscribe"),
		request, &attentionpb.StartResult{}, sessionStream(c, ctx, request),
		streamStartError, binaryStreamCompletionError)
}

func (c *Remote) SubscribeGoalObservation(ctx context.Context, request *runtimepb.GoalObserveRequest) (serverapi.GoalObservationSubscription, error) {
	return subscribeGeneratedBinary[runtimepb.GoalObservation](c, ctx,
		bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "GoalService", "Observe"),
		request, &runtimepb.GoalObserveResult{}, sessionStream(c, ctx, request),
		streamStartError, binaryStreamCompletionError)
}
