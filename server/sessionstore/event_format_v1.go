package session

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/shared/config"
	"core/shared/invariant"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/transcriptmodel"
)

const (
	EventLogContract  = "kent.session.events"
	EventLogVersionV1 = 1
	EventLogVersionV2 = 2
	CacheDigestV1     = 1

	eventRecordDiscriminatorMaxBytes = 4096
)

type EventLogHeader struct {
	Contract string `json:"contract"`
	Version  int    `json:"version"`
}

func encodeEventLogHeaderV1() ([]byte, error) {
	return encodeEventLogHeader(EventLogVersionV1)
}

func encodeEventLogHeader(version int) ([]byte, error) {
	line, err := json.Marshal(EventLogHeader{
		Contract: EventLogContract,
		Version:  version,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal event log header: %w", err)
	}
	return line, nil
}

func decodeEventLogHeader(line []byte) (EventLogHeader, error) {
	if len(bytes.TrimSpace(line)) == 0 {
		return EventLogHeader{}, fmt.Errorf("event log header is required")
	}
	var header EventLogHeader
	if err := json.Unmarshal(line, &header); err != nil {
		return EventLogHeader{}, fmt.Errorf("decode event log header: %w", err)
	}
	if header.Contract != EventLogContract {
		return EventLogHeader{}, fmt.Errorf("unsupported event log contract %q", header.Contract)
	}
	if header.Version != EventLogVersionV1 && header.Version != EventLogVersionV2 {
		return EventLogHeader{}, fmt.Errorf("unsupported event log version %d", header.Version)
	}
	return header, nil
}

type EventKind string

const (
	EventKindMessage             EventKind = "message"
	EventKindToolCompletion      EventKind = "tool_completed"
	EventKindLocalEntry          EventKind = "local_entry"
	EventKindHistoryReplace      EventKind = "history_replaced"
	EventKindGenerationContext   EventKind = "generation_context"
	EventKindConfigurationUpdate EventKind = "configuration_updated"
	EventKindCacheRequest        EventKind = "cache_request_observed"
	EventKindCacheResponse       EventKind = "cache_response_observed"
	EventKindCacheWarning        EventKind = "cache_warning"
	EventKindReviewerFeedback    EventKind = "reviewer_feedback"
	EventKindReviewerError       EventKind = "reviewer_error"
)

type MessageRole string

const (
	MessageRoleSystem    MessageRole = "system"
	MessageRoleUser      MessageRole = "user"
	MessageRoleAssistant MessageRole = "assistant"
	MessageRoleTool      MessageRole = "tool"
	MessageRoleDeveloper MessageRole = "developer"
)

type EventRecordPayload interface {
	eventKind() EventKind
	validate() error
}

type EventRecord struct {
	seq               int64
	stepID            *string
	payload           EventRecordPayload
	committedAtUnixMs *transcript.CommittedAtUnixMs
}

func NewEventRecord(seq int64, stepID *string, payload EventRecordPayload) (EventRecord, error) {
	return newEventRecord(seq, stepID, payload, nil)
}

func newEventRecord(
	seq int64,
	stepID *string,
	payload EventRecordPayload,
	committedAtUnixMs *transcript.CommittedAtUnixMs,
) (EventRecord, error) {
	if seq <= 0 {
		return EventRecord{}, fmt.Errorf("event sequence must be positive: %d", seq)
	}
	normalizedStepID, err := normalizeOptionalEventIdentity("step identity", stepID)
	if err != nil {
		return EventRecord{}, err
	}
	if payload == nil {
		return EventRecord{}, fmt.Errorf("event payload is required")
	}
	switch typed := payload.(type) {
	case *ReviewerFeedbackRecord:
		if typed == nil {
			return EventRecord{}, fmt.Errorf("event payload is required")
		}
		copied := *typed
		copied.Suggestions = append([]string(nil), typed.Suggestions...)
		payload = copied
	case *ReviewerErrorRecord:
		if typed == nil {
			return EventRecord{}, fmt.Errorf("event payload is required")
		}
		copied := *typed
		payload = copied
	}
	switch payload.(type) {
	case ReviewerFeedbackRecord, ReviewerErrorRecord:
		if stepID == nil || strings.TrimSpace(*stepID) == "" {
			return EventRecord{}, fmt.Errorf("%s payload requires an enclosing step identity", payload.eventKind())
		}
		if _, err := runtimeids.ParseCanonicalUUIDv4(*stepID, "step identity"); err != nil {
			return EventRecord{}, fmt.Errorf("%s payload step identity: %w", payload.eventKind(), err)
		}
	}
	if err := payload.validate(); err != nil {
		return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), err)
	}
	if err := transcript.ValidateCommittedAtUnixMs(committedAtUnixMs); err != nil {
		return EventRecord{}, err
	}
	eligible, err := eventPayloadEligibleForCommittedTime(payload)
	if err != nil {
		return EventRecord{}, fmt.Errorf("evaluate committed time eligibility: %w", err)
	}
	if committedAtUnixMs != nil && !eligible {
		return EventRecord{}, fmt.Errorf(
			"committed time is not allowed for ineligible %s payload",
			payload.eventKind(),
		)
	}
	switch typed := payload.(type) {
	case MessageRecord:
		normalized, normalizeErr := normalizeMessageRecord(typed)
		if normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		payload = normalized
	case ToolCompletionRecord:
		normalized, normalizeErr := normalizeToolCompletionRecord(typed)
		if normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		payload = normalized
	case LocalEntryRecord:
		typed.Role = strings.TrimSpace(typed.Role)
		var normalizeErr error
		if typed.Text, normalizeErr = normalizeOptionalEventText("text", typed.Text); normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		if typed.Text != nil {
			trimmed := strings.TrimSpace(*typed.Text)
			typed.Text = &trimmed
		}
		if typed.CondensedText, normalizeErr = normalizeOptionalEventText("condensed text", typed.CondensedText); normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		if typed.DiagnosticKey, normalizeErr = normalizeOptionalEventIdentity("diagnostic key", typed.DiagnosticKey); normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		if typed.NoticeID, normalizeErr = normalizeOptionalEventIdentity("notice identity", typed.NoticeID); normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		if typed.AfterToolCallID, normalizeErr = normalizeOptionalEventIdentity("after-tool call identity", typed.AfterToolCallID); normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		if typed.DurationMs != nil {
			duration := *typed.DurationMs
			typed.DurationMs = &duration
		}
		if typed.ToolOutputRepair != nil {
			repair := *typed.ToolOutputRepair
			typed.ToolOutputRepair = &repair
		}
		if typed.ProviderModelMismatch != nil {
			mismatch := *typed.ProviderModelMismatch
			mismatch.RequestedModel = strings.TrimSpace(mismatch.RequestedModel)
			mismatch.ServedModel = strings.TrimSpace(mismatch.ServedModel)
			typed.ProviderModelMismatch = &mismatch
		}
		if typed.ReasoningOmission != nil {
			omission := *typed.ReasoningOmission
			typed.ReasoningOmission = &omission
		}
		payload = typed
	case ReviewerFeedbackRecord:
		typed.Suggestions = append([]string(nil), typed.Suggestions...)
		payload = typed
	case ReviewerErrorRecord:
		payload = typed
	case HistoryReplacementRecord:
		normalized, normalizeErr := normalizeHistoryReplacementRecord(typed)
		if normalizeErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
		}
		payload = normalized
	case GenerationContextRecord:
		normalized, normalizeErr := normalizeGenerationContextRecord(typed)
		if normalizeErr != nil {
			return EventRecord{}, normalizeErr
		}
		payload = normalized
	case ConfigurationUpdateRecord:
		normalized, normalizeErr := normalizeProviderHistoryItem(0, typed.Item)
		if normalizeErr != nil {
			return EventRecord{}, normalizeErr
		}
		payload = ConfigurationUpdateRecord{Item: normalized}
	case CacheRequestObservationRecord:
		if typed.CacheKey != nil {
			key := strings.TrimSpace(*typed.CacheKey)
			typed.CacheKey = &key
		}
		typed.TerminalHash = strings.TrimSpace(typed.TerminalHash)
		if typed.MetadataHash != nil {
			metadataHash := *typed.MetadataHash
			typed.MetadataHash = &metadataHash
		}
		payload = typed
	case CacheResponseObservationRecord:
		if typed.CacheKey != nil {
			cacheKey := strings.TrimSpace(*typed.CacheKey)
			typed.CacheKey = &cacheKey
		}
		if typed.TerminalHash != nil {
			terminalHash := strings.TrimSpace(*typed.TerminalHash)
			typed.TerminalHash = &terminalHash
		}
		if typed.MetadataHash != nil {
			metadataHash := *typed.MetadataHash
			typed.MetadataHash = &metadataHash
		}
		if typed.DigestVersion != nil {
			digestVersion := *typed.DigestVersion
			typed.DigestVersion = &digestVersion
		}
		if typed.Scope != nil {
			scope := *typed.Scope
			typed.Scope = &scope
		}
		if typed.ChunkCount != nil {
			chunkCount := *typed.ChunkCount
			typed.ChunkCount = &chunkCount
		}
		if typed.OperationID != nil {
			operationID, normalizeErr := normalizeOptionalEventIdentity("provider operation ID", typed.OperationID)
			if normalizeErr != nil {
				return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
			}
			typed.OperationID = operationID
		}
		if typed.SessionID != nil {
			sessionID, normalizeErr := normalizeOptionalEventIdentity("provider Session ID", typed.SessionID)
			if normalizeErr != nil {
				return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), normalizeErr)
			}
			typed.SessionID = sessionID
		}
		if typed.Purpose != nil {
			purpose := *typed.Purpose
			typed.Purpose = &purpose
		}
		if typed.ObservedAt != nil {
			observedAt := *typed.ObservedAt
			typed.ObservedAt = &observedAt
		}
		if typed.CachedInputTokens != nil {
			cachedInputTokens := *typed.CachedInputTokens
			typed.CachedInputTokens = &cachedInputTokens
		}
		if typed.ProviderUsage != nil {
			usage := typed.ProviderUsage.Clone()
			typed.ProviderUsage = &usage
		}
		payload = typed
	case CacheWarningRecord:
		cacheKey, cacheKeyErr := normalizeOptionalEventIdentity("cache key", typed.CacheKey)
		if cacheKeyErr != nil {
			return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), cacheKeyErr)
		}
		typed.CacheKey = cacheKey
		if typed.LostInputTokens != nil {
			lostInputTokens := *typed.LostInputTokens
			typed.LostInputTokens = &lostInputTokens
		}
		payload = typed
	}
	record := EventRecord{
		seq:               seq,
		stepID:            normalizedStepID,
		payload:           payload,
		committedAtUnixMs: committedAtUnixMs,
	}
	if record.committedAtUnixMs != nil {
		value := *record.committedAtUnixMs
		record.committedAtUnixMs = &value
	}
	return record, nil
}

