package runtime

import (
	"fmt"
	"slices"
	"strings"

	"core/server/agentruntime/internal/steering"
)

// ClearFailedExecutionClaims is called while the failed or interrupted
// execution still owns admission.
func (e *Engine) ClearFailedExecutionClaims() error {
	if e.cfg.Leases == nil {
		return nil
	}
	sessionID := e.SessionIdentity().ID
	cleared := e.cfg.Leases.Clear(sessionID)
	if len(cleared.Released)+len(cleared.Canceled) == 0 {
		return nil
	}
	if e.closed.Load() {
		return fmt.Errorf("persist resource claim loss notice: %w", ErrEngineClosed)
	}
	var notice strings.Builder
	notice.WriteString("The previous execution ended unsuccessfully. Kent cleared its resource claims.")
	if len(cleared.Released) > 0 {
		notice.WriteString("\nReleased leases: " + quotedResourceNames(cleared.Released) + ".")
	}
	if len(cleared.Canceled) > 0 {
		notice.WriteString("\nCanceled pending claims: " + quotedResourceNames(cleared.Canceled) + ".")
	}
	notice.WriteString("\nClaim these resources again if you still need them.")
	receipt, err := e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), steering.ModelFeedback[*outputReducer](notice.String()))
	if receipt.Committed && len(cleared.Released) > 0 {
		e.cfg.Leases.AnnouncedRelease(sessionID, cleared.Released)
	}
	if err != nil {
		return fmt.Errorf("persist resource claim loss notice: %w", err)
	}
	return nil
}

func quotedResourceNames(names []string) string {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		quoted = append(quoted, fmt.Sprintf("%q", name))
	}
	slices.Sort(quoted)
	return strings.Join(quoted, ", ")
}
