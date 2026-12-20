package runtime

import (
	"strings"

	"core/prompts"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/textutil"
)

func selectedUserReminder(instructions session.CompactionPreservedInstructions) llm.Message {
	return llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionPreservedUserMessage), Content: textutil.Value(instructions.Introduction + "\n\n" + strings.Join(instructions.Messages, "\n\n---\n\n"))}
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
