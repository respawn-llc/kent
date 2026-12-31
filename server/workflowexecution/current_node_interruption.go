package workflowexecution

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/runtimeids"
)

const interruptCleanupTimeout = 300 * time.Second

type currentNodeInterruptCleanupState struct {
	taskID      workflow.TaskID
	stopHandles []sessionruntime.ExecutionHandle
	references  []workflow.CurrentNodeReference
	drained     []workflow.CurrentNodeReferenceKey
	taskFence   *currentNodeInterruptFence
}

func (c *CurrentNodeController) cleanupInterrupt(ctx context.Context, state currentNodeInterruptCleanupState) error {
	if len(state.stopHandles) == 0 &&
		len(state.drained) == 0 {
		return nil
	}
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), interruptCleanupTimeout)
	defer cleanupCancel()
	var (
		interrupted    []workflow.CurrentNodeReference
		persistenceErr error
		diagnostic     error
	)
	c.wakeAdmissionWorker()
	for _, handle := range state.stopHandles {
		handle.RequestStop()
	}
	reason := workflow.CurrentNodeInterruptionReasonUserInterrupt
	interrupted, persistenceErr = runCurrentNodeTaskMutation(cleanupCtx, c, state.taskID, func(ctx context.Context) ([]workflow.CurrentNodeReference, error) {
		detail := workflow.NewCurrentNodeInterruptionDetail(string(reason), nil)
		return interruptCurrentNodes(ctx, state.references,
			func(reference workflow.CurrentNodeReference) workflow.CurrentNodeReference { return reference },
			func(ctx context.Context, reference workflow.CurrentNodeReference) error {
				return c.store.InterruptCurrentNode(ctx, reference, reason, detail)
			},
			nil,
		)
	})
	diagnostic = c.publishCurrentNodeInterruptions(cleanupCtx, interrupted, reason)
	var waitErrs []error
	for _, handle := range state.stopHandles {
		waitErr := handle.Wait(cleanupCtx)
		if _, live := c.authority.ExecutionByScope(handle.Scope().ID()); !live {
			c.mu.Lock()
			c.interrupts.finishScope(handle.Scope().ID())
			c.mu.Unlock()
		}
		if waitErr != nil &&
			!errors.Is(waitErr, context.Canceled) &&
			!errors.Is(waitErr, sessionruntime.ErrExecutionNoLongerLive) &&
			!errors.Is(waitErr, ErrTaskExecutionNotQuiescent) {
			waitErrs = append(waitErrs, waitErr)
		}
	}
	c.mu.Lock()
	for _, key := range state.drained {
		c.interrupts.finishCurrentNode(key)
	}
	c.mu.Unlock()
	verifyErr := c.runTaskMutation(cleanupCtx, state.taskID, func(context.Context) error {
		for _, handle := range state.stopHandles {
			if _, live := c.authority.ExecutionByScope(handle.Scope().ID()); live {
				return errors.New("workflow interruption left an affected exact execution scope")
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if state.taskFence != nil && c.interrupts.fenceActive(state.taskFence) {
			return errors.New("workflow interruption fence remains active")
		}
		return nil
	})
	return errors.Join(persistenceErr, diagnostic, errors.Join(waitErrs...), verifyErr)
}

func waitForRetiringExecutions(
	ctx context.Context,
	handles []sessionruntime.ExecutionHandle,
) error {
	if len(handles) == 0 {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptCleanupTimeout)
	defer cancel()
	var waitErrs []error
	for _, handle := range handles {
		if err := handle.Close(cleanupCtx); err != nil {
			waitErrs = append(waitErrs, err)
		}
	}
	return errors.Join(waitErrs...)
}

// Interrupt stops the exact live workflow scope selected by the caller. A
// Task-wide interrupt also drains controller-owned automatic work for that
// Task so a successor cannot start after the interrupt returns.
func (c *CurrentNodeController) Interrupt(ctx context.Context, selector InterruptSelector) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	var (
		stopHandles []sessionruntime.ExecutionHandle
		references  []workflow.CurrentNodeReference
		drained     []workflow.CurrentNodeReferenceKey
		taskFence   *currentNodeInterruptFence
	)
	if err := c.runTaskMutation(ctx, selector.TaskID, func(ctx context.Context) error {
		err := c.authority.WithWorkflowInterruptSelection(selector.TaskID, selector.SessionID, func(selection sessionruntime.WorkflowInterruptSelection) error {
			selected := append([]sessionruntime.WorkflowExecutionSelection(nil), selection.Interruptible...)
			if selector.SessionID == nil {
				selected = append(selected, selection.Queued...)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.closed {
				return errors.New("current node workflow controller is closed")
			}
			if c.workerErr != nil {
				return fmt.Errorf("workflow execution lifecycle failed: %w", c.workerErr)
			}
			if c.interrupts.taskActive(selector.TaskID) {
				return ErrTaskExecutionNotQuiescent
			}
			for _, selectedExecution := range selected {
				if selectedExecution.CurrentNode.TaskID != selector.TaskID {
					return errors.New("authority interrupt selection does not match the selected Task")
				}
			}

			if selector.SessionID == nil {
				var fenceErr error
				taskFence, fenceErr = c.interrupts.beginTask(selector.TaskID)
				if fenceErr != nil {
					return fenceErr
				}
			}
			for _, selectedExecution := range selected {
				stopHandles = append(stopHandles, selectedExecution.Handle)
				references = append(references, selectedExecution.CurrentNode)
				if taskFence != nil {
					c.interrupts.addScope(taskFence, selectedExecution.Handle.Scope().ID())
				}
			}
			if taskFence == nil {
				return nil
			}
			drained = c.drainQueuedAdmissionsLocked(selector.TaskID, taskFence, &references)
			return nil
		})
		if errors.Is(err, sessionruntime.ErrExecutionNoLongerLive) {
			currentNodes, durableErr := c.store.ListCurrentNodes(ctx, selector.TaskID)
			if durableErr != nil {
				return durableErr
			}
			if interruptSelectorAlreadyInterrupted(currentNodes, selector.SessionID) {
				return nil
			}
			return ErrNoInterruptibleExecution
		}
		if err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	return c.cleanupInterrupt(ctx, currentNodeInterruptCleanupState{
		taskID:      selector.TaskID,
		stopHandles: stopHandles,
		references:  references,
		drained:     drained,
		taskFence:   taskFence,
	})
}

func interruptSelectorAlreadyInterrupted(
	currentNodes []workflow.CurrentNode,
	sessionID *runtimeids.SessionID,
) bool {
	selected := false
	for _, currentNode := range currentNodes {
		if sessionID != nil &&
			(currentNode.SessionID == nil || *currentNode.SessionID != *sessionID) {
			continue
		}
		selected = true
		if currentNode.Scheduling == nil ||
			currentNode.Scheduling.State != workflow.CurrentNodeSchedulingInterrupted {
			return false
		}
	}
	return selected
}

type ManualMoveTargetPreparationOutcome uint8

const (
	ManualMoveTargetPreparationReady ManualMoveTargetPreparationOutcome = iota + 1
	ManualMoveTargetPreparationSelectionRequired
)

type ManualMoveTargetPreparation struct {
	Outcome   ManualMoveTargetPreparationOutcome
	Candidate *workflowstore.ExecutionTargetCandidate
}

type ManualMoveRunOutcome uint8

const (
	ManualMoveRunApplied ManualMoveRunOutcome = iota + 1
	ManualMoveRunNoOp
	ManualMoveRunSelectionRequired
)

type ManualMoveRunResult struct {
	Outcome ManualMoveRunOutcome
	Move    workflowstore.ManualMoveResult
}

// ManualMove revalidates the move, interrupts running workflow scopes, waits
// for finalizing scopes and in-flight admissions, then prepares and applies the
// move once under the Task mutation lane.
func (c *CurrentNodeController) ManualMove(
	ctx context.Context,
	prepared workflowstore.ManualMovePreparation,
	prepareTarget func(context.Context) (ManualMoveTargetPreparation, error),
) (ManualMoveRunResult, error) {
	if c == nil {
		return ManualMoveRunResult{}, errors.New("current node workflow controller is required")
	}
	taskID := prepared.TaskID()
	if strings.TrimSpace(string(taskID)) == "" {
		return ManualMoveRunResult{}, errors.New("workflow task id is required")
	}
	for {
		var (
			stopHandles    []sessionruntime.ExecutionHandle
			retireHandles  []sessionruntime.ExecutionHandle
			waitAdmissions []*currentNodeAdmissionCompletion
			references     []workflow.CurrentNodeReference
			drained        []workflow.CurrentNodeReferenceKey
			taskFence      *currentNodeInterruptFence
			waitFence      *currentNodeInterruptFence
			moveReady      bool
			moved          ManualMoveRunResult
		)
		selectionErr := c.runTaskMutation(ctx, taskID, func(ctx context.Context) error {
			preview, err := c.store.PreviewManualMove(ctx, prepared.Request())
			if err != nil {
				return err
			}
			if preview.Outcome == workflowstore.ManualMovePreviewOutcomeNoOp {
				moved = ManualMoveRunResult{
					Outcome: ManualMoveRunNoOp,
					Move: workflowstore.ManualMoveResult{
						Outcome:      workflowstore.ManualMoveResultOutcomeNoOp,
						CurrentNodes: preview.CurrentNodes,
					},
				}
				moveReady = true
				return nil
			}

			// Census admissions before selecting live scopes. An Agent publishes
			// its scope outside the Task lane, so it may finish startup while
			// Authority is locking a snapshot that did not include it.
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return errors.New("current node workflow controller is closed")
			}
			if c.workerErr != nil {
				err := fmt.Errorf("workflow execution lifecycle failed: %w", c.workerErr)
				c.mu.Unlock()
				return err
			}
			if existing := c.interrupts.taskFence(taskID); existing != nil {
				waitFence = existing
				c.mu.Unlock()
				return nil
			}
			for _, admission := range c.admissions {
				if admission.reference.TaskID == taskID &&
					(admission.stage == currentNodeAdmissionPreparing || admission.stage == currentNodeAdmissionStarting) {
					waitAdmissions = append(waitAdmissions, admission.completion)
				}
			}
			c.mu.Unlock()

			err = c.authority.WithWorkflowManualMoveSelection(taskID, func(selection sessionruntime.WorkflowInterruptSelection) error {
				if len(selection.Queued) != 0 {
					return ErrManualMoveLifecycleConflict
				}
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.closed {
					return errors.New("current node workflow controller is closed")
				}
				if c.workerErr != nil {
					return fmt.Errorf("workflow execution lifecycle failed: %w", c.workerErr)
				}
				if existing := c.interrupts.taskFence(taskID); existing != nil {
					if taskFence == nil || existing != taskFence {
						waitFence = existing
						return nil
					}
				}

				selected := append(
					append([]sessionruntime.WorkflowExecutionSelection(nil), selection.Interruptible...),
					selection.Finalizing...,
				)
				for _, selectedExecution := range selected {
					if selectedExecution.CurrentNode.TaskID != taskID {
						return errors.New("manual move interruption selection is not workflow scoped")
					}
				}
				if len(selection.Interruptible) != 0 || c.taskHasAdmissionsLocked(taskID) {
					var fenceErr error
					taskFence, fenceErr = c.interrupts.beginTask(taskID)
					if fenceErr != nil {
						return fenceErr
					}
				}
				for _, selectedExecution := range selection.Interruptible {
					if taskFence != nil {
						c.interrupts.addScope(taskFence, selectedExecution.Handle.Scope().ID())
					}
					stopHandles = append(stopHandles, selectedExecution.Handle)
					references = append(references, selectedExecution.CurrentNode)
				}
				for _, selectedExecution := range selection.Finalizing {
					retireHandles = append(retireHandles, selectedExecution.Handle)
				}
				return nil
			})
			if err != nil {
				return err
			}
			if taskFence != nil {
				c.mu.Lock()
				drained = c.drainQueuedAdmissionsLocked(taskID, taskFence, &references)
				c.mu.Unlock()
			}
			if waitFence != nil ||
				len(stopHandles) != 0 ||
				len(retireHandles) != 0 ||
				len(waitAdmissions) != 0 ||
				len(drained) != 0 {
				return nil
			}
			var candidate *workflowstore.ExecutionTargetCandidate
			if prepareTarget != nil {
				preparation, err := prepareTarget(ctx)
				if err != nil {
					return err
				}
				switch preparation.Outcome {
				case ManualMoveTargetPreparationReady:
					candidate = preparation.Candidate
				case ManualMoveTargetPreparationSelectionRequired:
					if preparation.Candidate != nil {
						return errors.New("manual move target selection returned a candidate")
					}
					moved = ManualMoveRunResult{Outcome: ManualMoveRunSelectionRequired}
					moveReady = true
					return nil
				default:
					return errors.New("manual move target preparation returned an invalid outcome")
				}
			}
			storeResult, err := c.applyManualMove(ctx, prepared, candidate)
			switch storeResult.Outcome {
			case workflowstore.ManualMoveResultOutcomeApplied:
				moved = ManualMoveRunResult{Outcome: ManualMoveRunApplied, Move: storeResult}
				moveReady = true
			case workflowstore.ManualMoveResultOutcomeNoOp:
				moved = ManualMoveRunResult{Outcome: ManualMoveRunNoOp, Move: storeResult}
				moveReady = true
			default:
				if err == nil {
					err = errors.New("manual move returned without an applied or no-op outcome")
				}
				return err
			}
			return err
		})
		cleanupState := currentNodeInterruptCleanupState{
			taskID:      taskID,
			stopHandles: stopHandles,
			references:  references,
			drained:     drained,
			taskFence:   taskFence,
		}
		if selectionErr != nil {
			if taskFence == nil {
				return moved, selectionErr
			}
			return moved, errors.Join(selectionErr, c.cleanupInterrupt(ctx, cleanupState))
		}
		if waitFence != nil {
			select {
			case <-waitFence.done:
				continue
			case <-ctx.Done():
				return ManualMoveRunResult{}, context.Cause(ctx)
			}
		}
		if err := c.cleanupInterrupt(ctx, cleanupState); err != nil {
			return ManualMoveRunResult{}, err
		}
		if err := waitForRetiringExecutions(ctx, retireHandles); err != nil {
			return ManualMoveRunResult{}, err
		}
		for _, admission := range waitAdmissions {
			select {
			case <-admission.done:
			case <-ctx.Done():
				return ManualMoveRunResult{}, context.Cause(ctx)
			}
		}
		if moveReady {
			return moved, nil
		}
		if len(stopHandles) == 0 &&
			len(retireHandles) == 0 &&
			len(waitAdmissions) == 0 &&
			len(drained) == 0 {
			return ManualMoveRunResult{}, errors.New("manual move completed without an outcome")
		}
	}
}

func (c *CurrentNodeController) drainQueuedAdmissionsLocked(
	taskID workflow.TaskID,
	fence *currentNodeInterruptFence,
	references *[]workflow.CurrentNodeReference,
) []workflow.CurrentNodeReferenceKey {
	var drained []workflow.CurrentNodeReferenceKey
	drain := func(admission *currentNodeAdmission) {
		delete(c.admissions, admission.key)
		c.interrupts.addCurrentNode(fence, admission.key)
		*references = append(*references, admission.reference)
		admission.completion.resolve(nil, ErrTaskExecutionNotQuiescent)
		drained = append(drained, admission.key)
	}
	for _, admission := range c.admissions {
		if admission.stage == currentNodeAdmissionAssigning && admission.reference.TaskID == taskID {
			drain(admission)
		}
	}
	queued := c.explicitQueue[:0]
	for _, admission := range c.explicitQueue {
		if admission.reference.TaskID == taskID {
			drain(admission)
		} else {
			queued = append(queued, admission)
		}
	}
	clear(c.explicitQueue[len(queued):])
	c.explicitQueue = queued
	for entry := c.automaticQueue.taskHead(taskID); entry != nil; entry = c.automaticQueue.taskHead(taskID) {
		drain(c.automaticQueue.remove(entry))
	}
	return drained
}

func interruptCurrentNodes[T any](
	ctx context.Context,
	targets []T,
	referenceOf func(T) workflow.CurrentNodeReference,
	interrupt func(context.Context, workflow.CurrentNodeReference) error,
	onWriteFailure func(T, error),
) ([]workflow.CurrentNodeReference, error) {
	seen := make(map[workflow.CurrentNodeReferenceKey]struct{}, len(targets))
	interrupted := make([]workflow.CurrentNodeReference, 0, len(targets))
	var interruptErrs []error
	for _, target := range targets {
		reference := referenceOf(target)
		key, err := reference.Key()
		if err != nil {
			return interrupted, err
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		err = interrupt(ctx, reference)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			if onWriteFailure != nil {
				onWriteFailure(target, err)
			}
			interruptErrs = append(interruptErrs, err)
			continue
		}
		interrupted = append(interrupted, reference)
	}
	return interrupted, errors.Join(interruptErrs...)
}
