package runtime

import (
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/runtimeids"
)

type exclusiveStepOptions struct {
	EmitRunState      bool
	ActiveKind        ActiveKind
	Reservation       *exclusiveStepWaiter
	QueuedTurn        *session.CommitReceipt
	CatalogCompaction *catalogCompactionStep
}

type stepLoopOptions struct {
	OnQueuedUserFlushCommitted func(userInjectionCommitResult)
	QueuedInput                *queuedUserMessage
}

func observeQueuedUserFlushCommit(options stepLoopOptions, result userInjectionCommitResult) {
	if result.receipt.Committed && options.OnQueuedUserFlushCommitted != nil {
		options.OnQueuedUserFlushCommitted(result)
	}
}

type userInjectionCommitResult struct {
	flushed      int
	startedStep  bool
	receipt      session.CommitReceipt
	queueItemIDs map[string]struct{}
}

type stepLoopResult struct {
	FinalAnswer      *llm.Message
	SilentFinal      bool
	ExecutedToolCall bool
}

type preparedReviewerRequest struct {
	originStepID runtimeids.StepID
	connection   *PreparedConnection
	source       llm.Request
}

type phaseProtocolTurn struct {
	Assistant             llm.Message
	EffectivePhase        *llm.ProviderPhase
	EnforcePhaseProtocol  bool
	MissingAssistantPhase bool
}
