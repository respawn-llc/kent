package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"core/prompts"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

type defaultStepExecutor struct {
	engine *Engine
}

type completedResponseNext uint8

const (
	completedResponseNextInvalid completedResponseNext = iota
	completedResponseNextAccepted
	completedResponseNextExternalWorkflowTerminal
	completedResponseNextWorkflowPreflightRejected
	completedResponseNextFinalAnswerToolsTerminal
)

type preparedCompletedResponse struct {
	next                completedResponseNext
	resolution          completedResponseResolutionInstruction
	response            llm.Response
	phaseTurn           phaseProtocolTurn
	assistant           llm.Message
	assistantProvenance *TranscriptCommittedRowProvenance
	resolutionOutcome   completedResponseResolutionOutcome
	resolutionResolved  bool
	acceptedCalls       acceptedResponseCalls
	silentFinalAnswer   bool
	executedToolCall    bool
	patchEditsApplied   bool
	preflightRejection  *completedResponsePreflightRejection
}

type completedResponsePreflightRejection struct {
	cause error
}

type acceptedResponseCalls struct {
	local  []llm.ToolCall
	hosted []hostedToolExecution
	order  []acceptedResponseCallRef
}

type acceptedResponseCallSource uint8

const (
	acceptedResponseCallLocal acceptedResponseCallSource = iota + 1
	acceptedResponseCallHosted
)

type acceptedResponseCallRef struct {
	source acceptedResponseCallSource
	index  int
}

func planAcceptedResponseCalls(
	workflowActive bool,
	phaseTurn *phaseProtocolTurn,
	outputItems []llm.ResponseItem,
) (acceptedResponseCalls, *completedResponsePreflightRejection, error) {
	calls := acceptedResponseCalls{
		local:  append([]llm.ToolCall(nil), phaseTurn.LocalToolCalls...),
		hosted: append([]hostedToolExecution(nil), phaseTurn.HostedToolExecutions...),
	}
	phaseTurn.LocalToolCalls = nil
	phaseTurn.HostedToolExecutions = nil
	if rejection := classifyCompletedResponsePreflightRejection(
		workflowActive,
		calls,
	); rejection != nil {
		return acceptedResponseCalls{}, rejection, nil
	}
	if err := calls.establishCanonicalOrder(outputItems); err != nil {
		return acceptedResponseCalls{}, nil, err
	}
	return calls, nil, nil
}

func (c acceptedResponseCalls) hasCalls() bool {
	return len(c.local) > 0 || len(c.hosted) > 0
}

func (c acceptedResponseCalls) toolCalls() []llm.ToolCall {
	result := make([]llm.ToolCall, 0, len(c.order))
	for _, ref := range c.order {
		switch ref.source {
		case acceptedResponseCallLocal:
			result = append(result, c.local[ref.index])
		case acceptedResponseCallHosted:
			result = append(result, c.hosted[ref.index].Call)
		default:
			panic(fmt.Sprintf(
				"accepted response call order contains unknown source %d at index %d",
				ref.source,
				ref.index,
			))
		}
	}
	return result
}

func (c *acceptedResponseCalls) establishCanonicalOrder(outputItems []llm.ResponseItem) error {
	seenIDs := make(map[runtimeids.ToolCallID]struct{}, len(c.local)+len(c.hosted))
	for _, call := range c.local {
		if err := registerAcceptedCallID(seenIDs, call.ID); err != nil {
			return err
		}
	}
	for _, hosted := range c.hosted {
		if err := registerAcceptedCallID(seenIDs, hosted.Call.ID); err != nil {
			return err
		}
	}

	if len(c.hosted) == 0 {
		c.order = make([]acceptedResponseCallRef, len(c.local))
		for index := range c.local {
			c.order[index] = acceptedResponseCallRef{
				source: acceptedResponseCallLocal,
				index:  index,
			}
		}
		return nil
	}
	if len(c.local) == 0 {
		c.order = make([]acceptedResponseCallRef, len(c.hosted))
		for index := range c.hosted {
			c.order[index] = acceptedResponseCallRef{
				source: acceptedResponseCallHosted,
				index:  index,
			}
		}
		return nil
	}

	type positionedCall struct {
		position int
		ref      acceptedResponseCallRef
	}
	positioned := make([]positionedCall, 0, len(c.local)+len(c.hosted))
	seenPositions := make(map[int]runtimeids.ToolCallID, len(c.local)+len(c.hosted))
	for index, call := range c.local {
		positions := outputPositionsForLocalCall(outputItems, call.ID)
		if len(positions) != 1 {
			return fmt.Errorf(
				"mixed accepted local tool call %q has %d canonical output positions, want 1",
				call.ID,
				len(positions),
			)
		}
		if err := registerAcceptedOutputPosition(seenPositions, positions[0], call.ID); err != nil {
			return err
		}
		positioned = append(positioned, positionedCall{
			position: positions[0],
			ref: acceptedResponseCallRef{
				source: acceptedResponseCallLocal,
				index:  index,
			},
		})
	}
	for index, hosted := range c.hosted {
		if err := registerAcceptedOutputPosition(
			seenPositions,
			hosted.outputPosition,
			hosted.Call.ID,
		); err != nil {
			return err
		}
		positioned = append(positioned, positionedCall{
			position: hosted.outputPosition,
			ref: acceptedResponseCallRef{
				source: acceptedResponseCallHosted,
				index:  index,
			},
		})
	}
	sort.Slice(positioned, func(left, right int) bool {
		return positioned[left].position < positioned[right].position
	})
	c.order = make([]acceptedResponseCallRef, len(positioned))
	for index, call := range positioned {
		c.order[index] = call.ref
	}
	return nil
}

