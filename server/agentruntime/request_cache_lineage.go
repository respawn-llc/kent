package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/modelcontract"
	"core/shared/textutil"
	"core/shared/transcriptmodel"

	"github.com/google/uuid"
)

const (
	sessionEventCacheRequestObserved  = "cache_request_observed"
	sessionEventCacheResponseObserved = "cache_response_observed"
	sessionEventCacheWarning          = "cache_warning"
	sessionEventHistoryReplaced       = "history_replaced"
	cacheWarningTranscriptRole        = string(transcript.EntryRoleCacheWarning)
	requestCacheDigestVersion         = 1
)

type persistedCacheRequestObserved struct {
	DigestVersion int                          `json:"digest_version,omitempty"`
	CacheKey      string                       `json:"cache_key"`
	Scope         transcript.CacheWarningScope `json:"scope,omitempty"`
	ChunkCount    int                          `json:"chunk_count"`
	TerminalHash  string                       `json:"terminal_hash"`
	MetadataHash  *string                      `json:"metadata_hash,omitempty"`
}

type persistedCacheResponseObserved struct {
	DigestVersion     int                                     `json:"digest_version,omitempty"`
	CacheKey          string                                  `json:"cache_key"`
	Scope             transcript.CacheWarningScope            `json:"scope,omitempty"`
	ChunkCount        int                                     `json:"chunk_count"`
	TerminalHash      string                                  `json:"terminal_hash"`
	MetadataHash      *string                                 `json:"metadata_hash,omitempty"`
	CachedInputTokens *int                                    `json:"cached_input_tokens,omitempty"`
	OperationID       *string                                 `json:"operation_id,omitempty"`
	SessionID         *string                                 `json:"session_id,omitempty"`
	Purpose           *modelcontract.ProviderOperationPurpose `json:"purpose,omitempty"`
	ObservedAt        *time.Time                              `json:"observed_at,omitempty"`
	ProviderUsage     *modelcontract.ProviderUsageEvidence    `json:"provider_usage,omitempty"`
}

type requestCacheLineage struct {
	request                persistedCacheRequestObserved
	lastResponseHadReuse   bool
	lastCachedInputTokens  int
	hasResponse            bool
	pendingCause           transcript.CacheWarningReason
	suppressNextNonPostfix bool
}

type preparedCacheRequestObservation struct {
	request                   persistedCacheRequestObserved
	inputs                    requestItemFingerprints
	exactWarning              *transcript.CacheWarning
	previousHadReuse          bool
	previousCachedInputTokens int
	hasPreviousResponse       bool
	historyReplaced           bool
}

type cacheResponseObservationMode uint8

const (
	cacheResponseObservationExactStep cacheResponseObservationMode = iota
	cacheResponseObservationRuntime
)

type cacheObservedRequest struct {
	request         llm.Request
	inputs          requestItemFingerprints
	observeResponse func(modelcontract.ProviderUsageEvidence, llm.Usage) error
}

type requestCacheTracker struct {
	mu      sync.Mutex
	lineage map[string]requestCacheLineage
	// Conversation and Reviewer alternate on one tracker. Keep one immutable
	// digest per scope, independent of the lineage committed by responses.
	lastSummaries map[transcript.CacheWarningScope]promptCacheRequestSummary
}

func newRequestCacheTracker() *requestCacheTracker {
	return &requestCacheTracker{
		lineage:       make(map[string]requestCacheLineage),
		lastSummaries: make(map[transcript.CacheWarningScope]promptCacheRequestSummary),
	}
}

func (t *requestCacheTracker) Prepare(req llm.Request, purpose modelcontract.ProviderOperationPurpose) (preparedCacheRequestObservation, error) {
	return t.prepareFromSource(req, purpose, nil)
}

