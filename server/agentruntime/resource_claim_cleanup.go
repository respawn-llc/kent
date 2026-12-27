package runtime

import (
	"fmt"
	"slices"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/leases"
)

// ClearFailedExecutionClaims is called while the failed or interrupted
// execution still owns admission.
func (e *Engine) ClearFailedExecutionClaims() error {
	if e.cfg.Leases == nil {
		return nil
	}
	sessionID := e.SessionIdentity().ID
	var released, canceled []string
	for _, resource := range e.cfg.Leases.Clear(sessionID) {
		if slices.ContainsFunc(resource.Holders, func(grant leases.Grant) bool { return grant.Session == sessionID }) {
			released = append(released, fmt.Sprintf("%q", resource.Name))
		}
		if slices.ContainsFunc(resource.Queue, func(waiter leases.Waiter) bool { return waiter.Session == sessionID }) {
			canceled = append(canceled, fmt.Sprintf("%q", resource.Name))
		}
	}
	if len(released) == 0 && len(canceled) == 0 {
		return nil
	}
	var notice strings.Builder
	notice.WriteString("The previous execution ended unsuccessfully. Kent cleared its resource claims.")
	if len(released) > 0 {
		slices.Sort(released)
		notice.WriteString("\nReleased leases: " + strings.Join(released, ", ") + ".")
	}
	if len(canceled) > 0 {
		slices.Sort(canceled)
		notice.WriteString("\nCanceled pending claims: " + strings.Join(canceled, ", ") + ".")
	}
	notice.WriteString("\nClaim these resources again if you still need them.")
	if err := e.steerInterruption(steering.ModelFeedback[*outputReducer](notice.String())); err != nil {
		return fmt.Errorf("persist resource claim loss notice: %w", err)
	}
	e.cfg.Leases.Announced(sessionID, leases.Holdings{}, false)
	return nil
}
