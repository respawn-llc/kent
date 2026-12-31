package runtime

import (
	"context"
	"errors"
	"fmt"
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
	next                    completedResponseNext
	phaseTurn               phaseProtocolTurn
	assistant               llm.Message
	assistantProvenance     *TranscriptCommittedRowProvenance
	assistantEventPublished bool
	acceptedCalls           acceptedResponseCalls
	silentFinalAnswer       bool
	executedToolCall        bool
	patchEditsApplied       bool
	preflightRejection      *completedResponsePreflightRejection
}

type completedResponsePreflightRejection struct {
	cause error
}

type acceptedResponseCalls struct {
	local   []executorToolCall
	hosted  []hostedToolExecution
	ordered []llm.ToolCall
}

func (e *Engine) planAcceptedResponseCalls(
	local []llm.ToolCall,
	hosted []hostedToolExecution,
	outputItems []llm.ResponseItem,
	native *llm.NativeResponse,
) (acceptedResponseCalls, *completedResponsePreflightRejection, error) {
	if err := workflowPreflightError(e.currentNodeExecutionActive(), local, hosted); err != nil {
		return acceptedResponseCalls{}, &completedResponsePreflightRejection{cause: err}, nil
	}
	prepared, err := prepareExecutorToolCalls(e, local, native)
	if err != nil {
		return acceptedResponseCalls{}, nil, err
	}
	calls, err := orderAcceptedCalls(prepared, hosted, outputItems)
	return calls, nil, err
}

func (c acceptedResponseCalls) hasCalls() bool {
	return len(c.ordered) > 0
}

func orderAcceptedCalls(local []executorToolCall, hosted []hostedToolExecution, items []llm.ResponseItem) (acceptedResponseCalls, error) {
	calls := acceptedResponseCalls{local: local, hosted: hosted}
	calls.ordered = make([]llm.ToolCall, 0, len(local)+len(hosted))
	for _, execution := range local {
		calls.ordered = append(calls.ordered, execution.call)
	}
	for _, execution := range hosted {
		calls.ordered = append(calls.ordered, execution.Call)
	}
	byID := make(map[runtimeids.ToolCallID]*llm.ToolCall, len(calls.ordered))
	for i := range calls.ordered {
		call := &calls.ordered[i]
		if err := call.ID.Validate(); err != nil {
			return acceptedResponseCalls{}, fmt.Errorf("accepted tool call ID: %w", err)
		}
		if _, exists := byID[call.ID]; exists {
			return acceptedResponseCalls{}, fmt.Errorf("accepted tool call ID %q is duplicated", call.ID)
		}
		byID[call.ID] = call
	}
	if len(hosted) == 0 || len(local) == 0 {
		return calls, nil
	}

	byPosition := make([]*llm.ToolCall, len(items))
	for i := range hosted {
		position, call := hosted[i].outputPosition, &hosted[i].Call
		if position < 0 || position >= len(items) || byPosition[position] != nil {
			return acceptedResponseCalls{}, fmt.Errorf("hosted tool call %q has invalid or duplicate output position %d", call.ID, position)
		}
		byPosition[position] = call
		delete(byID, call.ID)
	}
	matched := make(map[runtimeids.ToolCallID]int, len(local))
	for index, item := range items {
		if item.Type != llm.ResponseItemTypeFunctionCall && item.Type != llm.ResponseItemTypeCustomToolCall {
			continue
		}
		for _, candidate := range []*string{item.ID, item.CallID} {
			id, ok := textutil.OptionalTrimmed(candidate)
			call := byID[runtimeids.ToolCallID(id)]
			if !ok || call == nil || byPosition[index] == call {
				continue
			}
			if previous := byPosition[index]; previous != nil {
				return acceptedResponseCalls{}, fmt.Errorf("accepted tool calls %q and %q share canonical output position %d", previous.ID, call.ID, index)
			}
			byPosition[index] = call
			matched[call.ID]++
		}
	}
	for _, execution := range local {
		if count := matched[execution.call.ID]; count != 1 {
			return acceptedResponseCalls{}, fmt.Errorf("mixed accepted local tool call %q has %d canonical output positions, want 1", execution.call.ID, count)
		}
	}
	calls.ordered = make([]llm.ToolCall, 0, len(calls.ordered))
	for _, call := range byPosition {
		if call != nil {
			calls.ordered = append(calls.ordered, *call)
		}
	}
	return calls, nil
}

