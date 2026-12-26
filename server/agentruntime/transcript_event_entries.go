package runtime

import (
	"fmt"
	"strings"

	"core/server/llm"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func VisibleChatEntriesFromMessage(msg llm.Message) []ChatEntry {
	return visibleChatEntriesFromMessage(msg, nil)
}

func visibleChatEntriesFromMessage(msg llm.Message, completions transcriptResults) []ChatEntry {
	return visibleChatEntriesFromMessageWithToolCallPresentations(msg, completions, nil)
}

func visibleChatEntriesFromMessageWithToolCallPresentations(
	msg llm.Message,
	completions transcriptResults,
	presentations map[runtimeids.ToolCallID]*transcript.ToolCallMeta,
) []ChatEntry {
	if msg.NativeResponse != nil {
		projected := nativeResponseEntries(msg, completions, presentations)
		entries := make([]ChatEntry, len(projected))
		for i, row := range projected {
			entries[i] = row.Entry
		}
		return entries
	}
	entries := make([]ChatEntry, 0, 1+len(msg.ToolCalls))
	switch msg.Role {
	case llm.RoleUser:
		if entry, ok := visibleUserTranscriptEntry(msg); ok {
			entries = append(entries, entry)
		}
	case llm.RoleAssistant:
		if entry, visible := visibleAssistantEntry(msg); visible {
			entries = append(entries, entry)
		}
		for _, call := range msg.ToolCalls {
			callPresentation := toolCallPresentation(call, presentations)
			entries = append(entries, formatPersistedToolCallWithMeta(call, callPresentation))
			if completion := completions[call.ID]; completion.result != nil && !completion.materialized {
				entries = append(entries, toolResultChatEntry(
					toolResultWithCallPresentation(*completion.result, callPresentation),
				))
			}
		}
	case llm.RoleTool:
		result := resolvedToolResultForMessage(msg, completions)
		callID, _ := textutil.OptionalValue(msg.ToolCallID)
		entries = append(entries, toolResultChatEntry(
			toolResultWithCallPresentation(result, presentations[callID]),
		))
	case llm.RoleDeveloper:
		if entry, ok := visibleDeveloperChatEntry(msg); ok {
			entries = append(entries, entry)
		}
	}
	return entries
}

func toolCallPresentation(
	call llm.ToolCall,
	presentations map[runtimeids.ToolCallID]*transcript.ToolCallMeta,
) *transcript.ToolCallMeta {
	if presentation, exists := presentations[call.ID]; exists {
		return presentation
	}
	return persistedTranscriptToolCallMeta(call)
}

func toolResultWithCallPresentation(
	result tools.Result,
	callPresentation *transcript.ToolCallMeta,
) tools.Result {
	if callPresentation == nil || callPresentation.ShellInput == nil {
		return result
	}
	result = cloneToolResult(result)
	if result.Presentation == nil {
		result.Presentation = clonePersistedToolCallMeta(callPresentation)
		result.Presentation.ShellInputField = nil
		return result
	}
	result.Presentation.ShellInput = textutil.Pointer(callPresentation.ShellInput)
	result.Presentation.ShellInputField = nil
	return result
}

func visibleAssistantEntry(msg llm.Message) (ChatEntry, bool) {
	if msg.Content == nil || strings.TrimSpace(*msg.Content) == "" || isBlankFinalAnswer(msg) {
		return ChatEntry{}, false
	}
	phase, _ := textutil.OptionalValue(msg.Phase)
	return ChatEntry{Visibility: assistantTranscriptVisibility(phase), Role: "assistant", Text: *msg.Content, Phase: phase}, true
}

func acceptedNativeToolCallEntryWithMeta(
	call llm.ToolCall,
	presentation *transcript.ToolCallMeta,
) ChatEntry {
	entry := formatPersistedToolCallWithMeta(call, presentation)
	entry.Role = string(transcript.EntryRoleAcceptedToolCall)
	return entry
}

func isToolCallEntryRole(role string) bool {
	return role == "tool_call" || role == string(transcript.EntryRoleAcceptedToolCall)
}

func assistantTranscriptVisibility(phase llm.MessagePhase) transcript.EntryVisibility {
	switch transcript.ClassifyAssistantPhase(string(phase)) {
	case transcript.AssistantPhaseCommentary, transcript.AssistantPhaseFinal:
		return transcript.EntryVisibilityOngoing
	default:
		panic(fmt.Sprintf("unsupported assistant transcript phase %q", phase))
	}
}

func resolvedToolResultForMessage(msg llm.Message, completions transcriptResults) tools.Result {
	callID, _ := textutil.OptionalValue(msg.ToolCallID)
	if completion := completions[callID].result; completion != nil {
		// The model-visible message may decode a JSON scalar into plain text.
		// Its locator belongs to the completion, so project that durable result.
		return cloneToolResult(*completion)
	}
	var output []byte
	if msg.Content != nil {
		output = []byte(*msg.Content)
	}
	name, _ := textutil.OptionalTrimmed(msg.Name)
	result := tools.Result{
		CallID: callID,
		Name:   toolspec.ID(name),
		Output: output,
	}
	if result.Name == "" {
		result.Name = toolspec.ID("tool")
	}
	return result
}

func toolResultChatEntry(result tools.Result) ChatEntry {
	row := projectToolResultRow(result)
	role := "tool_result_ok"
	if row.IsError {
		role = "tool_result_error"
	}
	return ChatEntry{
		Visibility:          transcript.EntryVisibilityOngoingCollapsed,
		Role:                role,
		Text:                row.Text,
		WebSearch:           row.WebSearch,
		ViewedImageKind:     row.ViewedImageKind,
		CondensedText:       row.CondensedText,
		ToolCallID:          row.ToolCallID,
		ToolResultSummary:   row.ResultSummary,
		ToolCall:            row.Presentation,
		QuestionAnswer:      row.QuestionAnswer,
		AnsweredBySessionID: row.AnsweredBySessionID,
	}
}

type toolResultContent struct {
	text            string
	isError         bool
	webSearch       *transcript.WebSearchDetail
	viewedImageKind *transcript.ViewedImageKind
}

func projectToolResultContent(result tools.Result) toolResultContent {
	if result.Name == toolspec.ToolViewImage && !result.IsError {
		if text, kind, ok := tools.InterpretViewImageOutput(result.Output); ok {
			return toolResultContent{text: text, viewedImageKind: kind}
		}
	}
	if result.Name != toolspec.ToolWebSearch {
		return toolResultContent{
			text:    tools.FormatToolResultByName(string(result.Name), result.Output, result.IsError),
			isError: result.IsError,
		}
	}
	if result.IsError {
		diagnostic, err := tools.DecodeWebSearchFailure(result.Output)
		if err != nil {
			return toolResultContent{text: err.Error(), isError: true}
		}
		content := toolResultContent{isError: true}
		if diagnostic != nil {
			content.text = *diagnostic
		}
		return content
	}
	detail, err := tools.DecodeWebSearchDetail(result.Output)
	if err != nil {
		return toolResultContent{text: err.Error(), isError: true}
	}
	return toolResultContent{webSearch: detail}
}
