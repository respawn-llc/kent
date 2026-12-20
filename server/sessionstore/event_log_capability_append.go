package session

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"core/shared/transcriptmodel"
)

type recordAppendOutcome struct {
	records       []EventRecord
	committed     bool
	endByteCursor *int64
}

type EventRecordAppendInput struct {
	StepID              *string
	Payload             EventRecordPayload
	committedAtUnixMs   *transcript.CommittedAtUnixMs
	preserveCommittedAt bool
}

type recordMetadataTransition func(*Meta) (bool, error)

type EventRecordAppendResult struct {
	Record EventRecord
	CommitReceipt
	EndByteCursor *int64
}

type EventRecordBatchAppendResult struct {
	Records []EventRecord
	CommitReceipt
	EndByteCursor *int64
}

// TranscriptWriter is borrowed by the steering reducer for a single batch.
// Copies and bound method values share the same revocable lease.
type TranscriptWriter struct {
	lease *transcriptWriterLease
}

type transcriptWriterLease struct {
	mu  sync.Mutex
	log *MaterializedEventLog
}

func (c MaterializedEventLog) BorrowTranscriptWriter() TranscriptWriter {
	return TranscriptWriter{lease: &transcriptWriterLease{log: &c}}
}

func (w TranscriptWriter) Release() {
	w.lease.mu.Lock()
	defer w.lease.mu.Unlock()
	w.lease.log = nil
}

func (w TranscriptWriter) lockActiveLog() (*MaterializedEventLog, error) {
	if w.lease != nil {
		w.lease.mu.Lock()
		if log := w.lease.log; log != nil && log.store != nil {
			return log, nil
		}
		w.lease.mu.Unlock()
	}
	return nil, errors.New("transcript append requires an active writer")
}

func (w TranscriptWriter) appendInputs(inputs []EventRecordAppendInput, transition recordMetadataTransition) (recordAppendOutcome, error) {
	c, err := w.lockActiveLog()
	if err != nil {
		return recordAppendOutcome{}, err
	}
	defer w.lease.mu.Unlock()
	return c.appendRecordInputsAtomic(inputs, transition)
}

func (w TranscriptWriter) AppendModelInputRecords(stepID *string, payloads []EventRecordPayload, originalThinking *string) (EventRecordBatchAppendResult, error) {
	if err := ValidateOriginalThinkingEffort(originalThinking); err != nil {
		return EventRecordBatchAppendResult{}, err
	}
	if len(payloads) == 0 {
		c, err := w.lockActiveLog()
		if err != nil {
			return EventRecordBatchAppendResult{}, err
		}
		defer w.lease.mu.Unlock()
		if originalThinking != nil && c.store.Meta().OriginalThinkingEffort == nil {
			err := c.store.AdoptOriginalThinkingEffort(*originalThinking)
			return EventRecordBatchAppendResult{}, err
		}
		return EventRecordBatchAppendResult{}, nil
	}
	inputs := make([]EventRecordAppendInput, len(payloads))
	for i, payload := range payloads {
		inputs[i] = EventRecordAppendInput{StepID: stepID, Payload: payload}
	}
	outcome, err := w.appendInputs(inputs, func(meta *Meta) (bool, error) {
		if originalThinking != nil {
			adoptOriginalThinkingEffort(meta, *originalThinking)
		}
		return true, nil
	})
	return EventRecordBatchAppendResult{
		Records: outcome.records, CommitReceipt: CommitReceipt{Committed: outcome.committed}, EndByteCursor: outcome.endByteCursor,
	}, err
}

func (w TranscriptWriter) AppendRecord(
	stepID *string,
	payload EventRecordPayload,
) (EventRecord, CommitReceipt, error) {
	outcome, err := w.appendInputs([]EventRecordAppendInput{{
		StepID: stepID, Payload: payload,
	}}, nil)
	if len(outcome.records) != 1 {
		return EventRecord{}, CommitReceipt{Committed: outcome.committed}, errors.Join(
			err,
			fmt.Errorf(
				"typed event append produced %d records, want 1",
				len(outcome.records),
			),
		)
	}
	return outcome.records[0], CommitReceipt{Committed: outcome.committed}, err
}

func (w TranscriptWriter) AppendRecordsAtomic(
	stepID *string,
	payloads []EventRecordPayload,
) ([]EventRecord, CommitReceipt, error) {
	inputs := make([]EventRecordAppendInput, len(payloads))
	for index, payload := range payloads {
		inputs[index] = EventRecordAppendInput{StepID: stepID, Payload: payload}
	}
	return w.AppendRecordBatchAtomic(inputs)
}

