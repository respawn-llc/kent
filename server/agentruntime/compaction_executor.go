package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/server/llm"
	"core/server/tools"
	"core/shared/modelcontract"
	"core/shared/rpcwire"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

var (
	// errLocalCompactionAttemptedToolCalls is returned when the local compaction summary model emits tool calls.
	errLocalCompactionAttemptedToolCalls = errors.New("local compaction summary attempted tool calls")
	// errLocalCompactionToolCallEmptyID is returned when a local compaction retry tool call lacks an id.
	errLocalCompactionToolCallEmptyID = errors.New("local compaction summary attempted tool call with empty id")
)

func (e *Engine) compactRemote(ctx context.Context, stepID string, input []llm.ResponseItem, instructions string, dispatchFactory dispatchRequestFactory, retryPolicy modelRequestRetryPolicy) (compactionResult, []llm.ResponseItem, error) {
	resp, sentInput, repairStats, err := e.compactWithContextRepairRetry(ctx, stepID, input, instructions, dispatchFactory, retryPolicy)
	if err != nil {
		return compactionResult{overflowRepair: repairStats}, sentInput, err
	}

	return compactionResult{
		engine:         "remote",
		items:          llm.CloneResponseItems(resp.OutputItems),
		windowTokens:   resp.Usage.WindowTokens,
		overflowRepair: repairStats,
	}, nil, nil
}

func compactionConversationWithPromptItems(items []llm.ResponseItem, instructions string) []llm.ResponseItem {
	conversation := llm.CloneResponseItems(items)
	prompt := strings.TrimSpace(instructions)
	if prompt == "" {
		return conversation
	}
	return append(conversation, llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleDeveloper, Content: textutil.Value(prompt)}})...)
}

func (e *Engine) compactWithContextRepairRetry(
	ctx context.Context,
	stepID string,
	input []llm.ResponseItem,
	instructions string,
	dispatchFactory dispatchRequestFactory,
	retryPolicy modelRequestRetryPolicy,
) (llm.CompactionResponse, []llm.ResponseItem, compactionOverflowRepairStats, error) {
	currentInput := llm.CloneResponseItems(input)
	repairStats := compactionOverflowRepairStats{}
	contextWindowTokens := e.compactionPlannerState().contextWindowTokens(e.compactionPlanningSnapshot())
	dispatch := func(items []llm.ResponseItem) (llm.CompactionResponse, error) {
		return withConnectionFallback(ctx,
			func(ctx context.Context, selection ConnectionSelectionRequest) (*connectionBundle, error) {
				return e.selectConnection(ctx, stepID, selection)
			},
			func(connection *connectionBundle) (llm.CompactionResponse, error) {
				if !connection.client.supportsCompaction() {
					return llm.CompactionResponse{}, errors.New("llm client does not support remote compaction")
				}
				req, err := e.compactionRequest(ctx, items, instructions)
				if err != nil {
					return llm.CompactionResponse{}, err
				}
				req, err = dispatchFactory.compaction(req)
				if err != nil {
					return llm.CompactionResponse{}, err
				}
				return e.compactWithRetry(ctx, stepID, connection.client, req, retryPolicy)
			})
	}

	// send issues one compaction request. canRepair is set only for the first,
	// uncollapsed send: a missing-tool-output HTTP 400 there is repaired in place
	// by appending synthetic outputs and retrying with the re-snapshotted
	// transcript. Overflow collapse preserves output items, so a missing-output
	// 400 after a collapse is an invariant violation and panics; any other 400
	// (including context overflow) falls through to the overflow loop unchanged.
	send := func(items []llm.ResponseItem, canRepair bool) (llm.CompactionResponse, []llm.ResponseItem, error) {
		resp, err := dispatch(items)
		if !isMissingToolOutputProviderError(err, items) {
			return resp, items, err
		}
		if !canRepair {
			panic(missingToolOutputAfterCollapseInvariant)
		}
		repaired, repairErr := e.repairMissingToolOutputsByAppending(
			textutil.OptionalTrimmedString(stepID),
			missingToolOutputRepairLiveProvider400,
		)
		if repairErr != nil {
			return resp, items, errors.Join(err, repairErr)
		}
		if repaired == 0 {
			return resp, items, err
		}
		repairedItems := llm.CloneResponseItems(e.transcriptRuntimeState().SnapshotItems())
		resp, err = dispatch(repairedItems)
		return resp, repairedItems, err
	}

	for attempt := 0; attempt <= len(compactionOverflowRepairTargetPercents); attempt++ {
		resp, sentInput, err := send(currentInput, attempt == 0)
		currentInput = sentInput
		if err == nil {
			return resp, currentInput, repairStats, nil
		}
		if !llm.IsContextLengthOverflowError(err) || attempt == len(compactionOverflowRepairTargetPercents) {
			return llm.CompactionResponse{}, currentInput, repairStats, err
		}

		targetSavedTokens := compactionOverflowRepairTargetTokens(contextWindowTokens, attempt+1)
		nextInput, repaired := collapseCompactionOverflowToolPayloadsAfterSavings(e.connectionSnapshot().estimator, currentInput, targetSavedTokens, repairStats.EstimatedSavedTokens)
		if !repaired.Collapsed() {
			// Only known tool payloads are safe to collapse here. Ordinary
			// conversation history must not be trimmed or request-shaped at
			// compaction time, so fail instead of retrying the same payload.
			return llm.CompactionResponse{}, currentInput, repairStats, err
		}
		currentInput = nextInput
		repairStats = repairStats.Add(repaired)
	}

	return llm.CompactionResponse{}, nil, repairStats, errors.New("compaction context repair retry exhausted")
}

