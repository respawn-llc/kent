package runtime

import (
	"core/server/agentruntime/internal/steering"
	"fmt"
	"time"
)

func (e *Engine) recordAgentActivity(stepID string, completedAt time.Time) {
	if err := e.steer(stepID, steering.AgentActivity[*outputReducer](completedAt)); err != nil {
		e.surfaceRunError(fmt.Errorf("record model/tool activity: %w", err))
	}
}
