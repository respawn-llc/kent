package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
)

func completeReviewerActivityError(e *Engine, stepID string) error {
	if err := e.completeReviewerActivity(stepID); err != nil {
		return fmt.Errorf("complete Reviewer activity: %w", err)
	}
	return nil
}

func (e *Engine) shouldRunReviewerTurn(frequency string, reviewerClient *observedModelClient, patchEditsApplied bool) bool {
	if e.liveRun.supervisorTriggered() || reviewerClient == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(frequency)) {
	case "all":
		return true
	case "edits":
		return patchEditsApplied
	case "off", "":
		return false
	default:
		return false
	}
}

func (e *Engine) prepareReviewerRequest(
	ctx context.Context,
	stepID string,
	reviewerClient *observedModelClient,
) (preparedReviewerRequest, error) {
	if reviewerClient == nil {
		return preparedReviewerRequest{}, errors.New("Reviewer client is required")
	}
	originStepID, err := runtimeids.ParseStepID(stepID)
	if err != nil {
		return preparedReviewerRequest{}, err
	}
	bundle := e.connectionSnapshot()
	if e.cfg.Reviewer.InheritsConnection && bundle.id != nil {
		reviewerClient, err = e.reviewerClientForConnection(bundle)
		if err != nil {
			return preparedReviewerRequest{}, err
		}
	} else {
		bundle = &connectionBundle{id: e.cfg.Reviewer.ConnectionID, client: reviewerClient}
	}
	req, err := e.buildReviewerDispatchRequest(ctx, stepID)
	if err != nil {
		return preparedReviewerRequest{}, fmt.Errorf("build Reviewer request: %w", err)
	}
	return preparedReviewerRequest{
		originStepID: originStepID,
		client:       reviewerClient,
		source:       req,
		connection:   bundle,
	}, nil
}

func (e *Engine) runReviewer(
	ctx context.Context,
	prepared preparedReviewerRequest,
) reviewerProviderResult {
	resp, err := e.dispatchReviewerRequest(ctx, prepared)
	if err != nil {
		return reviewerProviderResult{err: err}
	}
	if ctx.Err() == nil {
		e.recordAgentActivity(prepared.originStepID.String(), e.transcriptRuntimeState().now())
	}
	result := reviewerSuggestionsResult{}
	if resp.Assistant.Content != nil {
		result.Suggestions = parseReviewerSuggestionsObject(
			e.reviewerSuggestionsContract,
			*resp.Assistant.Content,
		)
	}
	return reviewerProviderResult{
		suggestions: result,
	}
}

func (e *Engine) reviewerClientForConnection(bundle *connectionBundle) (*observedModelClient, error) {
	return e.reviewerRuntimeState().clientForConnection(bundle, func() (llm.Client, error) {
		return e.cfg.Reviewer.ConnectionClientFactory(*bundle.id)
	})
}

func (e *Engine) dispatchReviewerRequest(ctx context.Context, prepared preparedReviewerRequest) (llm.Response, error) {
	var attempt reviewerAttempt
	return withConnectionFallback(ctx, func(ctx context.Context, request ConnectionSelectionRequest) (*connectionBundle, error) {
		selection, err := await(ctx, e, eiq.PrepareReviewer[runtimeReducer](reviewerPreparation{prepared, request}))
		attempt = selection.attempt
		return selection.bundle, err
	}, func(*connectionBundle) (llm.Response, error) {
		return generateWithRetryClient(ctx, attempt.client, attempt.request, modelRequestRetriesAllowed, llm.StreamCallbacks{}, nil, nil)
	})
}

type reviewerPreparation struct {
	prepared preparedReviewerRequest
	request  ConnectionSelectionRequest
}

type preparedReviewerConnection struct {
	bundle  *connectionBundle
	attempt reviewerAttempt
}

func (r runtimeReducer) PrepareReviewer(ctx context.Context, p reviewerPreparation) (preparedReviewerConnection, error) {
	e := r.engine
	prepared, request := p.prepared, p.request
	selection := preparedReviewerConnection{bundle: prepared.connection}
	var err error
	if e.cfg.Reviewer.InheritsConnection {
		selection.bundle, err = e.selectConnectionWithPreparation(ctx, prepared.originStepID.String(), request, func(bundle *connectionBundle) error {
			var err error
			selection.attempt, err = e.prepareReviewerAttempt(ctx, prepared, bundle)
			return err
		})
		return selection, err
	}
	if request.Reason != ConnectionRemoved && selection.bundle.id != nil && e.cfg.Reviewer.ResolveConnection != nil {
		request.Current = *selection.bundle.id
		replacement, err := e.cfg.Reviewer.ResolveConnection(ctx, request)
		if err != nil {
			return preparedReviewerConnection{}, err
		}
		if replacement != nil {
			return preparedReviewerConnection{}, errors.New("explicit Reviewer singleton unexpectedly selected a replacement")
		}
	}
	selection.attempt, err = e.prepareReviewerAttempt(ctx, prepared, selection.bundle)
	return selection, err
}

