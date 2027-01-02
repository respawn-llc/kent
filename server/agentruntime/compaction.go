package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"core/prompts"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	contextpb "core/shared/protoapi/gen/kent/api/chat_context"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

type compactionMode string

type compactionInstructionsInput struct {
	additional *string
}

const (
	compactionModeAuto                   compactionMode = "auto"
	compactionModeHandoff                compactionMode = "handoff"
	compactionModeManual                 compactionMode = "manual"
	compactionModeWorkflowPostCompletion compactionMode = "workflow_post_completion"

	compactionSoonReminderPercent = 85

	additionalCompactionInstructionsHeader                 = "# Additional user instructions or commentary for this task:"
	workflowPostCompletionCompactionAdditionalInstructions = "The current Workflow assignment is complete. Summarize the completed assignment and its durable handoff as completed work. Do not describe the assignment as ongoing, and do not add a current-assignment reminder."
	handoffDisabledByUserMessage                           = "User disabled the handoff manually for now. They do not want you to hand off at this time, so please keep working or retry this tool later."
	handoffTooEarlyMessage                                 = "It's too early to handoff right now. Don't worry, you still have plenty of time and memory to finish your work, so continue the current task for now. Only retry trigger_handoff after an explicit developer message says handoff is enabled."
	localCompactionToolsDisabledMessage                    = "Tools are disabled during handoff. Do NOT attempt to call any tools. Produce only the requested summary."
	localCompactionToolCallRetries                         = 3
)

var (
	ErrManualCompactionTooSoon = serverapi.ErrManualCompactionTooSoon
	ErrManualCompactionActive  = serverapi.ErrManualCompactionActive

	// errHandoffDisabledByUser is returned when the user has disabled handoff and the agent requests one.
	errHandoffDisabledByUser = errors.New(handoffDisabledByUserMessage)
	// errHandoffTooEarly is returned when the agent requests a handoff before the trigger_handoff tool is enabled.
	errHandoffTooEarly = errors.New(handoffTooEarlyMessage)
	// errCompactionDisabledModeNone is returned when manual compaction is requested while compaction_mode=none.
	errCompactionDisabledModeNone = serverapi.ErrManualCompactionDisabled
)

type compactionResult struct {
	engine                      string
	items                       []llm.ResponseItem
	windowTokens                int
	overflowRepair              compactionOverflowRepairStats
	localToolCallRejectionCount int
}

func (e *Engine) CompactContextForWorkflowContinuation(ctx context.Context) error {
	if !e.WorkflowContinuationCompactionRequired() {
		return nil
	}
	_, err := e.compactContext(ctx, compactionModeWorkflowPostCompletion, compactionInstructionsInput{}, nil, &catalogCompactionStep{})
	return err
}

func (e *Engine) WorkflowContinuationCompactionRequired() bool {
	return !e.compaction.WorkflowPostCompletionBoundary()
}

// SubmitWorkflowContinuationTurn consumes the prepared compaction boundary
// after the target turn succeeds.
func (e *Engine) SubmitWorkflowContinuationTurn(ctx context.Context) (WorkflowTurnResult, error) {
	if e == nil {
		return WorkflowTurnResult{}, errors.New("runtime engine is required")
	}
	result, err := e.SubmitWorkflowTurn(ctx)
	if err != nil {
		return WorkflowTurnResult{}, err
	}
	e.compaction.ApplyWorkflowPostCompletionActivity(workflowPostCompletionDurableActivity)
	return result, nil
}

func (e *Engine) WorkflowPreCompactionTokenLimit() (int, error) {
	if e == nil {
		return 0, errors.New("runtime engine is required")
	}
	if e.cfg.WorkflowPreCompactionTokenLimit <= 0 {
		return 0, errors.New("workflow pre-compaction token limit must be positive")
	}
	return e.cfg.WorkflowPreCompactionTokenLimit, nil
}

type manualCompactionSelectionFailure struct{ error }

func (f manualCompactionSelectionFailure) Unwrap() error { return f.error }