func (s *defaultStepExecutor) RunStepLoopWithOptions(ctx context.Context, stepID string, options stepLoopOptions) (result stepLoopResult, runErr error) {
	e := s.engine
	defer func() {
		runErr = errors.Join(runErr, e.messageFlow.FinalizeShellOutcomes(stepID))
	}()
	executedToolCall := false
	var input turnInputState
	patchEditsApplied := false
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
				request, err := s.buildActiveTurnRequestAtBoundary(ctx, stepID, options, &input)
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

		prepared, err := s.prepareCompletedResponse(ctx, stepID, resp)
		if err != nil {
			return stepLoopResult{}, err
		}
		if prepared.executedToolCall {
			executedToolCall = true
		}
		patchEditsApplied = patchEditsApplied || prepared.patchEditsApplied
		if prepared.next != completedResponseNextAccepted {
			if err := e.steer(stepID, steering.DiscardCompletedResponse[*outputReducer]()); err != nil {
				return stepLoopResult{}, err
			}
		}
		assistantPhase, _ := textutil.OptionalValue(prepared.assistant.Phase)
		if prepared.next != completedResponseNextAccepted || (prepared.assistant.NativeResponse == nil &&
			transcript.ClassifyAssistantPhase(string(assistantPhase)) != transcript.AssistantPhaseFinal) {
			if err := s.resolveReasoningDisposition(stepID, prepared.next, resp.Reasoning); err != nil {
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
		case completedResponseNextAccepted, completedResponseNextFinalAnswerToolsTerminal:
			input.mismatchWarningCommitted, err = e.commitAcceptedResponseCandidate(stepID, candidate, input.mismatchWarningCommitted)
			if err != nil {
				return stepLoopResult{}, err
			}
			if prepared.next == completedResponseNextFinalAnswerToolsTerminal {
				e.submitSessionNaming(resp)
				e.cascadeCompleteActiveGoalOnWorkflowCompletion(stepID)
				return stepLoopResult{FinalAnswer: textutil.Value(prepared.assistant), ExecutedToolCall: true}, nil
			}
		default:
			return stepLoopResult{}, errors.New("completed response preparation produced an invalid next action")
		}

		assistantMsg := prepared.assistant
		assistantProvenance := cloneTranscriptCommittedRowProvenance(prepared.assistantProvenance)
		assistantEventEmitted := prepared.assistantEventPublished
		silentFinalAnswer := prepared.silentFinalAnswer
		effect, decision, err := s.applyCompletedResponse(ctx, stepID, resp, prepared, assistantProvenance, &patchEditsApplied)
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
			answer := input.answerBeforeReminder
			if answer == nil && !silentFinalAnswer && decision != headlessFinishSilentRetry {
				answer = textutil.Value(assistantMsg)
				if !assistantEventEmitted {
					if err := e.steer(stepID, steerCommittedAssistantMessageIntent(assistantMsg, assistantProvenance)); err != nil {
						return stepLoopResult{}, err
					}
				}
				frequency, client := e.reviewerTurnConfigSnapshot()
				if e.shouldRunReviewerTurn(frequency, client, patchEditsApplied) {
					if err := e.startReviewer(ctx, stepID, client); err != nil {
						e.surfaceRunErrorForStep(stepID, err)
					}
				}
			}
			if followed, err := e.announceResources(stepID, true); err != nil {
				return stepLoopResult{}, err
			} else if followed {
				input.answerBeforeReminder = answer
				continue
			}
			return stepLoopResult{FinalAnswer: answer, SilentFinal: answer == nil, ExecutedToolCall: executedToolCall}, nil
		}

		if silentFinalAnswer {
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

type completedResponseEffect uint8

const (
	responseContinue completedResponseEffect = iota
	responseDrainAndContinue
	responseEndTurn
	responseWorkflowFinished
	responseWorkflowFinal
)

func (s *defaultStepExecutor) applyCompletedResponse(
	ctx context.Context, stepID string, resp llm.Response, prepared preparedCompletedResponse,
	provenance *TranscriptCommittedRowProvenance, patchEditsApplied *bool,
) (completedResponseEffect, headlessFinishDecision, error) {
	e := s.engine
	phase, assistant, calls := prepared.phaseTurn, prepared.assistant, prepared.acceptedCalls
	ordinary := !e.goalActive() && !e.currentNodeExecutionActive()
	ordinaryTurnEnded := ordinary && resp.EndTurn != nil && *resp.EndTurn
	toolContinuation := calls.hasCalls() && (ordinaryTurnEnded && len(calls.local) > 0 ||
		!ordinaryTurnEnded && (assistant.NativeResponse == nil || !responseCompletesAfterTools(assistant, phase, calls)))

	resolve := func(effect completedResponseEffect) (completedResponseEffect, headlessFinishDecision, error) {
		silent := prepared.silentFinalAnswer || !e.currentNodeExecutionActive() && isBlankFinalAnswer(assistant)
		decision, err := e.stepLifecycle.resolveResponse(stepID, assistant, provenance, effect == responseEndTurn, silent)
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
	effect, err := s.executeCompletedResponse(ctx, stepID, resp, prepared, patchEditsApplied, ordinaryTurnEnded, toolContinuation)
	if err != nil || toolContinuation {
		return effect, headlessFinishUndecided, err
	}
	return resolve(effect)
}

func (s *defaultStepExecutor) executeCompletedResponse(
	ctx context.Context, stepID string, resp llm.Response, prepared preparedCompletedResponse,
	patchEditsApplied *bool, ordinaryTurnEnded, toolContinuation bool,
) (completedResponseEffect, error) {
	e := s.engine
	phase, assistant, calls := prepared.phaseTurn, prepared.assistant, prepared.acceptedCalls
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

type turnInputState struct {
	mismatchWarningCommitted bool
	answerBeforeReminder     *llm.Message
}

func (s *defaultStepExecutor) buildActiveTurnRequestAtBoundary(
	ctx context.Context,
	stepID string,
	options stepLoopOptions,
	input *turnInputState,
) (llm.Request, error) {
	for {
		if err := ctx.Err(); err != nil {
			return llm.Request{}, err
		}
		claim, err := s.engine.messageFlow.ProcessPendingShellActions(ctx, stepID, options.QueuedInput)
		if err != nil {
			return llm.Request{}, err
		}
		request, rebuild, err := s.prepareActiveTurnRequest(ctx, stepID, options, input, claim)
		if err != nil || !rebuild {
			return request, err
		}
		if err := s.engine.stepLifecycle.BeginAgentStepBoundary(ctx); err != nil {
			return llm.Request{}, err
		}
	}
}

func (s *defaultStepExecutor) prepareActiveTurnRequest(ctx context.Context, stepID string, options stepLoopOptions, input *turnInputState, claim *queuedUserMessageClaim) (llm.Request, bool, error) {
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
	assembly, err := s.engine.assembleRequest(ctx, prepared.items, true)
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
		*input = turnInputState{}
	}
	return request, false, err
}

func (s *defaultStepExecutor) prepareCompletedResponse(ctx context.Context, stepID string, resp llm.Response) (preparedCompletedResponse, error) {
	e := s.engine
	if e.WorkflowCompleted() {
		return preparedCompletedResponse{
			next:      completedResponseNextExternalWorkflowTerminal,
			assistant: resp.Assistant,
		}, nil
	}

	shape, err := e.lockedRequestShape()
	if err != nil {
		return preparedCompletedResponse{}, err
	}
	hostedToolExecutions := hostedToolExecutionsFromOutputItems(resp.OutputItems, tools.DefinitionsFor(shape.EnabledTools))
	phaseTurn, err := e.applyPhaseProtocol(ctx, resp)
	if err != nil {
		return preparedCompletedResponse{}, err
	}
	assistantMsg := phaseTurn.Assistant
	acceptedCalls, rejection, err := e.planAcceptedResponseCalls(
		resp.ToolCalls,
		hostedToolExecutions,
		resp.OutputItems,
		assistantMsg.NativeResponse,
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
			len(acceptedCalls.local)+len(acceptedCalls.hosted),
		)
	}

	if rejection != nil {
		return preparedCompletedResponse{
			next:               completedResponseNextWorkflowPreflightRejected,
			phaseTurn:          phaseTurn,
			assistant:          assistantMsg,
			silentFinalAnswer:  silentFinalAnswer,
			executedToolCall:   executedToolCall,
			preflightRejection: rejection,
		}, nil
	}
	assistantMsg.ToolCalls = acceptedCalls.ordered

	// Without a phase protocol, an answer with only completed hosted work is
	// already final. Hosted observations do not require a model continuation.
	patchEditsApplied := false
	if assistantMsg.NativeResponse == nil && responseCompletesAfterTools(assistantMsg, phaseTurn, acceptedCalls) {
		applied, terminal, err := s.materializeFinalAnswerToolCalls(ctx, stepID, acceptedCalls)
		if err != nil {
			return preparedCompletedResponse{}, err
		}
		patchEditsApplied = applied
		if terminal {
			return preparedCompletedResponse{
				next:              completedResponseNextFinalAnswerToolsTerminal,
				phaseTurn:         phaseTurn,
				assistant:         assistantMsg,
				silentFinalAnswer: silentFinalAnswer,
				executedToolCall:  true,
				patchEditsApplied: patchEditsApplied,
			}, nil
		}
		assistantMsg.ToolCalls = nil
		acceptedCalls = acceptedResponseCalls{}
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
		e.markAgentStepBoundary(stepID)
	}
	return preparedCompletedResponse{
		next:                    completedResponseNextAccepted,
		assistantEventPublished: assistantCommitResult.assistantEventPublished,
		phaseTurn:               phaseTurn,
		assistant:               assistantMsg,
		assistantProvenance:     cloneTranscriptCommittedRowProvenance(assistantProvenance),
		acceptedCalls:           acceptedCalls,
		silentFinalAnswer:       silentFinalAnswer,
		executedToolCall:        executedToolCall,
		patchEditsApplied:       patchEditsApplied,
	}, nil
}

func responseCompletesAfterTools(assistant llm.Message, phase phaseProtocolTurn, calls acceptedResponseCalls) bool {
	return (messagePhaseIs(assistant, llm.MessagePhaseFinal) ||
		(!phase.EnforcePhaseProtocol && phase.EffectivePhase.IsAbsent() && len(calls.local) == 0)) &&
		assistant.Content != nil && strings.TrimSpace(*assistant.Content) != "" && calls.hasCalls()
}

func (s *defaultStepExecutor) materializeFinalAnswerToolCalls(ctx context.Context, stepID string, calls acceptedResponseCalls) (bool, bool, error) {
	e := s.engine
	toolCallMessage := finalAnswerToolCalls(calls.ordered)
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
	if !s.engine.WorkflowCompleted() {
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
	mode, err := e.workflowCompletionMode(&execution.PromptContract)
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
		record, recordErr := e.recordWorkflowProtocolViolation(ctx, content)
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
	if _, completeErr := e.completeWorkflowCurrentNode(ctx, stepID, parsed); completeErr != nil {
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
	e.cascadeCompleteActiveGoalOnWorkflowCompletion(stepID)
	return true, true, nil
}

func (s *defaultStepExecutor) appendWorkflowInvalidCompletionNudge(ctx context.Context, stepID string, err error) (bool, error) {
	e := s.engine
	record, recordErr := e.recordWorkflowProtocolViolation(ctx, err.Error())
	if recordErr != nil {
		return false, recordErr
	}
	if record.Interrupted {
		return true, nil
	}
	instructions, instructionsErr := e.currentWorkflowCompletionInstructions()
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

func (e *Engine) currentWorkflowCompletionInstructions() (string, error) {
	execution, active := e.currentNodeExecutionConfig()
	if !active {
		return "", nil
	}
	mode, err := e.workflowCompletionMode(&execution.PromptContract)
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
	handoffCompacted, err := e.applyPendingHandoffIfNeeded(ctx, stepID, preview...)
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