func (w TranscriptWriter) AppendRecordBatchAtomic(inputs []EventRecordAppendInput) ([]EventRecord, CommitReceipt, error) {
	outcome, err := w.appendInputs(inputs, nil)
	return outcome.records, CommitReceipt{Committed: outcome.committed}, err
}

func (c MaterializedEventLog) appendReplayRecords(
	records []EventRecord,
) (recordAppendOutcome, error) {
	inputs, err := replayRecordInputs(records)
	if err != nil {
		return recordAppendOutcome{}, err
	}
	outcome, err := c.appendRecordInputsAtomic(inputs, nil)
	if err == nil && (outcome.endByteCursor == nil || *outcome.endByteCursor <= 0) {
		err = errors.New(
			"replayed typed records did not produce a positive event-log byte cursor",
		)
	}
	return outcome, err
}

func replayRecordInputs(records []EventRecord) ([]EventRecordAppendInput, error) {
	inputs := make([]EventRecordAppendInput, len(records))
	for index, record := range records {
		payload, err := record.Payload()
		if err != nil {
			return nil, fmt.Errorf(
				"read replay event record %d payload: %w",
				index,
				err,
			)
		}
		inputs[index] = EventRecordAppendInput{
			StepID:              record.StepID(),
			Payload:             payload,
			committedAtUnixMs:   record.CommittedAtUnixMs(),
			preserveCommittedAt: true,
		}
	}
	return inputs, nil
}

func (w TranscriptWriter) AppendHistoryReplacement(
	stepID *string,
	record HistoryReplacementRecord,
) (EventRecord, CommitReceipt, error) {
	outcome, err := w.appendInputs([]EventRecordAppendInput{{
		StepID: stepID, Payload: record,
	}}, func(meta *Meta) (bool, error) {
		*meta = ProjectSnapshotBoundary(*meta, SnapshotBoundaryCompaction)
		return true, nil
	})
	if len(outcome.records) != 1 {
		return EventRecord{}, CommitReceipt{Committed: outcome.committed}, errors.Join(
			err,
			fmt.Errorf(
				"history replacement append produced %d records, want 1",
				len(outcome.records),
			),
		)
	}
	return outcome.records[0], CommitReceipt{Committed: outcome.committed}, err
}

func (s *Store) AppendGeneratedRecoveredWarning(warning string) (CommitReceipt, error) {
	c, err := s.MaterializeEventLog()
	if err != nil {
		return CommitReceipt{}, err
	}
	outcome, err := c.appendRecordInputsAtomic([]EventRecordAppendInput{{
		Payload: LocalEntryRecord{Visibility: EntryVisibilityOngoing, Role: "warning", Text: &warning},
	}}, func(meta *Meta) (bool, error) {
		if meta.GeneratedRecoveredWarningIssued {
			return false, nil
		}
		meta.GeneratedRecoveredWarningIssued = true
		return true, nil
	})
	receipt := CommitReceipt{Committed: outcome.committed}
	if err != nil {
		return receipt, err
	}
	switch len(outcome.records) {
	case 0:
		return CommitReceipt{Committed: true}, nil
	case 1:
		return receipt, nil
	default:
		return receipt, fmt.Errorf(
			"generated recovered warning append produced %d records, want at most 1",
			len(outcome.records),
		)
	}
}

func (w TranscriptWriter) AppendRecordWithEndByteCursor(
	stepID *string,
	payload EventRecordPayload,
) (EventRecordAppendResult, error) {
	outcome, err := w.appendInputs([]EventRecordAppendInput{{
		StepID: stepID, Payload: payload,
	}}, nil)
	result := EventRecordAppendResult{
		CommitReceipt: CommitReceipt{Committed: outcome.committed},
		EndByteCursor: outcome.endByteCursor,
	}
	if len(outcome.records) == 1 {
		result.Record = outcome.records[0]
	} else {
		err = errors.Join(err, fmt.Errorf(
			"typed cursor append produced %d records, want 1",
			len(outcome.records),
		))
	}
	if err == nil && (result.EndByteCursor == nil || *result.EndByteCursor <= 0) {
		err = errors.New(
			"committed typed event append did not produce a positive event-log byte cursor",
		)
	}
	return result, err
}

