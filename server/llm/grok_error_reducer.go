package llm

import (
	"strings"

	"core/shared/config"
	"core/shared/llmerrors"
)

func newGrokErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID:     providerID,
		adaptPayload:   adaptGrokErrorPayload,
		honorRetryVeto: providerID == string(config.ConnectionGrokCLIProxy),
		classify: func(status *int, code, typ string) UnifiedErrorCode {
			category := classifyGrokError(status, code, typ)
			if category == UnifiedErrorCodeUnknown && status != nil && *status == 402 {
				if providerID == string(config.ConnectionGrokCLIProxy) {
					return UnifiedErrorCodeUsageExhausted
				}
				return llmerrors.UnifiedErrorCodeEntitlement
			}
			return category
		},
		pollableOverload: func(providerErr *ProviderAPIError, source ProviderErrorSource) bool {
			if providerErr.Code != UnifiedErrorCodeUnknown {
				return false
			}
			if source == ProviderErrorSourceHTTPResponse {
				return providerErr.StatusCode != nil && *providerErr.StatusCode == grokOverloadedStatus
			}
			if source != ProviderErrorSourceStreamEvent || providerID != string(config.ConnectionGrokCLIProxy) {
				return false
			}
			return isGrokPollableOverloadType(providerErr.ProviderType)
		},
	}
}

const grokOverloadedStatus = 529

func isGrokPollableOverloadType(providerType string) bool {
	return providerType == "overloaded_error" || providerType == "service_unavailable_error"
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
	return code.kind == responsesErrorCodeString && isJSONNumberText(code.text)
}

// Grok numeric-text codes remain strings on the wire but are non-semantic.
func isJSONNumberText(value string) bool {
	if value == "" {
		return false
	}
	index := 0
	if value[index] == '-' {
		index++
		if index == len(value) {
			return false
		}
	}
	if value[index] == '0' {
		index++
	} else if value[index] >= '1' && value[index] <= '9' {
		for index < len(value) && value[index] >= '0' && value[index] <= '9' {
			index++
		}
	} else {
		return false
	}
	if index < len(value) && value[index] == '.' {
		index++
		start := index
		for index < len(value) && value[index] >= '0' && value[index] <= '9' {
			index++
		}
		if index == start {
			return false
		}
	}
	if index < len(value) && (value[index] == 'e' || value[index] == 'E') {
		index++
		if index < len(value) && (value[index] == '+' || value[index] == '-') {
			index++
		}
		start := index
		for index < len(value) && value[index] >= '0' && value[index] <= '9' {
			index++
		}
		if index == start {
			return false
		}
	}
	return index == len(value)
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
