package runtime

import (
	"fmt"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/leases"
	"core/shared/serverapi"
)

func resourceNotice(snapshot leases.Holdings, followUp bool) string {
	var lines []string
	for _, name := range snapshot.Removed {
		lines = append(lines, fmt.Sprintf("This Session released resource %q.", name))
	}
	if len(snapshot.Current) > 0 {
		lines = append(lines, "Current resource leases for this Session:")
		for _, h := range snapshot.Current {
			lines = append(lines, fmt.Sprintf("%q: slot %d, grant %d. Release with %s", h.Name, h.Grant.Slot, h.Grant.ID, serverapi.ShellCommand("kent", "resource", "release", "--", h.Name)))
		}
	}
	if followUp {
		lines = append(lines, "Use or release these leases. To stay idle and keep them, send an empty final answer.")
	}
	return strings.Join(lines, "\n")
}

func (e *Engine) announceResources(stepID string, followUp bool) (bool, error) {
	owner := e.cfg.Leases
	if owner == nil {
		return false, nil
	}
	if followUp {
		run := e.ActiveRun()
		if run == nil || run.ActiveKind != ActiveKindUserTurn || e.liveRun.headless(stepID) || e.currentNodeExecutionActive() || e.goalActive() {
			return false, nil
		}
	}
	id := e.SessionIdentity().ID
	snapshot := owner.Holdings(id)
	if followUp && !snapshot.NeedsFollowUp || !followUp && !snapshot.Changed {
		return false, nil
	}
	receipt, err := e.steerWithCommitReceipt(stepID, steering.ResourceReminder[*outputReducer](resourceNotice(snapshot, followUp)))
	if receipt.Committed {
		owner.Announced(id, snapshot, followUp)
	}
	return receipt.Committed, err
}
