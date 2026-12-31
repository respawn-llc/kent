package runtime

import (
	"core/prompts"
	"core/server/agentruntime/internal/steering"
	"core/shared/toolspec"
)

func (e *Engine) maybeAppendCompactionReminder(stepID string) error {
	if e.compaction.SoonReminderIssued() {
		return nil
	}
	estimatedToolCalls, eligible := e.compactionBudget().reminderRunway()
	if !eligible {
		return nil
	}
	content := prompts.RenderCompactionSoonReminderPrompt(e.triggerHandoffConfigured(), estimatedToolCalls)
	if content == "" {
		return nil
	}
	if err := e.steer(stepID, steering.CompactionReminder[*outputReducer](content)); err != nil {
		return err
	}
	e.compaction.SetSoonReminderIssued(true)
	return nil
}

func (e *Engine) triggerHandoffConfigured() bool {
	shape, err := e.lockedRequestShape()
	if err != nil {
		return false
	}
	for _, id := range shape.EnabledTools {
		if id == toolspec.ToolTriggerHandoff {
			return true
		}
	}
	return false
}