func (t *requestCacheTracker) prepareFromSource(req llm.Request, purpose modelcontract.ProviderOperationPurpose, source *chatStore) (preparedCacheRequestObservation, error) {
	cacheKey := strings.TrimSpace(req.PromptCacheKey)
	if cacheKey == "" {
		return preparedCacheRequestObservation{}, nil
	}
	// A compaction request can use different controls while sharing the
	// conversation key. It must not evict the reusable generation prefix.
	var shape promptCacheRequestSummary
	var err error
	if purpose == modelcontract.ProviderOperationPurposeCompaction {
		shape, err = summarizePromptCacheRequest(req)
	} else {
		t.mu.Lock()
		prior := t.lastSummaries[req.PromptCacheScope]
		t.mu.Unlock()
		shape, err = prior.extend(req, source)
	}
	if err != nil {
		return preparedCacheRequestObservation{}, err
	}
	request := persistedCacheRequestObserved{
		DigestVersion: requestCacheDigestVersion,
		CacheKey:      cacheKey,
		Scope:         req.PromptCacheScope,
		ChunkCount:    shape.chunkCount,
		TerminalHash:  shape.terminalHash,
		MetadataHash:  textutil.Value(shape.hashAt(1)),
	}
	observation := preparedCacheRequestObservation{request: request, inputs: shape.inputs}

	t.mu.Lock()
	defer t.mu.Unlock()
	if purpose != modelcontract.ProviderOperationPurposeCompaction {
		t.lastSummaries[req.PromptCacheScope] = shape
	}
	previous, ok := t.lineage[cacheKey]
	if !ok {
		return observation, nil
	}
	previousRequestDigestVersion := previous.request.DigestVersion
	if previousRequestDigestVersion <= 0 {
		previousRequestDigestVersion = requestCacheDigestVersion
	}
	if previousRequestDigestVersion != requestCacheDigestVersion {
		return observation, nil
	}
	observation.previousHadReuse = previous.lastResponseHadReuse
	observation.previousCachedInputTokens = previous.lastCachedInputTokens
	observation.hasPreviousResponse = previous.hasResponse
	observation.historyReplaced = previous.suppressNextNonPostfix
	metadataChanged := previous.request.MetadataHash != nil && *previous.request.MetadataHash != *request.MetadataHash
	// Summary requests may temporarily omit generation-only controls. Their
	// different metadata cannot prove a conversation-prefix mutation.
	if purpose == modelcontract.ProviderOperationPurposeCompaction && (previous.request.MetadataHash == nil || metadataChanged) {
		return observation, nil
	}
	if metadataChanged || (!previous.suppressNextNonPostfix && !shape.HasPrefix(previous.request.ChunkCount, previous.request.TerminalHash)) {
		reason := transcript.CacheWarningReasonNonPostfix
		if strings.TrimSpace(string(previous.pendingCause)) != "" {
			reason = previous.pendingCause
		}
		warning := transcript.CacheWarning{
			Scope: request.Scope, Reason: reason,
			CacheKey: textutil.Value(cacheKey),
		}
		observation.exactWarning = &warning
	}
	return observation, nil
}

func (t *requestCacheTracker) RecordInvalidation(cacheKey string, reason transcript.CacheWarningReason) {
	cacheKey = strings.TrimSpace(cacheKey)
	if cacheKey == "" || strings.TrimSpace(string(reason)) == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.lineage[cacheKey]
	if !ok {
		return
	}
	state.pendingCause = reason
	t.lineage[cacheKey] = state
}

func (t *requestCacheTracker) Clear(cacheKey string) {
	cacheKey = strings.TrimSpace(cacheKey)
	if cacheKey == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if state, ok := t.lineage[cacheKey]; ok {
		delete(t.lastSummaries, state.request.Scope)
		delete(t.lineage, cacheKey)
	}
}

func (t *requestCacheTracker) ResetAfterHistoryReplacement(cacheKey string) {
	cacheKey = strings.TrimSpace(cacheKey)
	if cacheKey == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.lineage[cacheKey]
	if !ok {
		return
	}
	delete(t.lastSummaries, state.request.Scope)
	state.request = persistedCacheRequestObserved{
		DigestVersion: requestCacheDigestVersion,
		CacheKey:      cacheKey,
		Scope:         state.request.Scope,
		MetadataHash:  state.request.MetadataHash,
	}
	state.pendingCause = ""
	state.suppressNextNonPostfix = true
	t.lineage[cacheKey] = state
}

func (t *requestCacheTracker) SnapshotMetadata(cacheKeys ...string) []session.CacheMetadataObservation {
	t.mu.Lock()
	defer t.mu.Unlock()
	var observations []session.CacheMetadataObservation
	for _, cacheKey := range cacheKeys {
		state, ok := t.lineage[cacheKey]
		if !ok || state.request.MetadataHash == nil {
			continue
		}
		observations = append(observations, session.CacheMetadataObservation{
			DigestVersion: state.request.DigestVersion,
			CacheKey:      cacheKey,
			Scope:         session.CacheScope(state.request.Scope),
			MetadataHash:  *state.request.MetadataHash,
		})
	}
	return observations
}