func (e *Engine) compactWithRetry(ctx context.Context, stepID string, client *observedModelClient, request llm.CompactionRequest, retryPolicy modelRequestRetryPolicy) (llm.CompactionResponse, error) {
	observed, err := e.prepareCacheObservedRequest(
		ctx,
		stepID,
		client,
		request,
		modelcontract.ProviderOperationPurposeCompaction,
		cacheResponseObservationExactStep,
	)
	if err != nil {
		return llm.CompactionResponse{}, err
	}

	delays := retryPolicy.delays(compactionRetryDelays)
	var lastErr error
	ordinaryRetries := 0
	var overloadPolicy *llm.OverloadRetryPolicy
	if retryPolicy.overloadRetriesAllowed() {
		overloadPolicy = &llm.OverloadRetryPolicy{}
	}
	overloadNoticeEmitted := false
	publishedProviderDiagnostics := make(map[llm.CodexTurnStateDiagnosticCategory]struct{}, 2)
	for {
		if overloadPolicy != nil && !overloadPolicy.CanDispatch(time.Now()) {
			break
		}
		resp, err := client.compactObserved(ctx, observed, func() {
			e.publishProviderTurnStateDiagnostics(stepID, observed.request.CodexDispatch, publishedProviderDiagnostics)
		})
		if err != nil && ctx.Err() != nil {
			return llm.CompactionResponse{}, ctx.Err()
		}
		if err == nil {
			if ctx.Err() == nil {
				e.recordAgentActivity(stepID, e.transcriptRuntimeState().now())
			}
			return resp, nil
		}
		var observationErr *cacheObservationDispatchError
		if errors.As(err, &observationErr) {
			return llm.CompactionResponse{}, err
		}
		if llm.IsNonRetriableModelError(err) || llm.IsContextLengthOverflowError(err) {
			return llm.CompactionResponse{}, err
		}
		lastErr = err
		if retryPolicy == modelRequestSingleAttempt {
			return llm.CompactionResponse{}, err
		}
		if overloadPolicy != nil {
			if delay, decision := overloadPolicy.Next(err, time.Now()); decision != llm.OverloadRetryNotApplicable {
				if decision == llm.OverloadRetryStop {
					break
				}
				if !overloadNoticeEmitted {
					if err := e.persistProviderOverloadNotice(stepID); err != nil {
						return llm.CompactionResponse{}, err
					}
					overloadNoticeEmitted = true
				}
				if err := rpcwire.WaitForRetry(ctx, delay); err != nil {
					return llm.CompactionResponse{}, err
				}
				continue
			}
		}
		if ordinaryRetries >= len(delays) {
			break
		}
		if err := rpcwire.WaitForRetry(ctx, delays[ordinaryRetries]); err != nil {
			return llm.CompactionResponse{}, err
		}
		ordinaryRetries++
	}
	return llm.CompactionResponse{}, fmt.Errorf("compaction request failed after retries: %w", lastErr)
}

func (e *Engine) compactionRequest(ctx context.Context, input []llm.ResponseItem, instructions string) (llm.CompactionRequest, error) {
	request, err := e.compactionRequestFromItems(ctx, input)
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	request.Items = compactionConversationWithPromptItems(request.Items, instructions)
	return request, nil
}