func (r EventRecord) Seq() int64 {
	return r.seq
}

func (r EventRecord) StepID() *string {
	if r.stepID == nil {
		return nil
	}
	stepID := *r.stepID
	return &stepID
}

func (r EventRecord) CommittedAtUnixMs() *transcript.CommittedAtUnixMs {
	if r.committedAtUnixMs == nil {
		return nil
	}
	value := *r.committedAtUnixMs
	return &value
}

func (r EventRecord) Kind() (EventKind, error) {
	if r.payload == nil {
		err := errors.New("session event record invariant violated: payload is missing")
		invariant.NewPolicy().Check(false, invariant.FailureDiagnostic(
			invariant.ScopeSessionPersistence,
			"read_event_record_kind",
			err,
		))
		return "", err
	}
	return r.payload.eventKind(), nil
}

func (r EventRecord) Payload() (EventRecordPayload, error) {
	if r.payload == nil {
		err := errors.New("session event record invariant violated: payload is missing")
		invariant.NewPolicy().Check(false, invariant.FailureDiagnostic(
			invariant.ScopeSessionPersistence,
			"read_event_record_payload",
			err,
		))
		return nil, err
	}
	return r.payload, nil
}

type EntryVisibility string

const (
	EntryVisibilityAuto             EntryVisibility = "auto"
	EntryVisibilityOngoing          EntryVisibility = "ongoing"
	EntryVisibilityOngoingCollapsed EntryVisibility = "ongoing_collapsed"
	EntryVisibilityDetail           EntryVisibility = "detail"
	EntryVisibilityHidden           EntryVisibility = "hidden"
)