func (e *Engine) CompactContextAdmissionWithAcceptance(
	ctx context.Context,
	admission runtimeinput.ManualCompactionAdmission,
	accept CommandAcceptance,
) error {
	var guidance string
	if admission.Guidance != nil {
		guidance = *admission.Guidance
	}
	instructions, err := newCompactionInstructionsInput(guidance)
	if err != nil {
		return err
	}
	item := manualCompactionPendingWorkItem(admission)
	return e.scheduleOperationalPendingWork(ctx, operationalPendingWorkRequest{
		item:   item,
		accept: accept,
		run: func(pendingCtx context.Context, reservation *exclusiveStepWaiter) error {
			receipt, runErr := e.compactContext(pendingCtx, compactionModeManual, instructions, reservation, &catalogCompactionStep{})
			var rejected manualCompactionSelectionFailure
			if runErr != nil && !receipt.Committed && !errors.Is(runErr, errPendingOperationalWorkRemoved) && !errors.As(runErr, &rejected) {
				runErr = errors.Join(runErr, e.publishPendingWorkTechnicalRestoration(item))
			}
			return runErr
		},
	})
}

func (e *Engine) manualCompactionAdmissionError() error {
	if _, pending := e.generationContextSnapshot().(pendingGenerationContext); pending {
		return nil
	}
	// A finishing Agent Step can publish eligibility and disappear between reads.
	active := e.ActiveRun()
	err := e.manualCompactionEligibility()
	if err == ErrManualCompactionTooSoon && active != nil && isAgentStepKind(active.ActiveKind) {
		return nil
	}
	return err
}

func (e *Engine) manualCompactionEligibility() error {
	switch {
	case e.compaction.ActiveSnapshot() != nil:
		return ErrManualCompactionActive
	case e.compactionDisabled():
		return errCompactionDisabledModeNone
	case !e.compaction.ManualCompactionEligible():
		return ErrManualCompactionTooSoon
	default:
		return nil
	}
}

func (e *Engine) CompactContextForWorkflowPostCompletion(ctx context.Context) (session.CommitReceipt, error) {
	return e.compactContext(ctx, compactionModeWorkflowPostCompletion, compactionInstructionsInput{}, nil, nil)
}

func isAgentStepKind(kind ActiveKind) bool {
	switch kind {
	case ActiveKindUserTurn, ActiveKindWorkflowTurn, ActiveKindGoalLoop, ActiveKindBackground:
		return true
	default:
		return false
	}
}

func (e *Engine) TriggerHandoff(ctx context.Context, stepID string, activeCall llm.ToolCall, summarizerPrompt string, futureAgentMessage string) (string, bool, error) {
	_ = activeCall
	if strings.TrimSpace(stepID) == "" {
		return "", false, errors.New("trigger_handoff requires an active step")
	}
	if !e.AutoCompactionEnabled() {
		return "", false, errHandoffDisabledByUser
	}
	if e.compactionDisabled() {
		return "", false, errors.New("User explicitly disabled compaction in configuration.")
	}
	if !e.compaction.SoonReminderIssued() {
		return "", false, errHandoffTooEarly
	}
	e.compaction.QueueRequest(summarizerPrompt, futureAgentMessage)
	summary := "Handoff scheduled to run now."
	appended := strings.TrimSpace(futureAgentMessage) != ""
	return summary, appended, nil
}

func (e *Engine) compactContext(
	ctx context.Context,
	mode compactionMode,
	instructions compactionInstructionsInput,
	reservation *exclusiveStepWaiter,
	execution *catalogCompactionStep,
) (session.CommitReceipt, error) {
	e.pauseQueuedUserAutoDrain()
	defer e.resumeQueuedUserAutoDrain()
	var receipt session.CommitReceipt
	err := e.stepLifecycle.RunNext(ctx, exclusiveStepOptions{ActiveKind: ActiveKindCompaction, Reservation: reservation, CatalogCompaction: execution}, func(stepCtx context.Context, stepID string) error {
		if _, pending := e.generationContextSnapshot().(pendingGenerationContext); pending {
			return nil
		}
		if mode == compactionModeManual {
			if err := e.manualCompactionEligibility(); err != nil {
				return manualCompactionSelectionFailure{e.reportManualCompactionTechnicalFailure(stepID, err)}
			}
		}
		// A fresh Session prepares context before compaction can begin. For a
		// prepared Session, no-op compactions must preserve the previous outcome.
		if _, fresh := e.generationContextSnapshot().(freshGenerationContext); fresh && !e.compactionDisabled() {
			e.startCatalogCompactionExecution(execution)
		}
		if err := e.ensureMetaContextForCompaction(stepCtx, stepID); err != nil {
			e.startCatalogCompactionExecution(execution)
			if mode == compactionModeManual {
				return e.reportManualCompactionTechnicalFailure(stepID, err)
			}
			return err
		}
		_, compactReceipt, err := e.runCompaction(stepCtx, stepID, mode, instructions, llm.RetryOrdinary, execution)
		receipt = compactReceipt
		return err
	})
	// Standalone compaction does not pass through the agent-turn error reporter.
	e.surfaceRunError(err)
	return receipt, err
}

