package runtimecontrol

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"core/prompts"
	"core/server/agentruntime"
	"core/server/goalview"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func (s *Service) ShowGoal(ctx context.Context, req *runtimepb.GoalShowRequest) (*runtimepb.GoalShowSuccess, error) {
	if s == nil || s.persisted == nil {
		return nil, errors.New("persisted session resolver is required")
	}
	sessionID, err := s.metadata.ResolveSessionTarget(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	record, err := session.ResolvePersistedSessionRecord(ctx, s.persisted, sessionID.String())
	if err != nil {
		return nil, fmt.Errorf("resolve persisted session %q: %w", sessionID, err)
	}
	availability, err := session.GoalAvailabilityFromMeta(*record.Meta)
	if err != nil {
		return nil, err
	}
	goal, err := goalview.CoreFromSessionState(record.Meta.Goal)
	if err != nil {
		return nil, err
	}
	return &runtimepb.GoalShowSuccess{
		Goal:         goal,
		Availability: goalview.AvailabilityFromSession(availability),
	}, nil
}

func (s *Service) SetResolvedGoal(
	ctx context.Context,
	req *runtimepb.GoalSetRequest,
) (serverapi.ResolvedGoalSetCommit, error) {
	target := req.GetTarget().GetSession()
	if target == nil {
		return serverapi.ResolvedGoalSetCommit{}, errors.New("resolved Goal Set requires an exact Session target")
	}
	sessionID, err := s.metadata.ResolveSessionTarget(ctx, target.SessionId)
	if err != nil {
		return serverapi.ResolvedGoalSetCommit{}, err
	}
	mutation := runtime.CurrentGoalSet{
		Objective: strings.TrimSpace(req.Objective),
		Actor:     session.GoalActor(strings.TrimSpace(req.Actor)),
	}
	policy := runtime.GoalPreserveRuntime
	if req.ExecutionPolicy == runtimepb.GoalExecutionPolicy_GOAL_EXECUTION_POLICY_START_OR_CONTINUE {
		policy = runtime.GoalStartOrContinue
	}
	result, operationErr := s.mutateGoal(ctx, sessionID, req.GetStepId(), mutation, policy)
	if operationErr != nil &&
		(!result.Accepted() || errors.Is(operationErr, serverapi.ErrRuntimeUnavailable)) {
		return serverapi.ResolvedGoalSetCommit{}, goalMutationError(operationErr)
	}
	response, err := goalResponseFromRuntimeResult(result, mutation)
	if err != nil {
		return serverapi.ResolvedGoalSetCommit{}, err
	}
	return serverapi.ResolvedGoalSetCommit{
		Mutation:   response,
		Diagnostic: goalMutationError(operationErr),
	}, nil
}

func (s *Service) PauseGoal(ctx context.Context, req *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	return s.setGoalStatus(ctx, req, session.GoalStatusPaused)
}

func (s *Service) ResumeGoal(ctx context.Context, req *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	return s.setGoalStatus(ctx, req, session.GoalStatusActive)
}

func (s *Service) CompleteGoal(ctx context.Context, req *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	return s.setGoalStatus(ctx, req, session.GoalStatusComplete)
}

func (s *Service) setGoalStatus(
	ctx context.Context,
	req *runtimepb.GoalMutationRequest,
	status session.GoalStatus,
) (*runtimepb.GoalMutationSuccess, error) {
	sessionID, err := s.metadata.ResolveSessionTarget(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	mutation := runtime.CurrentGoalStatus{
		Status: status,
		Actor:  session.GoalActor(strings.TrimSpace(req.Actor)),
	}
	result, err := s.mutateGoal(ctx, sessionID, req.GetStepId(), mutation, runtime.GoalStartOrContinue)
	if err != nil {
		return nil, err
	}
	return goalResponseFromRuntimeResult(result, mutation)
}

func (s *Service) ClearGoal(ctx context.Context, req *runtimepb.GoalClearRequest) (*runtimepb.GoalMutationSuccess, error) {
	sessionID, err := s.metadata.ResolveSessionTarget(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	mutation := runtime.CurrentGoalClear{
		Actor: session.GoalActor(strings.TrimSpace(req.Actor)),
	}
	result, err := s.mutateGoal(ctx, sessionID, "", mutation, runtime.GoalPreserveRuntime)
	if err != nil {
		return nil, err
	}
	return goalResponseFromRuntimeResult(result, mutation)
}

func (s *Service) mutateGoal(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	rawStepID string,
	mutation runtime.CurrentGoalOperation,
	policy runtime.GoalLoopPolicy,
) (runtime.GoalCommandResult, error) {
	if s == nil || s.authority == nil {
		return runtime.GoalCommandResult{}, errors.New("session runtime authority is required")
	}
	if mutation.GoalActor() == session.GoalActorAgent {
		stepID, err := runtimeids.StepIDFromProto(rawStepID)
		if err != nil {
			return runtime.GoalCommandResult{}, err
		}
		result, err := s.applyExactAgentGoalMutation(ctx, sessionID, stepID, mutation)
		return result, goalMutationError(err)
	}
	descriptor, err := session.NewOpenSessionDescriptor(sessionID)
	if err != nil {
		return runtime.GoalCommandResult{}, err
	}
	var dormant *runtime.GoalCommandResult
	var dormantErr error
	admission, err := s.authority.WithDormantSessionStore(ctx, descriptor, func(_ context.Context, store *session.Store) error {
		if op, ok := mutation.(runtime.CurrentGoalStatus); ok && op.Status == session.GoalStatusActive {
			if goal := store.Meta().Goal; goal != nil && goal.Status == session.GoalStatusPaused {
				// Opening takes the same Session lock. Defer the transition
				// to the live engine so a failed launch leaves the Goal paused.
				return nil
			}
		}
		result, err := runtime.ApplyDormantGoal(store, mutation, s.authority.Leases())
		dormant, dormantErr = &result, err
		if dormant.Accepted() {
			return nil
		}
		return dormantErr
	})
	if err != nil {
		return runtime.GoalCommandResult{}, goalMutationError(err)
	}
	if dormant != nil {
		return *dormant, goalMutationError(dormantErr)
	}
	if !admission.RuntimeAvailable {
		if s.runtimes == nil {
			return runtime.GoalCommandResult{}, errors.New("Session runtime opener is required to resume a paused Goal")
		}
		if err := s.runtimes.Open(ctx, sessionID, nil); err != nil {
			return runtime.GoalCommandResult{}, err
		}
	}
	result, err := s.applyLiveGoalMutation(ctx, descriptor, mutation, policy)
	return result, goalMutationError(err)
}

func (s *Service) applyLiveGoalMutation(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	mutation runtime.CurrentGoalOperation,
	policy runtime.GoalLoopPolicy,
) (runtime.GoalCommandResult, error) {
	var result runtime.GoalCommandResult
	apply := func(runtimeCtx context.Context, engine *runtime.Engine) error {
		var err error
		result, err = engine.ApplyGoal(runtimeCtx, mutation, policy)
		return err
	}
	err := s.authority.RunCurrentTurn(ctx, descriptor, func(commit func() (bool, error)) (bool, error) {
		return commit()
	}, func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
		_, err := accept(func() (bool, error) {
			err := apply(ctx, engine)
			return result.Accepted(), err
		})
		return err
	})
	if errors.Is(err, sessionruntime.ErrSessionWorkflowActivationActive) {
		// Retained Workflow activation owns its next execution. Goal control
		// may update it, but must not launch an ordinary Goal execution.
		err = s.authority.WithRetainedWorkflowRuntime(ctx, descriptor.SessionID(), apply)
	}
	if result.Accepted() {
		return result, err
	}
	return runtime.GoalCommandResult{}, err
}

func (s *Service) applyExactAgentGoalMutation(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	stepID runtimeids.StepID,
	mutation runtime.CurrentGoalOperation,
) (runtime.GoalCommandResult, error) {
	var result runtime.GoalCommandResult
	err := s.authority.WithCurrentRuntime(ctx, sessionID, func(_ context.Context, engine *runtime.Engine) error {
		if _, clear := mutation.(runtime.CurrentGoalClear); clear {
			return errors.New("agent Goal mutation kind is invalid")
		}
		var err error
		result, err = engine.ApplyGoalForStep(stepID, mutation)
		return err
	})
	return result, err
}

func goalResponseFromRuntimeResult(
	result runtime.GoalCommandResult,
	mutation runtime.CurrentGoalOperation,
) (*runtimepb.GoalMutationSuccess, error) {
	var availability *runtimepb.GoalAvailability
	if result.Availability != nil {
		value := goalview.AvailabilityFromSession(*result.Availability)
		availability = &value
	}
	requestedStatus, hasRequestedStatus := goalMutationRequestedStatus(mutation)
	var response *runtimepb.GoalMutationSuccess
	switch result.Disposition {
	case runtime.GoalCommandApplied, runtime.GoalCommandNoop:
		if _, clear := mutation.(runtime.CurrentGoalClear); clear {
			if !result.Cleared || result.Disposition != runtime.GoalCommandApplied {
				return nil, errors.New("Goal Clear result is not authoritative")
			}
			response = &runtimepb.GoalMutationSuccess{
				Kind:         runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_CLEAR,
				Availability: availability,
			}
			break
		}
		if result.Cleared || !hasRequestedStatus || result.GoalState.Status != requestedStatus {
			return nil, errors.New("authoritative Goal result does not match the requested state")
		}
		goal, err := goalview.CoreFromSessionState(&result.GoalState)
		if err != nil {
			return nil, err
		}
		response = &runtimepb.GoalMutationSuccess{
			Kind:         runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
			Goal:         goal,
			Availability: availability,
		}
	default:
		return nil, errors.New("Goal mutation is missing an authoritative result")
	}
	return response, nil
}

func goalMutationRequestedStatus(mutation runtime.CurrentGoalOperation) (session.GoalStatus, bool) {
	switch mutation := mutation.(type) {
	case runtime.CurrentGoalSet:
		return session.GoalStatusActive, true
	case runtime.CurrentGoalStatus:
		return mutation.Status, true
	default:
		return "", false
	}
}

type goalAgentOverwriteDeniedError struct {
	Objective string
	Status    string
}

func (e goalAgentOverwriteDeniedError) Error() string {
	return strings.TrimSpace(prompts.RenderGoalAgentDuplicateSetDeniedPrompt(e.Objective, e.Status))
}

func goalMutationError(err error) error {
	if err == nil {
		return nil
	}
	var blocked session.GoalAgentOverwriteBlockedError
	if errors.As(err, &blocked) {
		return goalAgentOverwriteDeniedError{Objective: blocked.Goal.Objective, Status: string(blocked.Goal.Status)}
	}
	return err
}