type LocalEntryRecord struct {
	Visibility             EntryVisibility                          `json:"visibility"`
	Role                   string                                   `json:"role"`
	Text                   *string                                  `json:"text"`
	DurationMs             *int64                                   `json:"duration_ms,omitempty"`
	CondensedText          *string                                  `json:"condensed_text,omitempty"`
	DiagnosticKey          *string                                  `json:"diagnostic_key,omitempty"`
	NoticeID               *string                                  `json:"notice_id,omitempty"`
	AfterToolCallID        *string                                  `json:"after_tool_call_id,omitempty"`
	ToolOutputRepair       *transcript.ToolOutputRepairNotice       `json:"tool_output_repair,omitempty"`
	ProviderModelMismatch  *transcript.ProviderModelMismatchNotice  `json:"provider_model_mismatch,omitempty"`
	Decision               *transcript.DecisionNotice               `json:"decision,omitempty"`
	ReasoningOmission      *transcript.ReasoningOmissionNotice      `json:"reasoning_omission,omitempty"`
	ConnectionFallback     *config.ConnectionReplacement            `json:"connection_fallback,omitempty"`
	ConnectionsUnavailable *transcript.ConnectionsUnavailableNotice `json:"connections_unavailable,omitempty"`
}

type ReviewerFeedbackRecord struct {
	ID          runtimeids.ReviewerFeedbackID `json:"id"`
	Suggestions []string                      `json:"suggestions"`
	Visibility  EntryVisibility               `json:"visibility"`
}

type ReviewerErrorRecord struct {
	ID     runtimeids.ReviewerErrorID `json:"id"`
	Detail string                     `json:"detail"`
}

type CompactionMode string

const (
	CompactionModeAuto                   CompactionMode = "auto"
	CompactionModeHandoff                CompactionMode = "handoff"
	CompactionModeManual                 CompactionMode = "manual"
	CompactionModeWorkflowPostCompletion CompactionMode = "workflow_post_completion"
)

type CacheScope string

const (
	CacheScopeConversation CacheScope = "conversation"
	CacheScopeReviewer     CacheScope = "reviewer"
)

