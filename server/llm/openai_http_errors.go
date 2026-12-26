package llm

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"core/shared/llmerrors"
)

type responsesRequestErrorMapper struct {
	providerID string
}

func newResponsesRequestErrorMapper(providerID string) responsesRequestErrorMapper {
	return responsesRequestErrorMapper{providerID: providerID}
}

func (m responsesRequestErrorMapper) Map(err error, rawResp *http.Response, prefix string) error {
	reducer, reducerErr := providerErrorReducerForID(m.providerID)
	if reducerErr != nil {
		var statusCode *int
		if rawResp != nil {
			statusCode = &rawResp.StatusCode
			if rawResp.Body != nil {
				rawResp.Body.Close()
				rawResp.Body = nil
			}
		}
		return fmt.Errorf("%s: %w", prefix, llmerrors.NewProviderContractError(m.providerID, statusCode, reducerErr))
	}
	reducedErr, ok := reducer.Reduce(err, rawResp)
	if ok && reducedErr != nil {
		enrichProviderAPIErrorFromResponseHeaders(reducedErr, rawResp)
		return fmt.Errorf("%s: %w", prefix, reducedErr)
	}
	var providerErr *ProviderAPIError
	if errors.As(err, &providerErr) {
		enrichProviderAPIErrorFromResponseHeaders(providerErr, rawResp)
	}
	if err == nil {
		return fmt.Errorf("%s: unknown error", prefix)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func enrichProviderAPIErrorFromResponseHeaders(providerErr *ProviderAPIError, rawResp *http.Response) {
	if providerErr == nil || rawResp == nil {
		return
	}
	if providerErr.Code == UnifiedErrorCodeProviderOverload {
		providerErr.RetryAfterMinimum = parseRetryAfterMinimum(rawResp.Header)
	}
	providerErr.ProviderRequestID = firstNonblankHeaderValue(rawResp.Header, "x-request-id")
	if providerErr.ProviderRequestID == nil {
		providerErr.ProviderRequestID = firstNonblankHeaderValue(rawResp.Header, "x-oai-request-id")
	}
	providerErr.AuthorizationDiagnostic = firstNonblankHeaderValue(rawResp.Header, "x-openai-authorization-error")
}

func parseRetryAfterMinimum(header http.Header) *time.Duration {
	value := strings.Trim(header.Get("Retry-After"), " \t")
	if value == "" {
		return nil
	}
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil && !strings.HasPrefix(value, "+") {
		maxSeconds := uint64(overloadRetryWindow / time.Second)
		if seconds > maxSeconds {
			seconds = maxSeconds + 1
		}
		minimum := time.Duration(seconds) * time.Second
		return &minimum
	} else if numberError, ok := err.(*strconv.NumError); ok && numberError.Err == strconv.ErrRange && !strings.HasPrefix(value, "+") {
		minimum := overloadRetryWindow + time.Second
		return &minimum
	}
	retryAt, err := http.ParseTime(value)
	if err != nil {
		return nil
	}
	minimum := max(time.Until(retryAt), 0)
	return &minimum
}

func firstNonblankHeaderValue(header http.Header, name string) *string {
	for _, value := range header.Values(name) {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return &trimmed
		}
	}
	return nil
}

func truncateError(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "<empty error body>"
	}
	return trimmed
}
