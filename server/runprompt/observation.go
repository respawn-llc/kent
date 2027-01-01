package runprompt

import (
	"context"
	"errors"
	"fmt"
	"time"

	"core/server/agentruntime"
	"core/server/sessionruntime"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type runCompletion interface {
	Complete(time.Duration) (*runpromptpb.Success, error)
}

var errContinuationTimeout = fmt.Errorf("Run continuation timed out: %w", context.DeadlineExceeded)

func observationContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeoutCause(ctx, timeout, errContinuationTimeout)
	}
	return context.WithCancel(ctx)
}

type runObservation struct {
	identity     runtimeids.SessionIdentity
	waitContext  context.Context
	stopProgress func()
	observer     LiveRunObserver
	response     *runpromptpb.Success
	capture      *runtime.QueuedInputCapture
	execution    sessionruntime.ExecutionHandle
	launched     bool
	cancel       context.CancelFunc
}

func (o *runObservation) Complete(_ time.Duration) (response *runpromptpb.Success, err error) {
	response, err = o.awaitAcceptedInput(o.waitContext)
	if o.cancel != nil {
		o.cancel()
	}
	if o.launched && errors.Is(err, errContinuationTimeout) {
		err = errors.Join(context.DeadlineExceeded, o.execution.Stop(context.Background()))
	}
	if o.stopProgress != nil {
		o.stopProgress()
	}
	return response, err
}

func (o *runObservation) awaitAcceptedInput(ctx context.Context) (*runpromptpb.Success, error) {
	handle, err := o.capture.Wait(ctx, o.execution.Done())
	if err != nil {
		if errors.Is(err, runtime.ErrNoActiveLiveRun) {
			if executionErr := o.execution.Wait(ctx); executionErr != nil {
				return o.response, executionErr
			}
		}
		return o.response, err
	}
	return o.observe(ctx, handle)
}

func (o *runObservation) observe(ctx context.Context, handle *runtime.LiveRunWaitHandle) (*runpromptpb.Success, error) {
	if o.observer == nil {
		return o.response, errors.New("headless live run observer is required")
	}
	observed, err := o.observer.ObserveLiveRun(ctx, o.identity.ID, handle)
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
		o.response.Cleanup = observed.Cleanup
		if observed.RetryProvenance != nil {
			o.response.RetryResponseSequence = &observed.RetryProvenance.EventSequence
		}
		return o.response, nil
	case *promptpb.LiveWatchOutcome_NoFinalResult:
		return o.response, &serverapi.NoFinalAnswerError{Cleanup: observed.Cleanup}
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
