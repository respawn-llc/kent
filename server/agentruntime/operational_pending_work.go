package runtime

import (
	"context"
	"errors"

	"core/shared/clientui"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
)

type operationalPendingWorkRequest struct {
	item   runtimeinput.PendingWorkItem
	accept CommandAcceptance
	run    func(context.Context, *exclusiveStepWaiter) error
}

func (e *Engine) scheduleOperationalPendingWork(ctx context.Context, request operationalPendingWorkRequest) error {
	if request.run == nil {
		return errors.New("operational Pending Work executor is required")
	}
	if request.item.Kind != runtimeinput.PendingWorkItemKindManualCompaction &&
		request.item.Kind != runtimeinput.PendingWorkItemKindWorktreeTransition {
		return errors.New("operational Pending Work item kind is invalid")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := e.requirePendingWorkCapacity(); err != nil {
		return err
	}
	if request.item.Kind == runtimeinput.PendingWorkItemKindManualCompaction {
		if err := e.manualCompactionAdmissionError(); err != nil {
			return err
		}
	}
	var reservation *exclusiveStepWaiter
	pendingCtx, cancelPending := context.WithCancelCause(context.Background())
	committed, acceptErr := runCommandAcceptance(request.accept, func() (bool, error) {
		var err error
		reservation, err = e.stepLifecycle.reserve(&pendingOperationalWork{
			orderedPendingWorkItem: orderedPendingWorkItem{item: request.item},
			cancel:                 cancelPending,
		})
		if err != nil {
			return false, err
		}
		e.publishPendingWorkChanged()
		e.runtimeWriteAccepted()
		return true, nil
	})
	if err := commandAcceptanceResult(committed, acceptErr); err != nil {
		if committed {
			e.stepLifecycle.release(reservation)
		}
		cancelPending(err)
		return err
	}

	run := func(lifecycleCtx context.Context) error {
		stopLifecycleCancellation := context.AfterFunc(lifecycleCtx, func() {
			cancelPending(context.Cause(lifecycleCtx))
		})
		defer stopLifecycleCancellation()
		defer cancelPending(context.Canceled)
		defer e.stepLifecycle.release(reservation)
		return request.run(pendingCtx, reservation)
	}
	var launched bool
	if request.item.Kind == runtimeinput.PendingWorkItemKindWorktreeTransition {
		launched = e.launchIndeterminateWorktreeLifecycleTask(run)
	} else {
		launched = e.launchLifecycleTask(func(lifecycleCtx context.Context) *resultGroupFatal {
			fatal, _ := resultGroupFatalFromError(run(lifecycleCtx))
			return fatal
		})
	}
	if !launched {
		e.stepLifecycle.release(reservation)
		cancelPending(ErrEngineClosed)
		return ErrEngineClosed
	}
	return nil
}

func manualCompactionPendingWorkItem(payload runtimeinput.ManualCompactionAdmission) runtimeinput.PendingWorkItem {
	if payload.Guidance != nil {
		guidance := *payload.Guidance
		payload.Guidance = &guidance
	}
	canonical := payload.CanonicalInput()
	return runtimeinput.PendingWorkItem{
		ID: runtimeids.NewQueueItemID(), Lane: runtimeinput.PendingWorkLaneSteer, Kind: runtimeinput.PendingWorkItemKindManualCompaction,
		CanonicalInput: canonical, ManualCompaction: &payload,
	}
}

func worktreePendingWorkItem(id clientui.WorktreeTransitionID, payload runtimeinput.PendingWorkWorktreeTransition) (runtimeinput.PendingWorkItem, error) {
	itemID, err := serverapi.PendingWorkItemIDFromWorktreeOperation(id)
	if err != nil {
		return runtimeinput.PendingWorkItem{}, err
	}
	if payload.Selector != nil {
		selector := *payload.Selector
		payload.Selector = &selector
	}
	canonical, err := payload.CanonicalInput()
	if err != nil {
		return runtimeinput.PendingWorkItem{}, err
	}
	item := runtimeinput.PendingWorkItem{
		ID: itemID, Lane: runtimeinput.PendingWorkLaneSteer, Kind: runtimeinput.PendingWorkItemKindWorktreeTransition,
		CanonicalInput: canonical, WorktreeTransition: &payload,
	}
	return item, nil
}
