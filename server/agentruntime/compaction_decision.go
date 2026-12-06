package runtime

import (
	"context"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/modelcontract"
	"core/shared/textutil"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/google/uuid"
	"time"
)

type CompactionDecision struct {
	Nano    func(context.Context, llm.NanoPrepareRequest) (llm.Response, error)
	Target  llm.DecisionTarget
	Request func(context.Context, llm.DecisionBatch, func([]byte) error) (llm.DecisionResult, error)
}

type decisionObservation struct {
	engine     *Engine
	step       string
	connection config.ConnectionID
	model      string
	operation  string
}

func (e *Engine) observeDecision(step string, id config.ConnectionID, model string) decisionObservation {
	return decisionObservation{e, step, id, model, uuid.NewString()}
}

func (e *Engine) nanoDecisionObservation(step string, id config.ConnectionID, model string) *llm.ProviderAttemptObservation {
	var attempt decisionObservation
	return &llm.ProviderAttemptObservation{Dispatch: func(body []byte) error {
		attempt = e.observeDecision(step, id, model)
		return attempt.dispatch(body)
	}, Response: func(r llm.Response) error { return attempt.response(r.ProviderEvidence, &r.Usage) }}
}

func (o decisionObservation) dispatch(body []byte) error {
	metadata, err := json.Marshal(struct {
		Connection config.ConnectionID
		Model      string
		Purpose    modelcontract.ProviderOperationPurpose
	}{o.connection, o.model, modelcontract.ProviderOperationPurposeCompaction})
	if err != nil {
		return err
	}
	prefix := extendPromptCacheDigest(make([]byte, sha256.Size), metadata)
	record := session.CacheRequestObservationRecord{DigestVersion: session.CacheDigestV1, ChunkCount: 2, TerminalHash: hex.EncodeToString(extendPromptCacheDigest(prefix, body)), MetadataHash: textutil.Value(hex.EncodeToString(prefix)), OperationID: &o.operation, ConnectionID: &o.connection, Purpose: textutil.Value(modelcontract.ProviderOperationPurposeCompaction)}
	_, _, err = o.engine.eventLog.AppendRecord(&o.step, record)
	return err
}

func (o decisionObservation) response(evidence modelcontract.ProviderUsageEvidence, usage *llm.Usage) error {
	r := persistedCacheResponseObserved{OperationID: &o.operation, SessionID: textutil.Value(o.engine.SessionID()), Purpose: textutil.Value(modelcontract.ProviderOperationPurposeCompaction), ObservedAt: textutil.Value(time.Now().UTC()), ProviderUsage: &evidence}
	if usage != nil {
		r.CachedInputTokens = usage.CachedInputTokens
	}
	record, err := sessionCacheResponseRecordFromRuntime(r)
	if err != nil {
		return err
	}
	record.ConnectionID = &o.connection
	_, err = o.engine.steerWithCommitReceipt(o.step, steerProviderObservationIntent([]session.EventRecordPayload{record}, r, nil, cacheWarningEntryVisibility(o.engine.cfg.CacheWarningMode), true))
	return err
}

func (e *Engine) nativeDecision(ctx context.Context, step string, batch llm.DecisionBatch) (llm.DecisionResult, error) {
	d := e.cfg.Decision
	observation := e.observeDecision(step, d.Target.ID, d.Target.Model)
	result, err := d.Request(ctx, batch, observation.dispatch)
	if err != nil {
		return llm.DecisionResult{}, err
	}
	err = observation.response(modelcontract.ProviderUsageEvidence{ProviderID: textutil.Value(string(d.Target.Definition.Protocol)), RequestedModel: d.Target.Model, ServedModel: result.ServedModel, Usage: result.RawUsage}, result.Usage)
	return result, err
}
