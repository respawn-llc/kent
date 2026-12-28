package runtime

import (
	"context"
	"errors"
	"fmt"

	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/tools"
)

// SubmitExactApprovalCommentary commits one Allow commentary message to the
// existing Runtime FIFO and returns as soon as that FIFO accepts it.
func (e *Engine) SubmitExactApprovalCommentary(identity tools.ExecutionIdentity, commentary string) error {
	if e == nil {
		return ErrEngineClosed
	}
	if err := e.validateExactApprovalCommentary(identity); err != nil {
		return err
	}
	deferred, accepted := sendIntent(e, eiq.ApprovalCommentary[runtimeReducer](approvalCommentary{identity, commentary}))
	if !accepted {
		return ErrEngineClosed
	}
	e.approvalCommentaryMu.Lock()
	if e.approvalCommentary == nil {
		e.approvalCommentary = make(map[string][]eiq.Deferred[struct{}])
	}
	e.approvalCommentary[identity.StepID] = append(e.approvalCommentary[identity.StepID], deferred)
	e.approvalCommentaryMu.Unlock()
	return nil
}

type approvalCommentary struct {
	identity   tools.ExecutionIdentity
	commentary string
}

func (r runtimeReducer) ApprovalCommentary(_ context.Context, a approvalCommentary) (struct{}, error) {
	e := r.engine
	identity, commentary := a.identity, a.commentary
	if err := e.validateExactApprovalCommentary(identity); err != nil {
		return struct{}{}, err
	}
	err := e.steer(identity.StepID, steering.Approval[*outputReducer](commentary))
	return struct{}{}, err
}

func (e *Engine) validateExactApprovalCommentary(identity tools.ExecutionIdentity) error {
	if _, err := tools.ExecutionIdentityFromContext(tools.WithExecutionIdentity(context.Background(), identity)); err != nil {
		return err
	}
	snapshot := e.ActiveStepSnapshot()
	if snapshot == nil || snapshot.StepID != identity.StepID {
		return ErrActiveStepInactive
	}
	presentation, err := e.transcriptRuntimeState().ToolPresentation(identity.ToolCallID)
	if err != nil {
		return fmt.Errorf("snapshot Approval commentary Tool Call %q: %w", identity.ToolCallID, err)
	}
	if presentation == nil {
		return fmt.Errorf("Approval commentary Tool Call %q is not active", identity.ToolCallID)
	}
	return nil
}

func (e *Engine) takeApprovalCommentaryError(stepID string) error {
	e.approvalCommentaryMu.Lock()
	deferred := e.approvalCommentary[stepID]
	delete(e.approvalCommentary, stepID)
	e.approvalCommentaryMu.Unlock()
	var err error
	for _, result := range deferred {
		_, resultErr := result.Await(context.Background())
		err = errors.Join(err, resultErr)
	}
	return err
}
