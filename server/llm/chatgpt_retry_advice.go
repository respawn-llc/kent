package llm

import (
	"encoding/json"
	"time"
)

func chatGPTEventRetryNotBefore(eventKind ProviderErrorEventKind, data []byte) *time.Time {
	var event struct {
		Headers json.RawMessage `json:"headers"`
		Error   struct {
			Headers json.RawMessage `json:"headers"`
		} `json:"error"`
		Response struct {
			Error struct {
				Headers json.RawMessage `json:"headers"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return nil
	}
	switch eventKind {
	case ProviderErrorEventKindError:
		return latestRetryNotBefore(
			retryNotBeforeFromEventHeaders(event.Headers),
			retryNotBeforeFromEventHeaders(event.Error.Headers),
		)
	case ProviderErrorEventKindResponseFailed:
		return retryNotBeforeFromEventHeaders(event.Response.Error.Headers)
	default:
		return nil
	}
}
