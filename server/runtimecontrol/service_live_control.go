package runtimecontrol

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"core/server/agentruntime"
	"core/server/sessionstore"
	servicecontract "core/shared/apicontract"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

var _ servicecontract.RuntimeLiveControlService = (*Service)(nil)

func retainLiveTargetFailure(identity runtimeids.SessionIdentity, err *error) {
	if *err != nil {
		*err = serverapi.WithSessionTarget(serverapi.ProjectedSessionTarget{Identity: identity}, *err)
	}
}

func (s *Service) liveTarget(ctx context.Context, target *sharedpb.SessionSelector, caller *string) (identity runtimeids.SessionIdentity, err error) {
	var captured serverapi.SessionTarget = serverapi.UnresolvedSessionTarget{}
	defer func() { err = serverapi.WithSessionTarget(captured, err) }()
	id, err := s.metadata.ResolveSessionTarget(ctx, target)
	if err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			err = errors.Join(serverapi.ErrRuntimeUnavailable, err)
		}
		return identity, err
	}
	captured = serverapi.CanonicalSessionTarget{ID: id}
	identity, err = s.metadata.SessionIdentity(ctx, id)
	if err != nil {
		return identity, err
	}
	captured = serverapi.ProjectedSessionTarget{Identity: identity}
	err = validateSteerCallerTarget(id, caller)
	return identity, err
}

func validateSteerCallerTarget(id runtimeids.SessionID, caller *string) error {
	if caller != nil {
		source := runtimeids.SessionIDFromProto(*caller)
		if source == id {
			return &serverapi.SessionSelfTargetError{SessionID: id}
		}
	}
	return nil
}

func (s *Service) withLiveExecutionRuntime(ctx context.Context, id runtimeids.SessionID, fn func(context.Context, *runtime.Engine) error) error {
	if s == nil || s.authority == nil {
		return errors.New("session runtime authority is required")
	}
	return s.authority.WithLiveExecutionRuntime(ctx, id, fn)
}

func (s *Service) LiveSteer(ctx context.Context, req *runtimepb.LiveSteerRequest) (resp *runtimepb.LiveSteerSuccess, err error) {
	prepared, err := s.PrepareLiveSteer(ctx, req.SessionId, req.CallerSessionId, req.Text)
	if err != nil {
		return nil, err
	}
	defer retainLiveTargetFailure(prepared.Identity, &err)
	err = s.withLiveExecutionRuntime(ctx, prepared.Identity.ID, func(callbackCtx context.Context, engine *runtime.Engine) error {
		item, _, accepted, submitErr := s.SubmitLiveSteer(callbackCtx, req.QueueItemId, prepared, engine, nil)
		err = submitErr
		if errors.Is(err, runtime.ErrNoActiveLiveRun) {
			return serverapi.ErrRuntimeNoActiveRun
		}
		if err != nil {
			return err
		}
		if !accepted {
			return serverapi.ErrRuntimeNoActiveRun
		}
		resp = &runtimepb.LiveSteerSuccess{
			QueueItemId: item.ID,
		}
		return nil
	})
	return resp, err
}

type PreparedLiveSteer struct {
	Identity   runtimeids.SessionIdentity
	Text       string
	AgentSteer *runtime.AgentSteer
}

func (p PreparedLiveSteer) HistoryText() string {
	if p.AgentSteer != nil {
		return *p.AgentSteer.Message().Content
	}
	return p.Text
}

func (s *Service) AgentSteerForCaller(ctx context.Context, caller *string, text string) (*runtime.AgentSteer, error) {
	if caller == nil {
		return nil, nil
	}
	callerID := runtimeids.SessionIDFromProto(*caller)
	source, err := s.metadata.SessionIdentity(ctx, callerID)
	if err != nil {
		return nil, err
	}
	steer := runtime.NewAgentSteer(source, text)
	return &steer, nil
}

func (s *Service) PrepareLiveSteer(ctx context.Context, target *sharedpb.SessionSelector, caller *string, text string) (PreparedLiveSteer, error) {
	identity, err := s.liveTarget(ctx, target, caller)
	if err != nil {
		return PreparedLiveSteer{}, err
	}
	return s.PrepareSessionSteer(ctx, identity, caller, text)
}

func (s *Service) PrepareSessionSteer(ctx context.Context, identity runtimeids.SessionIdentity, caller *string, text string) (PreparedLiveSteer, error) {
	if err := validateSteerCallerTarget(identity.ID, caller); err != nil {
		return PreparedLiveSteer{}, err
	}
	text = strings.TrimSpace(text)
	steer, err := s.AgentSteerForCaller(ctx, caller, text)
	if err != nil {
		return PreparedLiveSteer{}, err
	}
	return PreparedLiveSteer{Identity: identity, Text: text, AgentSteer: steer}, nil
}

