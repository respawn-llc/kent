package runtime

import (
	"core/server/agentruntime/internal/steering"
	"core/shared/config"
)

func (e *Engine) PrepareConnectionReplacement(replacement config.ConnectionReplacement) error {
	return e.steerRuntime(steering.ConnectionReplacement[*outputReducer](replacement))
}

func (e *Engine) PublishConnectionReplacement() error {
	replacement := e.transcriptRuntimeState().ConnectionReplacement()
	if replacement == nil {
		return nil
	}
	return e.steerRuntime(steering.ConnectionReplaced[*outputReducer](*replacement))
}
