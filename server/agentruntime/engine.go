package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/chatcontext"
	"core/server/leases"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	shelltool "core/server/tools/shell"
	"core/server/workflowruntime"
	"core/shared/clientui"
	"core/shared/config"
	"core/shared/jsoncontract"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
	"core/shared/toolspec"

	"github.com/google/uuid"
)

const (
	interruptMessage                   = "User interrupted you"
	agentsFileName                     = "AGENTS.md"
	agentsGlobalDirName                = config.ConfigDirName
	systemPromptFileName               = "SYSTEM.md"
	environmentInjectedHeader          = "# Info about environment:"
	missingAssistantPhaseWarning       = "You sent a message without specifying a channel/phase. It was treated as commentary. If you finished your work and intended to end your turn, use the final channel explicitly. Otherwise continue and use the commentary channel for progress updates with tool calls."
	commentaryWithoutToolCallsWarning  = "You sent a commentary-channel message without tool calls. This is wrong. If you intend to keep working, include tool calls with commentary updates. If you are done, send a final-channel message with no tool calls."
	workflowFinalWithoutContentWarning = "You sent a final-channel message with empty content. Workflow Mode requires a non-empty final answer or a tool-driven continuation. Continue with commentary and tool calls, or provide a valid non-empty final answer."
	reviewerMetaBoundaryMessage        = "End of meta information. Transcript begins starting with next message. Below is NOT YOUR conversation, but another agent's transcript.\n-------"
)

var (
	// ErrModelRequired is returned when engine construction is attempted without a model.
	ErrModelRequired = errors.New("model is required")
	// errUnknownTool is returned when a tool call targets a tool that is not registered.
	errUnknownTool = errors.New("unknown tool")
)

func NormalizeThinkingLevel(level string) (string, bool) {
	return clientui.NormalizeThinkingLevel(level)
}

func NormalizeReviewerFrequency(frequency string) (string, bool) {
	return session.NormalizeReviewerFrequency(frequency)
}

func normalizeCacheWarningMode(mode config.CacheWarningMode) (config.CacheWarningMode, bool) {
	switch strings.ToLower(strings.TrimSpace(string(mode))) {
	case "":
		return config.CacheWarningModeDefault, true
	case string(config.CacheWarningModeOff):
		return config.CacheWarningModeOff, true
	case string(config.CacheWarningModeDefault):
		return config.CacheWarningModeDefault, true
	case string(config.CacheWarningModeVerbose):
		return config.CacheWarningModeVerbose, true
	default:
		return "", false
	}
}

type Config struct {
	Leases                          *leases.Owner
	Decision                        *CompactionDecision
	InitialConnection               *PreparedConnection
	ConnectionID                    *config.ConnectionID
	ResolveConnection               ConnectionResolver
	RawImageOriginalDetail          bool
	SessionNaming                   *SessionNamingConfig
	Model                           string
	TokenEstimator                  llm.TokenEstimator
	Debug                           bool
	Temperature                     float64
	MaxTokens                       int
	ThinkingLevel                   string
	SupportedThinkingValues         []string
	ModelCapabilities               *session.LockedModelCapabilities
	FastModeEnabled                 bool
	WebSearchMode                   string
	PromptFacingSnapshotReloader    PromptFacingSnapshotReloader
	ProviderCapabilitiesOverride    *llm.ProviderCapabilities
	EnabledTools                    []toolspec.ID
	SkillPolicy                     config.SkillPolicy
	SubagentCatalog                 config.App
	SystemPromptFile                *config.SystemPromptFile
	RefreshToolRegistry             func([]toolspec.ID) error
	AutoCompactTokenLimit           int
	WorkflowPreCompactionTokenLimit int
	PreSubmitCompactionLeadTokens   *int
	ContextWindowTokens             int
	EffectiveContextWindowPercent   int
	LocalCompactionCarryoverLimit   int
	CompactionMode                  string
	IdleResumeReminderSeconds       *int
	CacheWarningMode                config.CacheWarningMode
	AutoCompactionEnabled           *bool
	QuestionsEnabled                *bool
	Reviewer                        ReviewerConfig
	HeadlessMode                    bool
	ToolPreambles                   bool
	CurrentNodeExecution            *workflowruntime.CurrentNodeExecutionConfig
	WorkflowPrompt                  *workflowruntime.PromptContract
	ProjectWorkspaceContextReader   ProjectWorkspaceContextReader
	BackgroundShellManager          *shelltool.Manager
	TranscriptWorkingDir            string
	// GlobalConfigDir is the absolute persistence root that owns model-visible
	// global context (global AGENTS.md, system prompt file, skills, generated
	// assets). Empty falls back to ~/.kent so default-root behavior is preserved.
	GlobalConfigDir       string
	OnEvent               func(Event)
	StepLifecycle         StepLifecycle
	LifecycleTaskFinished func()
	RuntimeWriteAccepted  func()
	LifecycleRuntimeAbort func(error) error
	SubmitAgentSteer      func(context.Context, AgentSteer) error
}

type ReviewerConfig struct {
	Frequency               string
	Model                   string
	ThinkingLevel           string
	ModelCapabilities       session.LockedModelCapabilities
	SystemPromptFile        *string
	VerboseOutput           bool
	Client                  llm.Client
	ClientFactory           func() (llm.Client, error)
	InheritsConnection      bool
	ConnectionClientFactory func(config.ConnectionID) (llm.Client, error)
	ConnectionID            *config.ConnectionID
	ResolveConnection       ConnectionResolver
}

type ContextUsage struct {
	UsedTokens            int
	WindowTokens          int
	CacheHitPercent       int
	HasCacheHitPercentage bool
}