func (e *Engine) reportManualCompactionTechnicalFailure(
	stepID string,
	cause error,
) error {
	emitErr := e.steer(stepID, steering.CompactionFailed[*outputReducer](compactionModeManual, "selector", "unknown", cause))
	return errors.Join(cause, emitErr)
}

func (e *Engine) maybeReserveEagerCompaction(activeKind ActiveKind, assistant llm.Message) {
	if e == nil || e.isWorkflowAgent() || isBlankFinalAnswer(assistant) {
		return
	}
	switch activeKind {
	case ActiveKindUserTurn, ActiveKindGoalLoop, ActiveKindBackground:
	default:
		return
	}
	if !e.eagerCompactionEligible() {
		return
	}
	reservation, err := e.stepLifecycle.reserve(nil)
	if err != nil {
		e.surfaceRunError(err)
		return
	}
	if !e.launchLifecycleTask(func(ctx context.Context) *resultGroupFatal {
		defer e.stepLifecycle.release(reservation)
		err := e.stepLifecycle.RunNext(ctx, exclusiveStepOptions{ActiveKind: ActiveKindCompaction, Reservation: reservation}, func(stepCtx context.Context, stepID string) error {
			if !e.eagerCompactionEligible() {
				return nil
			}
			_, _, compactErr := e.compactNow(stepCtx, stepID, compactionModeAuto, compactionInstructionsInput{}, llm.RetrySingleAttempt)
			return compactErr
		})
		if fatal, ok := resultGroupFatalFromError(err); ok && !fatal.Committed {
			// A required passive notice write can abort the Step hosting speculative compaction.
			return fatal
		}
		e.surfaceRunError(err)
		return nil
	}) {
		e.stepLifecycle.release(reservation)
	}
}

func (e *Engine) autoCompactIfNeeded(ctx context.Context, stepID string, preview ...llm.ResponseItem) error {
	// A completed summary is awaiting its first live request, not another
	// compaction pass over the still-unprepared generation.
	if _, pending := e.generationContextSnapshot().(pendingGenerationContext); pending {
		return nil
	}
	selectedPreview := func() ([]llm.ResponseItem, error) {
		if len(preview) == 0 {
			return nil, nil
		}
		assembly, err := e.assembleRequest(ctx, preview, true)
		if err != nil {
			return nil, err
		}
		if assembly.thinking.update == nil {
			return preview, nil
		}
		return append([]llm.ResponseItem{*assembly.thinking.update}, preview...), nil
	}
	projected, err := selectedPreview()
	if err != nil {
		return err
	}
	if !e.compactionBudget(projected...).forced() {
		return nil
	}
	if _, _, err := e.compactNow(ctx, stepID, compactionModeAuto, compactionInstructionsInput{}, llm.RetryOrdinary, projected...); err != nil {
		return fmt.Errorf("auto compaction failed: %w", err)
	}
	if e.compactionBudget(projected...).forced() {
		return errors.New("auto compaction did not reduce context below threshold")
	}
	return nil
}

func (e *Engine) currentModel() string {
	if locked := e.store.LockedContract(); locked != nil && strings.TrimSpace(locked.Model) != "" {
		return strings.TrimSpace(locked.Model)
	}
	return strings.TrimSpace(e.cfg.Model)
}

func (e *Engine) estimatedCurrentTokenUsage(preview ...llm.ResponseItem) int {
	return e.contextTokens(e.usageState.Load(), preview...)
}

func (e *Engine) contextTokens(state *session.UsageState, preview ...llm.ResponseItem) int {
	estimated := e.estimatedProviderHistoryTokens()
	estimated += llm.EstimateItemsTokens(e.connectionSnapshot().TokenEstimator, preview)
	if state != nil && state.ReportedContextTokens != nil {
		return *state.ReportedContextTokens + max(0, estimated-state.EstimatedProviderTokens)
	}
	return estimated
}

