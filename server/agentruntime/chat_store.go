package runtime

import (
	"cmp"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
)

type ChatEntry struct {
	StepID                 *string
	Visibility             transcript.EntryVisibility
	RollbackTargetID       *string
	Role                   string
	Text                   string
	DurationMs             *int64
	CondensedText          string
	Phase                  llm.MessagePhase
	MessageType            llm.MessageType
	CompactionNumber       *int
	SourcePath             string
	WorktreeContext        *session.WorktreeContext
	CompactLabel           string
	ToolResultSummary      string
	ViewedImageKind        *transcript.ViewedImageKind
	ToolCallID             runtimeids.ToolCallID
	QuestionAnswer         *tools.AskQuestionAnswer
	AnsweredBySessionID    *runtimeids.SessionID
	WebSearch              *transcript.WebSearchDetail
	NoticeID               string
	BackgroundActivityID   string
	BackgroundProcessID    string
	BackgroundExitCode     *int
	CacheWarning           *transcript.CacheWarning
	ToolOutputRepair       *transcript.ToolOutputRepairNotice
	ProviderModelMismatch  *transcript.ProviderModelMismatchNotice
	ReasoningOmission      *transcript.ReasoningOmissionNotice
	ConnectionFallback     *config.ConnectionReplacement
	ConnectionsUnavailable *transcript.ConnectionsUnavailableNotice
	ThinkingEffort         *string
	ToolCall               *transcript.ToolCallMeta
	CommittedProvenance    *TranscriptCommittedRowProvenance
	ReviewerFeedback       *ReviewerFeedbackChatEntry
	ReviewerError          *ReviewerErrorChatEntry
}

type ReviewerFeedbackChatEntry struct {
	ID          runtimeids.ReviewerFeedbackID
	Suggestions []string
}

type ReviewerErrorChatEntry struct {
	ID     runtimeids.ReviewerErrorID
	Detail string
}

type ChatSnapshot struct {
	Entries        []ChatEntry
	Streaming      []AssistantStreamSnapshot
	StreamingError string
}

type AssistantStreamMetadata struct {
	OutputIndex             *int64
	StepID                  string
	BaseRevision            int64
	BaseCommittedEntryCount int
}

type AssistantStreamSnapshot struct {
	SourceState AssistantSourceState
	Text        string
	Metadata    AssistantStreamMetadata
	StreamID    uuid.UUID
	Phase       llm.MessagePhase
}

// A live builder stays at a stable address as more output indices arrive.
// Its strings are immutable snapshots, even while the next delta is appended.
type assistantStream struct {
	metadata AssistantStreamMetadata
	id       uuid.UUID
	phase    llm.MessagePhase
	state    AssistantSourceState
	text     strings.Builder
}

func (s *assistantStream) snapshot() AssistantStreamSnapshot {
	return AssistantStreamSnapshot{
		Metadata: *cloneAssistantStreamMetadata(&s.metadata), StreamID: s.id,
		Phase: s.phase, SourceState: s.state, Text: s.text.String(),
	}
}

type storedToolCompletion struct {
	tools.Result
	ProviderItems []llm.ResponseItem `json:"provider_items,omitempty"`
}

// A completion can arrive before its assistant message during replay. Once
// both exist, the transcript counts a result until a tool message supplies it.
type workingToolCall struct {
	stepID       *string
	assistant    bool
	materialized bool
	completion   *storedToolCompletion
}

func (c *workingToolCall) synthesized() bool {
	return c.assistant && c.completion != nil && !c.materialized
}

func (s *chatStore) toolCallLocked(id runtimeids.ToolCallID) *workingToolCall {
	call := s.calls[id]
	if call == nil {
		call = &workingToolCall{}
		s.calls[id] = call
	}
	return call
}

type chatStore struct {
	mu sync.RWMutex

	// A checkpoint and its tail are append-only within one working set.
	// Replacing either invalidates all previously verified input positions.
	providerItems []llm.ResponseItem
	compact       *compactionCheckpoint
	workingSet    uint64

	calls                             map[runtimeids.ToolCallID]*workingToolCall
	streaming                         []*assistantStream
	streamingError                    string
	cwd                               string
	lastCommittedAssistantFinalAnswer *string
	transcriptEntryCount              int

	// Source items are append-only until a new working set or estimator is installed.
	estimatedSourceItems       int
	estimatedSourceTokens      int
	providerTokenEstimate      int
	providerTokenEstimateDirty bool
	tokenEstimator             llm.TokenEstimator
}