func registerAcceptedCallID(seen map[runtimeids.ToolCallID]struct{}, callID runtimeids.ToolCallID) error {
	if err := callID.Validate(); err != nil {
		return fmt.Errorf("accepted tool call ID: %w", err)
	}
	if _, exists := seen[callID]; exists {
		return fmt.Errorf("accepted tool call ID %q is duplicated", callID)
	}
	seen[callID] = struct{}{}
	return nil
}

func outputPositionsForLocalCall(items []llm.ResponseItem, callID runtimeids.ToolCallID) []int {
	var positions []int
	for position, item := range items {
		switch item.Type {
		case llm.ResponseItemTypeFunctionCall, llm.ResponseItemTypeCustomToolCall:
		default:
			continue
		}
		itemID, hasItemID := textutil.OptionalTrimmed(item.ID)
		itemCallID, hasItemCallID := textutil.OptionalTrimmed(item.CallID)
		if hasItemID && runtimeids.ToolCallID(itemID) == callID || hasItemCallID && runtimeids.ToolCallID(itemCallID) == callID {
			positions = append(positions, position)
		}
	}
	return positions
}

func registerAcceptedOutputPosition(
	seen map[int]runtimeids.ToolCallID,
	position int,
	callID runtimeids.ToolCallID,
) error {
	if previousCallID, exists := seen[position]; exists {
		return fmt.Errorf(
			"accepted tool calls %q and %q share canonical output position %d",
			previousCallID,
			callID,
			position,
		)
	}
	seen[position] = callID
	return nil
}

