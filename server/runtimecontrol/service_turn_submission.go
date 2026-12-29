package runtimecontrol

import (
	"context"
	"errors"

	"core/server/agentruntime"
	"core/server/promptcommands"
	"core/shared/protoapi"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeinput"
)

type PreparedUserTurn struct {
	QueueItemID   string
	Placement     promptcommands.Placement
	ExecutionText string
	HistoryText   string
}

func (p PreparedUserTurn) queuedInput() runtime.QueuedUserInput {
	return runtime.QueuedUserInput{
		ID:                    p.QueueItemID,
		ExecutionText:         p.ExecutionText,
		CanonicalPresentation: p.HistoryText,
	}
}

func queuedUserTurnResponse(queueItemID string) *runtimepb.SubmitUserTurnSuccess {
	return &runtimepb.SubmitUserTurnSuccess{Result: &runtimepb.SubmitUserTurnSuccess_Queued{
		Queued: &runtimepb.SubmitUserTurnQueued{QueueItemId: queueItemID},
	}}
}

func (s *Service) PrepareUserTurn(ctx context.Context, sessionID string, input runtimeinput.Input) (PreparedUserTurn, error) {
	if input.Kind == runtimeinput.KindPromptCommand && (s == nil || s.promptCommands == nil) {
		return PreparedUserTurn{}, errors.New("prompt command resolver is required")
	}
	placement := promptcommands.PlacementCurrent
	execution, err := input.ExecutionText(func(command runtimeinput.PromptCommand) (string, error) {
		resolved, err := s.promptCommands.ResolvePromptCommand(ctx, sessionID, command.Name, command.Arguments)
		placement = resolved.Placement
		return resolved.Text, err
	})
	if err != nil {
		return PreparedUserTurn{}, err
	}
	history := input.CanonicalHistoryText()
	return PreparedUserTurn{Placement: placement, ExecutionText: execution, HistoryText: history}, nil
}

func (s *Service) SubmitUserTurn(ctx context.Context, req *runtimepb.SubmitUserTurnRequest) (*runtimepb.SubmitUserTurnSuccess, error) {
	return runRuntimeCommand(ctx, func(ctx context.Context) (*runtimepb.SubmitUserTurnSuccess, bool, error) {
		input := protoapi.UserTurnInputFromProto(req.Input)
		prepared, err := s.PrepareUserTurn(ctx, req.SessionId, input)
		if err != nil {
			return nil, false, err
		}
		prepared.QueueItemID = req.QueueItemId
		admission, err := s.AdmitChatUserTurn(ctx, req.SessionId, runtimeinput.PendingWorkLaneSteer, prepared)
		if err != nil || !admission.Accepted {
			return nil, admission.Accepted, err
		}
		return queuedUserTurnResponse(admission.QueueItemID.String()), true, nil
	})
}

func (s *Service) recordAcceptedUserTurnHistory(
	sessionID string,
	projection PreparedUserTurn,
) error {
	if err := s.recordPromptHistory(context.Background(), sessionID, projection.HistoryText); err != nil {
		reportErr := s.withRuntime(context.Background(), sessionID, func(_ context.Context, engine *runtime.Engine) error {
			engine.ReportPromptHistoryPersistError(err.Error())
			return nil
		})
		return errors.Join(err, reportErr)
	}
	return nil
}