type CacheRequestObservationRecord struct {
	DigestVersion int                                     `json:"digest_version"`
	CacheKey      *string                                 `json:"cache_key,omitempty"`
	Scope         *CacheScope                             `json:"scope,omitempty"`
	OperationID   *string                                 `json:"operation_id,omitempty"`
	ConnectionID  *config.ConnectionID                    `json:"connection_id,omitempty"`
	Purpose       *modelcontract.ProviderOperationPurpose `json:"purpose,omitempty"`
	ChunkCount    int                                     `json:"chunk_count"`
	TerminalHash  string                                  `json:"terminal_hash"`
	MetadataHash  *string                                 `json:"metadata_hash,omitempty"`
}

type CacheMetadataObservation struct {
	DigestVersion int        `json:"digest_version"`
	CacheKey      string     `json:"cache_key"`
	Scope         CacheScope `json:"scope"`
	MetadataHash  string     `json:"metadata_hash"`
}

func (r CacheMetadataObservation) validate() error {
	if r.DigestVersion != CacheDigestV1 {
		return fmt.Errorf("unsupported cache digest version %d", r.DigestVersion)
	}
	if strings.TrimSpace(r.CacheKey) == "" {
		return errors.New("cache key is required")
	}
	if err := validateCacheScope(r.Scope); err != nil {
		return err
	}
	return validateCacheHash("metadata", r.MetadataHash)
}

type CacheResponseObservationRecord struct {
	ConnectionID      *config.ConnectionID                    `json:"connection_id,omitempty"`
	DigestVersion     *int                                    `json:"digest_version,omitempty"`
	CacheKey          *string                                 `json:"cache_key,omitempty"`
	Scope             *CacheScope                             `json:"scope,omitempty"`
	ChunkCount        *int                                    `json:"chunk_count,omitempty"`
	TerminalHash      *string                                 `json:"terminal_hash,omitempty"`
	MetadataHash      *string                                 `json:"metadata_hash,omitempty"`
	CachedInputTokens *int                                    `json:"cached_input_tokens,omitempty"`
	OperationID       *string                                 `json:"operation_id,omitempty"`
	SessionID         *string                                 `json:"session_id,omitempty"`
	Purpose           *modelcontract.ProviderOperationPurpose `json:"purpose,omitempty"`
	ObservedAt        *time.Time                              `json:"observed_at,omitempty"`
	ProviderUsage     *modelcontract.ProviderUsageEvidence    `json:"provider_usage,omitempty"`
}

type CacheWarningReason string

const (
	CacheWarningReasonCompaction   CacheWarningReason = "compaction"
	CacheWarningReasonNonPostfix   CacheWarningReason = "non_postfix"
	CacheWarningReasonReuseDropped CacheWarningReason = "reuse_dropped"
)

type CacheWarningRecord struct {
	Scope           CacheScope         `json:"scope"`
	Reason          CacheWarningReason `json:"reason"`
	CacheKey        *string            `json:"cache_key,omitempty"`
	LostInputTokens *int               `json:"lost_input_tokens,omitempty"`
}

func (CacheWarningRecord) eventKind() EventKind {
	return EventKindCacheWarning
}

func (r CacheWarningRecord) validate() error {
	if err := validateCacheScope(r.Scope); err != nil {
		return err
	}
	switch r.Reason {
	case CacheWarningReasonCompaction, CacheWarningReasonNonPostfix, CacheWarningReasonReuseDropped:
	default:
		return fmt.Errorf("unsupported cache warning reason %q", r.Reason)
	}
	if _, err := normalizeOptionalEventIdentity("cache key", r.CacheKey); err != nil {
		return err
	}
	if r.LostInputTokens != nil && *r.LostInputTokens <= 0 {
		return fmt.Errorf("lost input tokens must be positive when present: %d", *r.LostInputTokens)
	}
	return nil
}

func (CacheResponseObservationRecord) eventKind() EventKind {
	return EventKindCacheResponse
}