func (s *defaultStepExecutor) RunStepLoopWithOptions(ctx context.Context, stepID string, options stepLoopOptions) (result stepLoopResult, runErr error) {
	e := s.engine
	defer func() {
		runErr = errors.Join(runErr, e.messageFlow.FinalizeShellOutcomes(stepID))
	}()
	executedToolCall := false
	var interactiveAnswer *llm.Message
	patchEditsApplied, mismatchWarningCommitted := false, false
	for {
		if err := ctx.Err(); err != nil {
			return stepLoopResult{}, err
		}
		if err := e.stepLifecycle.BeginAgentStepBoundary(ctx); err != nil {
			return stepLoopResult{}, err
		}
		if _, err := e.backgroundFlow.flushPendingNotices(stepID); err != nil {
			return stepLoopResult{}, err
		}
		if terminal, err := s.workflowDurableCompletionTerminal(ctx, stepID); err != nil {
			return stepLoopResult{}, err
		} else if terminal {
			e.cascadeCompleteActiveGoalOnWorkflowCompletion(stepID)
			return stepLoopResult{ExecutedToolCall: executedToolCall}, nil
		}
		var streamSteerErr error
		candidate, err := e.generateWithMissingToolOutputRepair(
			ctx,
			stepID,
			func() (llm.Request, error) {
				request, err := s.buildActiveTurnRequestAtBoundary(ctx, stepID, options, &mismatchWarningCommitted)
				if err == nil {
					// The first request commits this turn's Queue item. Rebuilding
					// that request may accept more Steers, never another Queue item.
					options.QueuedInput = nil
				}
				return request, err
			},
			llm.StreamCallbacks{
				OnAssistantSourceComplete: func(source llm.AssistantSource) {
					if streamSteerErr == nil {
						streamSteerErr = e.steer(stepID, steering.AssistantSourceComplete[*outputReducer](source))
					}
				},
				OnAssistantDelta: func(delta llm.AssistantDelta) {
					if streamSteerErr == nil {
						streamSteerErr = e.steer(stepID, steering.AssistantDelta[*outputReducer](delta))
					}
				},
				OnReasoningSummaryDelta: func(delta llm.ReasoningSummaryDelta) {
					if streamSteerErr == nil {
						streamSteerErr = e.steer(stepID, steering.ReasoningDelta[*outputReducer](delta))
					}
				},
				OnOutputItem: func(item llm.ResponseItem) {
					if streamSteerErr == nil {
						streamSteerErr = e.steerProviderOutputItem(stepID, item)
					}
				},
			},
			func() {
				_ = e.resetReasoningAndClearStreamingState(stepID)
			},
		)
		if err != nil {
			return stepLoopResult{}, err
		}
		if streamSteerErr != nil {
			return stepLoopResult{}, fmt.Errorf("apply streamed output: %w", streamSteerErr)
		}
		resp := candidate.response

		prepared, err := s.prepareCompletedResponse(ctx, stepID, resp, options)
		if err != nil {
			return stepLoopResult{}, err
		}
		if prepared.executedToolCall {
			executedToolCall = true
		}
		patchEditsApplied = patchEditsApplied || prepared.patchEditsApplied
		var resolution completedResponseResolutionOutcome
		if prepared.resolutionResolved {
			resolution = prepared.resolutionOutcome
		} else {
			resolution, err = e.resolveCompletedResponseStream(stepID, prepared.resolution)
			if err != nil {
				return stepLoopResult{}, err
			}
		}
		assistantPhase, _ := textutil.OptionalValue(prepared.assistant.Phase)
		if prepared.next != completedResponseNextAccepted || (prepared.assistant.NativeResponse == nil &&
			transcript.ClassifyAssistantPhase(string(assistantPhase)) != transcript.AssistantPhaseFinal) {
			if err := s.resolveReasoningDisposition(stepID, prepared.next, prepared.response.Reasoning); err != nil {
				return stepLoopResult{}, err
			}
		}
		switch prepared.next {
		case completedResponseNextExternalWorkflowTerminal:
			e.cascadeCompleteActiveGoalOnWorkflowCompletion(stepID)
			return stepLoopResult{ExecutedToolCall: executedToolCall}, nil
		case completedResponseNextWorkflowPreflightRejected:
			if prepared.preflightRejection == nil {
				return stepLoopResult{}, errors.New("workflow preflight rejection action requires rejection details")
			}
			terminal, err := s.appendWorkflowInvalidCompletionNudge(ctx, stepID, prepared.preflightRejection.cause)
			if err != nil {
				return stepLoopResult{}, err
			}
			if terminal {
				return stepLoopResult{ExecutedToolCall: executedToolCall}, nil
			}
			continue
		case completedResponseNextFinalAnswerToolsTerminal:
			// The exact Workflow execution already decided this terminal
			// outcome. An attached final here has no committed response row.
			_, err = e.commitAcceptedResponseCandidate(stepID, candidate, mismatchWarningCommitted)
			if err != nil {
				return stepLoopResult{}, err
			}
			e.submitSessionNaming(prepared.response)
			e.cascadeCompleteActiveGoalOnWorkflowCompletion(stepID)
			return stepLoopResult{FinalAnswer: textutil.Value(prepared.assistant), ExecutedToolCall: true}, nil
		case completedResponseNextAccepted:
			mismatchWarningCommitted, err = e.commitAcceptedResponseCandidate(stepID, candidate, mismatchWarningCommitted)
			if err != nil {
				return stepLoopResult{}, err
			}
		default:
			return stepLoopResult{}, errors.New("completed response preparation produced an invalid next action")
		}

		assistantMsg := prepared.assistant
		assistantProvenance := cloneTranscriptCommittedRowProvenance(prepared.assistantProvenance)
		assistantEventEmitted := resolution.committedAssistantEventPublished
		silentFinalAnswer := prepared.silentFinalAnswer
		effect, decision, err := s.applyCompletedResponse(ctx, stepID, prepared, assistantProvenance, &patchEditsApplied)
		if err != nil {
			return stepLoopResult{}, err
		}
		switch effect {
		case responseContinue:
			continue
		case responseDrainAndContinue:
			if err := e.stepLifecycle.DrainAgentStepBoundary(ctx); err != nil {
				return stepLoopResult{}, err
			}
			continue
		case responseWorkflowFinished:
			return stepLoopResult{ExecutedToolCall: executedToolCall}, nil
		case responseWorkflowFinal:
			return stepLoopResult{FinalAnswer: textutil.Value(assistantMsg), ExecutedToolCall: executedToolCall}, nil
		case responseEndTurn:
			if followed, err := e.announceResources(stepID, true); err != nil {
				return stepLoopResult{}, err
			} else if followed {
				if interactiveAnswer == nil && !isBlankFinalAnswer(assistantMsg) {
					interactiveAnswer = textutil.Value(assistantMsg)
				}
				continue
			}
			if interactiveAnswer != nil {
				return stepLoopResult{FinalAnswer: interactiveAnswer, ExecutedToolCall: executedToolCall}, nil
			}
			if silentFinalAnswer || decision == headlessFinishEmptyExit {
				return stepLoopResult{SilentFinal: true, ExecutedToolCall: executedToolCall}, nil
			}

			effectiveReviewerFrequency, effectiveReviewerClient := e.reviewerTurnConfigSnapshot()
			if !assistantEventEmitted {
				if err := e.steer(stepID, steerCommittedAssistantMessageIntent(assistantMsg, assistantProvenance)); err != nil {
					return stepLoopResult{}, err
				}
			}
			if e.shouldRunReviewerTurn(effectiveReviewerFrequency, effectiveReviewerClient, patchEditsApplied) {
				if err := e.startReviewer(ctx, stepID, effectiveReviewerClient); err != nil {
					e.surfaceRunErrorForStep(stepID, err)
				}
			}
			return stepLoopResult{FinalAnswer: textutil.Value(assistantMsg), ExecutedToolCall: executedToolCall}, nil
		}

	}
}

type completedResponseEffect uint8

const (
	responseContinue completedResponseEffect = iota
	responseDrainAndContinue
	responseEndTurn
	responseWorkflowFinished
	responseWorkflowFinal
)

