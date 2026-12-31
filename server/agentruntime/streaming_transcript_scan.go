package runtime

import (
	"core/shared/runtimeids"
	"errors"
	"fmt"
	"sort"
	"strings"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/rollbacktarget"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

// streamingTranscriptScan projects transcript-visible state from a caller-bounded
// persisted event window. It retains that window's entries and buffers a single
// in-flight assistant turn. Tool completions and materialized tool-result messages
// are held only until the assistant turn that owns them is flushed.
//
// An assistant turn's tool result can be persisted as a tool_completed event
// (synthesized at render) and/or a RoleTool message (materialized at render).
// Whether a call is materialized is only known once the turn's later events have
// streamed in, so the assistant message is buffered until the turn closes. If an
// interruption closes it before its result arrives, retain the call presentation
// with the completion until the later RoleTool message is projected.
type streamingTranscriptScan struct {
	pageEntries      []ChatEntry
	results          transcriptResults
	cacheWarningMode config.CacheWarningMode

	turn                turnBuffer
	pendingInstructions *session.CompactionPreservedInstructions

	lastCommittedAssistantFinalAnswer *string
}

type turnBuffer struct {
	assistant    *bufferedMessage
	materialized []bufferedMessage
	feedback     []toolFeedback
}

type bufferedMessage struct {
	message    llm.Message
	provenance *TranscriptCommittedRowProvenance
	stepID     *string
}

type toolFeedback struct {
	callID runtimeids.ToolCallID
	entry  ChatEntry
}

type transcriptResults map[runtimeids.ToolCallID]transcriptResult

type transcriptResult struct {
	result           *tools.Result
	provenance       *TranscriptCommittedRowProvenance
	materialized     bool
	callPresentation *transcript.ToolCallMeta
}

func newStreamingTranscriptScan(cacheWarningMode config.CacheWarningMode) *streamingTranscriptScan {
	return &streamingTranscriptScan{
		results:          make(transcriptResults),
		cacheWarningMode: cacheWarningMode,
	}
}

func (s *streamingTranscriptScan) ApplyPersistedEvent(record session.EventRecord) error {
	if s == nil {
		return nil
	}
	stepID := record.StepID()
	payload, err := record.Payload()
	if err != nil {
		return err
	}
	switch payload := payload.(type) {
	case session.ConfigurationUpdateRecord:
		s.closeTurn()
		provenance, err := transcriptProvenanceFromRecord(record)
		if err != nil {
			return err
		}
		entry := configurationUpdateChatEntry(llmResponseItemFromSessionHistory(payload.Item))
		entry.StepID = cloneOptionalStepID(stepID)
		entry.CommittedProvenance = &provenance
		s.appendEntry(entry)
	case session.MessageRecord:
		msg, err := llmMessageFromSessionRecord(payload)
		if err != nil {
			return fmt.Errorf("restore session message record: %w", err)
		}
		msg, err = normalizeMessageForTranscriptChecked(msg, "")
		if err != nil {
			return fmt.Errorf("restore session message transcript presentation: %w", err)
		}
		provenance, provenanceErr := transcriptProvenanceFromRecord(record)
		if provenanceErr != nil {
			return provenanceErr
		}
		for _, reconstructed := range reconstructPersistedMessages(msg) {
			s.applyReconstructedMessage(reconstructed, &provenance, stepID)
		}
	case session.ToolCompletionRecord:
		completion, err := storedToolCompletionFromSessionRecord(payload)
		if err != nil {
			return fmt.Errorf("restore session tool completion record: %w", err)
		}
		callID := completion.CallID
		if callID == "" {
			return nil
		}
		provenance, provenanceErr := transcriptProvenanceFromRecord(record)
		if provenanceErr != nil {
			return provenanceErr
		}
		result := s.results[callID]
		result.result = &completion.Result
		result.provenance = &provenance
		s.results[callID] = result
	case session.LocalEntryRecord:
		entry := storedLocalEntryFromSessionRecord(payload)
		provenance, provenanceErr := transcriptProvenanceFromRecord(record)
		if provenanceErr != nil {
			return provenanceErr
		}
		projected := localEntryChatEntryForStep(entry, stepID)
		projected.CommittedProvenance = &provenance
		if entry.AfterToolCallID != nil {
			callID := *entry.AfterToolCallID
			if callID == "" {
				return errors.New("session local entry record: after-tool call identity is empty")
			}
			if !s.turn.ownsCall(callID) {
				return fmt.Errorf(
					"session local entry record: after-tool call identity is outside the buffered assistant turn (call_id=%q)",
					callID,
				)
			}
			s.turn.feedback = append(s.turn.feedback, toolFeedback{callID: callID, entry: *projected})
			return nil
		}
		s.closeTurn()
		s.appendEntry(*projected)
	case session.ReviewerFeedbackRecord:
		s.closeTurn()
		exactStepID, stepErr := requireStepID(stepID, "restore Reviewer feedback")
		if stepErr != nil {
			return stepErr
		}
		provenance, provenanceErr := transcriptProvenanceFromRecord(record)
		if provenanceErr != nil {
			return provenanceErr
		}
		s.appendEntry(reviewerFeedbackChatEntryFromSessionRecord(payload, exactStepID, &provenance))
	case session.ReviewerErrorRecord:
		s.closeTurn()
		exactStepID, stepErr := requireStepID(stepID, "restore Reviewer error")
		if stepErr != nil {
			return stepErr
		}
		provenance, provenanceErr := transcriptProvenanceFromRecord(record)
		if provenanceErr != nil {
			return provenanceErr
		}
		s.appendEntry(reviewerErrorChatEntryFromSessionRecord(payload, exactStepID, &provenance))
	case session.CacheWarningRecord:
		s.closeTurn()
		warning := cacheWarningFromSessionRecord(payload)
		provenance, provenanceErr := transcriptProvenanceFromRecord(record)
		if provenanceErr != nil {
			return provenanceErr
		}
		s.appendEntry(ChatEntry{
			StepID:              cloneOptionalStepID(stepID),
			Visibility:          cacheWarningEntryVisibility(s.cacheWarningMode),
			Role:                cacheWarningTranscriptRole,
			Text:                transcript.CacheWarningText(warning),
			CacheWarning:        copyCacheWarning(&warning),
			CommittedProvenance: &provenance,
		})
	case session.HistoryReplacementRecord:
		s.closeTurn()
		replacement, err := historyReplacementPayloadFromSessionRecord(payload)
		if err != nil {
			return fmt.Errorf("restore session history replacement record: %w", err)
		}
		replacement.Items = llm.PrepareResponsesInputItems(replacement.Items)
		s.pendingInstructions = nil
		if replacement.Output != nil {
			s.pendingInstructions = replacement.Output.preservedInstructions
		}
		entries, err := committedCompactionEntries(record, transcriptEntriesFromHistoryReplacement(replacement))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			s.appendEntry(entry)
		}
		s.lastCommittedAssistantFinalAnswer = textutil.Pointer(replacement.LastCommittedAssistantFinalAnswer)
	case session.GenerationContextRecord:
		s.closeTurn()
		projection, err := projectGenerationContext(record, payload, s.pendingInstructions)
		if err != nil {
			return err
		}
		s.pendingInstructions = nil
		for _, entry := range projection.entries {
			s.appendEntry(entry)
		}
	}
	return nil
}

