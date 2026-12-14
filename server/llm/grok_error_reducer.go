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
			errorEvent := payload.EventType == "" || payload.EventType == "error"
			nestedOverload := payload.Origin == responsesErrorOriginError &&
				(payload.Type == "overloaded_error" || payload.Type == "service_unavailable_error")
			flatOverload := payload.Origin == responsesErrorOriginFlatString &&
				(payload.Code == "overloaded_error" || payload.Code == "service_unavailable_error")
			if category == UnifiedErrorCodeUnknown && source == providerErrorSourceStream &&
				providerID == string(config.ConnectionGrokCLIProxy) && errorEvent &&
				(nestedOverload || flatOverload) {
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
	return decodeGrokErrorPayloadAt(data, true)
}

type grokErrorEnvelope struct {
	Type     string          `json:"type"`
	Code     json.RawMessage `json:"code"`
	Param    string          `json:"param"`
	Message  string          `json:"message"`
	Error    json.RawMessage `json:"error"`
	Response json.RawMessage `json:"response"`
}

func decodeGrokErrorPayloadAt(data []byte, direct bool) (responsesErrorPayload, bool) {
	if payload, ok := decodeResponsesErrorPayload(data); ok {
		if !direct {
			payload.Origin = responsesErrorOriginNestedDiagnostic
		}
		return grokWKEPayload(payload), true
	}
	var envelope grokErrorEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesErrorPayload{}, false
	}
	if len(envelope.Response) != 0 {
		payload, ok := decodeGrokErrorPayloadAt(envelope.Response, false)
		if ok {
			payload.Origin = responsesErrorOriginNestedDiagnostic
			payload.EventType = strings.TrimSpace(envelope.Type)
		}
		return payload, ok
	}
	code := grokStringValue(envelope.Code)
	eventType := strings.TrimSpace(envelope.Type)
	if len(envelope.Error) != 0 {
		var message *string
		if err := json.Unmarshal(envelope.Error, &message); err == nil && message != nil {
			origin := responsesErrorOriginTopLevel
			if direct && code != "" {
				origin = responsesErrorOriginFlatString
			} else if !direct {
				origin = responsesErrorOriginNestedDiagnostic
			}
			return grokWKEPayload(responsesErrorPayload{
				Origin: origin, EventType: eventType, Type: eventType, Code: code, Message: *message,
			}), true
		}
		var details grokErrorEnvelope
		if err := json.Unmarshal(envelope.Error, &details); err == nil &&
			(details.Type != "" || grokStringValue(details.Code) != "" || details.Param != "" || details.Message != "") {
			origin := responsesErrorOriginNestedDiagnostic
			if direct {
				origin = responsesErrorOriginError
			}
			return grokWKEPayload(responsesErrorPayload{
				Origin: origin, EventType: eventType,
				Type: strings.TrimSpace(details.Type), Code: grokStringValue(details.Code),
				Param: strings.TrimSpace(details.Param), Message: strings.TrimSpace(details.Message),
			}), true
		}
		payload, ok := decodeGrokErrorPayloadAt(envelope.Error, false)
		if ok {
			payload.Origin = responsesErrorOriginNestedDiagnostic
			payload.EventType = eventType
			return payload, true
		}
	}
	if code != "" || envelope.Message != "" || envelope.Type != "" {
		origin := responsesErrorOriginTopLevel
		if !direct {
			origin = responsesErrorOriginNestedDiagnostic
		}
		return grokWKEPayload(responsesErrorPayload{
			Origin: origin, EventType: eventType,
			Type: eventType, Code: code, Message: strings.TrimSpace(envelope.Message),
		}), true
	}
	return responsesErrorPayload{}, false
}

func grokStringValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return strings.TrimSpace(value)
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