type Engine struct {
	sessionNaming *pendingSessionNaming
	mu            sync.Mutex

	lifecycleMu             sync.Mutex
	lifecycleCtx            context.Context
	lifecycleCancel         context.CancelFunc
	lifecycleWG             sync.WaitGroup
	lifecycleClosed         bool
	closed                  atomic.Bool
	runtimeFIFO             *eiq.Queue[runtimeReducer]
	approvalCommentaryMu    sync.Mutex
	approvalCommentary      map[string][]eiq.Deferred[struct{}]
	pendingWorkSteerOrdinal atomic.Uint64

	store                       *session.Store
	eventLog                    session.MaterializedEventLog
	connection                  *PreparedConnection
	registry                    *tools.Registry
	cfg                         Config
	reviewerSuggestionsContract jsoncontract.Structured
	// outputMutationMu keeps durable transcript writes, runtime projections, and
	// event emission in one order for concurrent steering producers.
	outputMutationMu sync.Mutex
	// queuedUserWorkMu serializes the server-owned continuation that drains
	// pending steering/user injections once a busy run releases.
	queuedUserWorkMu         sync.Mutex
	queuedUserWorker         *queuedUserWorker
	queuedUserWorkPauseCount int
	liveRun                  *liveRunCoordinator
	// Goal commits and notice admission share an order, independently of EIQ execution.
	goalMutationMu sync.Mutex
	diagnostics    *diagnosticDedupeStore

	usageState           atomic.Pointer[session.UsageState]
	goalLoop             *goalLoopState
	compaction           compactionRuntimeState
	phaseState           *phaseProtocolState
	reviewerState        *reviewerRuntimeState
	transcriptState      *transcriptRuntimeState
	requestCache         *requestCacheTracker
	currentNodeExecution *currentNodeExecutionState
	contextPolicy        chatcontext.Policy

	stepLifecycle  *defaultExclusiveStepLifecycle
	backgroundFlow *defaultBackgroundNoticeScheduler
	messageFlow    *defaultMessageLifecycle

	generationContext generationContext
}

type handoffRequest struct {
	summarizerPrompt   string
	futureAgentMessage string
}

func New(
	store *session.Store,
	eventLog session.MaterializedEventLog,
	client llm.Client,
	registry *tools.Registry,
	cfg Config,
) (*Engine, error) {
	if store == nil || client == nil || registry == nil {
		return nil, errors.New("store, llm client, and tool registry are required")
	}
	if err := eventLog.ValidateOwner(store); err != nil {
		return nil, fmt.Errorf("runtime event log: %w", err)
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, ErrModelRequired
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	if cfg.TokenEstimator == nil {
		cfg.TokenEstimator = llm.DefaultTokenEstimator{}
	}
	if cfg.Temperature == 0 {
		cfg.Temperature = 1
	}
	if cfg.MaxTokens < 0 {
		cfg.MaxTokens = 0
	}
	cfg.PreSubmitCompactionLeadTokens = textutil.Pointer(cfg.PreSubmitCompactionLeadTokens)
	if cfg.LocalCompactionCarryoverLimit <= 0 {
		cfg.LocalCompactionCarryoverLimit = 20_000
	}
	if normalized, ok := normalizeCacheWarningMode(cfg.CacheWarningMode); ok {
		cfg.CacheWarningMode = normalized
	} else {
		return nil, fmt.Errorf("invalid cache_warning_mode %q", cfg.CacheWarningMode)
	}
	if cfg.AutoCompactionEnabled == nil {
		enabled := true
		cfg.AutoCompactionEnabled = &enabled
	}
	cfg.SupportedThinkingValues = slices.Clone(cfg.SupportedThinkingValues)
	cfg.ModelCapabilities = textutil.Pointer(cfg.ModelCapabilities)
	if cfg.WorkflowPrompt != nil {
		prompt := cloneWorkflowPrompt(*cfg.WorkflowPrompt)
		if _, err := workflowruntime.CompletionJSONSchema(prompt.Contract); err != nil {
			return nil, fmt.Errorf("prepare runtime workflow prompt completion contract: %w", err)
		}
		cfg.WorkflowPrompt = &prompt
	}
	reviewerSuggestionsContract, err := prepareReviewerSuggestionsContract(
		jsoncontract.NewPreparer(cfg.Debug),
	)
	if err != nil {
		return nil, fmt.Errorf("prepare reviewer suggestions contract: %w", err)
	}
	reviewerState := newReviewerRuntimeState(cfg.Reviewer.Client, cfg.Reviewer.ClientFactory)
	cfg.Reviewer.Client = nil
	cfg.Reviewer.ClientFactory = nil
	prepared := cfg.InitialConnection
	if prepared == nil {
		transportCapabilities, err := modelCapabilities(context.Background(), client)
		if err != nil {
			return nil, fmt.Errorf("resolve destination provider capabilities: %w", err)
		}
		requestCapabilities := transportCapabilities
		if historical, present := llm.ProviderCapabilitiesFromLocked(store.Meta().Locked); present {
			requestCapabilities = historical
		}
		if cfg.ProviderCapabilitiesOverride != nil {
			requestCapabilities = *cfg.ProviderCapabilitiesOverride
		}
		prepared = &PreparedConnection{
			ID: cfg.ConnectionID, Client: client, TokenEstimator: cfg.TokenEstimator,
			RequestCapabilities:   llm.EffectiveProviderCapabilities(&requestCapabilities, transportCapabilities),
			TransportCapabilities: transportCapabilities, RawImageOriginalDetail: cfg.RawImageOriginalDetail,
		}
	}
	connection := prepared.snapshot()
	cfg.InitialConnection = nil
	if cfg.Reviewer.InheritsConnection && reviewerState.client != nil {
		reviewerState.connection = connection
	}
	cfg.ConnectionID = nil
	cfg.TokenEstimator = nil
	cfg.ProviderCapabilitiesOverride = nil
	cfg.RawImageOriginalDetail = false
	eng := &Engine{
		generationContext:           freshGenerationContext{},
		store:                       store,
		eventLog:                    eventLog,
		connection:                  connection,
		registry:                    registry,
		cfg:                         cfg,
		reviewerSuggestionsContract: reviewerSuggestionsContract,
		diagnostics:                 newDiagnosticDedupeStore(),
		goalLoop:                    newGoalLoopState(),
		phaseState:                  newPhaseProtocolState(),
		reviewerState:               reviewerState,
		transcriptState:             newTranscriptRuntimeState(transcriptWorkingDir(cfg.TranscriptWorkingDir, store.Meta().WorkspaceRoot)),
		requestCache:                newRequestCacheTracker(),
		currentNodeExecution:        newCurrentNodeExecutionState(),
	}
	if cfg.SessionNaming != nil {
		if cfg.SessionNaming.MaxInputRunes < 3 || cfg.SessionNaming.Submit == nil {
			return nil, errors.New("Session naming requires a bounded input and submission callback")
		}
		eng.sessionNaming = &pendingSessionNaming{config: *cfg.SessionNaming}
		eng.cfg.SessionNaming = nil
	}
	eng.transcriptState.bindTokenEstimator(connection.TokenEstimator)
	providerCapabilities := connection.RequestCapabilities
	if eng.cfg.ModelCapabilities == nil {
		capabilities := llm.LockedModelCapabilitiesForModel(cfg.Model, providerCapabilities)
		eng.cfg.ModelCapabilities = &capabilities
	}
	policySettings := config.Settings{
		ModelContextWindow:               eng.cfg.ContextWindowTokens,
		ContextCompactionThresholdTokens: eng.cfg.AutoCompactTokenLimit,
		CompactionMode:                   config.CompactionMode(eng.cfg.CompactionMode),
	}
	eng.contextPolicy = chatcontext.ResolvePolicy(policySettings, providerCapabilities, store.Meta().Locked)
	eng.lifecycleCtx, eng.lifecycleCancel = context.WithCancel(context.Background())
	eng.stepLifecycle = &defaultExclusiveStepLifecycle{engine: eng}
	eng.backgroundFlow = &defaultBackgroundNoticeScheduler{engine: eng}
	eng.messageFlow = newDefaultMessageLifecycle(eng)
	eng.liveRun = newLiveRunCoordinator(eng)

	reviewerFrequency, ok := NormalizeReviewerFrequency(eng.cfg.Reviewer.Frequency)
	if !ok {
		reviewerFrequency = "off"
	}
	eng.cfg.Reviewer.Frequency = reviewerFrequency
	if reviewerFrequency != "off" {
		if err := eng.initReviewerClient(); err != nil {
			return nil, err
		}
	}

	if locked := store.LockedContract(); locked != nil && strings.TrimSpace(locked.ProviderContract.ProviderID) == "" {
		caps, err := eng.providerCapabilities(context.Background())
		if err != nil {
			return nil, fmt.Errorf("resolve provider capabilities for locked contract: %w", err)
		}
		if err := store.BackfillLockedProviderContract(llm.LockedProviderCapabilitiesFromContract(caps)); err != nil {
			return nil, err
		}
	}

	if err := eng.restoreMessages(); err != nil {
		return nil, err
	}
	// Restoring messages is the runtime's first event-use boundary. Existing
	// stores reconcile event-derived metadata there, so subsequent metadata
	// reads must use the refreshed authoritative snapshot.
	meta := store.Meta()
	_, err = eng.repairMissingToolOutputsByAppending(
		nil,
		missingToolOutputRepairFreshResource,
	)
	if err != nil {
		return nil, fmt.Errorf("repair missing tool outputs during runtime construction: %w", err)
	}
	if dangling := eng.pendingRecoveryDanglingToolCallIDs(); len(dangling) > 0 {
		return nil, fmt.Errorf("runtime construction retained %d dangling tool call(s) after repair", len(dangling))
	}
	eng.usageState.Store(meta.UsageState.Normalized())
	eng.runtimeFIFO = eiq.New(runtimeReducer{eng})
	return eng, nil
}

func (e *Engine) pendingRecoveryDanglingToolCallIDs() map[runtimeids.ToolCallID]struct{} {
	out := map[runtimeids.ToolCallID]struct{}{}
	for _, call := range e.transcriptState.danglingToolCalls() {
		callID := call.callID
		if callID != "" {
			out[callID] = struct{}{}
		}
	}
	return out
}

func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.runtimeFIFO.BeginClose()
	interruptErr := e.Interrupt()
	e.lifecycleMu.Lock()
	if e.lifecycleClosed {
		e.lifecycleMu.Unlock()
		return interruptErr
	}
	e.lifecycleClosed = true
	e.closed.Store(true)
	e.lifecycleMu.Unlock()
	e.lifecycleCancel()
	e.lifecycleWG.Wait()
	e.runtimeFIFO.Close()
	abortErr := e.steerLifecycleClose(steering.LiveToolAbort[*outputReducer]("canceled"))
	var main llm.Client
	if connection := e.connectionSnapshot(); connection != nil {
		main = connection.Client
	}
	return errors.Join(interruptErr, abortErr, closeModelClient(main), closeModelClient(e.reviewerState.Client()))
}