func (c MaterializedEventLog) appendRecordInputsAtomic(
	inputs []EventRecordAppendInput,
	transition recordMetadataTransition,
) (outcome recordAppendOutcome, resultErr error) {
	if c.store == nil {
		return recordAppendOutcome{}, errors.New(
			"materialized event log owning Store is required",
		)
	}
	if len(inputs) == 0 {
		return recordAppendOutcome{}, nil
	}
	s := c.store
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	location := s.recordLocation()
	release, err := s.options.records.LockMutation(location)
	if err != nil {
		return recordAppendOutcome{}, err
	}
	defer joinRecordMutationRelease(&resultErr, release)
	currentMeta, err := resolvePersistedSessionMetaForDir(location.Dir, s.options)
	if err != nil {
		return recordAppendOutcome{}, err
	}
	s.mu.Lock()
	if err := s.requireMetadataPersistenceLocked(); err != nil {
		s.mu.Unlock()
		return recordAppendOutcome{}, err
	}
	log := s.materializedEventLog
	if c.log == nil || log != c.log {
		s.mu.Unlock()
		return recordAppendOutcome{}, errors.New(
			"event append requires materialized event-log capability",
		)
	}
	snapshot := log.snapshot
	if snapshot.Revision() != s.meta.LastSequence {
		s.mu.Unlock()
		return recordAppendOutcome{}, fmt.Errorf(
			"materialized event-log revision %d does not match metadata revision %d",
			snapshot.Revision(),
			s.meta.LastSequence,
		)
	}
	if currentMeta.LastSequence != snapshot.Revision() {
		s.mu.Unlock()
		return recordAppendOutcome{}, errors.New("Session transcript advanced through another writer")
	}
	appendNow := storeTimestamp(s.options)
	records, err := buildAppendRecords(inputs, snapshot.Version(), snapshot.Revision(), appendNow)
	if err != nil {
		s.mu.Unlock()
		return recordAppendOutcome{}, err
	}

	previousMeta := cloneMeta(s.meta)
	previousVersion := s.metadataVersion
	if err := s.advanceAppendedRecordMetadataLocked(records); err != nil {
		s.meta = previousMeta
		s.mu.Unlock()
		return recordAppendOutcome{records: records}, err
	}
	if transition != nil {
		applied, err := transition(&s.meta)
		if err != nil {
			s.meta = previousMeta
			s.mu.Unlock()
			return recordAppendOutcome{records: records}, err
		}
		if !applied {
			s.meta = previousMeta
			s.mu.Unlock()
			return recordAppendOutcome{}, nil
		}
	}
	postMeta := cloneMeta(s.meta)
	postMeta.LastSequence = records[len(records)-1].Seq()
	postMeta.UpdatedAt = appendNow
	candidate, err := snapshot.PrepareAppend(records)
	if err != nil {
		s.meta = previousMeta
		s.mu.Unlock()
		return recordAppendOutcome{records: records}, err
	}
	s.meta = postMeta
	observation, err := s.preparePersistenceObservationLocked()
	if err != nil {
		s.meta = previousMeta
		s.mu.Unlock()
		return recordAppendOutcome{records: records}, err
	}
	s.meta = previousMeta
	s.mu.Unlock()
	receipt, persistErr := s.observePersistenceReceipt(observation)
	if !receipt.Committed {
		s.mu.Lock()
		s.metadataVersion = previousVersion
		s.mu.Unlock()
		return recordAppendOutcome{records: records}, persistErr
	}
	s.mu.Lock()
	candidate.publish()
	log.snapshot = candidate.Snapshot
	s.meta = postMeta
	s.mu.Unlock()
	outcome = recordAppendOutcome{
		records:       records,
		committed:     true,
		endByteCursor: &candidate.EndOffset,
	}
	return outcome, persistErr
}

func buildAppendRecords(inputs []EventRecordAppendInput, version int, previousSequence int64, now time.Time) ([]EventRecord, error) {
	appendTimeUnixMs, err := transcript.NewCommittedAtUnixMs(now.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("store clock committed time: %w", err)
	}
	records := make([]EventRecord, len(inputs))
	for index, input := range inputs {
		payload, err := projectEventPayloadForVersion(version, input.Payload)
		if err != nil {
			return nil, fmt.Errorf("project event record %d for event-log v%d: %w", index, version, err)
		}
		committedAt := input.committedAtUnixMs
		if !input.preserveCommittedAt {
			eligible, err := eventPayloadEligibleForCommittedTime(payload)
			if err != nil {
				return nil, err
			}
			if eligible {
				committedAt = &appendTimeUnixMs
			}
		}
		records[index], err = newEventRecord(previousSequence+int64(index)+1, input.StepID, payload, committedAt)
		if err != nil {
			return nil, fmt.Errorf("build typed event record %d: %w", index, err)
		}
	}
	return records, nil
}

