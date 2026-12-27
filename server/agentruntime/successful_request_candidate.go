package runtime

import (
	"errors"
	"fmt"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
)

type successfulRequestCandidate struct {
	response                llm.Response
	requestedModel          string
	estimatedProviderTokens int
}

func (e *Engine) commitAcceptedResponseCandidate(stepID string, candidate successfulRequestCandidate, mismatchWarningCommitted bool) (bool, error) {
	var warningErr error
	if servedModel := candidate.response.ProviderEvidence.ServedModel; servedModel != nil && !mismatchWarningCommitted {
		requested := strings.TrimSpace(candidate.requestedModel)
		served := strings.TrimSpace(*servedModel)
		if requested != "" && served != "" && requested != served {
			receipt, err := e.steerWithCommitReceipt(stepID, steering.ProviderModelMismatch[*outputReducer](requested, served))
			warningErr = err
			mismatchWarningCommitted = receipt.Committed
			if !receipt.Committed && warningErr == nil {
				warningErr = fmt.Errorf("provider-model mismatch warning persistence returned without a durable commit")
			}
		}
	}
	_, usageErr := e.recordLastUsageWithBaseline(candidate.response.Usage, candidate.estimatedProviderTokens)
	return mismatchWarningCommitted, errors.Join(warningErr, usageErr)
}

func (t *tokenUsageTracker) newSuccessfulRequestCandidate(estimator llm.TokenEstimator, observed cacheObservedRequest, response llm.Response) successfulRequestCandidate {
	baseline, ok := t.estimateDispatchedItems(estimator, observed)
	if !ok {
		return newSuccessfulRequestCandidate(estimator, observed.request, response)
	}
	return candidateFromInputEstimate(estimator, observed.request, response, baseline)
}

func newSuccessfulRequestCandidate(estimator llm.TokenEstimator, request llm.Request, response llm.Response) successfulRequestCandidate {
	return candidateFromInputEstimate(estimator, request, response, llm.EstimateItemsTokens(estimator, request.Items))
}

func candidateFromInputEstimate(estimator llm.TokenEstimator, request llm.Request, response llm.Response, baseline int) successfulRequestCandidate {
	if response.Usage.ContextUsage != nil && response.Usage.ContextUsage.MeasurementPoint == llm.ContextMeasurementCompletedResponse {
		baseline += llm.EstimateItemsTokens(estimator, response.OutputItems)
	} else if !response.ReasoningIncluded {
		for _, item := range pastReasoningBeforeLatestKentInstructionBoundary(request.Items) {
			baseline -= estimator.EstimateItem(*item)
		}
		if baseline < 0 {
			baseline = 0
		}
	}
	return successfulRequestCandidate{
		response:                response,
		requestedModel:          request.Model,
		estimatedProviderTokens: baseline,
	}
}