func (e *Engine) BeginRetirement() bool {
	if e == nil {
		return true
	}
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	if e.closed.Load() {
		return true
	}
	if e.hasRetirementBlockers() || !e.runtimeFIFO.BeginCloseIfIdle() {
		return false
	}
	e.closed.Store(true)
	return true
}

// HasRetirementBlockers reports current Runtime activity that would prevent
// BeginRetirement. BeginRetirement remains authoritative and rechecks while
// closing admission.
func (e *Engine) HasRetirementBlockers() bool {
	if e == nil {
		return false
	}
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	if e.closed.Load() {
		return false
	}
	return e.hasRetirementBlockers() || e.runtimeFIFO.Pending()
}

func (e *Engine) hasRetirementBlockers() bool {
	return e.stepLifecycle.IsBusy() ||
		e.HasQueuedUserWork() ||
		e.HasScheduledQueuedUserWork() ||
		e.CurrentNodeExecutionConfigured() ||
		e.ReviewerActive()
}

func (e *Engine) closeAdmissionAfterRuntimeAbort() {
	if e == nil {
		return
	}
	e.outputMutationMu.Lock()
	defer e.outputMutationMu.Unlock()
	e.stepLifecycle.closeAdmissionAfterRuntimeAbort()
}

func (e *Engine) launchLifecycleTask(task func(context.Context) *resultGroupFatal) bool {
	return e.launchLifecycleTaskWithCompletion(task, nil)
}

func (e *Engine) launchLifecycleTaskWithCompletion(
	task func(context.Context) *resultGroupFatal,
	completed func(),
) bool {
	if e == nil || task == nil {
		return false
	}
	e.lifecycleMu.Lock()
	if e.closed.Load() {
		e.lifecycleMu.Unlock()
		return false
	}
	e.lifecycleWG.Add(1)
	ctx := e.lifecycleCtx
	e.lifecycleMu.Unlock()
	go func(ctx context.Context) {
		var runtimeAbort *resultGroupFatal
		defer func() {
			e.finishLifecycleTask(runtimeAbort, completed)
		}()
		runtimeAbort = task(ctx)
	}(ctx)
	return true
}

func (e *Engine) finishLifecycleTask(runtimeAbort *resultGroupFatal, completed func()) {
	// Retirement may synchronously close this Engine and wait for lifecycle
	// tasks, so each task leaves the wait group before callbacks run.
	e.lifecycleWG.Done()
	if e.cfg.LifecycleTaskFinished != nil {
		e.cfg.LifecycleTaskFinished()
	}
	if runtimeAbort != nil && e.cfg.LifecycleRuntimeAbort != nil {
		e.surfaceRunErrorRaw(e.cfg.LifecycleRuntimeAbort(runtimeAbort))
	}
	if completed != nil {
		completed()
	}
}