func (r CacheResponseObservationRecord) validate() error {
	decision := r.Purpose != nil && *r.Purpose == modelcontract.ProviderOperationPurposeCompactionDecision
	if decision != (r.ConnectionID != nil) || decision && r.CacheKey != nil {
		return errors.New("Decision observation requires an unkeyed serving Connection")
	}
	if r.ConnectionID != nil {
		if _, err := config.ParseConnectionID(string(*r.ConnectionID)); err != nil {
			return err
		}
	}
	hasProviderIdentity := r.OperationID != nil || r.SessionID != nil || r.Purpose != nil || r.ObservedAt != nil
	if r.ProviderUsage == nil {
		if hasProviderIdentity {
			return errors.New("provider operation identity requires provider usage")
		}
	} else {
		if r.OperationID == nil || r.SessionID == nil || r.Purpose == nil || r.ObservedAt == nil {
			return errors.New("provider usage requires complete operation identity")
		}
		if _, err := runtimeids.ParseCanonicalUUIDv4(*r.OperationID, "provider operation ID"); err != nil {
			return err
		}
		if _, err := runtimeids.ParseSessionID(*r.SessionID); err != nil {
			return err
		}
		if err := r.Purpose.Validate(); err != nil {
			return err
		}
		if r.ObservedAt.IsZero() {
			return errors.New("provider observation time is required")
		}
	}
	if r.DigestVersion == nil && r.CacheKey == nil && r.Scope == nil && r.ChunkCount == nil && r.TerminalHash == nil && r.MetadataHash == nil {
		if r.ProviderUsage == nil {
			return errors.New("provider response observation requires provider usage")
		}
		if !decision && r.CachedInputTokens != nil {
			return errors.New("cached input tokens require cache response facts")
		}
		if r.CachedInputTokens != nil && *r.CachedInputTokens < 0 {
			return errors.New("cached input tokens must be nonnegative")
		}
		return nil
	}
	if r.DigestVersion == nil || r.CacheKey == nil || r.Scope == nil || r.ChunkCount == nil || r.TerminalHash == nil {
		return errors.New("cache response facts must be complete when present")
	}
	request := CacheRequestObservationRecord{
		DigestVersion: *r.DigestVersion,
		CacheKey:      r.CacheKey,
		Scope:         r.Scope,
		ChunkCount:    *r.ChunkCount,
		TerminalHash:  *r.TerminalHash,
		MetadataHash:  r.MetadataHash,
	}
	if err := request.validate(); err != nil {
		return err
	}
	if r.CachedInputTokens != nil && *r.CachedInputTokens < 0 {
		return fmt.Errorf("cached input tokens must not be negative: %d", *r.CachedInputTokens)
	}
	return nil
}

func (CacheRequestObservationRecord) eventKind() EventKind {
	return EventKindCacheRequest
}

func (r CacheRequestObservationRecord) validate() error {
	if r.DigestVersion != CacheDigestV1 {
		return fmt.Errorf("unsupported cache digest version %d", r.DigestVersion)
	}
	if r.OperationID != nil {
		if _, err := runtimeids.ParseCanonicalUUIDv4(*r.OperationID, "provider operation ID"); err != nil {
			return err
		}
		if r.Purpose == nil || *r.Purpose != modelcontract.ProviderOperationPurposeCompactionDecision || r.ConnectionID == nil || r.CacheKey != nil || r.Scope != nil {
			return errors.New("invalid Decision dispatch identity")
		}
		if _, err := config.ParseConnectionID(string(*r.ConnectionID)); err != nil {
			return err
		}
	} else {
		if r.CacheKey == nil || strings.TrimSpace(*r.CacheKey) == "" || r.Scope == nil || r.ConnectionID != nil || r.Purpose != nil {
			return errors.New("cache request requires key and scope")
		}
		if err := validateCacheScope(*r.Scope); err != nil {
			return err
		}
	}
	if r.ChunkCount <= 0 {
		return fmt.Errorf("chunk count must be positive: %d", r.ChunkCount)
	}
	if strings.TrimSpace(r.TerminalHash) == "" {
		return fmt.Errorf("terminal hash is required")
	}
	if err := validateCacheHash("terminal", strings.TrimSpace(r.TerminalHash)); err != nil {
		return err
	}
	if r.MetadataHash != nil {
		return validateCacheHash("metadata", *r.MetadataHash)
	}
	return nil
}

func validateCacheHash(name, hash string) error {
	decoded, err := hex.DecodeString(hash)
	if err != nil || len(decoded) != 32 {
		return fmt.Errorf("%s hash must be a SHA-256 hexadecimal digest", name)
	}
	return nil
}

func (HistoryReplacementRecord) eventKind() EventKind {
	return EventKindHistoryReplace
}

func (r HistoryReplacementRecord) validate() error {
	_, err := normalizeHistoryReplacementRecord(r)
	return err
}

func (LocalEntryRecord) eventKind() EventKind {
	return EventKindLocalEntry
}

