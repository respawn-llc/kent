package llm

import (
	"encoding/json"
	"net/http"
	"strings"

	"core/shared/config"
	"core/shared/llmerrors"
)

func newGrokErrorReducer(providerID string) ProviderErrorReducer {
	var retryVeto func(http.Header) bool
	if providerID == string(config.ConnectionGrokCLIProxy) {
		retryVeto = func(headers http.Header) bool {
			return headers.Get("x-should-retry") == "false"
		}
	}
	return responsesErrorReducer{
		providerID: providerID, decode: decodeGrokErrorPayload,
		retryVeto: retryVeto,
		classify: func(status *int, payload responsesErrorPayload, source providerErrorSource) UnifiedErrorCode {
			category := classifyGrokError(status, payload.Code, payload.Type)
			if category == UnifiedErrorCodeUnknown && source == providerErrorSourceHTTP &&
				status != nil && *status == grokOverloadedStatus {
				return UnifiedErrorCodeProviderOverload
			}
			if category == UnifiedErrorCodeUnknown && source == providerErrorSourceStream &&
				providerID == string(config.ConnectionGrokCLIProxy) &&
				payload.Origin == responsesErrorOriginError &&
				payload.EventType == "error" &&
				(payload.Type == "overloaded_error" || payload.Type == "service_unavailable_error") {
				return UnifiedErrorCodeProviderOverload
			}
			if category == UnifiedErrorCodeUnknown && source == providerErrorSourceStream &&
				providerID == string(config.ConnectionGrokCLIProxy) &&
				payload.Origin == responsesErrorOriginFlatString &&
				payload.EventType == "error" &&
				(payload.Code == "overloaded_error" || payload.Code == "service_unavailable_error") {
				return UnifiedErrorCodeProviderOverload
			}
			if category == UnifiedErrorCodeUnknown && status != nil && *status == 402 {
				if providerID == string(config.ConnectionGrokCLIProxy) {
					return UnifiedErrorCodeUsageExhausted
				}
				return llmerrors.UnifiedErrorCodeEntitlement
			}
			return category
		},
	}
}

const grokOverloadedStatus = 529

func decodeGrokErrorPayload(data []byte) (responsesErrorPayload, bool) {
	if payload, ok := decodeResponsesErrorPayload(data); ok {
		return grokWKEPayload(payload), true
	}
	var envelope struct {
		Type     string          `json:"type"`
		Code     json.RawMessage `json:"code"`
		Message  string          `json:"message"`
		Error    json.RawMessage `json:"error"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesErrorPayload{}, false
	}
	if len(envelope.Response) != 0 {
		payload, ok := decodeGrokErrorPayload(envelope.Response)
		if ok {
			payload.Origin = responsesErrorOriginResponseError
			payload.EventType = envelope.Type
		}
		return payload, ok
	}
	var code string
	if len(envelope.Code) != 0 {
		var numeric json.Number
		if err := json.Unmarshal(envelope.Code, &numeric); err != nil {
			if err := json.Unmarshal(envelope.Code, &code); err != nil {
				return responsesErrorPayload{}, false
			}
		}
	}
	if len(envelope.Error) != 0 {
		if payload, ok := decodeGrokErrorPayload(envelope.Error); ok {
			payload.Origin = responsesErrorOriginError
			payload.EventType = envelope.Type
			return payload, true
		}
		var message *string
		if err := json.Unmarshal(envelope.Error, &message); err == nil && message != nil {
			return grokWKEPayload(responsesErrorPayload{
				Origin: responsesErrorOriginFlatString, EventType: envelope.Type,
				Type: envelope.Type, Code: code, Message: *message,
			}), true
		}
	}
	if code != "" || envelope.Message != "" || envelope.Type != "" {
		return grokWKEPayload(responsesErrorPayload{
			Origin: responsesErrorOriginTopLevel, EventType: envelope.Type,
			Type: envelope.Type, Code: code, Message: envelope.Message,
		}), true
	}
	return responsesErrorPayload{}, false
}

func grokWKEPayload(payload responsesErrorPayload) responsesErrorPayload {
	var numeric json.Number
	if json.Unmarshal([]byte(payload.Code), &numeric) == nil {
		payload.Code = ""
	}
	if payload.Code != "" {
		return payload
	}
	_, rest, present := strings.Cut(payload.Message, "[WKE=")
	if !present {
		return payload
	}
	tag, _, closed := strings.Cut(rest, "]")
	if closed && tag == "personal-team-blocked:spending-limit" {
		payload.Code = tag
	}
	return payload
}

func classifyGrokError(status *int, code, providerType string) UnifiedErrorCode {
	switch {
	case status != nil && *status == 426:
		return llmerrors.UnifiedErrorCodeProtocolVersion
	case (status != nil && *status == 401) || code == "invalid_token" || code == "token_expired":
		return UnifiedErrorCodeAuthentication
	case code == "personal-team-blocked:spending-limit":
		return UnifiedErrorCodeUsageExhausted
	default:
		return classifyResponsesErrorCode(status, code)
	}
}