func (e *Engine) reportRuntimeAbortDiagnostic(fatal *resultGroupFatal) error {
	message := runtimeAbortFeedbackMessage(fatal)
	if message == "" {
		return nil
	}
	return e.steerLifecycleClose(steering.StreamingErrorUpdated[*outputReducer](&message))
}

func (e *Engine) handleRuntimeAbort(err error) {
	if e == nil || err == nil {
		return
	}
	fatal, isFatal := resultGroupFatalFromError(err)
	if !isFatal {
		e.surfaceRunErrorRaw(err)
		return
	}
	if fatal.Committed {
		if diagnosticErr := e.reportRuntimeAbortDiagnostic(fatal); diagnosticErr != nil {
			e.surfaceRunErrorRaw(diagnosticErr)
		}
		return
	}
	e.stepLifecycle.requestRuntimeAbort(fatal)
}

func (e *Engine) finishRuntimeAbortWithoutStep(fatal *resultGroupFatal) {
	if fatal == nil {
		return
	}
	e.lifecycleMu.Lock()
	if e.lifecycleClosed {
		e.lifecycleMu.Unlock()
		return
	}
	e.lifecycleWG.Add(1)
	e.lifecycleMu.Unlock()
	if err := e.reportRuntimeAbortDiagnostic(fatal); err != nil {
		e.surfaceRunErrorRaw(err)
	}
	go e.finishLifecycleTask(fatal, nil)
}

type QueuedUserMessage struct {
	ID                    string
	Message               *llm.Message
	Shell                 *runtimeinput.ShellCommand
	CanonicalPresentation string
	Disposition           runtimeinput.InputAdmissionDisposition
}

type QueuedUserInput struct {
	ID                    string
	ExecutionText         string
	CanonicalPresentation string
}

func (i QueuedUserInput) Validate() error {
	if _, err := runtimeids.ParseCanonicalUUIDv4(i.ID, "queue_item_id"); err != nil {
		return err
	}
	if strings.TrimSpace(i.ExecutionText) == "" {
		return errors.New("queued user input requires execution text")
	}
	return nil
}

func plainQueuedUserInput(text string) QueuedUserInput {
	return QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: text, CanonicalPresentation: text}
}

func (e *Engine) QueueUserMessage(ctx context.Context, text string) (QueuedUserMessage, error) {
	return e.queueUserInput(ctx, runtimeinput.PendingWorkLaneQueue, plainQueuedUserInput(text), false, nil)
}

func (e *Engine) AdmitUserInput(
	ctx context.Context,
	lane runtimeinput.PendingWorkLane,
	input QueuedUserInput,
	accept CommandAcceptance,
) (QueuedUserMessage, error) {
	return e.queueUserInput(ctx, lane, input, true, accept)
}

func (e *Engine) AdmitExecutionInput(ctx context.Context, lane runtimeinput.PendingWorkLane, input QueuedUserInput, steer *AgentSteer, owner QueueInputOwner, accept CommandAcceptance) (QueuedUserMessage, error) {
	return e.queueInput(ctx, lane, input, steer, true, owner, accept)
}

func queuedMessage(input QueuedUserInput, steer *AgentSteer) (QueuedUserMessage, *string, error) {
	if steer != nil {
		message := steer.Message()
		if message.Content == nil || strings.TrimSpace(*message.Content) == "" {
			return QueuedUserMessage{}, nil, errInvalidQueuedUserMessage
		}
		return QueuedUserMessage{ID: input.ID, Message: &message, CanonicalPresentation: *message.Content}, steer.initialPrompt, nil
	}
	if err := input.Validate(); err != nil {
		return QueuedUserMessage{}, nil, err
	}
	content := textutil.Value(input.ExecutionText)
	return QueuedUserMessage{ID: input.ID, Message: &llm.Message{Role: llm.RoleUser, Content: content}, CanonicalPresentation: input.CanonicalPresentation}, content, nil
}

func (e *Engine) queueUserInput(
	ctx context.Context,
	lane runtimeinput.PendingWorkLane,
	input QueuedUserInput,
	autoStart bool,
	accept CommandAcceptance,
) (QueuedUserMessage, error) {
	return e.queueInput(ctx, lane, input, nil, autoStart, QueueInputOwner{}, accept)
}

func (e *Engine) queueInput(ctx context.Context, lane runtimeinput.PendingWorkLane, input QueuedUserInput, steer *AgentSteer, autoStart bool, owner QueueInputOwner, accept CommandAcceptance) (QueuedUserMessage, error) {
	item, naming, err := queuedMessage(input, steer)
	if err != nil {
		return QueuedUserMessage{}, err
	}
	if !autoStart && steer != nil && naming != nil {
		if _, err := e.store.CaptureInitialPromptPreview(*naming); err != nil {
			return QueuedUserMessage{}, err
		}
	}
	return e.queueAction(ctx, lane, item, naming, autoStart, owner, accept)
}

func (e *Engine) QueueAgentSteer(ctx context.Context, steer AgentSteer, accept CommandAcceptance) (QueuedUserMessage, error) {
	return e.queueAgentSteer(ctx, steer, true, accept)
}

func (e *Engine) queueAgentSteer(ctx context.Context, steer AgentSteer, autoStart bool, accept CommandAcceptance) (QueuedUserMessage, error) {
	return e.queueInput(ctx, runtimeinput.PendingWorkLaneSteer, QueuedUserInput{ID: runtimeids.NewQueueItemID().String()}, &steer, autoStart, QueueInputOwner{}, accept)
}

// QueueShellInput accepts executable work in the ordinary Steer/Queue owner.
// Completion is delivered by the Runtime, independently of the admission caller.
func (e *Engine) QueueShellInput(ctx context.Context, id runtimeids.QueueItemID, command runtimeinput.ShellCommand, lane runtimeinput.PendingWorkLane, scope runtimeids.ExecutionScopeID, accept CommandAcceptance) (QueuedUserMessage, error) {
	if id.IsZero() || strings.TrimSpace(command.Command) == "" {
		return QueuedUserMessage{}, errors.New("Shell requires a Queue Item identity and command")
	}
	return e.queueAction(ctx, lane, QueuedUserMessage{
		ID: id.String(), Shell: &command, CanonicalPresentation: command.CanonicalInput(),
	}, nil, true, QueueInputOwner{Scope: &scope}, accept)
}

