package runtime

import (
	"context"

	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/sessionstore"
)

type OperatorFeedbackKind uint8

const (
	FeedbackCommandInfo OperatorFeedbackKind = iota + 1
	FeedbackCommandError
	FeedbackRuntimeError
)

type OperatorFeedback struct {
	Kind     OperatorFeedbackKind
	Text     string
	NoticeID string
}

func (e *Engine) ReportOperatorFeedback(ctx context.Context, feedback OperatorFeedback) error {
	_, err := await(ctx, e, eiq.ClientFeedback[runtimeReducer](feedback))
	return err
}

func (r runtimeReducer) ClientFeedback(_ context.Context, feedback OperatorFeedback) (session.CommitReceipt, error) {
	e := r.engine
	receipt, err := e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), steering.ClientFeedback[*outputReducer](feedback))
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
