package llm

import (
	"encoding/json"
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
	if payload.Origin == responsesErrorOriginTopLevel && payload.flatErrorPresent {
		flatCode := payload.flatErrorCode
		flatError := payload.flatError
		flatCodeIsString := payload.flatErrorCodeIsString
		payload = responsesErrorPayload{
			Code:    flatCode,
			Message: flatError,
			Origin:  responsesErrorOriginFlatError,
		}
		if flatCodeIsString {
			payload.Type = flatCode
		}
	} else if payload.Origin == responsesErrorOriginTopLevel {
		payload.Type = ""
	}
	if payload.codeIsNumber || isGrokNumericCode(payload.Code) {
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

func isGrokNumericCode(code string) bool {
	var number json.Number
	return json.Unmarshal([]byte(code), &number) == nil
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