func (s *streamingTranscriptScan) applyReconstructedMessage(msg llm.Message, provenance *TranscriptCommittedRowProvenance, stepID *string) {
	if msg.Role == llm.RoleAssistant && len(msg.ToolCalls) > 0 {
		s.closeTurn()
		s.turn.assistant = &bufferedMessage{message: msg, provenance: provenance, stepID: stepID}
		return
	}
	toolCallID, _ := textutil.OptionalValue(msg.ToolCallID)
	if msg.Role == llm.RoleTool && s.turn.ownsCall(toolCallID) {
		s.turn.materialized = append(s.turn.materialized, bufferedMessage{message: msg, provenance: provenance, stepID: stepID})
		return
	}
	s.closeTurn()
	s.applyMessage(msg, provenance, stepID)
	if msg.Role == llm.RoleTool {
		delete(s.results, toolCallID)
	}
}

func (turn *turnBuffer) ownsCall(callID runtimeids.ToolCallID) bool {
	if turn.assistant == nil || callID == "" {
		return false
	}
	for _, call := range turn.assistant.message.ToolCalls {
		if call.ID == callID {
			return true
		}
	}
	return false
}

func (s *streamingTranscriptScan) applyMessage(msg llm.Message, provenance *TranscriptCommittedRowProvenance, stepID *string) {
	entries := visibleChatEntriesFromMessage(msg, s.results)
	for index := range entries {
		entry := &entries[index]
		if strings.TrimSpace(entry.Role) == "user" && provenance != nil && provenance.EventSequence > 0 {
			targetID := rollbacktarget.EncodeUserMessageSeq(provenance.EventSequence)
			entry.RollbackTargetID = &targetID
		}
		entry.StepID = cloneOptionalStepID(stepID)
		entry.CommittedProvenance = cloneTranscriptCommittedRowProvenance(provenance)
		if entry.ToolCallID != "" && msg.NativeResponse == nil {
			if owner := s.results[entry.ToolCallID].provenance; owner != nil {
				entry.CommittedProvenance = cloneTranscriptCommittedRowProvenance(owner)
			}
		}
	}
	sort.SliceStable(entries, func(left, right int) bool {
		return transcriptCommittedProvenanceBefore(
			entries[left].CommittedProvenance,
			entries[right].CommittedProvenance,
		)
	})
	for _, entry := range entries {
		s.appendEntry(entry)
	}
	s.lastCommittedAssistantFinalAnswer = applyLastCommittedAssistantFinalAnswer(s.lastCommittedAssistantFinalAnswer, msg)
}