func (r LocalEntryRecord) validate() error {
	switch r.Visibility {
	case EntryVisibilityAuto, EntryVisibilityOngoing, EntryVisibilityOngoingCollapsed,
		EntryVisibilityDetail, EntryVisibilityHidden:
	default:
		return fmt.Errorf("unsupported visibility %q", r.Visibility)
	}
	if strings.TrimSpace(r.Role) == "" {
		return fmt.Errorf("role is required")
	}
	if r.Text == nil && r.ToolOutputRepair == nil && r.ProviderModelMismatch == nil && r.Decision == nil && r.ReasoningOmission == nil && r.ConnectionFallback == nil && r.ConnectionsUnavailable == nil {
		return fmt.Errorf("text or typed notice facts are required")
	}
	if r.Text != nil && strings.TrimSpace(*r.Text) == "" {
		return fmt.Errorf("text must be non-empty when present")
	}
	if r.ToolOutputRepair != nil && !r.ToolOutputRepair.Valid() {
		return fmt.Errorf("tool-output repair facts are invalid")
	}
	if r.ProviderModelMismatch != nil && !r.ProviderModelMismatch.Valid() {
		return fmt.Errorf("provider-model mismatch facts are invalid")
	}
	if r.Decision != nil && !r.Decision.Valid() {
		return errors.New("invalid compaction Decision notice")
	}
	if r.ReasoningOmission != nil && !r.ReasoningOmission.Valid() {
		return fmt.Errorf("reasoning omission facts are invalid")
	}
	if err := (transcript.ConnectionNoticeFacts{
		Fallback: r.ConnectionFallback, Unavailable: r.ConnectionsUnavailable,
		ToolOutputRepair: r.ToolOutputRepair, ProviderModelMismatch: r.ProviderModelMismatch, ReasoningOmission: r.ReasoningOmission,
	}).Validate(); err != nil {
		return err
	}
	if r.ToolOutputRepair != nil && r.ProviderModelMismatch != nil ||
		r.ReasoningOmission != nil && (r.ToolOutputRepair != nil || r.ProviderModelMismatch != nil) {
		return fmt.Errorf("local entry cannot carry multiple typed notice facts")
	}
	if r.DurationMs != nil && *r.DurationMs < 0 {
		return fmt.Errorf("duration_ms must not be negative")
	}
	return nil
}

func (ReviewerFeedbackRecord) eventKind() EventKind {
	return EventKindReviewerFeedback
}

func (r ReviewerFeedbackRecord) validate() error {
	if r.ID.IsZero() {
		return fmt.Errorf("reviewer feedback identity is required")
	}
	if len(r.Suggestions) == 0 {
		return fmt.Errorf("reviewer feedback suggestions are required")
	}
	for index, suggestion := range r.Suggestions {
		if strings.TrimSpace(suggestion) == "" {
			return fmt.Errorf("reviewer feedback suggestion %d is required", index)
		}
	}
	switch r.Visibility {
	case EntryVisibilityOngoing, EntryVisibilityOngoingCollapsed:
		return nil
	default:
		return fmt.Errorf("reviewer feedback visibility must be ongoing or ongoing_collapsed, got %q", r.Visibility)
	}
}

func (ReviewerErrorRecord) eventKind() EventKind {
	return EventKindReviewerError
}

func (r ReviewerErrorRecord) validate() error {
	if r.ID.IsZero() {
		return fmt.Errorf("reviewer error identity is required")
	}
	if strings.TrimSpace(r.Detail) == "" {
		return fmt.Errorf("reviewer error detail is required")
	}
	return nil
}

type eventRecordV1Envelope struct {
	Seq               int64                         `json:"seq"`
	Kind              EventKind                     `json:"kind"`
	StepID            *string                       `json:"step_id,omitempty"`
	CommittedAtUnixMs *transcript.CommittedAtUnixMs `json:"committed_at_unix_ms,omitempty"`
	Payload           json.RawMessage               `json:"payload"`
}

func (e *eventRecordV1Envelope) UnmarshalJSON(data []byte) error {
	type envelopeAlias eventRecordV1Envelope
	var decoded envelopeAlias
	if _, _, err := transcript.DecodeCommittedAtUnixMsField(data, "committed_at_unix_ms"); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*e = eventRecordV1Envelope(decoded)
	return nil
}

func encodeEventRecordV1(record EventRecord) ([]byte, error) {
	return encodeEventRecord(record, encodeEventRecordPayloadV1)
}

func encodeEventRecordPayloadV1(payload EventRecordPayload) ([]byte, error) {
	switch typed := payload.(type) {
	case ToolCompletionRecord:
		return encodeToolCompletionRecordV1(typed)
	default:
		return json.Marshal(payload)
	}
}

func encodeEventRecord(
	record EventRecord,
	encodePayload func(EventRecordPayload) ([]byte, error),
) ([]byte, error) {
	normalized, err := newEventRecord(
		record.seq,
		record.stepID,
		record.payload,
		record.committedAtUnixMs,
	)
	if err != nil {
		return nil, err
	}
	payload, err := encodePayload(normalized.payload)
	if err != nil {
		return nil, fmt.Errorf("marshal %s payload: %w", normalized.payload.eventKind(), err)
	}
	var buffer bytes.Buffer
	buffer.WriteByte('{')
	if err := writeMarshaledJSONField(&buffer, "seq", normalized.seq, false); err != nil {
		return nil, err
	}
	if err := writeMarshaledJSONField(
		&buffer,
		"kind",
		normalized.payload.eventKind(),
		true,
	); err != nil {
		return nil, err
	}
	if normalized.stepID != nil {
		if err := writeMarshaledJSONField(&buffer, "step_id", normalized.stepID, true); err != nil {
			return nil, err
		}
	}
	if normalized.committedAtUnixMs != nil {
		if err := writeMarshaledJSONField(
			&buffer,
			"committed_at_unix_ms",
			normalized.committedAtUnixMs,
			true,
		); err != nil {
			return nil, err
		}
	}
	if err := writeJSONField(&buffer, "payload", payload, true); err != nil {
		return nil, err
	}
	buffer.WriteByte('}')
	return buffer.Bytes(), nil
}