func (s *defaultStepExecutor) applyCompletedResponse(
	ctx context.Context, stepID string, prepared preparedCompletedResponse,
	provenance *TranscriptCommittedRowProvenance, patchEditsApplied *bool,
) (completedResponseEffect, headlessFinishDecision, error) {
	e := s.engine
	resp, phase, assistant, calls := prepared.response, prepared.phaseTurn, prepared.assistant, prepared.acceptedCalls
	ordinary := !e.goalActive() && !e.currentNodeExecutionActive()
	ordinaryTurnEnded := ordinary && resp.EndTurn != nil && *resp.EndTurn
	toolContinuation := calls.hasCalls() && (ordinaryTurnEnded && len(calls.local) > 0 ||
		!ordinaryTurnEnded && (assistant.NativeResponse == nil || !responseCompletesAfterTools(assistant, phase, calls)))

	resolve := func(effect completedResponseEffect) (completedResponseEffect, headlessFinishDecision, error) {
		silent := prepared.silentFinalAnswer || !e.currentNodeExecutionActive() && isBlankFinalAnswer(assistant)
		decision, err := e.liveRun.resolveHeadlessResponse(stepID, assistant, provenance, effect == responseEndTurn, silent)
		if decision == headlessFinishRefused {
			effect = responseContinue
		}
		return effect, decision, err
	}
	if toolContinuation {
		// A local tool can block on a Question. Deliver an already accepted
		// response before executing the continuing tool.
		if _, _, err := resolve(responseContinue); err != nil {
			return responseContinue, headlessFinishUndecided, err
		}
	}
	effect, err := s.executeCompletedResponse(ctx, stepID, prepared, patchEditsApplied, ordinaryTurnEnded, toolContinuation)
	if err != nil || toolContinuation {
		return effect, headlessFinishUndecided, err
	}
	return resolve(effect)
}

func (s *defaultStepExecutor) executeCompletedResponse(
	ctx context.Context, stepID string, prepared preparedCompletedResponse,
	patchEditsApplied *bool, ordinaryTurnEnded, toolContinuation bool,
) (completedResponseEffect, error) {
	e := s.engine
	resp, phase, assistant, calls := prepared.response, prepared.phaseTurn, prepared.assistant, prepared.acceptedCalls
	if !prepared.silentFinalAnswer && phase.MissingAssistantPhase {
		if err := e.steer(stepID, steering.ModelFeedback[*outputReducer](missingAssistantPhaseWarning)); err != nil {
			return responseContinue, err
		}
	}
	if calls.hasCalls() {
		applied, terminal, err := s.executeAcceptedToolCallsAndAppendResults(ctx, stepID, calls)
		if err != nil {
			return responseContinue, err
		}
		if err := e.stepLifecycle.CompleteAgentStepBoundary(ctx); err != nil {
			return responseContinue, err
		}
		e.submitSessionNaming(resp)
		*patchEditsApplied = *patchEditsApplied || applied
		if terminal {
			e.cascadeCompleteActiveGoalOnWorkflowCompletion(stepID)
			return responseWorkflowFinished, nil
		}
		if toolContinuation {
			return responseContinue, nil
		}
	}

	e.submitSessionNaming(resp)
	if resp.EndTurn != nil && !*resp.EndTurn && !e.goalActive() && !e.currentNodeExecutionActive() ||
		!ordinaryTurnEnded && assistant.Content == nil && responseContainsProgress(resp) {
		return responseContinue, e.stepLifecycle.CompleteAgentStepBoundary(ctx)
	}
	if !ordinaryTurnEnded && assistant.Content == nil {
		return responseContinue, errors.New("provider contract violation: response contained no final content, tool calls, reasoning, or commentary")
	}

	content, _ := textutil.OptionalValue(assistant.Content)
	content = strings.TrimSpace(content)
	if phase.EffectivePhase.Is(llm.MessagePhaseFinal) && content != "" {
		handled, terminal, err := s.handleWorkflowCompletionSubmission(ctx, stepID, content)
		if terminal {
			return responseWorkflowFinal, err
		}
		if handled || err != nil {
			return responseContinue, err
		}
	}
	if phase.MissingAssistantPhase {
		return responseContinue, nil
	}
	if phase.EnforcePhaseProtocol && !messagePhaseIs(assistant, llm.MessagePhaseFinal) {
		return responseContinue, e.steer(stepID, steering.ModelFeedback[*outputReducer](commentaryWithoutToolCallsWarning))
	}
	if e.messageFlow.HasPendingUserSteers() || e.backgroundFlow.HasPendingNotices() {
		return responseDrainAndContinue, nil
	}
	if execution, active := e.currentNodeExecutionConfig(); active && execution.Controller != nil {
		if assistant.Content != nil && content == "" && !prepared.silentFinalAnswer {
			return responseContinue, e.steer(stepID, steering.ModelFeedback[*outputReducer](workflowFinalWithoutContentWarning))
		}
		if phase.EffectivePhase == nil || phase.EffectivePhase.IsAbsent() {
			handled, terminal, err := s.handleWorkflowCompletionSubmission(ctx, stepID, content)
			if terminal {
				if prepared.silentFinalAnswer {
					return responseWorkflowFinished, err
				}
				return responseWorkflowFinal, err
			}
			if handled || err != nil {
				return responseContinue, err
			}
		}
		if phase.EffectivePhase.Is(llm.MessagePhaseCommentary) {
			return responseContinue, nil
		}
	}
	return responseEndTurn, nil
}