func (e *Engine) queueAction(ctx context.Context, lane runtimeinput.PendingWorkLane, liveItem QueuedUserMessage, namingTask *string, autoStart bool, owner QueueInputOwner, accept CommandAcceptance) (QueuedUserMessage, error) {
	if e == nil || e.closed.Load() {
		return QueuedUserMessage{}, ErrEngineClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return QueuedUserMessage{}, err
	}
	if err := e.requirePendingWorkCapacity(); err != nil {
		return QueuedUserMessage{}, err
	}
	var item QueuedUserMessage
	var unavailable *LiveRunAdmissionUnavailable
	committed, err := runCommandAcceptance(accept, func() (bool, error) {
		e.liveRun.mu.Lock()
		if e.liveRun.current == nil {
			unavailable = &LiveRunAdmissionUnavailable{Ready: e.liveRun.readinessChanged}
		}
		e.liveRun.mu.Unlock()
		if unavailable != nil {
			return false, nil
		}
		var err error
		item, err = e.acceptPendingMessage(ctx, liveItem, lane, namingTask, queuedUserMessageAssociation{autoStart: autoStart, owner: owner})
		return err == nil, err
	})
	if err != nil {
		return QueuedUserMessage{}, err
	}
	if committed {
		if autoStart {
			e.scheduleQueuedUserInjections()
		}
		return item, nil
	}
	if unavailable == nil {
		return QueuedUserMessage{}, context.Canceled
	}
	if lane == runtimeinput.PendingWorkLaneSteer && e.waitingForLiveRunStepStart() {
		if accept != nil {
			return QueuedUserMessage{}, unavailable
		}
		e.outputMutationMu.Lock()
		e.emitInterruptedHumanInputs([]QueuedUserMessage{liveItem})
		e.outputMutationMu.Unlock()
		return liveItem, nil
	}
	committed, err = runCommandAcceptance(accept, func() (bool, error) {
		var queueErr error
		item, queueErr = e.acceptPendingMessage(ctx, liveItem, lane, namingTask, queuedUserMessageAssociation{autoStart: autoStart, owner: owner})
		return queueErr == nil, queueErr
	})
	if err := commandAcceptanceResult(committed, err); err != nil {
		return QueuedUserMessage{}, err
	}
	if autoStart {
		e.scheduleQueuedUserInjections()
	}
	return item, nil
}

func (e *Engine) acceptPendingMessage(ctx context.Context, item QueuedUserMessage, lane runtimeinput.PendingWorkLane, namingTask *string, association queuedUserMessageAssociation) (QueuedUserMessage, error) {
	e.lifecycleMu.Lock()
	if e.closed.Load() {
		e.lifecycleMu.Unlock()
		return QueuedUserMessage{}, ErrEngineClosed
	}
	e.outputMutationMu.Lock()
	disposition := runtimeinput.InputAdmissionPendingQueue
	switch lane {
	case runtimeinput.PendingWorkLaneQueue:
	case runtimeinput.PendingWorkLaneSteer:
		disposition = runtimeinput.InputAdmissionPendingSteer
		// Pending Work order and delivery order share this admission boundary.
		association.steerAdmission = e.nextPendingWorkSteerAdmission()
	default:
		e.outputMutationMu.Unlock()
		e.lifecycleMu.Unlock()
		return QueuedUserMessage{}, fmt.Errorf("invalid pending message lane %q", lane)
	}
	if association.autoStart && !e.stepLifecycle.IsBusy() && !e.HasScheduledQueuedUserWork() {
		disposition = runtimeinput.InputAdmissionStartedTurn
		if item.Shell != nil {
			disposition = runtimeinput.InputAdmissionStartedShell
		}
	}
	item.Disposition = disposition
	interrupted, err := e.enqueueForCurrentRun(ctx, item, association)
	e.lifecycleMu.Unlock()
	if err == nil {
		if !interrupted {
			if namingTask != nil {
				e.captureSessionNamingRaw(*namingTask)
			}
			if association.steerAdmission != nil && item.Message != nil {
				e.markSupervisorSteerRaw(*item.Message)
			}
		}
		e.emitQueuedUserMessageStatus(item, QueuedUserMessageAccepted, "", false)
		if interrupted {
			e.emitInterruptedHumanInputs([]QueuedUserMessage{item})
		}
	}
	e.outputMutationMu.Unlock()
	if err == nil {
		e.runtimeWriteAccepted()
		e.publishPendingWorkChanged()
	}
	if err != nil {
		return QueuedUserMessage{}, err
	}
	return item, nil
}

func (e *Engine) waitingForLiveRunStepStart() bool {
	if e == nil {
		return false
	}
	snapshot := e.stepLifecycle.Snapshot()
	if snapshot == nil {
		return false
	}
	return activeKindUsesLiveRun(snapshot.ActiveKind)
}

func activeKindUsesLiveRun(kind ActiveKind) bool {
	switch kind {
	case ActiveKindCompaction, ActiveKindRuntimeMaintenance:
		return false
	default:
		return true
	}
}

func activeKindInterruptibleByLiveStop(kind ActiveKind) bool {
	return kind.Valid() && kind != ActiveKindRuntimeMaintenance
}

func (e *Engine) Interrupt() error {
	goalLoopInterruptPending := false
	interrupted, err := e.stepLifecycle.InterruptCurrent(func(snapshot *RunSnapshot, _ interruptionTarget) {
		if e.goalActive() && snapshot != nil && snapshot.ActiveKind == ActiveKindGoalLoop {
			e.goalLoop.MarkInterruptPending()
			goalLoopInterruptPending = true
		}
	})
	if err != nil {
		if goalLoopInterruptPending {
			e.goalLoop.ClearInterruptPending()
		}
		return err
	}
	if goalLoopInterruptPending {
		if e.goalActive() && interrupted != nil && interrupted.ActiveKind == ActiveKindGoalLoop {
			e.goalLoop.CommitInterrupt()
		} else {
			e.goalLoop.ClearInterruptPending()
		}
	}
	return nil
}

func (e *Engine) PersistInterruption() error {
	return e.steerInterruption(steering.Interruption[*outputReducer]())
}

func (e *Engine) SubmitUserMessage(ctx context.Context, text string) (assistant llm.Message, err error) {
	return e.submitUserMessage(ctx, text, nil, nil, nil)
}

func (e *Engine) SubmitUserMessageWithFlushHook(ctx context.Context, text string, onFlushed func()) (assistant llm.Message, err error) {
	return e.submitUserMessage(ctx, text, nil, onFlushed, nil)
}

func (e *Engine) SubmitUserMessageWithHooks(ctx context.Context, text string, onActive func(), onFlushed func()) (assistant llm.Message, err error) {
	return e.submitUserMessage(ctx, text, onActive, onFlushed, nil)
}