func (t *requestCacheTracker) RestoreMetadata(observations []session.CacheMetadataObservation) {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.lastSummaries)
	for _, observation := range observations {
		state := t.lineage[observation.CacheKey]
		state.request = persistedCacheRequestObserved{
			DigestVersion: observation.DigestVersion,
			CacheKey:      observation.CacheKey,
			Scope:         transcript.CacheWarningScope(observation.Scope),
			MetadataHash:  textutil.Value(observation.MetadataHash),
		}
		state.pendingCause = ""
		state.suppressNextNonPostfix = true
		t.lineage[observation.CacheKey] = state
	}
}

func (e *Engine) resetPromptCacheObservationBaselines() {
	if e == nil {
		return
	}
	cache := e.modelRequests().RequestCache()
	if cache == nil {
		return
	}
	cache.ResetAfterHistoryReplacement(e.conversationPromptCacheKey(e.SessionID()))
	cache.ResetAfterHistoryReplacement(e.conversationPromptCacheKey(reviewerSessionID(e.SessionID())))
}
func (t *requestCacheTracker) RecordResponse(response persistedCacheResponseObserved) {
	cacheKey := strings.TrimSpace(response.CacheKey)
	if cacheKey == "" {
		return
	}
	hadReuse := response.CachedInputTokens != nil && *response.CachedInputTokens > 0
	cachedInputTokens := 0
	if hadReuse {
		cachedInputTokens = *response.CachedInputTokens
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if response.DigestVersion <= 0 {
		response.DigestVersion = requestCacheDigestVersion
	}
	state, exists := t.lineage[cacheKey]
	if response.Purpose != nil && *response.Purpose == modelcontract.ProviderOperationPurposeCompaction {
		if !exists {
			return
		}
	} else {
		state.request = persistedCacheRequestObserved{
			DigestVersion: response.DigestVersion,
			CacheKey:      response.CacheKey,
			Scope:         response.Scope,
			ChunkCount:    response.ChunkCount,
			TerminalHash:  response.TerminalHash,
			MetadataHash:  textutil.Pointer(response.MetadataHash),
		}
		state.pendingCause = ""
		state.suppressNextNonPostfix = false
	}
	state.lastResponseHadReuse = hadReuse
	state.lastCachedInputTokens = cachedInputTokens
	state.hasResponse = true
	t.lineage[cacheKey] = state
}

func (e *Engine) observePromptCacheRequest(stepID string, prepared preparedCacheRequestObservation) error {
	if e == nil || e.modelRequests().RequestCache() == nil || strings.TrimSpace(prepared.request.CacheKey) == "" {
		return nil
	}
	record, err := sessionCacheRequestRecordFromRuntime(prepared.request)
	if err != nil {
		return fmt.Errorf("adapt cache request record: %w", err)
	}
	return e.steer(stepID, steering.CacheRequest[*outputReducer](record))
}

func (out *outputReducer) CacheRequest(record session.CacheRequestObservationRecord) error {
	stepID, err := out.requireExactStepID()
	if err != nil {
		return err
	}
	_, receipt, err := out.writer.AppendRecord(&stepID, record)
	return out.record(receipt, err)
}

func (e *Engine) prepareCacheObservedRequest(
	ctx context.Context,
	stepID string,
	client *observedModelClient,
	request llm.Request,
	purpose modelcontract.ProviderOperationPurpose,
	responseMode cacheResponseObservationMode,
) (cacheObservedRequest, error) {
	destination, err := client.capabilities(ctx)
	if err != nil {
		return cacheObservedRequest{}, err
	}
	return e.observeRequestForDestination(stepID, destination, request, purpose, responseMode)
}

// Generation and compaction supply private dispatch items. Callers retaining
// a request for another destination must pass a copy for this attempt.
func (e *Engine) observeRequestForDestination(
	stepID string,
	destination llm.ProviderCapabilities,
	request llm.Request,
	purpose modelcontract.ProviderOperationPurpose,
	responseMode cacheResponseObservationMode,
) (cacheObservedRequest, error) {
	request.Purpose = textutil.Value(purpose)
	items, omitted, err := prepareRetainedContext(request.Items, destination)
	if err != nil {
		return cacheObservedRequest{}, err
	}
	request.Items = items
	if omitted > 0 {
		receipt, err := e.steerWithCommitReceipt(stepID, steering.ReasoningOmission[*outputReducer](omitted))
		if err != nil {
			return cacheObservedRequest{}, err
		}
		if !receipt.Committed {
			return cacheObservedRequest{}, errors.New("reasoning omission warning persistence returned without a durable commit")
		}
	}
	tracker := e.modelRequests().RequestCache()
	var prepared preparedCacheRequestObservation
	if purpose == modelcontract.ProviderOperationPurposeGeneration && request.PromptCacheKey != "" {
		prepared, err = tracker.prepareFromSource(request, purpose, e.transcriptRuntimeState().chatStore)
	} else {
		prepared, err = tracker.Prepare(request, purpose)
	}
	if err != nil {
		return cacheObservedRequest{}, err
	}
	if err := e.observePromptCacheRequest(stepID, prepared); err != nil {
		return cacheObservedRequest{}, err
	}
	observeResponse := func(evidence modelcontract.ProviderUsageEvidence, usage llm.Usage) error {
		switch responseMode {
		case cacheResponseObservationExactStep:
			return e.observeProviderResponse(stepID, request, purpose, prepared, evidence, usage)
		case cacheResponseObservationRuntime:
			return e.observeProviderResponseRuntime(request, purpose, prepared, evidence, usage)
		default:
			panic(fmt.Sprintf("unsupported cache response observation mode %d", responseMode))
		}
	}
	return cacheObservedRequest{
		request:         request,
		inputs:          prepared.inputs,
		observeResponse: observeResponse,
	}, nil
}

func (r cacheObservedRequest) complete(evidence modelcontract.ProviderUsageEvidence, usage llm.Usage) error {
	if r.observeResponse == nil {
		panic("cache-observed request has no response observer")
	}
	return r.observeResponse(evidence, usage)
}

func cacheWarningEntryVisibility(mode config.CacheWarningMode) transcript.EntryVisibility {
	if normalized, ok := normalizeCacheWarningMode(mode); ok && normalized == config.CacheWarningModeVerbose {
		return transcript.EntryVisibilityOngoing
	}
	return transcript.EntryVisibilityDetail
}

func (e *Engine) observeProviderResponse(
	stepID string,
	request llm.Request,
	purpose modelcontract.ProviderOperationPurpose,
	prepared preparedCacheRequestObservation,
	evidence modelcontract.ProviderUsageEvidence,
	usage llm.Usage,
) error {
	provenance, err := exactSteeringProvenance(stepID)
	if err != nil {
		return err
	}
	return e.observeProviderResponseWithProvenance(
		provenance,
		request,
		purpose,
		prepared,
		evidence,
		usage,
	)
}

func (e *Engine) observeProviderResponseRuntime(
	request llm.Request,
	purpose modelcontract.ProviderOperationPurpose,
	prepared preparedCacheRequestObservation,
	evidence modelcontract.ProviderUsageEvidence,
	usage llm.Usage,
) error {
	return e.observeProviderResponseWithProvenance(
		sessionSteeringProvenance(),
		request,
		purpose,
		prepared,
		evidence,
		usage,
	)
}

func (e *Engine) observeProviderResponseWithProvenance(
	provenance steeringProvenance,
	request llm.Request,
	purpose modelcontract.ProviderOperationPurpose,
	prepared preparedCacheRequestObservation,
	evidence modelcontract.ProviderUsageEvidence,
	usage llm.Usage,
) error {
	if e == nil {
		return errors.New("provider response observer is unavailable")
	}
	evidence = evidence.Clone()
	if strings.TrimSpace(evidence.RequestedModel) == "" {
		evidence.RequestedModel = request.Model
	}
	operationID := uuid.NewString()
	sessionID := e.SessionID()
	observedPurpose := purpose
	observedAt := time.Now().UTC()
	response := persistedCacheResponseObserved{
		DigestVersion:     prepared.request.DigestVersion,
		CacheKey:          prepared.request.CacheKey,
		Scope:             prepared.request.Scope,
		ChunkCount:        prepared.request.ChunkCount,
		TerminalHash:      prepared.request.TerminalHash,
		MetadataHash:      textutil.Pointer(prepared.request.MetadataHash),
		CachedInputTokens: textutil.Pointer(usage.CachedInputTokens),
		OperationID:       &operationID,
		SessionID:         &sessionID,
		Purpose:           &observedPurpose,
		ObservedAt:        &observedAt,
		ProviderUsage:     &evidence,
	}
	hasCacheFacts := strings.TrimSpace(prepared.request.CacheKey) != ""
	var warning *transcript.CacheWarning
	if hasCacheFacts && prepared.exactWarning != nil && e.cfg.CacheWarningMode != config.CacheWarningModeOff {
		warning = copyCacheWarning(prepared.exactWarning)
		// History replacement also discards cached history, so its token delta
		// cannot measure the loss caused by a metadata mutation.
		if !prepared.historyReplaced {
			if lostInputTokens := lostCachedInputTokens(prepared, usage); lostInputTokens > 0 {
				warning.LostInputTokens = textutil.Value(lostInputTokens)
			}
		}
	} else if hasCacheFacts && shouldWarnOnCacheReuseDrop(e.cfg.CacheWarningMode, prepared, usage) {
		lostInputTokens := lostCachedInputTokens(prepared, usage)
		if lostInputTokens > 0 {
			warning = &transcript.CacheWarning{
				Scope: prepared.request.Scope, Reason: transcript.CacheWarningReasonReuseDropped,
				CacheKey:        textutil.Value(prepared.request.CacheKey),
				LostInputTokens: textutil.Value(lostInputTokens),
			}
		}
	}
	_, err := e.steerWithCommitReceiptRaw(provenance, steering.ProviderObservation[*outputReducer](response, warning))
	return err
}

func (out *outputReducer) ProviderObservation(response persistedCacheResponseObserved, warning *transcript.CacheWarning) error {
	records := make([]session.EventRecordPayload, 0, 2)
	if warning != nil {
		record, recordErr := sessionCacheWarningRecordFromRuntime(*warning)
		if recordErr != nil {
			return fmt.Errorf("adapt cache warning record: %w", recordErr)
		}
		records = append(records, record)
	}
	responseRecord, responseErr := sessionCacheResponseRecordFromRuntime(response)
	if responseErr != nil {
		return fmt.Errorf("adapt cache response record: %w", responseErr)
	}
	records = append(records, responseRecord)
	visibility := cacheWarningEntryVisibility(out.cfg.CacheWarningMode)
	stepID := out.stepID()
	appended, receipt, appendErr := out.writer.AppendRecordsAtomic(stepID, records)
	out.receipt = receipt
	if !receipt.Committed {
		return appendErr
	}
	out.modelRequests().RequestCache().RecordResponse(response)
	if warning == nil {
		return appendErr
	}
	if len(appended) != len(records) {
		return errors.Join(appendErr, fmt.Errorf("provider observation appended %d records, want %d", len(appended), len(records)))
	}
	warningProvenance, provenanceErr := transcriptProvenanceFromRecord(appended[0])
	if provenanceErr != nil {
		return errors.Join(appendErr, provenanceErr)
	}
	out.transcriptRuntimeState().CountCacheWarning(*warning)
	return errors.Join(appendErr, out.emitRaw(Event{
		Kind:                       EventCacheWarning,
		StepID:                     stepID,
		CacheWarning:               copyCacheWarning(warning),
		CacheWarningVisibility:     visibility,
		CommittedTranscriptChanged: true,
		CommittedProvenance:        &warningProvenance,
	}))
}

func shouldWarnOnCacheReuseDrop(mode config.CacheWarningMode, prepared preparedCacheRequestObservation, usage llm.Usage) bool {
	if mode == config.CacheWarningModeOff {
		return false
	}
	if prepared.exactWarning != nil || !prepared.hasPreviousResponse || !prepared.previousHadReuse {
		return false
	}
	return usage.CachedInputTokens != nil && *usage.CachedInputTokens <= 0
}

func lostCachedInputTokens(prepared preparedCacheRequestObservation, usage llm.Usage) int {
	if !prepared.hasPreviousResponse || usage.CachedInputTokens == nil {
		return 0
	}
	previous := prepared.previousCachedInputTokens
	if previous < 0 {
		previous = 0
	}
	current := 0
	if usage.CachedInputTokens != nil && *usage.CachedInputTokens > 0 {
		current = *usage.CachedInputTokens
	}
	if previous <= current {
		return 0
	}
	return previous - current
}

func copyCacheWarning(in *transcript.CacheWarning) *transcript.CacheWarning {
	if in == nil {
		return nil
	}
	copyWarning := *in
	return &copyWarning
}
