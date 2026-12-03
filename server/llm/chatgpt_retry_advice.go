package llm

import (
	"encoding/json"
	"time"
)

func chatGPTEventRetryNotBefore(eventKind string, data []byte) *time.Time {
	var event struct {
		Type    string          `json:"type"`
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
	if eventKind == "" {
		eventKind = event.Type
	}
	switch eventKind {
	case "error":
		return latestRetryNotBefore(
			retryNotBeforeFromEventHeaders(event.Headers),
			retryNotBeforeFromEventHeaders(event.Error.Headers),
		)
	case "response.failed":
		return retryNotBeforeFromEventHeaders(event.Response.Error.Headers)
	default:
		return nil
	}
}