type assistantStreamingAppend struct {
	stream     *AssistantStreamSnapshot
	superseded []AssistantStreamSnapshot
}

type compactionCheckpoint struct {
	Items []llm.ResponseItem
}

func (s *chatStore) idleResumeEvidence() (hasConversation, unansweredReminder bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, item := range s.providerItems {
		if item.Type != llm.ResponseItemTypeConfigurationUpdate {
			hasConversation = true
			break
		}
	}
	for index := len(s.providerItems) - 1; index >= 0; index-- {
		item := s.providerItems[index]
		if item.Role != nil && *item.Role == llm.RoleAssistant ||
			item.Type == llm.ResponseItemTypeReasoning || isToolCallItem(item.Type) ||
			item.Type == llm.ResponseItemTypeOther {
			break
		}
		if item.MessageType != nil && *item.MessageType == llm.MessageTypeIdleResumeReminder {
			unansweredReminder = true
			break
		}
	}
	return hasConversation, unansweredReminder
}

func newChatStore() *chatStore {
	cwd, _ := os.Getwd()
	return newChatStoreWithCWD(cwd)
}

func newChatStoreWithCWD(cwd string) *chatStore {
	return &chatStore{
		calls:                      make(map[runtimeids.ToolCallID]*workingToolCall, 16),
		cwd:                        strings.TrimSpace(cwd),
		providerTokenEstimateDirty: true,
		tokenEstimator:             llm.DefaultTokenEstimator{},
	}
}

func (s *chatStore) ValidateMessage(stepID *string, msg llm.Message) error {
	var err error
	msg, err = normalizeMessageForTranscriptChecked(msg, s.cwd)
	if err != nil {
		return fmt.Errorf("normalize message transcript presentation: %w", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.validateMessageLocked(stepID, msg)
}

func (s *chatStore) AppendMessage(stepID *string, msg llm.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	msg, err = normalizeMessageForTranscriptChecked(msg, s.cwd)
	if err != nil {
		return fmt.Errorf("normalize message transcript presentation: %w", err)
	}
	if err := s.validateMessageLocked(stepID, msg); err != nil {
		return err
	}
	providerItems := llm.ItemsFromMessages([]llm.Message{msg})
	if msg.Role == llm.RoleTool && msg.ToolCallID != nil {
		if call := s.calls[*msg.ToolCallID]; call != nil && call.completion != nil && call.completion.ProviderItemOnly {
			providerItems = nil
		}
	}
	s.providerItems = append(s.providerItems, providerItems...)
	s.applyMessageStatsLocked(stepID, msg)
	s.providerTokenEstimateDirty = true
	return nil
}
func (s *chatStore) replaceHistory(stepID string, items []llm.ResponseItem) {
	s.ReplaceHistoryAtCommittedEntryStart(
		textutil.OptionalExactString(stepID),
		items,
		nil,
		transcriptEntriesFromHistoryReplacement(historyReplacementPayload{Items: items}),
	)
}

func (s *chatStore) ReplaceHistoryAtCommittedEntryStart(
	stepID *string,
	items []llm.ResponseItem,
	committedEntryStart *int,
	projectedEntries []ChatEntry,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	preparedItems := llm.PrepareResponsesInputItems(items)
	s.rebaseCallsLocked(stepID, preparedItems)
	s.installWorkingSetLocked(&compactionCheckpoint{Items: preparedItems}, committedEntryStart, projectedEntries)
}

func (s *chatStore) BeginGeneration(_ *string, committedEntryStart int, entries []ChatEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.calls)
	s.installWorkingSetLocked(nil, &committedEntryStart, entries)
}

func (s *chatStore) prepareGeneration(items []llm.ResponseItem, entries []ChatEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.compact = &compactionCheckpoint{Items: llm.PrepareResponsesInputItems(items)}
	s.workingSet++
	s.transcriptEntryCount += len(entries)
	s.resetTokenEstimateLocked()
}

func (s *chatStore) installWorkingSetLocked(checkpoint *compactionCheckpoint, committedEntryStart *int, projectedEntries []ChatEntry) {
	if committedEntryStart != nil && *committedEntryStart > s.transcriptEntryCount {
		s.transcriptEntryCount = *committedEntryStart
	}
	// Provider/model history switches to the compacted checkpoint while the
	// transcript receives its typed projection at the same committed boundary.
	s.transcriptEntryCount += len(projectedEntries)
	s.compact = checkpoint
	s.providerItems = nil
	s.workingSet++
	s.resetTokenEstimateLocked()
}

func (s *chatStore) resetTokenEstimateLocked() {
	s.estimatedSourceItems = 0
	s.estimatedSourceTokens = 0
	s.providerTokenEstimateDirty = true
}

func (s *chatStore) EstimatedProviderTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.providerTokenEstimateDirty {
		return s.providerTokenEstimate
	}
	source := s.providerItemsSourceLocked()
	skip := s.estimatedSourceItems
	for _, part := range source {
		start := min(skip, len(part))
		s.estimatedSourceTokens += llm.EstimateItemsTokens(s.tokenEstimator, part[start:])
		skip -= start
	}
	s.estimatedSourceItems = source.len()
	// A recorded completion may be updated or replaced by its tool message.
	// Never fold these temporary outputs into the append-only total.
	total := s.estimatedSourceTokens
	s.visitPendingOutputsLocked(source, func(_ int, outputs []llm.ResponseItem) {
		total += llm.EstimateItemsTokens(s.tokenEstimator, outputs)
	})
	if total < 0 {
		total = 0
	}
	s.providerTokenEstimate = total
	s.providerTokenEstimateDirty = false
	return total
}

