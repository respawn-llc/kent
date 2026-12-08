package runtime

import (
	"strings"

	"core/prompts"
	"core/server/llm"
	"core/shared/textutil"
)

func selectedUserReminder(messages []string) llm.Message {
	return llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionPreservedUserMessage), Content: textutil.Value("# Selected user messages\n\n" + strings.Join(messages, "\n\n---\n\n"))}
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