func (s *Store) advanceAppendedRecordMetadataLocked(records []EventRecord) error {
	if err := s.captureFirstPromptPreviewFromRecordsLocked(records); err != nil {
		return err
	}
	if err := s.advanceConversationFreshnessFromRecordsLocked(records); err != nil {
		return err
	}
	return advanceActiveWorkflowAssignmentFromRecords(&s.meta, records)
}

func projectEventPayloadForVersion(version int, payload EventRecordPayload) (EventRecordPayload, error) {
	switch version {
	case EventLogVersionV2:
		return payload, nil
	case EventLogVersionV1:
		completion, ok := payload.(ToolCompletionRecord)
		if !ok || completion.QuestionAnswer == nil {
			return payload, nil
		}
		completion.QuestionAnswer = nil
		return completion, nil
	default:
		return nil, fmt.Errorf("unsupported event log version %d", version)
	}
}

func advanceActiveWorkflowAssignmentFromRecords(meta *Meta, records []EventRecord) error {
	applyMessage := func(message MessageRecord) error {
		if message.MessageType == nil {
			return nil
		}
		switch *message.MessageType {
		case MessageTypeWorkflowMode:
			normalized, err := normalizeMessageRecord(message)
			if err != nil {
				return err
			}
			meta.ActiveWorkflowAssignment = &normalized
			meta.ActiveWorkflowAssignmentState = &ActiveWorkflowAssignmentState{}
		case MessageTypeWorkflowModeExit:
			meta.ActiveWorkflowAssignment = nil
			meta.ActiveWorkflowAssignmentState = &ActiveWorkflowAssignmentState{}
		}
		return nil
	}
	for _, record := range records {
		payload, err := record.Payload()
		if err != nil {
			return err
		}
		switch value := payload.(type) {
		case MessageRecord:
			if err := applyMessage(value); err != nil {
				return err
			}
		case GenerationContextRecord:
			for _, messages := range [][]MessageRecord{value.BeforeSummary, value.AfterSummary} {
				for _, message := range messages {
					if err := applyMessage(message); err != nil {
						return err
					}
				}
			}
		case HistoryReplacementRecord:
			meta.ActiveWorkflowAssignment = nil
			meta.ActiveWorkflowAssignmentState = &ActiveWorkflowAssignmentState{}
			for _, item := range value.Items {
				if item.Type != ProviderHistoryItemTypeMessage ||
					item.Role == nil ||
					*item.Role != MessageRoleDeveloper ||
					item.MessageType == nil {
					continue
				}
				if err := applyMessage(MessageRecord{
					Role:            *item.Role,
					MessageType:     item.MessageType,
					SourcePath:      item.SourcePath,
					WorktreeContext: item.WorktreeContext,
					Content:         item.Content,
					CompactContent:  item.CompactContent,
				}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Store) captureFirstPromptPreviewFromRecordsLocked(records []EventRecord) error {
	if s.meta.FirstPromptPreview != "" {
		return nil
	}
	for _, record := range records {
		payload, err := record.Payload()
		if err != nil {
			return err
		}
		message, ok := payload.(MessageRecord)
		if !ok || !hasVisibleUserMessageFields(
			message.Role,
			message.MessageType,
			message.Content,
		) {
			continue
		}
		s.captureFirstPromptPreviewLocked(*message.Content)
		if s.meta.FirstPromptPreview != "" {
			return nil
		}
	}
	return nil
}

func (s *Store) advanceConversationFreshnessFromRecordsLocked(records []EventRecord) error {
	if s.meta.ConversationEstablished {
		return nil
	}
	for _, record := range records {
		visible, err := hasVisibleUserMessageRecord(record)
		if err != nil {
			return err
		}
		kind, err := record.Kind()
		if err != nil {
			return err
		}
		if visible || IsContextBoundary(kind) {
			s.meta.ConversationEstablished = true
			return nil
		}
	}
	return nil
}
