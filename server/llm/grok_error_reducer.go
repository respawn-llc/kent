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
		retryVeto: retryVeto, httpDiagnostics: responsesHTTPDiagnosticsDecoded,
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
		return responsesErrorDecodeResult{
			HTTPPayload:     directFacts.HTTPPayload,
			EnvelopeDecoded: true,
		}
	}
	payload = selectGrokDiagnostic(directFacts, payload)
	payload = grokWKEPayload(payload)
	payload.GrokOverloadEvidence = grokDirectOverloadEvidence(directFacts)
	return responsesErrorDecodeResult{
		Payload: payload, HTTPPayload: payload, Valid: true, EnvelopeDecoded: true,
	}
}

func grokDirectOverloadEvidence(facts responsesDirectErrorFacts) bool {
	if facts.EventTypePresent && (!facts.EventTypeValid || facts.EventType != "error") {
		return false
	}
	if facts.ErrorDetails.TypePresent {
		return facts.ErrorDetails.TypeValid &&
			(facts.ErrorDetails.ExactType == "overloaded_error" || facts.ErrorDetails.ExactType == "service_unavailable_error")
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

func selectGrokDiagnostic(
	facts responsesDirectErrorFacts,
	fallback responsesErrorPayload,
) responsesErrorPayload {
	for _, nested := range []struct {
		value  json.RawMessage
		origin responsesErrorOrigin
	}{
		{facts.ResponseErrorDetails.NestedResponse, responsesErrorOriginResponseError},
		{facts.ResponseErrorDetails.NestedError, responsesErrorOriginResponseError},
		{facts.ErrorDetails.NestedResponse, responsesErrorOriginError},
		{facts.ErrorDetails.NestedError, responsesErrorOriginError},
	} {
		if payload, found := grokNestedDiagnostic(nested.value, nested.origin); found {
			payload.EventType = fallback.EventType
			payload.EventTypePresent = fallback.EventTypePresent
			payload.EventTypeValid = fallback.EventTypeValid
			return payload
		}
	}
	return fallback
}

func grokNestedDiagnostic(
	raw json.RawMessage,
	origin responsesErrorOrigin,
) (responsesErrorPayload, bool) {
	if !hasGrokJSONValue(raw) {
		return responsesErrorPayload{}, false
	}
	envelope, ok := decodeResponsesErrorEnvelope(raw)
	if !ok {
		var message string
		if err := json.Unmarshal(raw, &message); err != nil {
			return responsesErrorPayload{}, false
		}
		envelope = responsesErrorEnvelope{Error: raw}
	}
	payload, facts, valid := projectResponsesErrorEnvelope(envelope, responsesErrorDecodingOptions{
		allowGrokCodes: true,
		allowFlatError: true,
	})
	if !valid {
		return responsesErrorPayload{}, false
	}
	payload = selectGrokDiagnostic(facts, payload)
	payload.Origin = origin
	return payload, true
}

func hasGrokJSONValue(raw json.RawMessage) bool {
	return len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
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