func (s *defaultStepExecutor) buildActiveTurnRequestAtBoundary(
	ctx context.Context,
	stepID string,
	options stepLoopOptions,
	mismatchWarningCommitted *bool,
) (llm.Request, error) {
	for {
		if err := ctx.Err(); err != nil {
			return llm.Request{}, err
		}
		claim, err := s.engine.messageFlow.ProcessPendingShellActions(ctx, stepID, options.QueuedInput)
		if err != nil {
			return llm.Request{}, err
		}
		request, rebuild, err := s.prepareActiveTurnRequest(ctx, stepID, options, mismatchWarningCommitted, claim)
		if err != nil || !rebuild {
			return request, err
		}
		if err := s.engine.stepLifecycle.BeginAgentStepBoundary(ctx); err != nil {
			return llm.Request{}, err
		}
	}
}

func (s *defaultStepExecutor) prepareActiveTurnRequest(ctx context.Context, stepID string, options stepLoopOptions, mismatchWarningCommitted *bool, claim *queuedUserMessageClaim) (llm.Request, bool, error) {
	e := s.engine
	defer e.messageFlow.ReleasePendingInputClaim(claim)
	prepared := e.messageFlow.PreparePendingUserInjections(claim)
	hasConversation, unansweredReminder := e.transcriptRuntimeState().idleResumeEvidence()
	compactionCount := e.compaction.Count()
	lastActivity := e.store.ContextFacts().LastAgentActivityAt
	if err := s.prepareModelTurn(ctx, stepID, prepared.items...); err != nil {
		return llm.Request{}, false, err
	}
	if err := s.engine.prepareRequestGenerationContext(ctx, stepID); err != nil {
		return llm.Request{}, false, err
	}
	if _, err := e.announceResources(stepID, false); err != nil {
		return llm.Request{}, false, err
	}
	now := e.transcriptRuntimeState().now()
	if hasConversation && !unansweredReminder && e.compaction.Count() == compactionCount &&
		idleResumeEligible(e.cfg.IdleResumeReminderSeconds, lastActivity, now) {
		prepared.prependRuntimeMessages([]llm.Message{{
			Role:        llm.RoleDeveloper,
			MessageType: textutil.Value(llm.MessageTypeIdleResumeReminder),
			Content: textutil.Value(prompts.RenderIdleResumeReminder(
				formatIdleResumeDuration(now.Sub(*lastActivity)), formatEnvironmentTime(now))),
		}})
	}
	if err := s.engine.validateWorkflowInstructions(); err != nil {
		return llm.Request{}, false, err
	}
	assembly, err := s.engine.assembleRequest(ctx, stepID, prepared.items, true, true)
	if err != nil {
		return llm.Request{}, false, err
	}
	if s.engine.HasPendingRuntimeOperations() || e.messageFlow.HasPendingUserSteers() {
		return llm.Request{}, true, nil
	}
	if err := ctx.Err(); err != nil {
		return llm.Request{}, false, err
	}
	factory, err := s.engine.activeDispatchRequestFactory(stepID, llm.CodexRequestKindTurn.Optional())
	if err != nil {
		return llm.Request{}, false, err
	}
	request, err := factory.generation(assembly.request)
	if err != nil {
		return llm.Request{}, false, err
	}
	result, err := e.messageFlow.CommitPreparedUserInjections(ctx, stepID, prepared, assembly.thinking)
	observeQueuedUserFlushCommit(options, result)
	if result.startedStep {
		*mismatchWarningCommitted = false
	}
	return request, false, err
}

