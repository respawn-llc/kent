package llm

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"core/shared/llmerrors"
	"core/shared/textutil"
)

type responsesRequestErrorMapper struct {
	providerID string
	credential *string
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
		m.prepareProviderError(reducedErr, rawResp)
		return fmt.Errorf("%s: %w", prefix, reducedErr)
	}
	var providerErr *ProviderAPIError
	if errors.As(err, &providerErr) {
		m.prepareProviderError(providerErr, rawResp)
	}
	if err == nil {
		return fmt.Errorf("%s: unknown error", prefix)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func newOpenAIProviderContractError(providerID string, rawResp *http.Response, cause error) error {
	return newResponsesRequestErrorMapper(providerID).contractError(rawResp, cause)
}

func (m responsesRequestErrorMapper) contractError(rawResp *http.Response, cause error) error {
	var status *int
	if rawResp != nil && rawResp.StatusCode != http.StatusSwitchingProtocols {
		status = &rawResp.StatusCode
	}
	providerErr := llmerrors.NewProviderContractError(m.providerID, status, cause)
	m.prepareProviderError(providerErr, rawResp)
	return providerErr
}

func (m responsesRequestErrorMapper) prematureEndError(rawResp *http.Response, cause error) *ProviderAPIError {
	message := cause.Error()
	providerErr := &ProviderAPIError{
		ProviderID: m.providerID,
		StatusCode: textutil.Value(rawResp.StatusCode),
		Code:       UnifiedErrorCodeUnknown,
		Message:    message,
		Raw:        message,
		Err:        cause,
	}
	m.prepareProviderError(providerErr, rawResp)
	return providerErr
}

func (m responsesRequestErrorMapper) prepareProviderError(err *ProviderAPIError, rawResp *http.Response) {
	// Preserve transport retry hints, then strip untrusted diagnostic headers.
	enrichProviderAPIErrorFromResponseHeaders(err, rawResp)
	if m.credential != nil {
		sanitizeOpenCodeProviderError(err, *m.credential)
	}
}

func enrichProviderAPIErrorFromResponseHeaders(providerErr *ProviderAPIError, rawResp *http.Response) {
	if providerErr == nil || rawResp == nil {
		return
	}
	providerErr.ProviderRequestID = firstNonblankHeaderValue(rawResp.Header, "x-request-id")
	if providerErr.ProviderRequestID == nil {
		providerErr.ProviderRequestID = firstNonblankHeaderValue(rawResp.Header, "x-oai-request-id")
	}
	providerErr.AuthorizationDiagnostic = firstNonblankHeaderValue(rawResp.Header, "x-openai-authorization-error")
	providerErr.RetryAfter = responseRetryAfter(rawResp.Header)
}

func responseRetryAfter(header http.Header) *time.Duration {
	if value := firstNonblankHeaderValue(header, "retry-after-ms"); value != nil {
		if delay := parseBoundedRetryAfter(*value, time.Millisecond); delay != nil {
			return delay
		}
	}
	value := firstNonblankHeaderValue(header, "retry-after")
	if value == nil {
		return nil
	}
	if delay := parseBoundedRetryAfter(*value, time.Second); delay != nil {
		return delay
	}
	when, err := http.ParseTime(*value)
	if err != nil {
		return nil
	}
	// Use the provider's clock for absolute dates when available.
	base := time.Now()
	if date, err := http.ParseTime(header.Get("Date")); err == nil {
		base = date
	}
	delay := when.Sub(base)
	if delay < 0 {
		delay = 0
	}
	if delay > maxProviderRetryAfter {
		delay = maxProviderRetryAfter
	}
	return &delay
}

func parseBoundedRetryAfter(raw string, unit time.Duration) *time.Duration {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return nil
	}
	maximum := float64(maxProviderRetryAfter / unit)
	if value > maximum {
		value = maximum
	}
	delay := time.Duration(value * float64(unit))
	return &delay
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
