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
	"errors"
	"github.com/google/uuid"
	"time"
)

type CompactionDecision struct {
	Nano    llm.NanoDecision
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
	}{o.connection, o.model, modelcontract.ProviderOperationPurposeCompactionDecision})
	if err != nil {
		return err
	}
	prefix := extendPromptCacheDigest(make([]byte, sha256.Size), metadata)
	record := session.CacheRequestObservationRecord{DigestVersion: session.CacheDigestV1, ChunkCount: 2, TerminalHash: hex.EncodeToString(extendPromptCacheDigest(prefix, body)), MetadataHash: textutil.Value(hex.EncodeToString(prefix)), OperationID: &o.operation, ConnectionID: &o.connection, Purpose: textutil.Value(modelcontract.ProviderOperationPurposeCompactionDecision)}
	_, _, err = o.engine.eventLog.AppendRecord(&o.step, record)
	return observationFailure(err)
}

func observationFailure(err error) error {
	if err == nil {
		return nil
	}
	return errors.Join(llm.ErrProviderObservation, err)
}

func (o decisionObservation) response(evidence modelcontract.ProviderUsageEvidence, usage *llm.Usage) error {
	record := session.CacheResponseObservationRecord{ConnectionID: &o.connection, OperationID: &o.operation, SessionID: textutil.Value(o.engine.SessionID()), Purpose: textutil.Value(modelcontract.ProviderOperationPurposeCompactionDecision), ObservedAt: textutil.Value(time.Now().UTC()), ProviderUsage: &evidence}
	if usage != nil {
		record.CachedInputTokens = usage.CachedInputTokens
	}
	_, err := o.engine.steerWithCommitReceipt(o.step, providerObservationIntent(steeringProviderObservation{records: []session.EventRecordPayload{record}}))
	return observationFailure(err)
}

func (e *Engine) nativeDecision(ctx context.Context, step string, batch llm.DecisionBatch) (llm.DecisionResult, error) {
	d := e.cfg.Decision
	observation := e.observeDecision(step, d.Target.ID, d.Target.Model)
	result, err := d.Request(ctx, batch, observation.dispatch)
	if err != nil {
		return llm.DecisionResult{}, err
	}
	err = observation.response(modelcontract.ProviderUsageEvidence{ProviderID: textutil.Value(string(config.ConnectionSystemOne)), RequestedModel: d.Target.Model, ServedModel: result.ServedModel, Usage: result.RawUsage}, result.Usage)
	return result, err
}
