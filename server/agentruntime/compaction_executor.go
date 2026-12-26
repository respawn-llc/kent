package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"core/server/llm"
	"core/server/tools"
	"core/shared/config"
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
	resp, sentInput, repairStats, err := compactWithContextRepair(e, stepID, input, func(items []llm.ResponseItem) (llm.CompactionResponse, error) {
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
				response, err := e.compactWithRetry(ctx, stepID, connection.client, req, retryPolicy)
				if err != nil {
					return response, err
				}
				switch config.ConnectionProtocol(connection.transportCapabilities.ProviderID) {
				case config.ConnectionGrokOAuthAPI, config.ConnectionGrokAPIKey:
					err = validateCompactionWebPReplacement(req.Items, response.OutputItems, e.transcriptRuntimeState().activeWebPArtifacts())
				}
				return response, err
			})
	})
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

// compactWithContextRepair returns the history before dispatch adds compaction instructions.
// Native compaction can hand that history to local compaction after a malformed checkpoint.
func compactWithContextRepair[T any](
	e *Engine,
	stepID string,
	input []llm.ResponseItem,
	dispatch func([]llm.ResponseItem) (T, error),
) (T, []llm.ResponseItem, compactionOverflowRepairStats, error) {
	var zero T
	currentInput := llm.CloneResponseItems(input)
	repairStats := compactionOverflowRepairStats{}
	contextWindowTokens := int(e.contextPolicy.ContextWindowTokens)
	for attempt := 0; ; attempt++ {
		resp, err := dispatch(currentInput)
		if isMissingToolOutputProviderError(err, currentInput) {
			// Overflow collapse preserves tool outputs. Only the initial
			// send can repair a missing output by appending to the transcript.
			if attempt != 0 {
				panic(missingToolOutputAfterCollapseInvariant)
			}
			repaired, repairErr := e.repairMissingToolOutputsByAppending(
				textutil.OptionalTrimmedString(stepID),
				missingToolOutputRepairLiveProvider400,
			)
			if repairErr != nil {
				err = errors.Join(err, repairErr)
			} else if repaired != 0 {
				currentInput = llm.CloneResponseItems(e.transcriptRuntimeState().SnapshotItems())
				// Try the appended outputs once before considering overflow repair.
				resp, err = dispatch(currentInput)
			}
		}
		if err == nil {
			return resp, currentInput, repairStats, nil
		}
		if !llm.IsContextLengthOverflowError(err) || attempt == len(compactionOverflowRepairTargetPercents) {
			return zero, currentInput, repairStats, err
		}

		targetSavedTokens := compactionOverflowRepairTargetTokens(contextWindowTokens, attempt+1)
		nextInput, repaired := collapseCompactionOverflowToolPayloadsAfterSavings(e.connectionSnapshot().estimator, currentInput, targetSavedTokens, repairStats.EstimatedSavedTokens)
		if !repaired.Collapsed() {
			// Only known tool payloads are safe to collapse here. Ordinary
			// conversation history must not be trimmed or request-shaped at
			// compaction time, so fail instead of retrying the same payload.
			return zero, currentInput, repairStats, err
		}
		currentInput = nextInput
		repairStats = repairStats.Add(repaired)
	}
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
	publishedProviderDiagnostics := make(map[llm.CodexTurnStateDiagnosticCategory]struct{}, 2)
	for i := 0; i <= len(delays); i++ {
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
		if i == len(delays) {
			if retryPolicy == modelRequestSingleAttempt {
				return llm.CompactionResponse{}, err
			}
			break
		}
		if err := rpcwire.WaitForRetry(ctx, delays[i]); err != nil {
			return llm.CompactionResponse{}, err
		}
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
	toolCallRejectionCount := 0
	summary, _, repairStats, err := compactWithContextRepair(e, stepID, input, func(items []llm.ResponseItem) (string, error) {
		summary, rejected, err := e.localCompactionSummaryFromWindow(ctx, stepID, items, instructions, dispatchFactory, retryPolicy)
		toolCallRejectionCount += rejected
		return summary, err
	})
	if err != nil {
		return compactionResult{localToolCallRejectionCount: toolCallRejectionCount}, err
	}
	replacement := llm.ItemsFromMessages([]llm.Message{{
		Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value(strings.TrimSpace(summary)),
	}})

	return compactionResult{
		engine:                      "local",
		items:                       replacement,
		windowTokens:                int(e.contextPolicy.ContextWindowTokens),
		overflowRepair:              repairStats,
		localToolCallRejectionCount: toolCallRejectionCount,
	}, nil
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
