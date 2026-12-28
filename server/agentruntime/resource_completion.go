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
	var goalErr error
	if ending {
		kind := group.step.ActiveKind
		c.mu.Unlock()
		if kind == ActiveKindUserTurn {
			goalErr = e.startGoalLoop(false)
		}
		holding := e.goalHoldsRun(kind)
		c.mu.Lock()
		if c.current != group || group.step.StepID != stepID || group.step.Status != RunStatusRunning {
			c.mu.Unlock()
			e.surfaceRunError(goalErr)
			return headlessFinishUndecided, nil
		}
		group.goalLoopHolding = holding
	}
	nonblankFinal := message.Content != nil && strings.TrimSpace(*message.Content) != "" &&
		(isRunFinal(message) || ending && message.Phase == nil)
	if nonblankFinal {
		group.candidate = &liveRunFinalCandidate{message, provenance}
	}
	var refusal *serverapi.ResourceBlockers
	if ending && !c.hasAcceptedContinuationLocked(group) {
		refusal = c.decideHeadlessFinishLocked(group, silent)
	}
	decision := group.finishDecision
	c.mu.Unlock()
	e.surfaceRunError(goalErr)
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

func (c *liveRunCoordinator) decideHeadlessFinishLocked(group *liveRunGroup, silent bool) *serverapi.ResourceBlockers {
	e := c.engine
	if silent && group.finishWarned {
		e.cfg.Leases.Clear(c.sessionID)
		group.finishDecision = headlessFinishEmptyExit
		return nil
	}
	blockers := e.cfg.Leases.CheckCompletion(c.sessionID)
	if blockers == nil {
		group.finishDecision = headlessFinishAccepted
	}
	return blockers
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