func (e *Engine) SubmitUserMessageWithOutcomeWithHooks(ctx context.Context, text string, onActive func(), onFlushed func()) (UserTurnResult, error) {
	return e.submitUserMessageWithOutcome(ctx, text, initialInputHooks{onActive: onActive, onFlushed: onFlushed})
}

func (e *Engine) SubmitAgentSteerWithHooks(ctx context.Context, steer AgentSteer, onActive func(), onFlushed func()) (assistant llm.Message, err error) {
	return e.submitAgentSteer(ctx, steer, initialInputHooks{onActive: onActive, onFlushed: onFlushed})
}

func (e *Engine) SubmitHeadlessPrompt(ctx context.Context, prompt string, steer *AgentSteer, onActive func()) error {
	hooks := initialInputHooks{onActive: onActive, headless: true}
	if steer != nil {
		_, err := e.submitAgentSteer(ctx, *steer, hooks)
		return err
	}
	_, err := e.submitUserMessageWithOutcome(ctx, prompt, hooks)
	return err
}

func (e *Engine) submitAgentSteer(ctx context.Context, steer AgentSteer, hooks initialInputHooks) (assistant llm.Message, err error) {
	result, err := e.runInitialInput(ctx, hooks, func(ctx context.Context, accept CommandAcceptance) (QueuedUserMessage, error) {
		return e.queueAgentSteer(ctx, steer, false, accept)
	})
	if result.FinalAnswer != nil {
		assistant = *result.FinalAnswer
	}
	return assistant, err
}

func (e *Engine) submitUserMessage(ctx context.Context, text string, onActive func(), onFlushed func(), accept CommandAcceptance) (assistant llm.Message, err error) {
	outcome, err := e.submitUserMessageWithOutcome(ctx, text, initialInputHooks{onActive: onActive, onFlushed: onFlushed, accept: accept})
	if outcome.FinalAnswer != nil {
		assistant = *outcome.FinalAnswer
	}
	return assistant, err
}

func (e *Engine) submitUserMessageWithOutcome(ctx context.Context, text string, hooks initialInputHooks) (UserTurnResult, error) {
	if text == "" {
		return UserTurnResult{}, errors.New("empty message")
	}
	result, err := e.runInitialInput(ctx, hooks, func(ctx context.Context, accept CommandAcceptance) (QueuedUserMessage, error) {
		return e.queueUserInput(ctx, runtimeinput.PendingWorkLaneSteer, plainQueuedUserInput(text), false, accept)
	})
	return userTurnResultFromStepLoop(result), err
}

type initialInputHooks struct {
	headless  bool
	onActive  func()
	onFlushed func()
	accept    CommandAcceptance
}

func (e *Engine) runInitialInput(ctx context.Context, hooks initialInputHooks, queue func(context.Context, CommandAcceptance) (QueuedUserMessage, error)) (result stepLoopResult, err error) {
	if e.closed.Load() {
		return result, ErrEngineClosed
	}
	err = e.stepLifecycle.Run(ctx, exclusiveStepOptions{EmitRunState: true, ActiveKind: ActiveKindUserTurn, HeadlessRun: hooks.headless}, func(stepCtx context.Context, stepID string) error {
		if hooks.onActive != nil {
			hooks.onActive()
		}
		if err := e.ensureMetaContextForRequest(stepCtx, stepID); err != nil {
			return err
		}
		item, err := queue(stepCtx, hooks.accept)
		if err != nil {
			return err
		}
		var runErr error
		result, runErr = e.runAgentTurn(stepCtx, stepID, ownedInputFlushObserver(item.ID, hooks.onFlushed), nil)
		return runErr
	})
	e.surfaceRunError(err)
	return result, err
}

func (e *Engine) SubmitWorkflowTurn(ctx context.Context) (result WorkflowTurnResult, err error) {
	if !e.currentNodeExecutionActive() {
		return WorkflowTurnResult{}, errors.New("workflow turn requires an active Current Node execution")
	}
	if e.closed.Load() {
		return WorkflowTurnResult{}, ErrEngineClosed
	}

	err = e.stepLifecycle.RunNext(ctx, exclusiveStepOptions{EmitRunState: true, ActiveKind: ActiveKindWorkflowTurn}, func(stepCtx context.Context, stepID string) error {
		if err := e.ensureMetaContextForRequest(stepCtx, stepID); err != nil {
			return err
		}
		msg, runErr := e.runStepLoop(stepCtx, stepID)
		result.Assistant = msg
		return runErr
	})
	if terminal := e.workflowCompletion(); terminal != nil {
		completion := *terminal
		result.Completion = &completion
	}
	e.surfaceRunError(err)
	return result, err
}

type userShellOutcome struct {
	output *string
}

// The caller owns execution. This core neither acquires another execution nor
// waits on the Runtime FIFO, which is paused at an Agent Step Boundary.
func (e *Engine) executeUserShell(ctx context.Context, stepID string, command runtimeinput.ShellCommand) (userShellOutcome, error) {
	call := llm.ToolCall{
		ID: runtimeids.ToolCallID(uuid.NewString()), Name: string(toolspec.ToolExecCommand),
		Input: mustJSON(map[string]string{"cmd": command.Command}),
	}
	_, registered := e.registry.Get(toolspec.ToolExecCommand)
	result, completed, execErr := e.executePreparedToolCall(ctx, stepID, executorToolCall{
		call: call, toolID: toolspec.ToolExecCommand, knownTool: true,
	}, nil)
	if !completed {
		if execErr == nil {
			execErr = errors.New("shell tool execution returned no result")
		}
		result = shelltool.ErrorResult(tools.Call{ID: call.ID, Name: toolspec.ToolExecCommand}, execErr.Error())
	}
	outcome := userShellOutcome{}
	var output string
	if err := json.Unmarshal(result.Output, &output); err != nil {
		return outcome, errors.Join(execErr, fmt.Errorf("shell tool returned non-text output: %w", err))
	}
	outcome.output = &output
	if !registered {
		execErr = errors.Join(execErr, errUnknownTool)
	}
	return outcome, execErr
}

func (e *Engine) runStepLoop(ctx context.Context, stepID string) (llm.Message, error) {
	result, err := e.runAgentTurn(ctx, stepID, nil, nil)
	if result.FinalAnswer == nil {
		return llm.Message{}, err
	}
	return *result.FinalAnswer, err
}

