package runtime

import (
	"context"

	"core/server/agentruntime/internal/steering"
	"core/server/sessionstore"
)

func (e *Engine) appendCommittedEntry(ctx context.Context, notice steering.Notice) error {
	_, err := awaitEngineRuntimeOperation(
		ctx,
		e,
		func(context.Context) (session.CommitReceipt, error) {
			receipt, err := e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), steering.ControlNotice[*outputReducer](notice))
			if receipt.Committed {
				e.runtimeWriteAccepted()
			}
			return receipt, err
		},
	)
	return err
}

func (e *Engine) runtimeWriteAccepted() {
	if e.cfg.RuntimeWriteAccepted != nil {
		e.cfg.RuntimeWriteAccepted()
	}
}
