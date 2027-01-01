package sessionlaunch

import (
	"context"
	"errors"
	"strings"

	"core/server/launch"
	"core/server/sessionstore"
	"core/server/subagentpolicy"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

// PrepareActiveRun validates the existing target and saves only its live Thinking
// setting. It does not resolve filesystem inputs or construct a launch plan.
func (s *Service) PrepareActiveRun(ctx context.Context, id runtimeids.SessionID, caller *string, thinking string) (runtimeids.SessionIdentity, error) {
	record, err := s.planner.ResolveExistingSession(ctx, id)
	if err != nil {
		return runtimeids.SessionIdentity{}, err
	}
	if _, err := s.resolveRunCaller(ctx, caller); err != nil {
		return runtimeids.SessionIdentity{}, err
	}
	if strings.TrimSpace(thinking) != "" {
		result, err := s.MutateChatSettings(ctx, id, &chatsettingspb.MutationOperation{
			Operation: &chatsettingspb.MutationOperation_Thinking{Thinking: thinking},
		})
		if err != nil {
			return runtimeids.SessionIdentity{}, err
		}
		if rejected := result.GetRejected(); rejected != nil {
			return runtimeids.SessionIdentity{}, &serverapi.RunSelectionRejectedError{Reason: rejected.Reason}
		}
	}
	return runtimeids.SessionIdentity{ID: id, ShortID: record.ShortID}, nil
}

func (s *Service) resolveRunCaller(ctx context.Context, caller *string) (*subagentpolicy.Caller, error) {
	if caller == nil {
		return nil, nil
	}
	resolved, err := launch.ResolveSessionCaller(ctx, s.planner.CallerSessions, *caller)
	if errors.Is(err, session.ErrSessionNotFound) {
		return nil, &serverapi.SubagentLaunchDeniedError{Kind: serverapi.SubagentLaunchDenialCallerMissing}
	}
	if err != nil {
		return nil, err
	}
	return &resolved, nil
}
