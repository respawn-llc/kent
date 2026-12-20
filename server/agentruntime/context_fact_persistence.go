package runtime

import (
	"fmt"

	"core/server/agentruntime/internal/steering"
)

func (e *Engine) persistManualCompactEligibilityBestEffort(stepID string, eligible bool) {
	if e == nil || e.store == nil {
		return
	}
	if err := e.store.SetManualCompactEligibility(eligible); err != nil {
		e.reportContextFactPersistenceError(stepID, "manual Compact eligibility", err)
		return
	}
}

func (e *Engine) persistCompletedCompactionFactsBestEffort(
	stepID string,
	completedCompactionCount int,
) {
	if e == nil || e.store == nil {
		return
	}
	if err := e.store.SetSessionContextFacts(completedCompactionCount, false); err != nil {
		e.reportContextFactPersistenceError(stepID, "completed compaction", err)
		return
	}
}

func (e *Engine) reportContextFactPersistenceError(stepID, field string, err error) {
	if err == nil {
		return
	}
	diagnostic := fmt.Errorf("persist Session Context %s: %w", field, err)
	if steerErr := e.steer(stepID, steering.ContextFactsPersistFailed[*outputReducer](diagnostic.Error())); steerErr != nil {
		e.surfaceRunError(fmt.Errorf("%w; surface diagnostic: %v", diagnostic, steerErr))
	}
}
