package llm

import (
	"bytes"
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

func decodeGrokErrorPayload(data []byte) responsesErrorDecodeResult {
	envelope, ok := decodeResponsesErrorEnvelope(data)
	if !ok {
		return responsesErrorDecodeResult{}
	}
	payload, directFacts, ok := projectResponsesErrorEnvelope(envelope, responsesErrorDecodingOptions{
		allowGrokCodes: true,
		allowFlatError: true,
	})
	if !ok {
		return responsesErrorDecodeResult{EnvelopeDecoded: true}
	}
	payload = grokWKEPayload(payload)
	if payload.Code == "" {
		payload.Code = grokNestedWKECode(envelope.Error)
	}
	if payload.Origin == responsesErrorOriginTopLevel && payload.Code == "" &&
		payload.Message == "" && payload.Type == payload.EventType {
		if nestedType := grokNestedDiagnosticType(envelope.Error); nestedType != "" {
			payload.Type = nestedType
		}
	}
	payload.GrokOverloadEvidence = grokDirectOverloadEvidence(directFacts)
	return responsesErrorDecodeResult{Payload: payload, Valid: true, EnvelopeDecoded: true}
}

func grokDirectOverloadEvidence(facts responsesDirectErrorFacts) bool {
	if facts.EventTypePresent && (!facts.EventTypeValid || facts.EventType != "error") {
		return false
	}
	if facts.ErrorDetails.TypePresent {
		return facts.ErrorDetails.TypeValid &&
			(facts.ErrorDetails.Type == "overloaded_error" || facts.ErrorDetails.Type == "service_unavailable_error")
	}
	if !facts.FlatError {
		return false
	}
	return facts.TopLevelCodeText == "overloaded_error" || facts.TopLevelCodeText == "service_unavailable_error"
}

func grokWKEPayload(payload responsesErrorPayload) responsesErrorPayload {
	var numeric json.Number
	if json.Unmarshal([]byte(payload.Code), &numeric) == nil {
		payload.Code = ""
	}
	if payload.Code != "" {
		return payload
	}
	if hasGrokSpendingLimitTag(payload.Message) {
		payload.Code = "personal-team-blocked:spending-limit"
	}
	return payload
}

func grokNestedDiagnosticType(errorValue json.RawMessage) string {
	return grokDiagnosticTypeInValue(errorValue)
}

func grokDiagnosticTypeInValue(raw json.RawMessage) string {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return ""
	}
	var nested struct {
		Type     json.RawMessage `json:"type"`
		Error    json.RawMessage `json:"error"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &nested); err != nil {
		return ""
	}
	if typ := grokDiagnosticTypeInValue(nested.Response); typ != "" {
		return typ
	}
	if typ := grokDiagnosticTypeInValue(nested.Error); typ != "" {
		return typ
	}
	typ, _, valid := decodeResponsesErrorType(nested.Type)
	if valid {
		return typ
	}
	return ""
}

func grokNestedWKECode(errorValue json.RawMessage) string {
	return grokWKECodeInValue(errorValue)
}

func grokWKECodeInValue(raw json.RawMessage) string {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return ""
	}
	var message string
	if json.Unmarshal(raw, &message) == nil {
		if hasGrokSpendingLimitTag(message) {
			return "personal-team-blocked:spending-limit"
		}
		return ""
	}
	var nested struct {
		Message  json.RawMessage `json:"message"`
		Error    json.RawMessage `json:"error"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &nested); err != nil {
		return ""
	}
	if code := grokWKECodeInValue(nested.Response); code != "" {
		return code
	}
	if code := grokWKECodeInValue(nested.Error); code != "" {
		return code
	}
	if json.Unmarshal(nested.Message, &message) == nil && hasGrokSpendingLimitTag(message) {
		return "personal-team-blocked:spending-limit"
	}
	return ""
}

func hasGrokSpendingLimitTag(message string) bool {
	_, rest, present := strings.Cut(message, "[WKE=")
	if !present {
		return false
	}
	tag, _, closed := strings.Cut(rest, "]")
	return closed && tag == "personal-team-blocked:spending-limit"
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
