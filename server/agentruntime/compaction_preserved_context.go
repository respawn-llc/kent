package runtime

import (
	"strings"
	"time"

	"core/prompts"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/textutil"
)

func selectedUserReminder(instructions session.CompactionPreservedInstructions, now time.Time) llm.Message {
	today := now.Format(time.DateOnly)
	showDates := false
	for _, message := range instructions.Messages {
		if message.At != nil && message.At.Format(time.DateOnly) != today {
			showDates = true
			break
		}
	}
	var body strings.Builder
	body.WriteString(instructions.Introduction)
	body.WriteByte('\n')
	var previousDay string
	for _, message := range instructions.Messages {
		body.WriteByte('\n')
		if message.At != nil {
			if day := message.At.Format(time.DateOnly); showDates && day != previousDay {
				body.WriteString(day)
				body.WriteByte('\n')
				previousDay = day
			}
			body.WriteString(message.At.Format("15:04 "))
		}
		body.WriteString(message.Text)
	}
	return llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionPreservedUserMessage), Content: textutil.Value(body.String())}
}

func handoffFutureAgentMessage(text string) (llm.Message, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return llm.Message{}, false
	}
	return llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeHandoffFutureMessage),
		Content:     textutil.Value(prompts.FormatHandoffFutureAgentMessage(trimmed)),
	}, true
}
