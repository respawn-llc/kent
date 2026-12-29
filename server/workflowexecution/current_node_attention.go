package workflowexecution

import (
	"context"
	"errors"

	"core/server/workflow"
	"core/server/workflowstore"
)

func (c *CurrentNodeController) publishCurrentNodeInterruptions(
	ctx context.Context,
	references []workflow.CurrentNodeReference,
	reason workflow.CurrentNodeInterruptionReason,
) error {
	var diagnostics []error
	actionable := c.attention != nil && workflow.IsActionableCurrentNodeInterruptionReason(reason)
	for _, reference := range references {
		if err := c.store.PublishCurrentNodeInterruption(ctx, reference); err != nil {
			diagnostics = append(diagnostics, err)
		}
		if actionable {
			c.attention.PublishPendingInterruptedCurrentNode(ctx, reference)
		}
	}
	return errors.Join(diagnostics...)
}

func (c *CurrentNodeController) finalizeTaskAttentionResolution(resolution workflowstore.TaskAttentionResolution) {
	if c == nil || c.attention == nil ||
		(len(resolution.Approvals) == 0 && len(resolution.InterruptedCurrentNodes) == 0) {
		return
	}
	c.attention.FinalizeTaskResolution(resolution)
}
