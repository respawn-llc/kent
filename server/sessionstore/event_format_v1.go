package session

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"core/shared/config"
	"core/shared/invariant"
	"core/shared/llmerrors"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/textutil"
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
	normalized() (EventRecordPayload, error)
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
		payload = *typed
	case *ReviewerErrorRecord:
		if typed == nil {
			return EventRecord{}, fmt.Errorf("event payload is required")
		}
		payload = *typed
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
	normalized, err := payload.normalized()
	if err != nil {
		return EventRecord{}, fmt.Errorf("%s payload: %w", payload.eventKind(), err)
	}
	if err := transcript.ValidateCommittedAtUnixMs(committedAtUnixMs); err != nil {
		return EventRecord{}, err
	}
	if committedAtUnixMs != nil && !eventPayloadEligibleForCommittedTime(normalized) {
		return EventRecord{}, fmt.Errorf(
			"committed time is not allowed for ineligible %s payload",
			payload.eventKind(),
		)
	}
	record := EventRecord{
		seq:               seq,
		stepID:            normalizedStepID,
		payload:           normalized,
		committedAtUnixMs: textutil.Pointer(committedAtUnixMs),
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
	ReasoningOmission      *transcript.ReasoningOmissionNotice      `json:"reasoning_omission,omitempty"`
	ConnectionFallback     *config.ConnectionReplacement            `json:"connection_fallback,omitempty"`
	ConnectionsUnavailable *transcript.ConnectionsUnavailableNotice `json:"connections_unavailable,omitempty"`
	transcript.LocalNoticePayload
	ProviderRefusal *llmerrors.ProviderRefusal `json:"provider_refusal,omitempty"`
}

type ReviewerFeedbackRecord struct {
	ID          runtimeids.ReviewerFeedbackID `json:"id"`
	Suggestions []string                      `json:"suggestions"`
	Visibility  EntryVisibility               `json:"visibility"`
}