// SubmitLiveSteer records the accepted representation once for both live control
// and Run continuation. The returned handle belongs to the accepting execution.
func (s *Service) SubmitLiveSteer(ctx context.Context, queueItemID string, prepared PreparedLiveSteer, engine *runtime.Engine, accept runtime.CommandAcceptance) (runtime.QueuedUserMessage, *runtime.LiveRunWaitHandle, bool, error) {
	var item runtime.QueuedUserMessage
	var handle *runtime.LiveRunWaitHandle
	var accepted bool
	var err error
	if prepared.AgentSteer != nil {
		item, handle, accepted, err = engine.QueueAgentSteerForActiveRun(ctx, queueItemID, *prepared.AgentSteer, accept)
	} else {
		item, handle, accepted, err = engine.QueueUserMessageForActiveRun(ctx, queueItemID, prepared.Text, accept)
	}
	if accepted {
		if historyErr := s.recordPromptHistory(context.WithoutCancel(ctx), prepared.Identity.ID.String(), prepared.HistoryText()); historyErr != nil {
			engine.ReportPromptHistoryPersistError(historyErr.Error())
		}
	}
	return item, handle, accepted, err
}

func (s *Service) LiveStop(ctx context.Context, req *runtimepb.LiveStopRequest) (response *runtimepb.LiveStopSuccess, err error) {
	identity, err := s.liveTarget(ctx, req.SessionId, req.CallerSessionId)
	if errors.Is(err, session.ErrSessionNotFound) {
		return &runtimepb.LiveStopSuccess{Status: runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_IDLE}, nil
	}
	if err != nil {
		return nil, err
	}
	defer retainLiveTargetFailure(identity, &err)
	if s == nil || s.authority == nil {
		return nil, errors.New("session runtime authority is required")
	}
	resp := &runtimepb.LiveStopSuccess{Status: runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_IDLE}
	stopped, err := s.authority.InterruptSession(ctx, identity.ID)
	if err != nil {
		return nil, err
	}
	if stopped {
		resp.Status = runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED
	}
	return resp, nil
}

func (s *Service) captureLiveRun(ctx context.Context, id runtimeids.SessionID) (*runtime.LiveRunWaitHandle, *string, error) {
	var handle *runtime.LiveRunWaitHandle
	var name *string
	err := s.withLiveExecutionRuntime(ctx, id, func(_ context.Context, engine *runtime.Engine) error {
		var err error
		handle, err = engine.CaptureActiveRunResult()
		if err == nil {
			name = engine.SessionName()
		}
		return err
	})
	if errors.Is(err, runtime.ErrNoActiveLiveRun) {
		return nil, nil, serverapi.ErrRuntimeNoActiveRun
	}
	return handle, name, err
}

func (s *Service) LiveWait(ctx context.Context, req *runtimepb.LiveWaitRequest) (resp *runtimepb.LiveWaitSuccess, err error) {
	identity, err := s.liveTarget(ctx, req.SessionId, req.CallerSessionId)
	if err != nil {
		return nil, err
	}
	defer retainLiveTargetFailure(identity, &err)
	sessionID := identity.ID
	waitHandle, sessionName, err := s.captureLiveRun(ctx, sessionID)
	if err != nil {
		return resp, err
	}
	result, err := waitHandle.Wait(ctx)
	if errors.Is(err, runtime.ErrLiveRunNoFinalAnswer) {
		return resp, serverapi.ErrRuntimeNoFinalAnswer
	}
	if err != nil {
		return resp, err
	}
	if result.AssistantMessage.Content == nil {
		return nil, errors.New("live run final answer content is required")
	}
	resp = &runtimepb.LiveWaitSuccess{
		ShortId:   protoapi.SessionShortIDToProto(identity.ShortID),
		SessionId: sessionID.String(), SessionName: sessionName,
		Result: &runtimepb.LiveWaitSuccess_AssistantFinalAnswer{
			AssistantFinalAnswer: &runtimepb.LiveWaitAssistantFinalAnswer{Result: *result.AssistantMessage.Content},
		},
		Duration:       durationpb.New(result.FinishedAt.Sub(result.StartedAt)),
		LiveRunGroupId: result.GroupID.String(), TerminalStepId: result.StepID.String(),
		TerminalStatus: string(result.Status),
	}
	return resp, err
}

