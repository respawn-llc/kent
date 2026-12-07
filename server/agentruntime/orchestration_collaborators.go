package runtime

import (
	"context"

	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
)

type exclusiveStepOptions struct {
	EmitRunState      bool
	ActiveKind        ActiveKind
	Reservation       *exclusiveStepReservation
	CatalogCompaction *catalogCompactionStep
}

type exclusiveStepReservationKind uint8

const (
	exclusiveStepReservationManualCompaction exclusiveStepReservationKind = iota + 1
	exclusiveStepReservationWorktreeTransition
)

type exclusiveStepReservation = struct {
	Kind        exclusiveStepReservationKind
	queueable   bool
	pendingWork *pendingOperationalWork
}

type exclusiveStepLifecycle interface {
	Run(ctx context.Context, options exclusiveStepOptions, fn func(stepCtx context.Context, stepID string) error) error
	RunNext(ctx context.Context, options exclusiveStepOptions, fn func(stepCtx context.Context, stepID string) error) error
	AcquireReservation(reservation *exclusiveStepReservation) error
	ReleaseReservation(reservation *exclusiveStepReservation)
	Interrupt() error
	InterruptCurrent(beforeCancel func(*RunSnapshot)) (*RunSnapshot, error)
	IsBusy() bool
	Snapshot() *RunSnapshot
	WithActiveStep(fn func(stepID string) error) (bool, error)
	ApplyForActiveStep(stepID string, apply func() error) error
	TurnStateLifetimeForStep(stepID string) (*llm.CodexTurnStateLifetime, bool)
	BeginAgentStepBoundary(ctx context.Context) error
	CompleteAgentStepBoundary(ctx context.Context) error
	DrainAgentStepBoundary(ctx context.Context) error
	EndAgentStepBoundary()
}

type backgroundNoticeScheduler interface {
	HandleBackgroundShellUpdate(evt BackgroundShellEvent, queueNotice bool)
	RecordBackgroundShellUpdate(BackgroundShellEvent) error
	QueueBackgroundShellContinuation(BackgroundShellEvent)
	RunBackgroundShellContinuation(context.Context, BackgroundShellEvent) error
	QueueDeveloperNotice(msg llm.Message)
	flushPendingNotices(stepID string) (int, error)
	HasPendingNotices() bool
	ConsumePendingBackgroundNotice(sessionID string) bool
	ScheduleIfIdle()
}

type contextCompactor interface {
	CompactContextWithAcceptance(ctx context.Context, args string, onActive func(), accept CommandAcceptance) (session.CommitReceipt, error)
	CompactContextAdmissionWithAcceptance(ctx context.Context, admission runtimeinput.ManualCompactionAdmission, accept CommandAcceptance) (session.CommitReceipt, error)
	compactWorkflowContext(ctx context.Context, purpose catalogCompactionPurpose) (session.CommitReceipt, error)
	TriggerHandoff(ctx context.Context, stepID string, activeCall llm.ToolCall, summarizerPrompt string, futureAgentMessage string) (string, bool, error)
	AutoCompactIfNeeded(ctx context.Context, stepID string, mode compactionMode, preview ...llm.ResponseItem) error
}

type stepLoopOptions struct {
	ReviewerFrequency              string
	ReviewerClient                 *observedModelClient
	RefreshReviewerConfigOnResolve bool
	OnQueuedUserFlushCommitted     func(userInjectionCommitResult)
	UserInputSelection             userInjectionSelection
}

func observeQueuedUserFlushCommit(options stepLoopOptions, result userInjectionCommitResult) {
	if result.receipt.Committed && options.OnQueuedUserFlushCommitted != nil {
		options.OnQueuedUserFlushCommitted(result)
	}
}

type userInjectionSelection interface {
	userInjectionSelection()
}

type steerUserInjectionSelection struct {
	queueItemIDs map[string]struct{}
}

func (steerUserInjectionSelection) userInjectionSelection() {}

type queuedTurnUserInjectionSelection struct{}

func (queuedTurnUserInjectionSelection) userInjectionSelection() {}

type userInjectionCommitResult struct {
	flushed      int
	startedStep  bool
	receipt      session.CommitReceipt
	queueItemIDs map[string]struct{}
}

func steerUserInjections(queueItemIDs ...map[string]struct{}) userInjectionSelection {
	if len(queueItemIDs) == 0 {
		return steerUserInjectionSelection{}
	}
	return steerUserInjectionSelection{queueItemIDs: queueItemIDs[0]}
}

