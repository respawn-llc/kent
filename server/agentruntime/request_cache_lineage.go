package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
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
	observeResponse func(modelcontract.ProviderUsageEvidence, llm.Usage) error
}

type requestCacheTracker struct {
	mu      sync.Mutex
	lineage map[string]requestCacheLineage
}

func newRequestCacheTracker() *requestCacheTracker {
	return &requestCacheTracker{lineage: make(map[string]requestCacheLineage)}
}

func (t *requestCacheTracker) Prepare(req llm.Request, purpose modelcontract.ProviderOperationPurpose) (preparedCacheRequestObservation, error) {
	cacheKey := strings.TrimSpace(req.PromptCacheKey)
	if cacheKey == "" {
		return preparedCacheRequestObservation{}, nil
	}
	shape, err := summarizePromptCacheRequest(req)
	if err != nil {
		return preparedCacheRequestObservation{}, err
	}
	request := persistedCacheRequestObserved{
		DigestVersion: requestCacheDigestVersion,
		CacheKey:      cacheKey,
		Scope:         req.PromptCacheScope,
		ChunkCount:    shape.chunkCount,
		TerminalHash:  shape.terminalHash,
		MetadataHash:  textutil.Value(shape.prefixHashes[1]),
	}
	observation := preparedCacheRequestObservation{request: request}

	t.mu.Lock()
	defer t.mu.Unlock()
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
	delete(t.lineage, cacheKey)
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
	request.Purpose = textutil.Value(purpose)
	destination, err := client.capabilities(ctx)
	if err != nil {
		return cacheObservedRequest{}, err
	}
	var omitted int
	request.Items, omitted, err = prepareRetainedContext(llm.CloneResponseItems(request.Items), destination)
	if err != nil {
		return cacheObservedRequest{}, err
	}
	if omitted > 0 {
		receipt, err := e.steerWithCommitReceipt(stepID, steering.ReasoningOmission[*outputReducer](omitted))
		if err != nil {
			return cacheObservedRequest{}, err
		}
		if !receipt.Committed {
			return cacheObservedRequest{}, errors.New("reasoning omission warning persistence returned without a durable commit")
		}
	}
	prepared, err := e.modelRequests().RequestCache().Prepare(request, purpose)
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
		observeResponse: observeResponse,
	}, nil
}

func (r cacheObservedRequest) complete(evidence modelcontract.ProviderUsageEvidence, usage llm.Usage) error {
	if r.observeResponse == nil {
		panic("cache-observed request has no response observer")
	}
	return observationFailure(r.observeResponse(evidence, usage))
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
	record, err := sessionCacheResponseRecordFromRuntime(response)
	if err != nil {
		return fmt.Errorf("adapt cache response record: %w", err)
	}
	_, err = e.steerWithCommitReceiptRaw(provenance, steering.ProviderObservation[*outputReducer](record, warning))
	return err
}

func (out *outputReducer) ProviderObservation(response session.CacheResponseObservationRecord, warning *transcript.CacheWarning) error {
	records := make([]session.EventRecordPayload, 0, 2)
	if warning != nil {
		record, recordErr := sessionCacheWarningRecordFromRuntime(*warning)
		if recordErr != nil {
			return fmt.Errorf("adapt cache warning record: %w", recordErr)
		}
		records = append(records, record)
	}
	records = append(records, response)
	visibility := cacheWarningEntryVisibility(out.cfg.CacheWarningMode)
	stepID := out.stepID()
	appended, receipt, appendErr := out.writer.AppendRecordsAtomic(stepID, records)
	out.receipt = receipt
	if !receipt.Committed {
		return appendErr
	}
	if response.CacheKey != nil {
		out.modelRequests().RequestCache().RecordResponse(persistedCacheResponseObservedFromSessionRecord(response))
	}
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

type promptCacheRequestSummary struct {
	chunkCount   int
	terminalHash string
	prefixHashes []string
}

func (s promptCacheRequestSummary) HasPrefix(chunkCount int, terminalHash string) bool {
	if chunkCount < 0 || chunkCount >= len(s.prefixHashes) {
		return false
	}
	return s.prefixHashes[chunkCount] == strings.TrimSpace(terminalHash)
}

func summarizePromptCacheRequest(req llm.Request) (promptCacheRequestSummary, error) {
	chunks, err := promptCacheChunks(req)
	if err != nil {
		return promptCacheRequestSummary{}, err
	}
	prefixHashes := make([]string, 1, len(chunks)+1)
	state := make([]byte, sha256.Size)
	prefixHashes[0] = hex.EncodeToString(state)
	for _, chunk := range chunks {
		state = extendPromptCacheDigest(state, chunk)
		prefixHashes = append(prefixHashes, hex.EncodeToString(state))
	}
	return promptCacheRequestSummary{
		chunkCount:   len(chunks),
		terminalHash: prefixHashes[len(prefixHashes)-1],
		prefixHashes: prefixHashes,
	}, nil
}

func promptCacheChunks(req llm.Request) ([][]byte, error) {
	var structuredOutput *promptCacheStructuredOutput
	if req.StructuredOutput != nil {
		structuredOutput = &promptCacheStructuredOutput{
			Name:        req.StructuredOutput.Name,
			Description: req.StructuredOutput.Description,
			Strict:      req.StructuredOutput.Schema.Strict(),
			Schema:      compactPreparedSchema(req.StructuredOutput.Schema),
		}
	}
	metadata, err := json.Marshal(promptCacheMetadata{
		Model:            req.Model,
		SystemPrompt:     req.SystemPrompt,
		Tools:            promptCacheTools(req.Tools),
		StructuredOutput: structuredOutput,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal prompt cache metadata: %w", err)
	}
	chunks := make([][]byte, 0, len(req.Items)+1)
	chunks = append(chunks, metadata)
	for _, item := range req.Items {
		encoded, err := json.Marshal(promptCacheItemFromResponse(item))
		if err != nil {
			return nil, fmt.Errorf("marshal prompt cache item: %w", err)
		}
		chunks = append(chunks, encoded)
	}
	return chunks, nil
}

type promptCacheMetadata struct {
	Model            string                       `json:"model"`
	SystemPrompt     string                       `json:"system_prompt,omitempty"`
	Tools            []promptCacheTool            `json:"tools,omitempty"`
	StructuredOutput *promptCacheStructuredOutput `json:"structured_output,omitempty"`
}

type promptCacheTool struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Schema      string `json:"schema,omitempty"`
}

type promptCacheStructuredOutput struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Strict      bool   `json:"strict,omitempty"`
	Schema      string `json:"schema,omitempty"`
}

