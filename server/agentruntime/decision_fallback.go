package runtime

import (
	"context"
	"errors"
	"log/slog"

	"core/server/llm"
	"core/shared/config"
	"core/shared/transcriptmodel"
)

func (e *Engine) decideBatch(ctx context.Context, step string, b llm.DecisionBatch) (result llm.DecisionResult, nativeOverflow bool, err error) {
	d := e.cfg.Decision
	native, nativeErr := llm.RetryDecision(ctx, generateRetryDelays, func() (llm.DecisionResult, error) { return e.nativeDecision(ctx, step, b) })
	if nativeErr == nil || ctx.Err() != nil || errors.Is(nativeErr, llm.ErrProviderObservation) {
		return native, false, nativeErr
	}
	if llm.IsContextLengthOverflowError(nativeErr) {
		return native, true, nativeErr
	}
	if llm.IsAuthenticationError(nativeErr) {
		e.decisionWarning(step, transcript.DecisionAuthentication, d.Target.ID)
	}
	if d.Nano == nil {
		return native, false, nativeErr
	}
	e.decisionWarning(step, transcript.DecisionFallback, d.Target.ID)
	nano, nanoErr := d.Nano(ctx, b, func(id config.ConnectionID, model string) *llm.ProviderAttemptObservation {
		return e.nanoDecisionObservation(step, id, model)
	})
	if nanoErr != nil {
		var authErr *llm.AuthError
		if errors.As(nanoErr, &authErr) && authErr.ConnectionID != nil {
			e.decisionWarning(step, transcript.DecisionAuthentication, *authErr.ConnectionID)
		}
		return nano, false, errors.Join(nativeErr, nanoErr)
	}
	return nano, false, nil
}

func (e *Engine) decisionWarning(step, reason string, connection config.ConnectionID) {
	if err := e.steer(step, steerLocalEntryIntent(storedLocalEntry{Visibility: transcript.EntryVisibilityOngoing, Role: string(transcript.EntryRoleWarning), Decision: &transcript.DecisionNotice{Reason: reason, Connection: connection}})); err != nil {
		slog.Error("publish compaction decision warning", "error", err)
	}
}
