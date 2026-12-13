package llm

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"core/shared/config"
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
		enrichProviderAPIErrorFromResponseHeaders(m.providerID, reducedErr, rawResp)
		return fmt.Errorf("%s: %w", prefix, reducedErr)
	}
	var providerErr *ProviderAPIError
	if errors.As(err, &providerErr) {
		enrichProviderAPIErrorFromResponseHeaders(m.providerID, providerErr, rawResp)
	}
	if err == nil {
		return fmt.Errorf("%s: unknown error", prefix)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func enrichProviderAPIErrorFromResponseHeaders(providerID string, providerErr *ProviderAPIError, rawResp *http.Response) {
	if providerErr == nil || rawResp == nil {
		return
	}
	if providerErr.Code == UnifiedErrorCodeProviderOverload {
		providerErr.RetryNotBefore = laterRetryMinimum(
			providerErr.RetryNotBefore,
			parseRetryAfterMinimum(providerID, rawResp.Header),
		)
	}
	providerErr.ProviderRequestID = firstNonblankHeaderValue(rawResp.Header, "x-request-id")
	if providerErr.ProviderRequestID == nil {
		providerErr.ProviderRequestID = firstNonblankHeaderValue(rawResp.Header, "x-oai-request-id")
	}
	providerErr.AuthorizationDiagnostic = firstNonblankHeaderValue(rawResp.Header, "x-openai-authorization-error")
}

func parseRetryAfterMinimum(providerID string, header http.Header) *time.Time {
	now := time.Now()
	firstParty := providerID == string(ProviderOpenAI) || providerID == string(config.ConnectionChatGPT)
	var retryAt *time.Time
	if firstParty {
		retryAt = parseNumericRetryAfter(header.Get("Retry-After-Ms"), time.Millisecond, now)
	}

	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return retryAt
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		return laterRetryMinimum(retryAt, parseNumericRetryAfter(value, time.Second, now))
	}
	if retryTime, err := http.ParseTime(value); err == nil {
		return laterRetryMinimum(retryAt, &retryTime)
	}
	if firstParty {
		return laterRetryMinimum(retryAt, parseNumericRetryAfter(value, time.Second, now))
	}
	return retryAt
}

func parseNumericRetryAfter(value string, unit time.Duration, now time.Time) *time.Time {
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
		return nil
	}
	delay := overloadRetryWindow + time.Second
	if number <= float64(overloadRetryWindow)/float64(unit) {
		delay = time.Duration(number * float64(unit))
	}
	retryAt := now.Add(delay)
	return &retryAt
}

func laterRetryMinimum(first, second *time.Time) *time.Time {
	if first == nil {
		return second
	}
	if second == nil || !second.After(*first) {
		return first
	}
	return second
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
