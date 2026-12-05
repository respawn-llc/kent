package llm

import (
	"encoding/json"
	"time"
)

type chatGPTRetryAfterHeader struct {
	RetryAfter json.RawMessage `json:"Retry-After"`
}

type chatGPTErrorObject struct {
	Headers chatGPTRetryAfterHeader `json:"headers"`
}

type chatGPTFailedResponse struct {
	Error chatGPTErrorObject `json:"error"`
}

type chatGPTErrorEvent struct {
	Headers  chatGPTRetryAfterHeader `json:"headers"`
	Error    chatGPTErrorObject      `json:"error"`
	Response chatGPTFailedResponse   `json:"response"`
}

func chatGPTEventRetryNotBefore(eventKind ProviderErrorEventKind, data []byte) *time.Time {
	var event chatGPTErrorEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return nil
	}
	switch eventKind {
	case ProviderErrorEventKindError:
		return latestRetryNotBefore(
			retryNotBeforeFromJSONHeader(event.Headers.RetryAfter),
			retryNotBeforeFromJSONHeader(event.Error.Headers.RetryAfter),
		)
	case ProviderErrorEventKindResponseFailed:
		return retryNotBeforeFromJSONHeader(event.Response.Error.Headers.RetryAfter)
	default:
		return nil
	}
}
