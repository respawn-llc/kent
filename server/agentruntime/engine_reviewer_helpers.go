package runtime

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/jsoncontract"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

type reviewerRequestConfig struct {
	Model             string
	ThinkingLevel     string
	ModelCapabilities session.LockedModelCapabilities
}

func parseReviewerSuggestionsObject(
	contract jsoncontract.Structured,
	content string,
) []string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil
	}

	if err := contract.Validate([]byte(trimmed)); err != nil {
		return nil
	}
	var payload reviewerSuggestionsPayload
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil
	}
	return sanitizeReviewerSuggestions(payload.Suggestions)
}

func sanitizeReviewerSuggestions(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, suggestion := range in {
		trimmed := strings.TrimSpace(suggestion)
		if trimmed == "" {
			continue
		}
		out = append(out, suggestion)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildReviewerRequestItemsWithBuilder(items []llm.ResponseItem, builder metaContextBuilder) ([]llm.ResponseItem, error) {
	metaMessages, sessionMode, transcript := reviewerInput(items)
	metaResult, err := builder.Build(metaContextBuildOptions{
		ExistingMessages:          metaMessages,
		SessionMode:               sessionMode,
		IncludeAgents:             true,
		IncludeEnvironment:        true,
		PermissiveAgentsReadError: true,
	})
	if err != nil {
		return nil, err
	}
	prefix := metaResult.Projection().Messages()
	messages := make([]llm.Message, 0, len(prefix)+1+len(transcript))
	for _, msg := range prefix {
		if _, ok := textutil.OptionalTrimmed(msg.Content); ok {
			messages = append(messages, msg)
		}
	}
	messages = append(messages, llm.Message{Role: llm.RoleDeveloper, Content: textutil.Value(reviewerMetaBoundaryMessage)})
	return llm.ItemsFromMessages(append(messages, transcript...)), nil
}

func reviewerInput(items []llm.ResponseItem) ([]llm.Message, metaContextSessionMode, []llm.Message) {
	var transcript []llm.Message
	add := func(content string) {
		transcript = append(transcript, llm.Message{Role: llm.RoleUser, Content: &content})
	}
	walker := newResponseItemMessageWalker(func(message llm.Message) {
		if message.Role == llm.RoleDeveloper {
			content, ok := textutil.OptionalTrimmed(message.Content)
			if !ok || message.MessageType != nil &&
				(*message.MessageType == llm.MessageTypeErrorFeedback ||
					*message.MessageType == llm.MessageTypeInterruption) {
				return
			}
			if entry, visible := visibleDeveloperChatEntry(message); visible {
				add(formatReviewerChatEntry(entry))
			} else {
				add("Developer:\n" + content)
			}
			return
		}
		for _, entry := range VisibleChatEntriesFromMessage(message) {
			add(formatReviewerChatEntry(entry))
		}
	})
	meta, mode := scanMetaContext(items, walker.Apply)
	walker.Flush()
	if len(transcript) == 0 {
		add("No reviewable transcript entries were available for this turn.")
	}
	return meta, mode, transcript
}

func formatReviewerChatEntry(entry ChatEntry) string {
	label := reviewerChatEntryLabel(entry)
	text := strings.TrimSpace(reviewerChatEntryText(entry))
	if text == "" {
		return strings.TrimSpace(label)
	}
	return strings.TrimSpace(label) + "\n" + text
}

func reviewerChatEntryText(entry ChatEntry) string {
	if isToolCallEntryRole(entry.Role) {
		if text := reviewerToolPresentationText(entry.ToolCall); text != "" {
			return text
		}
	}
	return strings.TrimSpace(entry.Text)
}

func reviewerChatEntryLabel(entry ChatEntry) string {
	switch entry.Role {
	case "assistant":
		return "Agent:"
	case "user":
		return "User:"
	case "tool_call", string(transcript.EntryRoleAcceptedToolCall):
		return "Tool call:"
	case "tool_result_ok":
		return "Tool result:"
	case "tool_result_error":
		return "Tool result error:"
	case string(transcript.EntryRoleCompactionSummary):
		return "Compaction:"
	case string(transcript.EntryRoleCompactionPreservedUserMessage):
		return "Carryover:"
	case "warning":
		return "Warning:"
	case "system":
		return "System:"
	default:
		role := strings.ReplaceAll(strings.TrimSpace(entry.Role), "_", " ")
		if role == "" {
			return "Unknown:"
		}
		return fmt.Sprintf("%s:", titleCaseASCII(role))
	}
}

func reviewerToolPresentationText(meta *transcript.ToolCallMeta) string {
	if meta == nil {
		return ""
	}
	if meta.UsesAskQuestionRendering() {
		lines := make([]string, 0, len(meta.Suggestions)+2)
		if question := strings.TrimSpace(meta.Question); question != "" {
			lines = append(lines, "question: "+question)
		}
		for _, suggestion := range meta.Suggestions {
			trimmed := strings.TrimSpace(suggestion)
			if trimmed == "" {
				continue
			}
			lines = append(lines, "suggestion: "+trimmed)
		}
		if meta.RecommendedOptionIndex > 0 {
			lines = append(lines, fmt.Sprintf("recommended_option_index: %d", meta.RecommendedOptionIndex))
		}
		return strings.Join(lines, "\n")
	}
	lines := make([]string, 0, 4)
	if command := strings.TrimSpace(meta.Command); command != "" {
		lines = append(lines, command)
	} else if compact := strings.TrimSpace(meta.CompactText); compact != "" {
		lines = append(lines, compact)
	}
	if inlineMeta := strings.TrimSpace(meta.InlineMeta); inlineMeta != "" {
		lines = append(lines, "meta: "+inlineMeta)
	}
	if meta.PatchPresentation != nil {
		encoded, err := json.Marshal(meta.PatchPresentation)
		if err != nil {
			panic(fmt.Sprintf("encode reviewer Patch/Edit presentation: %v", err))
		}
		lines = append(lines, string(encoded))
	}
	if meta.RenderHint != nil {
		if path := strings.TrimSpace(meta.RenderHint.Path); path != "" {
			lines = append(lines, path)
		}
	}
	if len(lines) == 0 {
		return strings.TrimSpace(meta.ToolName)
	}
	return strings.Join(lines, "\n")
}

func titleCaseASCII(input string) string {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "Unknown"
	}
	runes := []rune(trimmed)
	if len(runes) == 1 {
		return strings.ToUpper(trimmed)
	}
	return strings.ToUpper(string(runes[0])) + string(runes[1:])
}

func formatReviewerDeveloperInstruction(suggestions []string) string {
	b := strings.Builder{}
	b.WriteString("Supervisor agent gave you suggestions:\n")
	for idx, suggestion := range suggestions {
		b.WriteString(strconv.Itoa(idx + 1))
		b.WriteString(". ")
		b.WriteString(suggestion)
		b.WriteString("\n")
	}
	b.WriteString("\nIf no suggestions are applicable and you don't want to say anything to the user (not the supervisor!), respond with an empty final answer and no additional text. Otherwise, address the suggestions now. The supervisor can't hear you, your response will be to the user.")
	return b.String()
}

func reviewerSessionID(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return ""
	}
	return trimmed + "/supervisor"
}
