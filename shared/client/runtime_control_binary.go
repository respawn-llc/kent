package client

import (
	"context"
	"fmt"

	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	promptcommandpb "core/shared/protoapi/gen/kent/api/prompt_command"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
)

func runtimeControlGeneratedError(code string, detail proto.Message) error {
	switch typed := detail.(type) {
	case *resourcepb.CompletionBlockers:
		return protoapi.ResourceBlockersFromProto(typed)
	case *sharedpb.SessionSelfTargetDetails:
		return protoapi.SessionSelfTargetFromProto(typed)
	case *runtimepb.RuntimeUnavailableDetails:
		return protoapi.RuntimeUnavailableFromProto(typed)
	case *runtimepb.RuntimeCommandNotAcceptedDetails:
		return protoapi.RuntimeCommandNotAcceptedFromProto(typed)
	case *runtimepb.PendingWorkNotPendingDetails:
		id, err := runtimeids.QueueItemIDFromProto(typed.ItemId)
		if err != nil {
			return err
		}
		return &serverapi.PendingWorkNotPendingError{ItemID: id}
	case *promptcommandpb.CatalogReadDetails, *promptcommandpb.CommandNotFoundDetails, *promptcommandpb.CommandReadDetails:
		return protoapi.PromptCommandErrorFromProto(detail)
	case *chatpb.ManualCompactionTooSoonDetails:
		return serverapi.ErrManualCompactionTooSoon
	case *chatpb.ManualCompactionDisabledDetails:
		return serverapi.ErrManualCompactionDisabled
	case *chatpb.ManualCompactionActiveDetails:
		return serverapi.ErrManualCompactionActive
	case *promptpb.ParentQuestionAnswerRejectedDetails:
		return protoapi.ParentQuestionAnswerRejectedFromProto(typed)
	default:
		return generatedOperationFailure(code)
	}
}

func (c *Remote) SetSessionName(ctx context.Context, request *runtimepb.SetSessionNameRequest) error {
	_, err := callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "SettingsService", "SetSessionName"), request, &runtimepb.SetSessionNameResult{},
		runtimeControlGeneratedError)
	return err
}

func (c *Remote) ReportOperatorFeedback(ctx context.Context, request *transcriptpb.ReportOperatorFeedbackRequest) error {
	_, err := callDetailedBinary(c, ctx, bootstrapMethod(transcriptpb.File_kent_api_transcript_transcript_proto, "FeedbackService", "ReportOperatorFeedback"), request, &transcriptpb.ReportOperatorFeedbackResult{},
		runtimeControlGeneratedError)
	return err
}

func (c *Remote) SubmitUserTurn(ctx context.Context, request *runtimepb.SubmitUserTurnRequest) (*runtimepb.SubmitUserTurnSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "TurnService", "SubmitUserTurn"), request, &runtimepb.SubmitUserTurnResult{},
		runtimeControlGeneratedError)
}

func (c *Remote) CompactContext(ctx context.Context, request *runtimepb.CompactContextRequest) error {
	_, err := callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "TurnService", "CompactContext"), request, &runtimepb.CompactContextResult{},
		runtimeControlGeneratedError)
	return err
}

func (c *Remote) ListPendingWork(ctx context.Context, request *runtimepb.ListPendingWorkRequest) (*runtimepb.ListPendingWorkSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "TurnService", "ListPendingWork"), request, &runtimepb.ListPendingWorkResult{},
		runtimeControlGeneratedError)
}

func (c *Remote) RemovePendingWork(ctx context.Context, request *runtimepb.RemovePendingWorkRequest) (*runtimepb.RemovePendingWorkSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "TurnService", "RemovePendingWork"), request, &runtimepb.RemovePendingWorkResult{},
		runtimeControlGeneratedError)
}

func (c *Remote) RecordPromptHistory(ctx context.Context, request *promptpb.RecordHistoryRequest) error {
	_, err := callDetailedBinary(c, ctx, bootstrapMethod(promptpb.File_kent_api_prompt_prompt_proto, "HistoryService", "Record"), request, &promptpb.RecordHistoryResult{},
		runtimeControlGeneratedError)
	return err
}

func (c *Remote) ShowGoal(ctx context.Context, request *runtimepb.GoalShowRequest) (*runtimepb.GoalShowSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "GoalService", "Show"), request, &runtimepb.GoalShowResult{},
		runtimeControlGeneratedError)
}

func (c *Remote) SetGoal(ctx context.Context, request *runtimepb.GoalSetRequest) (*runtimepb.GoalSetSuccess, error) {
	method := bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "GoalService", "Set")
	result := &runtimepb.GoalSetResult{}
	if err := c.callBinary(ctx, method, request, result); err != nil {
		return nil, err
	}
	classified, err := protoapi.ClassifyResult(result)
	if err != nil {
		return nil, fmt.Errorf("classify %s result: %w", method.FullName(), err)
	}
	switch classified.Outcome {
	case protoapi.OperationSuccess:
		return result.GetSuccess(), nil
	case protoapi.OperationKnownFailure, protoapi.OperationGenericFailure:
		failure := result.GetError()
		return nil, goalSetGeneratedError(failure)
	default:
		return nil, fmt.Errorf("classify %s result: unknown outcome %d", method.FullName(), classified.Outcome)
	}
}

type GoalSetGeneratedError struct {
	Failure *runtimepb.GoalSetError
}

func (e *GoalSetGeneratedError) Error() string {
	if e == nil || e.Failure == nil || e.Failure.Code == "" {
		return "Goal Set failed"
	}
	return fmt.Sprintf("Goal Set failed with code %q", e.Failure.Code)
}

func goalSetGeneratedError(failure *runtimepb.GoalSetError) error {
	switch failure.Code {
	case "runtime_unavailable":
		return protoapi.RuntimeUnavailableFromProto(failure.GetRuntimeUnavailable())
	case "internal_failure":
		return protoapi.InternalFailureFromProto(failure.GetInternalFailure())
	default:
		return &GoalSetGeneratedError{Failure: failure}
	}
}

func GoalSetErrorAsError(failure *runtimepb.GoalSetError) error {
	return goalSetGeneratedError(failure)
}

func (c *Remote) PauseGoal(ctx context.Context, request *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "GoalService", "Pause"), request, &runtimepb.GoalPauseResult{},
		runtimeControlGeneratedError)
}

func (c *Remote) ResumeGoal(ctx context.Context, request *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "GoalService", "Resume"), request, &runtimepb.GoalResumeResult{},
		runtimeControlGeneratedError)
}

func (c *Remote) CompleteGoal(ctx context.Context, request *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "GoalService", "Complete"), request, &runtimepb.GoalCompleteResult{},
		runtimeControlGeneratedError)
}

func (c *Remote) ClearGoal(ctx context.Context, request *runtimepb.GoalClearRequest) (*runtimepb.GoalMutationSuccess, error) {
	return callDetailedBinary(c, ctx, bootstrapMethod(runtimepb.File_kent_api_runtime_runtime_proto, "GoalService", "Clear"), request, &runtimepb.GoalClearResult{},
		runtimeControlGeneratedError)
}