func (s *defaultStepExecutor) prepareCompletedResponse(ctx context.Context, stepID string, resp llm.Response, options stepLoopOptions) (preparedCompletedResponse, error) {
	e := s.engine
	if e.WorkflowTerminalState().Completed {
		return preparedCompletedResponse{
			next:       completedResponseNextExternalWorkflowTerminal,
			resolution: completedResponseAbortInstruction(),
			response:   resp,
			assistant:  resp.Assistant,
		}, nil
	}

	localToolCalls := append([]llm.ToolCall(nil), resp.ToolCalls...)
	shape, err := e.lockedRequestShape()
	if err != nil {
		return preparedCompletedResponse{}, err
	}
	hostedToolExecutions := hostedToolExecutionsFromOutputItems(resp.OutputItems, tools.DefinitionsFor(shape.EnabledTools))
	phaseTurn, err := e.applyPhaseProtocol(ctx, resp, resp.Assistant, localToolCalls, hostedToolExecutions)
	if err != nil {
		return preparedCompletedResponse{}, err
	}
	assistantMsg := phaseTurn.Assistant
	acceptedCalls, rejection, err := planAcceptedResponseCalls(
		e.currentNodeExecutionActive(),
		&phaseTurn,
		resp.OutputItems,
	)
	if err != nil {
		return preparedCompletedResponse{}, err
	}
	executedToolCall := acceptedCalls.hasCalls()
	silentFinalAnswer := isBlankFinalAnswer(assistantMsg) &&
		!e.goalActive() &&
		!e.currentNodeExecutionActive()
	if resp.EndTurn != nil && !e.goalActive() && !e.currentNodeExecutionActive() {
		silentFinalAnswer = *resp.EndTurn && len(acceptedCalls.local) == 0 &&
			(assistantMsg.Content == nil || strings.TrimSpace(*assistantMsg.Content) == "")
	}
	if silentFinalAnswer && acceptedCalls.hasCalls() && resp.EndTurn == nil {
		return preparedCompletedResponse{}, fmt.Errorf(
			"provider returned a blank final answer with %d accepted tool calls",
			len(acceptedCalls.order),
		)
	}

	if rejection != nil {
		return preparedCompletedResponse{
			next:               completedResponseNextWorkflowPreflightRejected,
			resolution:         completedResponseAbortInstruction(),
			response:           resp,
			phaseTurn:          phaseTurn,
			assistant:          assistantMsg,
			silentFinalAnswer:  silentFinalAnswer,
			executedToolCall:   executedToolCall,
			preflightRejection: rejection,
		}, nil
	}
	preparedLocalCalls, err := prepareExecutorToolCalls(
		e,
		stepID,
		e.currentNodeExecutionActive(),
		acceptedCalls.local,
	)
	if err != nil {
		return preparedCompletedResponse{}, err
	}
	for index := range preparedLocalCalls {
		normalized, normalizeErr := normalizeToolCallForTranscriptChecked(
			preparedLocalCalls[index].executableCall,
			e.transcriptWorkingDir(),
		)
		if normalizeErr != nil {
			return preparedCompletedResponse{}, fmt.Errorf(
				"normalize accepted tool call presentation: %w",
				normalizeErr,
			)
		}
		acceptedCalls.local[index] = normalized
	}
	assistantMsg.ToolCalls = acceptedCalls.toolCalls()
	phaseTurn.Assistant = assistantMsg

	// Without a phase protocol, an answer with only completed hosted work is
	// already final. Hosted observations do not require a model continuation.
	patchEditsApplied := false
	if assistantMsg.NativeResponse == nil && responseCompletesAfterTools(assistantMsg, phaseTurn, acceptedCalls) {
		applied, terminal, err := s.materializeFinalAnswerToolCalls(ctx, stepID, acceptedCalls, options)
		if err != nil {
			return preparedCompletedResponse{}, err
		}
		patchEditsApplied = applied
		if terminal {
			return preparedCompletedResponse{
				next:              completedResponseNextFinalAnswerToolsTerminal,
				resolution:        completedResponseAbortInstruction(),
				response:          resp,
				phaseTurn:         phaseTurn,
				assistant:         assistantMsg,
				silentFinalAnswer: silentFinalAnswer,
				executedToolCall:  true,
				patchEditsApplied: patchEditsApplied,
			}, nil
		}
		assistantMsg.ToolCalls = nil
		acceptedCalls = acceptedResponseCalls{}
		phaseTurn.Assistant = assistantMsg
		if err := e.steer(stepID, steering.ConversationUpdated[*outputReducer]()); err != nil {
			return preparedCompletedResponse{}, err
		}
	}

	assistantPhase, _ := textutil.OptionalValue(assistantMsg.Phase)
	if assistantMsg.NativeResponse != nil {
		native, err := s.prepareNativeReasoning(stepID, assistantMsg.NativeResponse)
		if err != nil {
			return preparedCompletedResponse{}, err
		}
		assistantMsg.NativeResponse = native
	} else if transcript.ClassifyAssistantPhase(string(assistantPhase)) == transcript.AssistantPhaseFinal {
		if err := s.resolveReasoningDisposition(stepID, completedResponseNextAccepted, resp.Reasoning); err != nil {
			return preparedCompletedResponse{}, err
		}
	}

	if !silentFinalAnswer {
		assistantChars := 0
		if assistantMsg.Content != nil {
			assistantChars = len(*assistantMsg.Content)
		}
		if err := e.steer(stepID, steering.ModelResponseReceived[*outputReducer](ModelResponseTrace{
			AssistantPhase:   assistantPhase,
			AssistantChars:   assistantChars,
			ToolCallsCount:   len(resp.ToolCalls),
			OutputItemsCount: len(resp.OutputItems),
			OutputItemTypes:  summarizeOutputItemTypes(resp.OutputItems),
		})); err != nil {
			return preparedCompletedResponse{}, err
		}
	}
	assistantCommitResult := steeringAssistantCommitResult{}
	if err := e.steer(
		stepID,
		steering.AssistantCommit[*outputReducer](steering.AssistantResponse{
			NativeResponse: assistantMsg.NativeResponse, Content: assistantMsg.Content,
			Phase: assistantMsg.Phase, ToolCalls: assistantMsg.ToolCalls, ReasoningItems: assistantMsg.ReasoningItems,
		}, &assistantCommitResult),
	); err != nil {
		return preparedCompletedResponse{}, err
	}
	assistantProvenance := assistantCommitResult.provenance
	if assistantMsg.NativeResponse != nil {
		if err := s.resetProvisionalReasoning(stepID); err != nil {
			return preparedCompletedResponse{}, err
		}
	}
	if !acceptedCalls.hasCalls() {
		e.compaction.SetManualCompactionEligible(true)
		e.persistManualCompactEligibilityBestEffort(stepID, true)
	}
	return preparedCompletedResponse{
		next:                completedResponseNextAccepted,
		resolution:          completedResponseAbortInstruction(),
		resolutionOutcome:   assistantCommitResult.resolution,
		resolutionResolved:  true,
		response:            resp,
		phaseTurn:           phaseTurn,
		assistant:           assistantMsg,
		assistantProvenance: cloneTranscriptCommittedRowProvenance(assistantProvenance),
		acceptedCalls:       acceptedCalls,
		silentFinalAnswer:   silentFinalAnswer,
		executedToolCall:    executedToolCall,
		patchEditsApplied:   patchEditsApplied,
	}, nil
}

