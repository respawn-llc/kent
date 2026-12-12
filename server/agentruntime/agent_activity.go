package runtime

import (
	"fmt"
	"time"
)

func (e *Engine) recordAgentActivity(stepID string, completedAt time.Time) {
	if err := e.steer(stepID, steerAgentActivityIntent(completedAt)); err != nil {
		e.surfaceRunError(fmt.Errorf("record model/tool activity: %w", err))
	}
}
