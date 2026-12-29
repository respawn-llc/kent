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

func (e *Engine) shouldRunReviewerTurn(frequency string, reviewerClient llm.Client, patchEditsApplied bool) bool {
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
	originStepID runtimeids.StepID,
	reviewerClient llm.Client,
) (preparedReviewerRequest, error) {
	if reviewerClient == nil {
		return preparedReviewerRequest{}, errors.New("Reviewer client is required")
	}
	req, err := e.buildReviewerDispatchRequest(ctx, originStepID.String())
	if err != nil {
		return preparedReviewerRequest{}, fmt.Errorf("build Reviewer request: %w", err)
	}
	return preparedReviewerRequest{
		originStepID: originStepID,
		connection:   &PreparedConnection{ID: e.cfg.Reviewer.ConnectionID, Client: reviewerClient},
		source:       req,
	}, nil
}

func (e *Engine) runReviewer(
	ctx context.Context,
	prepared preparedReviewerRequest,
) ([]string, error) {
	resp, err := e.dispatchReviewerRequest(ctx, prepared)
	if err != nil {
		return nil, err
	}
	if ctx.Err() == nil {
		e.recordAgentActivity(prepared.originStepID.String(), e.transcriptRuntimeState().now())
	}
	if resp.Assistant.Content == nil {
		return nil, nil
	}
	return parseReviewerSuggestionsObject(e.reviewerSuggestionsContract, *resp.Assistant.Content), nil
}

func (e *Engine) reviewerClientForConnection(bundle *PreparedConnection) (llm.Client, error) {
	return e.reviewerRuntimeState().clientForConnection(bundle, func() (llm.Client, error) {
		return e.cfg.Reviewer.ConnectionClientFactory(*bundle.ID)
	})
}

func (e *Engine) dispatchReviewerRequest(ctx context.Context, prepared preparedReviewerRequest) (llm.Response, error) {
	var attempt cacheObservedRequest
	return withConnectionFallback(ctx, func(ctx context.Context, request ConnectionSelectionRequest) (*PreparedConnection, error) {
		selection, err := await(ctx, e, eiq.PrepareReviewer[runtimeReducer](reviewerPreparation{prepared, request}))
		attempt = selection.attempt
		return selection.bundle, err
	}, func(*PreparedConnection) (llm.Response, error) {
		return llm.GenerateWithRetry(ctx, attempt.generate, llm.GenerationRetryOptions{Schedule: generationRetrySchedule})
	})
}

type reviewerPreparation struct {
	prepared preparedReviewerRequest
	request  ConnectionSelectionRequest
}

type preparedReviewerConnection struct {
	bundle  *PreparedConnection
	attempt cacheObservedRequest
}