func (e *Engine) compactionRequestFromItems(ctx context.Context, items []llm.ResponseItem) (llm.CompactionRequest, error) {
	locked, err := e.ensureLocked()
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	caps, err := e.providerCapabilities(ctx)
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	thinking, err := prepareNativeThinkingBaseline(llm.ProviderThinkingEffort(locked.Model, e.ThinkingLevel()), e.store.Meta().OriginalThinkingEffort, llm.SupportsNativeThinkingUpdates(locked.Model, caps))
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	systemPrompt, err := e.systemPromptWithoutBackfill(locked)
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	workflowMode, err := e.workflowCompletionMode(ctx)
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	requestTools, err := e.requestTools(ctx, workflowMode)
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	nativeWebSearch, err := e.enableNativeWebSearch(ctx)
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	req, err := llm.RequestFromLockedContract(locked, systemPrompt, items, requestTools, llm.ToolControls{
		ChoiceMode:            llm.ToolChoiceModeAutomatic,
		EnableNativeWebSearch: nativeWebSearch,
	})
	if err != nil {
		return llm.CompactionRequest{}, err
	}
	req.ReasoningEffort = thinking.effort
	req.FastMode = e.FastModeEnabled()
	if e.supportsPromptCacheKey(ctx) {
		req.PromptCacheKey = e.conversationPromptCacheKey(e.SessionID())
		req.PromptCacheScope = transcript.CacheWarningScopeConversation
	}
	return req, nil
}

func (e *Engine) compactLocal(ctx context.Context, stepID string, input []llm.ResponseItem, instructions string, dispatchFactory dispatchRequestFactory, retryPolicy modelRequestRetryPolicy) (compactionResult, error) {
	summary, repairStats, toolCallRejectionCount, err := e.localCompactionSummaryWithRepair(
		ctx,
		stepID,
		input,
		instructions,
		dispatchFactory,
		retryPolicy,
	)
	if err != nil {
		return compactionResult{localToolCallRejectionCount: toolCallRejectionCount}, err
	}
	replacement := llm.ItemsFromMessages([]llm.Message{{
		Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value(strings.TrimSpace(summary)),
	}})

	return compactionResult{
		engine:                      "local",
		items:                       replacement,
		windowTokens:                e.compactionPlannerState().contextWindowTokens(e.compactionPlanningSnapshot()),
		overflowRepair:              repairStats,
		localToolCallRejectionCount: toolCallRejectionCount,
	}, nil
}

func (e *Engine) localCompactionSummary(ctx context.Context, input []llm.ResponseItem, instructions string) (string, error) {
	run := e.ActiveRun()
	if run == nil {
		return "", fmt.Errorf("%w: active Step identity is required for local compaction", llm.ErrInvalidRequest)
	}
	factory, err := e.localCompactionDispatchRequestFactory(run.StepID)
	if err != nil {
		return "", err
	}
	summary, _, _, err := e.localCompactionSummaryWithRepair(ctx, run.StepID, input, instructions, factory, modelRequestRetriesAllowed)
	return summary, err
}

func (e *Engine) localCompactionSummaryWithRepair(ctx context.Context, stepID string, input []llm.ResponseItem, instructions string, dispatchFactory dispatchRequestFactory, retryPolicy modelRequestRetryPolicy) (string, compactionOverflowRepairStats, int, error) {
	window := llm.CloneResponseItems(input)
	repairStats := compactionOverflowRepairStats{}
	toolCallRejectionCount := 0
	contextWindowTokens := e.compactionPlannerState().contextWindowTokens(e.compactionPlanningSnapshot())
	// summarize mirrors the remote send closure: it repairs a missing-tool-output
	// HTTP 400 (append + re-snapshot + retry) only on the first, uncollapsed
	// window. After a collapse, output items are preserved, so a missing-output
	// 400 is an invariant violation and panics; other 400s fall through.
	summarize := func(w []llm.ResponseItem, canRepair bool) (string, []llm.ResponseItem, int, error) {
		summary, rejectedToolCalls, err := e.localCompactionSummaryFromWindow(ctx, stepID, w, instructions, dispatchFactory, retryPolicy)
		if !isMissingToolOutputProviderError(err, w) {
			return summary, w, rejectedToolCalls, err
		}
		if !canRepair {
			panic(missingToolOutputAfterCollapseInvariant)
		}
		repaired, repairErr := e.repairMissingToolOutputsByAppending(
			textutil.OptionalTrimmedString(stepID),
			missingToolOutputRepairLiveProvider400,
		)
		if repairErr != nil {
			return "", w, rejectedToolCalls, errors.Join(err, repairErr)
		}
		if repaired == 0 {
			return summary, w, rejectedToolCalls, err
		}
		repairedWindow := e.transcriptRuntimeState().SnapshotItems()
		repairedSummary, repairedRejectedToolCalls, repairedErr := e.localCompactionSummaryFromWindow(ctx, stepID, repairedWindow, instructions, dispatchFactory, retryPolicy)
		return repairedSummary, repairedWindow, rejectedToolCalls + repairedRejectedToolCalls, repairedErr
	}

	for repairAttempt := 0; repairAttempt <= len(compactionOverflowRepairTargetPercents); repairAttempt++ {
		summary, sentWindow, rejectedToolCalls, err := summarize(window, repairAttempt == 0)
		toolCallRejectionCount += rejectedToolCalls
		window = sentWindow
		if err == nil {
			return summary, repairStats, toolCallRejectionCount, nil
		}
		if !llm.IsContextLengthOverflowError(err) || repairAttempt == len(compactionOverflowRepairTargetPercents) {
			return "", repairStats, toolCallRejectionCount, err
		}
		targetSavedTokens := compactionOverflowRepairTargetTokens(contextWindowTokens, repairAttempt+1)
		nextWindow, repaired := collapseCompactionOverflowToolPayloadsAfterSavings(e.connectionSnapshot().estimator, window, targetSavedTokens, repairStats.EstimatedSavedTokens)
		if !repaired.Collapsed() {
			// Only known tool payloads are safe to collapse here. Ordinary
			// conversation history must not be trimmed or request-shaped at
			// compaction time, so fail instead of retrying the same payload.
			return "", repairStats, toolCallRejectionCount, err
		}
		window = nextWindow
		repairStats = repairStats.Add(repaired)
	}
	return "", repairStats, toolCallRejectionCount, errors.New("local compaction context repair retry exhausted")
}