func decodeEventRecordV1(line []byte) (EventRecord, error) {
	var envelope eventRecordV1Envelope
	if err := json.Unmarshal(line, &envelope); err != nil {
		return EventRecord{}, fmt.Errorf("decode event record: %w", err)
	}
	payload, err := decodeEventRecordPayloadV1(
		envelope.Kind,
		func(target any) error {
			return json.Unmarshal(envelope.Payload, target)
		},
	)
	if err != nil {
		return EventRecord{}, err
	}
	return newEventRecord(
		envelope.Seq,
		envelope.StepID,
		payload,
		envelope.CommittedAtUnixMs,
	)
}

func encodeEventRecordV2(record EventRecord) ([]byte, error) {
	if err := validateEventRecordV2(record); err != nil {
		return nil, err
	}
	line, err := encodeEventRecord(record, encodeEventRecordPayloadV2)
	if err != nil {
		return nil, err
	}
	if err := validateEventRecordV2FieldNames(line); err != nil {
		return nil, err
	}
	return line, nil
}

func decodeEventRecordV2(line []byte) (EventRecord, error) {
	if err := validateEventRecordV2FieldNames(line); err != nil {
		return EventRecord{}, err
	}
	var envelope eventRecordV1Envelope
	if err := json.Unmarshal(line, &envelope); err != nil {
		return EventRecord{}, fmt.Errorf("decode event record: %w", err)
	}
	payload, err := decodeEventRecordPayloadV2(
		envelope.Kind,
		func(target any) error {
			return json.Unmarshal(envelope.Payload, target)
		},
	)
	if err != nil {
		return EventRecord{}, err
	}
	record, err := newEventRecord(
		envelope.Seq,
		envelope.StepID,
		payload,
		envelope.CommittedAtUnixMs,
	)
	if err != nil {
		return EventRecord{}, err
	}
	if err := validateEventRecordV2(record); err != nil {
		return EventRecord{}, fmt.Errorf(
			"event sequence %d kind %q: %w",
			record.Seq(),
			envelope.Kind,
			err,
		)
	}
	return record, nil
}

func validateEventRecordV2(record EventRecord) error {
	payload, err := record.Payload()
	if err != nil {
		return err
	}
	switch typed := payload.(type) {
	case MessageRecord:
		return validateEventRecordV2MessageToolNames(typed)
	case ToolCompletionRecord:
		if err := validateEventRecordV2ToolName(typed.Name); err != nil {
			return err
		}
		isQuestion := typed.Name == askQuestionToolName
		successfulQuestion := isQuestion && !typed.IsError
		if err := validateV2QuestionAnswerPlacement(
			typed.Name,
			typed.IsError,
			typed.QuestionAnswer != nil,
		); err != nil {
			return err
		}
		if successfulQuestion && record.CommittedAtUnixMs() == nil {
			return errors.New("successful ask_question completion requires a committed timestamp")
		}
		return nil
	default:
		return nil
	}
}

func validateV2QuestionAnswerPlacement(
	toolName string,
	isError bool,
	answerPresent bool,
) error {
	successfulQuestion := toolName == askQuestionToolName && !isError
	switch {
	case successfulQuestion && !answerPresent:
		return errors.New("successful ask_question completion requires typed Question-answer facts")
	case answerPresent && !successfulQuestion:
		return errors.New("typed Question-answer facts require a successful ask_question completion")
	default:
		return nil
	}
}

func encodeEventRecordPayloadV2(payload EventRecordPayload) ([]byte, error) {
	switch typed := payload.(type) {
	case ToolCompletionRecord:
		return encodeToolCompletionRecordV2(typed)
	default:
		return json.Marshal(payload)
	}
}

func encodeToolCompletionRecordV2(record ToolCompletionRecord) ([]byte, error) {
	payload, err := encodeToolCompletionRecordV1(record)
	if err != nil || record.QuestionAnswer == nil {
		return payload, err
	}
	answer, err := json.Marshal(record.QuestionAnswer)
	if err != nil {
		return nil, err
	}
	payload = payload[:len(payload)-1]
	payload = append(payload, []byte(`,"question_answer":`)...)
	payload = append(payload, answer...)
	payload = append(payload, '}')
	return payload, nil
}

