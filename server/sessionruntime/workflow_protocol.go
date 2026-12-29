package sessionruntime

import (
	"errors"

	"core/shared/runtimeids"
)

func (a *Authority) RecordWorkflowProtocolViolation(
	scopeID runtimeids.ExecutionScopeID,
	maxCount int,
) (int64, bool, error) {
	if maxCount <= 0 {
		return 0, false, errors.New("workflow protocol violation cap must be positive")
	}
	var count int64
	err := a.withWorkflowAgentBudget(scopeID, func(violations *int64) {
		*violations++
		count = *violations
	})
	return count, count >= int64(maxCount), err
}

func (a *Authority) ResetWorkflowProtocolViolationBudget(scopeID runtimeids.ExecutionScopeID) error {
	return a.withWorkflowAgentBudget(scopeID, func(violations *int64) {
		*violations = 0
	})
}

func (a *Authority) withWorkflowAgentBudget(scopeID runtimeids.ExecutionScopeID, update func(*int64)) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if scopeID.IsZero() {
		return errors.New("workflow exact execution scope id is required")
	}
	handle, live := a.ExecutionByScope(scopeID)
	if !live || handle.Scope().Kind() != ExecutionScopeAgent {
		return ErrExecutionNoLongerLive
	}
	if _, ok := handle.Scope().Workflow(); !ok {
		return ErrExecutionNoLongerLive
	}
	return a.WithExactExecution(handle, func() error {
		update(&handle.(*execution).protocolViolations)
		return nil
	})
}