func classifyCompletedResponsePreflightRejection(workflowActive bool, calls acceptedResponseCalls) *completedResponsePreflightRejection {
	err := workflowPreflightError(workflowActive, calls.local, calls.hosted)
	if err == nil {
		return nil
	}
	return &completedResponsePreflightRejection{cause: err}
}

func responseCompletesAfterTools(assistant llm.Message, phase phaseProtocolTurn, calls acceptedResponseCalls) bool {
	return (messagePhaseIs(assistant, llm.MessagePhaseFinal) ||
		(!phase.EnforcePhaseProtocol && phase.EffectivePhase.IsAbsent() && len(calls.local) == 0)) &&
		assistant.Content != nil && strings.TrimSpace(*assistant.Content) != "" && calls.hasCalls()
}

func (s *defaultStepExecutor) materializeFinalAnswerToolCalls(ctx context.Context, stepID string, calls acceptedResponseCalls, options stepLoopOptions) (bool, bool, error) {
	e := s.engine
	toolCallMessage := finalAnswerToolCalls(calls.toolCalls())
	if err := e.steer(stepID, steering.FinalAnswerToolCalls[*outputReducer](toolCallMessage.ToolCalls)); err != nil {
		return false, false, err
	}

	if len(VisibleChatEntriesFromMessage(toolCallMessage)) > 0 {
		if err := e.steer(stepID, steerCommittedAssistantMessageIntent(toolCallMessage, nil)); err != nil {
			return false, false, err
		}
	}

	patchEditsApplied, terminal, err := s.executeAcceptedToolCallsAndAppendResults(
		ctx,
		stepID,
		calls,
	)
	if err != nil {
		return false, false, err
	}
	if calls.hasCalls() {
		if err := e.stepLifecycle.CompleteAgentStepBoundary(ctx); err != nil {
			return false, false, err
		}
	}
	return patchEditsApplied, terminal, nil
}

func (s *defaultStepExecutor) executeAcceptedToolCallsAndAppendResults(
	ctx context.Context,
	stepID string,
	calls acceptedResponseCalls,
) (bool, bool, error) {
	if !calls.hasCalls() {
		return false, false, nil
	}
	e := s.engine
	results, durableTerminal, err := e.executeAcceptedToolCallsCoordinated(
		ctx,
		stepID,
		calls,
	)
	if err != nil {
		return false, false, err
	}
	patchEditsApplied := false
	terminal := hasWorkflowTerminalResult(results)
	for _, result := range results {
		if !result.IsError && (result.Name == toolspec.ToolPatch || result.Name == toolspec.ToolEdit) {
			patchEditsApplied = true
		}
	}
	return patchEditsApplied, terminal || durableTerminal, nil
}

func (s *defaultStepExecutor) workflowDurableCompletionTerminal(_ context.Context, stepID string) (bool, error) {
	if !s.engine.WorkflowTerminalState().Completed {
		return false, nil
	}
	if err := s.engine.resetReasoningAndClearStreamingState(stepID); err != nil {
		return false, err
	}
	return true, nil
}

func (s *defaultStepExecutor) handleWorkflowCompletionSubmission(ctx context.Context, stepID string, content string) (bool, bool, error) {
	e := s.engine
	execution, active := e.currentNodeExecutionConfig()
	if !active || execution.Controller == nil {
		return false, false, nil
	}
	mode, err := e.workflowCompletionMode(ctx)
	if err != nil {
		return false, false, err
	}
	content = strings.TrimSpace(content)
	var (
		parsed workflowruntime.ParsedCompletion
	)
	switch mode {
	case workflowruntime.CompletionModeStructuredOutput:
		parsed, err = workflowruntime.DecodeCompletion([]byte(content), execution.Contract)
	case workflowruntime.CompletionModeUnstructuredOutput:
		parsed, err = workflowruntime.DecodeUnstructuredCompletion(content, execution.Contract)
	case workflowruntime.CompletionModeShellCommand:
		terminal, nudgeErr := s.appendWorkflowInvalidCompletionNudge(ctx, stepID, errors.New("normal final answers do not complete shell-command workflow nodes"))
		return true, terminal, nudgeErr
	case workflowruntime.CompletionModeTool:
		record, recordErr := e.recordWorkflowProtocolViolation(ctx, workflowruntime.ViolationKindInvalidCompletion, content)
		if recordErr != nil {
			return true, false, recordErr
		}
		if record.Interrupted {
			return true, true, nil
		}
		if err := e.steer(stepID, steering.ModelFeedback[*outputReducer](workflowFinalAnswerNudge)); err != nil {
			return true, false, err
		}
		return true, false, nil
	default:
		return false, false, nil
	}
	if err != nil {
		terminal, nudgeErr := s.appendWorkflowInvalidCompletionNudge(ctx, stepID, err)
		return true, terminal, nudgeErr
	}
	completed, completeErr := s.completeCurrentNodeExecutionFromParsed(ctx, stepID, parsed)
	if completeErr != nil && !completed.IsApplied() {
		var blockers *serverapi.ResourceBlockers
		if errors.As(completeErr, &blockers) {
			return true, false, e.steer(stepID, steering.ModelFeedback[*outputReducer](resourceCompletionGuidance(blockers)))
		}
		if !isWorkflowCompletionValidationError(completeErr) {
			return true, true, completeErr
		}
		terminal, nudgeErr := s.appendWorkflowInvalidCompletionNudge(ctx, stepID, completeErr)
		return true, terminal, nudgeErr
	}
	if completeErr != nil {
		if err := e.steer(
			stepID,
			steering.OperatorFeedback[*outputReducer](completeErr.Error(), nil),
		); err != nil {
			return true, true, err
		}
	}
	e.cascadeCompleteActiveGoalOnWorkflowCompletion(stepID)
	return true, true, nil
}