type stepLoopResult struct {
	FinalAnswer                *llm.Message
	SilentFinal                bool
	ExecutedToolCall           bool
	AssistantCommittedStart    int
	AssistantCommittedStartSet bool
}

type stepExecutor interface {
	RunStepLoopWithOptions(ctx context.Context, stepID string, options stepLoopOptions) (stepLoopResult, error)
}

type stepLoopRunner interface {
	RunStepLoopWithOptions(ctx context.Context, stepID string, options stepLoopOptions) (stepLoopResult, error)
}

type toolExecutor interface {
	ExecuteToolCalls(
		ctx context.Context,
		stepID string,
		calls []executorToolCall,
		collector *resultGroupCollector,
	) error
}

type messageLifecycle interface {
	RestoreMessages() error
	PreparePendingUserInjections(claim *queuedUserMessageClaim) (*preparedUserInjections, error)
	ConsumeShellPrefix(ctx context.Context, stepID string) (bool, error)
	ProcessPendingShellActions(ctx context.Context, stepID string, selection userInjectionSelection) (*queuedUserMessageClaim, error)
	FinalizeShellOutcomes(stepID string) error
	ReleasePendingInputClaim(claim *queuedUserMessageClaim)
	CommitPreparedUserInjections(ctx context.Context, stepID string, prepared *preparedUserInjections, thinking nativeThinkingProjection) (userInjectionCommitResult, error)
	DrainPendingUserInjections() []QueuedUserMessage
	DrainPendingUserInjectionsByID(ids map[string]struct{}) []QueuedUserMessage
	PendingUserMessages() []QueuedUserMessage
	PendingUserMessageEntries() []queuedUserMessage
	QueueUserMessage(input QueuedUserInput, association ...queuedUserMessageAssociation) (QueuedUserMessage, error)
	QueueUserMessageWithID(item QueuedUserMessage, association ...queuedUserMessageAssociation) (QueuedUserMessage, error)
	DiscardQueuedUserMessage(queueItemID string) (queuedUserMessage, bool)
	HasPendingUserInjections() bool
	HasPendingUserSteers() bool
}

type reviewerPipeline interface {
	ShouldRunTurn(frequency string, reviewerClient *observedModelClient, patchEditsApplied bool) bool
	Prepare(ctx context.Context, stepID string, reviewerClient *observedModelClient) (preparedReviewerRequest, error)
	Run(ctx context.Context, prepared preparedReviewerRequest) reviewerProviderResult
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

type phaseProtocolEnforcer interface {
	EnabledForModel(ctx context.Context) bool
	Apply(ctx context.Context, resp llm.Response, assistant llm.Message, localToolCalls []llm.ToolCall, hostedToolExecutions []hostedToolExecution) (phaseProtocolTurn, error)
}

func (e *Engine) ensureOrchestrationCollaborators() {
	e.collaboratorsOnce.Do(func() {
		if e.liveRun == nil {
			e.liveRun = newLiveRunCoordinator(func(result LiveRunResult) {
				e.publishLiveRunFinished(result)
			})
		}
		if e.stepLifecycle == nil {
			e.stepLifecycle = &defaultExclusiveStepLifecycle{engine: e}
		}
		if e.backgroundFlow == nil {
			e.backgroundFlow = &defaultBackgroundNoticeScheduler{engine: e, steps: e.stepLifecycle}
		}
		if lifecycle, ok := e.stepLifecycle.(*defaultExclusiveStepLifecycle); ok && lifecycle.background == nil {
			lifecycle.background = e.backgroundFlow
		}
		if e.phaseProtocol == nil {
			e.phaseProtocol = &defaultPhaseProtocol{engine: e}
		}
		if e.messageFlow == nil {
			e.messageFlow = newDefaultMessageLifecycle(e)
		}
		if e.toolFlow == nil {
			e.toolFlow = &defaultToolExecutor{engine: e}
		}
		if e.compactionFlow == nil {
			e.compactionFlow = &defaultContextCompactor{engine: e, steps: e.stepLifecycle}
		}
		if e.reviewerFlow == nil {
			e.reviewerFlow = &defaultReviewerPipeline{engine: e}
		}
		if e.stepFlow == nil {
			e.stepFlow = &defaultStepExecutor{
				engine:   e,
				phase:    e.phaseProtocol,
				reviewer: e.reviewerFlow,
				messages: e.messageFlow,
			}
		}
	})
}