func (s *chatStore) bindTokenEstimator(estimator llm.TokenEstimator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenEstimator = estimator
	s.resetTokenEstimateLocked()
}

func (s *chatStore) SnapshotItems() []llm.ResponseItem {
	items, _ := s.SnapshotRequestItems()
	return items
}

func (s *chatStore) SnapshotRequestItems() ([]llm.ResponseItem, *int) {
	source, boundary := s.requestItemsSource()
	if source.len() == 0 {
		return []llm.ResponseItem{}, boundary
	}
	return llm.CloneResponseItems(source[:]...), boundary
}

func (s *chatStore) AppendConfigurationItem(item llm.ResponseItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.providerItems = append(s.providerItems, llm.CloneResponseItems([]llm.ResponseItem{item})...)
	s.transcriptEntryCount++
	s.providerTokenEstimateDirty = true
}

func (s *chatStore) toolCallSnapshot(callID runtimeids.ToolCallID) (llm.ToolCall, bool) {
	if callID == "" {
		return llm.ToolCall{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if call, ok := toolCallSnapshotFromItems(s.providerItems, callID); ok {
		return call, true
	}
	if s.compact != nil {
		return toolCallSnapshotFromItems(s.compact.Items, callID)
	}
	return llm.ToolCall{}, false
}

func toolCallSnapshotFromItems(items []llm.ResponseItem, callID runtimeids.ToolCallID) (llm.ToolCall, bool) {
	for index := len(items) - 1; index >= 0; index-- {
		item := items[index]
		if !isToolCallItem(item.Type) {
			continue
		}
		itemCallID, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		if !present {
			continue
		}
		if runtimeids.ToolCallID(itemCallID) != callID {
			continue
		}
		name, _ := textutil.OptionalTrimmed(item.Name)
		call := llm.ToolCall{
			ID:           runtimeids.ToolCallID(itemCallID),
			Name:         name,
			Presentation: append(json.RawMessage(nil), item.ToolPresentation...),
		}
		if item.Type == llm.ResponseItemTypeCustomToolCall {
			call.Custom = true
			call.CustomInput = textutil.Pointer(item.CustomInput)
			if item.CustomInput != nil {
				call.Input = normalizeRuntimeToolInput(*item.CustomInput)
			}
		} else {
			call.Input = append(json.RawMessage(nil), item.Arguments...)
		}
		return call, true
	}
	return llm.ToolCall{}, false
}

func (s *chatStore) RestoreToolCompletionRecord(record session.ToolCompletionRecord) error {
	completion, err := storedToolCompletionFromSessionRecord(record)
	if err != nil {
		return fmt.Errorf("restore session tool completion record: %w", err)
	}
	s.RecordStoredToolCompletion(completion)
	return nil
}

func (s *chatStore) RecordStoredToolCompletion(completion storedToolCompletion) {
	if completion.CallID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	call := s.toolCallLocked(completion.CallID)
	counted := call.synthesized()
	completion.CompletedBackgroundSessionID = nil
	completion.Terminal = false
	completion.ModelWarnings = nil
	// A restored result may precede the call that determines its provider
	// shape. Own the bytes that will be used to build the pending output.
	if len(completion.ProviderItems) == 0 {
		completion.Output = slices.Clone(completion.Output)
	} else {
		completion.ProviderItems = llm.CloneResponseItems(completion.ProviderItems)
	}
	call.completion = &completion
	s.providerTokenEstimateDirty = true
	if !counted && call.synthesized() {
		s.transcriptEntryCount++
	}
}

func (s *chatStore) assistantStreamLocked(metadata *AssistantStreamMetadata) *assistantStream {
	for _, stream := range s.streaming {
		if textutil.EqualOptional(stream.metadata.OutputIndex, metadata.OutputIndex) {
			return stream
		}
	}
	stream := &assistantStream{metadata: *cloneAssistantStreamMetadata(metadata), id: uuid.New()}
	s.streaming = append(s.streaming, stream)
	return stream
}

func (s *chatStore) AppendStreamingDelta(stepID string, baseRevision int64, baseCommittedEntryCount int, delta llm.AssistantDelta) assistantStreamingAppend {
	if delta.Text == "" {
		return assistantStreamingAppend{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nextMetadata := newAssistantStreamMetadata(stepID, baseRevision, baseCommittedEntryCount)
	nextMetadata.OutputIndex = delta.OutputIndex
	var superseded []AssistantStreamSnapshot
	if len(s.streaming) > 0 && assistantStreamingSegmentChanged(&s.streaming[0].metadata, nextMetadata) {
		superseded = s.streamingSnapshotLocked()
		s.streaming = nil
	}
	stream := s.assistantStreamLocked(nextMetadata)
	if delta.OutputIndex == nil && stream.phase != "" && delta.Phase != "" && stream.phase != delta.Phase {
		superseded = append(superseded, stream.snapshot())
		*stream = assistantStream{metadata: *nextMetadata, id: uuid.New()}
	}
	stream.text.WriteString(delta.Text)
	if delta.Phase != "" {
		stream.phase = delta.Phase
	}
	result := stream.snapshot()
	return assistantStreamingAppend{stream: &result, superseded: superseded}
}

func (s *chatStore) StreamingSnapshot() ([]AssistantStreamSnapshot, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.streamingSnapshotLocked(), s.streamingError
}

func (s *chatStore) completeStreamingSource(stepID string, revision int64, committedCount int, source llm.AssistantSource) (*AssistantStreamSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	metadata := newAssistantStreamMetadata(stepID, revision, committedCount)
	metadata.OutputIndex = &source.OutputIndex
	stream := s.assistantStreamLocked(metadata)
	if stream.state != AssistantSourceStreaming || !strings.HasPrefix(source.Text, stream.text.String()) {
		return nil, fmt.Errorf("assistant source completion conflicts with unfinished source at output %d", source.OutputIndex)
	}
	stream.text.WriteString(source.Text[stream.text.Len():])
	stream.phase, stream.state = source.Phase, AssistantSourceComplete
	result := stream.snapshot()
	return &result, nil
}

func (s *chatStore) ClearStreamingAssistantState() []AssistantStreamSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	streams := s.streamingSnapshotLocked()
	s.streaming = nil
	s.streamingError = ""
	return streams
}

func (s *chatStore) SetStreamingError(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streamingError = strings.TrimSpace(text)
}

func (s *chatStore) ClearStreamingError() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streamingError = ""
}

func newAssistantStreamMetadata(stepID string, baseRevision int64, baseCommittedEntryCount int) *AssistantStreamMetadata {
	stepID = strings.TrimSpace(stepID)
	if stepID == "" {
		return nil
	}
	if baseRevision < 0 || baseCommittedEntryCount < 0 {
		return nil
	}
	return &AssistantStreamMetadata{
		StepID:                  stepID,
		BaseRevision:            baseRevision,
		BaseCommittedEntryCount: baseCommittedEntryCount,
	}
}

func assistantStreamingSegmentChanged(current *AssistantStreamMetadata, next *AssistantStreamMetadata) bool {
	if current == nil || next == nil {
		return current != next
	}
	return current.StepID != next.StepID ||
		current.BaseRevision != next.BaseRevision ||
		current.BaseCommittedEntryCount != next.BaseCommittedEntryCount
}

func (s *chatStore) streamingSnapshotLocked() []AssistantStreamSnapshot {
	if len(s.streaming) == 0 {
		return nil
	}
	streams := make([]AssistantStreamSnapshot, len(s.streaming))
	for i, stream := range s.streaming {
		streams[i] = stream.snapshot()
	}
	slices.SortStableFunc(streams, func(a, b AssistantStreamSnapshot) int {
		if a.Metadata.OutputIndex == nil || b.Metadata.OutputIndex == nil {
			return 0
		}
		return cmp.Compare(*a.Metadata.OutputIndex, *b.Metadata.OutputIndex)
	})
	return streams
}

func cloneAssistantStreamMetadata(metadata *AssistantStreamMetadata) *AssistantStreamMetadata {
	if metadata == nil {
		return nil
	}
	copyMetadata := *metadata
	copyMetadata.OutputIndex = textutil.Pointer(metadata.OutputIndex)
	return &copyMetadata
}

func cloneTranscriptStreamID(streamID *uuid.UUID) *uuid.UUID {
	if streamID == nil {
		return nil
	}
	copied := *streamID
	return &copied
}

func (s *chatStore) CountLocalEntry(entry ChatEntry) {
	if strings.TrimSpace(entry.Text) == "" && entry.CacheWarning == nil && entry.ToolOutputRepair == nil && entry.ProviderModelMismatch == nil && entry.ReasoningOmission == nil && entry.ConnectionFallback == nil && entry.ConnectionsUnavailable == nil && entry.ReviewerFeedback == nil && entry.ReviewerError == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transcriptEntryCount++
}

func (s *chatStore) CommittedEntryCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.transcriptEntryCount
}

func (s *chatStore) LastCommittedAssistantFinalAnswer() *string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return textutil.Pointer(s.lastCommittedAssistantFinalAnswer)
}

