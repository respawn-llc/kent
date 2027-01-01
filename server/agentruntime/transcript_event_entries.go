package runtime

import (
	"fmt"
	"strings"

	"core/server/llm"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func VisibleChatEntriesFromMessage(msg llm.Message) []ChatEntry {
	return visibleChatEntriesFromMessage(msg, nil)
}

func visibleChatEntriesFromMessage(msg llm.Message, completions transcriptResults) []ChatEntry {
	if msg.NativeResponse != nil {
		projected := nativeResponseEntries(msg, completions, callArgumentsOriginal)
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
			callPresentation := toolCallPresentation(call, completions, callArgumentsOriginal)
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
			toolResultWithCallPresentation(result, completions[callID].callPresentation),
		))
	case llm.RoleDeveloper:
		if entry, ok := visibleDeveloperChatEntry(msg); ok {
			entries = append(entries, entry)
		}
	}
	return entries
}

func toolCallPresentation(call llm.ToolCall, completions transcriptResults, source callArgumentsSource) *transcript.ToolCallMeta {
	if result, exists := completions[call.ID]; exists && result.callPresentation != nil {
		return result.callPresentation
	}
	return transcriptCallMeta(call, source)
}

func toolResultWithCallPresentation(
	result tools.Result,
	callPresentation *transcript.ToolCallMeta,
) tools.Result {
	if callPresentation == nil || (callPresentation.ShellInput == nil && callPresentation.ShellSessionID == nil) {
		return result
	}
	result = cloneToolResult(result)
	if result.Presentation == nil {
		result.Presentation = clonePersistedToolCallMeta(callPresentation)
		return result
	}
	result.Presentation.ShellInput = textutil.Pointer(callPresentation.ShellInput)
	result.Presentation.ShellSessionID = textutil.Pointer(callPresentation.ShellSessionID)
	result.Presentation.ShellPollMs = textutil.Pointer(callPresentation.ShellPollMs)
	return result
}

func visibleAssistantEntry(msg llm.Message) (ChatEntry, bool) {
	if msg.Content == nil || strings.TrimSpace(*msg.Content) == "" || isBlankFinalAnswer(msg) {
		return ChatEntry{}, false
	}
	phase, _ := textutil.OptionalValue(msg.Phase)
	return ChatEntry{Visibility: assistantTranscriptVisibility(phase), Role: "assistant", Text: *msg.Content, Phase: phase}, true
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
	if result.ViewedImageKind != nil && *result.ViewedImageKind == transcript.ViewedImageRaster {
		text, kind := tools.ViewedRasterImage()
		return toolResultContent{text: text, viewedImageKind: kind}
	}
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
