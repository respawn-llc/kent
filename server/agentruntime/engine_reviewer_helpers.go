package runtime

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/jsoncontract"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

type reviewerSuggestionsResult struct {
	Suggestions []string
}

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
	metaMessages, transcriptSource := splitMetaContextItems(items)
	sessionMode, err := metaContextSessionModeForMessages(metaMessages)
	if err != nil {
		return nil, err
	}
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
	header := metaResult.Projection().Messages()
	header = append(header, llm.Message{Role: llm.RoleDeveloper, Content: textutil.Value(reviewerMetaBoundaryMessage)})
	return slices.Concat(reviewerItemsFromMessages(header), buildReviewerTranscriptItems(transcriptSource)), nil
}

// Most transcripts have a contiguous header. Borrow the remainder unless
// another context message appears after the first transcript item.
func splitMetaContextItems(items []llm.ResponseItem) ([]llm.Message, []llm.ResponseItem) {
	meta := make([]llm.Message, 0, 4)
	var transcript []llm.ResponseItem
	start := 0
	for i := range items {
		item := &items[i]
		if item.Type != llm.ResponseItemTypeMessage || item.Role == nil || *item.Role != llm.RoleDeveloper {
			continue
		}
		msg := item.Message()
		if _, classified := classifyMetaContextMessage(msg); !classified {
			continue
		}
		meta = append(meta, msg)
		if i > start {
			if transcript == nil {
				transcript = make([]llm.ResponseItem, 0, len(items)-start)
			}
			transcript = append(transcript, items[start:i]...)
		}
		start = i + 1
	}
	if transcript == nil {
		return meta, items[start:]
	}
	return meta, append(transcript, items[start:]...)
}

func buildReviewerTranscriptItems(items []llm.ResponseItem) []llm.ResponseItem {
	transcriptMessages := make([]llm.Message, 0, len(items))
	walker := newResponseItemMessageWalker(func(msg llm.Message) {
		transcriptMessages = append(transcriptMessages, msg)
	})
	for _, item := range items {
		if item.Type == llm.ResponseItemTypeConfigurationUpdate {
			continue
		}
		walker.Apply(item)
	}
	walker.Flush()
	return reviewerItemsFromMessages(buildReviewerTranscriptMessages(transcriptMessages))
}

func buildReviewerTranscriptMessages(messages []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(messages)+1)
	for _, message := range messages {
		out = appendReviewerMessage(out, message)
	}
	if len(out) == 0 {
		out = append(out, llm.Message{Role: llm.RoleUser, Content: textutil.Value("No reviewable transcript entries were available for this turn.")})
	}
	return out
}

func appendReviewerMessage(out []llm.Message, message llm.Message) []llm.Message {
	if message.Role == llm.RoleDeveloper {
		if message.Content == nil {
			return out
		}
		content := strings.TrimSpace(*message.Content)
		if content == "" {
			return out
		}
		if _, ok := classifyMetaContextMessage(message); ok {
			return out
		}
		if message.MessageType != nil &&
			(*message.MessageType == llm.MessageTypeErrorFeedback ||
				*message.MessageType == llm.MessageTypeInterruption) {
			return out
		}
		visibleEntries := VisibleChatEntriesFromMessage(message)
		if len(visibleEntries) == 0 {
			return append(out, llm.Message{Role: llm.RoleUser, Content: textutil.Value(formatReviewerHiddenDeveloperMessage(message))})
		}
		return appendReviewerChatEntries(out, visibleEntries)
	}
	if message.Role == llm.RoleTool {
		if _, present := textutil.OptionalValue(message.ToolCallID); !present {
			return out
		}
	}
	if message.Content == nil && len(message.ToolCalls) == 0 {
		return out
	}
	return appendReviewerChatEntries(out, VisibleChatEntriesFromMessage(message))
}

func reviewerItemsFromMessages(messages []llm.Message) []llm.ResponseItem {
	if len(messages) == 0 {
		return nil
	}
	items := make([]llm.ResponseItem, 0, len(messages))
	for _, msg := range messages {
		if msg.Content == nil || strings.TrimSpace(*msg.Content) == "" {
			continue
		}
		items = append(items, llm.ResponseItem{
			Type:           llm.ResponseItemTypeMessage,
			Role:           textutil.Value(msg.Role),
			MessageType:    msg.MessageType,
			SourcePath:     msg.SourcePath,
			Phase:          msg.Phase,
			Content:        msg.Content,
			CompactContent: msg.CompactContent,
			Name:           msg.Name,
		})
	}
	return llm.PrepareResponsesInputItems(items)
}

func appendReviewerChatEntries(out []llm.Message, entries []ChatEntry) []llm.Message {
	for _, entry := range entries {
		formatted := formatReviewerChatEntry(entry)
		if strings.TrimSpace(formatted) == "" {
			continue
		}
		out = append(out, llm.Message{Role: llm.RoleUser, Content: textutil.Value(formatted)})
	}
	return out
}

func formatReviewerHiddenDeveloperMessage(message llm.Message) string {
	if message.Content == nil {
		return ""
	}
	content := strings.TrimSpace(*message.Content)
	if content == "" {
		return ""
	}
	return "Developer:\n" + content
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
