package runtime

import (
	"log/slog"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
)

func (e *Engine) turnStateReporter(stepID string, dispatch *llm.CodexDispatchContext) func() {
	return func() {
		if !dispatch.ObservedInvalidTurnState() {
			return
		}
		if err := e.steer(stepID, steering.ProviderTurnStateInvalid[*outputReducer]()); err != nil {
			slog.Error(
				"publish provider turn-state diagnostic",
				"category", EventProviderTurnStateInvalid,
				"step_id", stepID,
				"error", err,
			)
			return
		}
		dispatch = nil
	}
}