func (s *Service) pendingWatchQuestion(
	identity runtimeids.SessionIdentity,
	excludedPromptKinds []promptpb.ObservationPromptKind,
) (*serverapi.ObservationQuestion, bool, error) {
	sessionID := identity.ID
	if s.pendingPrompts == nil {
		return nil, false, nil
	}
	var first *serverapi.ObservationQuestion
	excludedPromptsPresent := false
	for _, snapshot := range s.pendingPrompts.ListPendingPrompts(sessionID.String()) {
		kind := promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_QUESTION
		if snapshot.Request.Approval {
			kind = promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_APPROVAL
		}
		if slices.Contains(excludedPromptKinds, kind) {
			excludedPromptsPresent = true
			continue
		}
		prompt, err := snapshot.Observation(identity)
		if err != nil {
			return nil, false, err
		}
		first = prompt.Earliest(first)
	}
	return first, excludedPromptsPresent, nil
}

func liveWatchQuestionResult(id runtimeids.SessionID, question *serverapi.ObservationQuestion) (*promptpb.LiveWatchSuccess, error) {
	projected, err := protoapi.ObservationQuestionToProto(*question)
	if err != nil {
		return nil, err
	}
	return &promptpb.LiveWatchSuccess{SessionId: id.String(), Outcome: &promptpb.LiveWatchOutcome{
		Outcome: &promptpb.LiveWatchOutcome_Question{Question: projected},
	}}, nil
}

func (s *Service) LiveWatch(ctx context.Context, req *promptpb.LiveWatchRequest) (response *promptpb.LiveWatchSuccess, err error) {
	identity, err := s.liveTarget(ctx, req.SessionId, req.CallerSessionId)
	if err != nil {
		return nil, err
	}
	defer retainLiveTargetFailure(identity, &err)
	id := identity.ID
	if s.attention == nil {
		return nil, errors.New("attention notification service is required")
	}
	defer func() {
		if response != nil {
			response.ShortId = protoapi.SessionShortIDToProto(identity.ShortID)
		}
	}()
	sub, err := s.attention.SubscribeAttentionNotifications(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Close() }()
	handle, name, captureErr := s.captureLiveRun(ctx, id)
	if errors.Is(captureErr, serverapi.ErrRuntimeNoActiveRun) {
		question, excludedPromptsPresent, err := s.pendingWatchQuestion(identity, req.ExcludedPromptKinds)
		if err != nil {
			return nil, err
		}
		if question == nil {
			if excludedPromptsPresent {
				return nil, serverapi.ErrRuntimeWatchPromptsExcluded
			}
			return nil, serverapi.ErrRuntimeNoActiveRun
		}
		return liveWatchQuestionResult(id, question)
	}
	if captureErr != nil {
		return nil, captureErr
	}
	return s.observeCapturedLiveRun(ctx, identity, name, handle, sub, req.ExcludedPromptKinds)
}