func (e *Engine) compactNow(
	ctx context.Context,
	stepID string,
	mode compactionMode,
	instructionsInput compactionInstructionsInput,
	retryPolicy llm.GenerationRetryPolicy,
	preview ...llm.ResponseItem,
) (compactionResult, session.CommitReceipt, error) {
	return e.runCompaction(ctx, stepID, mode, instructionsInput, retryPolicy, nil, preview...)
}

func (e *Engine) runCompaction(
	ctx context.Context,
	stepID string,
	mode compactionMode,
	instructionsInput compactionInstructionsInput,
	retryPolicy llm.GenerationRetryPolicy,
	execution *catalogCompactionStep,
	preview ...llm.ResponseItem,
) (_ compactionResult, receipt session.CommitReceipt, err error) {
	defer func() {
		if err == nil || receipt.Committed {
			e.compaction.ClearRequest()
		}
	}()
	if _, pending := e.generationContextSnapshot().(pendingGenerationContext); pending {
		return compactionResult{}, session.CommitReceipt{}, nil
	}
	if e.compactionDisabled() {
		if mode == compactionModeAuto {
			return compactionResult{}, session.CommitReceipt{}, nil
		}
		return compactionResult{}, session.CommitReceipt{}, errCompactionDisabledModeNone
	}

	input, replacementEnd, appendPosition := e.transcriptState.snapshotWithAppendPosition()
	if len(input) == 0 {
		return compactionResult{}, session.CommitReceipt{}, nil
	}

	finishCatalogCompaction := e.beginCatalogCompaction(execution)
	defer finishCatalogCompaction()

	providerID := e.connectionSnapshot().TransportCapabilities.ProviderID

	compactionFailure := func(result compactionResult, err error) error {
		feedbackErr := e.emitLocalCompactionToolCallFeedback(stepID, result.localToolCallRejectionCount)
		provider := e.connectionSnapshot().TransportCapabilities.ProviderID
		notice := steering.CompactionFailed[*outputReducer](mode, result.engine, provider, err)
		return errors.Join(err, feedbackErr, e.steer(stepID, notice))
	}

	caps, err := e.providerCapabilities(ctx)
	if err != nil {
		return compactionResult{}, session.CommitReceipt{}, compactionFailure(compactionResult{}, err)
	}

	if err := e.steer(stepID, steering.CompactionActivity[*outputReducer](mode, e.compaction.Count()+1)); err != nil {
		return compactionResult{}, session.CommitReceipt{}, err
	}
	defer func() {
		if err := e.steer(stepID, steering.CompactionFinished[*outputReducer]()); err != nil {
			e.surfaceRunError(fmt.Errorf("clear compaction activity: %w", err))
		}
	}()
	if err := e.steer(stepID, steering.CompactionStarted[*outputReducer](mode, providerID)); err != nil {
		return compactionResult{}, session.CommitReceipt{}, err
	}
	instructions := compactionInstructionsForMode(mode, instructionsInput)
	var priorInstructions *session.CompactionPreservedInstructions
	var candidates []session.PreservedInstruction
	if e.cfg.Decision != nil {
		priorInstructions, candidates = e.transcriptState.compactionCandidates()
	}
	var result compactionResult
	remote := e.contextPolicy.CompactionMode == contextpb.CompactionMode_COMPACTION_MODE_PROVIDER_NATIVE
	var dispatchFactory dispatchRequestFactory
	if remote {
		dispatchFactory, err = e.activeDispatchRequestFactory(stepID, llm.CodexRequestKindCompaction.Optional())
	} else {
		dispatchFactory, err = e.localCompactionDispatchRequestFactory(stepID)
	}
	if err != nil {
		return compactionResult{}, session.CommitReceipt{}, compactionFailure(result, err)
	}
	effort := llm.ProviderThinkingEffort(e.cfg.Model, e.ThinkingLevel())
	if err := llm.ValidateModelReasoningEffort(e.cfg.Model, effort); err != nil {
		return compactionResult{}, session.CommitReceipt{}, compactionFailure(result, err)
	}
	thinking, err := prepareNativeThinking(input, replacementEnd, effort, e.store.Meta().OriginalThinkingEffort, llm.SupportsNativeThinkingUpdates(e.cfg.Model, caps))
	if err != nil {
		return compactionResult{}, session.CommitReceipt{}, compactionFailure(result, err)
	}
	if _, err := e.steerWithCommitReceipt(stepID, steerPreparedModelInputIntent(ctx, &preparedUserInjections{}, thinking)); err != nil {
		return compactionResult{}, session.CommitReceipt{}, compactionFailure(result, err)
	}
	if thinking.update != nil {
		input = append(input, *thinking.update)
	}
	if remote {
		var remoteInput []llm.ResponseItem
		result, remoteInput, err = e.compactRemote(ctx, stepID, input, instructions, dispatchFactory, retryPolicy)
		var checkpointErr *llm.CompactionCheckpointContractError
		if err != nil && errors.As(err, &checkpointErr) {
			if e.cfg.Debug {
				panic(checkpointErr)
			}
			attrs := []slog.Attr{
				slog.String("provider_id", providerID),
				slog.String("checkpoint_reason", string(checkpointErr.Reason)),
				slog.Int("compaction_count", checkpointErr.CompactionCount),
				slog.Int("output_count", checkpointErr.OutputCount),
				slog.Any("output_type_counts", checkpointErr.OutputTypeCounts),
			}
			var providerErr *llm.ProviderAPIError
			if errors.As(err, &providerErr) {
				if providerErr.StatusCode != nil {
					attrs = append(attrs, slog.Int("status_code", *providerErr.StatusCode))
				}
				if requestID, ok := textutil.OptionalTrimmed(providerErr.ProviderRequestID); ok {
					attrs = append(attrs, slog.String("request_id", requestID))
				}
			}
			slog.LogAttrs(ctx, slog.LevelError, "remote compaction returned a malformed checkpoint", attrs...)

			if retryPolicy == llm.RetryOrdinary {
				localFactory, factoryErr := e.localCompactionDispatchRequestFactory(stepID)
				if factoryErr != nil {
					err = errors.Join(err, factoryErr)
				} else {
					localResult, localErr := e.compactLocal(ctx, stepID, remoteInput, instructions, localFactory, retryPolicy)
					localResult.overflowRepair = result.overflowRepair.Add(localResult.overflowRepair)
					result = localResult
					if localErr != nil {
						err = errors.Join(err, localErr)
					} else {
						err = nil
					}
				}
			}
		}
	} else {
		result, err = e.compactLocal(ctx, stepID, input, instructions, dispatchFactory, retryPolicy)
	}
	if err != nil {
		return compactionResult{}, session.CommitReceipt{}, compactionFailure(result, err)
	}

	if len(result.items) == 0 {
		err := errors.New("compaction returned empty replacement history")
		return compactionResult{}, session.CommitReceipt{}, compactionFailure(result, err)
	}

	output := compactionOutput{summary: result.items}
	if mode == compactionModeWorkflowPostCompletion {
		output.workflowInputEnd = &appendPosition
	}
	if mode != compactionModeWorkflowPostCompletion && !e.WorkflowCompleted() {
		if execution, active := e.currentNodeExecutionConfig(); active {
			node := execution.Instructions.CurrentNode
			output.continuingCurrentNode = &node
		}
	}
	selectedMessages, err := e.selectInstructions(ctx, stepID, candidates)
	if err != nil {
		if ctx.Err() != nil {
			return compactionResult{}, session.CommitReceipt{}, ctx.Err()
		}
		e.decisionWarning(stepID, transcript.DecisionSelectionFailure, e.cfg.Decision.Target.ID)
		output.preservedInstructions = priorInstructions
	} else if len(selectedMessages) > 0 {
		output.preservedInstructions = &session.CompactionPreservedInstructions{
			Introduction: strings.TrimSpace(prompts.CompactionPreservedInstructions),
			Messages:     selectedMessages,
		}
	}
	if mode == compactionModeHandoff {
		if req := e.compaction.RequestSnapshot(); req != nil {
			if futureMessage, ok := handoffFutureAgentMessage(req.futureAgentMessage); ok {
				output.futureAgentMessage = &futureMessage
			}
		}
	}
	if output.preservedInstructions != nil {
		if err := e.fitCompactionInstructions(ctx, &output, session.CompactionEngine(result.engine), input, preview); err != nil {
			if ctx.Err() != nil {
				return compactionResult{}, session.CommitReceipt{}, ctx.Err()
			}
			output.preservedInstructions = nil
			slog.WarnContext(ctx, "estimate compaction Decision carryover", "step_id", stepID, "error", err)
		}
	}
	replacementReceipt, replacementErr := e.replaceCompactedHistory(stepID, result.engine, mode, output)
	if !replacementReceipt.Committed {
		if replacementErr == nil {
			replacementErr = errors.New("history replacement returned an uncommitted receipt without an error")
		}
		return compactionResult{}, replacementReceipt, compactionFailure(result, replacementErr)
	}
	e.compaction.SetManualCompactionEligible(false)
	e.persistCompletedCompactionFactsBestEffort(stepID, e.compaction.Count())
	finalizationErr := replacementErr
	if err := e.emitLocalCompactionToolCallFeedback(stepID, result.localToolCallRejectionCount); err != nil {
		finalizationErr = errors.Join(finalizationErr, err)
	}
	if result.overflowRepair.Collapsed() {
		if err := e.steer(stepID, steering.OperatorFeedback[*outputReducer](fmt.Sprintf(
			"Context compaction succeeded after collapsing tool payloads: %d shell outputs, %d patch inputs, ~%d tokens omitted. Full original tool payloads remain in pre-compaction transcript history but are omitted from the compacted model context.",
			result.overflowRepair.ShellOutputsCollapsed,
			result.overflowRepair.PatchInputsCollapsed,
			result.overflowRepair.EstimatedSavedTokens,
		), nil)); err != nil {
			finalizationErr = errors.Join(finalizationErr, err)
		}
	}
	compactionNumber := e.compaction.Count()
	windowTokens := result.windowTokens
	if windowTokens <= 0 {
		windowTokens = int(e.contextPolicy.ContextWindowTokens)
	}
	compactedUsage := llm.Usage{
		WindowTokens: windowTokens,
	}
	usageReceipt, usageErr := e.recordLastUsage(compactedUsage)
	if !usageReceipt.Committed {
		e.setLastUsage(compactedUsage)
	}
	if usageErr != nil {
		finalizationErr = errors.Join(finalizationErr, usageErr)
	}
	if err := e.steer(stepID, steering.CompactionCompleted[*outputReducer](mode, result.engine, providerID, compactionNumber)); err != nil {
		finalizationErr = errors.Join(finalizationErr, err)
	}
	return result, replacementReceipt, finalizationErr
}

