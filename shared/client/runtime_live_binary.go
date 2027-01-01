package client

import (
	"context"
	"errors"

	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/runtimeids"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
)

func (c *Remote) LiveSteer(ctx context.Context, request *runtimepb.LiveSteerRequest) (*runtimepb.LiveSteerSuccess, error) {
	response, err := callDetailedBinary(c, ctx,
		bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "LiveService", "Steer"),
		request, &runtimepb.LiveSteerResult{}, runtimeLiveGeneratedError)
	if err != nil {
		return nil, err
	}
	if selected, ok := request.SessionId.Value.(*sharedpb.SessionSelector_SessionId); ok {
		if err := validateRuntimeLiveResponseSession("runtime live steer", selected.SessionId, response.Session.SessionId); err != nil {
			return nil, err
		}
	}
	return response, nil
}

func (c *Remote) LiveStop(ctx context.Context, request *runtimepb.LiveStopRequest) (*runtimepb.LiveStopSuccess, error) {
	return callDetailedBinary(c, ctx,
		bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "LiveService", "Stop"),
		request, &runtimepb.LiveStopResult{}, runtimeLiveGeneratedError)
}

func (c *Remote) LiveWait(ctx context.Context, request *runtimepb.LiveWaitRequest) (*runtimepb.LiveWaitSuccess, error) {
	response, err := callDetailedBinary(c, ctx,
		bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "LiveService", "Wait"),
		request, &runtimepb.LiveWaitResult{}, runtimeLiveGeneratedError)
	if err != nil {
		return nil, err
	}
	if selected, ok := request.SessionId.Value.(*sharedpb.SessionSelector_SessionId); ok {
		if err := validateRuntimeLiveResponseSession("runtime live wait", selected.SessionId, response.SessionId); err != nil {
			return nil, err
		}
	}
	return response, nil
}

func (c *Remote) LiveWatch(ctx context.Context, request *promptpb.LiveWatchRequest) (*promptpb.LiveWatchSuccess, error) {
	response, err := callDetailedBinary(c, ctx,
		bootstrapMethod(promptpb.File_kent_api_prompt_prompt_proto, "LiveWatchService", "Watch"),
		request, &promptpb.LiveWatchResult{}, runtimeLiveGeneratedError)
	if err != nil {
		return nil, err
	}
	if selected, ok := request.SessionId.Value.(*sharedpb.SessionSelector_SessionId); ok {
		if err := validateRuntimeLiveResponseSession("runtime live watch", selected.SessionId, response.SessionId); err != nil {
			return nil, err
		}
	}
	return response, nil
}

func runtimeLiveGeneratedError(code string, detail proto.Message) error {
	switch typed := detail.(type) {
	case *resourcepb.Failure:
		return &serverapi.ResourceError{Details: typed}
	case *runtimepb.LiveWaitNoFinalDetails:
		return protoapi.SessionTargetErrorFromProto(typed.Target, &serverapi.NoFinalAnswerError{Cleanup: typed.Cleanup})
	case *sharedpb.SessionIdentity:
		switch code {
		case "no_active_run":
			return protoapi.SessionTargetErrorFromProto(typed, serverapi.ErrRuntimeNoActiveRun)
		case "prompts_excluded":
			return protoapi.SessionTargetErrorFromProto(typed, serverapi.ErrRuntimeWatchPromptsExcluded)
		case "workflow_scope_closed":
			return protoapi.SessionTargetErrorFromProto(typed, serverapi.ErrWorkflowSteerScopeClosed)
		}
	case *runtimepb.WorkflowSteerResumeRequiredDetails:
		taskID, err := runtimeids.TaskIDFromProto(typed.TaskId)
		if err != nil {
			return err
		}
		return protoapi.SessionTargetErrorFromProto(typed.Session, &serverapi.WorkflowSteerResumeRequired{TaskID: taskID})
	case *sharedpb.InternalFailureDetails:
		return errors.Join(serverapi.ErrStreamFailed, protoapi.InternalFailureFromProto(typed))
	}
	return runtimeControlGeneratedError(code, detail)
}
