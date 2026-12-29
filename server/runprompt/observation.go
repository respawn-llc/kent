package runprompt

import (
	"context"
	"errors"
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

var errContinuationTimeout = errors.New("Run continuation timed out")

func continuationTimeoutContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeoutCause(ctx, timeout, errContinuationTimeout)
	}
	return context.WithCancel(ctx)
}

func observationContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithCancel(ctx)
}

type runObservation struct {
	identity      runtimeids.SessionIdentity
	waitContext   context.Context
	stopProgress  func()
	observer      LiveRunObserver
	response      *runpromptpb.Success
	capture       *runtime.QueuedInputCapture
	execution     sessionruntime.ExecutionHandle
	cancel        context.CancelFunc
	delivery      *observedContinuationProgress
	recordHistory func()
}

type observedContinuationProgress struct {
	ctx      context.Context
	progress *continuationProgress
	sink     serverapi.RunPromptProgressSink
	first    *runpromptpb.ProgressEvent
}

func (o *runObservation) Complete(timeout time.Duration) (response *runpromptpb.Success, err error) {
	waitCtx, cancelWait := context.WithCancelCause(o.waitContext)
	defer cancelWait(nil)
	var finish func() error
	var cancelDelivery context.CancelCauseFunc
	if o.delivery != nil {
		var deliveryCtx context.Context
		deliveryCtx, cancelDelivery = context.WithCancelCause(o.delivery.ctx)
		defer cancelDelivery(nil)
		finish = o.delivery.progress.deliver(deliveryCtx, func(cause error) {
			cancelWait(cause)
			cancelDelivery(cause)
		}, o.delivery.sink, o.delivery.first)
	}
	if o.recordHistory != nil {
		o.recordHistory()
	}
	stopDeadline := o.cancel
	if stopDeadline == nil {
		waitCtx, stopDeadline = observationContext(waitCtx, timeout)
	}
	response, err = o.awaitAcceptedInput(waitCtx)
	cause := context.Cause(waitCtx)
	stopDeadline()
	if cause != nil && errors.Is(err, cause) {
		if cancelDelivery != nil {
			cancelDelivery(cause)
		}
		if errors.Is(cause, errContinuationTimeout) {
			err = errors.Join(context.DeadlineExceeded, o.execution.Stop(context.Background()))
		}
	}
	if o.stopProgress != nil {
		o.stopProgress()
	}
	if finish != nil {
		if overflow := finish(); overflow != nil {
			err = overflow
		}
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
