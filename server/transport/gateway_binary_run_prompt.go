package transport

import (
	"context"
	"errors"
	"sync"

	"core/shared/protoapi"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
)

func registerRunPromptGatewayBinaryBinding(bindings map[string]gatewayBinaryBinding) error {
	method := runpromptpb.File_kent_api_run_prompt_run_prompt_proto.Services().ByName("RunService").Methods().ByName("Prompt")
	return registerGatewayProgress(bindings, method,
		func(request *runpromptpb.Request, err error) proto.Message {
			if errors.Is(err, serverapi.ErrRunProgressOverflow) {
				return &runpromptpb.ProgressOverflow{}
			}
			var rejected *serverapi.RunSelectionRejectedError
			if errors.As(err, &rejected) {
				return &chatsettingspb.MutationRejected{Reason: rejected.Reason}
			}
			var denied *serverapi.SubagentLaunchDeniedError
			if errors.As(err, &denied) && denied.Kind == serverapi.SubagentLaunchDenialCallerMissing {
				if request.CallerSessionId != nil {
					return &runpromptpb.Error{
						Code: "caller_session_not_found",
						Detail: &runpromptpb.Error_CallerSessionNotFound{
							CallerSessionNotFound: &sessionlaunchpb.SessionNotFoundDetails{SessionId: request.CallerSessionId},
						},
					}
				}
			}
			if denied != nil {
				details, conversionErr := protoapi.SubagentLaunchDeniedToProto(denied)
				if conversionErr != nil {
					return binaryInternalFailure(errors.Join(err, conversionErr))
				}
				return details
			}
			return binaryAuthReadinessFailure(err)
		},
		func(g *Gateway, ctx context.Context, state *connectionState, request *runpromptpb.Request, emit func(context.Context, proto.Message) error) (proto.Message, error) {
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			client, err := g.runPromptClientForState(runCtx, state)
			if err != nil {
				return nil, err
			}
			var mu sync.Mutex
			var progressErr error
			sink := serverapi.RunPromptProgressFunc(func(progressCtx context.Context, event *runpromptpb.ProgressEvent) {
				mu.Lock()
				defer mu.Unlock()
				if progressErr != nil || runCtx.Err() != nil {
					return
				}
				writeCtx, cancelWrite := context.WithCancel(progressCtx)
				defer cancelWrite()
				stop := context.AfterFunc(runCtx, cancelWrite)
				defer stop()
				if err := emit(writeCtx, event); err != nil && progressCtx.Err() == nil {
					progressErr = err
					cancel()
				}
			})
			result, runErr := client.RunPrompt(runCtx, request, sink)
			mu.Lock()
			err = errors.Join(runErr, progressErr)
			mu.Unlock()
			return result, err
		})
}
