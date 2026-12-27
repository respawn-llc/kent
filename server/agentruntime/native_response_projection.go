package runtime

import (
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

// Local call presentation may be normalized, but it must not change the
// provider's stored items or positions.
type nativeResponseEntry struct {
	OutputIndex       int64
	Entry             ChatEntry
	ReasoningIdentity *TranscriptReasoningTraceIdentity
}

func (e *Engine) steerProviderOutputItem(stepID string, item llm.ResponseItem) error {
	for _, hosted := range hostedToolExecutionsFromOutputItems([]llm.ResponseItem{item}, tools.DefinitionsFor(toolspec.CatalogIDs())) {
		call, err := normalizeToolCallForTranscriptChecked(hosted.Call, e.transcriptWorkingDir(), nil)
		if err != nil {
			return err
		}
		if err := e.steer(stepID, steering.ProviderToolStreaming[*outputReducer](call)); err != nil {
			return err
		}
	}
	return nil
}

func nativeResponseEntries(
	message llm.Message,
	results transcriptResults,
) []nativeResponseEntry {
	calls := make(map[runtimeids.ToolCallID]llm.ToolCall, len(message.ToolCalls))
	for _, call := range message.ToolCalls {
		calls[call.ID] = call
	}
	var projected []nativeResponseEntry
	presentation := message.NativeResponse.ReasoningPresentation()
	for _, item := range message.NativeResponse.PresentationItems() {
		if item.Type == llm.ResponseItemTypeReasoning {
			for _, summary := range item.ReasoningSummary {
				if summary.Text == "" {
					continue
				}
				entry := ChatEntry{Role: string(transcript.EntryRoleReasoning), Visibility: transcript.EntryVisibilityDetail, Text: summary.Text}
				var identity *TranscriptReasoningTraceIdentity
				for _, fact := range presentation {
					if fact.OutputIndex != item.OutputIndex || summary.SourceCoordinate == nil || summary.SourceCoordinate.PartIndex == nil || fact.PartIndex != *summary.SourceCoordinate.PartIndex {
						continue
					}
					entry.DurationMs = fact.DurationMs
					if fact.KentTraceID != nil {
						identity = &TranscriptReasoningTraceIdentity{Kent: fact.KentTraceID}
					}
					break
				}
				if identity == nil && summary.ItemIdentity != nil {
					identity = &TranscriptReasoningTraceIdentity{Provider: summary.ItemIdentity}
				}
				projected = append(projected, nativeResponseEntry{OutputIndex: item.OutputIndex, Entry: entry, ReasoningIdentity: identity})
			}
			continue
		}
		if item.Type == llm.ResponseItemTypeMessage {
			phase := item.Phase
			if phase == nil {
				phase = message.Phase
			}
			if entry, visible := visibleAssistantEntry(llm.Message{Role: llm.RoleAssistant, Content: item.Content, Phase: phase}); visible {
				projected = append(projected, nativeResponseEntry{OutputIndex: item.OutputIndex, Entry: entry})
			}
			continue
		}
		id := item.CallID
		if id == nil {
			id = item.ID
		}
		if id != nil {
			if call, exists := calls[runtimeids.ToolCallID(*id)]; exists {
				callForPresentation := call
				if len(item.Arguments) > 0 {
					callForPresentation.Input = item.Arguments
				}
				callPresentation := toolCallPresentation(callForPresentation, results)
				callEntry := formatPersistedToolCallWithMeta(call, callPresentation)
				if result := results[call.ID].result; result != nil {
					projected = append(projected,
						nativeResponseEntry{OutputIndex: item.OutputIndex, Entry: callEntry},
						nativeResponseEntry{
							OutputIndex: item.OutputIndex,
							Entry: toolResultChatEntry(
								toolResultWithCallPresentation(*result, callPresentation),
							),
						},
					)
				} else {
					callEntry.Role = string(transcript.EntryRoleAcceptedToolCall)
					projected = append(projected, nativeResponseEntry{
						OutputIndex: item.OutputIndex,
						Entry:       callEntry,
					})
				}
			}
		}
	}
	return projected
}
