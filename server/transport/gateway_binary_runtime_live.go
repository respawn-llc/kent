package transport

import (
	"errors"

	"core/shared/apicontract"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
)

func registerRuntimeLiveGatewayBinaryBindings(bindings map[string]gatewayBinaryBinding) error {
	service := runtimepb.File_kent_api_runtime_runtime_proto.Services().ByName("LiveService")
	return errors.Join(
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeLiveControlClient, service, "Steer",
			apicontract.RuntimeLiveControlService.LiveSteer,
			func(_ *runtimepb.LiveSteerRequest, err error) proto.Message {
				var resume *serverapi.WorkflowSteerResumeRequired
				if !errors.As(err, &resume) && !errors.Is(err, serverapi.ErrWorkflowSteerScopeClosed) {
					return nil
				}
				identity, identityErr := protoapi.SessionTargetErrorIdentity(err)
				if identityErr != nil {
					return binaryInternalFailure(errors.Join(err, identityErr))
				}
				if resume != nil {
					return &runtimepb.LiveSteerError{Code: "workflow_resume_required", Detail: &runtimepb.LiveSteerError_WorkflowResumeRequired{
						WorkflowResumeRequired: &runtimepb.WorkflowSteerResumeRequiredDetails{Session: identity, TaskId: resume.TaskID.String()},
					}}
				}
				return &runtimepb.LiveSteerError{Code: "workflow_scope_closed", Detail: &runtimepb.LiveSteerError_WorkflowScopeClosed{WorkflowScopeClosed: identity}}
			}),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeLiveControlClient, service, "Stop",
			apicontract.RuntimeLiveControlService.LiveStop),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeLiveControlClient, service, "Wait",
			apicontract.RuntimeLiveControlService.LiveWait,
			func(_ *runtimepb.LiveWaitRequest, err error) proto.Message {
				if failure := serverapi.ResourceFailureDetails(err); failure != nil {
					return failure
				}
				if !errors.Is(err, serverapi.ErrRuntimeNoActiveRun) && !errors.Is(err, serverapi.ErrRuntimeNoFinalAnswer) {
					return nil
				}
				identity, identityErr := protoapi.SessionTargetErrorIdentity(err)
				if identityErr != nil {
					return binaryInternalFailure(errors.Join(err, identityErr))
				}
				switch {
				case errors.Is(err, serverapi.ErrRuntimeNoActiveRun):
					return &runtimepb.LiveWaitError{Code: "no_active_run", Detail: &runtimepb.LiveWaitError_NoActiveRun{NoActiveRun: identity}}
				case errors.Is(err, serverapi.ErrRuntimeNoFinalAnswer):
					return &runtimepb.LiveWaitNoFinalDetails{Target: identity, Cleanup: serverapi.NoFinalCleanup(err)}
				}
				return nil
			}),
		registerRuntimeControlUnary(bindings, GatewayDependencies.RuntimeLiveControlClient, promptpb.File_kent_api_prompt_prompt_proto.Services().ByName("LiveWatchService"), "Watch",
			apicontract.RuntimeLiveControlService.LiveWatch,
			func(_ *promptpb.LiveWatchRequest, err error) proto.Message {
				if failure := serverapi.ResourceFailureDetails(err); failure != nil {
					return failure
				}
				switch {
				case errors.Is(err, serverapi.ErrRuntimeWatchPromptsExcluded),
					errors.Is(err, serverapi.ErrRuntimeNoActiveRun):
					identity, identityErr := protoapi.SessionTargetErrorIdentity(err)
					if identityErr != nil {
						return binaryInternalFailure(errors.Join(err, identityErr))
					}
					if errors.Is(err, serverapi.ErrRuntimeWatchPromptsExcluded) {
						return &promptpb.LiveWatchError{
							Code:   "prompts_excluded",
							Detail: &promptpb.LiveWatchError_PromptsExcluded{PromptsExcluded: identity},
						}
					}
					return &promptpb.LiveWatchError{Code: "no_active_run", Detail: &promptpb.LiveWatchError_NoActiveRun{NoActiveRun: identity}}
				case errors.Is(err, serverapi.ErrStreamFailed):
					return &promptpb.LiveWatchError{Code: "stream_failed", Detail: &promptpb.LiveWatchError_StreamFailed{StreamFailed: binaryInternalFailure(err)}}
				default:
					// Both stream failure and internal failure carry the same detail message.
					// Select the generated error union explicitly.
					if !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
						return &promptpb.LiveWatchError{Code: "internal_failure", Detail: &promptpb.LiveWatchError_InternalFailure{InternalFailure: binaryInternalFailure(err)}}
					}
				}
				return nil
			}),
	)
}
