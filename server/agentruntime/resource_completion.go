package runtime

import (
	"context"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/shared/serverapi"
)

func resourceCompletionGuidance(blockers *serverapi.ResourceBlockers) string {
	lines := []string{"Completion refused. Check which work still needs these resources. Once finished, clear this Session's claims and retry:"}
	for _, name := range blockers.Held {
		lines = append(lines, serverapi.ShellCommand("kent", "resource", "release", "--", name))
	}
	for _, name := range blockers.Pending {
		lines = append(lines, serverapi.ShellCommand("kent", "resource", "cancel", "--", name))
	}
	return strings.Join(lines, "\n")
}

type stepDisposition uint8

const (
	continueStep stepDisposition = iota
	continueRun
	finishRun
)

// A successful Step owns its successor. Prepare it before taking the Step
// gate, then commit it against the same Step that Stop can interrupt.
func (s *defaultExclusiveStepLifecycle) resolveResponse(stepID string, prepared preparedCompletedResponse, ending bool) (headlessFinishDecision, error) {
	e := s.engine
	message, provenance := prepared.assistant, prepared.assistantProvenance
	silent := prepared.silentFinalAnswer || !e.currentNodeExecutionActive() && isBlankFinalAnswer(message)
	var prerequisiteErr, goalErr error
	if ending {
		if run := s.Snapshot(); run != nil && run.StepID == stepID && run.ActiveKind == ActiveKindUserTurn {
			prerequisiteErr = e.RequireGoalLoopStartAllowed()
		}
	}
	var decision headlessFinishDecision
	var refusal *serverapi.ResourceBlockers
	var progress bool
	err := s.applyForActiveStep(stepID, context.Canceled, func() error {
		disposition := continueStep
		if ending {
			disposition = finishRun
			var admitted bool
			admitted, goalErr = e.admitStepGoal(s.active.activeKind, prerequisiteErr)
			if admitted {
				disposition = continueRun
			}
		}
		decision, refusal, progress = e.liveRun.resolveResponse(stepID, message, provenance, disposition, silent)
		return nil
	})
	if err != nil {
		return headlessFinishUndecided, err
	}
	if goalErr != nil {
		e.surfaceRunErrorForStep(stepID, goalErr)
	}
	if refusal != nil {
		return headlessFinishRefused, e.liveRun.warnHeadlessFinish(stepID, refusal)
	}
	if progress && prepared.admission == awaitStepDisposition {
		// A terminal response can carry a provider commentary phase. Only
		// the Run progress projection uses the accepted turn disposition.
		if ending && message.Phase != nil {
			message.Phase = new(llm.MessagePhaseFinal)
		}
		return decision, e.acceptRunProgress(stepID, message, provenance)
	}
	return decision, nil
}

func (c *liveRunCoordinator) resolveResponse(stepID string, message llm.Message, provenance *TranscriptCommittedRowProvenance, disposition stepDisposition, silent bool) (headlessFinishDecision, *serverapi.ResourceBlockers, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	group := c.current
	if group == nil || !group.headless || group.step.StepID != stepID || group.step.Status != RunStatusRunning {
		return headlessFinishUndecided, nil, false
	}
	nonblank := message.Content != nil && strings.TrimSpace(*message.Content) != ""
	nonblankFinal := nonblank && (disposition != continueStep || isRunFinal(message))
	if nonblankFinal {
		group.candidate = &liveRunFinalCandidate{message, provenance}
	}
	var refusal *serverapi.ResourceBlockers
	if disposition == finishRun && !c.queue.hasSteerFor(group) {
		refusal = c.decideHeadlessFinishLocked(group)
		if group.finishWarned && silent {
			return headlessFinishSilentRetry, nil, false
		}
	}
	return group.finishDecision, refusal, nonblank && message.Phase != nil
}

type headlessFinishDecision uint8

const (
	headlessFinishUndecided headlessFinishDecision = iota
	headlessFinishAccepted
	headlessFinishSilentRetry
	headlessFinishRefused
)

func (c *liveRunCoordinator) decideHeadlessFinishLocked(group *liveRunGroup) *serverapi.ResourceBlockers {
	if !group.finishWarned {
		if blockers := c.engine.cfg.Leases.CheckCompletion(c.sessionID); blockers != nil {
			return blockers
		}
	}
	group.finishDecision = headlessFinishAccepted
	return nil
}

func (c *liveRunCoordinator) warnHeadlessFinish(stepID string, blockers *serverapi.ResourceBlockers) error {
	notice := resourceCompletionGuidance(blockers) + "\nContinue working if needed. Your next finish will release all remaining grants and cancel pending claims. Independent background work will keep running."
	if err := c.engine.steer(stepID, steering.ModelFeedback[*outputReducer](notice)); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if group := c.current; group != nil && group.step.StepID == stepID {
		group.finishWarned = true
	}
	return nil
}

func (c *liveRunCoordinator) canResume(group *liveRunGroup) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current == group && group.finishRefusal != nil && group.step.Status == RunStatusCompleted
}

func (e *Engine) resumeHeadlessRun(group *liveRunGroup) {
	e.launchLifecycleTask(func(ctx context.Context) *resultGroupFatal {
		err := e.stepLifecycle.RunNext(ctx, exclusiveStepOptions{
			EmitRunState: true, ActiveKind: ActiveKindBackground, ResumeRun: group,
		}, func(stepCtx context.Context, stepID string) error {
			if err := e.ensureMetaContextForRequest(stepCtx, stepID); err != nil {
				return err
			}
			_, err := e.runStepLoop(stepCtx, stepID)
			return err
		})
		if fatal, ok := resultGroupFatalFromError(err); ok {
			return fatal
		}
		e.surfaceRunError(err)
		return nil
	})
}
