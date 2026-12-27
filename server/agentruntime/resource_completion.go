package runtime

import (
	"context"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/shared/serverapi"
)

func resourceCompletionGuidance(blockers *serverapi.ResourceBlockers) string {
	lines := []string{"Completion refused. Clear this Session's resource claims before retrying:"}
	for _, name := range blockers.Held {
		lines = append(lines, serverapi.ShellCommand("kent", "resource", "release", "--", name))
	}
	for _, name := range blockers.Pending {
		lines = append(lines, serverapi.ShellCommand("kent", "resource", "cancel", "--", name))
	}
	return strings.Join(lines, "\n")
}

// resolveHeadlessResponse records a final candidate and decides whether this
// response can finish the turn. Already accepted continuations keep it open.
func (c *liveRunCoordinator) resolveHeadlessResponse(stepID string, message llm.Message, provenance *TranscriptCommittedRowProvenance, ending, silent bool) (headlessFinishDecision, error) {
	e := c.engine
	c.mu.Lock()
	group := c.current
	if group == nil || !group.headless || group.step.StepID != stepID || group.step.Status != RunStatusRunning {
		c.mu.Unlock()
		return headlessFinishUndecided, nil
	}
	nonblankFinal := message.Content != nil && strings.TrimSpace(*message.Content) != "" &&
		(isRunFinal(message) || ending && message.Phase == nil)
	if nonblankFinal {
		group.candidate = &liveRunFinalCandidate{message, provenance}
	}
	var refusal *serverapi.ResourceBlockers
	if ending && !c.hasPendingSteerLocked(group) && !e.goalContinuesAfterResponse(group.step.ActiveKind) {
		if silent && group.finishWarned {
			e.cfg.Leases.Clear(e.SessionIdentity().ID)
			group.finishDecision = headlessFinishEmptyExit
		} else {
			refusal = c.headlessFinishBlockers()
			if refusal == nil {
				group.finishDecision = headlessFinishAccepted
			}
		}
	}
	decision := group.finishDecision
	c.mu.Unlock()
	if refusal != nil {
		return headlessFinishRefused, c.warnHeadlessFinish(stepID, refusal)
	}
	if nonblankFinal {
		return decision, e.acceptRunProgress(stepID, message, provenance)
	}
	return decision, nil
}

type headlessFinishDecision uint8

const (
	headlessFinishUndecided headlessFinishDecision = iota
	headlessFinishAccepted
	headlessFinishEmptyExit
	headlessFinishRefused
)

func (e *Engine) goalContinuesAfterResponse(kind ActiveKind) bool {
	switch kind {
	case ActiveKindUserTurn:
		// Terminal publication starts or resumes an eligible Goal loop.
		eligible, _ := e.goalLoopStartEligibility()
		return eligible || e.GoalLoopContinuationEnforced()
	case ActiveKindGoalLoop:
		return e.GoalLoopContinuationEnforced()
	default:
		return false
	}
}

func (c *liveRunCoordinator) headlessFinishBlockers() *serverapi.ResourceBlockers {
	return c.engine.cfg.Leases.CheckCompletion(c.engine.SessionIdentity().ID)
}

func (c *liveRunCoordinator) warnHeadlessFinish(stepID string, blockers *serverapi.ResourceBlockers) error {
	notice := resourceCompletionGuidance(blockers) + "\nTo end this run and let Kent clear the claims, send an empty final answer."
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