func (s *chatStore) SeedLastCommittedAssistantFinalAnswerIfAbsent(answer *string) {
	if answer == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastCommittedAssistantFinalAnswer == nil {
		s.lastCommittedAssistantFinalAnswer = textutil.Pointer(answer)
	}
}

func (s *chatStore) SnapshotMessages() []llm.Message {
	return llm.MessagesFromItems(s.SnapshotItems())
}

// Store-owned items are immutable. Writers append or replace whole slices.
// The clipped view permits appending request-only items, but callers must
// clone before modifying any element or passing ownership to a client.
func (s *chatStore) requestItemsView() ([]llm.ResponseItem, *int) {
	source, boundary := s.requestItemsSource()
	return slices.Clip(source.joined()), boundary
}

// Keep the checkpoint separate from the live tail until dispatch. Only a
// pending completion inserted into the sequence needs an intermediate slice.
func (s *chatStore) requestItemsSource() (providerItemSource, *int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	source := s.providerItemsSourceLocked()
	var replacementEnd *int
	if s.compact != nil {
		replacementEnd = textutil.Value(len(s.compact.Items))
	}
	var projected []llm.ResponseItem
	from := 0
	s.visitPendingOutputsLocked(source, func(before int, outputs []llm.ResponseItem) {
		if projected == nil {
			projected = make([]llm.ResponseItem, 0, source.len()+len(outputs))
		}
		projected = source.appendRange(projected, from, before)
		projected = append(projected, outputs...)
		from = before
		// At the boundary the active tail is visited before pending outputs
		// flush. With no active tail the final flush belongs to the checkpoint.
		if s.compact != nil && (before < len(s.compact.Items) || len(s.providerItems) == 0) {
			*replacementEnd += len(outputs)
		}
	})
	if projected != nil {
		source = providerItemSource{nil, source.appendRange(projected, from, source.len())}
	}
	return providerItemSource{slices.Clip(source[0]), slices.Clip(source[1])}, replacementEnd
}