// ObserveLiveRun observes a run already captured by its owner.
func (s *Service) ObserveLiveRun(
	ctx context.Context,
	id runtimeids.SessionID,
	handle *runtime.LiveRunWaitHandle,
) (*promptpb.LiveWatchSuccess, error) {
	identity, err := s.metadata.SessionIdentity(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.observeCapturedLiveRun(ctx, identity, nil, handle, nil, nil)
}

func (s *Service) observeCapturedLiveRun(
	ctx context.Context,
	identity runtimeids.SessionIdentity,
	name *string,
	handle *runtime.LiveRunWaitHandle,
	sub servicecontract.AttentionNotificationSubscription,
	excludedPromptKinds []promptpb.ObservationPromptKind,
) (*promptpb.LiveWatchSuccess, error) {
	id := identity.ID
	if handle == nil {
		return nil, errors.New("live run observation handle is required")
	}
	ownsSubscription := sub == nil
	if ownsSubscription {
		if s.attention == nil {
			return nil, errors.New("attention notification service is required")
		}
		var err error
		sub, err = s.attention.SubscribeAttentionNotifications(ctx, &emptypb.Empty{})
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	questionCh := make(chan *serverapi.ObservationQuestion, 1)
	attentionErrCh := make(chan error, 1)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		if ownsSubscription {
			_ = sub.Close()
		}
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			event, err := sub.Next(ctx)
			if err != nil {
				if ctx.Err() == nil {
					attentionErrCh <- liveWatchAttentionStreamError(err)
				}
				return
			}
			if !liveWatchAttentionMatches(event, id) {
				continue
			}
			question, _, err := s.pendingWatchQuestion(identity, excludedPromptKinds)
			if err != nil {
				if ctx.Err() == nil {
					attentionErrCh <- liveWatchAttentionStreamError(err)
				}
				return
			}
			if question != nil {
				questionCh <- question
				return
			}
		}
	}()
	if question, _, err := s.pendingWatchQuestion(identity, excludedPromptKinds); err != nil {
		return nil, err
	} else if question != nil {
		return liveWatchQuestionResult(id, question)
	}
	terminal := func() (*promptpb.LiveWatchSuccess, error) {
		result, err := handle.Wait(ctx)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return liveWatchResult(id, name, result, err)
	}
	select {
	case question := <-questionCh:
		return liveWatchQuestionResult(id, question)
	case <-handle.Done():
		return terminal()
	case err := <-attentionErrCh:
		if ctx.Err() == nil {
			select {
			case <-handle.Done():
				return terminal()
			default:
			}
		}
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func liveWatchAttentionMatches(event *taskpb.AttentionNotificationEvent, id runtimeids.SessionID) bool {
	switch payload := event.GetPayload().(type) {
	case *taskpb.AttentionNotificationEvent_Pending:
		pending := payload.Pending
		if !liveWatchAttentionIsPrompt(pending.GetId().GetKind()) {
			return false
		}
		target := pending.GetTarget()
		return target.GetSessionPrompt().GetSessionId() == id.String() ||
			target.GetWorkflowTask().GetSessionId() == id.String()
	case *taskpb.AttentionNotificationEvent_Resolved:
		resolved := payload.Resolved
		return liveWatchAttentionIsPrompt(resolved.GetId().GetKind()) && resolved.GetSessionId() == id.String()
	case *taskpb.AttentionNotificationEvent_SessionNamingFailure:
		return payload.SessionNamingFailure.GetSessionId() == id.String()
	case *taskpb.AttentionNotificationEvent_SessionTurnEnd:
		return payload.SessionTurnEnd.GetSessionId() == id.String()
	default:
		return false
	}
}

func liveWatchAttentionIsPrompt(kind taskpb.AttentionNotificationKind) bool {
	return kind == taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_QUESTION ||
		kind == taskpb.AttentionNotificationKind_ATTENTION_NOTIFICATION_KIND_APPROVAL
}

type liveWatchAttentionStreamFailure struct {
	cause error
}

func (e *liveWatchAttentionStreamFailure) Error() string {
	return fmt.Sprintf("%s: %v", serverapi.ErrStreamFailed, e.cause)
}

func (e *liveWatchAttentionStreamFailure) Unwrap() error {
	return serverapi.ErrStreamFailed
}

func liveWatchAttentionStreamError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return &liveWatchAttentionStreamFailure{cause: err}
	}
	return serverapi.NormalizeStreamError(err)
}

func liveWatchResult(id runtimeids.SessionID, name *string, result runtime.LiveRunResult, err error) (*promptpb.LiveWatchSuccess, error) {
	if errors.Is(err, runtime.ErrLiveRunNoFinalAnswer) {
		return &promptpb.LiveWatchSuccess{SessionId: id.String(), Outcome: &promptpb.LiveWatchOutcome{
			Outcome: &promptpb.LiveWatchOutcome_NoFinalResult{NoFinalResult: &promptpb.LiveWatchFailure{Reason: string(result.NoFinalReason)}},
		}}, nil
	}
	if err != nil {
		failure := &promptpb.LiveWatchFailure{Reason: strings.TrimSpace(err.Error())}
		if result.Status == runtime.RunStatusInterrupted || failure.Reason == "" {
			failure.Reason = string(result.Status)
		}
		if result.Error != nil {
			detail := result.Error.Error()
			if result.Status == runtime.RunStatusInterrupted {
				detail = strings.TrimSpace(detail)
			}
			if detail != "" && detail != failure.Reason {
				failure.Diagnostic = &detail
			}
		}
		outcome := &promptpb.LiveWatchOutcome{}
		if result.Status == runtime.RunStatusInterrupted {
			outcome.Outcome = &promptpb.LiveWatchOutcome_Interrupted{Interrupted: failure}
		} else {
			outcome.Outcome = &promptpb.LiveWatchOutcome_ExecutionError{ExecutionError: failure}
		}
		return &promptpb.LiveWatchSuccess{SessionId: id.String(), Outcome: outcome}, nil
	}
	return &promptpb.LiveWatchSuccess{SessionId: id.String(), Outcome: &promptpb.LiveWatchOutcome{
		Outcome: &promptpb.LiveWatchOutcome_FinalAnswer{FinalAnswer: &promptpb.LiveWatchFinal{
			Result: textutil.Pointer(result.AssistantMessage.Content), SessionName: name,
			Duration: durationpb.New(result.FinishedAt.Sub(result.StartedAt)),
		}},
	}}, nil
}
