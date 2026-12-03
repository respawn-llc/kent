package llm

import (
	"encoding/json"
	"strings"

	"core/shared/config"
	"core/shared/llmerrors"
)

func newGrokErrorReducer(providerID string) ProviderErrorReducer {
	return responsesErrorReducer{
		providerID: providerID, decode: decodeGrokErrorPayload,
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
			if source == ProviderErrorSourceHTTPResponse &&
				providerErr.StatusCode != nil && *providerErr.StatusCode == grokOverloadedStatus {
				return true
			}
			return source == ProviderErrorSourceStreamEvent &&
				providerID == string(config.ConnectionGrokCLIProxy) &&
				isGrokPollableOverloadType(providerErr.ProviderType)
		},
	}
}

const grokOverloadedStatus = 529

func isGrokPollableOverloadType(providerType string) bool {
	return providerType == "overloaded_error" || providerType == "service_unavailable_error"
}

type grokErrorEnvelope struct {
	Type     string          `json:"type"`
	Code     json.RawMessage `json:"code"`
	Param    string          `json:"param"`
	Message  string          `json:"message"`
	Error    json.RawMessage `json:"error"`
	Response json.RawMessage `json:"response"`
}

func decodeGrokErrorPayload(data []byte) (responsesErrorPayload, bool) {
	var envelope grokErrorEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsesErrorPayload{}, false
	}
	if len(envelope.Response) != 0 {
		var response struct {
			IncompleteDetails struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(envelope.Response, &response); err == nil {
			if len(response.Error) != 0 {
				return decodeGrokErrorPayload(envelope.Response)
			}
			reason := strings.TrimSpace(response.IncompleteDetails.Reason)
			if strings.TrimSpace(envelope.Type) == "response.incomplete" && reason != "" {
				return grokWKEPayload(responsesErrorPayload{
					Type: envelope.Type, Code: reason, Param: "response.incomplete_details.reason",
					Message: "response incomplete: " + reason,
				}), true
			}
		}
	}
	if len(envelope.Error) != 0 {
		var nested grokErrorEnvelope
		if err := json.Unmarshal(envelope.Error, &nested); err == nil {
			code := grokErrorCode(nested.Code)
			nested.Type = strings.TrimSpace(nested.Type)
			nested.Param = strings.TrimSpace(nested.Param)
			nested.Message = strings.TrimSpace(nested.Message)
			if nested.Type != "" || code != "" || nested.Message != "" {
				return grokWKEPayload(responsesErrorPayload{
					Type: nested.Type, Code: code, Param: nested.Param, Message: nested.Message,
				}), true
			}
		}
		var message string
		if err := json.Unmarshal(envelope.Error, &message); err == nil {
			code, isString := grokStringCode(envelope.Code)
			if isString && code != "" {
				return grokWKEPayload(responsesErrorPayload{
					Type: code, Code: code, Message: strings.TrimSpace(message),
				}), true
			}
			if message != "" {
				return grokWKEPayload(responsesErrorPayload{Message: strings.TrimSpace(message)}), true
			}
			return responsesErrorPayload{}, false
		}
	}
	code, isString := grokStringCode(envelope.Code)
	message := strings.TrimSpace(envelope.Message)
	if !isString {
		code = ""
	}
	if code != "" || message != "" {
		return grokWKEPayload(responsesErrorPayload{
			Code: code, Param: strings.TrimSpace(envelope.Param), Message: message,
		}), true
	}
	return responsesErrorPayload{}, false
}

func grokStringCode(raw json.RawMessage) (string, bool) {
	var code string
	if err := json.Unmarshal(raw, &code); err != nil {
		return "", false
	}
	return strings.TrimSpace(code), true
}

func grokErrorCode(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var code string
	if json.Unmarshal(raw, &code) == nil {
		return strings.TrimSpace(code)
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String()
	}
	return ""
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