// Visit each group immediately before its insertion point. The slices are
// borrowed for the duration of the callback under the store lock.
func (s *chatStore) visitPendingOutputsLocked(source providerItemSource, visit func(int, []llm.ResponseItem)) {
	if len(s.calls) == 0 {
		return
	}
	materializedToolResults := source.materializedToolCalls()
	var pendingOutputs []llm.ResponseItem
	inFunctionOutputRun := false
	flushPendingOutputs := func(before int) {
		if len(pendingOutputs) > 0 {
			visit(before, pendingOutputs)
			pendingOutputs = pendingOutputs[:0]
		}
	}
	for index, item := range source.all {
		if !isToolOutputItem(item.Type) {
			if inFunctionOutputRun {
				flushPendingOutputs(index)
				inFunctionOutputRun = false
			} else if !isToolCallItem(item.Type) {
				flushPendingOutputs(index)
			}
		}
		if !isToolCallItem(item.Type) {
			if isToolOutputItem(item.Type) {
				inFunctionOutputRun = true
			}
			continue
		}
		callID, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		if !present {
			continue
		}
		if _, ok := materializedToolResults[runtimeids.ToolCallID(callID)]; ok {
			continue
		}
		call := s.calls[runtimeids.ToolCallID(callID)]
		if call == nil || call.completion == nil {
			continue
		}
		completion := call.completion
		providerItems := completion.ProviderItems
		if len(providerItems) > 0 {
			pendingOutputs = append(pendingOutputs, providerItems...)
			continue
		}
		itemName, _ := textutil.OptionalTrimmed(item.Name)
		completionName := strings.TrimSpace(string(completion.Name))
		if completionName == "" {
			completionName = itemName
		}
		pendingOutputs = append(pendingOutputs, llm.PrepareResponsesInputItems([]llm.ResponseItem{{
			Type:   llm.ToolOutputItemType(item.Type == llm.ResponseItemTypeCustomToolCall),
			CallID: textutil.Value(callID),
			Name:   textutil.OptionalExactString(completionName),
			Output: completion.Output,
		}})...)
	}
	flushPendingOutputs(source.len())
}

