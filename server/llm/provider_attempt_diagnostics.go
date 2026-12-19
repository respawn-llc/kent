package llm

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"core/shared/modelcontract"
	"core/shared/textutil"
	"github.com/google/uuid"
	"github.com/openai/openai-go/v3/responses"
)

type providerAttemptOperation string

const (
	providerAttemptGenerate providerAttemptOperation = "generation"
	providerAttemptCompact  providerAttemptOperation = "compaction"
)

// Attempts are diagnostic only: they neither change provider requests nor add
// anything to model-visible history. Missing usage is not a zero-token charge.
type providerAttemptDiagnostic struct {
	logger           *slog.Logger
	started          time.Time
	responseID       *string
	servedModel      *string
	servedTier       *string
	usage            *Usage
	totalTokens      *int64
	reasoningTokens  *int64
	incremental      *bool
	transmittedItems *int
	localCompaction  bool
	compactionOutput *compactionOutputDiagnostic
}

func (t *HTTPTransport) startProviderAttempt(
	ctx context.Context,
	request ResponsesRequest,
	preparation responsesDispatchPreparation,
	requestedTier *string,
	operation providerAttemptOperation,
) *providerAttemptDiagnostic {
	if !t.Debug {
		return nil
	}
	attempt := &providerAttemptDiagnostic{
		started: time.Now(),
		localCompaction: operation == providerAttemptGenerate && request.Purpose != nil &&
			*request.Purpose == modelcontract.ProviderOperationPurposeCompaction,
		logger: slog.Default().With(
			"attempt_id", uuid.NewString(),
			"operation", operation,
			"session_id", diagnosticOptional(request.SessionID),
			"connection_id", diagnosticOptional(t.ConnectionID),
			"account_id", diagnosticOptional(textutil.OptionalTrimmedString(preparation.mode.AccountID)),
			"provider_id", preparation.variant.ProviderID,
			"model", request.Model,
			"cache_key", diagnosticOptional(textutil.OptionalTrimmedString(request.PromptCacheKey)),
			"requested_service_tier", diagnosticOptional(requestedTier),
		),
	}
	attempt.logger.InfoContext(ctx, "provider attempt", "kind", "started")
	return attempt
}

func (a *providerAttemptDiagnostic) observeResponse(eventType string, response responses.Response, windowTokens int) {
	if a == nil {
		return
	}
	if a.localCompaction {
		a.compactionOutput = describeCompactionOutput(eventType, response)
	}
	if id := textutil.OptionalTrimmedString(response.ID); id != nil {
		a.responseID = id
	}
	if model := textutil.OptionalTrimmedString(string(response.Model)); model != nil {
		a.servedModel = model
	}
	if tier := textutil.OptionalTrimmedString(string(response.ServiceTier)); tier != nil {
		a.servedTier = tier
	}
	if response.JSON.Usage.Valid() {
		usage := usageFromSDK(response.Usage, windowTokens)
		a.usage = &usage
		if response.Usage.JSON.TotalTokens.Valid() {
			a.totalTokens = textutil.Value(response.Usage.TotalTokens)
		}
		if response.Usage.JSON.OutputTokensDetails.Valid() &&
			response.Usage.OutputTokensDetails.JSON.ReasoningTokens.Valid() {
			a.reasoningTokens = textutil.Value(response.Usage.OutputTokensDetails.ReasoningTokens)
		}
	}
}

func (a *providerAttemptDiagnostic) finish(ctx context.Context, response *http.Response, err error) {
	a.finishWithCredential(ctx, response, err, nil)
}

func (a *providerAttemptDiagnostic) finishWithCredential(ctx context.Context, response *http.Response, err error, credential *string) {
	if a == nil {
		return
	}
	outcome := "completed"
	if err != nil {
		outcome = "failed"
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			outcome = "canceled"
		}
	}
	var status *int
	var requestID *string
	if response != nil {
		status = textutil.Value(response.StatusCode)
		id := response.Header.Get("x-request-id")
		if credential != nil {
			id = sanitizeOpenCodeDiagnostic(id, *credential, 100)
		}
		requestID = textutil.OptionalTrimmedString(id)
	}
	var code *UnifiedErrorCode
	var providerError *ProviderAPIError
	if errors.As(err, &providerError) {
		status = providerError.StatusCode
		code = &providerError.Code
		if requestID == nil {
			requestID = providerError.ProviderRequestID
		}
	}
	usage := Usage{}
	if a.usage != nil {
		usage = *a.usage
	}
	a.logger.InfoContext(ctx, "provider attempt",
		"kind", "finished",
		"outcome", outcome,
		"duration_ms", time.Since(a.started).Milliseconds(),
		"http_status", diagnosticOptional(status),
		"provider_request_id", diagnosticOptional(requestID),
		"response_id", diagnosticOptional(a.responseID),
		"served_model", diagnosticOptional(a.servedModel),
		"served_service_tier", diagnosticOptional(a.servedTier),
		"error_code", diagnosticOptional(code),
		"stream_stalled", errors.Is(err, ErrModelStreamStalled),
		"deadline_exceeded", errors.Is(err, context.DeadlineExceeded),
		"usage_reported", a.usage != nil,
		"input_tokens", diagnosticOptional(usage.InputTokens),
		"cached_input_tokens", diagnosticOptional(usage.CachedInputTokens),
		"output_tokens", diagnosticOptional(usage.OutputTokens),
		"total_tokens", diagnosticOptional(a.totalTokens),
		"reasoning_tokens", diagnosticOptional(a.reasoningTokens),
		"incremental", diagnosticOptional(a.incremental),
		"transmitted_items", diagnosticOptional(a.transmittedItems),
	)
}

func diagnosticOptional[T any](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

func (a *providerAttemptDiagnostic) assistantTextConflict(outputIndex int64, streamed, completed string) {
	if a == nil {
		return
	}
	commonPrefix := 0
	for commonPrefix < min(len(streamed), len(completed)) && streamed[commonPrefix] == completed[commonPrefix] {
		commonPrefix++
	}
	offset := max(0, commonPrefix-32)
	// Byte excerpts preserve exact evidence even when a difference splits UTF-8.
	// JSON logs encode these bounded private excerpts as base64.
	a.logger.Warn("assistant text conflict",
		"kind", "assistant_text_conflict",
		"response_id", diagnosticOptional(a.responseID),
		"output_index", outputIndex,
		"streamed_bytes", len(streamed),
		"completed_bytes", len(completed),
		"common_prefix_bytes", commonPrefix,
		"excerpt_offset", offset,
		"streamed_excerpt", []byte(streamed[offset:min(len(streamed), offset+256)]),
		"completed_excerpt", []byte(completed[offset:min(len(completed), offset+256)]),
	)
}
