package runtime

import (
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/runtimeids"
)

type exclusiveStepOptions struct {
	EmitRunState bool
	ActiveKind   ActiveKind
	Reservation  *exclusiveStepWaiter
	QueuedTurn   *session.CommitReceipt
}

type stepLoopOptions struct {
	OnQueuedUserFlushCommitted func(userInjectionCommitResult)
	UserInputSelection         userInjectionSelection
}

func observeQueuedUserFlushCommit(options stepLoopOptions, result userInjectionCommitResult) {
	if result.receipt.Committed && options.OnQueuedUserFlushCommitted != nil {
		options.OnQueuedUserFlushCommitted(result)
	}
}

type userInjectionSelection uint8

const (
	steersOnly userInjectionSelection = iota
	steersAndQueuedTurn
)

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
	client       *observedModelClient
	source       llm.Request
	connection   *connectionBundle
}

type reviewerProviderResult struct {
	suggestions reviewerSuggestionsResult
	err         error
}

type phaseProtocolTurn struct {
	Assistant             llm.Message
	EffectivePhase        *llm.ProviderPhase
	LocalToolCalls        []llm.ToolCall
	HostedToolExecutions  []hostedToolExecution
	EnforcePhaseProtocol  bool
	MissingAssistantPhase bool
}