func (e *Engine) emitLocalCompactionToolCallFeedback(stepID string, count int) error {
	var err error
	for range count {
		err = errors.Join(err, e.steer(stepID, steering.OperatorFeedback[*outputReducer](localCompactionToolsDisabledMessage, textutil.OptionalExactString("Model attempted to call tools during compaction"))))
	}
	return err
}

func (e *Engine) applyPendingHandoffIfNeeded(ctx context.Context, stepID string, preview ...llm.ResponseItem) (bool, error) {
	req := e.compaction.RequestSnapshot()
	if req == nil {
		return false, nil
	}
	instructions, err := newCompactionInstructionsInput(req.summarizerPrompt)
	if err != nil {
		return false, err
	}
	_, _, err = e.compactNow(ctx, stepID, compactionModeHandoff, instructions, llm.RetryOrdinary, preview...)
	return err == nil, err
}

func newCompactionInstructionsInput(args string) (compactionInstructionsInput, error) {
	if args == "" {
		return compactionInstructionsInput{}, nil
	}
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		return compactionInstructionsInput{}, errors.New("additional compaction instructions cannot be blank")
	}
	return compactionInstructionsInput{additional: &trimmed}, nil
}

func compactionInstructions(input compactionInstructionsInput) string {
	instructions := prompts.CompactionPrompt
	if input.additional == nil {
		return instructions
	}
	instructions = strings.TrimRight(instructions, "\n")
	return instructions + "\n\n" + additionalCompactionInstructionsHeader + "\n " + *input.additional
}

func compactionInstructionsForMode(mode compactionMode, input compactionInstructionsInput) string {
	if mode != compactionModeWorkflowPostCompletion {
		return compactionInstructions(input)
	}
	additional := workflowPostCompletionCompactionAdditionalInstructions
	if input.additional != nil {
		additional = strings.TrimSpace(additional) + "\n\n" + strings.TrimSpace(*input.additional)
	}
	return compactionInstructions(compactionInstructionsInput{additional: &additional})
}
