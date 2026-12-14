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
				providerID == string(config.ConnectionGrokCLIProxy) && payload.GrokOverloadEvidence {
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
	payload, ok := decodeGrokErrorPayloadAt(data)
	if !ok {
		return responsesErrorPayload{}, false
	}
	payload.GrokOverloadEvidence = grokDirectOverloadEvidence(data)
	return payload, true
}

func grokDirectOverloadEvidence(data []byte) bool {
	var envelope struct {
		Type  json.RawMessage `json:"type"`
		Code  json.RawMessage `json:"code"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return false
	}
	if len(envelope.Type) != 0 {
		eventType, valid := decodeResponsesExactString(envelope.Type)
		if !valid || eventType != "error" {
			return false
		}
	}
	var details struct {
		Type json.RawMessage `json:"type"`
	}
	if err := json.Unmarshal(envelope.Error, &details); err == nil {
		errorType, valid := decodeResponsesExactString(details.Type)
		if valid && (errorType == "overloaded_error" || errorType == "service_unavailable_error") {
			return true
		}
	}
	code, codeValid := decodeResponsesExactString(envelope.Code)
	if !codeValid || (code != "overloaded_error" && code != "service_unavailable_error") {
		return false
	}
	var errorMessage *string
	return json.Unmarshal(envelope.Error, &errorMessage) == nil && errorMessage != nil
}

type grokErrorEnvelope struct {
	Type     json.RawMessage `json:"type"`
	Code     json.RawMessage `json:"code"`
	Param    string          `json:"param"`
	Message  string          `json:"message"`
	Error    json.RawMessage `json:"error"`
	Response json.RawMessage `json:"response"`
}

func decodeGrokErrorPayloadAt(data []byte) (responsesErrorPayload, bool) {
	if payload, ok := decodeResponsesErrorPayload(data); ok {
		return grokWKEPayload(payload), true
	}
	var envelope grokErrorEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesErrorPayload{}, false
	}
	if len(envelope.Response) != 0 {
		return decodeGrokErrorPayloadAt(envelope.Response)
	}
	code := grokRawStringValue(envelope.Code)
	eventType := grokStringValue(envelope.Type)
	if len(envelope.Error) != 0 {
		var message *string
		if err := json.Unmarshal(envelope.Error, &message); err == nil && message != nil {
			return grokWKEPayload(responsesErrorPayload{
				Origin: responsesErrorOriginTopLevel, EventType: eventType, EventTypePresent: len(envelope.Type) != 0,
				EventTypeValid: len(envelope.Type) == 0 || eventType != "",
				Type:           eventType, Code: code, Message: *message,
			}), true
		}
		if payload, ok := decodeGrokErrorPayloadAt(envelope.Error); ok {
			return payload, true
		}
	}
	if code != "" || envelope.Message != "" || len(envelope.Type) != 0 {
		return grokWKEPayload(responsesErrorPayload{
			Origin: responsesErrorOriginTopLevel, EventType: eventType,
			EventTypePresent: len(envelope.Type) != 0,
			EventTypeValid:   len(envelope.Type) == 0 || eventType != "",
			Type:             eventType, Code: code, Message: strings.TrimSpace(envelope.Message),
		}), true
	}
	return responsesErrorPayload{}, false
}

func grokStringValue(raw json.RawMessage) string {
	return strings.TrimSpace(grokRawStringValue(raw))
}

func grokRawStringValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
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