func (e *Engine) runAgentTurn(ctx context.Context, stepID string, onQueuedUserFlushCommitted func(userInjectionCommitResult), queued *queuedUserMessage) (stepLoopResult, error) {
	result, err := e.runStepLoopWithOptions(ctx, stepID, stepLoopOptions{
		OnQueuedUserFlushCommitted: onQueuedUserFlushCommitted,
		QueuedInput:                queued,
	})
	outcome := userTurnResultFromStepLoop(result)
	if outcome.Kind == UserTurnResultAssistantFinal && outcome.FinalAnswer != nil {
		e.recordLiveRunAssistantFinalAnswer(stepID, *outcome.FinalAnswer)
	}
	return result, err
}

func ownedInputFlushObserver(id string, onFlushed func()) func(userInjectionCommitResult) {
	return func(result userInjectionCommitResult) {
		if _, committed := result.queueItemIDs[id]; committed && onFlushed != nil {
			onFlushed()
		}
	}
}

func (e *Engine) ensureLocked() (session.LockedContract, error) {
	if locked := e.store.LockedContract(); locked != nil {
		return *locked, nil
	}
	providerContract := e.connectionSnapshot().RequestCapabilities

	lock := session.LockedContract{
		Model:             e.cfg.Model,
		Temperature:       e.cfg.Temperature,
		MaxOutputToken:    e.cfg.MaxTokens,
		EnabledTools:      toolspec.IDStrings(e.cfg.EnabledTools),
		WebSearchMode:     strings.TrimSpace(e.cfg.WebSearchMode),
		ModelCapabilities: *e.cfg.ModelCapabilities,
	}
	if prompt, configured := e.workflowPrompt(); configured {
		mode, err := workflowruntime.ParseCompletionMode(string(prompt.CompletionMode))
		if err != nil {
			return session.LockedContract{}, err
		}
		if e.store.Meta().WorkflowSnapshot == nil {
			if err := e.store.SetWorkflowSnapshot(session.WorkflowSnapshot{CompletionMode: mode}); err != nil {
				return session.LockedContract{}, err
			}
		}
	}
	lock.ProviderContract = llm.LockedProviderCapabilitiesFromContract(providerContract)
	reloaded, err := e.reloadPromptFacingSnapshotConfig(context.Background())
	if err != nil {
		return session.LockedContract{}, err
	}
	if e.store.Meta().RetainedToolSelection != nil {
		lock.EnabledTools = toolspec.IDStrings(reloaded.ActiveToolIDs)
	}
	lock.HasEnabledTools = true
	if e.cfg.RefreshToolRegistry != nil {
		if err := e.cfg.RefreshToolRegistry(toolIDsFromNames(lock.EnabledTools)); err != nil {
			return session.LockedContract{}, err
		}
	}
	mainPrompt, err := e.mainPromptSnapshotFromConfig(e.systemPromptWorkspaceRootLocked(), reloaded)
	if err != nil {
		return session.LockedContract{}, err
	}
	lock = lock.WithMainPromptSnapshot(mainPrompt)
	if err := e.store.MarkModelDispatchLocked(lock); err != nil {
		return session.LockedContract{}, err
	}
	return lock, nil
}

// generateWithMissingToolOutputRepair runs a model turn, and on a provider HTTP
// 400 attempts an append-only repair that closes any interrupted tool calls that
// lack outputs, then rebuilds the request and retries. The request is rebuilt
// each iteration so the retry observes the appended synthetic outputs. When the
// 400 is unrelated to missing outputs (nothing to repair), the original error is
// returned unchanged.
func (e *Engine) generateWithMissingToolOutputRepair(ctx context.Context, stepID string, rebuild func() (llm.Request, error), callbacks llm.StreamCallbacks, onAttemptReset func()) (successfulRequestCandidate, error) {
	return withConnectionFallback(ctx,
		func(ctx context.Context, selection ConnectionSelectionRequest) (*PreparedConnection, error) {
			return e.selectConnection(ctx, stepID, selection)
		},
		func(connection *PreparedConnection) (successfulRequestCandidate, error) {
			return e.generateRepairAttempt(ctx, stepID, connection, rebuild, callbacks, onAttemptReset)
		})
}

func (e *Engine) generateRepairAttempt(ctx context.Context, stepID string, connection *PreparedConnection, rebuild func() (llm.Request, error), callbacks llm.StreamCallbacks, onAttemptReset func()) (successfulRequestCandidate, error) {
	for {
		req, err := rebuild()
		if err != nil {
			return successfulRequestCandidate{}, err
		}
		// Request preparation may compact the previous Run. Record this Run
		// only once its generation has been prepared for dispatch.
		if !e.workflowPromptActive() {
			if err := e.store.SetHeadlessActive(e.cfg.HeadlessMode); err != nil {
				return successfulRequestCandidate{}, err
			}
		}
		candidate, err := e.generateWithRetryClient(ctx, stepID, connection.Client, req, callbacks, onAttemptReset)
		if err == nil {
			return candidate, nil
		}
		if !llm.HasHTTPStatus(err, 400) ||
			llm.IsUsageExhaustionError(err) ||
			llm.IsLongRetryError(err) {
			return successfulRequestCandidate{}, err
		}
		repaired, repairErr := e.repairMissingToolOutputsByAppending(
			textutil.OptionalTrimmedString(stepID),
			missingToolOutputRepairLiveProvider400,
		)
		if repairErr != nil {
			return successfulRequestCandidate{}, errors.Join(err, repairErr)
		}
		if repaired == 0 {
			return successfulRequestCandidate{}, err
		}
	}
}

func (e *Engine) generateWithRetryClient(ctx context.Context, stepID string, client llm.Client, req llm.Request, callbacks llm.StreamCallbacks, onAttemptReset func()) (successfulRequestCandidate, error) {
	estimator := e.connectionSnapshot().TokenEstimator
	observed, err := e.prepareCacheObservedRequest(
		ctx,
		stepID,
		client,
		req,
		modelcontract.ProviderOperationPurposeGeneration,
	)
	if err != nil {
		return successfulRequestCandidate{}, err
	}
	resp, err := e.generateObservedWithRetry(ctx, stepID, observed, llm.RetryAgentStep, callbacks, onAttemptReset)
	if err != nil {
		return successfulRequestCandidate{}, err
	}
	return newSuccessfulRequestCandidate(estimator, observed.request, resp), nil
}

func (e *Engine) generateObservedWithRetry(ctx context.Context, stepID string, observed cacheObservedRequest, retryPolicy llm.GenerationRetryPolicy, callbacks llm.StreamCallbacks, onAttemptReset func()) (llm.Response, error) {
	response, err := llm.GenerateWithRetry(ctx, observed.generate, llm.GenerationRetryOptions{
		Schedule:       generationRetrySchedule,
		Policy:         retryPolicy,
		Callbacks:      callbacks,
		OnAttemptReset: onAttemptReset,
	})
	if err == nil && ctx.Err() == nil {
		e.recordAgentActivity(stepID, e.transcriptState.now())
	}
	return response, err
}

