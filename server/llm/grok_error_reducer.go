package llm

import (
	"encoding/json"
	"net/http"
	"strings"

	"core/shared/config"
	"core/shared/llmerrors"
)

func newGrokErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID:     providerID,
		adaptPayload:   adaptGrokErrorPayload,
		honorRetryVeto: providerID == string(config.ConnectionGrokCLIProxy),
		classify: func(status *int, payload responsesErrorPayload, source ProviderErrorSource, _ string) UnifiedErrorCode {
			category := classifyGrokError(status, responsesErrorCodeText(payload.Code), payload.Type)
			if category != UnifiedErrorCodeUnknown {
				return category
			}
			if status != nil && *status == http.StatusPaymentRequired {
				if providerID == string(config.ConnectionGrokCLIProxy) {
					return UnifiedErrorCodeUsageExhausted
				}
				return llmerrors.UnifiedErrorCodeEntitlement
			}
			if source == ProviderErrorSourceHTTPResponse {
				if status != nil && *status == grokOverloadedStatus {
					return UnifiedErrorCodeProviderOverload
				}
				return UnifiedErrorCodeUnknown
			}
			if source != ProviderErrorSourceStreamEvent || providerID != string(config.ConnectionGrokCLIProxy) {
				return UnifiedErrorCodeUnknown
			}
			if isGrokCLIProxyOverloadStreamPayload(payload) {
				return UnifiedErrorCodeProviderOverload
			}
			return UnifiedErrorCodeUnknown
		},
	}
}

const grokOverloadedStatus = 529

func isGrokPollableOverloadType(providerType string) bool {
	return providerType == "overloaded_error" || providerType == "service_unavailable_error"
}

func isGrokCLIProxyOverloadStreamPayload(payload responsesErrorPayload) bool {
	if payload.Origin == responsesErrorOriginError {
		return isGrokPollableOverloadType(payload.Type)
	}
	return payload.Origin == responsesErrorOriginFlatError &&
		responsesErrorCodeIsString(payload.Code) &&
		isGrokPollableOverloadType(payload.Code.text)
}

func adaptGrokErrorPayload(payload responsesErrorPayload) responsesErrorPayload {
	if payload.Origin == responsesErrorOriginTopLevel && payload.flatError != nil {
		payload.Message = *payload.flatError
		payload.Origin = responsesErrorOriginFlatError
		if responsesErrorCodeIsString(payload.Code) {
			payload.Type = payload.Code.text
		} else {
			payload.Type = ""
		}
	} else if payload.Origin == responsesErrorOriginTopLevel {
		payload.Type = ""
	}
	if grokCodeIsNonSemantic(payload.Code) {
		payload.Code = nil
	}
	if payload.Code != nil {
		return payload
	}
	_, rest, present := strings.Cut(payload.Message, "[WKE=")
	if !present {
		return payload
	}
	tag, _, closed := strings.Cut(rest, "]")
	if closed && tag == "personal-team-blocked:spending-limit" {
		payload.Code = &responsesErrorCode{kind: responsesErrorCodeString, text: tag}
	}
	return payload
}

func grokCodeIsNonSemantic(code *responsesErrorCode) bool {
	if code == nil {
		return false
	}
	if code.kind == responsesErrorCodeNumber {
		return true
	}
	if code.kind != responsesErrorCodeString {
		return false
	}
	trimmed := strings.TrimSpace(code.text)
	return trimmed == "" || isJSONNumberText(trimmed)
}

func isJSONNumberText(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || value[0] != '-' && (value[0] < '0' || value[0] > '9') {
		return false
	}
	return json.Valid([]byte(value))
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
