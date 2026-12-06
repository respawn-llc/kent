package llm

import "time"

func chatGPTEventRetryNotBefore(eventKind ProviderErrorEventKind, payload responsesErrorPayload) *time.Time {
	switch eventKind {
	case ProviderErrorEventKindError:
		return latestRetryNotBefore(
			retryNotBeforeFromJSONHeader(payload.RetryAdvice.TopLevel),
			retryNotBeforeFromJSONHeader(payload.RetryAdvice.Error),
		)
	case ProviderErrorEventKindResponseFailed:
		return retryNotBeforeFromJSONHeader(payload.RetryAdvice.ResponseError)
	default:
		return nil
	}
}
