package sessionruntime

import (
	"errors"

	"core/shared/runtimeids"
)

func (a *Authority) RecordWorkflowProtocolViolation(
	scopeID runtimeids.ExecutionScopeID,
	maxCount int,
) (int64, bool, error) {
	if a == nil {
		return 0, false, errors.New("session runtime authority is required")
	}
	if scopeID.IsZero() {
		return 0, false, errors.New("workflow exact execution scope id is required")
	}
	if maxCount <= 0 {
		return 0, false, errors.New("workflow protocol violation cap must be positive")
	}
	var count int64
	err := a.withExactExecution(scopeID, func(exact *execution) error {
		if _, workflowScoped := exact.scope.Workflow(); !workflowScoped {
			return ErrExecutionNoLongerLive
		}
		exact.protocolViolations++
		count = exact.protocolViolations
		return nil
	})
	return count, count >= int64(maxCount), err
}

func (a *Authority) ResetWorkflowProtocolViolationBudget(scopeID runtimeids.ExecutionScopeID) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if scopeID.IsZero() {
		return errors.New("workflow exact execution scope id is required")
	}
	return a.withExactExecution(scopeID, func(exact *execution) error {
		if _, workflowScoped := exact.scope.Workflow(); !workflowScoped {
			return ErrExecutionNoLongerLive
		}
		exact.protocolViolations = 0
		return nil
	})
}
