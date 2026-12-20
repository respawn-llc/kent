package runtime

import (
	"context"

	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/sessionstore"
)

func (e *Engine) appendCommittedEntry(ctx context.Context, notice steering.Notice) error {
	_, err := await(ctx, e, eiq.AppendEntry[runtimeReducer](notice))
	return err
}

func (r runtimeReducer) AppendEntry(_ context.Context, notice steering.Notice) (session.CommitReceipt, error) {
	e := r.engine
	receipt, err := e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), steering.ControlNotice[*outputReducer](notice))
	if receipt.Committed {
		e.runtimeWriteAccepted()
	}
	return receipt, err
}

func (e *Engine) runtimeWriteAccepted() {
	if e.cfg.RuntimeWriteAccepted != nil {
		e.cfg.RuntimeWriteAccepted()
	}
}
