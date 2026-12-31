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
	"core/shared/runtimeids"
)

const interruptCleanupTimeout = 300 * time.Second

type currentNodeInterruptCleanupState struct {
	taskID        workflow.TaskID
	stopHandles   []sessionruntime.ExecutionHandle
	waitHandles   []sessionruntime.ExecutionHandle
	retireHandles []sessionruntime.ExecutionHandle
	references    []workflow.CurrentNodeReference
	drained       []workflow.CurrentNodeReferenceKey
	taskFence     *currentNodeInterruptFence
}

type manualMoveApplyContextKey struct{}

func (c *CurrentNodeController) cleanupInterrupt(ctx context.Context, state currentNodeInterruptCleanupState) error {
	if len(state.stopHandles) == 0 &&
		len(state.waitHandles) == 0 &&
		len(state.retireHandles) == 0 &&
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
	if len(state.stopHandles) != 0 || len(state.drained) != 0 {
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
	}
	var waitErrs []error
	for _, handle := range state.waitHandles {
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
	for _, handle := range state.retireHandles {
		if waitErr := handle.Close(cleanupCtx); waitErr != nil {
			waitErrs = append(waitErrs, waitErr)
		}
		if _, live := c.authority.ExecutionByScope(handle.Scope().ID()); !live {
			c.mu.Lock()
			c.interrupts.finishScope(handle.Scope().ID())
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	for _, key := range state.drained {
		c.interrupts.finishCurrentNode(key)
	}
	c.mu.Unlock()
	if len(state.stopHandles) == 0 && len(state.drained) == 0 {
		return errors.Join(persistenceErr, diagnostic, errors.Join(waitErrs...))
	}
	verifyErr := c.runTaskMutation(cleanupCtx, state.taskID, func(context.Context) error {
		for _, handle := range state.waitHandles {
			if _, live := c.authority.ExecutionByScope(handle.Scope().ID()); live {
				return errors.New("workflow interruption left an affected exact execution scope")
			}
		}
		for _, handle := range state.retireHandles {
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

// Interrupt stops the exact live workflow scope selected by the caller. A
// Task-wide interrupt also drains controller-owned automatic work for that
// Task so a successor cannot start after the interrupt returns.
func (c *CurrentNodeController) Interrupt(ctx context.Context, selector InterruptSelector) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	var (
		stopHandles []sessionruntime.ExecutionHandle
		waitHandles []sessionruntime.ExecutionHandle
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
				waitHandles = append(waitHandles, selectedExecution.Handle)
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
		waitHandles: waitHandles,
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

// InterruptForManualMove atomically revalidates the mutation, interrupts
// running workflow scopes, and waits for finalizing scopes to retire before
// repeating selection. Pending Questions and Approvals are canceled with their
// exact scopes; queued work remains conflicting. apply runs once under the Task
// mutation lane after selected scopes and in-flight admissions have settled.
func (c *CurrentNodeController) InterruptForManualMove(
	ctx context.Context,
	taskID workflow.TaskID,
	beforeSelection func() error,
	apply func(context.Context) error,
) error {
	if c == nil {
		return errors.New("current node workflow controller is required")
	}
	if strings.TrimSpace(string(taskID)) == "" {
		return errors.New("workflow task id is required")
	}
	for {
		var (
			stopHandles    []sessionruntime.ExecutionHandle
			waitHandles    []sessionruntime.ExecutionHandle
			retireHandles  []sessionruntime.ExecutionHandle
			waitAdmissions []*currentNodeAdmissionCompletion
			references     []workflow.CurrentNodeReference
			drained        []workflow.CurrentNodeReferenceKey
			taskFence      *currentNodeInterruptFence
			waitFence      *currentNodeInterruptFence
			applyStarted   bool
		)
		selectionErr := c.runTaskMutation(ctx, taskID, func(ctx context.Context) error {
			if beforeSelection != nil {
				if err := beforeSelection(); err != nil {
					return err
				}
			}
			err := c.authority.WithWorkflowManualMoveSelection(taskID, func(selection sessionruntime.WorkflowInterruptSelection) error {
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
					waitFence = existing
					return nil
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
					var err error
					taskFence, err = c.interrupts.beginTask(taskID)
					if err != nil {
						return err
					}
				}
				for _, selectedExecution := range selection.Interruptible {
					if taskFence != nil {
						c.interrupts.addScope(taskFence, selectedExecution.Handle.Scope().ID())
					}
					stopHandles = append(stopHandles, selectedExecution.Handle)
					waitHandles = append(waitHandles, selectedExecution.Handle)
					references = append(references, selectedExecution.CurrentNode)
				}
				for _, selectedExecution := range selection.Finalizing {
					retireHandles = append(retireHandles, selectedExecution.Handle)
				}
				for _, admission := range c.admissions {
					if admission.reference.TaskID == taskID &&
						(admission.stage == currentNodeAdmissionPreparing || admission.stage == currentNodeAdmissionStarting) {
						waitAdmissions = append(waitAdmissions, admission.completion)
					}
				}
				if taskFence != nil {
					drained = c.drainQueuedAdmissionsLocked(taskID, taskFence, &references)
				}
				return nil
			})
			if err != nil {
				return err
			}
			if waitFence != nil ||
				len(stopHandles) != 0 ||
				len(retireHandles) != 0 ||
				len(waitAdmissions) != 0 ||
				len(drained) != 0 {
				return nil
			}
			applyStarted = true
			if apply != nil {
				return apply(context.WithValue(ctx, manualMoveApplyContextKey{}, c))
			}
			return nil
		})
		cleanupState := currentNodeInterruptCleanupState{
			taskID:        taskID,
			stopHandles:   stopHandles,
			waitHandles:   waitHandles,
			retireHandles: retireHandles,
			references:    references,
			drained:       drained,
			taskFence:     taskFence,
		}
		if selectionErr != nil {
			if taskFence == nil {
				return selectionErr
			}
			return errors.Join(selectionErr, c.cleanupInterrupt(ctx, cleanupState))
		}
		if waitFence != nil {
			select {
			case <-waitFence.done:
				continue
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		if err := c.cleanupInterrupt(ctx, cleanupState); err != nil {
			return err
		}
		for _, admission := range waitAdmissions {
			select {
			case <-admission.done:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		if applyStarted {
			return nil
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
