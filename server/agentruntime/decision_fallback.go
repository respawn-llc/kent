package runtime

import (
	"context"
	"errors"
	"log/slog"

	"core/server/llm"
	"core/shared/config"
	"core/shared/transcriptmodel"
)

func (e *Engine) decideBatch(ctx context.Context, step string, b llm.DecisionBatch) (llm.DecisionResult, error) {
	result, err := llm.RetryDecision(ctx, generateRetryDelays, func() (llm.DecisionResult, error) { return e.nativeDecision(ctx, step, b) })
	if err == nil || ctx.Err() != nil || llm.IsContextLengthOverflowError(err) || errors.Is(err, llm.ErrProviderObservation) || e.cfg.Decision.Nano == nil {
		return result, err
	}
	e.decisionWarning(step, transcript.DecisionFallback)
	result, nanoErr := e.cfg.Decision.Nano(ctx, b, func(id config.ConnectionID, model string) *llm.ProviderAttemptObservation {
		return e.nanoDecisionObservation(step, id, model)
	})
	if nanoErr != nil {
		return result, errors.Join(err, nanoErr)
	}
	return result, nil
}

func (e *Engine) decisionWarning(step, reason string) {
	if err := e.steer(step, steerLocalEntryIntent(storedLocalEntry{Visibility: transcript.EntryVisibilityOngoing, Role: string(transcript.EntryRoleWarning), Decision: &transcript.DecisionNotice{Reason: reason, Connection: e.cfg.Decision.Target.ID}})); err != nil {
		slog.Error("publish compaction decision warning", "error", err)
	}
}