func decodeEventRecordPayloadV2(
	kind EventKind,
	decode func(any) error,
) (EventRecordPayload, error) {
	if kind != EventKindToolCompletion {
		return decodeEventRecordPayloadV1(kind, decode)
	}
	var wire struct {
		CallID              string                       `json:"call_id"`
		Name                string                       `json:"name"`
		OutputKind          ToolOutputKind               `json:"output_kind"`
		IsError             *bool                        `json:"is_error"`
		Output              json.RawMessage              `json:"output"`
		Summary             *string                      `json:"summary,omitempty"`
		CondensedText       *string                      `json:"condensed_text,omitempty"`
		Presentation        json.RawMessage              `json:"presentation,omitempty"`
		ProviderItems       []ToolCompletionProviderItem `json:"provider_items,omitempty"`
		QuestionAnswer      *QuestionAnswerRecord        `json:"question_answer,omitempty"`
		AnsweredBySessionID *runtimeids.SessionID        `json:"answered_by_session_id,omitempty"`
	}
	if err := decode(&wire); err != nil {
		return nil, fmt.Errorf("decode %s payload: %w", kind, err)
	}
	if wire.IsError == nil {
		return nil, fmt.Errorf("decode %s payload: is_error is required", kind)
	}
	return ToolCompletionRecord{
		CallID: wire.CallID, Name: wire.Name, OutputKind: wire.OutputKind,
		IsError: *wire.IsError, Output: wire.Output, Summary: wire.Summary,
		CondensedText: wire.CondensedText, Presentation: wire.Presentation,
		ProviderItems: wire.ProviderItems, QuestionAnswer: wire.QuestionAnswer,
		AnsweredBySessionID: wire.AnsweredBySessionID,
	}, nil
}

func decodeEventRecordPayloadV1(
	kind EventKind,
	decode func(any) error,
) (EventRecordPayload, error) {
	if decode == nil {
		return nil, fmt.Errorf("event record payload decoder is required")
	}
	if err := validateEventKind(kind); err != nil {
		return nil, err
	}
	var payload EventRecordPayload
	switch kind {
	case EventKindMessage:
		var message MessageRecord
		if err := decode(&message); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = message
	case EventKindToolCompletion:
		var wire toolCompletionRecordV1Wire
		if err := decode(&wire); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		if wire.IsError == nil {
			return nil, fmt.Errorf("decode %s payload: is_error is required", kind)
		}
		completion := ToolCompletionRecord{
			CallID:              wire.CallID,
			Name:                wire.Name,
			OutputKind:          wire.OutputKind,
			IsError:             *wire.IsError,
			Output:              wire.Output,
			Summary:             wire.Summary,
			CondensedText:       wire.CondensedText,
			Presentation:        wire.Presentation,
			ProviderItems:       wire.ProviderItems,
			AnsweredBySessionID: wire.AnsweredBySessionID,
		}
		payload = completion
	case EventKindLocalEntry:
		var entry LocalEntryRecord
		if err := decode(&entry); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = entry
	case EventKindReviewerFeedback:
		var feedback ReviewerFeedbackRecord
		if err := decode(&feedback); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = feedback
	case EventKindReviewerError:
		var reviewerError ReviewerErrorRecord
		if err := decode(&reviewerError); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = reviewerError
	case EventKindHistoryReplace:
		var replacement HistoryReplacementRecord
		if err := decode(&replacement); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = replacement
	case EventKindGenerationContext:
		var record GenerationContextRecord
		if err := decode(&record); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = record
	case EventKindConfigurationUpdate:
		var update ConfigurationUpdateRecord
		if err := decode(&update); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = update
	case EventKindCacheRequest:
		var observation CacheRequestObservationRecord
		if err := decode(&observation); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = observation
	case EventKindCacheResponse:
		var observation CacheResponseObservationRecord
		if err := decode(&observation); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = observation
	case EventKindCacheWarning:
		var warning CacheWarningRecord
		if err := decode(&warning); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", kind, err)
		}
		payload = warning
	default:
		panic(fmt.Sprintf("validated event kind %q has no payload decoder", kind))
	}
	return payload, nil
}

func validateEventKind(kind EventKind) error {
	switch kind {
	case EventKindMessage,
		EventKindToolCompletion,
		EventKindLocalEntry,
		EventKindHistoryReplace,
		EventKindGenerationContext,
		EventKindConfigurationUpdate,
		EventKindCacheRequest,
		EventKindCacheResponse,
		EventKindCacheWarning,
		EventKindReviewerFeedback,
		EventKindReviewerError:
		return nil
	default:
		return fmt.Errorf("unsupported event kind %q", kind)
	}
}

func normalizeOptionalEventIdentity(name string, value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil, fmt.Errorf("%s must be non-empty when present", name)
	}
	return &trimmed, nil
}

func normalizeOptionalEventText(name string, value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	if strings.TrimSpace(*value) == "" {
		return nil, fmt.Errorf("%s must be non-empty when present", name)
	}
	copied := *value
	return &copied, nil
}

func validateJSONValue(name string, value json.RawMessage) error {
	if len(bytes.TrimSpace(value)) == 0 {
		return fmt.Errorf("%s JSON value is required", name)
	}
	if !json.Valid(value) {
		return fmt.Errorf("%s must be valid JSON", name)
	}
	return nil
}

func validateCacheScope(scope CacheScope) error {
	switch scope {
	case CacheScopeConversation, CacheScopeReviewer:
		return nil
	default:
		return fmt.Errorf("unsupported cache scope %q", scope)
	}
}