// danglingToolCalls reports tool calls in the current provider-bound item
// sequence that have no accompanying output (neither a materialized tool message
// nor a recorded completion). These are exactly the calls a provider rejects
// with HTTP 400 because every tool call must be followed by its output.
func (s *chatStore) danglingToolCalls() []danglingToolCall {
	s.mu.RLock()
	defer s.mu.RUnlock()
	source := s.providerItemsSourceLocked()
	materialized := source.materializedToolCalls()
	seen := make(map[runtimeids.ToolCallID]struct{})
	out := make([]danglingToolCall, 0)
	for _, item := range source.all {
		if !isToolCallItem(item.Type) {
			continue
		}
		callID, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		if !present {
			continue
		}
		if _, ok := seen[runtimeids.ToolCallID(callID)]; ok {
			continue
		}
		if _, ok := materialized[runtimeids.ToolCallID(callID)]; ok {
			continue
		}
		var ownedStepID *string
		if call := s.calls[runtimeids.ToolCallID(callID)]; call != nil {
			if call.completion != nil {
				continue
			}
			ownedStepID = textutil.Pointer(call.stepID)
		}
		name, _ := textutil.OptionalTrimmed(item.Name)
		seen[runtimeids.ToolCallID(callID)] = struct{}{}
		out = append(out, danglingToolCall{callID: runtimeids.ToolCallID(callID), name: name, stepID: ownedStepID})
	}
	return out
}

func isToolCallItem(itemType llm.ResponseItemType) bool {
	return itemType == llm.ResponseItemTypeFunctionCall || itemType == llm.ResponseItemTypeCustomToolCall
}

func isToolOutputItem(itemType llm.ResponseItemType) bool {
	return itemType == llm.ResponseItemTypeFunctionCallOutput || itemType == llm.ResponseItemTypeCustomToolOutput
}

// A checkpoint and its active tail form one read-only sequence. Scans can
// cross the boundary without copying the entire checkpoint.
type providerItemSource [2][]llm.ResponseItem

// Context slots are messages. Pending tool completions contain only outputs
// and linked provider items, so a lookup can read the two immutable segments
// without materializing pending outputs or copying their payloads.
func (s *chatStore) metaContextSource() providerItemSource {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.providerItemsSourceLocked()
}

func (s *chatStore) providerItemsSourceLocked() providerItemSource {
	var checkpoint []llm.ResponseItem
	if s.compact != nil {
		checkpoint = s.compact.Items
	}
	return providerItemSource{checkpoint, s.providerItems}
}

func (source providerItemSource) len() int {
	return len(source[0]) + len(source[1])
}

func (source providerItemSource) all(yield func(int, *llm.ResponseItem) bool) {
	offset := 0
	for _, part := range source {
		for i := range part {
			if !yield(offset+i, &part[i]) {
				return
			}
		}
		offset += len(part)
	}
}