func (s *streamingTranscriptScan) appendEntry(entry ChatEntry) {
	entry.Visibility = normalizeRuntimeEntryVisibility(entry.Visibility)
	s.pageEntries = append(s.pageEntries, clonePersistedChatEntry(entry))
}

func (s *streamingTranscriptScan) closeTurn() {
	if s.turn.assistant == nil {
		return
	}
	assistant := s.turn.assistant
	native := assistant.message.NativeResponse != nil
	outputs := s.turn.materialized
	for index := range outputs {
		output := &outputs[index]
		id := *output.message.ToolCallID
		result := s.results[id]
		if result.provenance != nil {
			output.provenance = result.provenance
		}
		if native {
			resolved := resolvedToolResultForMessage(output.message, s.results)
			result.result = &resolved
		} else {
			result.materialized = true
		}
		s.results[id] = result
	}
	sort.SliceStable(outputs, func(left, right int) bool {
		return transcriptCommittedProvenanceBefore(outputs[left].provenance, outputs[right].provenance)
	})
	for _, call := range assistant.message.ToolCalls {
		result := s.results[call.ID]
		result.callPresentation = transcriptCallMeta(call, callArgumentsOriginal)
		s.results[call.ID] = result
	}
	s.applyMessage(
		assistant.message,
		assistant.provenance,
		assistant.stepID,
	)
	for _, feedback := range s.turn.feedback {
		if !s.results[feedback.callID].materialized {
			s.appendEntry(feedback.entry)
		}
	}
	for _, output := range outputs {
		if !native {
			s.applyMessage(output.message, output.provenance, output.stepID)
		}
		for _, feedback := range s.turn.feedback {
			if feedback.callID == *output.message.ToolCallID {
				s.appendEntry(feedback.entry)
			}
		}
	}
	for _, call := range assistant.message.ToolCalls {
		result := s.results[call.ID]
		if result.result != nil ||
			result.materialized ||
			result.callPresentation == nil ||
			(result.callPresentation.ShellInput == nil && result.callPresentation.ShellSessionID == nil) {
			delete(s.results, call.ID)
		}
	}
	s.turn = turnBuffer{}
}

func (s *streamingTranscriptScan) PageSnapshot() ChatSnapshot {
	if s == nil {
		return ChatSnapshot{}
	}
	s.closeTurn()
	return ChatSnapshot{Entries: clonePersistedChatEntries(s.pageEntries)}
}

func (s *streamingTranscriptScan) LastCommittedAssistantFinalAnswer() *string {
	if s == nil {
		return nil
	}
	s.closeTurn()
	return textutil.Pointer(s.lastCommittedAssistantFinalAnswer)
}

// reconstructPersistedMessages round-trips a persisted message through the same
// item encode/decode the chat projection uses, so streamed transcript entries
// are byte-identical to the historical chatStore-driven projection.
func reconstructPersistedMessages(msg llm.Message) []llm.Message {
	if msg.NativeResponse != nil {
		return []llm.Message{msg}
	}
	out := make([]llm.Message, 0, 1)
	walker := newResponseItemMessageWalker(func(m llm.Message) {
		out = append(out, m)
	})
	for _, item := range llm.ItemsFromMessages([]llm.Message{msg}) {
		walker.Apply(item)
	}
	walker.Flush()
	return out
}