func (e *Engine) executeAcceptedToolCallsCoordinated(
	ctx context.Context,
	stepID string,
	calls acceptedResponseCalls,
) ([]tools.Result, bool, error) {
	prepared := calls.local
	batch, err := prepareQuestionBatch(e, prepared)
	if err != nil {
		return nil, false, err
	}
	collector := calls.collector
	abortBeforeLocalExecution := func(cause error) ([]tools.Result, bool, error) {
		return nil, false, e.abortResultGroupForOperationalFailure(stepID, collector, cause)
	}
	for _, hosted := range calls.hosted {
		normalized, normalizeErr := normalizeToolCallForTranscriptChecked(
			hosted.Call,
			e.transcriptWorkingDir(),
			nil,
		)
		if normalizeErr != nil {
			return abortBeforeLocalExecution(fmt.Errorf(
				"normalize hosted tool call presentation (call_id=%s tool=%s): %w",
				hosted.Call.ID,
				hosted.Call.Name,
				normalizeErr,
			))
		}
		if err := e.steer(stepID, steering.ToolStarted[*outputReducer](normalized, nil)); err != nil {
			return abortBeforeLocalExecution(
				fmt.Errorf(
					"persist hosted tool started (call_id=%s tool=%s): %w",
					hosted.Call.ID,
					hosted.Call.Name,
					err,
				),
			)
		}
		e.recordAgentActivity(stepID, e.transcriptState.now())
		if err := e.steer(stepID, steerResultGroupReportIntent(
			collector,
			hosted.Result,
		)); err != nil {
			return abortBeforeLocalExecution(
				fmt.Errorf(
					"report hosted tool result (call_id=%s tool=%s): %w",
					hosted.Call.ID,
					hosted.Call.Name,
					err,
				),
			)
		}
		if fatal := collector.fatalSnapshot(); fatal != nil {
			return abortBeforeLocalExecution(fatal)
		}
	}
	executeErr := e.executePreparedToolCalls(ctx, stepID, prepared, collector, batch)
	postJoin, err := e.coordinateAcceptedResponsePostJoinForOwner(
		ctx,
		stepID,
		prepared,
		collector,
		executeErr,
	)
	if err != nil {
		return postJoin.results, false, err
	}
	return postJoin.results, e.WorkflowCompleted(), postJoin.semanticErr
}

func (e *Engine) coordinateAcceptedResponsePostJoinForOwner(
	ctx context.Context,
	stepID string,
	prepared []executorToolCall,
	collector *resultGroupCollector,
	executeErr error,
) (acceptedResponsePostJoinOutcome, error) {
	active := e.ActiveRun()
	if active == nil || active.StepID != stepID || active.ActiveKind != ActiveKindUserShell {
		return e.coordinateAcceptedResponsePostJoin(stepID, prepared, collector, executeErr)
	}
	deferred, _ := sendIntent(e, eiq.PostJoin[runtimeReducer](postJoin{stepID, prepared, collector, executeErr}))
	if ctx == nil {
		ctx = context.Background()
	}
	outcome, err := deferred.Await(context.WithoutCancel(ctx))
	if err != nil {
		if fatal := collector.fatalSnapshot(); fatal != nil {
			return outcome, errors.Join(fatal, err)
		}
	}
	return outcome, err
}

type postJoin struct {
	stepID     string
	prepared   []executorToolCall
	collector  *resultGroupCollector
	executeErr error
}

func (r runtimeReducer) PostJoin(_ context.Context, p postJoin) (acceptedResponsePostJoinOutcome, error) {
	return r.engine.coordinateAcceptedResponsePostJoin(p.stepID, p.prepared, p.collector, p.executeErr)
}

type acceptedResponsePostJoinOutcome struct {
	results     []tools.Result
	semanticErr error
}

func (e *Engine) coordinateAcceptedResponsePostJoin(
	stepID string,
	prepared []executorToolCall,
	collector *resultGroupCollector,
	executeErr error,
) (acceptedResponsePostJoinOutcome, error) {
	if collector.fatalSnapshot() == nil {
		if fatal, ok := resultGroupFatalFromError(executeErr); ok {
			return acceptedResponsePostJoinOutcome{}, fatal
		}
		for _, preparedCall := range prepared {
			call := preparedCall.call
			if result, resultErr := collector.result(call.ID); resultErr != nil {
				return acceptedResponsePostJoinOutcome{}, e.abortResultGroupForOperationalFailure(stepID, collector, resultErr)
			} else if result != nil {
				continue
			}
			interrupted := missingToolOutputInterruptedResult(
				call.ID,
				toolspec.ID(call.Name),
			)
			if err := e.steer(stepID, steerResultGroupReportIntent(
				collector,
				interrupted,
			)); err != nil {
				return acceptedResponsePostJoinOutcome{}, e.abortResultGroupForOperationalFailure(stepID, collector, fmt.Errorf(
					"semantic close failed to report interrupted tool result (call_id=%s tool=%s): %w",
					call.ID,
					call.Name,
					err,
				))
			}
		}
	}
	closeErr := e.steerRuntimeClose(
		stepID, steering.ResultGroupClose[*outputReducer](collector),
	)
	if fatal := collector.fatalSnapshot(); fatal != nil {
		return acceptedResponsePostJoinOutcome{}, fatal
	}
	results, resultsErr := resultGroupResultsForPreparedCalls(collector, prepared)
	if resultsErr != nil {
		return acceptedResponsePostJoinOutcome{}, resultsErr
	}
	if closeErr != nil {
		return acceptedResponsePostJoinOutcome{results: results}, closeErr
	}
	return acceptedResponsePostJoinOutcome{
		results:     results,
		semanticErr: executeErr,
	}, nil
}

func resultGroupResultsForPreparedCalls(
	collector *resultGroupCollector,
	prepared []executorToolCall,
) ([]tools.Result, error) {
	results := make([]tools.Result, len(prepared))
	for index, preparedCall := range prepared {
		result, err := collector.result(preparedCall.call.ID)
		if err != nil {
			return nil, err
		}
		if result == nil {
			return nil, fmt.Errorf(
				"result group call %q has no completed result after close",
				preparedCall.call.ID,
			)
		}
		results[index] = cloneToolResult(*result)
	}
	return results, nil
}