func (source providerItemSource) backward(yield func(int, *llm.ResponseItem) bool) {
	offset := source.len()
	for part := len(source) - 1; part >= 0; part-- {
		items := source[part]
		offset -= len(items)
		for i := len(items) - 1; i >= 0; i-- {
			if !yield(offset+i, &items[i]) {
				return
			}
		}
	}
}

func (source providerItemSource) joined() []llm.ResponseItem {
	if len(source[0]) == 0 {
		return source[1]
	}
	if len(source[1]) == 0 {
		return source[0]
	}
	return slices.Concat(source[0], source[1])
}

// Pending results can split either side of the checkpoint. Copy each
// source range directly to its final position in the request view.
func (source providerItemSource) appendRange(dst []llm.ResponseItem, start, end int) []llm.ResponseItem {
	boundary := len(source[0])
	if start < boundary {
		dst = append(dst, source[0][start:min(end, boundary)]...)
	}
	if end > boundary {
		dst = append(dst, source[1][max(0, start-boundary):end-boundary]...)
	}
	return dst
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (s *chatStore) validateMessageLocked(stepID *string, msg llm.Message) error {
	if msg.Role != llm.RoleAssistant || stepID == nil {
		return nil
	}
	exactStepID := strings.TrimSpace(*stepID)
	for _, call := range msg.ToolCalls {
		callID := call.ID
		if callID == "" {
			continue
		}
		if existing := s.calls[callID]; existing != nil && existing.stepID != nil && *existing.stepID != exactStepID {
			return fmt.Errorf(
				"assistant tool call %q changed step identity from %q to %q",
				callID,
				*existing.stepID,
				exactStepID,
			)
		}
	}
	return nil
}

func (s *chatStore) applyMessageStatsLocked(stepID *string, msg llm.Message) {
	s.applyLastCommittedAssistantFinalAnswerLocked(msg)
	delta := len(VisibleChatEntriesFromMessage(msg))
	switch msg.Role {
	case llm.RoleAssistant:
		for _, call := range msg.ToolCalls {
			callID := call.ID
			if callID == "" {
				continue
			}
			state := s.toolCallLocked(callID)
			if stepID != nil {
				state.stepID = textutil.Value(strings.TrimSpace(*stepID))
			}
			counted := state.synthesized()
			state.assistant = true
			if !counted && state.synthesized() {
				delta++
			}
		}
	case llm.RoleTool:
		if callID, present := textutil.OptionalValue(msg.ToolCallID); present {
			state := s.toolCallLocked(callID)
			if state.synthesized() {
				delta--
			}
			state.materialized = true
		}
	}
	s.transcriptEntryCount += delta
	if s.transcriptEntryCount < 0 {
		s.transcriptEntryCount = 0
	}
}

func (s *chatStore) rebaseCallsLocked(stepID *string, items []llm.ResponseItem) {
	retained := make(map[runtimeids.ToolCallID]*workingToolCall)
	for _, item := range items {
		if !isToolCallItem(item.Type) {
			continue
		}
		callID, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		if !present {
			continue
		}
		// Replacement items are born at the compaction boundary, which is also
		// the only ownership fact available when the active segment is restored.
		// Rebase live ownership to the same Step so restart cannot change it.
		id := runtimeids.ToolCallID(callID)
		call := s.toolCallLocked(id)
		if stepID != nil {
			call.stepID = textutil.Value(strings.TrimSpace(*stepID))
		}
		retained[id] = call
	}
	s.calls = retained
}

func (s *chatStore) applyLastCommittedAssistantFinalAnswerLocked(msg llm.Message) {
	s.lastCommittedAssistantFinalAnswer = applyLastCommittedAssistantFinalAnswer(s.lastCommittedAssistantFinalAnswer, msg)
}

func applyLastCommittedAssistantFinalAnswer(current *string, msg llm.Message) *string {
	if messagePreservesLastCommittedAssistantFinalAnswer(msg) {
		return textutil.Pointer(current)
	}
	if isBlankFinalAnswer(msg) {
		return nil
	}
	if msg.Role == llm.RoleAssistant &&
		msg.Phase != nil &&
		*msg.Phase == llm.MessagePhaseFinal &&
		msg.Content != nil &&
		strings.TrimSpace(*msg.Content) != "" {
		return textutil.Pointer(msg.Content)
	}
	return nil
}
