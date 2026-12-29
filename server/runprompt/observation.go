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
	handle        *runtime.LiveRunWaitHandle
	ctx           context.Context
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
	progress *continuationProgress
	sink     serverapi.RunPromptProgressSink
	first    *runpromptpb.ProgressEvent
}

func (o *runObservation) Complete(timeout time.Duration) (response *runpromptpb.Success, err error) {
	ctx, cancelObservation := context.WithCancelCause(o.ctx)
	defer cancelObservation(nil)
	if o.cancel != nil {
		defer o.cancel()
	}
	var finish func() error
	if o.delivery != nil {
		finish = o.delivery.progress.deliver(ctx, cancelObservation, o.delivery.sink, o.delivery.first)
	}
	if o.recordHistory != nil {
		o.recordHistory()
	}
	if o.cancel == nil && timeout > 0 {
		timer := time.AfterFunc(timeout, func() { cancelObservation(context.DeadlineExceeded) })
		defer timer.Stop()
	}
	response, err = o.observe(ctx)
	if err != nil && o.cancel != nil && errors.Is(context.Cause(ctx), errContinuationTimeout) {
		err = errors.Join(context.DeadlineExceeded, o.execution.Stop(context.Background()))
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

func (o *runObservation) observe(ctx context.Context) (*runpromptpb.Success, error) {
	if o.observer == nil {
		return o.response, errors.New("headless live run observer is required")
	}
	if o.capture != nil {
		handle, err := o.capture.Wait(ctx, o.execution.Done())
		if err != nil {
			if errors.Is(err, runtime.ErrNoActiveLiveRun) {
				if executionErr := o.execution.Wait(ctx); executionErr != nil {
					return o.response, executionErr
				}
			}
			return o.response, err
		}
		o.handle = handle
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
