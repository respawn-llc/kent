package runtime

import (
	"core/prompts"
	"core/server/llm"
	"core/shared/textutil"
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
	if err := e.steer(stepID, steerMessageIntent(llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeCompactionSoonReminder),
		Content:     textutil.Value(content),
	})); err != nil {
		return err
	}
	return e.persistCompactionSoonReminderIssued(true)
}

func (e *Engine) persistCompactionSoonReminderIssued(issued bool) error {
	e.compaction.SetSoonReminderIssued(issued)
	return e.store.SetCompactionSoonReminderIssued(issued)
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
