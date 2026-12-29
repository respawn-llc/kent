package runtime

import (
	"strings"

	"core/prompts"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/clientui"
	"core/shared/textutil"
)

type goalContinuation struct {
	engine *Engine
}

func (e *Engine) goalContinuation() goalContinuation {
	return goalContinuation{engine: e}
}

func (c goalContinuation) activeGoal() (session.GoalState, bool) {
	goal := c.engine.Goal()
	if goal == nil || goal.Status != session.GoalStatusActive {
		return session.GoalState{}, false
	}
	return *goal, true
}

func goalNudgeMessage(goal session.GoalState, workingDir string) llm.Message {
	return normalizeMessageForTranscript(llm.Message{
		Role:           llm.RoleDeveloper,
		MessageType:    textutil.Value(llm.MessageTypeGoal),
		Content:        textutil.Value(prompts.RenderGoalNudgePrompt(goal.Objective, string(goal.Status))),
		CompactContent: textutil.Value(clientui.GoalNudgeCompactLabel),
	}, workingDir)
}

func (c goalContinuation) reminderContext() (string, string, bool) {
	goal, ok := c.activeGoal()
	if !ok {
		return "", "", false
	}
	return strings.TrimSpace(goal.Objective), strings.TrimSpace(prompts.RenderGoalNudgePrompt(goal.Objective, string(goal.Status))), true
}