func (s *defaultStepExecutor) completeCurrentNodeExecutionFromParsed(
	ctx context.Context,
	stepID string,
	parsed workflowruntime.ParsedCompletion,
) (workflowruntime.CompletionResult, error) {
	return s.engine.completeWorkflowCurrentNode(ctx, stepID, parsed)
}

func (s *defaultStepExecutor) appendWorkflowInvalidCompletionNudge(ctx context.Context, stepID string, err error) (bool, error) {
	e := s.engine
	record, recordErr := e.recordWorkflowProtocolViolation(ctx, workflowruntime.ViolationKindInvalidCompletion, err.Error())
	if recordErr != nil {
		return false, recordErr
	}
	if record.Interrupted {
		return true, nil
	}
	instructions, instructionsErr := e.currentWorkflowCompletionInstructions(ctx)
	if instructionsErr != nil {
		return false, instructionsErr
	}
	goalText := ""
	goalReminder := ""
	if objective, reminder, ok := e.goalContinuation().reminderContext(); ok {
		goalText = objective
		goalReminder = reminder
	}
	content, renderErr := prompts.RenderWorkflowNudgePrompt(err.Error(), instructions, goalText, goalReminder)
	if renderErr != nil {
		return false, renderErr
	}
	return false, e.steer(stepID, steering.ModelFeedback[*outputReducer](content))
}

func (e *Engine) currentWorkflowCompletionInstructions(ctx context.Context) (string, error) {
	execution, active := e.currentNodeExecutionConfig()
	if !active {
		return "", nil
	}
	mode, err := e.workflowCompletionMode(ctx)
	if err != nil {
		return "", err
	}
	return workflowCompletionInstructionsFragment(mode, execution.Instructions.WorkflowID, execution.Contract)
}

func (s *defaultStepExecutor) prepareModelTurn(ctx context.Context, stepID string, preview ...llm.ResponseItem) error {
	e := s.engine
	handoffRequestPending := e.compaction.RequestSnapshot() != nil
	if !handoffRequestPending {
		if err := e.materializePendingExecutionTargetReminders(stepID); err != nil {
			return err
		}
	}
	handoffCompacted, err := e.applyPendingHandoffIfNeeded(ctx, stepID)
	if err != nil {
		return err
	}
	if err := e.requireAskQuestionWhenGoalActive(); err != nil {
		return err
	}
	if handoffCompacted {
		if err := e.materializePendingExecutionTargetReminders(stepID); err != nil {
			return err
		}
		return e.maybeAppendCompactionReminder(stepID)
	}
	if handoffRequestPending {
		if err := e.materializePendingExecutionTargetReminders(stepID); err != nil {
			return err
		}
	}
	if err := e.autoCompactIfNeeded(ctx, stepID, preview...); err != nil {
		return err
	}
	if err := e.materializePendingExecutionTargetReminders(stepID); err != nil {
		return err
	}
	return e.maybeAppendCompactionReminder(stepID)
}

func committedAssistantMessageFinalizesStreaming(msg llm.Message, visible []ChatEntry) bool {
	if msg.Role != llm.RoleAssistant || isBlankFinalAnswer(msg) {
		return false
	}
	for _, entry := range visible {
		if strings.TrimSpace(entry.Role) == "assistant" && strings.TrimSpace(entry.Text) != "" {
			return true
		}
	}
	return false
}

func sameVisibleAssistantMessage(a, b llm.Message) bool {
	aEntries := VisibleChatEntriesFromMessage(a)
	bEntries := VisibleChatEntriesFromMessage(b)
	if len(aEntries) != len(bEntries) {
		return false
	}
	for idx := range aEntries {
		if !sameVisibleChatEntryContent(aEntries[idx], bEntries[idx]) {
			return false
		}
	}
	return true
}

func sameVisibleChatEntryContent(a, b ChatEntry) bool {
	return a.Visibility == b.Visibility &&
		a.Role == b.Role &&
		a.Text == b.Text &&
		a.CondensedText == b.CondensedText &&
		a.Phase == b.Phase &&
		a.ToolCallID == b.ToolCallID
}