type ReviewerErrorRecord struct {
	ID      runtimeids.ReviewerErrorID  `json:"id"`
	Detail  string                      `json:"detail"`
	Failure *transcript.ProviderFailure `json:"provider_failure,omitempty"`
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

func (r CacheWarningRecord) normalized() (EventRecordPayload, error) {
	if err := validateCacheScope(r.Scope); err != nil {
		return nil, err
	}
	switch r.Reason {
	case CacheWarningReasonCompaction, CacheWarningReasonNonPostfix, CacheWarningReasonReuseDropped:
	default:
		return nil, fmt.Errorf("unsupported cache warning reason %q", r.Reason)
	}
	key, err := normalizeOptionalEventIdentity("cache key", r.CacheKey)
	if err != nil {
		return nil, err
	}
	r.CacheKey = key
	if r.LostInputTokens != nil && *r.LostInputTokens <= 0 {
		return nil, fmt.Errorf("lost input tokens must be positive when present: %d", *r.LostInputTokens)
	}
	r.LostInputTokens = textutil.Pointer(r.LostInputTokens)
	return r, nil
}

func (CacheResponseObservationRecord) eventKind() EventKind {
	return EventKindCacheResponse
}

func (r CacheResponseObservationRecord) normalized() (EventRecordPayload, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	r.ConnectionID = textutil.Pointer(r.ConnectionID)
	if r.CacheKey != nil {
		cacheKey := strings.TrimSpace(*r.CacheKey)
		r.CacheKey = &cacheKey
	}
	if r.TerminalHash != nil {
		terminalHash := strings.TrimSpace(*r.TerminalHash)
		r.TerminalHash = &terminalHash
	}
	r.MetadataHash = textutil.Pointer(r.MetadataHash)
	r.DigestVersion = textutil.Pointer(r.DigestVersion)
	r.Scope = textutil.Pointer(r.Scope)
	r.ChunkCount = textutil.Pointer(r.ChunkCount)
	if r.OperationID != nil {
		operationID, normalizeErr := normalizeOptionalEventIdentity("provider operation ID", r.OperationID)
		if normalizeErr != nil {
			return nil, normalizeErr
		}
		r.OperationID = operationID
	}
	if r.SessionID != nil {
		sessionID, normalizeErr := normalizeOptionalEventIdentity("provider Session ID", r.SessionID)
		if normalizeErr != nil {
			return nil, normalizeErr
		}
		r.SessionID = sessionID
	}
	r.Purpose = textutil.Pointer(r.Purpose)
	r.ObservedAt = textutil.Pointer(r.ObservedAt)
	r.CachedInputTokens = textutil.Pointer(r.CachedInputTokens)
	if r.ProviderUsage != nil {
		usage := r.ProviderUsage.Clone()
		r.ProviderUsage = &usage
	}
	return r, nil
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
	request := r.CacheRequest()
	if request == nil {
		return errors.New("cache response facts must be complete when present")
	}
	if err := request.validate(); err != nil {
		return err
	}
	if r.CachedInputTokens != nil && *r.CachedInputTokens < 0 {
		return fmt.Errorf("cached input tokens must not be negative: %d", *r.CachedInputTokens)
	}
	return nil
}

// CacheRequest returns the complete keyed lineage carried by this response, if present.
func (r CacheResponseObservationRecord) CacheRequest() *CacheRequestObservationRecord {
	if r.DigestVersion == nil || r.CacheKey == nil || r.Scope == nil || r.ChunkCount == nil || r.TerminalHash == nil {
		return nil
	}
	return &CacheRequestObservationRecord{
		DigestVersion: *r.DigestVersion,
		CacheKey:      r.CacheKey,
		Scope:         r.Scope,
		ChunkCount:    *r.ChunkCount,
		TerminalHash:  *r.TerminalHash,
		MetadataHash:  r.MetadataHash,
	}
}

func (CacheRequestObservationRecord) eventKind() EventKind {
	return EventKindCacheRequest
}

func (r CacheRequestObservationRecord) normalized() (EventRecordPayload, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	if r.CacheKey != nil {
		key := strings.TrimSpace(*r.CacheKey)
		r.CacheKey = &key
	}
	r.TerminalHash = strings.TrimSpace(r.TerminalHash)
	r.Scope = textutil.Pointer(r.Scope)
	r.Purpose = textutil.Pointer(r.Purpose)
	r.ConnectionID = textutil.Pointer(r.ConnectionID)
	r.OperationID = textutil.Pointer(r.OperationID)
	r.MetadataHash = textutil.Pointer(r.MetadataHash)
	return r, nil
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

func (r HistoryReplacementRecord) normalized() (EventRecordPayload, error) {
	return normalizeHistoryReplacementRecord(r)
}

func (LocalEntryRecord) eventKind() EventKind {
	return EventKindLocalEntry
}

func (r LocalEntryRecord) normalized() (EventRecordPayload, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	r.Role = strings.TrimSpace(r.Role)
	var normalizeErr error
	if r.Text != nil {
		trimmed := strings.TrimSpace(*r.Text)
		r.Text = &trimmed
	}
	if r.CondensedText, normalizeErr = normalizeOptionalEventText("condensed text", r.CondensedText); normalizeErr != nil {
		return nil, normalizeErr
	}
	if r.DiagnosticKey, normalizeErr = normalizeOptionalEventIdentity("diagnostic key", r.DiagnosticKey); normalizeErr != nil {
		return nil, normalizeErr
	}
	if r.NoticeID, normalizeErr = normalizeOptionalEventIdentity("notice identity", r.NoticeID); normalizeErr != nil {
		return nil, normalizeErr
	}
	if r.AfterToolCallID, normalizeErr = normalizeOptionalEventIdentity("after-tool call identity", r.AfterToolCallID); normalizeErr != nil {
		return nil, normalizeErr
	}
	r.DurationMs = textutil.Pointer(r.DurationMs)
	r.LocalNoticePayload = r.LocalNoticePayload.Clone()
	r.ConnectionFallback = textutil.Pointer(r.ConnectionFallback)
	if unavailable := textutil.Pointer(r.ConnectionsUnavailable); unavailable != nil {
		unavailable.Diagnostics = slices.Clone(unavailable.Diagnostics)
		unavailable.Members = slices.Clone(unavailable.Members)
		for i := range unavailable.Members {
			member := &unavailable.Members[i]
			member.AvailableAt = textutil.Pointer(member.AvailableAt)
		}
		r.ConnectionsUnavailable = unavailable
	}
	r.ToolOutputRepair = textutil.Pointer(r.ToolOutputRepair)
	if r.ProviderModelMismatch != nil {
		mismatch := *r.ProviderModelMismatch
		mismatch.RequestedModel = strings.TrimSpace(mismatch.RequestedModel)
		mismatch.ServedModel = strings.TrimSpace(mismatch.ServedModel)
		r.ProviderModelMismatch = &mismatch
	}
	r.ReasoningOmission = textutil.Pointer(r.ReasoningOmission)
	return r, nil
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
	if r.Text == nil && r.ToolOutputRepair == nil && r.ProviderModelMismatch == nil && r.Decision == nil && r.ReasoningOmission == nil && r.ConnectionFallback == nil && r.ConnectionsUnavailable == nil && r.ProviderRefusal == nil {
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
		Fallback: r.ConnectionFallback, Unavailable: r.ConnectionsUnavailable, Refusal: r.ProviderRefusal,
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

func (r ReviewerFeedbackRecord) normalized() (EventRecordPayload, error) {
	if r.ID.IsZero() {
		return nil, fmt.Errorf("reviewer feedback identity is required")
	}
	if len(r.Suggestions) == 0 {
		return nil, fmt.Errorf("reviewer feedback suggestions are required")
	}
	for index, suggestion := range r.Suggestions {
		if strings.TrimSpace(suggestion) == "" {
			return nil, fmt.Errorf("reviewer feedback suggestion %d is required", index)
		}
	}
	switch r.Visibility {
	case EntryVisibilityOngoing, EntryVisibilityOngoingCollapsed:
		r.Suggestions = append([]string(nil), r.Suggestions...)
		return r, nil
	default:
		return nil, fmt.Errorf("reviewer feedback visibility must be ongoing or ongoing_collapsed, got %q", r.Visibility)
	}
}

func (ReviewerErrorRecord) eventKind() EventKind {
	return EventKindReviewerError
}

func (r ReviewerErrorRecord) normalized() (EventRecordPayload, error) {
	if r.ID.IsZero() {
		return nil, fmt.Errorf("reviewer error identity is required")
	}
	if r.Failure != nil {
		if err := r.Failure.Validate(); err != nil {
			return nil, err
		}
		if r.Failure.Refusal != nil {
			return r, nil
		}
	}
	if strings.TrimSpace(r.Detail) == "" {
		return nil, fmt.Errorf("reviewer error detail is required")
	}
	return r, nil
}

type eventRecordEnvelope struct {
	Seq               int64              `json:"seq"`
	Kind              EventKind          `json:"kind"`
	StepID            *string            `json:"step_id,omitempty"`
	CommittedAtUnixMs committedTimeField `json:"committed_at_unix_ms"`
	Payload           json.RawMessage    `json:"payload"`
}

// A value field receives explicit nulls, including duplicate keys, while
// omission leaves the timestamp absent.
type committedTimeField struct {
	value *transcript.CommittedAtUnixMs
}

func (field *committedTimeField) UnmarshalJSON(data []byte) error {
	var value transcript.CommittedAtUnixMs
	if err := value.UnmarshalJSON(data); err != nil {
		return err
	}
	field.value = &value
	return nil
}

func encodeEventRecordForVersion(version int, normalized EventRecord) ([]byte, error) {
	switch version {
	case EventLogVersionV1:
	case EventLogVersionV2:
		if err := validateEventRecordV2(normalized); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported event log version %d", version)
	}
	var payload []byte
	var err error
	if completion, ok := normalized.payload.(ToolCompletionRecord); ok {
		payload, err = encodeToolCompletionRecord(version, completion)
	} else {
		payload, err = json.Marshal(normalized.payload)
	}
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
	if version == EventLogVersionV2 {
		if err := validateEventRecordV2FieldNames(buffer.Bytes()); err != nil {
			return nil, err
		}
	}
	return buffer.Bytes(), nil
}

func decodeEventRecordForVersion(version int, line []byte) (EventRecord, error) {
	switch version {
	case EventLogVersionV1:
	case EventLogVersionV2:
		if err := validateEventRecordV2FieldNames(line); err != nil {
			return EventRecord{}, err
		}
	default:
		return EventRecord{}, fmt.Errorf("unsupported event log version %d", version)
	}
	var envelope eventRecordEnvelope
	if err := json.Unmarshal(line, &envelope); err != nil {
		return EventRecord{}, fmt.Errorf("decode event record: %w", err)
	}
	decode, err := eventPayloadDecoder(envelope.Kind)
	if err != nil {
		return EventRecord{}, err
	}
	payload, err := decode(version, envelope.Payload)
	if err != nil {
		return EventRecord{}, fmt.Errorf("decode %s payload: %w", envelope.Kind, err)
	}
	record, err := newEventRecord(envelope.Seq, envelope.StepID, payload, envelope.CommittedAtUnixMs.value)
	if err != nil {
		return EventRecord{}, err
	}
	if version == EventLogVersionV2 {
		if err := validateEventRecordV2(record); err != nil {
			return EventRecord{}, fmt.Errorf("event sequence %d kind %q: %w", record.Seq(), envelope.Kind, err)
		}
	}
	return record, nil
}

func eventPayloadDecoder(kind EventKind) (func(int, []byte) (EventRecordPayload, error), error) {
	switch kind {
	case EventKindMessage:
		return decodePayload[MessageRecord], nil
	case EventKindToolCompletion:
		return decodeToolCompletionRecord, nil
	case EventKindLocalEntry:
		return decodePayload[LocalEntryRecord], nil
	case EventKindReviewerFeedback:
		return decodePayload[ReviewerFeedbackRecord], nil
	case EventKindReviewerError:
		return decodePayload[ReviewerErrorRecord], nil
	case EventKindHistoryReplace:
		return decodePayload[HistoryReplacementRecord], nil
	case EventKindGenerationContext:
		return decodePayload[GenerationContextRecord], nil
	case EventKindConfigurationUpdate:
		return decodePayload[ConfigurationUpdateRecord], nil
	case EventKindCacheRequest:
		return decodePayload[CacheRequestObservationRecord], nil
	case EventKindCacheResponse:
		return decodePayload[CacheResponseObservationRecord], nil
	case EventKindCacheWarning:
		return decodePayload[CacheWarningRecord], nil
	default:
		return nil, fmt.Errorf("unsupported event kind %q", kind)
	}
}

func decodePayload[T EventRecordPayload](_ int, data []byte) (EventRecordPayload, error) {
	var payload T
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	decodeStoredWorkflowAssignment(&payload)
	return payload, nil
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
