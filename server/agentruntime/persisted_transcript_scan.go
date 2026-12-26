package runtime

import (
	"fmt"
	"strings"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	patchformat "core/shared/transcriptmodel/patchformat"
)

func clonePersistedChatEntries(entries []ChatEntry) []ChatEntry {
	if len(entries) == 0 {
		return nil
	}
	cloned := make([]ChatEntry, 0, len(entries))
	for _, entry := range entries {
		cloned = append(cloned, clonePersistedChatEntry(entry))
	}
	return cloned
}

func clonePersistedChatEntry(entry ChatEntry) ChatEntry {
	copyEntry := entry
	copyEntry.StepID = cloneOptionalStepID(entry.StepID)
	copyEntry.RollbackTargetID = textutil.Pointer(entry.RollbackTargetID)
	copyEntry.DurationMs = textutil.Pointer(entry.DurationMs)
	copyEntry.ThinkingEffort = textutil.Pointer(entry.ThinkingEffort)
	copyEntry.CompactionNumber = textutil.Pointer(entry.CompactionNumber)
	copyEntry.BackgroundExitCode = textutil.Pointer(entry.BackgroundExitCode)
	copyEntry.WorktreeContext = session.CloneWorktreeContext(entry.WorktreeContext)
	copyEntry.ToolCall = clonePersistedToolCallMeta(entry.ToolCall)
	copyEntry.QuestionAnswer = cloneAskQuestionAnswer(entry.QuestionAnswer)
	copyEntry.CommittedProvenance = cloneTranscriptCommittedRowProvenance(entry.CommittedProvenance)
	if entry.ReviewerFeedback != nil {
		feedback := *entry.ReviewerFeedback
		feedback.Suggestions = append([]string(nil), entry.ReviewerFeedback.Suggestions...)
		copyEntry.ReviewerFeedback = &feedback
	}
	if entry.ReviewerError != nil {
		reviewerError := *entry.ReviewerError
		copyEntry.ReviewerError = &reviewerError
	}
	return copyEntry
}

func clonePersistedToolCallMeta(meta *transcript.ToolCallMeta) *transcript.ToolCallMeta {
	if meta == nil {
		return nil
	}
	copyMeta := *meta
	copyMeta.ShellExitCode = textutil.Pointer(meta.ShellExitCode)
	copyMeta.ShellInput = textutil.Pointer(meta.ShellInput)
	copyMeta.ShellInputField = textutil.Pointer(meta.ShellInputField)
	if len(meta.Suggestions) > 0 {
		copyMeta.Suggestions = append([]string(nil), meta.Suggestions...)
	}
	if meta.RenderHint != nil {
		renderHint := *meta.RenderHint
		copyMeta.RenderHint = &renderHint
	}
	copyMeta.PatchPresentation = patchformat.ClonePresentation(meta.PatchPresentation)
	return &copyMeta
}

func formatPersistedToolCall(call llm.ToolCall) ChatEntry {
	return formatPersistedToolCallWithMeta(call, persistedTranscriptToolCallMeta(call))
}

func formatPersistedToolCallWithMeta(call llm.ToolCall, meta *transcript.ToolCallMeta) ChatEntry {
	presentation := clonePersistedToolCallMeta(meta)
	if presentation != nil {
		presentation.ShellInputField = nil
	}
	text := "tool call"
	if presentation != nil {
		text = strings.TrimSpace(presentation.Command)
	}
	if text == "" {
		text = "tool call"
	}
	return ChatEntry{
		Visibility: transcript.EntryVisibilityOngoingCollapsed,
		Role:       "tool_call",
		Text:       text,
		ToolCallID: call.ID,
		ToolCall:   presentation,
	}
}

func persistedTranscriptToolCallMeta(call llm.ToolCall) *transcript.ToolCallMeta {
	decoded := transcript.DecodeToolCallMeta(call.Presentation)
	var meta *transcript.ToolCallMeta
	switch decoded.Kind {
	case transcript.ToolCallMetaDecodeCurrent, transcript.ToolCallMetaDecodeLegacyNormalized:
		if decoded.Meta == nil {
			panic(fmt.Sprintf(
				"persisted tool call %q metadata decode outcome %d has no metadata",
				call.ID,
				decoded.Kind,
			))
		}
		meta = decoded.Meta
	case transcript.ToolCallMetaDecodeInvalid:
	case transcript.ToolCallMetaDecodeAbsent:
	default:
		panic(fmt.Sprintf(
			"persisted tool call %q metadata decode returned unknown outcome %d",
			call.ID,
			decoded.Kind,
		))
	}
	if meta == nil {
		meta = buildToolCallMeta(call, "")
	}
	if meta.ToolName == string(toolspec.ToolWriteStdin) {
		meta.ShellInput = tools.WriteStdinInputFromSavedCall(call.Input, meta.ShellInputField)
	}
	return meta
}