func (r runtimeReducer) PrepareReviewer(ctx context.Context, p reviewerPreparation) (preparedReviewerConnection, error) {
	e := r.engine
	prepared, request := p.prepared, p.request
	var selection preparedReviewerConnection
	var err error
	if e.cfg.Reviewer.InheritsConnection {
		selection.bundle, err = e.selectConnectionWithPreparation(ctx, prepared.originStepID.String(), request, func(bundle *PreparedConnection) error {
			var err error
			selection.attempt, err = e.prepareReviewerAttempt(ctx, prepared, bundle)
			return err
		})
		return selection, err
	}
	selection.bundle = prepared.connection
	if request.Reason != ConnectionRemoved && selection.bundle.ID != nil && e.cfg.Reviewer.ResolveConnection != nil {
		request.Current = *selection.bundle.ID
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

func (e *Engine) prepareReviewerAttempt(ctx context.Context, prepared preparedReviewerRequest, bundle *PreparedConnection) (cacheObservedRequest, error) {
	client := prepared.connection.Client
	var err error
	if e.cfg.Reviewer.InheritsConnection && bundle.ID != nil {
		client, err = e.reviewerClientForConnection(bundle)
		if err != nil {
			return cacheObservedRequest{}, err
		}
	}
	destination, err := modelCapabilities(ctx, client)
	if err != nil {
		return cacheObservedRequest{}, err
	}
	request := prepared.source
	request.FastMode = request.FastMode && destination.SupportsFastMode
	if !llm.SupportsPromptCacheKeyProvider(destination) {
		request.PromptCacheKey = ""
		request.PromptCacheScope = ""
	}
	return e.prepareObservedDispatch(prepared.originStepID.String(), sessionSteeringProvenance(),
		client, destination, request, modelcontract.ProviderOperationPurposeReviewer)
}

func (e *Engine) startReviewer(
	ctx context.Context,
	stepID string,
	reviewerClient llm.Client,
) error {
	if e.ReviewerActive() {
		return nil
	}
	origin, err := runtimeids.ParseStepID(stepID)
	if err != nil {
		return err
	}
	prepared, prepareErr := e.prepareReviewerRequest(ctx, origin, reviewerClient)
	if prepareErr == nil && !e.reserveReviewerActivity(origin) {
		if e.closed.Load() {
			return ErrEngineClosed
		}
		return nil
	}
	if !e.launchLifecycleTask(func(lifecycleCtx context.Context) *resultGroupFatal {
		result := reviewerCompletion{origin: origin, err: prepareErr}
		if prepareErr == nil {
			started, err := e.startReviewerActivity(origin)
			if err != nil || !started {
				e.releaseReviewerActivity(origin)
				if err != nil {
					e.surfaceRunError(fmt.Errorf("start Reviewer activity: %w", err))
				}
				return nil
			}
			result.suggestions, result.err = e.runReviewer(lifecycleCtx, prepared)
		}
		_, applyErr := await(context.WithoutCancel(lifecycleCtx), e, eiq.ApplyReviewer[runtimeReducer](result))
		if applyErr == nil && result.err == nil && len(result.suggestions) != 0 {
			if e.cfg.SubmitAgentSteer == nil {
				applyErr = errors.New("Agent steer submission is not configured")
			} else {
				applyErr = e.cfg.SubmitAgentSteer(lifecycleCtx, supervisorSteer(result.suggestions))
			}
		}
		completionErr := e.completeReviewerActivity(origin)
		if applyErr != nil && !errors.Is(applyErr, ErrEngineClosed) && !errors.Is(applyErr, context.Canceled) {
			e.surfaceRunError(fmt.Errorf("apply Reviewer result: %w", errors.Join(applyErr, completionErr)))
		} else if completionErr != nil {
			e.surfaceRunError(completionErr)
		}
		return nil
	}) {
		if prepareErr == nil {
			e.releaseReviewerActivity(origin)
		}
		return ErrEngineClosed
	}
	return nil
}

type reviewerCompletion struct {
	origin      runtimeids.StepID
	suggestions []string
	err         error
}

func (r runtimeReducer) ApplyReviewer(_ context.Context, c reviewerCompletion) (struct{}, error) {
	originProvenance := steeringProvenance{exactStep: &c.origin}
	if c.err != nil {
		message, detail, failure := runtimeProviderFailure(c.err)
		if failure.Refusal == nil && failure.Unavailable == nil {
			return struct{}{}, r.engine.steerOrdered(originProvenance, steering.ReviewerError[*outputReducer](c.err.Error(), nil))
		}
		if detail == "" {
			detail = message
		}
		return struct{}{}, r.engine.steerOrdered(originProvenance, steering.ReviewerError[*outputReducer](detail, &failure))
	}
	if len(c.suggestions) == 0 {
		return struct{}{}, nil
	}

	if err := r.engine.steerOrdered(
		originProvenance,
		steerReviewerFeedbackIntent(c.suggestions),
	); err != nil {
		return struct{}{}, fmt.Errorf("persist Reviewer feedback: %w", err)
	}
	return struct{}{}, nil
}
