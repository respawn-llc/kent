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
		classify: func(evidence ProviderErrorEvidence) UnifiedErrorCode {
			category := classifyGrokError(evidence.StatusCode, responsesErrorCodeText(evidence.Code), evidence.ProviderType)
			if category != UnifiedErrorCodeUnknown {
				return category
			}
			if evidence.StatusCode != nil && *evidence.StatusCode == http.StatusPaymentRequired {
				if providerID == string(config.ConnectionGrokCLIProxy) {
					return UnifiedErrorCodeUsageExhausted
				}
				return llmerrors.UnifiedErrorCodeEntitlement
			}
			if evidence.Source == ProviderErrorSourceHTTPResponse {
				if evidence.StatusCode != nil && *evidence.StatusCode == grokOverloadedStatus {
					return UnifiedErrorCodeProviderOverload
				}
				return UnifiedErrorCodeUnknown
			}
			if evidence.Source != ProviderErrorSourceStreamEvent || providerID != string(config.ConnectionGrokCLIProxy) {
				return UnifiedErrorCodeUnknown
			}
			if isGrokCLIProxyOverloadEvidence(evidence) {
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

func isGrokCLIProxyOverloadEvidence(evidence ProviderErrorEvidence) bool {
	if evidence.EnvelopeOrigin == ProviderErrorEnvelopeOriginError {
		return isGrokPollableOverloadType(evidence.ProviderType)
	}
	return evidence.EnvelopeOrigin == ProviderErrorEnvelopeOriginFlatError &&
		responsesErrorCodeIsString(evidence.Code) &&
		isGrokPollableOverloadType(evidence.Code.Text)
}

func adaptGrokErrorPayload(payload responsesErrorPayload) responsesErrorPayload {
	if payload.Origin == ProviderErrorEnvelopeOriginTopLevel && payload.flatError != nil {
		payload.Message = *payload.flatError
		payload.Origin = ProviderErrorEnvelopeOriginFlatError
		if responsesErrorCodeIsString(payload.Code) {
			payload.Type = payload.Code.Text
		} else {
			payload.Type = ""
		}
	} else if payload.Origin == ProviderErrorEnvelopeOriginTopLevel {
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
		payload.Code = &ProviderErrorCode{Kind: ProviderErrorCodeKindString, Text: tag}
	}
	return payload
}

func grokCodeIsNonSemantic(code *ProviderErrorCode) bool {
	if code == nil {
		return false
	}
	if code.Kind == ProviderErrorCodeKindNumber {
		return true
	}
	if code.Kind != ProviderErrorCodeKindString {
		return false
	}
	trimmed := strings.TrimSpace(code.Text)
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