type promptCacheItem struct {
	Type             llm.ResponseItemType `json:"type,omitempty"`
	Role             *llm.Role            `json:"role,omitempty"`
	MessageType      *llm.MessageType     `json:"message_type,omitempty"`
	SourcePath       *string              `json:"source_path,omitempty"`
	Phase            *llm.MessagePhase    `json:"phase,omitempty"`
	ID               *string              `json:"id,omitempty"`
	Name             *string              `json:"name,omitempty"`
	CallID           *string              `json:"call_id,omitempty"`
	Content          *string              `json:"content,omitempty"`
	CompactContent   *string              `json:"compact_content,omitempty"`
	ToolPresentation string               `json:"tool_presentation,omitempty"`
	Arguments        string               `json:"arguments,omitempty"`
	Output           string               `json:"output,omitempty"`
	ReasoningSummary []llm.ReasoningEntry `json:"reasoning_summary,omitempty"`
	EncryptedContent *string              `json:"encrypted_content,omitempty"`
	Raw              string               `json:"raw,omitempty"`
}

func promptCacheTools(tools []llm.Tool) []promptCacheTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]promptCacheTool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, promptCacheTool{
			Name:        tool.Name,
			Description: tool.Description,
			Schema:      compactPreparedSchema(tool.Schema),
		})
	}
	return out
}

func promptCacheItemFromResponse(item llm.ResponseItem) promptCacheItem {
	return promptCacheItem{
		Type:             item.Type,
		Role:             textutil.Pointer(item.Role),
		MessageType:      textutil.Pointer(item.MessageType),
		SourcePath:       textutil.Pointer(item.SourcePath),
		Phase:            textutil.Pointer(item.Phase),
		ID:               textutil.Pointer(item.ID),
		Name:             textutil.Pointer(item.Name),
		CallID:           textutil.Pointer(item.CallID),
		Content:          textutil.Pointer(item.Content),
		CompactContent:   textutil.Pointer(item.CompactContent),
		ToolPresentation: compactJSONRaw(item.ToolPresentation),
		Arguments:        compactJSONRaw(item.Arguments),
		Output:           compactJSONRaw(item.Output),
		ReasoningSummary: append([]llm.ReasoningEntry(nil), item.ReasoningSummary...),
		EncryptedContent: textutil.Pointer(item.EncryptedContent),
		Raw:              compactJSONRaw(item.Raw),
	}
}

func compactJSONRaw(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err == nil {
		return compact.String()
	}
	return string(trimmed)
}

type preparedSchema interface {
	Prepared() bool
	JSON() []byte
}

func compactPreparedSchema(schema preparedSchema) string {
	if !schema.Prepared() {
		return ""
	}
	return compactJSONRaw(json.RawMessage(schema.JSON()))
}

func extendPromptCacheDigest(previous []byte, chunk []byte) []byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte{requestCacheDigestVersion})
	_, _ = hash.Write(previous)
	length := make([]byte, 8)
	binary.BigEndian.PutUint64(length, uint64(len(chunk)))
	_, _ = hash.Write(length)
	_, _ = hash.Write(chunk)
	return hash.Sum(nil)
}
