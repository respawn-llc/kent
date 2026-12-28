package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/leases"
)

// ClearFailedExecutionClaims is called while the failed or interrupted
// execution still owns admission.
func (e *Engine) ClearFailedExecutionClaims() error {
	return e.publishClaimLoss(e.clearExecutionClaims())
}

func (e *Engine) clearExecutionClaims() *leases.ClearedClaims {
	if e.cfg.Leases == nil {
		return nil
	}
	cleared := e.cfg.Leases.Clear(e.liveRun.sessionID)
	if len(cleared.Released)+len(cleared.Canceled) == 0 {
		return nil
	}
	return &cleared
}

// A retained Run owns terminal publication while the next Step waits. Start
// the write after Stop has delivered any interrupted human inputs.
func (s *defaultExclusiveStepLifecycle) beginRetainedStopLocked() func() error {
	cleared := s.engine.clearExecutionClaims()
	if cleared == nil {
		return nil
	}
	s.beginPublicationLocked()
	return func() error {
		if !s.engine.launchLifecycleTask(func(context.Context) *resultGroupFatal {
			defer s.endPublication()
			if err := s.engine.publishClaimLoss(cleared); err != nil {
				slog.Error("publish retained Run claim loss", "error", err)
			}
			return nil
		}) {
			s.endPublication()
			return ErrEngineClosed
		}
		return nil
	}
}

func (e *Engine) publishClaimLoss(cleared *leases.ClearedClaims) error {
	if cleared == nil {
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
		e.cfg.Leases.AnnouncedRelease(e.liveRun.sessionID, cleared.Released)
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
