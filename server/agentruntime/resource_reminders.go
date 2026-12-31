package runtime

import (
	"fmt"
	"strings"
	"time"

	"core/server/agentruntime/internal/steering"
	"core/server/leases"
	"core/shared/serverapi"
)

func resourceNotice(snapshot leases.Holdings, followUp bool) string {
	var lines []string
	if lost := snapshot.Lost; lost != nil {
		lines = append(lines, "The previous execution ended unsuccessfully. Kent cleared these resource claims:")
		for _, name := range lost.Released {
			lines = append(lines, fmt.Sprintf("Released lease %q.", name))
		}
		for _, name := range lost.Canceled {
			lines = append(lines, fmt.Sprintf("Canceled pending claim for %q.", name))
		}
		lines = append(lines, "Claim these resources again if you still need them.")
	}
	for _, name := range snapshot.Removed {
		lines = append(lines, fmt.Sprintf("This Session no longer holds or awaits resource %q.", name))
	}
	if len(snapshot.Current) > 0 {
		lines = append(lines, "Current resource leases for this Session:")
		for _, h := range snapshot.Current {
			lines = append(lines, fmt.Sprintf("%q: slot %d, grant %d. Release with %s", h.Name, h.Grant.Slot, h.Grant.ID, serverapi.ShellCommand("kent", "resource", "release", "--", h.Name)))
		}
	}
	if len(snapshot.Pending) > 0 {
		lines = append(lines, "Pending resource claims for this Session:")
		for _, wait := range snapshot.Pending {
			holders := make([]string, len(wait.Holders))
			for i, holder := range wait.Holders {
				holders[i] = holder.Session.String()
			}
			lines = append(lines, fmt.Sprintf("%q: waiting until %s. Holder Sessions: %s. Inspect: %s. Cancel: %s",
				wait.Name, wait.Deadline.Format(time.RFC3339Nano), strings.Join(holders, ", "),
				serverapi.ShellCommand("kent", "resource", "inspect", "--", wait.Name),
				serverapi.ShellCommand("kent", "resource", "cancel", "--", wait.Name)))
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
