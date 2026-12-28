package runtime

import (
	"context"
	"errors"
	"log/slog"
	"net"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/shared/config"
	"core/shared/transcriptmodel"
)

func (e *Engine) decideBatch(ctx context.Context, step string, b llm.DecisionBatch) (result llm.DecisionResult, nativeOverflow bool, err error) {
	d := e.cfg.Decision
	schedule := llm.GenerationRetrySchedule{Failures: generateRetryDelays, StreamStalls: idleStallRetryDelays}
	native, nativeErr := llm.RetryDecision(ctx, schedule, func() (llm.DecisionResult, error) { return e.nativeDecision(ctx, step, b) })
	if nativeErr == nil {
		return native, false, nil
	}
	logDecisionBatchFailure(ctx, step, "native", &d.Target.ID, nativeErr)
	if ctx.Err() != nil || errors.Is(nativeErr, llm.ErrProviderObservation) {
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
	nano, nanoConnection, nanoErr := d.Nano(ctx, b, func(id config.ConnectionID, model string) *llm.ProviderAttemptObservation {
		return e.nanoDecisionObservation(step, id, model)
	})
	if nanoErr != nil {
		logDecisionBatchFailure(ctx, step, "nano", nanoConnection, nanoErr)
		if nanoConnection != nil && llm.IsAuthenticationError(nanoErr) {
			e.decisionWarning(step, transcript.DecisionAuthentication, *nanoConnection)
		}
		return nano, false, errors.Join(nativeErr, nanoErr)
	}
	return nano, false, nil
}

func logDecisionBatchFailure(ctx context.Context, step, operation string, connection *config.ConnectionID, err error) {
	var providerErr *llm.ProviderAPIError
	errors.As(err, &providerErr)
	var networkErr net.Error
	category := "unknown"
	switch {
	case errors.Is(err, llm.ErrProviderObservation):
		category = "provider_observation"
	case errors.Is(err, context.Canceled):
		category = "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, llm.ErrModelStreamStalled):
		category = "timeout"
	case llm.IsAuthenticationError(err):
		category = "authentication"
	case llm.IsContextLengthOverflowError(err):
		category = "context_overflow"
	case providerErr != nil:
		category = "provider_rejection"
	case errors.Is(err, llm.ErrInvalidRequest):
		category = "invalid_batch"
	case errors.Is(err, llm.ErrDecisionTransport):
		category = "transport_failure"
	case errors.As(err, &networkErr):
		category = "transport_failure"
		if networkErr.Timeout() {
			category = "timeout"
		}
	}
	attrs := []slog.Attr{slog.String("step_id", step), slog.String("operation", operation), slog.String("category", category)}
	if connection != nil {
		attrs = append(attrs, slog.String("connection_id", string(*connection)))
	}
	if providerErr != nil && providerErr.StatusCode != nil {
		attrs = append(attrs, slog.Int("status_code", *providerErr.StatusCode))
	}
	slog.LogAttrs(ctx, slog.LevelWarn, "compaction Decision batch failed", attrs...)
}

func (e *Engine) decisionWarning(step string, reason transcript.DecisionNoticeReason, connection config.ConnectionID) {
	if err := e.steer(step, steering.DecisionNotice[*outputReducer](transcript.DecisionNotice{Reason: reason, Connection: connection})); err != nil {
		slog.Error("publish compaction decision warning", "error", err)
	}
}

func (out *outputReducer) DecisionNotice(notice transcript.DecisionNotice) error {
	return out.local(storedLocalEntry{
		Visibility:         transcript.EntryVisibilityOngoing,
		Role:               string(transcript.EntryRoleWarning),
		LocalNoticePayload: transcript.LocalNoticePayload{Decision: &notice},
	})
}
