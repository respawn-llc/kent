package runtime

import (
	"slices"
	"sync"

	"core/server/llm"
	"core/shared/textutil"
)

type usageEstimateBaseline struct {
	reportedContextTokens   *int
	estimatedProviderTokens int
}

type tokenUsageTracker struct {
	mu sync.Mutex

	usageBaseline usageEstimateBaseline
	dispatched    dispatchedTokenEstimate
}

type dispatchedTokenEstimate struct {
	estimator llm.TokenEstimator
	inputs    requestItemFingerprints
	total     int
}

// Keep only the unadjusted input sum. Whether a response includes past
// reasoning or reports usage after generation can change on every call.
func (t *tokenUsageTracker) estimateDispatchedItems(estimator llm.TokenEstimator, observed cacheObservedRequest) (int, bool) {
	items, inputs := observed.request.Items, observed.inputs
	switch estimator.(type) {
	case llm.OpenAITokenEstimator, llm.GrokTokenEstimator, llm.DefaultTokenEstimator:
		// These stateless estimators read only fields covered by the fingerprints.
	default:
		return 0, false
	}
	if len(inputs) != len(items) || len(inputs) == 0 {
		return 0, false
	}
	t.mu.Lock()
	prior := t.dispatched
	t.mu.Unlock()
	total := 0
	if n := len(prior.inputs); prior.estimator == estimator && n <= len(inputs) && slices.Equal(prior.inputs, inputs[:n]) {
		total = prior.total
		items = items[n:]
	}
	total += llm.EstimateItemsTokens(estimator, items)
	t.mu.Lock()
	t.dispatched = dispatchedTokenEstimate{estimator: estimator, inputs: inputs, total: total}
	t.mu.Unlock()
	return total, true
}

func newTokenUsageTracker() *tokenUsageTracker {
	return &tokenUsageTracker{}
}

func (t *tokenUsageTracker) storeUsageBaseline(reportedContextTokens *int, estimatedProviderTokens int) {
	if t == nil {
		return
	}
	if estimatedProviderTokens < 0 {
		estimatedProviderTokens = 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.usageBaseline = usageEstimateBaseline{
		reportedContextTokens:   textutil.Pointer(reportedContextTokens),
		estimatedProviderTokens: estimatedProviderTokens,
	}
}

func (t *tokenUsageTracker) estimateCurrentContextTokens(currentEstimatedProviderTokens int) (int, bool) {
	if t == nil {
		return 0, false
	}
	if currentEstimatedProviderTokens < 0 {
		currentEstimatedProviderTokens = 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	baseline := t.usageBaseline
	if baseline.reportedContextTokens == nil {
		if currentEstimatedProviderTokens <= 0 {
			return 0, false
		}
		return currentEstimatedProviderTokens, true
	}
	delta := currentEstimatedProviderTokens - baseline.estimatedProviderTokens
	if delta <= 0 {
		return *baseline.reportedContextTokens, true
	}
	return *baseline.reportedContextTokens + delta, true
}
