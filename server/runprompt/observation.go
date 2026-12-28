package runprompt

import (
	"context"
	"errors"
	"fmt"
	"time"

	"core/server/agentruntime"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	"core/shared/runtimeids"
)

type runCompletion interface {
	Complete(time.Duration) (*runpromptpb.Success, error)
}

var errRunCompletionTimeout = fmt.Errorf("run completion timeout: %w", context.DeadlineExceeded)

func observationContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeoutCause(ctx, timeout, errRunCompletionTimeout)
	}
	return context.WithCancel(ctx)
}

type runObservation struct {
	identity     runtimeids.SessionIdentity
	handle       *runtime.LiveRunWaitHandle
	ctx          context.Context
	stopProgress func()
	observer     LiveRunObserver
	response     *runpromptpb.Success
}

func (o *runObservation) Complete(timeout time.Duration) (*runpromptpb.Success, error) {
	ctx, cancel := observationContext(o.ctx, timeout)
	defer cancel()
	return o.observe(ctx)
}

func (o *runObservation) observe(ctx context.Context) (*runpromptpb.Success, error) {
	if o.stopProgress != nil {
		defer o.stopProgress()
	}
	if o.observer == nil {
		return o.response, errors.New("headless live run observer is required")
	}
	observed, err := o.observer.ObserveLiveRun(ctx, o.identity.ID, o.handle)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if cause := context.Cause(ctx); cause != nil {
				err = cause
			}
		}
		return o.response, err
	}
	if question := observed.GetOutcome().GetQuestion(); question != nil {
		o.response.Outcome = &runpromptpb.Success_Question{Question: question}
		return o.response, nil
	}
	switch outcome := observed.GetOutcome().GetOutcome().(type) {
	case *promptpb.LiveWatchOutcome_FinalAnswer:
		if outcome.FinalAnswer == nil || outcome.FinalAnswer.Result == nil {
			return o.response, errors.New("live run final answer content is required")
		}
		o.response.Outcome = &runpromptpb.Success_FinalAnswer{FinalAnswer: *outcome.FinalAnswer.Result}
		// A final observation means this handle has already settled. Read its
		// committed identity even if the observation deadline just elapsed.
		result, err := o.handle.Wait(context.WithoutCancel(ctx))
		if err != nil {
			return o.response, err
		}
		if result.EscapeProvenance != nil {
			o.response.EscapeResponseSequence = &result.EscapeProvenance.EventSequence
		}
		return o.response, nil
	case *promptpb.LiveWatchOutcome_NoFinalResult:
		return o.response, runtime.ErrLiveRunNoFinalAnswer
	case *promptpb.LiveWatchOutcome_ExecutionError:
		return o.response, liveWatchFailureError(outcome.ExecutionError)
	case *promptpb.LiveWatchOutcome_Interrupted:
		return o.response, liveWatchFailureError(outcome.Interrupted)
	default:
		return o.response, errors.New("live run observer returned an unsupported outcome")
	}
}

func runResponse(identity runtimeids.SessionIdentity) *runpromptpb.Success {
	return &runpromptpb.Success{SessionId: identity.ID.String(), ShortId: protoapi.SessionShortIDToProto(identity.ShortID)}
}