func (e *Engine) localCompactionSummaryFromWindow(ctx context.Context, stepID string, window []llm.ResponseItem, instructions string, dispatchFactory dispatchRequestFactory, retryPolicy modelRequestRetryPolicy) (string, int, error) {
	items := compactionConversationWithPromptItems(window, instructions)
	toolCallRejectionCount := 0
	for attempt := 0; ; attempt++ {
		resp, err := withConnectionFallback(ctx,
			func(ctx context.Context, selection ConnectionSelectionRequest) (*connectionBundle, error) {
				return e.selectConnection(ctx, stepID, selection)
			},
			func(connection *connectionBundle) (llm.Response, error) {
				req, err := e.compactionRequestFromItems(ctx, items)
				if err != nil {
					return llm.Response{}, err
				}
				req, err = dispatchFactory.generation(req)
				if err != nil {
					return llm.Response{}, err
				}
				observed, err := e.prepareCacheObservedRequest(ctx, stepID, connection.client, req,
					modelcontract.ProviderOperationPurposeCompaction, cacheResponseObservationExactStep)
				if err != nil {
					return llm.Response{}, err
				}
				return e.generateObservedWithRetry(ctx, stepID, connection.client, observed, retryPolicy, llm.StreamCallbacks{}, nil)
			})
		if err != nil {
			return "", toolCallRejectionCount, err
		}
		if len(resp.ToolCalls) > 0 {
			toolCallRejectionCount++
			if attempt >= localCompactionToolCallRetries {
				return "", toolCallRejectionCount, errLocalCompactionAttemptedToolCalls
			}
			retryItems, err := localCompactionToolCallRetryItems(resp)
			if err != nil {
				return "", toolCallRejectionCount, err
			}
			items = append(items, retryItems...)
			continue
		}
		if resp.Assistant.Content == nil {
			return "", toolCallRejectionCount, errors.New("local compaction summary was empty")
		}
		summary := strings.TrimSpace(*resp.Assistant.Content)
		if summary == "" {
			return "", toolCallRejectionCount, errors.New("local compaction summary was empty")
		}
		return summary, toolCallRejectionCount, nil
	}
}

func localCompactionToolCallRetryItems(resp llm.Response) ([]llm.ResponseItem, error) {
	if len(resp.ToolCalls) == 0 {
		return nil, nil
	}
	calls := make([]llm.ToolCall, 0, len(resp.ToolCalls))
	for _, call := range resp.ToolCalls {
		if call.ID == "" {
			return nil, errLocalCompactionToolCallEmptyID
		}
		calls = append(calls, call)
	}
	items := llm.ItemsFromMessages([]llm.Message{{
		Role:      llm.RoleAssistant,
		Content:   textutil.Pointer(resp.Assistant.Content),
		ToolCalls: calls,
	}})
	for _, call := range calls {
		result := toolErrorResult(tools.Call{ID: call.ID, Name: toolspec.ID(call.Name)}, localCompactionToolsDisabledMessage)
		items = append(items, llm.ResponseItem{
			Type:   llm.ToolOutputItemType(call.Custom),
			CallID: textutil.OptionalTrimmedString(string(call.ID)),
			Name:   textutil.OptionalExactString(call.Name),
			Output: result.Output,
		})
	}
	return llm.PrepareResponsesInputItems(items), nil
}

func isCompactionBoundaryItem(item llm.ResponseItem) bool {
	if item.Type == llm.ResponseItemTypeCompaction {
		return true
	}
	return item.Type == llm.ResponseItemTypeMessage &&
		item.MessageType != nil &&
		*item.MessageType == llm.MessageTypeCompactionSummary
}