type reviewerAttempt struct {
	client  *observedModelClient
	request cacheObservedRequest
}

func (e *Engine) prepareReviewerAttempt(ctx context.Context, prepared preparedReviewerRequest, bundle *connectionBundle) (reviewerAttempt, error) {
	client := prepared.client
	var err error
	if e.cfg.Reviewer.InheritsConnection && bundle.id != nil {
		client, err = e.reviewerClientForConnection(bundle)
		if err != nil {
			return reviewerAttempt{}, err
		}
	}
	capabilities, err := client.capabilities(ctx)
	if err != nil {
		return reviewerAttempt{}, err
	}
	req := prepared.source
	req.FastMode = req.FastMode && capabilities.SupportsFastMode
	if !supportsPromptCacheKeyForClient(ctx, client) {
		req.PromptCacheKey = ""
		req.PromptCacheScope = ""
	}
	observed, err := e.prepareCacheObservedRequest(ctx, prepared.originStepID.String(), client, req, modelcontract.ProviderOperationPurposeReviewer, cacheResponseObservationRuntime)
	return reviewerAttempt{client: client, request: observed}, err
}

func (e *Engine) startReviewer(
	ctx context.Context,
	stepID string,
	reviewerClient *observedModelClient,
) error {
	if e.ReviewerActive() {
		return nil
	}
	prepared, prepareErr := e.prepareReviewerRequest(ctx, stepID, reviewerClient)
	if prepareErr != nil {
		var err error
		prepared.originStepID, err = runtimeids.ParseStepID(stepID)
		if err != nil {
			return err
		}
	}
	if prepareErr == nil && !e.reserveReviewerActivity(stepID) {
		if e.closed.Load() {
			return ErrEngineClosed
		}
		return nil
	}
	if !e.launchLifecycleTask(func(lifecycleCtx context.Context) *resultGroupFatal {
		result := reviewerProviderResult{err: prepareErr}
		if prepareErr == nil {
			started, err := e.startReviewerActivity(stepID)
			if err != nil {
				e.releaseReviewerActivity(stepID)
				e.surfaceRunError(fmt.Errorf("start Reviewer activity: %w", err))
				return nil
			}
			if !started {
				e.releaseReviewerActivity(stepID)
				return nil
			}
			result = e.runReviewer(lifecycleCtx, prepared)
		}
		_, applyErr := await(context.WithoutCancel(lifecycleCtx), e, eiq.ApplyReviewer[runtimeReducer](reviewerCompletion{prepared, result}))
		if applyErr == nil && result.err == nil && len(result.suggestions.Suggestions) != 0 {
			if e.cfg.SubmitAgentSteer == nil {
				applyErr = errors.New("Agent steer submission is not configured")
			} else {
				applyErr = e.cfg.SubmitAgentSteer(lifecycleCtx, supervisorSteer(result.suggestions.Suggestions))
			}
		}
		completionErr := completeReviewerActivityError(e, stepID)
		if applyErr == nil {
			if completionErr != nil {
				e.surfaceRunError(completionErr)
			}
			return nil
		}
		if errors.Is(applyErr, ErrEngineClosed) || errors.Is(applyErr, context.Canceled) {
			if completionErr != nil {
				e.surfaceRunError(completionErr)
			}
			return nil
		}
		e.surfaceRunError(fmt.Errorf("apply Reviewer result: %w", errors.Join(applyErr, completionErr)))
		return nil
	}) {
		if prepareErr == nil {
			e.releaseReviewerActivity(stepID)
		}
		return ErrEngineClosed
	}
	return nil
}

type reviewerCompletion struct {
	prepared preparedReviewerRequest
	result   reviewerProviderResult
}

func (r runtimeReducer) ApplyReviewer(_ context.Context, c reviewerCompletion) (struct{}, error) {
	e := r.engine
	return struct{}{}, e.applyReviewerProviderResult(c.prepared, c.result)
}

func (e *Engine) applyReviewerProviderResult(
	prepared preparedReviewerRequest,
	result reviewerProviderResult,
) error {
	originProvenance := steeringProvenance{exactStep: &prepared.originStepID}
	if result.err != nil {
		message, detail, failure := runtimeProviderFailure(result.err)
		if failure.Refusal == nil && failure.Unavailable == nil {
			return e.steerOrdered(originProvenance, steering.ReviewerError[*outputReducer](result.err.Error(), nil))
		}
		if detail == "" {
			detail = message
		}
		return e.steerOrdered(originProvenance, steering.ReviewerError[*outputReducer](detail, &failure))
	}
	suggestions := result.suggestions.Suggestions
	if len(suggestions) == 0 {
		return nil
	}

	if err := e.steerOrdered(
		originProvenance,
		steerReviewerFeedbackIntent(suggestions),
	); err != nil {
		return fmt.Errorf("persist Reviewer feedback: %w", err)
	}
	return nil
}
